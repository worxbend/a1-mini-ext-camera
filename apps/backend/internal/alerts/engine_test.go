package alerts

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestAlertDeliveryAndCooldownDedupe(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "alerts.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var webhookHits atomic.Int32
	var validSig atomic.Bool
	var gotUA atomic.Value
	var gotPayload atomic.Value
	secret := "super-secret-hmac"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/hook" {
			gotUA.Store(r.Header.Get("User-Agent"))
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write(body)
			want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
			if r.Header.Get("X-A1Cam-Signature") == want {
				validSig.Store(true)
			}
			gotPayload.Store(string(body))
			webhookHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfgJSON, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/hook", Secret: secret})
	ch, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "webhook", Name: "Signed Hook", ConfigJSON: string(cfgJSON), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}

	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	eng.SetHTTPClient(srv.Client())

	sent, err := eng.Fire(ctx, "", "pi_overheat", "overheat:cam1", "Pi reached 75C", 10*time.Minute)
	if err != nil || !sent {
		t.Fatalf("first Fire: sent=%v err=%v", sent, err)
	}
	// Second immediate fire with same dedupe key must be suppressed by cooldown.
	sent, err = eng.Fire(ctx, "", "pi_overheat", "overheat:cam1", "Pi reached 76C", 10*time.Minute)
	if err != nil || sent {
		t.Fatalf("second Fire should be suppressed: sent=%v err=%v", sent, err)
	}

	if webhookHits.Load() != 1 || !validSig.Load() {
		t.Fatalf("webhookHits=%d validSig=%v, want 1 and true", webhookHits.Load(), validSig.Load())
	}
	if ua, _ := gotUA.Load().(string); ua != alertUserAgent {
		t.Fatalf("User-Agent=%q, want %q", ua, alertUserAgent)
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(gotPayload.Load().(string)), &payload)
	if payload["id"] == "" || payload["dedupe_key"] != "overheat:cam1" {
		t.Fatalf("webhook payload missing id or dedupe_key: %+v", payload)
	}

	// SendTest bypasses cooldown.
	if err := eng.SendTest(ctx, ch.ID); err != nil {
		t.Fatalf("SendTest failed: %v", err)
	}
	if webhookHits.Load() != 2 {
		t.Fatalf("webhookHits after SendTest = %d, want 2", webhookHits.Load())
	}
}

func TestAlertSSRFBlockingAndErrorSanitization(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "ssrf.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Real local httptest server on 127.0.0.1 must be blocked by default Engine SSRF protection.
	var hit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Telegram channel pointing at loopback with secret bot token.
	botSecret := "123456:SUPER_SECRET_BOT_TOKEN"
	tgCfg, _ := json.Marshal(TelegramConfig{
		BotToken:   botSecret,
		ChatID:     "999",
		APIBaseURL: srv.URL,
	})
	ch, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "telegram", Name: "Loopback TG", ConfigJSON: string(tgCfg), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}

	// Default Engine (with SSRF DialContext) must block 127.0.0.1 and NOT leak bot token in error.
	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	err = eng.SendTest(ctx, ch.ID)
	if err == nil {
		t.Fatal("expected SSRF dialer to block loopback request")
	}
	if hit.Load() {
		t.Fatal("loopback server should never have received a request")
	}
	if strings.Contains(err.Error(), botSecret) {
		t.Fatalf("error leaked Telegram bot_token: %v", err)
	}

	// Link-local cloud metadata IP (169.254.169.254) must also be blocked.
	discordSecretURL := "http://169.254.169.254/api/webhooks/111/SECRET_DISCORD_TOKEN"
	dcCfg, _ := json.Marshal(DiscordConfig{WebhookURL: discordSecretURL})
	dcCh, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "discord", Name: "Metadata", ConfigJSON: string(dcCfg), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel discord: %v", err)
	}
	err = eng.SendTest(ctx, dcCh.ID)
	if err == nil {
		t.Fatal("expected SSRF dialer to block 169.254.169.254")
	}
	if strings.Contains(err.Error(), "SECRET_DISCORD_TOKEN") {
		t.Fatalf("error leaked Discord webhook token: %v", err)
	}
}

