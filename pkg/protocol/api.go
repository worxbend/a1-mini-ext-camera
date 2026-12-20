package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

// FrameResultStatus identifies the outcome of an edge capture_frame request.
type FrameResultStatus string

const (
	FrameResultUploaded      FrameResultStatus = "uploaded"
	FrameResultBusyStreaming FrameResultStatus = "busy_streaming"
	FrameResultError         FrameResultStatus = "error"
)

// Validate checks that s is a supported frame capture result status.
func (s FrameResultStatus) Validate() error {
	switch s {
	case FrameResultUploaded, FrameResultBusyStreaming, FrameResultError:
		return nil
	default:
		return fmt.Errorf("invalid frame result status %q", s)
	}
}

// Validate checks that p carries a valid frame result status and well-formed detail text.
func (p FrameResultPayload) Validate() error {
	if err := p.Status.Validate(); err != nil {
		return err
	}
	if strings.ContainsRune(p.Detail, '\x00') {
		return errors.New("frame result detail contains null byte")
	}
	return nil
}

// BrowserEventType identifies the event type sent over /ws/v1/events.
type BrowserEventType string

const (
	BrowserEventCameraStatus    BrowserEventType = "camera_status"
	BrowserEventTelemetry       BrowserEventType = "telemetry"
	BrowserEventPrinterState    BrowserEventType = "printer_state"
	BrowserEventMediaCreated    BrowserEventType = "media_created"
	BrowserEventMediaDeleted    BrowserEventType = "media_deleted"
	BrowserEventAlert           BrowserEventType = "alert"
	BrowserEventTimelapseStatus BrowserEventType = "timelapse_status"
)

// AlertChannelKind identifies a supported outbound alert provider.
type AlertChannelKind string

const (
	AlertChannelTelegram AlertChannelKind = "telegram"
	AlertChannelDiscord  AlertChannelKind = "discord"
	AlertChannelWebhook  AlertChannelKind = "webhook"
)

// Validate checks that k is one of the supported alert channel kinds.
func (k AlertChannelKind) Validate() error {
	switch k {
	case AlertChannelTelegram, AlertChannelDiscord, AlertChannelWebhook:
		return nil
	default:
		return fmt.Errorf("unsupported alert channel kind %q", k)
	}
}

// AlertRuleKey identifies a built-in alert rule.
type AlertRuleKey string

const (
	AlertRulePrintStarted  AlertRuleKey = "print_started"
	AlertRulePrintFinished AlertRuleKey = "print_finished"
	AlertRulePrintFailed   AlertRuleKey = "print_failed"
	AlertRulePiOverheat    AlertRuleKey = "pi_overheat"
	AlertRulePiThrottled   AlertRuleKey = "pi_throttled"
	AlertRuleCameraOnline  AlertRuleKey = "camera_online"
	AlertRuleCameraOffline AlertRuleKey = "camera_offline"
	AlertRuleQuotaWarn     AlertRuleKey = "quota_warn"
)

// Validate checks that k is one of the 8 built-in alert rule keys.
func (k AlertRuleKey) Validate() error {
	switch k {
	case AlertRulePrintStarted,
		AlertRulePrintFinished,
		AlertRulePrintFailed,
		AlertRulePiOverheat,
		AlertRulePiThrottled,
		AlertRuleCameraOnline,
		AlertRuleCameraOffline,
		AlertRuleQuotaWarn:
		return nil
	default:
		return fmt.Errorf("unknown alert rule key %q", k)
	}
}

// SupportsThreshold reports whether k accepts a numeric threshold_value.
func (k AlertRuleKey) SupportsThreshold() bool {
	return k == AlertRuleQuotaWarn || k == AlertRulePiOverheat
}

// ValidateThreshold validates a threshold_value for rule key k.
func (k AlertRuleKey) ValidateThreshold(v float64) error {
	if err := k.Validate(); err != nil {
		return err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("invalid threshold_value %v (must be finite)", v)
	}
	switch k {
	case AlertRuleQuotaWarn:
		if v < 1 || v > 100 {
			return fmt.Errorf("invalid threshold_value %v for %s (must be 1..100)", v, k)
		}
		return nil
	case AlertRulePiOverheat:
		if v < 40 || v > 100 {
			return fmt.Errorf("invalid threshold_value %v for %s (must be 40..100)", v, k)
		}
		return nil
	default:
		return fmt.Errorf("alert rule %q does not support threshold_value", k)
	}
}

// AlertChannelConfigSummary exposes non-secret metadata for an alert channel without leaking credentials.
type AlertChannelConfigSummary struct {
	ChatID        string `json:"chat_id,omitempty"`
	APIBaseURL    string `json:"api_base_url,omitempty"`
	HasBotToken   bool   `json:"has_bot_token,omitempty"`
	WebhookHost   string `json:"webhook_host,omitempty"`
	HasWebhookURL bool   `json:"has_webhook_url,omitempty"`
	HasSecret     bool   `json:"has_secret,omitempty"`
}

