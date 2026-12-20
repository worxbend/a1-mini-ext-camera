package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// MessageType identifies the payload carried inside a WSS control Envelope.
type MessageType string

const (
	TypeHello          MessageType = "hello"
	TypeTelemetry      MessageType = "telemetry"
	TypePrinterState   MessageType = "printer_state"
	TypeStreamState    MessageType = "stream_state"
	TypeStartStream    MessageType = "start_stream"
	TypeStopStream     MessageType = "stop_stream"
	TypeUpdateControls MessageType = "update_controls"
	TypeCaptureFrame   MessageType = "capture_frame"
	TypeFrameResult    MessageType = "frame_result"
	TypeError          MessageType = "error"
)

// Envelope is the top-level JSON frame exchanged between apps/edge and apps/backend over WSS.
type Envelope struct {
	Type      MessageType     `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Timestamp time.Time       `json:"ts"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// NewEnvelope marshals payload into a timestamped Envelope.
func NewEnvelope(msgType MessageType, requestID string, payload any) (Envelope, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return Envelope{}, fmt.Errorf("marshal %s payload: %w", msgType, err)
		}
		raw = b
	}
	return Envelope{
		Type:      msgType,
		RequestID: requestID,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	}, nil
}

// DecodePayload unmarshals the envelope payload into dst.
func (e Envelope) DecodePayload(dst any) error {
	trimmed := bytes.TrimSpace(e.Payload)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("empty envelope payload")
	}
	return json.Unmarshal(trimmed, dst)
}

// StreamMode determines whether a camera streams only on demand or continuously.
type StreamMode string

const (
	StreamModeOnDemand StreamMode = "on_demand"
	StreamModeAlwaysOn StreamMode = "always_on"
)

// StreamStatus describes the runtime state of the Pi camera pipeline.
type StreamStatus string

const (
	StreamStatusIdle     StreamStatus = "idle"
	StreamStatusStarting StreamStatus = "starting"
	StreamStatusLive     StreamStatus = "live"
	StreamStatusStopping StreamStatus = "stopping"
	StreamStatusError    StreamStatus = "error"
)

// StreamProfile configures hardware H.264 encoding on the Raspberry Pi Zero 2 W.
type StreamProfile struct {
	Preset      string `json:"preset" yaml:"preset"`             // e.g. "1080p15", "720p24", "480p15", "custom"
	Width       int    `json:"width" yaml:"width"`               // pixels
	Height      int    `json:"height" yaml:"height"`             // pixels
	FPS         int    `json:"fps" yaml:"fps"`                   // frames per second
	BitrateKbps int    `json:"bitrate_kbps" yaml:"bitrate_kbps"` // target H.264 bitrate
	KeyframeSec int    `json:"keyframe_sec" yaml:"keyframe_sec"` // GOP interval in seconds
}

// PresetProfile returns one of the standard passively-cooled Pi Zero 2 W presets.
func PresetProfile(name string) (StreamProfile, bool) {
	switch name {
	case "1080p15":
		return StreamProfile{Preset: "1080p15", Width: 1920, Height: 1080, FPS: 15, BitrateKbps: 2200, KeyframeSec: 2}, true
	case "720p24":
		return StreamProfile{Preset: "720p24", Width: 1280, Height: 720, FPS: 24, BitrateKbps: 1600, KeyframeSec: 2}, true
	case "480p15":
		return StreamProfile{Preset: "480p15", Width: 854, Height: 480, FPS: 15, BitrateKbps: 700, KeyframeSec: 2}, true
	default:
		return StreamProfile{}, false
	}
}

// Validate checks bounds suitable for the Pi Zero 2 W VideoCore IV H.264 encoder.
func (p StreamProfile) Validate() error {
	if p.Width < 320 || p.Width > 1920 || p.Height < 240 || p.Height > 1080 {
		return fmt.Errorf("invalid resolution %dx%d", p.Width, p.Height)
	}
	if p.Width%2 != 0 || p.Height%2 != 0 {
		return fmt.Errorf("invalid resolution %dx%d (width and height must be even for YUV420 H.264)", p.Width, p.Height)
	}
	if p.FPS < 1 || p.FPS > 30 {
		return fmt.Errorf("invalid fps %d (must be 1..30)", p.FPS)
	}
	if p.BitrateKbps < 200 || p.BitrateKbps > 8000 {
		return fmt.Errorf("invalid bitrate_kbps %d (must be 200..8000)", p.BitrateKbps)
	}
	if p.KeyframeSec < 1 || p.KeyframeSec > 10 {
		return fmt.Errorf("invalid keyframe_sec %d (must be 1..10)", p.KeyframeSec)
	}
	return nil
}

