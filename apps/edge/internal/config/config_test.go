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

func TestLoadFileNormalizesTrimmedFields(t *testing.T) {
	t.Parallel()

	const pin = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	path := filepath.Join(dir, "edge.yaml")
	content := `
backend:
  url: "  https://cam.example.com/edge  \t"
  token: "  a1cam_trimmed_token  "
printer:
  enabled: true
  host: "  192.168.1.50 \t"
  port: 8883
  serial: "0309DA000000001"
  access_code: "  12345678  "
  tls_sha256: "  ` + pin + `  "
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}

	cfg, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if cfg.Backend.URL != "https://cam.example.com/edge" {
		t.Fatalf("Backend.URL = %q, want trimmed URL", cfg.Backend.URL)
	}
	if cfg.Backend.Token != "a1cam_trimmed_token" {
		t.Fatalf("Backend.Token = %q, want trimmed token", cfg.Backend.Token)
	}
	if cfg.Printer.Host != "192.168.1.50" {
		t.Fatalf("Printer.Host = %q, want trimmed host", cfg.Printer.Host)
	}
	if cfg.Printer.AccessCode != "12345678" {
		t.Fatalf("Printer.AccessCode = %q, want trimmed access_code", cfg.Printer.AccessCode)
	}
	if cfg.Printer.TLSSHA256 != pin {
		t.Fatalf("Printer.TLSSHA256 = %q, want trimmed pin %q", cfg.Printer.TLSSHA256, pin)
	}
}

func TestLoadFileEnvOverridePrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "edge.yaml")
	content := `
backend:
  url: https://cam.example.com
  token: yaml_token
printer:
  enabled: true
  host: 192.168.1.50
  port: 8883
  serial: 0309DA000000001
  access_code: "yaml_code"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}

	t.Run("non-empty env vars override yaml values and are trimmed", func(t *testing.T) {
		t.Setenv("A1CAM_EDGE_TOKEN", "  env_edge_token  ")
		t.Setenv("A1CAM_PRINTER_ACCESS_CODE", "\t87654321\n")

		cfg, err := LoadFile(path)
		if err != nil {
			t.Fatalf("LoadFile failed: %v", err)
		}
		if cfg.Backend.Token != "env_edge_token" {
			t.Fatalf("Backend.Token = %q, want env_edge_token", cfg.Backend.Token)
		}
		if cfg.Printer.AccessCode != "87654321" {
			t.Fatalf("Printer.AccessCode = %q, want 87654321", cfg.Printer.AccessCode)
		}
	})

	t.Run("whitespace-only env vars fall back to yaml values", func(t *testing.T) {
		t.Setenv("A1CAM_EDGE_TOKEN", "   \t ")
		t.Setenv("A1CAM_PRINTER_ACCESS_CODE", "   ")

		cfg, err := LoadFile(path)
		if err != nil {
			t.Fatalf("LoadFile failed: %v", err)
		}
		if cfg.Backend.Token != "yaml_token" {
			t.Fatalf("Backend.Token = %q, want yaml_token", cfg.Backend.Token)
		}
		if cfg.Printer.AccessCode != "yaml_code" {
			t.Fatalf("Printer.AccessCode = %q, want yaml_code", cfg.Printer.AccessCode)
		}
	})

	t.Run("env vars satisfy missing yaml secrets", func(t *testing.T) {
		minimalPath := filepath.Join(dir, "minimal.yaml")
		minimal := `
backend:
  url: https://cam.example.com
printer:
  enabled: true
  host: 192.168.1.50
  serial: 0309DA000000001
`
		if err := os.WriteFile(minimalPath, []byte(minimal), 0o600); err != nil {
			t.Fatalf("write minimal config: %v", err)
		}
		t.Setenv("A1CAM_EDGE_TOKEN", "env_only_token")
		t.Setenv("A1CAM_PRINTER_ACCESS_CODE", "env_only_code")

		cfg, err := LoadFile(minimalPath)
		if err != nil {
			t.Fatalf("LoadFile with env-only secrets failed: %v", err)
		}
		if cfg.Backend.Token != "env_only_token" || cfg.Printer.AccessCode != "env_only_code" {
			t.Fatalf("unexpected env-only secrets: token=%q code=%q", cfg.Backend.Token, cfg.Printer.AccessCode)
		}
	})
}

func TestValidateRejectsBackendURLUserinfoQueryAndFragment(t *testing.T) {
	t.Parallel()

	badURLs := []string{
		"https://user:pass@cam.example.com",
		"https://user@cam.example.com/edge",
		"https://cam.example.com?token=secret",
		"https://cam.example.com/edge?foo=bar",
		"https://cam.example.com?",
		"https://cam.example.com#frag",
		"https://cam.example.com/edge#section",
	}

	for _, rawURL := range badURLs {
		cfg := Default()
		cfg.Backend.URL = rawURL
		cfg.Backend.Token = "a1cam_token"
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected Validate() to reject backend.url %q", rawURL)
		}
	}

	goodURLs := []string{
		"https://cam.example.com",
		"https://cam.example.com:8443",
		"http://127.0.0.1:8080/prefix",
	}
	for _, rawURL := range goodURLs {
		cfg := Default()
		cfg.Backend.URL = rawURL
		cfg.Backend.Token = "a1cam_token"
		if err := cfg.Validate(); err != nil {
			t.Fatalf("expected Validate() to accept backend.url %q, got %v", rawURL, err)
		}
	}
}
