package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	ociauth "github.com/oracle/oci-go-sdk/v65/common/auth"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
)

type ociObjectClient interface {
	PutObject(ctx context.Context, request objectstorage.PutObjectRequest) (objectstorage.PutObjectResponse, error)
	GetObject(ctx context.Context, request objectstorage.GetObjectRequest) (objectstorage.GetObjectResponse, error)
	HeadObject(ctx context.Context, request objectstorage.HeadObjectRequest) (objectstorage.HeadObjectResponse, error)
	DeleteObject(ctx context.Context, request objectstorage.DeleteObjectRequest) (objectstorage.DeleteObjectResponse, error)
}

// OCIStore implements MediaStore against a private Oracle Object Storage bucket
// using the Native OCI Go SDK (Instance Principals by default, or API key config fallback).
type OCIStore struct {
	client    ociObjectClient
	namespace string
	bucket    string
}

// NewOCIStore constructs an Oracle Object Storage MediaStore from StorageConfig.
func NewOCIStore(cfg config.StorageConfig) (*OCIStore, error) {
	var provider common.ConfigurationProvider
	var err error

	switch cfg.OCIAuthMode {
	case config.OCIAuthInstancePrincipal:
		provider, err = ociauth.InstancePrincipalConfigurationProvider()
		if err != nil {
			return nil, fmt.Errorf("init OCI instance principal provider: %w", err)
		}
	case config.OCIAuthAPIKey:
		if cfg.OCIConfigPath != "" {
			provider = common.CustomProfileConfigProvider(cfg.OCIConfigPath, cfg.OCIProfile)
		} else {
			provider = common.DefaultConfigProvider()
		}
	default:
		return nil, fmt.Errorf("unsupported OCI auth mode %q", cfg.OCIAuthMode)
	}

	client, err := objectstorage.NewObjectStorageClientWithConfigurationProvider(provider)
	if err != nil {
		return nil, fmt.Errorf("create OCI ObjectStorage client: %w", err)
	}
	if cfg.OCIRegion != "" {
		client.SetRegion(cfg.OCIRegion)
	}

	return &OCIStore{
		client:    client,
		namespace: cfg.OCINamespace,
		bucket:    cfg.OCIBucket,
	}, nil
}

func (s *OCIStore) Driver() string { return "oci" }

func (s *OCIStore) Put(ctx context.Context, key string, r io.Reader, sizeBytes int64, contentType string) error {
	if contentType == "" {
		contentType = detectContentType(key)
	}

	// If reader is seekable or small enough to buffer for retries, support transient retry cleanly.
	var seeker io.ReadSeeker
	var buffered []byte
	if rs, ok := r.(io.ReadSeeker); ok {
		seeker = rs
	} else if sizeBytes >= 0 && sizeBytes <= 16<<20 {
		var err error
		buffered, err = io.ReadAll(r)
		if err != nil {
			return fmt.Errorf("buffer upload body %q: %w", key, err)
		}
		sizeBytes = int64(len(buffered))
	}

	return retryOCI(ctx, func(attempt int) error {
		var body io.ReadCloser
		if buffered != nil {
			body = io.NopCloser(bytes.NewReader(buffered))
		} else if seeker != nil {
			if attempt > 0 {
				if _, err := seeker.Seek(0, io.SeekStart); err != nil {
					return err
				}
			}
			body = io.NopCloser(seeker)
		} else {
			if attempt > 0 {
				return errors.New("non-seekable stream cannot be retried")
			}
			body = io.NopCloser(r)
		}

		req := objectstorage.PutObjectRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			ObjectName:    common.String(key),
			ContentLength: common.Int64(sizeBytes),
			ContentType:   common.String(contentType),
			PutObjectBody: body,
		}
		_, err := s.client.PutObject(ctx, req)
		return err
	})
}