// CameraControls holds orientation and ISP tuning parameters for rpicam-vid / rpicam-still.
// Raspberry Pi VideoCore ISP only supports 0 and 180 degree hardware rotation; 90 and 270
// are applied at the WebUI viewport and via MP4 display-matrix metadata with zero transcoding.
type CameraControls struct {
	RotationDeg int     `json:"rotation_deg" yaml:"rotation_deg"` // 0, 90, 180, 270
	HFlip       bool    `json:"hflip" yaml:"hflip"`
	VFlip       bool    `json:"vflip" yaml:"vflip"`
	EV          float64 `json:"ev" yaml:"ev"`   // exposure compensation, -2.0..+2.0
	AWB         string  `json:"awb" yaml:"awb"` // auto, tungsten, fluorescent, indoor, daylight, cloudy
}

// HardwareRotationDeg returns the rotation value safe to pass to rpicam-vid/rpicam-still (0 or 180).
func (c CameraControls) HardwareRotationDeg() int {
	if c.RotationDeg == 180 {
		return 180
	}
	return 0
}

// DisplayRotationDeg returns the client/container rotation for transpose angles (90 or 270, else 0).
func (c CameraControls) DisplayRotationDeg() int {
	if c.RotationDeg == 90 || c.RotationDeg == 270 {
		return c.RotationDeg
	}
	return 0
}

// Normalize returns a copy of c with defaults applied (empty AWB becomes "auto").
func (c CameraControls) Normalize() CameraControls {
	if c.AWB == "" {
		c.AWB = "auto"
	}
	return c
}

// Validate checks supported rotation, EV, and AWB settings.
func (c CameraControls) Validate() error {
	switch c.RotationDeg {
	case 0, 90, 180, 270:
	default:
		return fmt.Errorf("invalid rotation_deg %d (must be 0, 90, 180, or 270)", c.RotationDeg)
	}
	if math.IsNaN(c.EV) || math.IsInf(c.EV, 0) || c.EV < -2.0 || c.EV > 2.0 {
		return fmt.Errorf("invalid ev %.2f (must be finite and -2.0..2.0)", c.EV)
	}
	switch c.AWB {
	case "", "auto", "tungsten", "fluorescent", "indoor", "daylight", "cloudy":
	default:
		return fmt.Errorf("invalid awb mode %q", c.AWB)
	}
	return nil
}

// TimelapseConfig controls automatic print timelapse capture and assembly.
type TimelapseConfig struct {
	Enabled     bool   `json:"enabled"`
	TriggerMode string `json:"trigger_mode"` // "layer", "interval", "both"
	IntervalSec int    `json:"interval_sec"` // fallback/periodic interval in seconds (5..3600)
	OutputFPS   int    `json:"output_fps"`   // output MP4 framerate (10..60)
}

// DefaultTimelapseConfig returns sensible defaults for Bambu A1 mini layer-driven timelapses.
func DefaultTimelapseConfig() TimelapseConfig {
	return TimelapseConfig{
		Enabled:     true,
		TriggerMode: "layer",
		IntervalSec: 30,
		OutputFPS:   24,
	}
}

// Normalize returns a copy of c with defaults applied (empty TriggerMode becomes "layer").
func (c TimelapseConfig) Normalize() TimelapseConfig {
	if c.TriggerMode == "" {
		c.TriggerMode = "layer"
	}
	return c
}

