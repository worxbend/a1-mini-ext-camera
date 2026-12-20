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

const defaultMaxRestoreBytes int64 = 512 << 20 // 512 MiB cap against decompression bombs

var sqliteFileHeader = []byte("SQLite format 3\x00")

// BackupZstd writes a consistent SQLite snapshot via VACUUM INTO and atomically compresses it with zstd.
func (s *Store) BackupZstd(ctx context.Context, dstPath string) (int64, error) {
	dstDir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dstDir, 0o750); err != nil {
		return 0, fmt.Errorf("create backup dir: %w", err)
	}

	// Stage the plaintext SQLite snapshot inside a private 0700 temp directory to avoid
	// umask-dependent world-readable exposure and TOCTOU races.
	rawDir, err := os.MkdirTemp(dstDir, ".backup-raw-*")
	if err != nil {
		return 0, fmt.Errorf("create raw backup temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(rawDir) }()
	if err := os.Chmod(rawDir, 0o700); err != nil {
		return 0, fmt.Errorf("chmod raw backup temp dir: %w", err)
	}
	rawTmp := filepath.Join(rawDir, "snapshot.sqlite")

	if _, err := s.writer.ExecContext(ctx, `VACUUM INTO ?`, rawTmp); err != nil {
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
	if err := syncDir(dstDir); err != nil {
		return 0, fmt.Errorf("sync backup dir: %w", err)
	}

	st, err := os.Stat(dstPath)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// RestoreZstd decompresses, validates, and atomically installs a zstd SQLite backup at dbPath,
// committing the replacement file before cleaning up stale sibling WAL/SHM/journal sidecars.
func RestoreZstd(srcPath, dbPath string) error {
	return restoreZstdWithLimit(srcPath, dbPath, defaultMaxRestoreBytes)
}

func restoreZstdWithLimit(srcPath, dbPath string, maxBytes int64) error {
	if maxBytes <= 0 {
		return errors.New("invalid max restore size")
	}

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

	n, err := io.Copy(out, io.LimitReader(dec, maxBytes+1))
	if err != nil {
		_ = out.Close()
		return fmt.Errorf("decompress backup: %w", err)
	}
	if n > maxBytes {
		_ = out.Close()
		return fmt.Errorf("decompressed backup exceeds maximum allowed size (%d bytes)", maxBytes)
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

	// Commit the new DB file before removing stale sidecars so a failed rename
	// can never destroy uncheckpointed live WAL data.
	if err := os.Rename(tmpPath, dbPath); err != nil {
		return fmt.Errorf("commit restored db: %w", err)
	}
	cleanupTmp = false

	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(dbPath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stale sqlite sidecar %s: %w", suffix, err)
		}
	}
	if err := syncDir(dbDir); err != nil {
		return fmt.Errorf("sync db dir: %w", err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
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

	// immutable=1 allows WAL-flagged backups to verify read-only without creating -wal/-shm sidecars.
	dsn, err := buildSQLiteDSN(path, "mode=ro&immutable=1&_query_only=ON&_busy_timeout=5000")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open candidate sqlite db: %w", err)
	}
	defer func() { _ = db.Close() }()

	rows, err := db.Query(`PRAGMA integrity_check`)
	if err != nil {
		return fmt.Errorf("pragma integrity_check: %w", err)
	}
	var results []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			_ = rows.Close()
			return err
		}
		results = append(results, line)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("sqlite integrity_check failed: %s", strings.Join(results, "; "))
	}

	fkRows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("pragma foreign_key_check: %w", err)
	}
	var fkViolations []string
	for fkRows.Next() {
		var table, parent sql.NullString
		var rowID, fkID sql.NullInt64
		if err := fkRows.Scan(&table, &rowID, &parent, &fkID); err != nil {
			_ = fkRows.Close()
			return err
		}
		fkViolations = append(fkViolations, fmt.Sprintf("%s(rowid=%d)->%s(fk=%d)", table.String, rowID.Int64, parent.String, fkID.Int64))
	}
	if err := fkRows.Err(); err != nil {
		_ = fkRows.Close()
		return err
	}
	if err := fkRows.Close(); err != nil {
		return err
	}
	if len(fkViolations) > 0 {
		return fmt.Errorf("sqlite foreign_key_check failed: %s", strings.Join(fkViolations, "; "))
	}

	var migrationsTable string
	if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&migrationsTable); err != nil {
		return fmt.Errorf("missing schema_migrations table: %w", err)
	}
	var initMigration string
	if err := db.QueryRow(`SELECT version FROM schema_migrations WHERE version = '001_init.sql'`).Scan(&initMigration); err != nil {
		return fmt.Errorf("missing required migration 001_init.sql: %w", err)
	}
	for _, tableName := range []string{"users", "sessions", "cameras", "media_items", "alert_channels", "alert_events"} {
		var found string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, tableName).Scan(&found); err != nil {
			return fmt.Errorf("missing required table %q: %w", tableName, err)
		}
	}
	return nil
}
