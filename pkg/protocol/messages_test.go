package protocol

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }
func f64Ptr(f float64) *float64 {
	return &f
}

func TestEnvelopeRoundTripAndDecodeRejection(t *testing.T) {
	t.Parallel()

	profile, ok := PresetProfile("1080p15")
	if !ok {
		t.Fatal("expected 1080p15 preset to exist")
	}

	cmd := StartStreamCommand{
		Profile:       profile,
		Controls:      CameraControls{RotationDeg: 180, AWB: "auto"},
		SRTAddress:    "cam.example.com:8890",
		StreamPath:    "cam_a1mini",
		PublishUser:   "edge",
		PublishToken:  "short-lived-token",
		SRTPassphrase: "example-srt-passphrase",
	}

	env, err := NewEnvelope(TypeStartStream, "req-123", cmd)
	if err != nil {
		t.Fatalf("NewEnvelope failed: %v", err)
	}

	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	var decoded Envelope
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	if decoded.Type != TypeStartStream || decoded.RequestID != "req-123" {
		t.Fatalf("unexpected envelope header: %+v", decoded)
	}

	var got StartStreamCommand
	if err := decoded.DecodePayload(&got); err != nil {
		t.Fatalf("DecodePayload failed: %v", err)
	}

	if got.StreamPath != cmd.StreamPath || got.Profile.Width != 1920 || got.Controls.RotationDeg != 180 {
		t.Fatalf("decoded command mismatch: got %+v, want %+v", got, cmd)
	}

	// Reject empty, whitespace, and JSON null payloads.
	for _, rawPayload := range []json.RawMessage{nil, json.RawMessage(``), json.RawMessage(`   `), json.RawMessage(`null`), json.RawMessage("  null \n")} {
		e := Envelope{Type: TypeStartStream, Payload: rawPayload}
		var dst StartStreamCommand
		if err := e.DecodePayload(&dst); err == nil {
			t.Fatalf("expected DecodePayload(%q) to fail", string(rawPayload))
		}
	}
}

