package config

import (
	"testing"
	"time"
)

func TestStorageConfigValidation(t *testing.T) {
	t.Parallel()

	local := StorageConfig{
		Driver:       StorageDriverLocal,
		LocalRootDir: "./data/media",
		StagingDir:   "./data/staging",
		QuotaGB:      18,
	}
	if err := local.Validate(); err != nil {
		t.Fatalf("expected valid local storage config, got %v", err)
	}

	ociValid := StorageConfig{
		Driver:       StorageDriverOCI,
		StagingDir:   "/data/staging",
		QuotaGB:      18,
		OCIAuthMode:  OCIAuthInstancePrincipal,
		OCINamespace: "ax1234567890",
		OCIBucket:    "a1cam-media",
		OCIRegion:    "eu-frankfurt-1",
	}
	if err := ociValid.Validate(); err != nil {
		t.Fatalf("expected valid OCI storage config, got %v", err)
	}

	ociMissingBucket := ociValid
	ociMissingBucket.OCIBucket = ""
	if err := ociMissingBucket.Validate(); err == nil {
		t.Fatal("expected error when A1CAM_OCI_BUCKET is missing")
	}

	ociBadAuth := ociValid
	ociBadAuth.OCIAuthMode = "s3_keys"
	if err := ociBadAuth.Validate(); err == nil {
		t.Fatal("expected error for unsupported OCI auth mode")
	}

	cfg := Config{
		HTTPAddr:      ":8080",
		IdleGrace:     60 * time.Second,
		Storage:       local,
		SRTPassphrase: "short",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected SRT passphrase shorter than 10 chars to fail validation")
	}
	cfg.SRTPassphrase = "strong-32-char-srt-passphrase-ok"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid SRT passphrase, got %v", err)
	}
}
