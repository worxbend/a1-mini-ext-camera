package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/objectstorage"
)

type fakeServiceError struct {
	code int
	msg  string
}

func (e fakeServiceError) Error() string           { return e.msg }
func (e fakeServiceError) GetHTTPStatusCode() int  { return e.code }
func (e fakeServiceError) GetMessage() string      { return e.msg }
func (e fakeServiceError) GetCode() string         { return fmt.Sprintf("HTTP%d", e.code) }
func (e fakeServiceError) GetOpcRequestID() string { return "req-test" }

type fakeNetError struct {
	msg       string
	timeout   bool
	temporary bool
}

func (e fakeNetError) Error() string   { return e.msg }
func (e fakeNetError) Timeout() bool   { return e.timeout }
func (e fakeNetError) Temporary() bool { return e.temporary }

type fakeUpload struct {
	key   string
	parts map[int][]byte
}

type fakeOCIClient struct {
	mu                sync.Mutex
	objects           map[string][]byte
	uploads           map[string]*fakeUpload
	abortedUploads    []string
	putErrs           []error
	putCalls          int
	failPartNum       int
	failPartErr       error
	listPageSize      int
	lastGetRangeHdr   string
	forceGetRange416  bool
}

func newFakeOCIClient() *fakeOCIClient {
	return &fakeOCIClient{
		objects: make(map[string][]byte),
		uploads: make(map[string]*fakeUpload),
	}
}

func (f *fakeOCIClient) PutObject(_ context.Context, req objectstorage.PutObjectRequest) (objectstorage.PutObjectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putCalls++
	if len(f.putErrs) > 0 {
		err := f.putErrs[0]
		f.putErrs = f.putErrs[1:]
		return objectstorage.PutObjectResponse{}, err
	}
	b, err := io.ReadAll(req.PutObjectBody)
	if err != nil {
		return objectstorage.PutObjectResponse{}, err
	}
	f.objects[*req.ObjectName] = b
	return objectstorage.PutObjectResponse{}, nil
}

func (f *fakeOCIClient) HeadObject(_ context.Context, req objectstorage.HeadObjectRequest) (objectstorage.HeadObjectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[*req.ObjectName]
	if !ok {
		return objectstorage.HeadObjectResponse{}, fakeServiceError{code: http.StatusNotFound, msg: "not found"}
	}
	n := int64(len(b))
	now := common.SDKTime{Time: time.Now().UTC()}
	return objectstorage.HeadObjectResponse{
		ContentLength: &n,
		ContentType:   common.String("video/mp4"),
		LastModified:  &now,
	}, nil
}

func (f *fakeOCIClient) GetObject(_ context.Context, req objectstorage.GetObjectRequest) (objectstorage.GetObjectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[*req.ObjectName]
	if !ok {
		return objectstorage.GetObjectResponse{}, fakeServiceError{code: http.StatusNotFound, msg: "not found"}
	}
	if req.Range != nil {
		f.lastGetRangeHdr = *req.Range
		if f.forceGetRange416 {
			return objectstorage.GetObjectResponse{}, fakeServiceError{code: http.StatusRequestedRangeNotSatisfiable, msg: "invalid range"}
		}
		var start, end int64
		if strings.HasPrefix(*req.Range, "bytes=-") {
			var suffix int64
			_, _ = fmt.Sscanf(*req.Range, "bytes=-%d", &suffix)
			if len(b) == 0 || suffix <= 0 {
				return objectstorage.GetObjectResponse{}, fakeServiceError{code: http.StatusRequestedRangeNotSatisfiable, msg: "empty"}
			}
			start = max(int64(len(b))-suffix, 0)
			end = int64(len(b)) - 1
		} else {
			_, _ = fmt.Sscanf(*req.Range, "bytes=%d-%d", &start, &end)
		}
		if start < 0 || start >= int64(len(b)) || end < start || end >= int64(len(b)) {
			return objectstorage.GetObjectResponse{}, fakeServiceError{code: http.StatusRequestedRangeNotSatisfiable, msg: "out of bounds"}
		}
		slice := b[start : end+1]
		n := int64(len(slice))
		return objectstorage.GetObjectResponse{
			Content:       io.NopCloser(bytes.NewReader(slice)),
			ContentLength: &n,
			ContentType:   common.String("video/mp4"),
			ContentRange:  common.String(fmt.Sprintf("bytes %d-%d/%d", start, end, len(b))),
		}, nil
	}
	n := int64(len(b))
	return objectstorage.GetObjectResponse{
		Content:       io.NopCloser(bytes.NewReader(b)),
		ContentLength: &n,
		ContentType:   common.String("video/mp4"),
	}, nil
}

