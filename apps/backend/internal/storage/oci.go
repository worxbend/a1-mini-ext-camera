package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	ociauth "github.com/oracle/oci-go-sdk/v65/common/auth"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
)

const (
	defaultMultipartThreshold int64 = 64 << 20 // 64 MiB
	defaultMultipartPartSize  int64 = 16 << 20 // 16 MiB
	defaultBufferRetryLimit   int64 = 16 << 20 // 16 MiB
)

type ociObjectClient interface {
	PutObject(ctx context.Context, request objectstorage.PutObjectRequest) (objectstorage.PutObjectResponse, error)
	GetObject(ctx context.Context, request objectstorage.GetObjectRequest) (objectstorage.GetObjectResponse, error)
	HeadObject(ctx context.Context, request objectstorage.HeadObjectRequest) (objectstorage.HeadObjectResponse, error)
	DeleteObject(ctx context.Context, request objectstorage.DeleteObjectRequest) (objectstorage.DeleteObjectResponse, error)
	ListObjects(ctx context.Context, request objectstorage.ListObjectsRequest) (objectstorage.ListObjectsResponse, error)
	CreateMultipartUpload(ctx context.Context, request objectstorage.CreateMultipartUploadRequest) (objectstorage.CreateMultipartUploadResponse, error)
	UploadPart(ctx context.Context, request objectstorage.UploadPartRequest) (objectstorage.UploadPartResponse, error)
	CommitMultipartUpload(ctx context.Context, request objectstorage.CommitMultipartUploadRequest) (objectstorage.CommitMultipartUploadResponse, error)
	AbortMultipartUpload(ctx context.Context, request objectstorage.AbortMultipartUploadRequest) (objectstorage.AbortMultipartUploadResponse, error)
}

// OCIStore implements MediaStore against a private Oracle Object Storage bucket
// using the Native OCI Go SDK (Instance Principals by default, or API key config fallback).
type OCIStore struct {
	client             ociObjectClient
	namespace          string
	bucket             string
	multipartThreshold int64
	multipartPartSize  int64
	bufferRetryLimit   int64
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

	// Avoid overall HTTP client timeouts killing large media streams while bounding connect/header stalls.
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	client.HTTPClient = &http.Client{
		Timeout: 0,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   16,
			ForceAttemptHTTP2:     true,
		},
	}

	// Disable nested SDK retries so retryOCI is the single retry loop (no 4x8 multiplicative retries).
	noRetry := common.NoRetryPolicy()
	client.SetCustomClientConfiguration(common.CustomClientConfiguration{
		RetryPolicy: &noRetry,
	})

	return &OCIStore{
		client:    client,
		namespace: cfg.OCINamespace,
		bucket:    cfg.OCIBucket,
	}, nil
}

func (s *OCIStore) Driver() string { return "oci" }

func (s *OCIStore) getMultipartThreshold() int64 {
	if s.multipartThreshold > 0 {
		return s.multipartThreshold
	}
	return defaultMultipartThreshold
}

func (s *OCIStore) getMultipartPartSize() int64 {
	if s.multipartPartSize > 0 {
		return s.multipartPartSize
	}
	return defaultMultipartPartSize
}

func (s *OCIStore) getBufferRetryLimit() int64 {
	if s.bufferRetryLimit > 0 {
		return s.bufferRetryLimit
	}
	return defaultBufferRetryLimit
}

func (s *OCIStore) Put(ctx context.Context, key string, r io.Reader, sizeBytes int64, contentType string) error {
	if contentType == "" {
		contentType = detectContentType(key)
	}
	if sizeBytes < 0 || sizeBytes >= s.getMultipartThreshold() {
		return s.putMultipart(ctx, key, r, contentType)
	}
	return s.putSinglePart(ctx, key, r, sizeBytes, contentType)
}