// Validate checks timelapse configuration bounds.
func (c TimelapseConfig) Validate() error {
	switch c.TriggerMode {
	case "", "layer", "interval", "both":
	default:
		return fmt.Errorf("invalid trigger_mode %q", c.TriggerMode)
	}
	if c.IntervalSec < 5 || c.IntervalSec > 3600 {
		return fmt.Errorf("invalid interval_sec %d (must be 5..3600)", c.IntervalSec)
	}
	if c.OutputFPS < 10 || c.OutputFPS > 60 {
		return fmt.Errorf("invalid output_fps %d (must be 10..60)", c.OutputFPS)
	}
	return nil
}

// StartStreamCommand instructs apps/edge to start hardware H.264 capture and encrypted SRT push.
type StartStreamCommand struct {
	Profile       StreamProfile  `json:"profile"`
	Controls      CameraControls `json:"controls"`
	SRTAddress    string         `json:"srt_address"`    // e.g. "cam.example.com:8890"
	StreamPath    string         `json:"stream_path"`    // e.g. "cam_a1mini"
	PublishUser   string         `json:"publish_user"`   // short-lived identity
	PublishToken  string         `json:"publish_token"`  // short-lived secret verified by MediaMTX hook
	SRTPassphrase string         `json:"srt_passphrase"` // AES-128/256 passphrase (10..79 chars)
}

// Validate checks the stream profile, controls, SRT address/passphrase, and streamid fields.
func (c StartStreamCommand) Validate() error {
	if err := c.Profile.Validate(); err != nil {
		return fmt.Errorf("profile: %w", err)
	}
	if err := c.Controls.Validate(); err != nil {
		return fmt.Errorf("controls: %w", err)
	}
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(c.SRTAddress))
	if err != nil || strings.TrimSpace(host) == "" {
		return fmt.Errorf("invalid srt_address %q (expected host:port)", c.SRTAddress)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("invalid srt_address port %q", portStr)
	}
	if len(c.SRTPassphrase) != 0 && (len(c.SRTPassphrase) < 10 || len(c.SRTPassphrase) > 79) {
		return fmt.Errorf("invalid srt_passphrase length %d (must be 0 or 10..79)", len(c.SRTPassphrase))
	}
	if _, err := c.FormatSRTStreamID(); err != nil {
		return err
	}
	return nil
}

// FormatSRTStreamID formats the standard SRT streamid accepted by MediaMTX's authHTTPAddress parser.
func (c StartStreamCommand) FormatSRTStreamID() (string, error) {
	for _, field := range []struct {
		name string
		val  string
	}{
		{"stream_path", c.StreamPath},
		{"publish_user", c.PublishUser},
		{"publish_token", c.PublishToken},
	} {
		if field.val == "" {
			return "", fmt.Errorf("missing %s", field.name)
		}
		for _, r := range field.val {
			if r == ',' || r == '=' || r == '&' || r == '#' || r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
				return "", fmt.Errorf("invalid character in %s", field.name)
			}
		}
	}
	streamID := fmt.Sprintf("#!::m=publish,r=%s,u=%s,s=%s", c.StreamPath, c.PublishUser, c.PublishToken)
	if len(streamID) > 512 {
		return "", fmt.Errorf("srt streamid length %d exceeds 512 bytes", len(streamID))
	}
	return streamID, nil
}

// UpdateControlsCommand pushes updated profile/ISP settings to a connected edge agent.
type UpdateControlsCommand struct {
	Profile  StreamProfile  `json:"profile"`
	Controls CameraControls `json:"controls"`
}

// CaptureFrameCommand asks apps/edge to capture a single still JPEG if CSI is currently idle.
type CaptureFrameCommand struct {
	Reason      string         `json:"reason"` // "snapshot" or "timelapse"
	PrintJobID  string         `json:"print_job_id,omitempty"`
	LayerNum    int            `json:"layer_num,omitempty"`
	Controls    CameraControls `json:"controls"`
	UploadToken string         `json:"upload_token"`
}

// FrameResultPayload notifies the backend of a capture_frame outcome (e.g. busy_streaming or error).
type FrameResultPayload struct {
	Status FrameResultStatus `json:"status"` // "uploaded", "busy_streaming", "error"
	Detail string            `json:"detail,omitempty"`
}

