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
	"unicode/utf8"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	maxDiscordRunes         = 2000
	maxTelegramRunes        = 4096
	maxDrainBytes           = 4096
	alertUserAgent          = "a1cam-backend"
	defaultDeliveryTimeout  = 10 * time.Second
	maxConcurrentDeliveries = 8
	maxAsyncDispatches      = 16
)

var blockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"),
}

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
	store           *store.Store
	httpClient      *http.Client
	deliveryTimeout time.Duration
	logger          *slog.Logger
	broadcast       func(protocol.BrowserEvent)

	mu sync.Mutex // serializes cooldown check + alert_events insert

	workCtx      context.Context
	workCancel   context.CancelFunc
	asyncMu      sync.Mutex
	shuttingDown bool
	asyncWG      sync.WaitGroup
	asyncSem     chan struct{}
}

// NewEngine creates an alerting Engine with SSRF-protected outbound HTTP delivery.
func NewEngine(st *store.Store, logger *slog.Logger, broadcast func(protocol.BrowserEvent)) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	workCtx, workCancel := context.WithCancel(context.Background())
	return &Engine{
		store:           st,
		httpClient:      newSSRFSafeHTTPClient(),
		deliveryTimeout: defaultDeliveryTimeout,
		logger:          logger,
		broadcast:       broadcast,
		workCtx:         workCtx,
		workCancel:      workCancel,
		asyncSem:        make(chan struct{}, maxAsyncDispatches),
	}
}

// SetHTTPClient replaces the outbound HTTP client (primarily for unit tests against httptest servers).
func (e *Engine) SetHTTPClient(client *http.Client) {
	if client == nil {
		return
	}
	e.httpClient = client
}

// Shutdown stops accepting new asynchronous alert deliveries and drains in-flight deliveries until ctx expires.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.asyncMu.Lock()
	e.shuttingDown = true
	e.asyncMu.Unlock()

	done := make(chan struct{})
	go func() {
		e.asyncWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		e.workCancel()
		return nil
	case <-ctx.Done():
		e.workCancel()
		<-done
		return ctx.Err()
	}
}

type netIPLookupFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

func newSSRFSafeHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           ssrfSafeDialContext(dialer, nil),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:   defaultDeliveryTimeout,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("alert webhook redirects are not allowed")
		},
	}
}

