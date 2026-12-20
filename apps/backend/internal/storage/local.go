package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"sort"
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
	clean := filepath.Clean(filepath.FromSlash(strings.TrimLeft(key, "/")))
	if clean == "." || clean == ".." || clean == string(filepath.Separator) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid object key %q", key)
	}
	full := filepath.Join(s.root, clean)
	rel, err := filepath.Rel(s.root, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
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
	if st.IsDir() {
		return ObjectMeta{}, ErrNotFound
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
	if st.IsDir() {
		_ = f.Close()
		return nil, ErrNotFound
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

	var start, end int64
	if br.Suffix < 0 {
		_ = f.Close()
		return nil, &RangeNotSatisfiableError{TotalSize: total}
	}
	if br.Suffix > 0 {
		if total == 0 {
			_ = f.Close()
			return nil, &RangeNotSatisfiableError{TotalSize: total}
		}
		start = max(total-br.Suffix, 0)
		end = total - 1
	} else {
		start = br.Start
		end = br.End
		if end < 0 || end >= total {
			end = total - 1
		}
		if total == 0 || start < 0 || start >= total || end < start {
			_ = f.Close()
			return nil, &RangeNotSatisfiableError{TotalSize: total}
		}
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

func (s *LocalStore) List(ctx context.Context, prefix string) ([]ObjectMeta, error) {
	normPrefix := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(prefix)), "/")
	if strings.Contains(normPrefix, "..") {
		return nil, fmt.Errorf("invalid list prefix %q", prefix)
	}

	walkRoot := s.root
	if normPrefix != "" {
		dirPrefix := normPrefix
		if !strings.HasSuffix(dirPrefix, "/") {
			dirPrefix = path.Dir(dirPrefix)
		}
		dirPrefix = strings.Trim(dirPrefix, "/")
		if dirPrefix != "" && dirPrefix != "." {
			candidate, err := s.resolve(dirPrefix)
			if err != nil {
				return nil, err
			}
			st, err := os.Stat(candidate)
			if errors.Is(err, os.ErrNotExist) {
				return []ObjectMeta{}, nil
			}
			if err != nil {
				return nil, err
			}
			if st.IsDir() {
				walkRoot = candidate
			} else {
				walkRoot = filepath.Dir(candidate)
			}
		}
	}

	out := make([]ObjectMeta, 0)
	err := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".upload-") {
			return nil
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if normPrefix != "" && !strings.HasPrefix(key, normPrefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		out = append(out, ObjectMeta{
			Key:          key,
			SizeBytes:    info.Size(),
			ContentType:  detectContentType(key),
			LastModified: info.ModTime().UTC(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Key < out[j].Key
	})
	return out, nil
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