func (s *OCIStore) putSinglePart(ctx context.Context, key string, r io.Reader, sizeBytes int64, contentType string) error {
	if sizeBytes < 0 {
		return fmt.Errorf("single-part put for %q requires non-negative size, got %d", key, sizeBytes)
	}

	// If reader is seekable or small enough to buffer for retries, support transient retry cleanly.
	var seeker io.ReadSeeker
	var startOffset int64
	var buffered []byte
	if rs, ok := r.(io.ReadSeeker); ok {
		var err error
		startOffset, err = rs.Seek(0, io.SeekCurrent)
		if err != nil {
			return fmt.Errorf("determine initial offset for %q: %w", key, err)
		}
		seeker = rs
	} else if sizeBytes <= s.getBufferRetryLimit() {
		var err error
		buffered, err = io.ReadAll(r)
		if err != nil {
			return fmt.Errorf("buffer upload body %q: %w", key, err)
		}
		sizeBytes = int64(len(buffered))
	} else {
		// Non-seekable stream larger than buffer limit: attempt once without retry so the real OCI error is preserved.
		req := objectstorage.PutObjectRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			ObjectName:    common.String(key),
			ContentLength: common.Int64(sizeBytes),
			ContentType:   common.String(contentType),
			PutObjectBody: io.NopCloser(r),
		}
		_, err := s.client.PutObject(ctx, req)
		return err
	}

	return retryOCI(ctx, func(attempt int) error {
		var body io.ReadCloser
		if buffered != nil {
			body = io.NopCloser(bytes.NewReader(buffered))
		} else {
			if attempt > 0 {
				if _, err := seeker.Seek(startOffset, io.SeekStart); err != nil {
					return err
				}
			}
			body = io.NopCloser(seeker)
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

func (s *OCIStore) putMultipart(ctx context.Context, key string, r io.Reader, contentType string) error {
	var createResp objectstorage.CreateMultipartUploadResponse
	err := retryOCI(ctx, func(_ int) error {
		var callErr error
		createResp, callErr = s.client.CreateMultipartUpload(ctx, objectstorage.CreateMultipartUploadRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			CreateMultipartUploadDetails: objectstorage.CreateMultipartUploadDetails{
				Object:      common.String(key),
				ContentType: common.String(contentType),
			},
		})
		return callErr
	})
	if err != nil {
		return fmt.Errorf("create multipart upload %q: %w", key, err)
	}
	if createResp.UploadId == nil || *createResp.UploadId == "" {
		return fmt.Errorf("create multipart upload %q: missing upload id", key)
	}
	uploadID := *createResp.UploadId

	committed := false
	defer func() {
		if committed {
			return
		}
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = retryOCI(abortCtx, func(_ int) error {
			_, callErr := s.client.AbortMultipartUpload(abortCtx, objectstorage.AbortMultipartUploadRequest{
				NamespaceName: common.String(s.namespace),
				BucketName:    common.String(s.bucket),
				ObjectName:    common.String(key),
				UploadId:      common.String(uploadID),
			})
			return callErr
		})
	}()

	partSize := s.getMultipartPartSize()
	buf := make([]byte, partSize)
	parts := make([]objectstorage.CommitMultipartUploadPartDetails, 0, 8)
	partNum := 1

	for {
		n, readErr := io.ReadFull(r, buf)
		if n > 0 {
			chunk := buf[:n]
			currentPart := partNum
			var partResp objectstorage.UploadPartResponse
			err := retryOCI(ctx, func(_ int) error {
				var callErr error
				partResp, callErr = s.client.UploadPart(ctx, objectstorage.UploadPartRequest{
					NamespaceName: common.String(s.namespace),
					BucketName:    common.String(s.bucket),
					ObjectName:    common.String(key),
					UploadId:      common.String(uploadID),
					UploadPartNum: common.Int(currentPart),
					ContentLength: common.Int64(int64(len(chunk))),
					UploadPartBody: io.NopCloser(bytes.NewReader(chunk)),
				})
				return callErr
			})
			if err != nil {
				return fmt.Errorf("upload part %d for %q: %w", currentPart, key, err)
			}
			if partResp.ETag == nil || *partResp.ETag == "" {
				return fmt.Errorf("upload part %d for %q: missing etag", currentPart, key)
			}
			etag := *partResp.ETag
			parts = append(parts, objectstorage.CommitMultipartUploadPartDetails{
				PartNum: common.Int(currentPart),
				Etag:    common.String(etag),
			})
			partNum++
		}

		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read part %d for %q: %w", partNum, key, readErr)
		}
	}

	err = retryOCI(ctx, func(_ int) error {
		_, callErr := s.client.CommitMultipartUpload(ctx, objectstorage.CommitMultipartUploadRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			ObjectName:    common.String(key),
			UploadId:      common.String(uploadID),
			CommitMultipartUploadDetails: objectstorage.CommitMultipartUploadDetails{
				PartsToCommit: parts,
			},
		})
		return callErr
	})
	if err != nil {
		return fmt.Errorf("commit multipart upload %q: %w", key, err)
	}
	committed = true
	return nil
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
		switch {
		case br.Suffix < 0:
			return nil, ErrRangeNotSatisfiable
		case br.Suffix > 0:
			req.Range = common.String(fmt.Sprintf("bytes=-%d", br.Suffix))
		case br.End >= 0:
			if br.Start < 0 || br.End < br.Start {
				return nil, ErrRangeNotSatisfiable
			}
			req.Range = common.String(fmt.Sprintf("bytes=%d-%d", br.Start, br.End))
		default:
			if br.Start < 0 {
				return nil, ErrRangeNotSatisfiable
			}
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
		if isOCIRangeNotSatisfiable(err) {
			return nil, ErrRangeNotSatisfiable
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

func (s *OCIStore) List(ctx context.Context, prefix string) ([]ObjectMeta, error) {
	out := make([]ObjectMeta, 0)
	var start *string

	for {
		req := objectstorage.ListObjectsRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			Limit:         common.Int(1000),
			Fields:        common.String("size,timeModified"),
			Start:         start,
		}
		if prefix != "" {
			req.Prefix = common.String(prefix)
		}

		var resp objectstorage.ListObjectsResponse
		err := retryOCI(ctx, func(_ int) error {
			var callErr error
			resp, callErr = s.client.ListObjects(ctx, req)
			return callErr
		})
		if err != nil {
			return nil, err
		}

		for _, obj := range resp.Objects {
			if obj.Name == nil || *obj.Name == "" {
				continue
			}
			var size int64
			if obj.Size != nil {
				size = *obj.Size
			}
			var mod time.Time
			if obj.TimeModified != nil {
				mod = obj.TimeModified.Time.UTC()
			}
			out = append(out, ObjectMeta{
				Key:          *obj.Name,
				SizeBytes:    size,
				ContentType:  detectContentType(*obj.Name),
				LastModified: mod,
			})
		}

		if resp.NextStartWith == nil || *resp.NextStartWith == "" {
			break
		}
		if start != nil && *start == *resp.NextStartWith {
			break
		}
		next := *resp.NextStartWith
		start = &next
	}
	return out, nil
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

func isOCIRangeNotSatisfiable(err error) bool {
	var se common.ServiceError
	return errors.As(err, &se) && se.GetHTTPStatusCode() == http.StatusRequestedRangeNotSatisfiable
}

func isOCIRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var se common.ServiceError
	if errors.As(err, &se) {
		switch se.GetHTTPStatusCode() {
		case http.StatusTooManyRequests,
			http.StatusInternalServerError,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func retryOCI(ctx context.Context, fn func(attempt int) error) error {
	baseBackoff := 100 * time.Millisecond
	var lastErr error
	for attempt := range 4 {
		lastErr = fn(attempt)
		if lastErr == nil {
			return nil
		}
		if ctx.Err() != nil || !isOCIRetryable(lastErr) || attempt == 3 {
			return lastErr
		}
		// Full jitter in [baseBackoff/2, baseBackoff] to avoid synchronized retry bursts.
		half := baseBackoff / 2
		delay := half + time.Duration(rand.Int64N(int64(half)+1))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
			baseBackoff *= 2
		}
	}
	return lastErr
}
