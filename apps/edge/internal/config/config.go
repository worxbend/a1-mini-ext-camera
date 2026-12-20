package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// Config defines the runtime configuration for a1cam-edge on Raspberry Pi Zero 2 W.
type Config struct {
	Backend   BackendConfig   `yaml:"backend"`
	Camera    CameraConfig    `yaml:"camera"`
	Thermal   ThermalConfig   `yaml:"thermal"`
	Printer   PrinterConfig   `yaml:"printer"`
	Telemetry TelemetryConfig `yaml:"telemetry"`
}

type BackendConfig struct {
	URL   string `yaml:"url"`   // e.g. https://cam.example.com
	Token string `yaml:"token"` // per-camera revocable bearer token
}

type CameraConfig struct {
	DefaultPreset string                  `yaml:"default_preset"` // 1080p15, 720p24, 480p15
	Controls      protocol.CameraControls `yaml:"controls"`
	RpicamVidBin  string                  `yaml:"rpicam_vid_bin"`
	RpicamStill   string                  `yaml:"rpicam_still_bin"`
	FFmpegBin     string                  `yaml:"ffmpeg_bin"`
}

type ThermalConfig struct {
	WarnTempC     float64 `yaml:"warn_temp_c"`
	StepDownTempC float64 `yaml:"step_down_temp_c"`
}

// PrinterConfig enables optional strictly read-only Bambu Lab A1 mini LAN MQTT telemetry.
type PrinterConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Host       string `yaml:"host"`
	Port       int    `yaml:"port"`
	Serial     string `yaml:"serial"`
	AccessCode string `yaml:"access_code"`
	TLSSHA256  string `yaml:"tls_sha256"` // optional 64-hex leaf cert SHA-256 pin
}

type TelemetryConfig struct {
	IntervalSec int `yaml:"interval_sec"`
}

// LoadFile reads and validates edge YAML configuration with environment overrides.
func LoadFile(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %q: %w", path, err)
	}

	cfg := Default()
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %q: %w", path, err)
	}

	if envToken := strings.TrimSpace(os.Getenv("A1CAM_EDGE_TOKEN")); envToken != "" {
		cfg.Backend.Token = envToken
	}
	if envCode := strings.TrimSpace(os.Getenv("A1CAM_PRINTER_ACCESS_CODE")); envCode != "" {
		cfg.Printer.AccessCode = envCode
	}

	cfg.Normalize()

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Normalize trims surrounding whitespace from canonical configuration fields so
// validated values match runtime values.
func (c *Config) Normalize() {
	c.Backend.URL = strings.TrimSpace(c.Backend.URL)
	c.Backend.Token = strings.TrimSpace(c.Backend.Token)
	c.Printer.Host = strings.TrimSpace(c.Printer.Host)
	c.Printer.AccessCode = strings.TrimSpace(c.Printer.AccessCode)
	c.Printer.TLSSHA256 = strings.TrimSpace(c.Printer.TLSSHA256)
}

// Default returns safe defaults tuned for a passively cooled Pi Zero 2 W.
func Default() Config {
	return Config{
		Camera: CameraConfig{
			DefaultPreset: "1080p15",
			Controls: protocol.CameraControls{
				RotationDeg: 0,
				AWB:         "auto",
			},
			RpicamVidBin: "rpicam-vid",
			RpicamStill:  "rpicam-still",
			FFmpegBin:    "ffmpeg",
		},
		Thermal: ThermalConfig{
			WarnTempC:     72.0,
			StepDownTempC: 82.0,
		},
		Printer: PrinterConfig{
			Port: 8883,
		},
		Telemetry: TelemetryConfig{
			IntervalSec: 5,
		},
	}
}

// Validate checks required fields and invariants.
func (c Config) Validate() error {
	u, err := url.Parse(strings.TrimSpace(c.Backend.URL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("backend.url must be a valid http(s) URL, got %q", c.Backend.URL)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("backend.url must not contain userinfo, query, or fragment")
	}
	if strings.TrimSpace(c.Backend.Token) == "" {
		return fmt.Errorf("backend.token (or A1CAM_EDGE_TOKEN) must not be empty")
	}
	if _, ok := protocol.PresetProfile(c.Camera.DefaultPreset); !ok {
		return fmt.Errorf("camera.default_preset %q is not a supported preset", c.Camera.DefaultPreset)
	}
	if err := c.Camera.Controls.Validate(); err != nil {
		return fmt.Errorf("camera.controls: %w", err)
	}
	if !(c.Thermal.WarnTempC > 2.0) || math.IsInf(c.Thermal.WarnTempC, 0) ||
		!(c.Thermal.StepDownTempC > c.Thermal.WarnTempC) || math.IsInf(c.Thermal.StepDownTempC, 0) {
		return fmt.Errorf("thermal thresholds invalid (warn=%.1f must be > 2.0, step_down=%.1f must be > warn)", c.Thermal.WarnTempC, c.Thermal.StepDownTempC)
	}
	if c.Telemetry.IntervalSec < 1 {
		return fmt.Errorf("telemetry.interval_sec must be >= 1, got %d", c.Telemetry.IntervalSec)
	}
	if c.Printer.Enabled {
		if strings.TrimSpace(c.Printer.Host) == "" {
			return fmt.Errorf("printer.host is required when printer.enabled is true")
		}
		if err := ValidatePrinterSerial(c.Printer.Serial); err != nil {
			return fmt.Errorf("printer.serial: %w", err)
		}
		if strings.TrimSpace(c.Printer.AccessCode) == "" {
			return fmt.Errorf("printer.access_code (or A1CAM_PRINTER_ACCESS_CODE) is required when printer.enabled is true")
		}
		if c.Printer.Port <= 0 || c.Printer.Port > 65535 {
			return fmt.Errorf("printer.port must be 1..65535, got %d", c.Printer.Port)
		}
		if pin := strings.TrimSpace(c.Printer.TLSSHA256); pin != "" {
			if !isHexSHA256(pin) {
				return fmt.Errorf("printer.tls_sha256 must be a 64-character hex SHA-256 fingerprint")
			}
		}
	}
	return nil
}

// ValidatePrinterSerial ensures the Bambu printer serial contains no MQTT wildcards,
// topic separators, whitespace, or control characters so subscriptions stay pinned to
// device/<serial>/report.
func ValidatePrinterSerial(serial string) error {
	if serial == "" {
		return fmt.Errorf("must not be empty")
	}
	for _, r := range serial {
		if r == '+' || r == '#' || r == '/' || unicode.IsSpace(r) || r < 0x20 || r == 0x7f {
			return fmt.Errorf("contains forbidden character %q (MQTT wildcards, '/', whitespace, and control chars are rejected)", r)
		}
	}
	return nil
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}