func (s *OCIStore) Head(ctx context.Context, key string) (ObjectMeta, error) {
	var resp objectstorage.HeadObjectResponse
	err := retryOCI(ctx, func(_ int) error {
		var callErr error
		resp, callErr = s.client.HeadObject(ctx, objectstorage.HeadObjectRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			ObjectName:    common.String(key),
		})
		return callErr
	})
	if err != nil {
		if isOCINotFound(err) {
			return ObjectMeta{}, ErrNotFound
		}
		return ObjectMeta{}, err
	}

	var size int64
	if resp.ContentLength != nil {
		size = *resp.ContentLength
	}
	ct := detectContentType(key)
	if resp.ContentType != nil && *resp.ContentType != "" {
		ct = *resp.ContentType
	}
	var mod time.Time
	if resp.LastModified != nil {
		mod = resp.LastModified.Time.UTC()
	}
	return ObjectMeta{
		Key:          key,
		SizeBytes:    size,
		ContentType:  ct,
		LastModified: mod,
	}, nil
}

func (s *OCIStore) GetRange(ctx context.Context, key string, br *ByteRange) (*ObjectStream, error) {
	req := objectstorage.GetObjectRequest{
		NamespaceName: common.String(s.namespace),
		BucketName:    common.String(s.bucket),
		ObjectName:    common.String(key),
	}
	if br != nil {
		if br.End >= 0 {
			req.Range = common.String(fmt.Sprintf("bytes=%d-%d", br.Start, br.End))
		} else {
			req.Range = common.String(fmt.Sprintf("bytes=%d-", br.Start))
		}
	}

	var resp objectstorage.GetObjectResponse
	err := retryOCI(ctx, func(_ int) error {
		var callErr error
		resp, callErr = s.client.GetObject(ctx, req)
		return callErr
	})
	if err != nil {
		if isOCINotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	var contentLen int64
	if resp.ContentLength != nil {
		contentLen = *resp.ContentLength
	}
	ct := detectContentType(key)
	if resp.ContentType != nil && *resp.ContentType != "" {
		ct = *resp.ContentType
	}

	stream := &ObjectStream{
		Body:          resp.Content,
		ContentLength: contentLen,
		TotalSize:     contentLen,
		ContentType:   ct,
		RangeStart:    0,
		RangeEnd:      max(contentLen-1, 0),
		Partial:       false,
	}

	if resp.ContentRange != nil && *resp.ContentRange != "" {
		if start, end, total, ok := parseContentRange(*resp.ContentRange); ok {
			stream.RangeStart = start
			stream.RangeEnd = end
			stream.TotalSize = total
			stream.Partial = true
		}
	}
	return stream, nil
}

func (s *OCIStore) Delete(ctx context.Context, key string) error {
	err := retryOCI(ctx, func(_ int) error {
		_, callErr := s.client.DeleteObject(ctx, objectstorage.DeleteObjectRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			ObjectName:    common.String(key),
		})
		return callErr
	})
	if err != nil && !isOCINotFound(err) {
		return err
	}
	return nil
}

func parseContentRange(header string) (start, end, total int64, ok bool) {
	// Format: "bytes 4-9/16"
	trimmed := strings.TrimPrefix(strings.TrimSpace(header), "bytes ")
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) != 2 {
		return 0, 0, 0, false
	}
	bounds := strings.SplitN(parts[0], "-", 2)
	if len(bounds) != 2 {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(bounds[0], 10, 64)
	e, err2 := strconv.ParseInt(bounds[1], 10, 64)
	t, err3 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

func isOCINotFound(err error) bool {
	var se common.ServiceError
	return errors.As(err, &se) && se.GetHTTPStatusCode() == http.StatusNotFound
}

func isOCIRetryable(err error) bool {
	var se common.ServiceError
	if errors.As(err, &se) {
		code := se.GetHTTPStatusCode()
		return code == http.StatusTooManyRequests || code >= 500
	}
	return false
}

func retryOCI(ctx context.Context, fn func(attempt int) error) error {
	backoff := 100 * time.Millisecond
	var lastErr error
	for attempt := range 4 {
		lastErr = fn(attempt)
		if lastErr == nil {
			return nil
		}
		if !isOCIRetryable(lastErr) || attempt == 3 {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			backoff *= 2
		}
	}
	return lastErr
}
