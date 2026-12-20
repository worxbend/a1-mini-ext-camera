package alerts

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	maxDiscordRunes  = 2000
	maxTelegramRunes = 4096
	maxDrainBytes    = 4096
	alertUserAgent   = "a1cam-backend"
)

// TelegramConfig configures a Telegram Bot API alert channel.
type TelegramConfig struct {
	BotToken   string `json:"bot_token"`
	ChatID     string `json:"chat_id"`
	APIBaseURL string `json:"api_base_url,omitempty"` // defaults to https://api.telegram.org
}

// DiscordConfig configures a Discord incoming webhook alert channel.
type DiscordConfig struct {
	WebhookURL string `json:"webhook_url"`
}

// WebhookConfig configures a generic JSON webhook (with optional HMAC-SHA256 signature).
type WebhookConfig struct {
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

// Engine evaluates cooldowns, records alert events, and delivers notifications.
type Engine struct {
	store      *store.Store
	httpClient *http.Client
	logger     *slog.Logger
	broadcast  func(protocol.BrowserEvent)

	mu sync.Mutex // serializes cooldown check + alert_events insert
}

// NewEngine creates an alerting Engine with SSRF-protected outbound HTTP delivery.
func NewEngine(st *store.Store, logger *slog.Logger, broadcast func(protocol.BrowserEvent)) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		store:      st,
		httpClient: newSSRFSafeHTTPClient(),
		logger:     logger,
		broadcast:  broadcast,
	}
}

// SetHTTPClient replaces the outbound HTTP client (primarily for unit tests against httptest servers).
func (e *Engine) SetHTTPClient(client *http.Client) {
	if client == nil {
		return
	}
	e.httpClient = client
}

func newSSRFSafeHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           ssrfSafeDialContext(dialer),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("alert webhook redirects are not allowed")
		},
	}
}

func ssrfSafeDialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid target address: %w", err)
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if isBlockedIP(ip) {
				return nil, fmt.Errorf("blocked non-public destination IP")
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		}

		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("destination hostname resolved to no addresses")
		}
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return nil, fmt.Errorf("blocked non-public destination IP")
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
}

func isBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	u := ip.Unmap()
	return u.IsLoopback() ||
		u.IsPrivate() ||
		u.IsLinkLocalUnicast() ||
		u.IsLinkLocalMulticast() ||
		u.IsMulticast() ||
		u.IsUnspecified()
}

func validateHTTPURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("url scheme must be http or https")
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return nil, errors.New("url must include a valid host")
	}
	return u, nil
}

func validateTelegramBotToken(token string) error {
	if token == "" {
		return errors.New("telegram bot_token is required")
	}
	for _, r := range token {
		if unicode.IsSpace(r) || r < 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '?' || r == '#' || r == '@' {
			return errors.New("telegram bot_token contains invalid characters")
		}
	}
	return nil
}

// ValidateChannelConfig validates the kind and JSON configuration of an alert channel.
func ValidateChannelConfig(kind, cfgJSON string) error {
	switch kind {
	case string(protocol.AlertChannelTelegram):
		var c TelegramConfig
		if err := json.Unmarshal([]byte(cfgJSON), &c); err != nil {
			return fmt.Errorf("invalid telegram config: %w", err)
		}
		if err := validateTelegramBotToken(c.BotToken); err != nil {
			return err
		}
		if strings.TrimSpace(c.ChatID) == "" {
			return errors.New("telegram requires chat_id")
		}
		if strings.TrimSpace(c.APIBaseURL) != "" {
			if _, err := validateHTTPURL(c.APIBaseURL); err != nil {
				return fmt.Errorf("invalid telegram api_base_url: %w", err)
			}
		}
	case string(protocol.AlertChannelDiscord):
		var c DiscordConfig
		if err := json.Unmarshal([]byte(cfgJSON), &c); err != nil {
			return fmt.Errorf("invalid discord config: %w", err)
		}
		if _, err := validateHTTPURL(c.WebhookURL); err != nil {
			return fmt.Errorf("discord requires a valid webhook_url: %w", err)
		}
	case string(protocol.AlertChannelWebhook):
		var c WebhookConfig
		if err := json.Unmarshal([]byte(cfgJSON), &c); err != nil {
			return fmt.Errorf("invalid webhook config: %w", err)
		}
		if _, err := validateHTTPURL(c.URL); err != nil {
			return fmt.Errorf("webhook requires a valid url: %w", err)
		}
	default:
		return fmt.Errorf("unsupported channel kind %q (expected telegram, discord, or webhook)", kind)
	}
	return nil
}