func (f *fakeOCIClient) DeleteObject(_ context.Context, req objectstorage.DeleteObjectRequest) (objectstorage.DeleteObjectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, *req.ObjectName)
	return objectstorage.DeleteObjectResponse{}, nil
}

func (f *fakeOCIClient) ListObjects(_ context.Context, req objectstorage.ListObjectsRequest) (objectstorage.ListObjectsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	prefix := ""
	if req.Prefix != nil {
		prefix = *req.Prefix
	}
	start := ""
	if req.Start != nil {
		start = *req.Start
	}

	keys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		if prefix != "" && !strings.HasPrefix(k, prefix) {
			continue
		}
		if start != "" && k < start {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pageSize := len(keys)
	if f.listPageSize > 0 && f.listPageSize < pageSize {
		pageSize = f.listPageSize
	}

	var nextStart *string
	if len(keys) > pageSize {
		n := keys[pageSize]
		nextStart = &n
		keys = keys[:pageSize]
	}

	now := common.SDKTime{Time: time.Date(2026, time.December, 20, 1, 0, 0, 0, time.UTC)}
	objs := make([]objectstorage.ObjectSummary, 0, len(keys))
	for _, k := range keys {
		name := k
		sz := int64(len(f.objects[k]))
		objs = append(objs, objectstorage.ObjectSummary{
			Name:         &name,
			Size:         &sz,
			TimeModified: &now,
		})
	}
	return objectstorage.ListObjectsResponse{
		ListObjects: objectstorage.ListObjects{
			Objects:       objs,
			NextStartWith: nextStart,
		},
	}, nil
}

func (f *fakeOCIClient) CreateMultipartUpload(_ context.Context, req objectstorage.CreateMultipartUploadRequest) (objectstorage.CreateMultipartUploadResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("upload-%d", len(f.uploads)+1)
	f.uploads[id] = &fakeUpload{
		key:   *req.Object,
		parts: make(map[int][]byte),
	}
	return objectstorage.CreateMultipartUploadResponse{
		MultipartUpload: objectstorage.MultipartUpload{
			UploadId: common.String(id),
			Object:   req.Object,
		},
	}, nil
}

func (f *fakeOCIClient) UploadPart(_ context.Context, req objectstorage.UploadPartRequest) (objectstorage.UploadPartResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPartNum > 0 && *req.UploadPartNum == f.failPartNum {
		return objectstorage.UploadPartResponse{}, f.failPartErr
	}
	u, ok := f.uploads[*req.UploadId]
	if !ok {
		return objectstorage.UploadPartResponse{}, fakeServiceError{code: http.StatusNotFound, msg: "upload not found"}
	}
	b, err := io.ReadAll(req.UploadPartBody)
	if err != nil {
		return objectstorage.UploadPartResponse{}, err
	}
	u.parts[*req.UploadPartNum] = b
	etag := fmt.Sprintf("etag-%d", *req.UploadPartNum)
	return objectstorage.UploadPartResponse{ETag: &etag}, nil
}

func (f *fakeOCIClient) CommitMultipartUpload(_ context.Context, req objectstorage.CommitMultipartUploadRequest) (objectstorage.CommitMultipartUploadResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.uploads[*req.UploadId]
	if !ok {
		return objectstorage.CommitMultipartUploadResponse{}, fakeServiceError{code: http.StatusNotFound, msg: "upload not found"}
	}
	var assembled bytes.Buffer
	for _, p := range req.PartsToCommit {
		chunk, exists := u.parts[*p.PartNum]
		if !exists {
			return objectstorage.CommitMultipartUploadResponse{}, fakeServiceError{code: http.StatusBadRequest, msg: "missing part"}
		}
		assembled.Write(chunk)
	}
	f.objects[u.key] = assembled.Bytes()
	delete(f.uploads, *req.UploadId)
	return objectstorage.CommitMultipartUploadResponse{}, nil
}

func (f *fakeOCIClient) AbortMultipartUpload(_ context.Context, req objectstorage.AbortMultipartUploadRequest) (objectstorage.AbortMultipartUploadResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.abortedUploads = append(f.abortedUploads, *req.UploadId)
	delete(f.uploads, *req.UploadId)
	return objectstorage.AbortMultipartUploadResponse{}, nil
}

type nonSeekableReader struct {
	r io.Reader
}

func (n nonSeekableReader) Read(p []byte) (int, error) { return n.r.Read(p) }

func TestOCIStoreRetryRangeAndNotFound(t *testing.T) {
	t.Parallel()

	fake := newFakeOCIClient()
	fake.putErrs = []error{fakeServiceError{code: http.StatusServiceUnavailable, msg: "transient 503"}}
	store := &OCIStore{client: fake, namespace: "ns", bucket: "a1cam-media"}
	ctx := context.Background()

	payload := []byte("0123456789abcdef")
	key := "cameras/a1-mini/timelapses/2026/12/print.mp4"
	if err := store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "video/mp4"); err != nil {
		t.Fatalf("Put failed despite retry: %v", err)
	}

	meta, err := store.Head(ctx, key)
	if err != nil || meta.SizeBytes != 16 {
		t.Fatalf("Head = %+v err=%v", meta, err)
	}

	// Explicit range
	stream, err := store.GetRange(ctx, key, &ByteRange{Start: 2, End: 7})
	if err != nil {
		t.Fatalf("GetRange failed: %v", err)
	}
	got, _ := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(got) != "234567" || !stream.Partial || stream.TotalSize != 16 || stream.RangeStart != 2 || stream.RangeEnd != 7 {
		t.Fatalf("unexpected OCI range response: got=%q stream=%+v", string(got), stream)
	}

	// Suffix range (bytes=-4)
	stream, err = store.GetRange(ctx, key, &ByteRange{Suffix: 4})
	if err != nil {
		t.Fatalf("GetRange suffix failed: %v", err)
	}
	got, _ = io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(got) != "cdef" || fake.lastGetRangeHdr != "bytes=-4" {
		t.Fatalf("unexpected suffix response: got=%q header=%q", string(got), fake.lastGetRangeHdr)
	}

	// HTTP 416 maps to ErrRangeNotSatisfiable
	fake.forceGetRange416 = true
	if _, err := store.GetRange(ctx, key, &ByteRange{Start: 99, End: 120}); !errors.Is(err, ErrRangeNotSatisfiable) {
		t.Fatalf("expected ErrRangeNotSatisfiable on HTTP 416, got %v", err)
	}
	fake.forceGetRange416 = false

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := store.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestOCIStoreMultipartUploadAndAbort(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("multipart upload commits cleanly when >= threshold or unknown size", func(t *testing.T) {
		fake := newFakeOCIClient()
		store := &OCIStore{
			client:             fake,
			namespace:          "ns",
			bucket:             "bkt",
			multipartThreshold: 32,
			multipartPartSize:  10,
		}
		payload := bytes.Repeat([]byte("abcdefghij"), 4) // 40 bytes -> 4 parts
		key := "cameras/a1/recordings/2026/12/big.mp4"
		if err := store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "video/mp4"); err != nil {
			t.Fatalf("multipart Put failed: %v", err)
		}
		if fake.putCalls != 0 {
			t.Fatalf("expected multipart upload, not single PutObject (putCalls=%d)", fake.putCalls)
		}
		if !bytes.Equal(fake.objects[key], payload) {
			t.Fatalf("assembled object mismatch: got %d bytes, want %d", len(fake.objects[key]), len(payload))
		}

		// Unknown size (-1) also uses multipart upload.
		unknownKey := "cameras/a1/recordings/2026/12/stream.mp4"
		if err := store.Put(ctx, unknownKey, nonSeekableReader{r: bytes.NewReader([]byte("unknown-size-data"))}, -1, "video/mp4"); err != nil {
			t.Fatalf("unknown-size Put failed: %v", err)
		}
		if string(fake.objects[unknownKey]) != "unknown-size-data" {
			t.Fatalf("unknown-size object = %q", string(fake.objects[unknownKey]))
		}
	})

	t.Run("multipart upload aborts on part failure", func(t *testing.T) {
		fake := newFakeOCIClient()
		fake.failPartNum = 2
		fake.failPartErr = fakeServiceError{code: http.StatusBadRequest, msg: "part 2 rejected"}
		store := &OCIStore{
			client:             fake,
			namespace:          "ns",
			bucket:             "bkt",
			multipartThreshold: 20,
			multipartPartSize:  10,
		}
		payload := bytes.Repeat([]byte("x"), 25)
		err := store.Put(ctx, "cameras/a1/recordings/2026/12/fail.mp4", bytes.NewReader(payload), int64(len(payload)), "video/mp4")
		if err == nil {
			t.Fatal("expected multipart Put to fail on part 2")
		}
		if len(fake.abortedUploads) != 1 {
			t.Fatalf("expected 1 AbortMultipartUpload call, got %d", len(fake.abortedUploads))
		}
	})
}