func TestRedactAndMergeChannelConfigAndValidation(t *testing.T) {
	t.Parallel()

	// Validation checks.
	if err := ValidateChannelConfig("telegram", `{"bot_token":"bad token/path","chat_id":"1"}`); err == nil {
		t.Fatal("expected invalid bot_token with space/slash to fail")
	}
	if err := ValidateChannelConfig("telegram", `{"bot_token":"123:abc","chat_id":"1","api_base_url":"ftp://bad"}`); err == nil {
		t.Fatal("expected non-http api_base_url to fail")
	}
	if err := ValidateChannelConfig("discord", `{"webhook_url":"javascript:alert(1)"}`); err == nil {
		t.Fatal("expected non-http discord webhook_url to fail")
	}
	if err := ValidateChannelConfig("webhook", `{"url":"http://"}`); err == nil {
		t.Fatal("expected hostless webhook url to fail")
	}

	// Telegram redaction & secret-preserving merge.
	tgRaw := `{"bot_token":"123:SECRET","chat_id":"-10042","api_base_url":"https://api.telegram.org"}`
	sum := RedactChannelConfig("telegram", tgRaw)
	if !sum.HasBotToken || !sum.HasSecret || sum.ChatID != "-10042" || sum.APIBaseURL != "https://api.telegram.org" {
		t.Fatalf("unexpected telegram summary: %+v", sum)
	}
	merged, err := MergeChannelConfig("telegram", tgRaw, json.RawMessage(`{"bot_token":"***","chat_id":"-10099"}`))
	if err != nil {
		t.Fatalf("MergeChannelConfig telegram: %v", err)
	}
	var tg TelegramConfig
	_ = json.Unmarshal([]byte(merged), &tg)
	if tg.BotToken != "123:SECRET" || tg.ChatID != "-10099" {
		t.Fatalf("unexpected merged telegram config: %+v", tg)
	}

	// Discord redaction & merge.
	dcRaw := `{"webhook_url":"https://discord.com/api/webhooks/12345/SECRET_PART"}`
	dcSum := RedactChannelConfig("discord", dcRaw)
	if dcSum.WebhookHost != "discord.com" || !dcSum.HasWebhookURL || !dcSum.HasSecret {
		t.Fatalf("unexpected discord summary: %+v", dcSum)
	}
	mergedDC, err := MergeChannelConfig("discord", dcRaw, json.RawMessage(`{"webhook_url":""}`))
	if err != nil {
		t.Fatalf("MergeChannelConfig discord: %v", err)
	}
	var dc DiscordConfig
	_ = json.Unmarshal([]byte(mergedDC), &dc)
	if dc.WebhookURL != "https://discord.com/api/webhooks/12345/SECRET_PART" {
		t.Fatalf("expected discord webhook_url preserved, got %+v", dc)
	}

	// Generic webhook redaction & merge.
	whRaw := `{"url":"https://hooks.example.com/a1","secret":"hmac-secret"}`
	whSum := RedactChannelConfig("webhook", whRaw)
	if whSum.WebhookHost != "hooks.example.com" || !whSum.HasWebhookURL || !whSum.HasSecret {
		t.Fatalf("unexpected webhook summary: %+v", whSum)
	}
	mergedWH, err := MergeChannelConfig("webhook", whRaw, json.RawMessage(`{"url":"https://hooks.example.com/a2","secret":"[REDACTED]"}`))
	if err != nil {
		t.Fatalf("MergeChannelConfig webhook: %v", err)
	}
	var wh WebhookConfig
	_ = json.Unmarshal([]byte(mergedWH), &wh)
	if wh.URL != "https://hooks.example.com/a2" || wh.Secret != "hmac-secret" {
		t.Fatalf("unexpected merged webhook config: %+v", wh)
	}
}

func TestTelegramDiscordPayloadsTruncationAndPartialFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "payloads.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var mu sync.Mutex
	var tgText string
	var discordPayload map[string]any
	var disabledHit bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/bot"):
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			tgText, _ = m["text"].(string)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/discord":
			_ = json.Unmarshal(body, &discordPayload)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("raw secret upstream error body"))
		case r.URL.Path == "/disabled":
			disabledHit = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tgCfg, _ := json.Marshal(TelegramConfig{BotToken: "111:AAA", ChatID: "42", APIBaseURL: srv.URL})
	_, _ = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "telegram", Name: "TG", ConfigJSON: string(tgCfg), Enabled: true})
	dcCfg, _ := json.Marshal(DiscordConfig{WebhookURL: srv.URL + "/discord"})
	_, _ = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "discord", Name: "DC", ConfigJSON: string(dcCfg), Enabled: true})
	failCfg, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/fail"})
	_, _ = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "webhook", Name: "Fail", ConfigJSON: string(failCfg), Enabled: true})
	disCfg, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/disabled"})
	_, _ = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "webhook", Name: "Disabled", ConfigJSON: string(disCfg), Enabled: false})

	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	eng.SetHTTPClient(srv.Client())

	longMsg := strings.Repeat("🔥", 5000)
	sent, err := eng.Fire(ctx, "", "print_failed", "pf:1", longMsg, 0)
	if !sent {
		t.Fatal("expected Fire to record event even when one channel fails")
	}
	if err == nil || strings.Contains(err.Error(), "raw secret upstream error body") {
		t.Fatalf("expected sanitized non-2xx error without raw body, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if disabledHit {
		t.Fatal("disabled channel should not have been called")
	}
	if utf8.RuneCountInString(tgText) != maxTelegramRunes {
		t.Fatalf("telegram text rune length = %d, want %d", utf8.RuneCountInString(tgText), maxTelegramRunes)
	}
	content, _ := discordPayload["content"].(string)
	if utf8.RuneCountInString(content) != maxDiscordRunes {
		t.Fatalf("discord content rune length = %d, want %d", utf8.RuneCountInString(content), maxDiscordRunes)
	}
	am, ok := discordPayload["allowed_mentions"].(map[string]any)
	if !ok {
		t.Fatalf("discord payload missing allowed_mentions: %+v", discordPayload)
	}
	parse, ok := am["parse"].([]any)
	if !ok || len(parse) != 0 {
		t.Fatalf("expected allowed_mentions.parse=[], got %+v", am)
	}
}

func TestFireRuleAndConcurrentCooldownRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rules.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	whCfg, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/hook"})
	_, _ = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "webhook", Name: "Hook", ConfigJSON: string(whCfg), Enabled: true})

	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	eng.SetHTTPClient(srv.Client())

	// Disable print_started rule and verify FireRule suppresses it.
	rule, err := eng.GetRule(ctx, protocol.AlertRulePrintStarted)
	if err != nil {
		t.Fatalf("GetRule: %v", err)
	}
	rule.Enabled = false
	if _, err := st.UpdateAlertRule(ctx, rule); err != nil {
		t.Fatalf("UpdateAlertRule: %v", err)
	}
	sent, err := eng.FireRule(ctx, "", protocol.AlertRulePrintStarted, "ps:cam1", "started")
	if err != nil || sent {
		t.Fatalf("disabled rule should not fire: sent=%v err=%v", sent, err)
	}

	// Concurrent Fire calls on enabled rule with same dedupe key must deliver exactly once.
	const goroutines = 12
	var wg sync.WaitGroup
	var firedCount atomic.Int32
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, fireErr := eng.FireRule(ctx, "", protocol.AlertRulePiOverheat, "overheat:race", "hot")
			if fireErr != nil {
				t.Errorf("FireRule error: %v", fireErr)
			}
			if ok {
				firedCount.Add(1)
			}
		}()
	}
	wg.Wait()

	if firedCount.Load() != 1 || hits.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent delivery, got fired=%d hits=%d", firedCount.Load(), hits.Load())
	}
}

func TestAlertConcurrentSlowChannelIsolationAndAsyncShutdownDrain(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	fastDone := make(chan time.Time, 2)
	slowStarted := make(chan struct{}, 2)
	var slowHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			select {
			case slowStarted <- struct{}{}:
			default:
			}
			time.Sleep(150 * time.Millisecond)
			slowHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/fast":
			fastDone <- time.Now()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	slowCfg, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/slow"})
	fastCfg, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/fast"})
	_, _ = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "webhook", Name: "Slow", ConfigJSON: string(slowCfg), Enabled: true})
	_, _ = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "webhook", Name: "Fast", ConfigJSON: string(fastCfg), Enabled: true})

	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	eng.SetHTTPClient(srv.Client())

	// 1. Concurrent Fire: fast channel completes well before slow channel finishes.
	start := time.Now()
	fired, err := eng.Fire(ctx, "", "print_failed", "iso:1", "msg", 0)
	if err != nil || !fired {
		t.Fatalf("Fire: fired=%v err=%v", fired, err)
	}
	fastAt := <-fastDone
	if fastAt.Sub(start) >= 120*time.Millisecond {
		t.Fatalf("fast channel waited for slow channel: %s", fastAt.Sub(start))
	}

	// 2. FireRuleAsync returns immediately (before slow webhook finishes), and Shutdown drains it cleanly.
	asyncStart := time.Now()
	fired, err = eng.FireRuleAsync(ctx, "", protocol.AlertRulePrintFailed, "async:1", "async msg")
	if err != nil || !fired {
		t.Fatalf("FireRuleAsync: fired=%v err=%v", fired, err)
	}
	if elapsed := time.Since(asyncStart); elapsed >= 100*time.Millisecond {
		t.Fatalf("FireRuleAsync blocked on slow webhook (%s)", elapsed)
	}

	shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := eng.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if slowHits.Load() != 2 {
		t.Fatalf("expected Shutdown to drain async slow delivery (slowHits=%d, want 2)", slowHits.Load())
	}
}

