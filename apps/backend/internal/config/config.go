package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"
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
	OCIAuthMode   OCIAuthMode
	OCINamespace  string
	OCIBucket     string
	OCIRegion     string
	OCIKeyPrefix  string
	OCIConfigPath string // optional path when OCIAuthMode == api_key
	OCIProfile    string // optional profile name (default DEFAULT)
}

// Config holds runtime settings for the OCI control-plane backend.
type Config struct {
	HTTPAddr         string
	DataDir          string
	Storage          StorageConfig
	IdleGrace        time.Duration
	OfflineGrace     time.Duration
	MediaMTXRTSPURL  string
	MediaMTXAPIURL   string
	InternalMTXToken string
	SRTPassphrase    string
	SRTPublicAddr    string
	PublicURL        string
	AdminUser        string
	AdminPassword    string
	SecureCookie     bool
	TrustedProxies   []netip.Prefix
	BackupEnabled    bool
	BackupKeepDays   int
	FFmpegBin        string
	LogLevel         string
}

// DefaultTrustedProxies returns loopback and RFC1918/Docker private address ranges.
func DefaultTrustedProxies() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("fc00::/7"),
	}
}

// ParseTrustedProxies parses A1CAM_TRUSTED_PROXIES (empty => defaults, "none" => disabled,
// otherwise comma-separated CIDR prefixes or single IP addresses).
func ParseTrustedProxies(raw string) ([]netip.Prefix, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultTrustedProxies(), nil
	}
	if strings.EqualFold(trimmed, "none") {
		return nil, nil
	}

	parts := strings.Split(trimmed, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		if strings.Contains(token, "/") {
			pfx, err := netip.ParsePrefix(token)
			if err != nil {
				return nil, fmt.Errorf("parse A1CAM_TRUSTED_PROXIES entry %q: %w", token, err)
			}
			out = append(out, pfx.Masked())
			continue
		}
		addr, err := netip.ParseAddr(token)
		if err != nil {
			return nil, fmt.Errorf("parse A1CAM_TRUSTED_PROXIES entry %q: %w", token, err)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("A1CAM_TRUSTED_PROXIES contains no valid entries")
	}
	return out, nil
}

// IsTrustedProxy reports whether addr belongs to one of the configured trusted proxy CIDRs.
func (c Config) IsTrustedProxy(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	unmapped := addr.Unmap()
	for _, pfx := range c.TrustedProxies {
		if pfx.Contains(unmapped) {
			return true
		}
	}
	return false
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
	offlineGraceSec, err := envInt("A1CAM_OFFLINE_GRACE_SEC", 60)
	if err != nil {
		return Config{}, err
	}
	backupKeepDays, err := envInt("A1CAM_BACKUP_KEEP_DAYS", 14)
	if err != nil {
		return Config{}, err
	}
	trustedProxies, err := ParseTrustedProxies(os.Getenv("A1CAM_TRUSTED_PROXIES"))
	if err != nil {
		return Config{}, err
	}

	publicURL := envOrDefault("A1CAM_PUBLIC_URL", "http://localhost:8080")
	defaultSecureCookie := strings.HasPrefix(strings.ToLower(publicURL), "https://")
	secureCookie := envBool("A1CAM_SECURE_COOKIE", defaultSecureCookie)

	internalToken := strings.TrimSpace(os.Getenv("A1CAM_INTERNAL_MTX_TOKEN"))
	if internalToken == "" {
		internalToken = randomHex(24)
	}

	cfg := Config{
		HTTPAddr: envOrDefault("A1CAM_HTTP_ADDR", ":8080"),
		DataDir:  envOrDefault("A1CAM_DATA_DIR", "./data/db"),
		Storage: StorageConfig{
			Driver:        StorageDriver(strings.ToLower(envOrDefault("A1CAM_STORAGE_DRIVER", string(StorageDriverLocal)))),
			LocalRootDir:  envOrDefault("A1CAM_MEDIA_DIR", "./data/media"),
			StagingDir:    envOrDefault("A1CAM_STAGING_DIR", "./data/staging"),
			QuotaGB:       quotaGB,
			OCIAuthMode:   OCIAuthMode(strings.ToLower(envOrDefault("A1CAM_OCI_AUTH_MODE", string(OCIAuthInstancePrincipal)))),
			OCINamespace:  strings.TrimSpace(os.Getenv("A1CAM_OCI_NAMESPACE")),
			OCIBucket:     strings.TrimSpace(os.Getenv("A1CAM_OCI_BUCKET")),
			OCIRegion:     strings.TrimSpace(os.Getenv("A1CAM_OCI_REGION")),
			OCIKeyPrefix:  strings.Trim(strings.TrimSpace(os.Getenv("A1CAM_OCI_KEY_PREFIX")), "/"),
			OCIConfigPath: strings.TrimSpace(os.Getenv("A1CAM_OCI_CONFIG_PATH")),
			OCIProfile:    envOrDefault("A1CAM_OCI_PROFILE", "DEFAULT"),
		},
		IdleGrace:        time.Duration(idleGraceSec) * time.Second,
		OfflineGrace:     time.Duration(offlineGraceSec) * time.Second,
		MediaMTXRTSPURL:  envOrDefault("A1CAM_MEDIAMTX_RTSP_URL", "rtsp://mediamtx:8554"),
		MediaMTXAPIURL:   envOrDefault("A1CAM_MEDIAMTX_API_URL", "http://mediamtx:9997"),
		InternalMTXToken: internalToken,
		SRTPassphrase:    strings.TrimSpace(os.Getenv("A1CAM_SRT_PASSPHRASE")),
		SRTPublicAddr:    envOrDefault("A1CAM_SRT_PUBLIC_ADDR", "localhost:8890"),
		PublicURL:        publicURL,
		AdminUser:        envOrDefault("A1CAM_ADMIN_USER", "admin"),
		AdminPassword:    os.Getenv("A1CAM_ADMIN_PASSWORD"),
		SecureCookie:     secureCookie,
		TrustedProxies:   trustedProxies,
		BackupEnabled:    envBool("A1CAM_BACKUP_ENABLED", false),
		BackupKeepDays:   backupKeepDays,
		FFmpegBin:        envOrDefault("A1CAM_FFMPEG_BIN", "ffmpeg"),
		LogLevel:         envOrDefault("A1CAM_LOG_LEVEL", "info"),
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

func envBool(key string, fallback bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
