package protocol

import (
	"encoding/json"
	"testing"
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

func TestPresetsAndValidation(t *testing.T) {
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

	if err := (CameraControls{RotationDeg: 90, EV: 0.5, AWB: "daylight"}).Validate(); err != nil {
		t.Fatalf("expected valid controls, got %v", err)
	}
}