// ErrorPayload carries a structured error message over WSS.
type ErrorPayload struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// HelloPayload is sent by apps/edge immediately after establishing the WSS session.
type HelloPayload struct {
	EdgeVersion  string `json:"edge_version"`
	Hostname     string `json:"hostname"`
	Arch         string `json:"arch"`
	CameraModel  string `json:"camera_model,omitempty"`
	PrinterBound bool   `json:"printer_bound"`
}

// StreamStateEvent reports transitions in the edge capture pipeline.
type StreamStateEvent struct {
	Status StreamStatus `json:"status"`
	Detail string       `json:"detail,omitempty"`
}

// PiTelemetry captures Raspberry Pi Zero 2 W thermal, network, and resource metrics.
type PiTelemetry struct {
	CPUTempC       float64 `json:"cpu_temp_c"`
	ThrottledFlags uint32  `json:"throttled_flags"`
	UnderVoltage   bool    `json:"under_voltage"`
	ThrottledNow   bool    `json:"throttled_now"`
	WiFiSSID       string  `json:"wifi_ssid,omitempty"`
	WiFiRSSIdBm    int     `json:"wifi_rssi_dbm,omitempty"`
	Load1m         float64 `json:"load_1m"`
	MemUsedMB      int     `json:"mem_used_mb"`
	MemTotalMB     int     `json:"mem_total_mb"`
	UptimeSec      int64   `json:"uptime_sec"`
	StreamBitrateK int     `json:"stream_bitrate_kbps,omitempty"`
	StreamFPS      float64 `json:"stream_fps,omitempty"`
}

