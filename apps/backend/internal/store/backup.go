package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

var sqliteFileHeader = []byte("SQLite format 3\x00")

// BackupZstd writes a consistent SQLite snapshot via VACUUM INTO and atomically compresses it with zstd.
func (s *Store) BackupZstd(ctx context.Context, dstPath string) (int64, error) {
	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return 0, fmt.Errorf("create backup dir: %w", err)
	}

	// Reserve a unique temp path in dstDir; VACUUM INTO requires the destination file not exist yet.
	rawFile, err := os.CreateTemp(dstDir, ".backup-raw-*.sqlite")
	if err != nil {
		return 0, fmt.Errorf("create raw backup temp path: %w", err)
	}
	rawTmp := rawFile.Name()
	_ = rawFile.Close()
	if err := os.Remove(rawTmp); err != nil {
		return 0, fmt.Errorf("prepare raw backup temp path: %w", err)
	}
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

	out, err := os.CreateTemp(dstDir, ".backup-zst-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("create temp backup file: %w", err)
	}
	zstTmp := out.Name()
	cleanupZst := true
	defer func() {
		if cleanupZst {
			_ = os.Remove(zstTmp)
		}
	}()
	if err := out.Chmod(0o600); err != nil {
		_ = out.Close()
		return 0, fmt.Errorf("chmod temp backup file: %w", err)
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
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return 0, fmt.Errorf("sync backup file: %w", err)
	}
	if err := out.Close(); err != nil {
		return 0, err
	}

	if err := os.Rename(zstTmp, dstPath); err != nil {
		return 0, fmt.Errorf("commit backup file: %w", err)
	}
	cleanupZst = false

	st, err := os.Stat(dstPath)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// RestoreZstd decompresses, validates, and atomically installs a zstd SQLite backup at dbPath,
// removing any stale sibling WAL/SHM/journal files before swapping the database file in place.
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

	dbDir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		return err
	}

	out, err := os.CreateTemp(dbDir, ".restore-*.sqlite.tmp")
	if err != nil {
		return fmt.Errorf("create temp restore file: %w", err)
	}
	tmpPath := out.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := out.Chmod(0o600); err != nil {
		_ = out.Close()
		return fmt.Errorf("chmod temp restore file: %w", err)
	}

	if _, err := io.Copy(out, dec); err != nil {
		_ = out.Close()
		return fmt.Errorf("decompress backup: %w", err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return fmt.Errorf("sync restored file: %w", err)
	}
	if err := out.Close(); err != nil {
		return err
	}

	if err := verifySQLiteFile(tmpPath); err != nil {
		return fmt.Errorf("validate restored sqlite db: %w", err)
	}

	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(dbPath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale sqlite sidecar %s: %w", suffix, err)
		}
	}

	if err := os.Rename(tmpPath, dbPath); err != nil {
		return fmt.Errorf("commit restored db: %w", err)
	}
	cleanupTmp = false
	return nil
}

func verifySQLiteFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	header := make([]byte, len(sqliteFileHeader))
	_, readErr := io.ReadFull(f, header)
	_ = f.Close()
	if readErr != nil {
		return fmt.Errorf("read sqlite header: %w", readErr)
	}
	if !bytes.Equal(header, sqliteFileHeader) {
		return errors.New("invalid sqlite file header")
	}

	dsn, err := buildSQLiteDSN(path, "mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open candidate sqlite db: %w", err)
	}
	defer func() { _ = db.Close() }()

	rows, err := db.Query(`PRAGMA quick_check`)
	if err != nil {
		return fmt.Errorf("pragma quick_check: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		results = append(results, line)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("sqlite quick_check failed: %s", strings.Join(results, "; "))
	}
	return nil
}