func TestOCIStoreRetryPolicySeekOffsetAndNonSeekableErrorPreservation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. 501 Not Implemented must NOT be retried.
	if isOCIRetryable(fakeServiceError{code: http.StatusNotImplemented, msg: "501"}) {
		t.Fatal("501 Not Implemented must not be retryable")
	}
	for _, code := range []int{429, 500, 502, 503, 504} {
		if !isOCIRetryable(fakeServiceError{code: code, msg: "transient"}) {
			t.Fatalf("HTTP %d should be retryable", code)
		}
	}
	if !isOCIRetryable(io.ErrUnexpectedEOF) {
		t.Fatal("io.ErrUnexpectedEOF should be retryable")
	}
	if !isOCIRetryable(fakeNetError{msg: "reset", timeout: true}) {
		t.Fatal("net.Error should be retryable")
	}
	if isOCIRetryable(context.Canceled) || isOCIRetryable(context.DeadlineExceeded) {
		t.Fatal("context errors must not be retryable")
	}

	fake501 := newFakeOCIClient()
	fake501.putErrs = []error{fakeServiceError{code: http.StatusNotImplemented, msg: "not implemented"}}
	store501 := &OCIStore{client: fake501, namespace: "ns", bucket: "bkt"}
	if err := store501.Put(ctx, "k", bytes.NewReader([]byte("hi")), 2, "text/plain"); err == nil {
		t.Fatal("expected 501 error")
	}
	if fake501.putCalls != 1 {
		t.Fatalf("501 should not be retried: putCalls=%d, want 1", fake501.putCalls)
	}

	// 2. Non-seekable stream above buffer limit preserves real OCI error without retrying.
	fakeNS := newFakeOCIClient()
	realErr := fakeServiceError{code: http.StatusServiceUnavailable, msg: "real oci 503"}
	fakeNS.putErrs = []error{realErr}
	storeNS := &OCIStore{
		client:             fakeNS,
		namespace:          "ns",
		bucket:             "bkt",
		bufferRetryLimit:   8,
		multipartThreshold: 64,
	}
	err := storeNS.Put(ctx, "k", nonSeekableReader{r: bytes.NewReader(make([]byte, 16))}, 16, "application/octet-stream")
	if !errors.Is(err, realErr) {
		t.Fatalf("expected real OCI error preserved, got %v", err)
	}
	if fakeNS.putCalls != 1 {
		t.Fatalf("non-seekable unbuffered PUT must not retry: putCalls=%d", fakeNS.putCalls)
	}

	// 3. Initial io.ReadSeeker offset is remembered across retries (not rewound to byte 0!).
	fakeSeek := newFakeOCIClient()
	fakeSeek.putErrs = []error{io.ErrUnexpectedEOF}
	storeSeek := &OCIStore{client: fakeSeek, namespace: "ns", bucket: "bkt"}
	rs := bytes.NewReader([]byte("HEADER:ACTUAL_PAYLOAD"))
	if _, err := rs.Seek(7, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if err := storeSeek.Put(ctx, "offset.bin", rs, int64(len("ACTUAL_PAYLOAD")), "application/octet-stream"); err != nil {
		t.Fatalf("Put with seeker offset failed: %v", err)
	}
	if got := string(fakeSeek.objects["offset.bin"]); got != "ACTUAL_PAYLOAD" {
		t.Fatalf("rewound to wrong offset: got %q, want ACTUAL_PAYLOAD", got)
	}

	// 4. Single-part PUT rejects negative size directly.
	if err := storeSeek.putSinglePart(ctx, "neg.bin", bytes.NewReader(nil), -1, "application/octet-stream"); err == nil {
		t.Fatal("expected putSinglePart to reject sizeBytes < 0")
	}
}

func TestOCIStoreListPagination(t *testing.T) {
	t.Parallel()

	fake := newFakeOCIClient()
	fake.listPageSize = 2
	fake.objects["backups/sqlite/a1cam-2026-12-01.db.zst"] = []byte("1")
	fake.objects["backups/sqlite/a1cam-2026-12-02.db.zst"] = []byte("22")
	fake.objects["backups/sqlite/a1cam-2026-12-03.db.zst"] = []byte("333")
	fake.objects["backups/sqlite/a1cam-2026-12-04.db.zst"] = []byte("4444")
	fake.objects["backups/sqlite/a1cam-2026-12-05.db.zst"] = []byte("55555")
	fake.objects["cameras/a1/snapshots/2026/12/a.jpg"] = []byte("jpg")

	store := &OCIStore{client: fake, namespace: "ns", bucket: "bkt"}
	items, err := store.List(context.Background(), BuildBackupPrefix(""))
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("List len = %d, want 5: %+v", len(items), items)
	}
	if items[0].Key != "backups/sqlite/a1cam-2026-12-01.db.zst" || items[0].SizeBytes != 1 || items[4].SizeBytes != 5 {
		t.Fatalf("unexpected List items: %+v", items)
	}
}