// PrinterState is a normalized, strictly read-only snapshot from Bambu Lab A1 mini LAN MQTT.
type PrinterState struct {
	Connected       bool      `json:"connected"`
	GCodeState      string    `json:"gcode_state"` // IDLE, PREPARE, RUNNING, PAUSE, FINISH, FAILED
	SubtaskName     string    `json:"subtask_name,omitempty"`
	LayerNum        int       `json:"layer_num"`
	TotalLayerNum   int       `json:"total_layer_num"`
	ProgressPct     int       `json:"progress_pct"`
	RemainingMin    int       `json:"remaining_min"`
	NozzleTempC     float64   `json:"nozzle_temp_c"`
	NozzleTargetC   float64   `json:"nozzle_target_c"`
	BedTempC        float64   `json:"bed_temp_c"`
	BedTargetC      float64   `json:"bed_target_c"`
	PrintSpeedLevel int       `json:"print_speed_level,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// PrinterDelta represents a partial update emitted by Bambu Lab's local MQTT report topic.
// Nil fields are omitted from the incoming message and must not overwrite cached state.
type PrinterDelta struct {
	GCodeState      *string  `json:"gcode_state,omitempty"`
	SubtaskName     *string  `json:"subtask_name,omitempty"`
	GCodeFile       *string  `json:"gcode_file,omitempty"`
	LayerNum        *int     `json:"layer_num,omitempty"`
	TotalLayerNum   *int     `json:"total_layer_num,omitempty"`
	ProgressPct     *int     `json:"mc_percent,omitempty"`
	RemainingMin    *int     `json:"mc_remaining_time,omitempty"`
	NozzleTempC     *float64 `json:"nozzle_temper,omitempty"`
	NozzleTargetC   *float64 `json:"nozzle_target_temper,omitempty"`
	BedTempC        *float64 `json:"bed_temper,omitempty"`
	BedTargetC      *float64 `json:"bed_target_temper,omitempty"`
	PrintSpeedLevel *int     `json:"spd_lvl,omitempty"`
}

// ApplyDelta merges present fields from a partial Bambu report into s without zeroing omitted fields.
func (s *PrinterState) ApplyDelta(d PrinterDelta, at time.Time) {
	s.Connected = true

	prevState := strings.ToUpper(strings.TrimSpace(s.GCodeState))
	newState := prevState
	if d.GCodeState != nil {
		if trimmed := strings.ToUpper(strings.TrimSpace(*d.GCodeState)); trimmed != "" {
			newState = trimmed
			s.GCodeState = trimmed
		}
	}

	enteringIdle := d.GCodeState != nil && newState == "IDLE"
	startingNewPrint := (prevState == "" || prevState == "IDLE" || prevState == "FINISH" || prevState == "FAILED") &&
		(newState == "PREPARE" || newState == "RUNNING")
	if enteringIdle || startingNewPrint {
		s.LayerNum = 0
		s.TotalLayerNum = 0
		s.ProgressPct = 0
		s.RemainingMin = 0
		s.SubtaskName = ""
	}

	isActive := s.GCodeState == "PREPARE" || s.GCodeState == "RUNNING" || s.GCodeState == "PAUSE"

	// Resolve incoming subtask_name with gcode_file fallback when subtask_name is absent or empty.
	var nextSubtask string
	hasNextSubtask := false
	clearSubtask := false
	if d.SubtaskName != nil {
		sub := strings.TrimSpace(*d.SubtaskName)
		if sub != "" {
			nextSubtask = sub
			hasNextSubtask = true
		} else if d.GCodeFile != nil && strings.TrimSpace(*d.GCodeFile) != "" {
			if s.SubtaskName == "" || !isActive {
				nextSubtask = strings.TrimSpace(*d.GCodeFile)
				hasNextSubtask = true
			}
		} else if !isActive {
			clearSubtask = true
		}
	} else if d.GCodeFile != nil {
		if gf := strings.TrimSpace(*d.GCodeFile); gf != "" && s.SubtaskName == "" {
			nextSubtask = gf
			hasNextSubtask = true
		}
	}

	if clearSubtask {
		s.SubtaskName = ""
	} else if hasNextSubtask {
		if s.SubtaskName != "" && nextSubtask != s.SubtaskName {
			s.LayerNum = 0
			s.TotalLayerNum = 0
			s.ProgressPct = 0
			s.RemainingMin = 0
		}
		s.SubtaskName = nextSubtask
	}

	if d.LayerNum != nil {
		s.LayerNum = *d.LayerNum
	}
	if d.TotalLayerNum != nil {
		s.TotalLayerNum = *d.TotalLayerNum
	}
	if d.ProgressPct != nil {
		s.ProgressPct = *d.ProgressPct
	}
	if d.RemainingMin != nil {
		s.RemainingMin = *d.RemainingMin
	}
	if d.NozzleTempC != nil {
		s.NozzleTempC = *d.NozzleTempC
	}
	if d.NozzleTargetC != nil {
		s.NozzleTargetC = *d.NozzleTargetC
	}
	if d.BedTempC != nil {
		s.BedTempC = *d.BedTempC
	}
	if d.BedTargetC != nil {
		s.BedTargetC = *d.BedTargetC
	}
	if d.PrintSpeedLevel != nil {
		s.PrintSpeedLevel = *d.PrintSpeedLevel
	}

	if s.LayerNum < 0 {
		s.LayerNum = 0
	}
	if s.TotalLayerNum < 0 {
		s.TotalLayerNum = 0
	}
	if s.RemainingMin < 0 {
		s.RemainingMin = 0
	}
	if s.ProgressPct < 0 {
		s.ProgressPct = 0
	} else if s.ProgressPct > 100 {
		s.ProgressPct = 100
	}

	s.UpdatedAt = at.UTC()
}

// MediaMTXAuthRequest matches MediaMTX's authHTTPAddress JSON webhook payload.
type MediaMTXAuthRequest struct {
	User     string `json:"user"`
	Password string `json:"password"`
	Token    string `json:"token"`
	IP       string `json:"ip"`
	Action   string `json:"action"` // publish, read, playback, api, metrics, pprof
	Path     string `json:"path"`
	Protocol string `json:"protocol"` // rtsp, rtmp, hls, webrtc, srt
	ID       string `json:"id"`
	Query    string `json:"query"`
}

// BrowserEvent is fanned out over /ws/v1/events to authenticated WebUI clients.
type BrowserEvent struct {
	Type      BrowserEventType `json:"type"` // camera_status, telemetry, printer_state, media_created, media_deleted, alert, timelapse_status
	CameraID  string           `json:"camera_id,omitempty"`
	Timestamp time.Time        `json:"ts"`
	Payload   any              `json:"payload,omitempty"`
}
