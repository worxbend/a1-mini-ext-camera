package protocol

import (
	"encoding/json"
	"testing"
	"time"
)

func TestEnvelopeRoundTrip(t *testing.T) {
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
}

func TestPresetsRotationSplitAndSRTStreamID(t *testing.T) {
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

	if err := (StreamProfile{Width: 100, Height: 100, FPS: 15, BitrateKbps: 1000, KeyframeSec: 2}).Validate(); err == nil {
		t.Fatal("expected small resolution to fail validation")
	}

	if err := (CameraControls{RotationDeg: 45}).Validate(); err == nil {
		t.Fatal("expected invalid rotation to fail validation")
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

	cmd := StartStreamCommand{StreamPath: "cam_a1mini", PublishUser: "edge", PublishToken: "tok_abc123"}
	gotID, err := cmd.FormatSRTStreamID()
	if err != nil {
		t.Fatalf("FormatSRTStreamID failed: %v", err)
	}
	if want := "#!::m=publish,r=cam_a1mini,u=edge,s=tok_abc123"; gotID != want {
		t.Fatalf("streamid = %q, want %q", gotID, want)
	}

	badCmd := StartStreamCommand{StreamPath: "cam,inject", PublishUser: "edge", PublishToken: "tok"}
	if _, err := badCmd.FormatSRTStreamID(); err == nil {
		t.Fatal("expected comma in stream_path to be rejected")
	}
}

func TestPrinterStateApplyDeltaPreservesUnchangedFields(t *testing.T) {
	t.Parallel()

	var state PrinterState
	t0 := time.Date(2026, time.December, 20, 1, 0, 0, 0, time.UTC)

	var first PrinterDelta
	if err := json.Unmarshal([]byte(`{
		"gcode_state": "RUNNING",
		"subtask_name": "3DBenchy.gcode.3mf",
		"layer_num": 12,
		"total_layer_num": 180,
		"mc_percent": 7,
		"nozzle_temper": 220.5,
		"bed_temper": 60.0
	}`), &first); err != nil {
		t.Fatalf("unmarshal first delta: %v", err)
	}
	state.ApplyDelta(first, t0)

	// Second message only reports a nozzle temperature tick (partial delta).
	var second PrinterDelta
	if err := json.Unmarshal([]byte(`{"nozzle_temper": 221.1}`), &second); err != nil {
		t.Fatalf("unmarshal second delta: %v", err)
	}
	state.ApplyDelta(second, t0.Add(time.Second))

	if state.GCodeState != "RUNNING" || state.SubtaskName != "3DBenchy.gcode.3mf" || state.LayerNum != 12 || state.TotalLayerNum != 180 || state.BedTempC != 60.0 {
		t.Fatalf("partial delta clobbered cached fields: %+v", state)
	}
	if state.NozzleTempC != 221.1 {
		t.Fatalf("NozzleTempC = %.1f, want 221.1", state.NozzleTempC)
	}
}