// RedactChannelConfig returns a non-secret summary suitable for API responses without exposing tokens or secrets.
func RedactChannelConfig(kind, configJSON string) protocol.AlertChannelConfigSummary {
	switch kind {
	case string(protocol.AlertChannelTelegram):
		var c TelegramConfig
		if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
			return protocol.AlertChannelConfigSummary{}
		}
		hasTok := strings.TrimSpace(c.BotToken) != ""
		return protocol.AlertChannelConfigSummary{
			ChatID:      strings.TrimSpace(c.ChatID),
			APIBaseURL:  strings.TrimSpace(c.APIBaseURL),
			HasBotToken: hasTok,
			HasSecret:   hasTok,
		}
	case string(protocol.AlertChannelDiscord):
		var c DiscordConfig
		if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
			return protocol.AlertChannelConfigSummary{}
		}
		host := ""
		if u, err := url.Parse(strings.TrimSpace(c.WebhookURL)); err == nil {
			host = u.Host
		}
		hasURL := strings.TrimSpace(c.WebhookURL) != ""
		return protocol.AlertChannelConfigSummary{
			WebhookHost:   host,
			HasWebhookURL: hasURL,
			HasSecret:     hasURL,
		}
	case string(protocol.AlertChannelWebhook):
		var c WebhookConfig
		if err := json.Unmarshal([]byte(configJSON), &c); err != nil {
			return protocol.AlertChannelConfigSummary{}
		}
		host := ""
		if u, err := url.Parse(strings.TrimSpace(c.URL)); err == nil {
			host = u.Host
		}
		return protocol.AlertChannelConfigSummary{
			WebhookHost:   host,
			HasWebhookURL: strings.TrimSpace(c.URL) != "",
			HasSecret:     strings.TrimSpace(c.Secret) != "",
		}
	default:
		return protocol.AlertChannelConfigSummary{}
	}
}

func isSecretSentinel(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	upper := strings.ToUpper(trimmed)
	if upper == "[REDACTED]" || upper == "REDACTED" {
		return true
	}
	for _, r := range trimmed {
		if r != '*' && r != '•' && r != '●' {
			return false
		}
	}
	return true
}

