package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadValidConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "edge.yaml")
	content := `
backend:
  url: https://cam.example.com
  token: a1cam_test_token
camera:
  default_preset: 1080p15
  controls:
    rotation_deg: 180
    awb: auto
printer:
  enabled: true
  host: 192.168.1.50
  port: 8883
  serial: 0309DA000000001
  access_code: "12345678"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if cfg.Camera.Controls.RotationDeg != 180 {
		t.Fatalf("rotation_deg = %d, want 180", cfg.Camera.Controls.RotationDeg)
	}
	if cfg.Thermal.WarnTempC != 72.0 {
		t.Fatalf("default warn_temp_c = %.1f, want 72.0", cfg.Thermal.WarnTempC)
	}
}

func TestValidateRejectsMissingPrinterCredentials(t *testing.T) {
	t.Parallel()

	cfg := Default()
	cfg.Backend.URL = "https://cam.example.com"
	cfg.Backend.Token = "a1cam_token"
	cfg.Printer.Enabled = true
	cfg.Printer.Host = "192.168.1.50"

	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error when printer serial/access_code missing")
	}

	cfg.Printer.Serial = "0309DA000000001"
	cfg.Printer.AccessCode = "12345678"
	cfg.Printer.TLSSHA256 = "not-a-valid-sha256"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for invalid printer.tls_sha256")
	}
	cfg.Printer.TLSSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid printer.tls_sha256, got %v", err)
	}
}

func TestValidateRejectsWarnTempCAtOrBelowHysteresis(t *testing.T) {
	t.Parallel()

	for _, warn := range []float64{-5.0, 0.0, 1.5, 2.0, math.NaN(), math.Inf(1)} {
		cfg := Default()
		cfg.Backend.URL = "https://cam.example.com"
		cfg.Backend.Token = "a1cam_token"
		cfg.Thermal.WarnTempC = warn
		cfg.Thermal.StepDownTempC = 82.0
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected Validate() to reject warn_temp_c=%v", warn)
		}
	}

	cfg := Default()
	cfg.Backend.URL = "https://cam.example.com"
	cfg.Backend.Token = "a1cam_token"
	cfg.Thermal.WarnTempC = 2.1
	cfg.Thermal.StepDownTempC = 5.0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected warn_temp_c=2.1 (> 2.0) to be accepted, got %v", err)
	}
}
