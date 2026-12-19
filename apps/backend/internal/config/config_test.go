package config

import "testing"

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
}