// MergeChannelConfig merges a partial incoming config JSON onto existingJSON, preserving stored secrets
// whenever incoming secret fields are omitted, empty, or masked sentinels, then validates the merged result.
func MergeChannelConfig(kind, existingJSON string, incomingRaw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(incomingRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if err := ValidateChannelConfig(kind, existingJSON); err != nil {
			return "", err
		}
		return existingJSON, nil
	}

	switch kind {
	case string(protocol.AlertChannelTelegram):
		var cur TelegramConfig
		_ = json.Unmarshal([]byte(existingJSON), &cur)
		var inc struct {
			BotToken   *string `json:"bot_token"`
			ChatID     *string `json:"chat_id"`
			APIBaseURL *string `json:"api_base_url"`
		}
		if err := json.Unmarshal(trimmed, &inc); err != nil {
			return "", fmt.Errorf("invalid telegram config: %w", err)
		}
		if inc.BotToken != nil && !isSecretSentinel(*inc.BotToken) {
			cur.BotToken = *inc.BotToken
		}
		if inc.ChatID != nil {
			cur.ChatID = strings.TrimSpace(*inc.ChatID)
		}
		if inc.APIBaseURL != nil {
			cur.APIBaseURL = strings.TrimSpace(*inc.APIBaseURL)
		}
		merged, err := json.Marshal(cur)
		if err != nil {
			return "", err
		}
		if err := ValidateChannelConfig(kind, string(merged)); err != nil {
			return "", err
		}
		return string(merged), nil

	case string(protocol.AlertChannelDiscord):
		var cur DiscordConfig
		_ = json.Unmarshal([]byte(existingJSON), &cur)
		var inc struct {
			WebhookURL *string `json:"webhook_url"`
		}
		if err := json.Unmarshal(trimmed, &inc); err != nil {
			return "", fmt.Errorf("invalid discord config: %w", err)
		}
		if inc.WebhookURL != nil && !isSecretSentinel(*inc.WebhookURL) {
			cur.WebhookURL = strings.TrimSpace(*inc.WebhookURL)
		}
		merged, err := json.Marshal(cur)
		if err != nil {
			return "", err
		}
		if err := ValidateChannelConfig(kind, string(merged)); err != nil {
			return "", err
		}
		return string(merged), nil

	case string(protocol.AlertChannelWebhook):
		var cur WebhookConfig
		_ = json.Unmarshal([]byte(existingJSON), &cur)
		var inc struct {
			URL    *string `json:"url"`
			Secret *string `json:"secret"`
		}
		if err := json.Unmarshal(trimmed, &inc); err != nil {
			return "", fmt.Errorf("invalid webhook config: %w", err)
		}
		if inc.URL != nil && !isSecretSentinel(*inc.URL) {
			cur.URL = strings.TrimSpace(*inc.URL)
		}
		if inc.Secret != nil && !isSecretSentinel(*inc.Secret) {
			cur.Secret = *inc.Secret
		}
		merged, err := json.Marshal(cur)
		if err != nil {
			return "", err
		}
		if err := ValidateChannelConfig(kind, string(merged)); err != nil {
			return "", err
		}
		return string(merged), nil

	default:
		return "", fmt.Errorf("unsupported channel kind %q", kind)
	}
}

// GetRule loads a configurable alert rule from SQLite.
func (e *Engine) GetRule(ctx context.Context, ruleKey protocol.AlertRuleKey) (store.AlertRule, error) {
	return e.store.GetAlertRule(ctx, string(ruleKey))
}

// FireRule checks enablement and cooldown for ruleKey in SQLite before firing the alert.
func (e *Engine) FireRule(ctx context.Context, cameraID string, ruleKey protocol.AlertRuleKey, dedupeKey, message string) (bool, error) {
	rule, err := e.store.GetAlertRule(ctx, string(ruleKey))
	if err != nil {
		return false, err
	}
	if !rule.Enabled {
		return false, nil
	}
	cooldown := time.Duration(rule.CooldownSec) * time.Second
	return e.Fire(ctx, cameraID, string(ruleKey), dedupeKey, message, cooldown)
}

// Fire deduplicates via cooldown, persists an alert_event, broadcasts to WebUI, and notifies all enabled channels.
func (e *Engine) Fire(ctx context.Context, cameraID, ruleKey, dedupeKey, message string, cooldown time.Duration) (bool, error) {
	e.mu.Lock()
	if cooldown > 0 && dedupeKey != "" {
		last, err := e.store.LastAlertEventTime(ctx, dedupeKey)
		if err == nil && !last.IsZero() && time.Since(last) < cooldown {
			e.mu.Unlock()
			return false, nil
		}
	}

	ev, err := e.store.RecordAlertEvent(ctx, store.AlertEvent{
		CameraID:  cameraID,
		RuleKey:   ruleKey,
		DedupeKey: dedupeKey,
		Message:   message,
	})
	e.mu.Unlock()
	if err != nil {
		return false, fmt.Errorf("record alert event: %w", err)
	}

	if e.broadcast != nil {
		e.broadcast(protocol.BrowserEvent{
			Type:      protocol.BrowserEventAlert,
			CameraID:  cameraID,
			Timestamp: ev.CreatedAt,
			Payload:   ev,
		})
	}

	channels, err := e.store.ListAlertChannels(ctx)
	if err != nil {
		return true, err
	}

	var errs []error
	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		if err := e.deliver(ctx, ch, ev); err != nil {
			e.logger.Warn("alert delivery failed", "channel", ch.Name, "kind", ch.Kind, "error", err)
			errs = append(errs, err)
		}
	}
	return true, errors.Join(errs...)
}

