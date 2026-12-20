package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
)

// ErrNotFound is returned when an object key does not exist in the MediaStore.
var ErrNotFound = errors.New("storage: object not found")

// ErrRangeNotSatisfiable is returned when a requested byte range cannot be satisfied for the object size.
var ErrRangeNotSatisfiable = errors.New("storage: range not satisfiable")

// RangeNotSatisfiableError wraps ErrRangeNotSatisfiable with the known TotalSize of the object
// so HTTP Range proxies can emit an RFC 9110 Content-Range: bytes */<total> header on 416 responses.
type RangeNotSatisfiableError struct {
	TotalSize int64
}

func (e *RangeNotSatisfiableError) Error() string {
	return fmt.Sprintf("%s (total=%d)", ErrRangeNotSatisfiable.Error(), e.TotalSize)
}

func (e *RangeNotSatisfiableError) Unwrap() error {
	return ErrRangeNotSatisfiable
}

// MediaKind classifies durable objects stored under a camera prefix.
type MediaKind string

const (
	MediaKindSnapshots  MediaKind = "snapshots"
	MediaKindRecordings MediaKind = "recordings"
	MediaKindTimelapses MediaKind = "timelapses"
)

// ObjectMeta describes a stored media object.
type ObjectMeta struct {
	Key          string
	SizeBytes    int64
	ContentType  string
	LastModified time.Time
}

// ByteRange represents an HTTP byte range request.
// When Suffix > 0, it requests the last Suffix bytes of the object (RFC 9110 bytes=-N).
// Otherwise it represents an inclusive HTTP byte range [Start, End], where End < 0 reads to EOF.
type ByteRange struct {
	Start  int64
	End    int64
	Suffix int64
}

// ObjectStream carries object content and metadata returned by GetRange.
type ObjectStream struct {
	Body          io.ReadCloser
	ContentLength int64
	TotalSize     int64
	ContentType   string
	RangeStart    int64
	RangeEnd      int64
	Partial       bool
}

// MediaStore abstracts durable object storage (Oracle Object Storage in OCI, local disk in dev).
type MediaStore interface {
	Driver() string
	Put(ctx context.Context, key string, r io.Reader, sizeBytes int64, contentType string) error
	GetRange(ctx context.Context, key string, br *ByteRange) (*ObjectStream, error)
	Head(ctx context.Context, key string) (ObjectMeta, error)
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix string) ([]ObjectMeta, error)
}

func validateCameraSlug(cameraSlug string) (string, error) {
	slug := strings.TrimSpace(cameraSlug)
	if slug == "" || slug == "." || slug == ".." ||
		strings.Contains(slug, "..") ||
		strings.Contains(slug, "/") ||
		strings.Contains(slug, `\`) {
		return "", fmt.Errorf("invalid camera slug %q", cameraSlug)
	}
	return slug, nil
}

// BuildObjectKey formats a canonical key:
// [prefix/]cameras/<cameraSlug>/<kind>/<YYYY>/<MM>/<filename>
func BuildObjectKey(prefix, cameraSlug string, kind MediaKind, ts time.Time, filename string) (string, error) {
	slug, err := validateCameraSlug(cameraSlug)
	if err != nil {
		return "", err
	}
	trimmedName := strings.TrimSpace(filename)
	if strings.Contains(trimmedName, `\`) {
		return "", fmt.Errorf("invalid filename %q", filename)
	}
	name := path.Base(trimmedName)
	if name == "" || name == "." || name == ".." || name == "/" {
		return "", fmt.Errorf("invalid filename %q", filename)
	}
	utc := ts.UTC()
	parts := []string{"cameras", slug, string(kind), fmt.Sprintf("%04d", utc.Year()), fmt.Sprintf("%02d", utc.Month()), name}
	if p := strings.Trim(strings.TrimSpace(prefix), "/"); p != "" {
		parts = append([]string{p}, parts...)
	}
	return path.Join(parts...), nil
}

// BuildBackupKey formats a daily SQLite backup key:
// [prefix/]backups/sqlite/a1cam-<YYYY-MM-DD>.db.zst
func BuildBackupKey(prefix string, ts time.Time) string {
	name := fmt.Sprintf("a1cam-%s.db.zst", ts.UTC().Format("2006-01-02"))
	return BuildBackupPrefix(prefix) + name
}

// BuildBackupPrefix formats the prefix under which SQLite backups are stored:
// [prefix/]backups/sqlite/
func BuildBackupPrefix(prefix string) string {
	if p := strings.Trim(strings.TrimSpace(prefix), "/"); p != "" {
		return path.Join(p, "backups", "sqlite") + "/"
	}
	return "backups/sqlite/"
}

// BuildCameraPrefix formats the prefix under which a camera's media objects are stored:
// [prefix/]cameras/<cameraSlug>/
func BuildCameraPrefix(prefix, cameraSlug string) (string, error) {
	slug, err := validateCameraSlug(cameraSlug)
	if err != nil {
		return "", err
	}
	parts := []string{"cameras", slug}
	if p := strings.Trim(strings.TrimSpace(prefix), "/"); p != "" {
		parts = append([]string{p}, parts...)
	}
	return path.Join(parts...) + "/", nil
}