func ssrfSafeDialContext(dialer *net.Dialer, lookupNetIP netIPLookupFunc) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if lookupNetIP == nil {
		lookupNetIP = net.DefaultResolver.LookupNetIP
	}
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

		ips, err := lookupNetIP(ctx, "ip", host)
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
	if u.IsLoopback() ||
		u.IsPrivate() ||
		u.IsLinkLocalUnicast() ||
		u.IsLinkLocalMulticast() ||
		u.IsMulticast() ||
		u.IsUnspecified() {
		return true
	}
	for _, pfx := range blockedIPPrefixes {
		if pfx.Contains(u) {
			return true
		}
	}
	return false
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
	if u.User != nil {
		return nil, errors.New("url must not contain userinfo")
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
	for i := 0; i < len(token); i++ {
		c := token[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != ':' && c != '_' && c != '-' {
			return errors.New("telegram bot_token contains invalid characters")
		}
	}
	return nil
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra struct{}
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

// NormalizeAndValidateChannelConfig validates and canonicalizes a channel's JSON config by
// trimming string fields and re-marshaling the typed config struct.
func NormalizeAndValidateChannelConfig(kind, cfgJSON string) (string, error) {
	switch kind {
	case string(protocol.AlertChannelTelegram):
		var c TelegramConfig
		if err := decodeStrictJSON([]byte(cfgJSON), &c); err != nil {
			return "", fmt.Errorf("invalid telegram config: %w", err)
		}
		c.BotToken = strings.TrimSpace(c.BotToken)
		c.ChatID = strings.TrimSpace(c.ChatID)
		c.APIBaseURL = strings.TrimRight(strings.TrimSpace(c.APIBaseURL), "/")
		if err := validateTelegramBotToken(c.BotToken); err != nil {
			return "", err
		}
		if c.ChatID == "" {
			return "", errors.New("telegram requires chat_id")
		}
		if c.APIBaseURL != "" {
			u, err := validateHTTPURL(c.APIBaseURL)
			if err != nil {
				return "", fmt.Errorf("invalid telegram api_base_url: %w", err)
			}
			if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
				return "", errors.New("invalid telegram api_base_url: query and fragment are not allowed")
			}
		}
		b, err := json.Marshal(c)
		if err != nil {
			return "", err
		}
		return string(b), nil

	case string(protocol.AlertChannelDiscord):
		var c DiscordConfig
		if err := decodeStrictJSON([]byte(cfgJSON), &c); err != nil {
			return "", fmt.Errorf("invalid discord config: %w", err)
		}
		c.WebhookURL = strings.TrimSpace(c.WebhookURL)
		if _, err := validateHTTPURL(c.WebhookURL); err != nil {
			return "", fmt.Errorf("discord requires a valid webhook_url: %w", err)
		}
		b, err := json.Marshal(c)
		if err != nil {
			return "", err
		}
		return string(b), nil

	case string(protocol.AlertChannelWebhook):
		var c WebhookConfig
		if err := decodeStrictJSON([]byte(cfgJSON), &c); err != nil {
			return "", fmt.Errorf("invalid webhook config: %w", err)
		}
		c.URL = strings.TrimSpace(c.URL)
		if strings.TrimSpace(c.Secret) == "" {
			c.Secret = ""
		}
		if _, err := validateHTTPURL(c.URL); err != nil {
			return "", fmt.Errorf("webhook requires a valid url: %w", err)
		}
		b, err := json.Marshal(c)
		if err != nil {
			return "", err
		}
		return string(b), nil

	default:
		return "", fmt.Errorf("unsupported channel kind %q (expected telegram, discord, or webhook)", kind)
	}
}

// ValidateChannelConfig validates the kind and JSON configuration of an alert channel.
func ValidateChannelConfig(kind, cfgJSON string) error {
	_, err := NormalizeAndValidateChannelConfig(kind, cfgJSON)
	return err
}

func sanitizeBaseURLOrigin(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + u.Host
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
			APIBaseURL:  sanitizeBaseURLOrigin(c.APIBaseURL),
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
// whenever incoming secret fields are omitted, empty, or masked sentinels (unless clear_secret is true
// for generic webhooks), then normalizes and validates the merged result.
func MergeChannelConfig(kind, existingJSON string, incomingRaw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(incomingRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return NormalizeAndValidateChannelConfig(kind, existingJSON)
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
		if err := decodeStrictJSON(trimmed, &inc); err != nil {
			return "", fmt.Errorf("invalid telegram config: %w", err)
		}
		if inc.BotToken != nil && !isSecretSentinel(*inc.BotToken) {
			cur.BotToken = strings.TrimSpace(*inc.BotToken)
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
		return NormalizeAndValidateChannelConfig(kind, string(merged))

	case string(protocol.AlertChannelDiscord):
		var cur DiscordConfig
		_ = json.Unmarshal([]byte(existingJSON), &cur)
		var inc struct {
			WebhookURL *string `json:"webhook_url"`
		}
		if err := decodeStrictJSON(trimmed, &inc); err != nil {
			return "", fmt.Errorf("invalid discord config: %w", err)
		}
		if inc.WebhookURL != nil && !isSecretSentinel(*inc.WebhookURL) {
			cur.WebhookURL = strings.TrimSpace(*inc.WebhookURL)
		}
		merged, err := json.Marshal(cur)
		if err != nil {
			return "", err
		}
		return NormalizeAndValidateChannelConfig(kind, string(merged))

	case string(protocol.AlertChannelWebhook):
		var cur WebhookConfig
		_ = json.Unmarshal([]byte(existingJSON), &cur)
		var inc struct {
			URL         *string `json:"url"`
			Secret      *string `json:"secret"`
			ClearSecret bool    `json:"clear_secret"`
		}
		if err := decodeStrictJSON(trimmed, &inc); err != nil {
			return "", fmt.Errorf("invalid webhook config: %w", err)
		}
		if inc.URL != nil && !isSecretSentinel(*inc.URL) {
			cur.URL = strings.TrimSpace(*inc.URL)
		}
		if inc.ClearSecret {
			cur.Secret = ""
		} else if inc.Secret != nil && !isSecretSentinel(*inc.Secret) {
			cur.Secret = *inc.Secret
		}
		merged, err := json.Marshal(cur)
		if err != nil {
			return "", err
		}
		return NormalizeAndValidateChannelConfig(kind, string(merged))

	default:
		return "", fmt.Errorf("unsupported channel kind %q", kind)
	}
}

// GetRule loads a configurable alert rule from SQLite.
func (e *Engine) GetRule(ctx context.Context, ruleKey protocol.AlertRuleKey) (store.AlertRule, error) {
	return e.store.GetAlertRule(ctx, string(ruleKey))
}

// FireRule checks enablement and cooldown for ruleKey in SQLite before firing the alert synchronously.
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

// FireRuleAsync checks enablement, cooldown, persists the alert_event, and broadcasts to WebUI synchronously,
// then dispatches outbound webhook deliveries asynchronously on a bounded worker pool drained by Shutdown.
func (e *Engine) FireRuleAsync(ctx context.Context, cameraID string, ruleKey protocol.AlertRuleKey, dedupeKey, message string) (bool, error) {
	rule, err := e.store.GetAlertRule(ctx, string(ruleKey))
	if err != nil {
		return false, err
	}
	if !rule.Enabled {
		return false, nil
	}
	cooldown := time.Duration(rule.CooldownSec) * time.Second
	return e.FireAsync(ctx, cameraID, string(ruleKey), dedupeKey, message, cooldown)
}

// FireThresholdRuleAsync loads ruleKey once, enforces rule.Enabled and rule.ThresholdValue,
// and dispatches asynchronously with rule.CooldownSec.
func (e *Engine) FireThresholdRuleAsync(ctx context.Context, cameraID string, ruleKey protocol.AlertRuleKey, dedupeKey string, observedValue float64, message string) (bool, error) {
	rule, err := e.store.GetAlertRule(ctx, string(ruleKey))
	if err != nil {
		return false, err
	}
	if !rule.Enabled {
		return false, nil
	}
	if rule.ThresholdValue == nil || !(observedValue >= *rule.ThresholdValue) {
		return false, nil
	}
	cooldown := time.Duration(rule.CooldownSec) * time.Second
	return e.FireAsync(ctx, cameraID, string(ruleKey), dedupeKey, message, cooldown)
}

// Fire deduplicates via cooldown, persists an alert_event, broadcasts to WebUI, and notifies all enabled channels concurrently.
func (e *Engine) Fire(ctx context.Context, cameraID, ruleKey, dedupeKey, message string, cooldown time.Duration) (bool, error) {
	ev, channels, fired, err := e.recordAndPrepare(ctx, cameraID, ruleKey, dedupeKey, message, cooldown)
	if !fired || err != nil {
		return fired, err
	}
	return true, e.deliverAll(ctx, channels, ev)
}

// FireAsync deduplicates via cooldown, persists an alert_event, and broadcasts to WebUI synchronously,
// then dispatches outbound channel deliveries asynchronously.
func (e *Engine) FireAsync(ctx context.Context, cameraID, ruleKey, dedupeKey, message string, cooldown time.Duration) (bool, error) {
	ev, channels, fired, err := e.recordAndPrepare(ctx, cameraID, ruleKey, dedupeKey, message, cooldown)
	if !fired || err != nil {
		return fired, err
	}
	if len(channels) == 0 {
		return true, nil
	}

	e.asyncMu.Lock()
	if e.shuttingDown {
		e.asyncMu.Unlock()
		return true, nil
	}
	e.asyncWG.Add(1)
	e.asyncMu.Unlock()

	go func() {
		defer e.asyncWG.Done()
		select {
		case e.asyncSem <- struct{}{}:
			defer func() { <-e.asyncSem }()
		case <-e.workCtx.Done():
			return
		}
		_ = e.deliverAll(e.workCtx, channels, ev)
	}()
	return true, nil
}

func (e *Engine) recordAndPrepare(ctx context.Context, cameraID, ruleKey, dedupeKey, message string, cooldown time.Duration) (store.AlertEvent, []store.AlertChannel, bool, error) {
	e.mu.Lock()
	if cooldown > 0 && dedupeKey != "" {
		last, err := e.store.LastAlertEventTime(ctx, dedupeKey)
		if err != nil {
			e.mu.Unlock()
			return store.AlertEvent{}, nil, false, fmt.Errorf("check alert cooldown: %w", err)
		}
		if !last.IsZero() && time.Since(last) < cooldown {
			e.mu.Unlock()
			return store.AlertEvent{}, nil, false, nil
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
		return store.AlertEvent{}, nil, false, fmt.Errorf("record alert event: %w", err)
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
		return ev, nil, true, err
	}
	enabled := make([]store.AlertChannel, 0, len(channels))
	for _, ch := range channels {
		if ch.Enabled {
			enabled = append(enabled, ch)
		}
	}
	return ev, enabled, true, nil
}

func (e *Engine) deliverAll(ctx context.Context, channels []store.AlertChannel, ev store.AlertEvent) error {
	if len(channels) == 0 {
		return nil
	}
	timeout := e.deliveryTimeout
	if timeout <= 0 {
		timeout = defaultDeliveryTimeout
	}

	sem := make(chan struct{}, maxConcurrentDeliveries)
	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
		errs  []error
	)

	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		ch := ch
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errMu.Lock()
				errs = append(errs, ctx.Err())
				errMu.Unlock()
				return
			}

			dCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := e.deliver(dCtx, ch, ev); err != nil {
				e.logger.Warn("alert delivery failed", "channel", ch.Name, "kind", ch.Kind, "error", err)
				errMu.Lock()
				errs = append(errs, err)
				errMu.Unlock()
			}
		}()
	}

	wg.Wait()
	return errors.Join(errs...)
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
	timeout := e.deliveryTimeout
	if timeout <= 0 {
		timeout = defaultDeliveryTimeout
	}
	dCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return e.deliver(dCtx, ch, ev)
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
		endpoint := fmt.Sprintf("%s/bot%s/sendMessage", base, strings.TrimSpace(c.BotToken))
		body, err := json.Marshal(map[string]any{
			"chat_id": strings.TrimSpace(c.ChatID),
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
		return e.postJSON(ctx, strings.TrimSpace(c.WebhookURL), body, "")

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
		return e.postJSON(ctx, strings.TrimSpace(c.URL), body, sig)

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