// SendTest delivers a test notification to one specific channel without cooldown throttling.
func (e *Engine) SendTest(ctx context.Context, channelID string) error {
	ch, err := e.store.GetAlertChannel(ctx, channelID)
	if err != nil {
		return err
	}
	ev := store.AlertEvent{
		ID:        "test",
		RuleKey:   "test",
		DedupeKey: "test",
		Message:   "A1 Mini External Camera: test alert delivery succeeded.",
		CreatedAt: time.Now().UTC(),
	}
	return e.deliver(ctx, ch, ev)
}

func (e *Engine) deliver(ctx context.Context, ch store.AlertChannel, ev store.AlertEvent) error {
	switch ch.Kind {
	case string(protocol.AlertChannelTelegram):
		var c TelegramConfig
		if err := json.Unmarshal([]byte(ch.ConfigJSON), &c); err != nil {
			return err
		}
		base := strings.TrimRight(strings.TrimSpace(c.APIBaseURL), "/")
		if base == "" {
			base = "https://api.telegram.org"
		}
		endpoint := fmt.Sprintf("%s/bot%s/sendMessage", base, c.BotToken)
		body, err := json.Marshal(map[string]any{
			"chat_id": c.ChatID,
			"text":    truncateRunes(fmt.Sprintf("[%s] %s", ev.RuleKey, ev.Message), maxTelegramRunes),
		})
		if err != nil {
			return fmt.Errorf("marshal telegram payload: %w", err)
		}
		return e.postJSON(ctx, endpoint, body, "")

	case string(protocol.AlertChannelDiscord):
		var c DiscordConfig
		if err := json.Unmarshal([]byte(ch.ConfigJSON), &c); err != nil {
			return err
		}
		body, err := json.Marshal(map[string]any{
			"content":          truncateRunes(fmt.Sprintf("**[%s]** %s", ev.RuleKey, ev.Message), maxDiscordRunes),
			"allowed_mentions": map[string]any{"parse": []string{}},
		})
		if err != nil {
			return fmt.Errorf("marshal discord payload: %w", err)
		}
		return e.postJSON(ctx, c.WebhookURL, body, "")

	case string(protocol.AlertChannelWebhook):
		var c WebhookConfig
		if err := json.Unmarshal([]byte(ch.ConfigJSON), &c); err != nil {
			return err
		}
		body, err := json.Marshal(map[string]any{
			"id":         ev.ID,
			"dedupe_key": ev.DedupeKey,
			"event":      ev.RuleKey,
			"camera_id":  ev.CameraID,
			"message":    ev.Message,
			"ts":         ev.CreatedAt.Format(time.RFC3339),
		})
		if err != nil {
			return fmt.Errorf("marshal webhook payload: %w", err)
		}
		sig := ""
		if c.Secret != "" {
			mac := hmac.New(sha256.New, []byte(c.Secret))
			mac.Write(body)
			sig = "sha256=" + hex.EncodeToString(mac.Sum(nil))
		}
		return e.postJSON(ctx, c.URL, body, sig)

	default:
		return fmt.Errorf("unknown alert channel kind %q", ch.Kind)
	}
}

func (e *Engine) postJSON(ctx context.Context, endpoint string, body []byte, signature string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return sanitizeHTTPError(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", alertUserAgent)
	if signature != "" {
		req.Header.Set("X-A1Cam-Signature", signature)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return sanitizeHTTPError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("alert webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func sanitizeHTTPError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("alert HTTP %s failed: %w", strings.ToUpper(urlErr.Op), urlErr.Err)
	}
	return errors.New("alert HTTP request failed")
}

func truncateRunes(s string, maxLen int) string {
	if maxLen <= 0 || utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxLen])
}