// AlertChannelView is the redacted API representation of an alert channel (never includes raw config_json).
type AlertChannelView struct {
	ID            string                    `json:"id"`
	Kind          AlertChannelKind          `json:"kind"`
	Name          string                    `json:"name"`
	Enabled       bool                      `json:"enabled"`
	ConfigSummary AlertChannelConfigSummary `json:"config_summary"`
	CreatedAt     time.Time                 `json:"created_at"`
}

// CreateAlertChannelRequest is the payload for POST /api/v1/alerts/channels.
type CreateAlertChannelRequest struct {
	Kind    AlertChannelKind `json:"kind"`
	Name    string           `json:"name"`
	Config  json.RawMessage  `json:"config"`
	Enabled *bool            `json:"enabled,omitempty"`
}

// Validate checks alert channel creation fields.
func (r CreateAlertChannelRequest) Validate() error {
	if err := r.Kind.Validate(); err != nil {
		return err
	}
	name := strings.TrimSpace(r.Name)
	if name == "" {
		return errors.New("channel name is required")
	}
	if utf8.RuneCountInString(name) > 100 {
		return errors.New("channel name must be at most 100 characters")
	}
	if !isJSONObject(r.Config) {
		return errors.New("channel config must be a JSON object")
	}
	return nil
}

// UpdateAlertChannelRequest is the payload for PATCH /api/v1/alerts/channels/{id}.
type UpdateAlertChannelRequest struct {
	Name    *string         `json:"name,omitempty"`
	Config  json.RawMessage `json:"config,omitempty"`
	Enabled *bool           `json:"enabled,omitempty"`
}

// Validate checks alert channel update fields.
func (r UpdateAlertChannelRequest) Validate() error {
	if r.Name != nil {
		name := strings.TrimSpace(*r.Name)
		if name == "" {
			return errors.New("channel name must not be empty")
		}
		if utf8.RuneCountInString(name) > 100 {
			return errors.New("channel name must be at most 100 characters")
		}
	}
	trimmed := bytes.TrimSpace(r.Config)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !isJSONObject(trimmed) {
		return errors.New("channel config must be a JSON object")
	}
	return nil
}

// AlertRule describes a configurable built-in alert rule returned by the API.
type AlertRule struct {
	RuleKey        AlertRuleKey `json:"rule_key"`
	Enabled        bool         `json:"enabled"`
	ThresholdValue *float64     `json:"threshold_value,omitempty"`
	CooldownSec    int          `json:"cooldown_sec"`
	UpdatedAt      time.Time    `json:"updated_at"`
}

// UpdateAlertRuleRequest is the payload for PATCH /api/v1/alerts/rules/{key}.
type UpdateAlertRuleRequest struct {
	Enabled        *bool    `json:"enabled,omitempty"`
	ThresholdValue *float64 `json:"threshold_value,omitempty"`
	CooldownSec    *int     `json:"cooldown_sec,omitempty"`
}

func validateAlertCooldown(cooldownSec *int) error {
	if cooldownSec == nil {
		return nil
	}
	if *cooldownSec < 0 || *cooldownSec > 7*24*3600 {
		return fmt.Errorf("invalid cooldown_sec %d (must be 0..604800)", *cooldownSec)
	}
	return nil
}

// Validate checks alert rule update bounds.
func (r UpdateAlertRuleRequest) Validate() error {
	if err := validateAlertCooldown(r.CooldownSec); err != nil {
		return err
	}
	if r.ThresholdValue != nil {
		v := *r.ThresholdValue
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 1 || v > 100 {
			return fmt.Errorf("invalid threshold_value %v (must be finite and 1..100)", v)
		}
	}
	return nil
}

// ValidateForRule checks alert rule update bounds against the specific AlertRuleKey semantics.
func (r UpdateAlertRuleRequest) ValidateForRule(key AlertRuleKey) error {
	if err := key.Validate(); err != nil {
		return err
	}
	if err := validateAlertCooldown(r.CooldownSec); err != nil {
		return err
	}
	if r.ThresholdValue != nil {
		if err := key.ValidateThreshold(*r.ThresholdValue); err != nil {
			return err
		}
	}
	return nil
}

// UpdateCameraControlsRequest is the payload for POST /api/v1/cameras/{id}/controls.
type UpdateCameraControlsRequest struct {
	Preset          string           `json:"preset,omitempty"`
	Profile         *StreamProfile   `json:"profile,omitempty"`
	Controls        *CameraControls  `json:"controls,omitempty"`
	Mode            *StreamMode      `json:"mode,omitempty"`
	TimelapseConfig *TimelapseConfig `json:"timelapse_config,omitempty"`
}

