package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ErrNotFound is returned when a requested database entity does not exist.
var ErrNotFound = errors.New("store: not found")

// ErrConflict is returned when an optimistic concurrency precondition fails (e.g. stale password hash).
var ErrConflict = errors.New("store: conflict")

// sqliteTimeLayout is a fixed-width 30-character UTC timestamp that sorts monotonically as SQLite TEXT.
const sqliteTimeLayout = "2006-01-02T15:04:05.000000000Z"

// Store wraps pure-Go SQLite with WAL mode and separate writer/reader pools.
type Store struct {
	writer *sql.DB
	reader *sql.DB
}

func buildSQLiteDSN(dbPath, rawQuery string) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("resolve db path: %w", err)
	}
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(abs),
		RawQuery: rawQuery,
	}
	return u.String(), nil
}

// Open opens (or creates) the SQLite database at dbPath and applies embedded migrations.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	// Pre-create and restrict the live SQLite database and any existing WAL/SHM sidecars
	// to 0600 before opening so SQLite inherits 0600 on fresh and upgraded installs.
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create db file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close db file: %w", err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		return nil, fmt.Errorf("chmod db file: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(dbPath+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("chmod sqlite sidecar %s: %w", suffix, err)
		}
	}

	writerDSN, err := buildSQLiteDSN(dbPath, "_busy_timeout=5000&_journal_mode=WAL&_foreign_keys=ON&_synchronous=NORMAL&_txlock=immediate")
	if err != nil {
		return nil, err
	}

	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("ping sqlite writer: %w", err)
	}

	s := &Store{writer: writer}
	if err := s.migrate(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}

	readerDSN, err := buildSQLiteDSN(dbPath, "_busy_timeout=5000&_foreign_keys=ON&_query_only=ON")
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	reader.SetMaxOpenConns(4)
	reader.SetMaxIdleConns(4)
	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = s.Close()
		return nil, fmt.Errorf("ping sqlite reader: %w", err)
	}
	s.reader = reader
	return s, nil
}

// Close closes both reader and writer pools cleanly.
func (s *Store) Close() error {
	var errR, errW error
	if s.reader != nil {
		errR = s.reader.Close()
	}
	if s.writer != nil {
		errW = s.writer.Close()
	}
	return errors.Join(errR, errW)
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.writer.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var existing string
		err := s.writer.QueryRowContext(ctx, `SELECT version FROM schema_migrations WHERE version = ?`, name).Scan(&existing)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check migration %s: %w", name, err)
		}

		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}

		tx, err := s.writer.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, name, formatTime(time.Now())); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}
	return nil
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{sqliteTimeLayout, time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func formatTime(t time.Time) string {
	return t.UTC().Format(sqliteTimeLayout)
}
