package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
)

// LocalStore implements MediaStore on a local directory for development and testing.
type LocalStore struct {
	root string
}

// NewLocalStore creates a local filesystem MediaStore rooted at rootDir.
func NewLocalStore(rootDir string) (*LocalStore, error) {
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve local storage root: %w", err)
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		return nil, fmt.Errorf("create local storage root: %w", err)
	}
	return &LocalStore{root: abs}, nil
}

func (s *LocalStore) Driver() string { return "local" }

func (s *LocalStore) resolve(key string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(strings.TrimPrefix(key, "/")))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid object key %q", key)
	}
	full := filepath.Join(s.root, clean)
	rel, err := filepath.Rel(s.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("object key escapes root: %q", key)
	}
	return full, nil
}

func (s *LocalStore) Put(_ context.Context, key string, r io.Reader, _ int64, _ string) error {
	full, err := s.resolve(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		return fmt.Errorf("mkdir for %q: %w", key, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(full), ".upload-*")
	if err != nil {
		return fmt.Errorf("create temp file for %q: %w", key, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write %q: %w", key, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %q: %w", key, err)
	}
	if err := os.Rename(tmpPath, full); err != nil {
		return fmt.Errorf("commit %q: %w", key, err)
	}
	cleanup = false
	return nil
}

func (s *LocalStore) Head(_ context.Context, key string) (ObjectMeta, error) {
	full, err := s.resolve(key)
	if err != nil {
		return ObjectMeta{}, err
	}
	st, err := os.Stat(full)
	if errors.Is(err, os.ErrNotExist) {
		return ObjectMeta{}, ErrNotFound
	}
	if err != nil {
		return ObjectMeta{}, err
	}
	return ObjectMeta{
		Key:          key,
		SizeBytes:    st.Size(),
		ContentType:  detectContentType(key),
		LastModified: st.ModTime().UTC(),
	}, nil
}

func (s *LocalStore) GetRange(_ context.Context, key string, br *ByteRange) (*ObjectStream, error) {
	full, err := s.resolve(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	total := st.Size()
	ct := detectContentType(key)
	if br == nil {
		return &ObjectStream{
			Body:          f,
			ContentLength: total,
			TotalSize:     total,
			ContentType:   ct,
			RangeStart:    0,
			RangeEnd:      max(total-1, 0),
			Partial:       false,
		}, nil
	}

	start := br.Start
	end := br.End
	if end < 0 || end >= total {
		end = total - 1
	}
	if start < 0 || start >= total || end < start {
		_ = f.Close()
		return nil, fmt.Errorf("unsatisfiable range %d-%d for size %d", start, end, total)
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, err
	}
	length := end - start + 1
	return &ObjectStream{
		Body:          &limitedReadCloser{Reader: io.LimitReader(f, length), Closer: f},
		ContentLength: length,
		TotalSize:     total,
		ContentType:   ct,
		RangeStart:    start,
		RangeEnd:      end,
		Partial:       true,
	}, nil
}

func (s *LocalStore) Delete(_ context.Context, key string) error {
	full, err := s.resolve(key)
	if err != nil {
		return err
	}
	err = os.Remove(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

func detectContentType(key string) string {
	if ct := mime.TypeByExtension(filepath.Ext(key)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}
