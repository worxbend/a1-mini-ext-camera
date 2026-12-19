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
	"net/http"
	"strings"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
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
}

// NewEngine creates an alerting Engine.
func NewEngine(st *store.Store, logger *slog.Logger, broadcast func(protocol.BrowserEvent)) *Engine {
	return &Engine{
		store:      st,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		logger:     logger,
		broadcast:  broadcast,
	}
}

// ValidateChannelConfig validates the kind and JSON configuration of an alert channel.
func ValidateChannelConfig(kind, cfgJSON string) error {
	switch kind {
	case "telegram":
		var c TelegramConfig
		if err := json.Unmarshal([]byte(cfgJSON), &c); err != nil {
			return fmt.Errorf("invalid telegram config: %w", err)
		}
		if strings.TrimSpace(c.BotToken) == "" || strings.TrimSpace(c.ChatID) == "" {
			return errors.New("telegram requires bot_token and chat_id")
		}
	case "discord":
		var c DiscordConfig
		if err := json.Unmarshal([]byte(cfgJSON), &c); err != nil {
			return fmt.Errorf("invalid discord config: %w", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(c.WebhookURL), "http") {
			return errors.New("discord requires a valid webhook_url")
		}
	case "webhook":
		var c WebhookConfig
		if err := json.Unmarshal([]byte(cfgJSON), &c); err != nil {
			return fmt.Errorf("invalid webhook config: %w", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(c.URL), "http") {
			return errors.New("webhook requires a valid url")
		}
	default:
		return fmt.Errorf("unsupported channel kind %q (expected telegram, discord, or webhook)", kind)
	}
	return nil
}

// Fire deduplicates via cooldown, persists an alert_event, broadcasts to WebUI, and notifies all enabled channels.
func (e *Engine) Fire(ctx context.Context, cameraID, ruleKey, dedupeKey, message string, cooldown time.Duration) (bool, error) {
	if cooldown > 0 && dedupeKey != "" {
		last, err := e.store.LastAlertEventTime(ctx, dedupeKey)
		if err == nil && !last.IsZero() && time.Since(last) < cooldown {
			return false, nil
		}
	}

	ev, err := e.store.RecordAlertEvent(ctx, store.AlertEvent{
		CameraID:  cameraID,
		RuleKey:   ruleKey,
		DedupeKey: dedupeKey,
		Message:   message,
	})
	if err != nil {
		return false, fmt.Errorf("record alert event: %w", err)
	}

	if e.broadcast != nil {
		e.broadcast(protocol.BrowserEvent{
			Type:      "alert",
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
	case "telegram":
		var c TelegramConfig
		if err := json.Unmarshal([]byte(ch.ConfigJSON), &c); err != nil {
			return err
		}
		base := strings.TrimRight(c.APIBaseURL, "/")
		if base == "" {
			base = "https://api.telegram.org"
		}
		endpoint := fmt.Sprintf("%s/bot%s/sendMessage", base, c.BotToken)
		body, _ := json.Marshal(map[string]any{
			"chat_id": c.ChatID,
			"text":    fmt.Sprintf("[%s] %s", ev.RuleKey, ev.Message),
		})
		return e.postJSON(ctx, endpoint, body, "")

	case "discord":
		var c DiscordConfig
		if err := json.Unmarshal([]byte(ch.ConfigJSON), &c); err != nil {
			return err
		}
		body, _ := json.Marshal(map[string]any{
			"content": fmt.Sprintf("**[%s]** %s", ev.RuleKey, ev.Message),
		})
		return e.postJSON(ctx, c.WebhookURL, body, "")

	case "webhook":
		var c WebhookConfig
		if err := json.Unmarshal([]byte(ch.ConfigJSON), &c); err != nil {
			return err
		}
		body, _ := json.Marshal(map[string]any{
			"event":     ev.RuleKey,
			"camera_id": ev.CameraID,
			"message":   ev.Message,
			"ts":        ev.CreatedAt.Format(time.RFC3339),
		})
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
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if signature != "" {
		req.Header.Set("X-A1Cam-Signature", signature)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}