func TestAlertSSRFExpandedCIDRsAndRedirectBlocking(t *testing.T) {
	t.Parallel()

	blocked := []string{
		"0.0.0.1",
		"100.64.0.1",
		"100.127.255.254",
		"192.0.0.1",
		"192.0.2.10",
		"198.18.0.1",
		"198.19.255.1",
		"198.51.100.5",
		"203.0.113.9",
		"240.0.0.1",
		"255.255.255.255",
		"100::1",
		"64:ff9b::1.2.3.4",
		"64:ff9b:1::1",
		"2001:db8::1",
	}
	for _, ipStr := range blocked {
		addr := netip.MustParseAddr(ipStr)
		if !isBlockedIP(addr) {
			t.Errorf("expected %s to be blocked by isBlockedIP", ipStr)
		}
	}
	for _, allowedStr := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		addr := netip.MustParseAddr(allowedStr)
		if isBlockedIP(addr) {
			t.Errorf("expected public IP %s NOT to be blocked", allowedStr)
		}
	}

	// Verify 302 redirect is blocked by the HTTP client's CheckRedirect policy.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "redir.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var targetHit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		targetHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfgJSON, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/start"})
	ch, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "webhook", Name: "Redirector", ConfigJSON: string(cfgJSON), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}

	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	// Use srv.Client transport (allowing loopback test server) while keeping Engine's CheckRedirect policy.
	client := srv.Client()
	client.CheckRedirect = newSSRFSafeHTTPClient().CheckRedirect
	eng.SetHTTPClient(client)

	if err := eng.SendTest(ctx, ch.ID); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected 302 redirect to be rejected, got %v", err)
	}
	if targetHit.Load() {
		t.Fatal("redirect target should never have been requested")
	}
}

func TestAlertSecuritySanitizationNormalizationAndClearSecret(t *testing.T) {
	t.Parallel()

	// Reject URLs containing userinfo credentials.
	if _, err := NormalizeAndValidateChannelConfig("webhook", `{"url":"https://user:pass@hooks.example.com/a1"}`); err == nil {
		t.Fatal("expected webhook url with userinfo to fail")
	}
	if _, err := NormalizeAndValidateChannelConfig("discord", `{"webhook_url":"https://u:p@discord.com/api/webhooks/1/2"}`); err == nil {
		t.Fatal("expected discord url with userinfo to fail")
	}
	if _, err := NormalizeAndValidateChannelConfig("telegram", `{"bot_token":"123:abc","chat_id":"1","api_base_url":"https://u:p@api.telegram.org"}`); err == nil {
		t.Fatal("expected telegram api_base_url with userinfo to fail")
	}

	// Strict Telegram bot_token allowlist rejects '%' and '.'.
	for _, badTok := range []string{"123:abc%2fdef", "123:abc.def", "123:abc+def"} {
		if err := ValidateChannelConfig("telegram", `{"bot_token":"`+badTok+`","chat_id":"1"}`); err == nil {
			t.Fatalf("expected bot_token %q to be rejected", badTok)
		}
	}

	// RedactChannelConfig strips userinfo, path, and query from Telegram api_base_url.
	sum := RedactChannelConfig("telegram", `{"bot_token":"123:abc","chat_id":"42","api_base_url":"https://user:secret@tg.example.com:8443/proxy/secret?token=abc"}`)
	if sum.APIBaseURL != "https://tg.example.com:8443" {
		t.Fatalf("APIBaseURL=%q, want %q", sum.APIBaseURL, "https://tg.example.com:8443")
	}

	// NormalizeAndValidateChannelConfig trims whitespace-padded URLs and rejects unknown fields.
	if _, err := NormalizeAndValidateChannelConfig("webhook", `{"url":"https://hooks.example.com/a1","secret":"s1","extra":"rejected"}`); err == nil {
		t.Fatal("expected unknown field in webhook config to fail")
	}
	normWH, err := NormalizeAndValidateChannelConfig("webhook", `{"url":"  https://hooks.example.com/a1  ","secret":"s1"}`)
	if err != nil {
		t.Fatalf("NormalizeAndValidateChannelConfig webhook: %v", err)
	}
	var wh WebhookConfig
	_ = json.Unmarshal([]byte(normWH), &wh)
	if wh.URL != "https://hooks.example.com/a1" || wh.Secret != "s1" {
		t.Fatalf("unexpected normalized webhook: %+v", wh)
	}

	// MergeChannelConfig supports clear_secret=true to remove WebhookConfig.Secret.
	cleared, err := MergeChannelConfig("webhook", normWH, json.RawMessage(`{"clear_secret":true}`))
	if err != nil {
		t.Fatalf("MergeChannelConfig clear_secret: %v", err)
	}
	var whCleared WebhookConfig
	_ = json.Unmarshal([]byte(cleared), &whCleared)
	if whCleared.Secret != "" || whCleared.URL != "https://hooks.example.com/a1" {
		t.Fatalf("expected secret cleared and url preserved, got %+v", whCleared)
	}
	if RedactChannelConfig("webhook", cleared).HasSecret {
		t.Fatal("expected HasSecret=false after clear_secret")
	}
}