func TestStreamProfileAndControlsValidation(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"1080p15", "720p24", "480p15"} {
		p, ok := PresetProfile(name)
		if !ok {
			t.Fatalf("missing preset %q", name)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("preset %q failed validation: %v", name, err)
		}
	}

	// Out-of-range and odd resolution dimensions must be rejected.
	invalidProfiles := []StreamProfile{
		{Width: 100, Height: 100, FPS: 15, BitrateKbps: 1000, KeyframeSec: 2},
		{Width: 1922, Height: 1080, FPS: 15, BitrateKbps: 1000, KeyframeSec: 2},
		{Width: 1281, Height: 720, FPS: 15, BitrateKbps: 1000, KeyframeSec: 2},
		{Width: 1280, Height: 721, FPS: 15, BitrateKbps: 1000, KeyframeSec: 2},
		{Width: 1280, Height: 720, FPS: 0, BitrateKbps: 1000, KeyframeSec: 2},
		{Width: 1280, Height: 720, FPS: 31, BitrateKbps: 1000, KeyframeSec: 2},
		{Width: 1280, Height: 720, FPS: 15, BitrateKbps: 199, KeyframeSec: 2},
		{Width: 1280, Height: 720, FPS: 15, BitrateKbps: 8001, KeyframeSec: 2},
		{Width: 1280, Height: 720, FPS: 15, BitrateKbps: 1000, KeyframeSec: 0},
		{Width: 1280, Height: 720, FPS: 15, BitrateKbps: 1000, KeyframeSec: 11},
	}
	for _, p := range invalidProfiles {
		if err := p.Validate(); err == nil {
			t.Fatalf("expected profile %+v to fail validation", p)
		}
	}

	// CameraControls validation including NaN, +/-Inf, rotation, and AWB.
	invalidControls := []CameraControls{
		{RotationDeg: 45},
		{RotationDeg: 0, EV: math.NaN()},
		{RotationDeg: 0, EV: math.Inf(1)},
		{RotationDeg: 0, EV: math.Inf(-1)},
		{RotationDeg: 0, EV: -2.01},
		{RotationDeg: 0, EV: 2.01},
		{RotationDeg: 0, AWB: "invalid"},
	}
	for _, c := range invalidControls {
		if err := c.Validate(); err == nil {
			t.Fatalf("expected controls %+v to fail validation", c)
		}
	}

	if norm := (CameraControls{}).Normalize(); norm.AWB != "auto" {
		t.Fatalf("CameraControls.Normalize().AWB = %q, want auto", norm.AWB)
	}
	if norm := (CameraControls{AWB: "cloudy"}).Normalize(); norm.AWB != "cloudy" {
		t.Fatalf("CameraControls.Normalize() overwrote explicit AWB: %q", norm.AWB)
	}

	c90 := CameraControls{RotationDeg: 90, EV: 0.5, AWB: "daylight"}
	if err := c90.Validate(); err != nil {
		t.Fatalf("expected valid controls, got %v", err)
	}
	if c90.HardwareRotationDeg() != 0 || c90.DisplayRotationDeg() != 90 {
		t.Fatalf("90 deg split mismatch: hw=%d display=%d", c90.HardwareRotationDeg(), c90.DisplayRotationDeg())
	}

	c180 := CameraControls{RotationDeg: 180}
	if c180.HardwareRotationDeg() != 180 || c180.DisplayRotationDeg() != 0 {
		t.Fatalf("180 deg split mismatch: hw=%d display=%d", c180.HardwareRotationDeg(), c180.DisplayRotationDeg())
	}

	// TimelapseConfig Normalize & Validate
	if norm := (TimelapseConfig{IntervalSec: 30, OutputFPS: 24}).Normalize(); norm.TriggerMode != "layer" {
		t.Fatalf("TimelapseConfig.Normalize().TriggerMode = %q, want layer", norm.TriggerMode)
	}
	if err := (TimelapseConfig{TriggerMode: "bad", IntervalSec: 30, OutputFPS: 24}).Validate(); err == nil {
		t.Fatal("expected invalid trigger_mode to fail")
	}
	if err := (TimelapseConfig{TriggerMode: "layer", IntervalSec: 4, OutputFPS: 24}).Validate(); err == nil {
		t.Fatal("expected interval_sec < 5 to fail")
	}
	if err := (TimelapseConfig{TriggerMode: "layer", IntervalSec: 30, OutputFPS: 9}).Validate(); err == nil {
		t.Fatal("expected output_fps < 10 to fail")
	}
}

