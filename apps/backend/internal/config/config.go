package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// StorageDriver selects where durable snapshots, recordings, timelapses, and backups live.
type StorageDriver string

const (
	StorageDriverLocal StorageDriver = "local"
	StorageDriverOCI   StorageDriver = "oci"
)

// OCIAuthMode selects how the Native OCI Go SDK authenticates to Oracle Object Storage.
type OCIAuthMode string

const (
	OCIAuthInstancePrincipal OCIAuthMode = "instance_principal"
	OCIAuthAPIKey            OCIAuthMode = "api_key"
)

// StorageConfig configures durable media storage and local ephemeral staging.
type StorageConfig struct {
	Driver       StorageDriver
	LocalRootDir string // used when Driver == local
	StagingDir   string // ephemeral local dir for active MediaMTX segments & raw timelapse JPEGs
	QuotaGB      int    // FIFO byte budget (default 18 GB to stay safely under 20 GB OCI Always Free)

	// Oracle Object Storage settings (used when Driver == oci)
	OCIAuthMode  OCIAuthMode
	OCINamespace string
	OCIBucket    string
	OCIRegion    string
	OCIKeyPrefix string
}

// Config holds runtime settings for the OCI control-plane backend.
type Config struct {
	HTTPAddr        string
	DataDir         string
	Storage         StorageConfig
	IdleGrace       time.Duration
	MediaMTXRTSPURL string
	MediaMTXAPIURL  string
	SRTPassphrase   string
	PublicURL       string
	LogLevel        string
}

// Load reads Config from environment variables with safe defaults.
func Load() (Config, error) {
	quotaGB, err := envInt("A1CAM_STORAGE_QUOTA_GB", 18)
	if err != nil {
		return Config{}, err
	}
	idleGraceSec, err := envInt("A1CAM_IDLE_GRACE_SEC", 60)
	if err != nil {
		return Config{}, err
	}

	cfg := Config{
		HTTPAddr: envOrDefault("A1CAM_HTTP_ADDR", ":8080"),
		DataDir:  envOrDefault("A1CAM_DATA_DIR", "./data/db"),
		Storage: StorageConfig{
			Driver:       StorageDriver(strings.ToLower(envOrDefault("A1CAM_STORAGE_DRIVER", string(StorageDriverLocal)))),
			LocalRootDir: envOrDefault("A1CAM_MEDIA_DIR", "./data/media"),
			StagingDir:   envOrDefault("A1CAM_STAGING_DIR", "./data/staging"),
			QuotaGB:      quotaGB,
			OCIAuthMode:  OCIAuthMode(strings.ToLower(envOrDefault("A1CAM_OCI_AUTH_MODE", string(OCIAuthInstancePrincipal)))),
			OCINamespace: strings.TrimSpace(os.Getenv("A1CAM_OCI_NAMESPACE")),
			OCIBucket:    strings.TrimSpace(os.Getenv("A1CAM_OCI_BUCKET")),
			OCIRegion:    strings.TrimSpace(os.Getenv("A1CAM_OCI_REGION")),
			OCIKeyPrefix: strings.Trim(strings.TrimSpace(os.Getenv("A1CAM_OCI_KEY_PREFIX")), "/"),
		},
		IdleGrace:       time.Duration(idleGraceSec) * time.Second,
		MediaMTXRTSPURL: envOrDefault("A1CAM_MEDIAMTX_RTSP_URL", "rtsp://mediamtx:8554"),
		MediaMTXAPIURL:  envOrDefault("A1CAM_MEDIAMTX_API_URL", "http://mediamtx:9997"),
		SRTPassphrase:   strings.TrimSpace(os.Getenv("A1CAM_SRT_PASSPHRASE")),
		PublicURL:       envOrDefault("A1CAM_PUBLIC_URL", "http://localhost:8080"),
		LogLevel:        envOrDefault("A1CAM_LOG_LEVEL", "info"),
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate verifies required runtime constraints.
func (c Config) Validate() error {
	if c.HTTPAddr == "" {
		return fmt.Errorf("A1CAM_HTTP_ADDR must not be empty")
	}
	if c.IdleGrace < 5*time.Second {
		return fmt.Errorf("A1CAM_IDLE_GRACE_SEC must be >= 5s, got %s", c.IdleGrace)
	}
	if c.SRTPassphrase != "" && (len(c.SRTPassphrase) < 10 || len(c.SRTPassphrase) > 79) {
		return fmt.Errorf("A1CAM_SRT_PASSPHRASE must be 10..79 characters when set (SRT spec), got %d", len(c.SRTPassphrase))
	}
	if err := c.Storage.Validate(); err != nil {
		return err
	}
	return nil
}

// Validate checks storage driver and Oracle Object Storage constraints.
func (s StorageConfig) Validate() error {
	if s.QuotaGB < 1 {
		return fmt.Errorf("A1CAM_STORAGE_QUOTA_GB must be >= 1, got %d", s.QuotaGB)
	}
	if strings.TrimSpace(s.StagingDir) == "" {
		return fmt.Errorf("A1CAM_STAGING_DIR must not be empty")
	}
	switch s.Driver {
	case StorageDriverLocal:
		if strings.TrimSpace(s.LocalRootDir) == "" {
			return fmt.Errorf("A1CAM_MEDIA_DIR must not be empty when A1CAM_STORAGE_DRIVER=local")
		}
	case StorageDriverOCI:
		switch s.OCIAuthMode {
		case OCIAuthInstancePrincipal, OCIAuthAPIKey:
		default:
			return fmt.Errorf("invalid A1CAM_OCI_AUTH_MODE %q (expected instance_principal or api_key)", s.OCIAuthMode)
		}
		if s.OCINamespace == "" {
			return fmt.Errorf("A1CAM_OCI_NAMESPACE is required when A1CAM_STORAGE_DRIVER=oci")
		}
		if s.OCIBucket == "" {
			return fmt.Errorf("A1CAM_OCI_BUCKET is required when A1CAM_STORAGE_DRIVER=oci")
		}
	default:
		return fmt.Errorf("invalid A1CAM_STORAGE_DRIVER %q (expected local or oci)", s.Driver)
	}
	return nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("parse %s=%q: %w", key, v, err)
	}
	return n, nil
}