func TestAlertStrictValidationTelegramQueryWhitespaceSecretAndUnsignedWebhook(t *testing.T) {
	t.Parallel()

	// Strict unknown-field and trailing-token rejection on create.
	badConfigs := []struct {
		kind string
		raw  string
	}{
		{"telegram", `{"bot_token":"123:abc","chat_id":"1","unknown":1}`},
		{"telegram", `{"bot_token":"123:abc","chat_id":"1"}{"extra":1}`},
		{"discord", `{"webhook_url":"https://discord.com/api/webhooks/1/2","unknown":true}`},
		{"webhook", `{"url":"https://hooks.example.com/a1","unknown":"x"}`},
		{"webhook", `{"url":"https://hooks.example.com/a1"} trailing`},
		// Telegram api_base_url query, force-query, and fragment rejection.
		{"telegram", `{"bot_token":"123:abc","chat_id":"1","api_base_url":"https://api.telegram.org?a=1"}`},
		{"telegram", `{"bot_token":"123:abc","chat_id":"1","api_base_url":"https://api.telegram.org?"}`},
		{"telegram", `{"bot_token":"123:abc","chat_id":"1","api_base_url":"https://api.telegram.org#frag"}`},
	}
	for _, tc := range badConfigs {
		if _, err := NormalizeAndValidateChannelConfig(tc.kind, tc.raw); err == nil {
			t.Fatalf("expected NormalizeAndValidateChannelConfig(%s, %s) to fail", tc.kind, tc.raw)
		}
	}

	// Strict unknown-field and trailing-token rejection on merge.
	if _, err := MergeChannelConfig("telegram", `{"bot_token":"123:abc","chat_id":"1"}`, json.RawMessage(`{"chat_id":"2","bogus":1}`)); err == nil {
		t.Fatal("expected unknown field in telegram merge to fail")
	}
	if _, err := MergeChannelConfig("discord", `{"webhook_url":"https://discord.com/api/webhooks/1/2"}`, json.RawMessage(`{"url":"https://discord.com/x"}`)); err == nil {
		t.Fatal("expected mismatched field in discord merge to fail")
	}
	if _, err := MergeChannelConfig("webhook", `{"url":"https://hooks.example.com/a1"}`, json.RawMessage(`{"url":"https://hooks.example.com/a2"}{"extra":1}`)); err == nil {
		t.Fatal("expected trailing token in webhook merge to fail")
	}

	// Whitespace-only webhook secret normalized to "" so RedactChannelConfig and deliver agree.
	normWS, err := NormalizeAndValidateChannelConfig("webhook", `{"url":"https://hooks.example.com/a1","secret":"   \t  "}`)
	if err != nil {
		t.Fatalf("NormalizeAndValidateChannelConfig whitespace secret: %v", err)
	}
	var wh WebhookConfig
	_ = json.Unmarshal([]byte(normWS), &wh)
	if wh.Secret != "" {
		t.Fatalf("expected whitespace-only secret normalized to empty, got %q", wh.Secret)
	}
	if RedactChannelConfig("webhook", normWS).HasSecret {
		t.Fatal("expected HasSecret=false for normalized whitespace-only secret")
	}

	// Unsigned webhook omits X-A1Cam-Signature header completely.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "unsigned.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var hasSigHeader atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["X-A1cam-Signature"]; ok {
			hasSigHeader.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	whCfg, _ := NormalizeAndValidateChannelConfig("webhook", `{"url":"`+srv.URL+`/unsigned","secret":"   "}`)
	ch, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "webhook", Name: "Unsigned", ConfigJSON: whCfg, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}
	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	eng.SetHTTPClient(srv.Client())
	if err := eng.SendTest(ctx, ch.ID); err != nil {
		t.Fatalf("SendTest unsigned: %v", err)
	}
	if hasSigHeader.Load() {
		t.Fatal("unsigned webhook must omit X-A1Cam-Signature header")
	}

	// SendTest for nonexistent channel returns store.ErrNotFound.
	if err := eng.SendTest(ctx, "does-not-exist"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SendTest missing channel err=%v, want store.ErrNotFound", err)
	}
}

