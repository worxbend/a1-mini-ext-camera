package storage

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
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
	maxOCIMultipartParts            = 10000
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
	authMode           config.OCIAuthMode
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
		if cfg.OCIConfigPath != "" || (cfg.OCIProfile != "" && cfg.OCIProfile != "DEFAULT") {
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
			ExpectContinueTimeout: 1 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   16,
			ForceAttemptHTTP2:     true,
		},
	}

	// Disable nested SDK retries so retryOCI is the single retry loop (no 4x8 multiplicative retries).
	customCfg := client.Configuration
	noRetry := common.NoRetryPolicy()
	customCfg.RetryPolicy = &noRetry
	client.SetCustomClientConfiguration(customCfg)

	if cfg.OCIRegion != "" {
		client.SetRegion(cfg.OCIRegion)
	}

	return &OCIStore{
		client:    client,
		namespace: cfg.OCINamespace,
		bucket:    cfg.OCIBucket,
		authMode:  cfg.OCIAuthMode,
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
	if sizeBytes < 0 {
		return s.putChunked(ctx, key, r, contentType)
	}
	if sizeBytes >= s.getMultipartThreshold() {
		return s.putMultipart(ctx, key, r, sizeBytes, contentType)
	}
	if _, isSeeker := r.(io.ReadSeeker); !isSeeker && sizeBytes > s.getBufferRetryLimit() {
		return s.putChunked(ctx, key, r, contentType)
	}
	return s.putSinglePart(ctx, key, r, sizeBytes, contentType)
}

func (s *OCIStore) putSinglePart(ctx context.Context, key string, r io.Reader, sizeBytes int64, contentType string) error {
	if sizeBytes < 0 {
		return fmt.Errorf("single-part put for %q requires non-negative size, got %d", key, sizeBytes)
	}

	if seeker, ok := r.(io.ReadSeeker); ok {
		startOffset, err := seeker.Seek(0, io.SeekCurrent)
		if err != nil {
			return fmt.Errorf("determine initial offset for %q: %w", key, err)
		}
		return s.retryOCIWrite(ctx, func(attempt int) error {
			if attempt > 0 {
				if _, err := seeker.Seek(startOffset, io.SeekStart); err != nil {
					return err
				}
			}
			req := objectstorage.PutObjectRequest{
				NamespaceName: common.String(s.namespace),
				BucketName:    common.String(s.bucket),
				ObjectName:    common.String(key),
				ContentLength: common.Int64(sizeBytes),
				ContentType:   common.String(contentType),
				PutObjectBody: io.NopCloser(seeker),
			}
			_, err := s.client.PutObject(ctx, req)
			return err
		})
	}

	limit := s.getBufferRetryLimit()
	if sizeBytes > limit {
		return s.putChunked(ctx, key, r, contentType)
	}

	// Cap non-seekable buffering at limit+1 so under-reported sizeBytes cannot OOM.
	buffered, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return fmt.Errorf("buffer upload body %q: %w", key, err)
	}
	if int64(len(buffered)) > limit {
		return s.putChunked(ctx, key, io.MultiReader(bytes.NewReader(buffered), r), contentType)
	}
	return s.putBufferedBytes(ctx, key, buffered, contentType)
}

func (s *OCIStore) putBufferedBytes(ctx context.Context, key string, payload []byte, contentType string) error {
	return s.retryOCIWrite(ctx, func(_ int) error {
		req := objectstorage.PutObjectRequest{
			NamespaceName: common.String(s.namespace),
			BucketName:    common.String(s.bucket),
			ObjectName:    common.String(key),
			ContentLength: common.Int64(int64(len(payload))),
			ContentType:   common.String(contentType),
			PutObjectBody: io.NopCloser(bytes.NewReader(payload)),
		}
		_, err := s.client.PutObject(ctx, req)
		return err
	})
}

// putChunked reads the first partSize chunk before initiating a multipart upload:
// if EOF is reached within one chunk it uploads via a single retried PutObject (1 OCI API call),
// otherwise it switches to a multipart upload with bounded partSize memory.
func (s *OCIStore) putChunked(ctx context.Context, key string, r io.Reader, contentType string) error {
	partSize := s.getMultipartPartSize()
	buf := make([]byte, partSize)
	n, readErr := io.ReadFull(r, buf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return fmt.Errorf("read %q: %w", key, readErr)
	}
	if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
		return s.putBufferedBytes(ctx, key, buf[:n], contentType)
	}

	// Check if the stream ended right at partSize bytes to avoid unnecessary multipart calls.
	var peek [1]byte
	pn, peekErr := io.ReadFull(r, peek[:])
	if peekErr != nil && peekErr != io.EOF && peekErr != io.ErrUnexpectedEOF {
		return fmt.Errorf("read %q: %w", key, peekErr)
	}
	if pn == 0 {
		return s.putBufferedBytes(ctx, key, buf[:n], contentType)
	}
	return s.putMultipartWithFirstChunk(ctx, key, buf[:n], io.MultiReader(bytes.NewReader(peek[:pn]), r), -1, contentType)
}

func (s *OCIStore) putMultipart(ctx context.Context, key string, r io.Reader, sizeBytes int64, contentType string) error {
	return s.putMultipartWithFirstChunk(ctx, key, nil, r, sizeBytes, contentType)
}

