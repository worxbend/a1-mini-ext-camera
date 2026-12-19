package storage

import (
	"fmt"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
)

// NewFromConfig instantiates the configured MediaStore driver (local disk or Oracle Object Storage).
func NewFromConfig(cfg config.StorageConfig) (MediaStore, error) {
	switch cfg.Driver {
	case config.StorageDriverLocal:
		return NewLocalStore(cfg.LocalRootDir)
	case config.StorageDriverOCI:
		return NewOCIStore(cfg)
	default:
		return nil, fmt.Errorf("unsupported storage driver %q", cfg.Driver)
	}
}