func TestAlertCooldownErrorPropagationThresholdRuleBroadcastAndShutdownAbort(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "threshold.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var mu sync.Mutex
	var broadcasts []protocol.BrowserEvent
	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), func(ev protocol.BrowserEvent) {
		mu.Lock()
		broadcasts = append(broadcasts, ev)
		mu.Unlock()
	})

	cam, err := st.CreateCamera(ctx, "Alert Cam", "alert-cam", "tok-hash")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// 1. FireThresholdRuleAsync: below threshold & NaN do not fire or broadcast.
	if fired, err := eng.FireThresholdRuleAsync(ctx, cam.ID, protocol.AlertRulePiOverheat, "oh:1", 65.0, "cool"); err != nil || fired {
		t.Fatalf("below threshold: fired=%v err=%v", fired, err)
	}
	if fired, err := eng.FireThresholdRuleAsync(ctx, cam.ID, protocol.AlertRulePiOverheat, "oh:1", math.NaN(), "nan"); err != nil || fired {
		t.Fatalf("NaN threshold: fired=%v err=%v", fired, err)
	}

	// At/above default threshold (72.0) fires and broadcasts BrowserEventAlert.
	if fired, err := eng.FireThresholdRuleAsync(ctx, cam.ID, protocol.AlertRulePiOverheat, "oh:1", 72.5, "hot"); err != nil || !fired {
		t.Fatalf("above threshold: fired=%v err=%v", fired, err)
	}
	// Repeat inside cooldown is suppressed and does NOT broadcast again.
	if fired, err := eng.FireThresholdRuleAsync(ctx, cam.ID, protocol.AlertRulePiOverheat, "oh:1", 80.0, "hotter"); err != nil || fired {
		t.Fatalf("cooldown repeat: fired=%v err=%v", fired, err)
	}

	// Disable rule -> suppressed and no broadcast.
	rule, _ := st.GetAlertRule(ctx, string(protocol.AlertRuleQuotaWarn))
	rule.Enabled = false
	_, _ = st.UpdateAlertRule(ctx, rule)
	if fired, err := eng.FireThresholdRuleAsync(ctx, "", protocol.AlertRuleQuotaWarn, "qw:1", 99.0, "full"); err != nil || fired {
		t.Fatalf("disabled threshold rule: fired=%v err=%v", fired, err)
	}

	mu.Lock()
	if len(broadcasts) != 1 || broadcasts[0].Type != protocol.BrowserEventAlert || broadcasts[0].CameraID != cam.ID {
		t.Fatalf("unexpected broadcasts: %+v", broadcasts)
	}
	mu.Unlock()

	// 2. Shutdown timeout aborts a hung webhook delivery and rejects async dispatch after Shutdown.
	reqStarted := make(chan struct{}, 1)
	reqCanceled := make(chan struct{}, 1)
	hungSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case reqStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		select {
		case reqCanceled <- struct{}{}:
		default:
		}
	}))
	defer func() {
		hungSrv.CloseClientConnections()
		hungSrv.Close()
	}()

	hungCfg, _ := json.Marshal(WebhookConfig{URL: hungSrv.URL + "/hang"})
	_, err = st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "webhook", Name: "Hung", ConfigJSON: string(hungCfg), Enabled: true})
	if err != nil {
		t.Fatalf("CreateAlertChannel hung: %v", err)
	}
	eng.SetHTTPClient(hungSrv.Client())

	fired, err := eng.FireAsync(ctx, cam.ID, "pi_throttled", "hung:1", "throttled", 0)
	if err != nil || !fired {
		t.Fatalf("FireAsync hung: fired=%v err=%v", fired, err)
	}
	select {
	case <-reqStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for hung webhook request to start")
	}

	shutCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if err := eng.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected Shutdown to return DeadlineExceeded on hung webhook, got %v", err)
	}
	select {
	case <-reqCanceled:
	case <-time.After(time.Second):
		t.Fatal("expected hung webhook request to be canceled when Shutdown timed out")
	}

	// Post-Shutdown FireAsync still records without launching untracked goroutines or panicking.
	if fired, err := eng.FireAsync(ctx, cam.ID, "pi_throttled", "post-shut:1", "after shutdown", 0); err != nil || !fired {
		t.Fatalf("post-Shutdown FireAsync: fired=%v err=%v", fired, err)
	}

	// 3. LastAlertEventTime error propagation when store is closed.
	closedSt, err := store.Open(ctx, filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatalf("store.Open closed: %v", err)
	}
	_ = closedSt.Close()
	closedEng := NewEngine(closedSt, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if fired, err := closedEng.Fire(ctx, "", "pi_overheat", "err:1", "msg", time.Minute); err == nil || fired || !strings.Contains(err.Error(), "check alert cooldown") {
		t.Fatalf("expected check alert cooldown error on closed DB, got fired=%v err=%v", fired, err)
	}
}