func TestStartStreamCommandValidateAndSRTStreamID(t *testing.T) {
	t.Parallel()

	p, _ := PresetProfile("720p24")
	valid := StartStreamCommand{
		Profile:       p,
		Controls:      CameraControls{RotationDeg: 0, AWB: "auto"},
		SRTAddress:    "cam.example.com:8890",
		StreamPath:    "cam_a1mini",
		PublishUser:   "edge",
		PublishToken:  "tok_abc123",
		SRTPassphrase: "0123456789",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid StartStreamCommand, got %v", err)
	}

	// Empty passphrase is allowed (length 0), 79 is allowed, 9 and 80 rejected.
	c := valid
	c.SRTPassphrase = ""
	if err := c.Validate(); err != nil {
		t.Fatalf("expected empty passphrase allowed, got %v", err)
	}
	c.SRTPassphrase = strings.Repeat("a", 79)
	if err := c.Validate(); err != nil {
		t.Fatalf("expected 79-char passphrase allowed, got %v", err)
	}
	for _, badPass := range []string{strings.Repeat("a", 9), strings.Repeat("a", 80)} {
		c.SRTPassphrase = badPass
		if err := c.Validate(); err == nil {
			t.Fatalf("expected passphrase len %d to fail", len(badPass))
		}
	}

	// Invalid SRTAddress forms
	for _, badAddr := range []string{"", "cam.example.com", ":8890", "cam.example.com:0", "cam.example.com:65536", "cam.example.com:abc"} {
		c := valid
		c.SRTAddress = badAddr
		if err := c.Validate(); err == nil {
			t.Fatalf("expected srt_address %q to fail", badAddr)
		}
	}

	gotID, err := valid.FormatSRTStreamID()
	if err != nil {
		t.Fatalf("FormatSRTStreamID failed: %v", err)
	}
	if want := "#!::m=publish,r=cam_a1mini,u=edge,s=tok_abc123"; gotID != want {
		t.Fatalf("streamid = %q, want %q", gotID, want)
	}

	// Strict forbidden characters in SRT streamid components.
	for _, bad := range []string{
		"cam,inject",
		"cam=val",
		"cam&other",
		"cam#frag",
		"cam space",
		"cam\ttab",
		"cam\nline",
		"cam\rcr",
		"cam\x00nul",
		"cam\x1fctl",
		"cam\x7fdel",
	} {
		cmd := valid
		cmd.StreamPath = bad
		if _, err := cmd.FormatSRTStreamID(); err == nil {
			t.Fatalf("expected FormatSRTStreamID to reject %q", bad)
		}
	}

	// > 512 bytes total streamid rejected, exact 512 accepted.
	baseLen := len("#!::m=publish,r=cam_a1mini,u=edge,s=")
	exact := valid
	exact.PublishToken = strings.Repeat("t", 512-baseLen)
	if id, err := exact.FormatSRTStreamID(); err != nil || len(id) != 512 {
		t.Fatalf("expected exact 512-byte streamid to succeed, got len=%d err=%v", len(id), err)
	}
	tooLong := valid
	tooLong.PublishToken = strings.Repeat("t", 513-baseLen)
	if _, err := tooLong.FormatSRTStreamID(); err == nil {
		t.Fatal("expected 513-byte streamid to be rejected")
	}
}

