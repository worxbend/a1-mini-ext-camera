package store

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// BackupZstd writes a consistent SQLite snapshot via VACUUM INTO and compresses it with zstd.
func (s *Store) BackupZstd(ctx context.Context, dstPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return 0, fmt.Errorf("create backup dir: %w", err)
	}

	rawTmp := dstPath + ".sqlite.tmp"
	_ = os.Remove(rawTmp)
	defer func() { _ = os.Remove(rawTmp) }()

	escaped := strings.ReplaceAll(rawTmp, "'", "''")
	if _, err := s.writer.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped)); err != nil {
		return 0, fmt.Errorf("sqlite vacuum into: %w", err)
	}

	in, err := os.Open(rawTmp)
	if err != nil {
		return 0, fmt.Errorf("open vacuum snapshot: %w", err)
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create backup file: %w", err)
	}

	enc, err := zstd.NewWriter(out)
	if err != nil {
		_ = out.Close()
		return 0, fmt.Errorf("create zstd writer: %w", err)
	}
	if _, err := io.Copy(enc, in); err != nil {
		_ = enc.Close()
		_ = out.Close()
		return 0, fmt.Errorf("compress backup: %w", err)
	}
	if err := enc.Close(); err != nil {
		_ = out.Close()
		return 0, fmt.Errorf("finalize zstd backup: %w", err)
	}
	if err := out.Close(); err != nil {
		return 0, err
	}

	st, err := os.Stat(dstPath)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// RestoreZstd decompresses a zstd SQLite backup atomically to dbPath.
func RestoreZstd(srcPath, dbPath string) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open backup %q: %w", srcPath, err)
	}
	defer func() { _ = in.Close() }()

	dec, err := zstd.NewReader(in)
	if err != nil {
		return fmt.Errorf("create zstd reader: %w", err)
	}
	defer dec.Close()

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return err
	}
	tmp := dbPath + ".restore.tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, dec); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("decompress backup: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dbPath)
}