func TestSSRFSDialContextDNSValidation(t *testing.T) {
	t.Parallel()

	dialer := &net.Dialer{Timeout: 100 * time.Millisecond}
	ctx := context.Background()

	cases := []struct {
		name    string
		addr    string
		lookup  netIPLookupFunc
		wantErr string
	}{
		{
			name: "private IP via DNS",
			addr: "private.example.test:443",
			lookup: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			},
			wantErr: "blocked non-public destination IP",
		},
		{
			name: "mixed public and private DNS records blocked",
			addr: "mixed.example.test:443",
			lookup: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("192.168.1.10")}, nil
			},
			wantErr: "blocked non-public destination IP",
		},
		{
			name: "empty DNS response rejected",
			addr: "empty.example.test:443",
			lookup: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				return nil, nil
			},
			wantErr: "resolved to no addresses",
		},
		{
			name: "IPv4-mapped IPv6 literal loopback blocked",
			addr: "[::ffff:127.0.0.1]:443",
			lookup: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				t.Fatal("literal IP should not invoke DNS lookup")
				return nil, nil
			},
			wantErr: "blocked non-public destination IP",
		},
		{
			name: "IPv4-mapped IPv6 via DNS blocked",
			addr: "mapped.example.test:443",
			lookup: func(_ context.Context, _, _ string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}, nil
			},
			wantErr: "blocked non-public destination IP",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dialFn := ssrfSafeDialContext(dialer, tc.lookup)
			conn, err := dialFn(ctx, "tcp", tc.addr)
			if conn != nil {
				_ = conn.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("dial(%s) err=%v, want substring %q", tc.addr, err, tc.wantErr)
			}
		})
	}
}