func TestPrinterStateApplyDeltaSemantics(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, time.December, 20, 1, 0, 0, 0, time.UTC)

	t.Run("preserves unchanged fields on partial delta and trims/uppercases state", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState:    strPtr("  running "),
			SubtaskName:   strPtr("3DBenchy.gcode.3mf"),
			LayerNum:      intPtr(12),
			TotalLayerNum: intPtr(180),
			ProgressPct:   intPtr(7),
			RemainingMin:  intPtr(45),
			NozzleTempC:   f64Ptr(220.5),
			BedTempC:      f64Ptr(60.0),
		}, t0)

		state.ApplyDelta(PrinterDelta{NozzleTempC: f64Ptr(221.1)}, t0.Add(time.Second))

		if state.GCodeState != "RUNNING" || state.SubtaskName != "3DBenchy.gcode.3mf" || state.LayerNum != 12 || state.TotalLayerNum != 180 || state.BedTempC != 60.0 {
			t.Fatalf("partial delta clobbered cached fields: %+v", state)
		}
		if state.NozzleTempC != 221.1 {
			t.Fatalf("NozzleTempC = %.1f, want 221.1", state.NozzleTempC)
		}
	})

	t.Run("resets counters on entering IDLE and consecutive print transitions", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState:    strPtr("RUNNING"),
			SubtaskName:   strPtr("Print1.3mf"),
			LayerNum:      intPtr(100),
			TotalLayerNum: intPtr(100),
			ProgressPct:   intPtr(100),
			RemainingMin:  intPtr(1),
		}, t0)

		// Finish keeps final numbers for display.
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("FINISH")}, t0.Add(time.Second))
		if state.SubtaskName != "Print1.3mf" || state.ProgressPct != 100 {
			t.Fatalf("FINISH should retain final stats: %+v", state)
		}

		// Transition FINISH -> PREPARE resets stale stats from Print1.
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("PREPARE"), SubtaskName: strPtr("Print2.3mf")}, t0.Add(2*time.Second))
		if state.SubtaskName != "Print2.3mf" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
			t.Fatalf("FINISH->PREPARE did not reset stale counters: %+v", state)
		}

		// Transition PREPARE -> RUNNING keeps new subtask.
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("RUNNING"), LayerNum: intPtr(3), TotalLayerNum: intPtr(50), ProgressPct: intPtr(6)}, t0.Add(3*time.Second))
		if state.SubtaskName != "Print2.3mf" || state.LayerNum != 3 || state.TotalLayerNum != 50 {
			t.Fatalf("PREPARE->RUNNING clobbered active job: %+v", state)
		}

		// Transition FAILED -> RUNNING resets stale stats.
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("FAILED")}, t0.Add(4*time.Second))
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("RUNNING")}, t0.Add(5*time.Second))
		if state.SubtaskName != "" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
			t.Fatalf("FAILED->RUNNING did not reset stale counters: %+v", state)
		}

		// Entering IDLE resets everything.
		state.ApplyDelta(PrinterDelta{SubtaskName: strPtr("Print3.3mf"), LayerNum: intPtr(10), ProgressPct: intPtr(20)}, t0.Add(6*time.Second))
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("IDLE")}, t0.Add(7*time.Second))
		if state.SubtaskName != "" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
			t.Fatalf("entering IDLE did not reset counters: %+v", state)
		}
	})

	t.Run("PAUSE to RUNNING preserves counters and active state ignores empty subtask_name", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState:    strPtr("RUNNING"),
			SubtaskName:   strPtr("Gridfinity.3mf"),
			LayerNum:      intPtr(42),
			TotalLayerNum: intPtr(120),
			ProgressPct:   intPtr(35),
			RemainingMin:  intPtr(28),
		}, t0)

		// Empty subtask_name during active print must be ignored.
		state.ApplyDelta(PrinterDelta{SubtaskName: strPtr("")}, t0.Add(time.Second))
		if state.SubtaskName != "Gridfinity.3mf" {
			t.Fatalf("empty subtask_name overwrote active job: %q", state.SubtaskName)
		}

		// PAUSE -> RUNNING must preserve all counters.
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("PAUSE")}, t0.Add(2*time.Second))
		state.ApplyDelta(PrinterDelta{SubtaskName: strPtr("")}, t0.Add(3*time.Second))
		state.ApplyDelta(PrinterDelta{GCodeState: strPtr("RUNNING")}, t0.Add(4*time.Second))
		if state.SubtaskName != "Gridfinity.3mf" || state.LayerNum != 42 || state.TotalLayerNum != 120 || state.ProgressPct != 35 || state.RemainingMin != 28 {
			t.Fatalf("PAUSE->RUNNING lost counters: %+v", state)
		}
	})

	t.Run("subtask change resets layer/progress and gcode_file acts as fallback", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState: strPtr("RUNNING"),
			GCodeFile:  strPtr("plate_1.gcode"),
			LayerNum:   intPtr(15),
			ProgressPct: intPtr(50),
		}, t0)
		if state.SubtaskName != "plate_1.gcode" {
			t.Fatalf("expected gcode_file fallback, got %q", state.SubtaskName)
		}

		// Changing SubtaskName to a different non-empty value resets counters before applying new delta values.
		state.ApplyDelta(PrinterDelta{
			SubtaskName: strPtr("NewModel.3mf"),
			LayerNum:    intPtr(1),
		}, t0.Add(time.Second))
		if state.SubtaskName != "NewModel.3mf" || state.LayerNum != 1 || state.ProgressPct != 0 || state.TotalLayerNum != 0 {
			t.Fatalf("subtask change did not reset stale progress: %+v", state)
		}

		// Empty subtask_name + gcode_file on fresh print falls back to gcode_file.
		var state2 PrinterState
		state2.ApplyDelta(PrinterDelta{
			GCodeState:  strPtr("PREPARE"),
			SubtaskName: strPtr(""),
			GCodeFile:   strPtr("fallback.gcode"),
		}, t0)
		if state2.SubtaskName != "fallback.gcode" {
			t.Fatalf("expected fallback.gcode when subtask_name is empty, got %q", state2.SubtaskName)
		}
	})

	t.Run("clamps progress and negative counters", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState:    strPtr("RUNNING"),
			LayerNum:      intPtr(-5),
			TotalLayerNum: intPtr(-10),
			RemainingMin:  intPtr(-3),
			ProgressPct:   intPtr(145),
		}, t0)
		if state.LayerNum != 0 || state.TotalLayerNum != 0 || state.RemainingMin != 0 || state.ProgressPct != 100 {
			t.Fatalf("expected clamped values, got %+v", state)
		}
		state.ApplyDelta(PrinterDelta{ProgressPct: intPtr(-20)}, t0.Add(time.Second))
		if state.ProgressPct != 0 {
			t.Fatalf("expected ProgressPct clamped to 0, got %d", state.ProgressPct)
		}
	})
}