// Validate checks optional camera preset, profile, controls, stream mode, and timelapse overrides.
func (r UpdateCameraControlsRequest) Validate() error {
	if r.Preset != "" {
		if _, ok := PresetProfile(r.Preset); !ok {
			return fmt.Errorf("unknown preset %q", r.Preset)
		}
	}
	if r.Profile != nil {
		if err := r.Profile.Validate(); err != nil {
			return fmt.Errorf("profile: %w", err)
		}
	}
	if r.Controls != nil {
		if err := r.Controls.Validate(); err != nil {
			return fmt.Errorf("controls: %w", err)
		}
	}
	if r.Mode != nil {
		if err := r.Mode.Validate(); err != nil {
			return fmt.Errorf("mode: %w", err)
		}
	}
	if r.TimelapseConfig != nil {
		if err := r.TimelapseConfig.Validate(); err != nil {
			return fmt.Errorf("timelapse_config: %w", err)
		}
	}
	return nil
}

// TimelapseStatus reports the current timelapse job state for a camera.
type TimelapseStatus struct {
	CameraID      string     `json:"camera_id"`
	Active        bool       `json:"active"`
	JobID         string     `json:"job_id,omitempty"`
	SubtaskName   string     `json:"subtask_name,omitempty"`
	TriggerMode   string     `json:"trigger_mode,omitempty"`
	IntervalSec   int        `json:"interval_sec,omitempty"`
	FrameCount    int        `json:"frame_count"`
	LastLayer     int        `json:"last_layer"`
	OutputFPS     int        `json:"output_fps,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	LastCaptureAt *time.Time `json:"last_capture_at,omitempty"`
	Manual        bool       `json:"manual,omitempty"`
}

// StartTimelapseRequest is the payload for POST /api/v1/cameras/{id}/timelapse/start.
type StartTimelapseRequest struct {
	Title       string `json:"title,omitempty"`
	TriggerMode string `json:"trigger_mode,omitempty"`
	IntervalSec int    `json:"interval_sec,omitempty"`
	OutputFPS   int    `json:"output_fps,omitempty"`
}

// Validate checks optional overrides for a manual timelapse start request.
func (r StartTimelapseRequest) Validate() error {
	if utf8.RuneCountInString(strings.TrimSpace(r.Title)) > 120 {
		return errors.New("title must be at most 120 characters")
	}
	if r.TriggerMode != "" {
		if err := TimelapseTriggerMode(r.TriggerMode).Validate(); err != nil {
			return err
		}
	}
	if r.IntervalSec != 0 && (r.IntervalSec < 5 || r.IntervalSec > 3600) {
		return fmt.Errorf("invalid interval_sec %d (must be 5..3600)", r.IntervalSec)
	}
	if r.OutputFPS != 0 && (r.OutputFPS < 10 || r.OutputFPS > 60) {
		return fmt.Errorf("invalid output_fps %d (must be 10..60)", r.OutputFPS)
	}
	return nil
}

// StopTimelapseRequest is the payload for POST /api/v1/cameras/{id}/timelapse/stop.
type StopTimelapseRequest struct {
	Discard bool `json:"discard,omitempty"`
}

// ChangePasswordRequest is the payload for POST /api/v1/auth/password.
type ChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// Validate checks password rotation input bounds.
func (r ChangePasswordRequest) Validate() error {
	if r.CurrentPassword == "" {
		return errors.New("current_password is required")
	}
	if len(r.CurrentPassword) > 1024 {
		return errors.New("current_password exceeds maximum length")
	}
	if utf8.RuneCountInString(r.NewPassword) < 8 {
		return errors.New("new_password must be at least 8 characters")
	}
	if len(r.NewPassword) > 1024 {
		return errors.New("new_password exceeds maximum length")
	}
	return nil
}

// MediaMeta captures structured metadata stored in media_items.meta_json.
type MediaMeta struct {
	DisplayRotationDeg int `json:"display_rotation_deg,omitempty"`
	Frames             int `json:"frames,omitempty"`
	FPS                int `json:"fps,omitempty"`
}

// Validate checks MediaMeta field bounds.
// Per hardware/display rotation separation, 180° is applied by the ISP and is not a valid display rotation.
func (m MediaMeta) Validate() error {
	switch m.DisplayRotationDeg {
	case 0, 90, 270:
	default:
		return fmt.Errorf("invalid display_rotation_deg %d (must be 0, 90, or 270)", m.DisplayRotationDeg)
	}
	if m.Frames < 0 {
		return fmt.Errorf("invalid frames %d", m.Frames)
	}
	if m.FPS < 0 {
		return fmt.Errorf("invalid fps %d", m.FPS)
	}
	return nil
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var obj map[string]json.RawMessage
	return json.Unmarshal(trimmed, &obj) == nil
}