func (s *OCIStore) putMultipartWithFirstChunk(ctx context.Context, key string, firstChunk []byte, r io.Reader, expectedSize int64, contentType string) error {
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

	parts := make([]objectstorage.CommitMultipartUploadPartDetails, 0, 8)
	var totalUploaded int64
	uploadChunk := func(currentPart int, chunk []byte) error {
		if currentPart > maxOCIMultipartParts {
			return fmt.Errorf("multipart upload %q exceeds OCI limit of %d parts", key, maxOCIMultipartParts)
		}
		var partResp objectstorage.UploadPartResponse
		err := s.retryOCIWrite(ctx, func(_ int) error {
			var callErr error
			partResp, callErr = s.client.UploadPart(ctx, objectstorage.UploadPartRequest{
				NamespaceName:  common.String(s.namespace),
				BucketName:     common.String(s.bucket),
				ObjectName:     common.String(key),
				UploadId:       common.String(uploadID),
				UploadPartNum:  common.Int(currentPart),
				ContentLength:  common.Int64(int64(len(chunk))),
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
		totalUploaded += int64(len(chunk))
		return nil
	}

	partSize := s.getMultipartPartSize()
	var buf []byte
	partNum := 1
	if len(firstChunk) > 0 {
		if err := uploadChunk(partNum, firstChunk); err != nil {
			return err
		}
		partNum++
		if cap(firstChunk) >= int(partSize) {
			buf = firstChunk[:partSize]
		}
		firstChunk = nil
	}
	if buf == nil {
		buf = make([]byte, partSize)
	}

	for {
		n, readErr := io.ReadFull(r, buf)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return fmt.Errorf("read part %d for %q: %w", partNum, key, readErr)
		}
		if n > 0 {
			if err := uploadChunk(partNum, buf[:n]); err != nil {
				return err
			}
			partNum++
		}
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
	}

	if len(parts) == 0 {
		return fmt.Errorf("multipart upload %q: empty reader (0 parts)", key)
	}
	if expectedSize >= 0 && totalUploaded != expectedSize {
		return fmt.Errorf("multipart upload %q: uploaded %d bytes, expected %d", key, totalUploaded, expectedSize)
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
	var errContentRange string
	err := retryOCI(ctx, func(_ int) error {
		var callErr error
		resp, callErr = s.client.GetObject(ctx, req)
		if callErr != nil {
			errContentRange = ""
			if resp.RawResponse != nil && resp.RawResponse.Header != nil {
				errContentRange = resp.RawResponse.Header.Get("Content-Range")
			}
			if resp.Content != nil && (resp.RawResponse == nil || resp.Content != resp.RawResponse.Body) {
				_ = resp.Content.Close()
			}
			common.CloseBodyIfValid(resp.RawResponse)
			resp = objectstorage.GetObjectResponse{}
		}
		return callErr
	})
	if err != nil {
		if isOCINotFound(err) {
			return nil, ErrNotFound
		}
		if isOCIRangeNotSatisfiable(err) {
			if total, ok := parseUnsatisfiableContentRange(errContentRange); ok {
				return nil, &RangeNotSatisfiableError{TotalSize: total}
			}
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
	body := resp.Content
	if body == nil {
		body = http.NoBody
	}

	stream := &ObjectStream{
		Body:          body,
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

func parseUnsatisfiableContentRange(header string) (int64, bool) {
	// RFC 9110 §14.4 format: "bytes */<complete-length>"
	trimmed := strings.TrimSpace(header)
	const prefix = "bytes */"
	if len(trimmed) < len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return 0, false
	}
	totalStr := strings.TrimSpace(trimmed[len(prefix):])
	if totalStr == "" || totalStr == "*" {
		return 0, false
	}
	total, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || total < 0 {
		return 0, false
	}
	return total, true
}

func isOCINotFound(err error) bool {
	var se common.ServiceError
	return errors.As(err, &se) && se.GetHTTPStatusCode() == http.StatusNotFound
}

func isOCIRangeNotSatisfiable(err error) bool {
	var se common.ServiceError
	return errors.As(err, &se) && se.GetHTTPStatusCode() == http.StatusRequestedRangeNotSatisfiable
}

func isOCIUnauthorized(err error) bool {
	var se common.ServiceError
	return errors.As(err, &se) && se.GetHTTPStatusCode() == http.StatusUnauthorized
}

func isOCIRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var se common.ServiceError
	if errors.As(err, &se) {
		switch se.GetHTTPStatusCode() {
		case http.StatusRequestTimeout,
			http.StatusTooManyRequests,
			http.StatusInternalServerError,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	var (
		unknownAuthErr x509.UnknownAuthorityError
		hostnameErr    x509.HostnameError
		certInvalidErr x509.CertificateInvalidError
		recordHdrErr   tls.RecordHeaderError
	)
	if errors.As(err, &unknownAuthErr) ||
		errors.As(err, &hostnameErr) ||
		errors.As(err, &certInvalidErr) ||
		errors.As(err, &recordHdrErr) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (s *OCIStore) retryOCIWrite(ctx context.Context, fn func(attempt int) error) error {
	return retryOCIWithAuth(ctx, s.authMode == config.OCIAuthInstancePrincipal, fn)
}

func retryOCI(ctx context.Context, fn func(attempt int) error) error {
	return retryOCIWithAuth(ctx, false, fn)
}

func retryOCIWithAuth(ctx context.Context, allowSingle401 bool, fn func(attempt int) error) error {
	baseBackoff := 100 * time.Millisecond
	var lastErr error
	retried401 := false
	for attempt := range 4 {
		lastErr = fn(attempt)
		if lastErr == nil {
			return nil
		}
		if ctx.Err() != nil || attempt == 3 {
			return lastErr
		}
		retryable := isOCIRetryable(lastErr)
		if !retryable && allowSingle401 && !retried401 && isOCIUnauthorized(lastErr) {
			retried401 = true
			retryable = true
		}
		if !retryable {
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
