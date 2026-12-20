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

	// TimelapseConfig Default, Normalize & Validate
	if err := DefaultTimelapseConfig().Validate(); err != nil {
		t.Fatalf("DefaultTimelapseConfig().Validate() failed: %v", err)
	}
	if norm := (TimelapseConfig{IntervalSec: 30, OutputFPS: 24}).Normalize(); norm.TriggerMode != "layer" {
		t.Fatalf("TimelapseConfig.Normalize().TriggerMode = %q, want layer", norm.TriggerMode)
	}
	if err := (TimelapseConfig{TriggerMode: "bad", IntervalSec: 30, OutputFPS: 24}).Validate(); err == nil {
		t.Fatal("expected invalid trigger_mode to fail")
	}
	if err := (TimelapseConfig{TriggerMode: "layer", IntervalSec: 4, OutputFPS: 24}).Validate(); err == nil {
		t.Fatal("expected interval_sec < 5 to fail")
	}
	if err := (TimelapseConfig{TriggerMode: "layer", IntervalSec: 3601, OutputFPS: 24}).Validate(); err == nil {
		t.Fatal("expected interval_sec > 3600 to fail")
	}
	if err := (TimelapseConfig{TriggerMode: "layer", IntervalSec: 30, OutputFPS: 9}).Validate(); err == nil {
		t.Fatal("expected output_fps < 10 to fail")
	}
	if err := (TimelapseConfig{TriggerMode: "layer", IntervalSec: 30, OutputFPS: 61}).Validate(); err == nil {
		t.Fatal("expected output_fps > 60 to fail")
	}
	if err := (TimelapseConfig{TriggerMode: "both", IntervalSec: 5, OutputFPS: 10}).Validate(); err != nil {
		t.Fatalf("expected lower boundary TimelapseConfig valid, got %v", err)
	}
	if err := (TimelapseConfig{TriggerMode: "interval", IntervalSec: 3600, OutputFPS: 60}).Validate(); err != nil {
		t.Fatalf("expected upper boundary TimelapseConfig valid, got %v", err)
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
	for _, badAddr := range []string{
		"",
		"cam.example.com",
		":8890",
		"cam.example.com:0",
		"cam.example.com:65536",
		"cam.example.com:abc",
		" cam.example.com:8890",
		"cam.example.com:8890 ",
		"cam.example.com:+8890",
		"cam.example.com:08890",
		"cam.example.com:-8890",
		"cam.example.com?passphrase=evil:8890",
		"cam.example.com/path:8890",
		"cam.example.com#frag:8890",
		"user@cam.example.com:8890",
		"cam%20example.com:8890",
		"cam\texample.com:8890",
		"cam\nexample.com:8890",
		".cam.example.com:8890",
		"cam..example.com:8890",
		"cam.example.com.:8890",
		"-bad.example.com:8890",
		"bad-.example.com:8890",
		"cam.-bad.example.com:8890",
		"cam.bad-.example.com:8890",
		"-.example.com:8890",
		"[fe80::1%eth0]:8890",
	} {
		c := valid
		c.SRTAddress = badAddr
		if err := c.Validate(); err == nil {
			t.Fatalf("expected srt_address %q to fail", badAddr)
		}
	}

	// Valid IPv4 and IPv6 SRT addresses
	for _, goodAddr := range []string{"192.0.2.10:8890", "[2001:db8::1]:8890", "cam-01.example.com:8890"} {
		c := valid
		c.SRTAddress = goodAddr
		if err := c.Validate(); err != nil {
			t.Fatalf("expected srt_address %q to pass, got %v", goodAddr, err)
		}
	}

	// Control characters in SRTPassphrase rejected even when length is in 10..79.
	for _, badPass := range []string{
		"012345678\n9",
		"012345678\r9",
		"012345678\x009",
		"012345678\x1f9",
		"012345678\x7f9",
	} {
		c := valid
		c.SRTPassphrase = badPass
		if err := c.Validate(); err == nil {
			t.Fatalf("expected srt_passphrase %q with control char to fail", badPass)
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

func TestCommandAndEnumValidators(t *testing.T) {
	t.Parallel()

	// StreamMode
	for _, m := range []StreamMode{StreamModeOnDemand, StreamModeAlwaysOn} {
		if err := m.Validate(); err != nil {
			t.Fatalf("StreamMode(%q) should be valid: %v", m, err)
		}
	}
	if err := StreamMode("invalid").Validate(); err == nil {
		t.Fatal("expected invalid StreamMode rejected")
	}

	// AWBMode & TimelapseTriggerMode
	for _, awb := range []AWBMode{AWBModeAuto, AWBModeTungsten, AWBModeFluorescent, AWBModeIndoor, AWBModeDaylight, AWBModeCloudy} {
		if err := awb.Validate(); err != nil {
			t.Fatalf("AWBMode(%q) should be valid: %v", awb, err)
		}
	}
	if err := AWBMode("sepia").Validate(); err == nil {
		t.Fatal("expected invalid AWBMode rejected")
	}
	for _, tm := range []TimelapseTriggerMode{TimelapseTriggerLayer, TimelapseTriggerInterval, TimelapseTriggerBoth} {
		if err := tm.Validate(); err != nil {
			t.Fatalf("TimelapseTriggerMode(%q) should be valid: %v", tm, err)
		}
	}
	if err := TimelapseTriggerMode("manual").Validate(); err == nil {
		t.Fatal("expected invalid TimelapseTriggerMode rejected")
	}

	// StreamStatus & StreamStateEvent
	for _, st := range []StreamStatus{StreamStatusIdle, StreamStatusStarting, StreamStatusLive, StreamStatusStopping, StreamStatusError} {
		if err := st.Validate(); err != nil {
			t.Fatalf("StreamStatus(%q) should be valid: %v", st, err)
		}
		if err := (StreamStateEvent{Status: st, Detail: "pipeline detail\nline 2"}).Validate(); err != nil {
			t.Fatalf("StreamStateEvent(%q) should be valid: %v", st, err)
		}
	}
	for _, badStatus := range []StreamStatus{"", "running", "LIVE", "unknown"} {
		if err := badStatus.Validate(); err == nil {
			t.Fatalf("expected StreamStatus(%q) rejected", badStatus)
		}
		if err := (StreamStateEvent{Status: badStatus}).Validate(); err == nil {
			t.Fatalf("expected StreamStateEvent with status %q rejected", badStatus)
		}
	}
	if err := (StreamStateEvent{Status: StreamStatusError, Detail: "bad\x00detail"}).Validate(); err == nil {
		t.Fatal("expected StreamStateEvent with null byte in Detail rejected")
	}

	// FrameResultStatus & FrameResultPayload
	for _, fr := range []FrameResultStatus{FrameResultUploaded, FrameResultBusyStreaming, FrameResultError} {
		if err := fr.Validate(); err != nil {
			t.Fatalf("FrameResultStatus(%q) should be valid: %v", fr, err)
		}
		if err := (FrameResultPayload{Status: fr, Detail: "stderr line 1\nline 2"}).Validate(); err != nil {
			t.Fatalf("FrameResultPayload(%q) should be valid: %v", fr, err)
		}
	}
	for _, badFR := range []FrameResultStatus{"", "ok", "UPLOADED", "unknown"} {
		if err := badFR.Validate(); err == nil {
			t.Fatalf("expected FrameResultStatus(%q) rejected", badFR)
		}
		if err := (FrameResultPayload{Status: badFR}).Validate(); err == nil {
			t.Fatalf("expected FrameResultPayload with status %q rejected", badFR)
		}
	}
	if err := (FrameResultPayload{Status: FrameResultError, Detail: "bad\x00detail"}).Validate(); err == nil {
		t.Fatal("expected FrameResultPayload with null byte in Detail rejected")
	}

	// UpdateControlsCommand
	p, _ := PresetProfile("720p24")
	if err := (UpdateControlsCommand{Profile: p, Controls: CameraControls{RotationDeg: 90, AWB: string(AWBModeAuto)}}).Validate(); err != nil {
		t.Fatalf("expected valid UpdateControlsCommand, got %v", err)
	}
	if err := (UpdateControlsCommand{Profile: StreamProfile{}, Controls: CameraControls{}}).Validate(); err == nil {
		t.Fatal("expected invalid profile in UpdateControlsCommand rejected")
	}
	if err := (UpdateControlsCommand{Profile: p, Controls: CameraControls{RotationDeg: 45}}).Validate(); err == nil {
		t.Fatal("expected invalid controls in UpdateControlsCommand rejected")
	}

	// CaptureFrameCommand
	validCap := CaptureFrameCommand{
		Reason:      FrameCaptureReasonSnapshot,
		PrintJobID:  "job-1",
		LayerNum:    12,
		Controls:    CameraControls{RotationDeg: 180, AWB: string(AWBModeDaylight)},
		UploadToken: "tok_abc123",
	}
	if err := validCap.Validate(); err != nil {
		t.Fatalf("expected valid CaptureFrameCommand, got %v", err)
	}
	validTL := validCap
	validTL.Reason = FrameCaptureReasonTimelapse
	if err := validTL.Validate(); err != nil {
		t.Fatalf("expected valid timelapse CaptureFrameCommand, got %v", err)
	}

	badCaps := []CaptureFrameCommand{
		{Reason: "unknown", UploadToken: "tok"},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: ""},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: " tok"},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: "tok\n1"},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: "tok\x7f1"},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: "tok 1"},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: "tok", PrintJobID: "job\x00bad"},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: "tok", LayerNum: -1},
		{Reason: FrameCaptureReasonSnapshot, UploadToken: "tok", Controls: CameraControls{RotationDeg: 45}},
	}
	for _, bc := range badCaps {
		if err := bc.Validate(); err == nil {
			t.Fatalf("expected CaptureFrameCommand %+v to fail validation", bc)
		}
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

	t.Run("gcode_file fallback upgrade preserves counters while explicit subtask replacement resets counters", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState:    strPtr("RUNNING"),
			GCodeFile:     strPtr("plate_1.gcode"),
			LayerNum:      intPtr(15),
			TotalLayerNum: intPtr(100),
			ProgressPct:   intPtr(50),
			RemainingMin:  intPtr(20),
		}, t0)
		if state.SubtaskName != "plate_1.gcode" {
			t.Fatalf("expected gcode_file fallback, got %q", state.SubtaskName)
		}

		// Upgrading from gcode_file fallback to an explicit subtask_name must NOT wipe counters.
		state.ApplyDelta(PrinterDelta{
			SubtaskName: strPtr("Benchy.3mf"),
		}, t0.Add(time.Second))
		if state.SubtaskName != "Benchy.3mf" || state.LayerNum != 15 || state.TotalLayerNum != 100 || state.ProgressPct != 50 || state.RemainingMin != 20 {
			t.Fatalf("gcode_file -> explicit subtask_name upgrade wiped counters: %+v", state)
		}

		// Replacing an explicit subtask_name with a different explicit subtask_name resets counters before applying delta.
		state.ApplyDelta(PrinterDelta{
			SubtaskName: strPtr("NewModel.3mf"),
			LayerNum:    intPtr(1),
		}, t0.Add(2*time.Second))
		if state.SubtaskName != "NewModel.3mf" || state.LayerNum != 1 || state.ProgressPct != 0 || state.TotalLayerNum != 0 || state.RemainingMin != 0 {
			t.Fatalf("explicit subtask change did not reset stale progress: %+v", state)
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

	t.Run("IDLE clears and stays clear despite residual fields while still merging temps and speed", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState:    strPtr("RUNNING"),
			SubtaskName:   strPtr("PrintA.3mf"),
			LayerNum:      intPtr(50),
			TotalLayerNum: intPtr(100),
			ProgressPct:   intPtr(50),
			RemainingMin:  intPtr(30),
		}, t0)

		// Entering IDLE with residual job fields in the same delta must NOT repopulate them,
		// but must still update temperatures and print speed.
		state.ApplyDelta(PrinterDelta{
			GCodeState:      strPtr("IDLE"),
			SubtaskName:     strPtr("PrintA.3mf"),
			GCodeFile:       strPtr("plate_1.gcode"),
			LayerNum:        intPtr(50),
			TotalLayerNum:   intPtr(100),
			ProgressPct:     intPtr(50),
			RemainingMin:    intPtr(30),
			NozzleTempC:     f64Ptr(42.5),
			BedTempC:        f64Ptr(28.0),
			PrintSpeedLevel: intPtr(2),
		}, t0.Add(time.Second))
		if state.GCodeState != "IDLE" || state.SubtaskName != "" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
			t.Fatalf("entering IDLE repopulated residual job fields: %+v", state)
		}
		if state.NozzleTempC != 42.5 || state.BedTempC != 28.0 || state.PrintSpeedLevel != 2 {
			t.Fatalf("entering IDLE failed to merge temps/speed: %+v", state)
		}

		// Remaining IDLE with residual fields must stay cleared.
		state.ApplyDelta(PrinterDelta{
			SubtaskName:   strPtr("Residual.3mf"),
			GCodeFile:     strPtr("residual.gcode"),
			LayerNum:      intPtr(99),
			TotalLayerNum: intPtr(100),
			ProgressPct:   intPtr(99),
			RemainingMin:  intPtr(1),
			NozzleTempC:   f64Ptr(35.0),
		}, t0.Add(2*time.Second))
		if state.SubtaskName != "" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
			t.Fatalf("remaining IDLE repopulated residual job fields: %+v", state)
		}
		if state.NozzleTempC != 35.0 {
			t.Fatalf("remaining IDLE failed to merge nozzle temp: %+v", state)
		}
	})

	t.Run("RUNNING or PAUSE transitioning into PREPARE clears stale counters", func(t *testing.T) {
		for _, prev := range []string{"RUNNING", "PAUSE"} {
			var state PrinterState
			state.ApplyDelta(PrinterDelta{
				GCodeState:    strPtr(prev),
				SubtaskName:   strPtr("OldJob.3mf"),
				LayerNum:      intPtr(75),
				TotalLayerNum: intPtr(100),
				ProgressPct:   intPtr(75),
				RemainingMin:  intPtr(12),
			}, t0)

			state.ApplyDelta(PrinterDelta{
				GCodeState: strPtr("PREPARE"),
			}, t0.Add(time.Second))
			if state.GCodeState != "PREPARE" || state.SubtaskName != "" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
				t.Fatalf("%s -> PREPARE did not clear stale job counters: %+v", prev, state)
			}
		}
	})

	t.Run("FINISH and FAILED never overwrite existing SubtaskName or zero final stats", func(t *testing.T) {
		for _, term := range []string{"FINISH", "FAILED"} {
			var state PrinterState
			state.ApplyDelta(PrinterDelta{
				GCodeState:    strPtr("RUNNING"),
				SubtaskName:   strPtr("FinalPrint.3mf"),
				LayerNum:      intPtr(120),
				TotalLayerNum: intPtr(120),
				ProgressPct:   intPtr(100),
				RemainingMin:  intPtr(0),
			}, t0)

			// Delta on terminal state with empty subtask_name + gcode_file must NOT overwrite SubtaskName or zero stats.
			state.ApplyDelta(PrinterDelta{
				GCodeState:  strPtr(term),
				SubtaskName: strPtr(""),
				GCodeFile:   strPtr("plate_1.gcode"),
			}, t0.Add(time.Second))
			if state.SubtaskName != "FinalPrint.3mf" || state.LayerNum != 120 || state.TotalLayerNum != 120 || state.ProgressPct != 100 {
				t.Fatalf("%s overwrote existing SubtaskName or zeroed stats: %+v", term, state)
			}

			// Delta on terminal state when SubtaskName is empty MAY fall back to gcode_file without zeroing stats.
			var emptySub PrinterState
			emptySub.ApplyDelta(PrinterDelta{
				GCodeState:    strPtr(term),
				GCodeFile:     strPtr("recovered.gcode"),
				LayerNum:      intPtr(80),
				TotalLayerNum: intPtr(80),
				ProgressPct:   intPtr(100),
			}, t0)
			if emptySub.SubtaskName != "recovered.gcode" || emptySub.LayerNum != 80 || emptySub.ProgressPct != 100 {
				t.Fatalf("%s did not fall back to gcode_file when SubtaskName was empty: %+v", term, emptySub)
			}
		}
	})

	t.Run("ignores non-finite temperatures, clamps speed, and preserves comparability and JSON shape", func(t *testing.T) {
		var state PrinterState
		state.ApplyDelta(PrinterDelta{
			GCodeState:      strPtr("RUNNING"),
			NozzleTempC:     f64Ptr(215.0),
			NozzleTargetC:   f64Ptr(220.0),
			BedTempC:        f64Ptr(60.0),
			BedTargetC:      f64Ptr(60.0),
			PrintSpeedLevel: intPtr(2),
		}, t0)

		state.ApplyDelta(PrinterDelta{
			NozzleTempC:     f64Ptr(math.NaN()),
			NozzleTargetC:   f64Ptr(math.Inf(1)),
			BedTempC:        f64Ptr(math.Inf(-1)),
			BedTargetC:      f64Ptr(math.NaN()),
			PrintSpeedLevel: intPtr(-3),
		}, t0.Add(time.Second))

		if state.NozzleTempC != 215.0 || state.NozzleTargetC != 220.0 || state.BedTempC != 60.0 || state.BedTargetC != 60.0 {
			t.Fatalf("non-finite temperatures clobbered valid values: %+v", state)
		}
		if state.PrintSpeedLevel != 0 {
			t.Fatalf("PrintSpeedLevel = %d, want clamped to 0", state.PrintSpeedLevel)
		}

		// Verify struct comparability and absence of unexported fields in JSON.
		copyState := state
		if copyState != state {
			t.Fatal("expected PrinterState to remain comparable")
		}
		b, err := json.Marshal(state)
		if err != nil {
			t.Fatalf("json.Marshal(PrinterState): %v", err)
		}
		if strings.Contains(string(b), "subtaskFromGCodeFile") {
			t.Fatalf("unexported field leaked into JSON: %s", string(b))
		}
	})

	t.Run("partial deltas preceding initial RUNNING or PREPARE preserve job metadata", func(t *testing.T) {
		for _, firstState := range []string{"RUNNING", "PREPARE"} {
			var state PrinterState
			// Initial partial deltas arrive before gcode_state under read-only Bambu MQTT.
			state.ApplyDelta(PrinterDelta{
				SubtaskName:   strPtr("InitialBenchy.3mf"),
				LayerNum:      intPtr(24),
				TotalLayerNum: intPtr(150),
				ProgressPct:   intPtr(16),
				RemainingMin:  intPtr(38),
			}, t0)

			state.ApplyDelta(PrinterDelta{
				GCodeState: strPtr(firstState),
			}, t0.Add(time.Second))

			if state.GCodeState != firstState ||
				state.SubtaskName != "InitialBenchy.3mf" ||
				state.LayerNum != 24 ||
				state.TotalLayerNum != 150 ||
				state.ProgressPct != 16 ||
				state.RemainingMin != 38 {
				t.Fatalf("initial transition '' -> %s wiped partial-delta metadata: %+v", firstState, state)
			}
		}

		// Known prior states IDLE/FINISH/FAILED -> RUNNING must still reset stale fields.
		for _, prev := range []string{"IDLE", "FINISH", "FAILED"} {
			var state PrinterState
			state.GCodeState = prev
			state.SubtaskName = "StaleJob.3mf"
			state.LayerNum = 90
			state.TotalLayerNum = 100
			state.ProgressPct = 90
			state.RemainingMin = 5

			state.ApplyDelta(PrinterDelta{GCodeState: strPtr("RUNNING")}, t0.Add(2*time.Second))
			if state.GCodeState != "RUNNING" || state.SubtaskName != "" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
				t.Fatalf("%s -> RUNNING did not reset stale fields: %+v", prev, state)
			}
		}

		// Known non-PREPARE prior states -> PREPARE must still reset stale fields.
		for _, prev := range []string{"IDLE", "RUNNING", "PAUSE", "FINISH", "FAILED"} {
			var state PrinterState
			state.GCodeState = prev
			state.SubtaskName = "StaleJob.3mf"
			state.LayerNum = 40
			state.TotalLayerNum = 100
			state.ProgressPct = 40
			state.RemainingMin = 18

			state.ApplyDelta(PrinterDelta{GCodeState: strPtr("PREPARE")}, t0.Add(3*time.Second))
			if state.GCodeState != "PREPARE" || state.SubtaskName != "" || state.LayerNum != 0 || state.TotalLayerNum != 0 || state.ProgressPct != 0 || state.RemainingMin != 0 {
				t.Fatalf("%s -> PREPARE did not reset stale fields: %+v", prev, state)
			}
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
	for _, okThresh := range []float64{1, 50, 100} {
		if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(okThresh)}).Validate(); err != nil {
			t.Fatalf("expected UpdateAlertRuleRequest threshold %v valid, got %v", okThresh, err)
		}
	}
	for _, badThresh := range []float64{-1, 0, 0.99, 100.01, 500, math.Inf(1), math.Inf(-1)} {
		if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(badThresh)}).Validate(); err == nil {
			t.Fatalf("expected UpdateAlertRuleRequest threshold %v rejected", badThresh)
		}
	}
	for _, okCool := range []int{0, 300, 7 * 24 * 3600} {
		if err := (UpdateAlertRuleRequest{CooldownSec: intPtr(okCool)}).Validate(); err != nil {
			t.Fatalf("expected cooldown %d valid, got %v", okCool, err)
		}
		if err := (UpdateAlertRuleRequest{CooldownSec: intPtr(okCool)}).ValidateForRule(AlertRulePiOverheat); err != nil {
			t.Fatalf("expected ValidateForRule cooldown %d valid, got %v", okCool, err)
		}
	}
	for _, badCool := range []int{-1, 7*24*3600 + 1} {
		if err := (UpdateAlertRuleRequest{CooldownSec: intPtr(badCool)}).Validate(); err == nil {
			t.Fatalf("expected cooldown %d rejected", badCool)
		}
		if err := (UpdateAlertRuleRequest{CooldownSec: intPtr(badCool)}).ValidateForRule(AlertRulePiOverheat); err == nil {
			t.Fatalf("expected ValidateForRule cooldown %d rejected", badCool)
		}
	}

	// StartTimelapseRequest boundary and trigger_mode validation
	for _, validReq := range []StartTimelapseRequest{
		{},
		{TriggerMode: string(TimelapseTriggerLayer), IntervalSec: 5, OutputFPS: 10},
		{TriggerMode: string(TimelapseTriggerInterval), IntervalSec: 3600, OutputFPS: 60},
		{TriggerMode: string(TimelapseTriggerBoth), IntervalSec: 30, OutputFPS: 24},
	} {
		if err := validReq.Validate(); err != nil {
			t.Fatalf("expected StartTimelapseRequest %+v valid, got %v", validReq, err)
		}
	}
	for _, invalidReq := range []StartTimelapseRequest{
		{IntervalSec: 3},
		{IntervalSec: 4},
		{IntervalSec: 3601},
		{OutputFPS: 9},
		{OutputFPS: 61},
		{TriggerMode: "invalid"},
	} {
		if err := invalidReq.Validate(); err == nil {
			t.Fatalf("expected StartTimelapseRequest %+v rejected", invalidReq)
		}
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
	if err := (MediaMeta{DisplayRotationDeg: 270}).Validate(); err != nil {
		t.Fatalf("expected 270 deg MediaMeta valid, got %v", err)
	}
	if err := (MediaMeta{DisplayRotationDeg: 180}).Validate(); err == nil {
		t.Fatal("expected 180 deg MediaMeta rejected per hardware/display rotation separation")
	}
	if err := (MediaMeta{DisplayRotationDeg: 45}).Validate(); err == nil {
		t.Fatal("expected invalid MediaMeta rotation rejected")
	}
	if err := (MediaMeta{Frames: -1}).Validate(); err == nil {
		t.Fatal("expected negative MediaMeta.Frames rejected")
	}
	if err := (MediaMeta{FPS: -1}).Validate(); err == nil {
		t.Fatal("expected negative MediaMeta.FPS rejected")
	}

	// UpdateCameraControlsRequest validation
	validProf, _ := PresetProfile("720p24")
	validMode := StreamModeAlwaysOn
	badMode := StreamMode("invalid")
	validTL := DefaultTimelapseConfig()
	badTL := TimelapseConfig{TriggerMode: "bogus", IntervalSec: 30, OutputFPS: 24}
	validCtrl := CameraControls{RotationDeg: 90, EV: 0.5, AWB: string(AWBModeDaylight)}
	badCtrl := CameraControls{RotationDeg: 45}
	badProf := StreamProfile{Width: 100, Height: 100, FPS: 15, BitrateKbps: 1000, KeyframeSec: 2}

	for _, validReq := range []UpdateCameraControlsRequest{
		{},
		{Preset: "1080p15"},
		{Preset: "720p24", Profile: &validProf, Controls: &validCtrl, Mode: &validMode, TimelapseConfig: &validTL},
	} {
		if err := validReq.Validate(); err != nil {
			t.Fatalf("expected UpdateCameraControlsRequest %+v valid, got %v", validReq, err)
		}
	}
	for _, invalidReq := range []UpdateCameraControlsRequest{
		{Preset: "4k60"},
		{Profile: &badProf},
		{Controls: &badCtrl},
		{Mode: &badMode},
		{TimelapseConfig: &badTL},
	} {
		if err := invalidReq.Validate(); err == nil {
			t.Fatalf("expected UpdateCameraControlsRequest %+v rejected", invalidReq)
		}
	}

	// Per-rule alert threshold semantics.
	if !AlertRuleQuotaWarn.SupportsThreshold() || !AlertRulePiOverheat.SupportsThreshold() {
		t.Fatal("expected quota_warn and pi_overheat to support thresholds")
	}
	for _, rk := range []AlertRuleKey{
		AlertRulePrintStarted, AlertRulePrintFinished, AlertRulePrintFailed,
		AlertRulePiThrottled, AlertRuleCameraOnline, AlertRuleCameraOffline,
	} {
		if rk.SupportsThreshold() {
			t.Fatalf("expected %q not to support threshold", rk)
		}
		if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(50)}).ValidateForRule(rk); err == nil {
			t.Fatalf("expected threshold rejected for rule %q", rk)
		}
		if err := (UpdateAlertRuleRequest{CooldownSec: intPtr(60)}).ValidateForRule(rk); err != nil {
			t.Fatalf("expected cooldown-only update valid for %q, got %v", rk, err)
		}
	}
	// quota_warn allows 1..100
	for _, okVal := range []float64{1, 85.5, 100} {
		if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(okVal)}).ValidateForRule(AlertRuleQuotaWarn); err != nil {
			t.Fatalf("quota_warn threshold %v should be valid, got %v", okVal, err)
		}
	}
	for _, badVal := range []float64{0, 0.9, 100.1, math.NaN(), math.Inf(1)} {
		if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(badVal)}).ValidateForRule(AlertRuleQuotaWarn); err == nil {
			t.Fatalf("quota_warn threshold %v should be rejected", badVal)
		}
	}
	// pi_overheat allows 40..100
	for _, okVal := range []float64{40, 72.5, 100} {
		if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(okVal)}).ValidateForRule(AlertRulePiOverheat); err != nil {
			t.Fatalf("pi_overheat threshold %v should be valid, got %v", okVal, err)
		}
	}
	for _, badVal := range []float64{39.9, 100.1, math.NaN(), math.Inf(-1)} {
		if err := (UpdateAlertRuleRequest{ThresholdValue: f64Ptr(badVal)}).ValidateForRule(AlertRulePiOverheat); err == nil {
			t.Fatalf("pi_overheat threshold %v should be rejected", badVal)
		}
	}

	// UpdateAlertChannelRequest with explicit JSON null config is treated as omitted (PATCH semantics).
	if err := (UpdateAlertChannelRequest{
		Name:   strPtr("Renamed"),
		Config: json.RawMessage(`null`),
	}).Validate(); err != nil {
		t.Fatalf("expected null config accepted in UpdateAlertChannelRequest, got %v", err)
	}
	if err := (UpdateAlertChannelRequest{
		Config: json.RawMessage(`  null  `),
	}).Validate(); err != nil {
		t.Fatalf("expected padded null config accepted in UpdateAlertChannelRequest, got %v", err)
	}
	if err := (UpdateAlertChannelRequest{
		Config: json.RawMessage(`["not-an-object"]`),
	}).Validate(); err == nil {
		t.Fatal("expected non-object config rejected in UpdateAlertChannelRequest")
	}

	// UTF-8 rune character bounds (multi-byte runes counted as characters, with byte cap on passwords).
	// 100 2-byte runes = 200 bytes -> valid for channel name (<= 100 runes), 101 runes -> rejected.
	name100 := strings.Repeat("é", 100)
	name101 := strings.Repeat("é", 101)
	if err := (CreateAlertChannelRequest{Kind: AlertChannelWebhook, Name: name100, Config: json.RawMessage(`{"url":"https://example.com"}`)}).Validate(); err != nil {
		t.Fatalf("expected 100-rune channel name valid, got %v", err)
	}
	if err := (CreateAlertChannelRequest{Kind: AlertChannelWebhook, Name: name101, Config: json.RawMessage(`{"url":"https://example.com"}`)}).Validate(); err == nil {
		t.Fatal("expected 101-rune channel name rejected")
	}
	if err := (UpdateAlertChannelRequest{Name: &name100}).Validate(); err != nil {
		t.Fatalf("expected 100-rune update channel name valid, got %v", err)
	}
	if err := (UpdateAlertChannelRequest{Name: &name101}).Validate(); err == nil {
		t.Fatal("expected 101-rune update channel name rejected")
	}
	// 120 2-byte runes valid for StartTimelapseRequest.Title, 121 rejected.
	if err := (StartTimelapseRequest{Title: strings.Repeat("é", 120)}).Validate(); err != nil {
		t.Fatalf("expected 120-rune timelapse title valid, got %v", err)
	}
	if err := (StartTimelapseRequest{Title: strings.Repeat("é", 121)}).Validate(); err == nil {
		t.Fatal("expected 121-rune timelapse title rejected")
	}
	// 7 2-byte runes (14 bytes) rejected as < 8 characters; 8 2-byte runes accepted; > 1024 bytes rejected.
	if err := (ChangePasswordRequest{CurrentPassword: "old-pass", NewPassword: strings.Repeat("é", 7)}).Validate(); err == nil {
		t.Fatal("expected 7-rune (14-byte) new_password rejected")
	}
	if err := (ChangePasswordRequest{CurrentPassword: "old-pass", NewPassword: strings.Repeat("é", 8)}).Validate(); err != nil {
		t.Fatalf("expected 8-rune new_password accepted, got %v", err)
	}
	if err := (ChangePasswordRequest{CurrentPassword: "old-pass", NewPassword: strings.Repeat("é", 513)}).Validate(); err == nil {
		t.Fatal("expected >1024-byte new_password rejected for Argon2id DoS cap")
	}

	// TimelapseStatus includes interval_sec.
	tsRaw, err := json.Marshal(TimelapseStatus{CameraID: "cam-1", Active: true, TriggerMode: string(TimelapseTriggerInterval), IntervalSec: 30})
	if err != nil || !strings.Contains(string(tsRaw), `"interval_sec":30`) {
		t.Fatalf("expected interval_sec in TimelapseStatus JSON, got %s err=%v", string(tsRaw), err)
	}
}
