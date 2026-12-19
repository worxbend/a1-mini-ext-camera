package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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

func (e fakeServiceError) Error() string             { return e.msg }
func (e fakeServiceError) GetHTTPStatusCode() int    { return e.code }
func (e fakeServiceError) GetMessage() string        { return e.msg }
func (e fakeServiceError) GetCode() string           { return fmt.Sprintf("HTTP%d", e.code) }
func (e fakeServiceError) GetOpcRequestID() string   { return "req-test" }

type fakeOCIClient struct {
	mu           sync.Mutex
	objects      map[string][]byte
	failNextPuts int
}

func (f *fakeOCIClient) PutObject(_ context.Context, req objectstorage.PutObjectRequest) (objectstorage.PutObjectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextPuts > 0 {
		f.failNextPuts--
		return objectstorage.PutObjectResponse{}, fakeServiceError{code: http.StatusServiceUnavailable, msg: "transient 503"}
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
		var start, end int64
		_, _ = fmt.Sscanf(*req.Range, "bytes=%d-%d", &start, &end)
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

func TestOCIStoreRetryRangeAndNotFound(t *testing.T) {
	t.Parallel()

	fake := &fakeOCIClient{
		objects:      make(map[string][]byte),
		failNextPuts: 1, // prove retry on transient 503 works cleanly
	}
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

	stream, err := store.GetRange(ctx, key, &ByteRange{Start: 2, End: 7})
	if err != nil {
		t.Fatalf("GetRange failed: %v", err)
	}
	got, _ := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(got) != "234567" || !stream.Partial || stream.TotalSize != 16 || stream.RangeStart != 2 || stream.RangeEnd != 7 {
		t.Fatalf("unexpected OCI range response: got=%q stream=%+v", string(got), stream)
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := store.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