func TestAPIDTOValidators(t *testing.T) {
	t.Parallel()

	// Ensure BrowserEvent remains compatible with string literals and typed constants.
	evLiteral := BrowserEvent{Type: "camera_status", CameraID: "cam-1"}
	evTyped := BrowserEvent{Type: BrowserEventTimelapseStatus, CameraID: "cam-1"}
	if evLiteral.Type != BrowserEventCameraStatus || evTyped.Type != "timelapse_status" {
		t.Fatalf("unexpected BrowserEvent types: %q %q", evLiteral.Type, evTyped.Type)
	}

	// All 8 built-in alert rule keys validate.
	for _, rk := range []AlertRuleKey{
		AlertRulePrintStarted, AlertRulePrintFinished, AlertRulePrintFailed,
		AlertRulePiOverheat, AlertRulePiThrottled,
		AlertRuleCameraOnline, AlertRuleCameraOffline, AlertRuleQuotaWarn,
	} {
		if err := rk.Validate(); err != nil {
			t.Fatalf("expected %q valid, got %v", rk, err)
		}
	}
	if err := AlertRuleKey("bogus").Validate(); err == nil {
		t.Fatal("expected unknown rule key rejected")
	}

	if err := (CreateAlertChannelRequest{
		Kind:   AlertChannelDiscord,
		Name:   "Alerts",
		Config: json.RawMessage(`{"webhook_url":"https://example.com/hook"}`),
	}).Validate(); err != nil {
		t.Fatalf("expected valid create alert channel request, got %v", err)
	}
	if err := (CreateAlertChannelRequest{
		Kind:   AlertChannelDiscord,
		Name:   "Alerts",
		Config: json.RawMessage(`null`),
	}).Validate(); err == nil {
		t.Fatal("expected null config rejected")
	}

	if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(math.NaN())}).Validate(); err == nil {
		t.Fatal("expected NaN threshold rejected")
	}
	if err := (UpdateAlertRuleRequest{CooldownSec: intPtr(-1)}).Validate(); err == nil {
		t.Fatal("expected negative cooldown rejected")
	}
	if err := (StartTimelapseRequest{IntervalSec: 3}).Validate(); err == nil {
		t.Fatal("expected interval < 5 rejected")
	}
	if err := (ChangePasswordRequest{CurrentPassword: "old-password", NewPassword: "short"}).Validate(); err == nil {
		t.Fatal("expected short new_password rejected")
	}
	if err := (ChangePasswordRequest{CurrentPassword: "old-password", NewPassword: "new-valid-password"}).Validate(); err != nil {
		t.Fatalf("expected valid password change request, got %v", err)
	}
	if err := (MediaMeta{DisplayRotationDeg: 90, Frames: 100, FPS: 24}).Validate(); err != nil {
		t.Fatalf("expected valid MediaMeta, got %v", err)
	}
	if err := (MediaMeta{DisplayRotationDeg: 45}).Validate(); err == nil {
		t.Fatal("expected invalid MediaMeta rotation rejected")
	}
}