func TestAlertRuleAsyncThresholdEqualityDeliveryTimeoutAndMergeEdgeCases(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "edge-cases.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	eng := NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	defer func() {
		shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_ = eng.Shutdown(shutCtx)
	}()

	// 1. FireRuleAsync suppressed on disabled rule and returns store.ErrNotFound for unknown rule key.
	rule, err := st.GetAlertRule(ctx, string(protocol.AlertRulePrintStarted))
	if err != nil {
		t.Fatalf("GetAlertRule: %v", err)
	}
	rule.Enabled = false
	if _, err := st.UpdateAlertRule(ctx, rule); err != nil {
		t.Fatalf("UpdateAlertRule: %v", err)
	}
	if fired, err := eng.FireRuleAsync(ctx, "", protocol.AlertRulePrintStarted, "dis:1", "disabled"); err != nil || fired {
		t.Fatalf("disabled FireRuleAsync: fired=%v err=%v", fired, err)
	}
	if fired, err := eng.FireRuleAsync(ctx, "", protocol.AlertRuleKey("nonexistent_rule"), "unk:1", "unknown"); !errors.Is(err, store.ErrNotFound) || fired {
		t.Fatalf("unknown FireRuleAsync: fired=%v err=%v, want store.ErrNotFound", fired, err)
	}

	// 2. FireThresholdRuleAsync fires at exact threshold equality (72.0 / 90.0) and suppresses when ThresholdValue == nil.
	if fired, err := eng.FireThresholdRuleAsync(ctx, "", protocol.AlertRulePiOverheat, "eq-oh", 72.0, "exact 72.0"); err != nil || !fired {
		t.Fatalf("exact 72.0 threshold: fired=%v err=%v, want true nil", fired, err)
	}
	if fired, err := eng.FireThresholdRuleAsync(ctx, "", protocol.AlertRuleQuotaWarn, "eq-qw", 90.0, "exact 90.0"); err != nil || !fired {
		t.Fatalf("exact 90.0 threshold: fired=%v err=%v, want true nil", fired, err)
	}
	if fired, err := eng.FireThresholdRuleAsync(ctx, "", protocol.AlertRulePrintFinished, "nil-thresh", 100.0, "non-threshold rule"); err != nil || fired {
		t.Fatalf("non-threshold rule (ThresholdValue==nil): fired=%v err=%v, want false nil", fired, err)
	}

	// 3. deliverAll and SendTest enforce short e.deliveryTimeout against a stalled server
	// without leaking secrets or blocking sibling channels.
	var siblingHits atomic.Int32
	stopSrv := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.HasPrefix(r.URL.Path, "/bot"):
			// Stalled Telegram endpoint; waits until client cancels or test ends.
			select {
			case <-r.Context().Done():
			case <-stopSrv:
			}
		case r.URL.Path == "/sibling":
			siblingHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		close(stopSrv)
		srv.CloseClientConnections()
		srv.Close()
	}()

	botSecret := "555555:STALLED_BOT_SECRET_XYZ"
	stalledCfg, _ := json.Marshal(TelegramConfig{
		BotToken:   botSecret,
		ChatID:     "42",
		APIBaseURL: srv.URL,
	})
	stalledCh, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "telegram", Name: "Stalled TG", ConfigJSON: string(stalledCfg), Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel stalled: %v", err)
	}
	sibCfg, _ := json.Marshal(WebhookConfig{URL: srv.URL + "/sibling"})
	if _, err := st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "webhook", Name: "Fast Sibling", ConfigJSON: string(sibCfg), Enabled: true,
	}); err != nil {
		t.Fatalf("CreateAlertChannel sibling: %v", err)
	}

	eng.SetHTTPClient(srv.Client())
	eng.deliveryTimeout = 60 * time.Millisecond

	// SendTest enforces short deliveryTimeout and never leaks Telegram bot token.
	start := time.Now()
	testErr := eng.SendTest(ctx, stalledCh.ID)
	elapsed := time.Since(start)
	if testErr == nil {
		t.Fatal("expected SendTest to time out against stalled server")
	}
	if elapsed > time.Second {
		t.Fatalf("SendTest did not honor short deliveryTimeout: took %s", elapsed)
	}
	if strings.Contains(testErr.Error(), botSecret) {
		t.Fatalf("SendTest timeout error leaked Telegram bot token: %v", testErr)
	}

	// deliverAll enforces deliveryTimeout on stalled channel while still delivering to sibling channel.
	start = time.Now()
	fired, fireErr := eng.Fire(ctx, "", "print_failed", "timeout-all", "stalled test", 0)
	elapsed = time.Since(start)
	if !fired {
		t.Fatal("expected Fire to record event")
	}
	if fireErr == nil {
		t.Fatal("expected Fire to report timeout error from stalled channel")
	}
	if elapsed > time.Second {
		t.Fatalf("deliverAll did not honor short deliveryTimeout: took %s", elapsed)
	}
	if strings.Contains(fireErr.Error(), botSecret) {
		t.Fatalf("deliverAll error leaked Telegram bot token: %v", fireErr)
	}
	if siblingHits.Load() != 1 {
		t.Fatalf("expected sibling channel delivered despite stalled peer, hits=%d", siblingHits.Load())
	}

	// 4. MergeChannelConfig edge cases: null/empty input, Telegram api_base_url clear/update, webhook HMAC secret rotation.
	tgOrig := `{"bot_token":"123:ORIG_TOK","chat_id":"-1001","api_base_url":"https://proxy.example.com/"}`
	for _, raw := range []json.RawMessage{nil, json.RawMessage(``), json.RawMessage(`   `), json.RawMessage(`null`)} {
		merged, err := MergeChannelConfig("telegram", tgOrig, raw)
		if err != nil {
			t.Fatalf("MergeChannelConfig(%q) failed: %v", string(raw), err)
		}
		var tg TelegramConfig
		_ = json.Unmarshal([]byte(merged), &tg)
		if tg.BotToken != "123:ORIG_TOK" || tg.ChatID != "-1001" || tg.APIBaseURL != "https://proxy.example.com" {
			t.Fatalf("MergeChannelConfig(%q) = %+v", string(raw), tg)
		}
	}

	// Telegram api_base_url update & clear.
	updatedTG, err := MergeChannelConfig("telegram", tgOrig, json.RawMessage(`{"api_base_url":"https://tg2.example.com/"}`))
	if err != nil {
		t.Fatalf("MergeChannelConfig telegram update api_base_url: %v", err)
	}
	var tgUp TelegramConfig
	_ = json.Unmarshal([]byte(updatedTG), &tgUp)
	if tgUp.APIBaseURL != "https://tg2.example.com" || tgUp.BotToken != "123:ORIG_TOK" {
		t.Fatalf("unexpected updated telegram config: %+v", tgUp)
	}
	clearedTG, err := MergeChannelConfig("telegram", updatedTG, json.RawMessage(`{"api_base_url":""}`))
	if err != nil {
		t.Fatalf("MergeChannelConfig telegram clear api_base_url: %v", err)
	}
	var tgClr TelegramConfig
	_ = json.Unmarshal([]byte(clearedTG), &tgClr)
	if tgClr.APIBaseURL != "" || tgClr.BotToken != "123:ORIG_TOK" {
		t.Fatalf("expected cleared api_base_url with preserved bot_token, got %+v", tgClr)
	}

	// Webhook HMAC secret rotation.
	whOrig := `{"url":"https://hooks.example.com/a1","secret":"old-hmac-secret"}`
	rotWH, err := MergeChannelConfig("webhook", whOrig, json.RawMessage(`{"secret":"new-rotated-hmac-secret"}`))
	if err != nil {
		t.Fatalf("MergeChannelConfig webhook rotate secret: %v", err)
	}
	var whRot WebhookConfig
	_ = json.Unmarshal([]byte(rotWH), &whRot)
	if whRot.URL != "https://hooks.example.com/a1" || whRot.Secret != "new-rotated-hmac-secret" {
		t.Fatalf("expected rotated webhook secret, got %+v", whRot)
	}
}
