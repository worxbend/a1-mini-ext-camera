package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestStoreCRUDAndBackupRestore(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "a1cam.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Bootstrap admin user idempotency
	created, err := st.EnsureBootstrapUser(ctx, "admin", "hash1")
	if err != nil || !created {
		t.Fatalf("EnsureBootstrapUser first call: created=%v err=%v", created, err)
	}
	created, err = st.EnsureBootstrapUser(ctx, "admin2", "hash2")
	if err != nil || created {
		t.Fatalf("EnsureBootstrapUser second call should be no-op: created=%v err=%v", created, err)
	}

	user, err := st.GetUserByUsername(ctx, "admin")
	if err != nil || user.Username != "admin" {
		t.Fatalf("GetUserByUsername: %+v err=%v", user, err)
	}
	byID, err := st.GetUserByID(ctx, user.ID)
	if err != nil || byID.Username != "admin" {
		t.Fatalf("GetUserByID: %+v err=%v", byID, err)
	}
	if _, err := st.GetUserByID(ctx, "missing-user"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing user, got %v", err)
	}

	// Session lifecycle
	if err := st.CreateSession(ctx, "tokhash", user.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessUser, err := st.GetSessionUser(ctx, "tokhash")
	if err != nil || sessUser.ID != user.ID {
		t.Fatalf("GetSessionUser: %+v err=%v", sessUser, err)
	}

	// Camera CRUD
	cam, err := st.CreateCamera(ctx, "A1 Mini Bed", "a1-mini", "camhash1")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	if cam.StreamPath() != "cam_a1-mini" {
		t.Fatalf("StreamPath = %q, want cam_a1-mini", cam.StreamPath())
	}

	// Unique constraint errors (duplicate slug / token_hash)
	if _, err := st.CreateCamera(ctx, "Dup Slug", "a1-mini", "camhash2"); err == nil {
		t.Fatal("expected unique constraint error on duplicate slug")
	}
	if _, err := st.CreateCamera(ctx, "Dup Token", "a1-mini-2", "camhash1"); err == nil {
		t.Fatal("expected unique constraint error on duplicate token_hash")
	}

	byTok, err := st.GetCameraByTokenHash(ctx, "camhash1")
	if err != nil || byTok.ID != cam.ID {
		t.Fatalf("GetCameraByTokenHash: %+v err=%v", byTok, err)
	}

	// Media + FIFO ordering respecting pinned items
	m1, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "old pinned", ObjectKey: "k1", ThumbKey: "t1", ContentType: "image/jpeg", SizeBytes: 1000, Pinned: true,
		CreatedAt: time.Now().UTC().Add(-2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem m1: %v", err)
	}
	m2, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam.ID, Kind: "recording", Title: "unpinned", ObjectKey: "k2", ContentType: "video/mp4", SizeBytes: 2500, Pinned: false,
		CreatedAt: time.Now().UTC().Add(-1 * time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem m2: %v", err)
	}
	// Duplicate object_key must fail unique constraint.
	if _, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam.ID, Kind: "recording", Title: "dup", ObjectKey: "k2", ContentType: "video/mp4", SizeBytes: 100,
	}); err == nil {
		t.Fatal("expected unique constraint error on duplicate object_key")
	}

	total, err := st.TotalMediaBytes(ctx)
	if err != nil || total != 3500 {
		t.Fatalf("TotalMediaBytes = %d (err=%v), want 3500", total, err)
	}

	stats, err := st.MediaKindStats(ctx)
	if err != nil || stats["snapshot"].Count != 1 || stats["snapshot"].Bytes != 1000 || stats["recording"].Count != 1 || stats["recording"].Bytes != 2500 {
		t.Fatalf("MediaKindStats = %+v err=%v", stats, err)
	}

	keys, err := st.ListCameraMediaKeys(ctx, cam.ID)
	if err != nil || len(keys) != 2 || keys[0].ObjectKey != "k1" || keys[0].ThumbKey != "t1" || keys[1].ObjectKey != "k2" {
		t.Fatalf("ListCameraMediaKeys = %+v err=%v", keys, err)
	}

	prunable, err := st.ListUnpinnedOldest(ctx, 10)
	if err != nil || len(prunable) != 1 || prunable[0].ID != m2.ID {
		t.Fatalf("ListUnpinnedOldest = %+v (err=%v), want only %s", prunable, err, m2.ID)
	}
	updatedMedia, err := st.UpdateMediaItem(ctx, m1.ID, "renamed", false)
	if err != nil || updatedMedia.Title != "renamed" || updatedMedia.Pinned {
		t.Fatalf("UpdateMediaItem: %+v err=%v", updatedMedia, err)
	}
	if _, err := st.UpdateMediaItem(ctx, "missing-media", "x", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing media, got %v", err)
	}

	// Alert channel + event
	ch, err := st.CreateAlertChannel(ctx, AlertChannel{
		Kind: "discord", Name: "Ops", ConfigJSON: `{"webhook_url":"https://example.com"}`, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}
	if _, err := st.RecordAlertEvent(ctx, AlertEvent{
		CameraID: cam.ID, RuleKey: "pi_overheat", DedupeKey: "overheat:" + cam.ID, Message: "hot",
	}); err != nil {
		t.Fatalf("RecordAlertEvent: %v", err)
	}
	last, err := st.LastAlertEventTime(ctx, "overheat:"+cam.ID)
	if err != nil || last.IsZero() {
		t.Fatalf("LastAlertEventTime: %v err=%v", last, err)
	}
	if err := st.DeleteAlertChannel(ctx, ch.ID); err != nil {
		t.Fatalf("DeleteAlertChannel: %v", err)
	}
	if err := st.DeleteAlertChannel(ctx, ch.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting already-deleted alert channel, got %v", err)
	}

	// Backup + Restore round-trip
	backupFile := filepath.Join(dir, "backup.db.zst")
	size, err := st.BackupZstd(ctx, backupFile)
	if err != nil || size == 0 {
		t.Fatalf("BackupZstd: size=%d err=%v", size, err)
	}

	restoredPath := filepath.Join(dir, "restored.db")
	if err := RestoreZstd(backupFile, restoredPath); err != nil {
		t.Fatalf("RestoreZstd: %v", err)
	}
	st2, err := Open(ctx, restoredPath)
	if err != nil {
		t.Fatalf("Open restored db: %v", err)
	}
	defer func() { _ = st2.Close() }()

	gotCam, err := st2.GetCameraBySlug(ctx, "a1-mini")
	if err != nil || gotCam.ID != cam.ID {
		t.Fatalf("restored camera lookup failed: %+v err=%v", gotCam, err)
	}

	if err := st.DeleteCamera(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing camera, got %v", err)
	}
}

func TestStorePragmasEscapedPathMigrationIdempotencyAndConcurrency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	// Include space and # in directory path to verify URL-escaped file: DSN handling.
	dir := filepath.Join(t.TempDir(), "dir with space#1")
	dbPath := filepath.Join(dir, "a1cam.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open with special path failed: %v", err)
	}

	var journalMode string
	if err := st.writer.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("writer PRAGMA journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("writer journal_mode = %q, want wal", journalMode)
	}

	var fkWriter, fkReader, queryOnlyReader int
	if err := st.writer.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkWriter); err != nil || fkWriter != 1 {
		t.Fatalf("writer foreign_keys = %d err=%v, want 1", fkWriter, err)
	}
	if err := st.reader.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkReader); err != nil || fkReader != 1 {
		t.Fatalf("reader foreign_keys = %d err=%v, want 1", fkReader, err)
	}
	if err := st.reader.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnlyReader); err != nil || queryOnlyReader != 1 {
		t.Fatalf("reader query_only = %d err=%v, want 1", queryOnlyReader, err)
	}

	// Reader must refuse writes due to query_only(ON).
	if _, err := st.reader.ExecContext(ctx, `DELETE FROM alert_rules`); err == nil {
		t.Fatal("expected reader write to fail under query_only(ON)")
	}

	// Migration idempotency on reopen.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Re-Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	cam, err := st.CreateCamera(ctx, "Concurrent Cam", "conc-cam", "tok-conc")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// Concurrent reader/writer goroutine stress test under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for w := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 15 {
				key := fmt.Sprintf("k-%d-%d", worker, i)
				if _, err := st.CreateMediaItem(ctx, MediaItem{
					CameraID:    cam.ID,
					Kind:        "snapshot",
					Title:       key,
					ObjectKey:   key,
					ContentType: "image/jpeg",
					SizeBytes:   128,
				}); err != nil {
					errCh <- fmt.Errorf("writer %d-%d: %w", worker, i, err)
					return
				}
			}
		}(w)
	}
	for r := range 4 {
		wg.Add(1)
		go func(readerID int) {
			defer wg.Done()
			for i := range 20 {
				if _, err := st.ListMediaItems(ctx, MediaFilter{CameraID: cam.ID, Limit: 10}); err != nil {
					errCh <- fmt.Errorf("reader %d-%d list: %w", readerID, i, err)
					return
				}
				if _, err := st.TotalMediaBytes(ctx); err != nil {
					errCh <- fmt.Errorf("reader %d-%d total: %w", readerID, i, err)
					return
				}
			}
		}(r)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent stress error: %v", err)
	}

	// ListCameraMediaKeys must return all 60 items without UI limits.
	allKeys, err := st.ListCameraMediaKeys(ctx, cam.ID)
	if err != nil || len(allKeys) != 60 {
		t.Fatalf("ListCameraMediaKeys len = %d err=%v, want 60", len(allKeys), err)
	}
}

func TestStoreFixedWidthTimestampOrderingAndSessionEviction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "ts.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Verify fixed-width 30-char UTC format and backward-compatible parseTime.
	tsExact := time.Date(2026, time.December, 20, 1, 2, 3, 0, time.UTC)
	tsFrac := time.Date(2026, time.December, 20, 1, 2, 3, 500_000_000, time.UTC)
	fExact := formatTime(tsExact)
	fFrac := formatTime(tsFrac)
	if len(fExact) != 30 || len(fFrac) != 30 {
		t.Fatalf("expected 30-char timestamps, got %q (%d) and %q (%d)", fExact, len(fExact), fFrac, len(fFrac))
	}
	// Crucial bugfix check: with RFC3339Nano, "....03Z" sorted AFTER "....03.5Z" because 'Z' (90) > '.' (46)!
	// With fixed-width UTC, exact second MUST sort BEFORE fractional second!
	if !(fExact < fFrac) {
		t.Fatalf("fixed-width timestamps failed monotonic ordering: %q vs %q", fExact, fFrac)
	}
	if !parseTime("2026-12-20T01:02:03Z").Equal(tsExact) || !parseTime("2026-12-20T01:02:03.5Z").Equal(tsFrac) {
		t.Fatal("parseTime lost backward compatibility with RFC3339/RFC3339Nano")
	}

	cam, err := st.CreateCamera(ctx, "TS Cam", "ts-cam", "tok-ts")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// Sub-second ordering in ListUnpinnedOldest (exact second before .5s)
	mEarly, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "early", ObjectKey: "ts-early", ContentType: "image/jpeg", SizeBytes: 10, CreatedAt: tsExact,
	})
	if err != nil {
		t.Fatalf("create early media: %v", err)
	}
	mLate, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "late", ObjectKey: "ts-late", ContentType: "image/jpeg", SizeBytes: 10, CreatedAt: tsFrac,
	})
	if err != nil {
		t.Fatalf("create late media: %v", err)
	}
	oldest, err := st.ListUnpinnedOldest(ctx, 10)
	if err != nil || len(oldest) != 2 || oldest[0].ID != mEarly.ID || oldest[1].ID != mLate.ID {
		t.Fatalf("ListUnpinnedOldest sub-second order wrong: %+v err=%v", oldest, err)
	}

	// Sub-second ordering in LastAlertEventTime
	if _, err := st.RecordAlertEvent(ctx, AlertEvent{
		CameraID: cam.ID, RuleKey: "pi_overheat", DedupeKey: "subsec", Message: "first", CreatedAt: tsExact,
	}); err != nil {
		t.Fatalf("RecordAlertEvent early: %v", err)
	}
	if _, err := st.RecordAlertEvent(ctx, AlertEvent{
		CameraID: cam.ID, RuleKey: "pi_overheat", DedupeKey: "subsec", Message: "second", CreatedAt: tsFrac,
	}); err != nil {
		t.Fatalf("RecordAlertEvent late: %v", err)
	}
	last, err := st.LastAlertEventTime(ctx, "subsec")
	if err != nil || !last.Equal(tsFrac) {
		t.Fatalf("LastAlertEventTime = %v (err=%v), want %v", last, err, tsFrac)
	}

	// Sub-second PruneExpiredSessions + expired-session eviction in GetSessionUser
	if _, err := st.EnsureBootstrapUser(ctx, "admin", "h1"); err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	u, _ := st.GetUserByUsername(ctx, "admin")

	// Session expiring 200ms ago (same second or just before now)
	expiredAt := time.Now().UTC().Add(-200 * time.Millisecond)
	if err := st.CreateSession(ctx, "expired-evict", u.ID, expiredAt); err != nil {
		t.Fatalf("CreateSession expired-evict: %v", err)
	}
	if _, err := st.GetSessionUser(ctx, "expired-evict"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for expired session, got %v", err)
	}
	// Verify GetSessionUser actually evicted the expired row from SQLite.
	var rem int
	if err := st.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, "expired-evict").Scan(&rem); err != nil || rem != 0 {
		t.Fatalf("expected expired session evicted from DB, remaining=%d err=%v", rem, err)
	}

	// PruneExpiredSessions removes expired and keeps active.
	if err := st.CreateSession(ctx, "expired-prune", u.ID, time.Now().UTC().Add(-50*time.Millisecond)); err != nil {
		t.Fatalf("CreateSession expired-prune: %v", err)
	}
	if err := st.CreateSession(ctx, "active-sess", u.ID, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession active-sess: %v", err)
	}
	if err := st.PruneExpiredSessions(ctx); err != nil {
		t.Fatalf("PruneExpiredSessions: %v", err)
	}
	if _, err := st.GetSessionUser(ctx, "expired-prune"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected expired-prune deleted, got %v", err)
	}
	if _, err := st.GetSessionUser(ctx, "active-sess"); err != nil {
		t.Fatalf("expected active-sess retained, got %v", err)
	}
}

func TestStorePasswordRotationAndSessionRevocation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "pw.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.EnsureBootstrapUser(ctx, "admin", "old-hash"); err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	u, _ := st.GetUserByUsername(ctx, "admin")

	exp := time.Now().UTC().Add(time.Hour)
	for _, tok := range []string{"sess-keep", "sess-drop-1", "sess-drop-2"} {
		if err := st.CreateSession(ctx, tok, u.ID, exp); err != nil {
			t.Fatalf("CreateSession %s: %v", tok, err)
		}
	}

	if err := st.UpdateUserPassword(ctx, "nonexistent", "new-hash", "sess-keep"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown user, got %v", err)
	}

	if err := st.UpdateUserPassword(ctx, u.ID, "new-hash", "sess-keep"); err != nil {
		t.Fatalf("UpdateUserPassword: %v", err)
	}

	got, err := st.GetUserByID(ctx, u.ID)
	if err != nil || got.PasswordHash != "new-hash" {
		t.Fatalf("password hash not updated: %+v err=%v", got, err)
	}
	if _, err := st.GetSessionUser(ctx, "sess-keep"); err != nil {
		t.Fatalf("kept session was unexpectedly revoked: %v", err)
	}
	for _, dropped := range []string{"sess-drop-1", "sess-drop-2"} {
		if _, err := st.GetSessionUser(ctx, dropped); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected %s revoked, got %v", dropped, err)
		}
	}

	if err := st.DeleteUserSessions(ctx, u.ID, ""); err != nil {
		t.Fatalf("DeleteUserSessions: %v", err)
	}
	if _, err := st.GetSessionUser(ctx, "sess-keep"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected all sessions deleted, got %v", err)
	}
}

func TestStoreAlertRulesCRUDAndScanCameraError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "rules.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rules, err := st.ListAlertRules(ctx)
	if err != nil {
		t.Fatalf("ListAlertRules: %v", err)
	}
	if len(rules) != 8 {
		t.Fatalf("expected 8 seeded alert rules, got %d", len(rules))
	}

	overheat, err := st.GetAlertRule(ctx, "pi_overheat")
	if err != nil {
		t.Fatalf("GetAlertRule(pi_overheat): %v", err)
	}
	if !overheat.Enabled || overheat.CooldownSec != 900 || overheat.ThresholdValue == nil || *overheat.ThresholdValue != 72.0 {
		t.Fatalf("unexpected seeded pi_overheat rule: %+v", overheat)
	}

	quota, err := st.GetAlertRule(ctx, "quota_warn")
	if err != nil || quota.CooldownSec != 21600 || quota.ThresholdValue == nil || *quota.ThresholdValue != 90.0 {
		t.Fatalf("unexpected seeded quota_warn rule: %+v err=%v", quota, err)
	}

	newThresh := 78.5
	updated, err := st.UpdateAlertRule(ctx, AlertRule{
		RuleKey:        "pi_overheat",
		Enabled:        false,
		ThresholdValue: &newThresh,
		CooldownSec:    600,
	})
	if err != nil {
		t.Fatalf("UpdateAlertRule: %v", err)
	}
	if updated.Enabled || updated.CooldownSec != 600 || updated.ThresholdValue == nil || *updated.ThresholdValue != 78.5 {
		t.Fatalf("unexpected updated rule: %+v", updated)
	}

	if _, err := st.GetAlertRule(ctx, "missing_rule"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing rule, got %v", err)
	}
	if _, err := st.UpdateAlertRule(ctx, AlertRule{RuleKey: "missing_rule"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing rule, got %v", err)
	}

	// Corrupt profile_json, controls_json, and timelapse_config_json in cameras table must return errors from scanCamera.
	for _, col := range []string{"profile_json", "controls_json", "timelapse_config_json"} {
		cam, err := st.CreateCamera(ctx, "Corrupt "+col, "corrupt-"+strings.TrimSuffix(col, "_json"), "tok-"+col)
		if err != nil {
			t.Fatalf("CreateCamera (%s): %v", col, err)
		}
		if _, err := st.writer.ExecContext(ctx, fmt.Sprintf(`UPDATE cameras SET %s = '{not-json' WHERE id = ?`, col), cam.ID); err != nil {
			t.Fatalf("corrupt %s: %v", col, err)
		}
		if _, err := st.GetCamera(ctx, cam.ID); err == nil {
			t.Fatalf("expected scanCamera to propagate json.Unmarshal error for corrupt %s", col)
		}
	}
}

func TestRestoreZstdOverDirtyWALAndRejectsCorruptFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	origCam, err := st.CreateCamera(ctx, "Original Cam", "orig-cam", "tok-orig")
	if err != nil {
		t.Fatalf("CreateCamera orig: %v", err)
	}

	backupPath := filepath.Join(dir, "snapshot.db.zst")
	if _, err := st.BackupZstd(ctx, backupPath); err != nil {
		t.Fatalf("BackupZstd: %v", err)
	}

	// Mutate the live WAL database so -wal and -shm contain uncheckpointed dirty data.
	if _, err := st.CreateCamera(ctx, "Dirty Cam", "dirty-cam", "tok-dirty"); err != nil {
		t.Fatalf("CreateCamera dirty: %v", err)
	}
	// Verify WAL sidecar exists while DB is dirty, and also create explicit dirty sidecars after closing to simulate crash/uncheckpointed WAL.
	walBytes, _ := os.ReadFile(dbPath + "-wal")
	shmBytes, _ := os.ReadFile(dbPath + "-shm")
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(walBytes) == 0 {
		walBytes = []byte("stale-wal-frames-that-would-corrupt-restored-db")
	}
	if len(shmBytes) == 0 {
		shmBytes = []byte("stale-shm-index")
	}
	if err := os.WriteFile(dbPath+"-wal", walBytes, 0o600); err != nil {
		t.Fatalf("write stale wal: %v", err)
	}
	if err := os.WriteFile(dbPath+"-shm", shmBytes, 0o600); err != nil {
		t.Fatalf("write stale shm: %v", err)
	}

	// 1. Corrupt/non-SQLite files must be rejected without damaging dbPath.
	writeZstdFile := func(name string, content []byte) string {
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		enc, _ := zstd.NewWriter(f)
		_, _ = enc.Write(content)
		_ = enc.Close()
		_ = f.Close()
		return p
	}

	badHeaderBackup := writeZstdFile("not-sqlite.zst", []byte("definitely not a sqlite database file"))
	if err := RestoreZstd(badHeaderBackup, dbPath); err == nil {
		t.Fatal("expected RestoreZstd to reject non-SQLite payload")
	}

	corruptSQLite := append(append([]byte(nil), sqliteFileHeader...), make([]byte, 8192)...)
	for i := len(sqliteFileHeader); i < len(corruptSQLite); i++ {
		corruptSQLite[i] = 0xFF
	}
	corruptPagesBackup := writeZstdFile("corrupt-pages.zst", corruptSQLite)
	if err := RestoreZstd(corruptPagesBackup, dbPath); err == nil {
		t.Fatal("expected RestoreZstd to reject corrupt SQLite pages via integrity_check")
	}

	rawCorruptZst := filepath.Join(dir, "bad-zstd.zst")
	if err := os.WriteFile(rawCorruptZst, []byte("not zstd"), 0o600); err != nil {
		t.Fatalf("write bad zstd: %v", err)
	}
	if err := RestoreZstd(rawCorruptZst, dbPath); err == nil {
		t.Fatal("expected RestoreZstd to reject invalid zstd stream")
	}

	// 2. Valid restore over dirty WAL removes stale -wal/-shm and restores exact snapshot state.
	if err := RestoreZstd(backupPath, dbPath); err != nil {
		t.Fatalf("RestoreZstd over dirty WAL failed: %v", err)
	}
	for _, sidecar := range []string{dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"} {
		if _, err := os.Stat(sidecar); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale sidecar %s to be removed, stat err=%v", sidecar, err)
		}
	}

	restored, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open restored db failed: %v", err)
	}
	defer func() { _ = restored.Close() }()

	if cam, err := restored.GetCamera(ctx, origCam.ID); err != nil || cam.Slug != "orig-cam" {
		t.Fatalf("expected orig-cam present after restore: %+v err=%v", cam, err)
	}
	if _, err := restored.GetCameraBySlug(ctx, "dirty-cam"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected dirty-cam absent after restore, got %v", err)
	}
}

func TestBackupRestoreSecurityPermissionsWALFlaggedAndLimit(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	// Include single quote in directory path to verify parameterized VACUUM INTO ? (no SQL interpolation).
	dir := filepath.Join(t.TempDir(), "user's backup dir")
	dbPath := filepath.Join(dir, "live.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.CreateCamera(ctx, "Perm Cam", "perm-cam", "tok-perm"); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	backupPath := filepath.Join(dir, "out.db.zst")
	if _, err := st.BackupZstd(ctx, backupPath); err != nil {
		t.Fatalf("BackupZstd: %v", err)
	}
	_ = st.Close()

	// Verify backup file permissions are 0600 and no .backup-raw-* temp dir leaked.
	fi, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("backup file mode = %o, want 0600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".backup-raw-") {
			t.Fatalf("leaked raw backup temp dir: %s", e.Name())
		}
	}

	// Verify WAL-flagged SQLite file verifies cleanly under immutable=1 without creating -wal/-shm sidecars.
	walDir := filepath.Join(t.TempDir(), "wal-check")
	if err := os.MkdirAll(walDir, 0o750); err != nil {
		t.Fatalf("mkdir walDir: %v", err)
	}
	walCopy := filepath.Join(walDir, "wal-flagged.sqlite")
	rawBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read live.db: %v", err)
	}
	if len(rawBytes) < 100 {
		t.Fatalf("unexpectedly small db file: %d bytes", len(rawBytes))
	}
	// Explicitly set SQLite header WAL format bytes (offsets 18 and 19 = 2).
	rawBytes[18] = 2
	rawBytes[19] = 2
	if err := os.WriteFile(walCopy, rawBytes, 0o600); err != nil {
		t.Fatalf("write walCopy: %v", err)
	}
	if err := verifySQLiteFile(walCopy); err != nil {
		t.Fatalf("verifySQLiteFile on WAL-flagged snapshot failed: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(walCopy + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("verifySQLiteFile unexpectedly created sidecar %s", suffix)
		}
	}

	// Valid SQLite DB missing schema_migrations must be rejected.
	noSchemaPath := filepath.Join(t.TempDir(), "no-schema.sqlite")
	noSchemaDB, err := sql.Open("sqlite", noSchemaPath)
	if err != nil {
		t.Fatalf("sql.Open noSchema: %v", err)
	}
	if _, err := noSchemaDB.Exec(`CREATE TABLE unrelated (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create unrelated table: %v", err)
	}
	_ = noSchemaDB.Close()
	if err := verifySQLiteFile(noSchemaPath); err == nil {
		t.Fatal("expected verifySQLiteFile to reject DB missing schema_migrations")
	}

	// Oversized decompression rejected before touching live DB or WAL.
	targetDir := t.TempDir()
	targetDB := filepath.Join(targetDir, "target.db")
	_ = os.WriteFile(targetDB, []byte("live-db-bytes"), 0o600)
	_ = os.WriteFile(targetDB+"-wal", []byte("live-wal-bytes"), 0o600)
	if err := restoreZstdWithLimit(backupPath, targetDB, 1024); err == nil {
		t.Fatal("expected oversized decompression to be rejected")
	}
	if got, _ := os.ReadFile(targetDB + "-wal"); string(got) != "live-wal-bytes" {
		t.Fatalf("oversized restore damaged live WAL: %q", string(got))
	}

	// When os.Rename fails (target path is an existing directory), live sibling WAL sidecars must NOT be deleted.
	failDir := t.TempDir()
	blockedTarget := filepath.Join(failDir, "blocked.db")
	if err := os.Mkdir(blockedTarget, 0o750); err != nil {
		t.Fatalf("mkdir blockedTarget: %v", err)
	}
	_ = os.WriteFile(blockedTarget+"-wal", []byte("uncheckpointed-wal"), 0o600)
	_ = os.WriteFile(blockedTarget+"-shm", []byte("uncheckpointed-shm"), 0o600)
	if err := RestoreZstd(backupPath, blockedTarget); err == nil {
		t.Fatal("expected RestoreZstd to fail when target is a directory")
	}
	if got, err := os.ReadFile(blockedTarget + "-wal"); err != nil || string(got) != "uncheckpointed-wal" {
		t.Fatalf("failed rename destroyed live WAL: err=%v got=%q", err, string(got))
	}
	if got, err := os.ReadFile(blockedTarget + "-shm"); err != nil || string(got) != "uncheckpointed-shm" {
		t.Fatalf("failed rename destroyed live SHM: err=%v got=%q", err, string(got))
	}
}

func TestStoreConcurrentRotateUserPassword(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "rotate-pw.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.EnsureBootstrapUser(ctx, "admin", "initial-hash"); err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	u, err := st.GetUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	exp := time.Now().UTC().Add(time.Hour)
	if err := st.CreateSession(ctx, "old-sess-1", u.ID, exp); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.CreateSession(ctx, "old-sess-2", u.ID, exp); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Missing user -> ErrNotFound
	if err := st.RotateUserPassword(ctx, "no-such-user", "initial-hash", "h-new", "s-new", exp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing user, got %v", err)
	}
	// Wrong expected previous hash -> ErrConflict
	if err := st.RotateUserPassword(ctx, u.ID, "wrong-prev", "h-new", "s-new", exp); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for stale prev hash, got %v", err)
	}

	// Race 8 goroutines attempting to rotate from "initial-hash" simultaneously.
	const workers = 8
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var conflicts atomic.Int32
	var winnerIdx atomic.Int32
	winnerIdx.Store(-1)
	errCh := make(chan error, workers)

	startCh := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startCh
			err := st.RotateUserPassword(
				ctx,
				u.ID,
				"initial-hash",
				fmt.Sprintf("new-hash-%d", idx),
				fmt.Sprintf("new-sess-%d", idx),
				exp,
			)
			if err == nil {
				succeeded.Add(1)
				winnerIdx.Store(int32(idx))
				return
			}
			if errors.Is(err, ErrConflict) {
				conflicts.Add(1)
				return
			}
			errCh <- fmt.Errorf("worker %d unexpected err: %w", idx, err)
		}(i)
	}
	close(startCh)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	if succeeded.Load() != 1 || conflicts.Load() != workers-1 {
		t.Fatalf("expected 1 success and %d conflicts, got success=%d conflicts=%d", workers-1, succeeded.Load(), conflicts.Load())
	}

	w := int(winnerIdx.Load())
	updatedUser, err := st.GetUserByID(ctx, u.ID)
	if err != nil || updatedUser.PasswordHash != fmt.Sprintf("new-hash-%d", w) {
		t.Fatalf("user password hash mismatch: got %+v err=%v, want new-hash-%d", updatedUser, err, w)
	}

	// Old sessions must be revoked; only winner's session must exist (no self-lockout, no orphaned sessions).
	for _, oldTok := range []string{"old-sess-1", "old-sess-2"} {
		if _, err := st.GetSessionUser(ctx, oldTok); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected %s revoked, got %v", oldTok, err)
		}
	}
	if _, err := st.GetSessionUser(ctx, fmt.Sprintf("new-sess-%d", w)); err != nil {
		t.Fatalf("expected winner session active, got %v", err)
	}
	var sessCount int
	if err := st.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id = ?`, u.ID).Scan(&sessCount); err != nil || sessCount != 1 {
		t.Fatalf("expected exactly 1 session remaining, got %d (err=%v)", sessCount, err)
	}
}

func TestStoreDeleteCameraCascadesAndReturningMediaKeys(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "cascade.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. DeleteCamera FK cascades: media_items deleted, alert_events.camera_id set NULL, TotalMediaBytes updated.
	cam1, err := st.CreateCamera(ctx, "Cam One", "cam-one", "tok-1")
	if err != nil {
		t.Fatalf("CreateCamera cam1: %v", err)
	}
	cam2, err := st.CreateCamera(ctx, "Cam Two", "cam-two", "tok-2")
	if err != nil {
		t.Fatalf("CreateCamera cam2: %v", err)
	}
	if _, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam1.ID, Kind: "snapshot", Title: "c1-a", ObjectKey: "k-c1-a", ThumbKey: "t-c1-a", ContentType: "image/jpeg", SizeBytes: 400,
	}); err != nil {
		t.Fatalf("CreateMediaItem c1-a: %v", err)
	}
	if _, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam2.ID, Kind: "recording", Title: "c2-a", ObjectKey: "k-c2-a", ThumbKey: "t-c2-a", ContentType: "video/mp4", SizeBytes: 600,
	}); err != nil {
		t.Fatalf("CreateMediaItem c2-a: %v", err)
	}
	ev1, err := st.RecordAlertEvent(ctx, AlertEvent{
		CameraID: cam1.ID, RuleKey: "camera_offline", DedupeKey: "off:cam1", Message: "offline",
	})
	if err != nil {
		t.Fatalf("RecordAlertEvent: %v", err)
	}

	if err := st.DeleteCamera(ctx, cam1.ID); err != nil {
		t.Fatalf("DeleteCamera cam1: %v", err)
	}
	total, err := st.TotalMediaBytes(ctx)
	if err != nil || total != 600 {
		t.Fatalf("TotalMediaBytes after DeleteCamera = %d (err=%v), want 600", total, err)
	}
	events, err := st.ListAlertEvents(ctx, 10)
	if err != nil || len(events) != 1 || events[0].ID != ev1.ID || events[0].CameraID != "" {
		t.Fatalf("expected alert_event camera_id set NULL on camera delete, got %+v err=%v", events, err)
	}

	// 2. DeleteCameraReturningMediaKeys atomically returns keys and deletes camera + media.
	if _, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam2.ID, Kind: "timelapse", Title: "c2-b", ObjectKey: "k-c2-b", ThumbKey: "t-c2-b", ContentType: "video/mp4", SizeBytes: 900,
	}); err != nil {
		t.Fatalf("CreateMediaItem c2-b: %v", err)
	}

	keys, err := st.DeleteCameraReturningMediaKeys(ctx, cam2.ID)
	if err != nil {
		t.Fatalf("DeleteCameraReturningMediaKeys: %v", err)
	}
	if len(keys) != 2 || keys[0].ObjectKey != "k-c2-a" || keys[0].ThumbKey != "t-c2-a" || keys[1].ObjectKey != "k-c2-b" || keys[1].ThumbKey != "t-c2-b" {
		t.Fatalf("unexpected returned media keys: %+v", keys)
	}
	if _, err := st.GetCamera(ctx, cam2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected cam2 deleted, got %v", err)
	}
	if total, err := st.TotalMediaBytes(ctx); err != nil || total != 0 {
		t.Fatalf("TotalMediaBytes after DeleteCameraReturningMediaKeys = %d (err=%v), want 0", total, err)
	}
	if _, err := st.DeleteCameraReturningMediaKeys(ctx, "nonexistent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing camera, got %v", err)
	}
}

func TestStoreMigration003NormalizeTimestamps(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy-ts.db")

	// Manually create a pre-003 database with migrations 001 + 002 applied and variable-width timestamps.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	for _, mig := range []string{"001_init.sql", "002_indexes_and_alert_rules.sql"} {
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + mig)
		if err != nil {
			t.Fatalf("read %s: %v", mig, err)
		}
		if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", mig, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL);
		INSERT INTO schema_migrations(version, applied_at) VALUES
			('001_init.sql', '2026-12-01T00:00:00Z'),
			('002_indexes_and_alert_rules.sql', '2026-12-01T00:00:01.25Z');
		INSERT INTO users(id, username, password_hash, created_at) VALUES
			('u1', 'admin', 'h1', '2026-12-20T01:02:03Z');
		INSERT INTO sessions(token_hash, user_id, expires_at, created_at) VALUES
			('s1', 'u1', '2026-12-21T01:02:03.5Z', '2026-12-20T03:02:03+02:00');
		INSERT INTO cameras(id, slug, name, token_hash, mode, profile_json, controls_json, timelapse_config_json, last_seen_at, created_at) VALUES
			('c1', 'a1-mini', 'A1', 'th1', 'on_demand', '{}', '{}', '{}', '2026-12-20T01:02:03.123456Z', '2026-12-20T01:02:03Z');
		INSERT INTO media_items(id, camera_id, kind, title, object_key, thumb_key, content_type, size_bytes, duration_sec, pinned, meta_json, created_at) VALUES
			('m1', 'c1', 'snapshot', 'exact', 'k1', '', 'image/jpeg', 10, 0, 0, '{}', '2026-12-20T01:02:03Z'),
			('m2', 'c1', 'snapshot', 'frac',  'k2', '', 'image/jpeg', 10, 0, 0, '{}', '2026-12-20T01:02:03.5Z');
		INSERT INTO alert_channels(id, kind, name, config_json, enabled, created_at) VALUES
			('ch1', 'webhook', 'Hook', '{}', 1, '2026-12-20T01:02:03.75Z');
		INSERT INTO alert_events(id, camera_id, rule_key, dedupe_key, message, created_at) VALUES
			('ev1', 'c1', 'pi_overheat', 'd1', 'hot', '2026-12-20T01:02:03Z');
		UPDATE alert_rules SET updated_at = '2026-12-20T01:02:03Z' WHERE rule_key = 'pi_overheat';
	`); err != nil {
		t.Fatalf("seed legacy rows: %v", err)
	}
	_ = rawDB.Close()

	// Re-open with Open(): migration 003 should normalize every timestamp to 30-char fixed-width UTC.
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer func() { _ = st.Close() }()

	checks := []struct {
		query string
		want  string
	}{
		{`SELECT applied_at FROM schema_migrations WHERE version = '001_init.sql'`, "2026-12-01T00:00:00.000000000Z"},
		{`SELECT applied_at FROM schema_migrations WHERE version = '002_indexes_and_alert_rules.sql'`, "2026-12-01T00:00:01.250000000Z"},
		{`SELECT created_at FROM users WHERE id = 'u1'`, "2026-12-20T01:02:03.000000000Z"},
		{`SELECT expires_at FROM sessions WHERE token_hash = 's1'`, "2026-12-21T01:02:03.500000000Z"},
		{`SELECT created_at FROM sessions WHERE token_hash = 's1'`, "2026-12-20T01:02:03.000000000Z"},
		{`SELECT last_seen_at FROM cameras WHERE id = 'c1'`, "2026-12-20T01:02:03.123456000Z"},
		{`SELECT created_at FROM cameras WHERE id = 'c1'`, "2026-12-20T01:02:03.000000000Z"},
		{`SELECT created_at FROM media_items WHERE id = 'm1'`, "2026-12-20T01:02:03.000000000Z"},
		{`SELECT created_at FROM media_items WHERE id = 'm2'`, "2026-12-20T01:02:03.500000000Z"},
		{`SELECT created_at FROM alert_channels WHERE id = 'ch1'`, "2026-12-20T01:02:03.750000000Z"},
		{`SELECT created_at FROM alert_events WHERE id = 'ev1'`, "2026-12-20T01:02:03.000000000Z"},
		{`SELECT updated_at FROM alert_rules WHERE rule_key = 'pi_overheat'`, "2026-12-20T01:02:03.000000000Z"},
	}
	for _, tc := range checks {
		var got string
		if err := st.reader.QueryRowContext(ctx, tc.query).Scan(&got); err != nil {
			t.Fatalf("%s failed: %v", tc.query, err)
		}
		if got != tc.want {
			t.Fatalf("%s = %q, want %q", tc.query, got, tc.want)
		}
	}

	// Verify monotonic ordering of normalized media_items: m1 (exact sec) must precede m2 (.5s).
	oldest, err := st.ListUnpinnedOldest(ctx, 10)
	if err != nil || len(oldest) != 2 || oldest[0].ID != "m1" || oldest[1].ID != "m2" {
		t.Fatalf("expected m1 before m2 after normalization, got %+v err=%v", oldest, err)
	}
}

func TestStoreCRUDFiltersPruneAndNormalizeSlug(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "crud-extra.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// NormalizeSlug cases
	if got := NormalizeSlug("  Bambu A1 Mini (Bed #1)!  "); got != "bambu-a1-mini-bed-1" {
		t.Fatalf("NormalizeSlug = %q, want bambu-a1-mini-bed-1", got)
	}
	if got := NormalizeSlug(strings.Repeat("a", 40)); len(got) != 32 {
		t.Fatalf("NormalizeSlug long len = %d, want 32", len(got))
	}

	// CountUsers
	n, err := st.CountUsers(ctx)
	if err != nil || n != 0 {
		t.Fatalf("CountUsers empty = %d err=%v", n, err)
	}
	_, _ = st.EnsureBootstrapUser(ctx, "admin", "h1")
	n, err = st.CountUsers(ctx)
	if err != nil || n != 1 {
		t.Fatalf("CountUsers after bootstrap = %d err=%v", n, err)
	}

	// ListCameras, UpdateCamera, UpdateCameraTokenHash, TouchCameraLastSeen
	cam1, err := st.CreateCamera(ctx, "Cam A", "cam-a", "hash-a")
	if err != nil {
		t.Fatalf("CreateCamera cam1: %v", err)
	}
	cam2, err := st.CreateCamera(ctx, "Cam B", "cam-b", "hash-b")
	if err != nil {
		t.Fatalf("CreateCamera cam2: %v", err)
	}
	cams, err := st.ListCameras(ctx)
	if err != nil || len(cams) != 2 || cams[0].ID != cam1.ID || cams[1].ID != cam2.ID {
		t.Fatalf("ListCameras = %+v err=%v", cams, err)
	}

	cam1.Name = "Cam A Updated"
	cam1.Mode = protocol.StreamModeAlwaysOn
	cam1.Controls.RotationDeg = 90
	if err := st.UpdateCamera(ctx, cam1); err != nil {
		t.Fatalf("UpdateCamera: %v", err)
	}
	if err := st.UpdateCamera(ctx, Camera{ID: "missing", Name: "Missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing camera, got %v", err)
	}
	if err := st.UpdateCameraTokenHash(ctx, cam1.ID, "hash-a-rotated"); err != nil {
		t.Fatalf("UpdateCameraTokenHash: %v", err)
	}
	if err := st.UpdateCameraTokenHash(ctx, "missing", "h"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing token hash, got %v", err)
	}
	seenAt := time.Date(2026, time.December, 20, 2, 0, 0, 0, time.UTC)
	if err := st.TouchCameraLastSeen(ctx, cam1.ID, seenAt); err != nil {
		t.Fatalf("TouchCameraLastSeen: %v", err)
	}
	gotCam1, err := st.GetCameraByTokenHash(ctx, "hash-a-rotated")
	if err != nil || gotCam1.Name != "Cam A Updated" || gotCam1.Mode != protocol.StreamModeAlwaysOn || gotCam1.LastSeenAt == nil || !gotCam1.LastSeenAt.Equal(seenAt) {
		t.Fatalf("unexpected updated camera: %+v err=%v", gotCam1, err)
	}

	// GetMediaItem, DeleteMediaItem, ListMediaItems filters
	m1, _ := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam1.ID, Kind: "snapshot", Title: "s1", ObjectKey: "o1", ContentType: "image/jpeg", SizeBytes: 100, Pinned: true,
	})
	m2, _ := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam1.ID, Kind: "recording", Title: "r1", ObjectKey: "o2", ContentType: "video/mp4", SizeBytes: 200, Pinned: false,
	})
	gotM1, err := st.GetMediaItem(ctx, m1.ID)
	if err != nil || gotM1.Title != "s1" || !gotM1.Pinned {
		t.Fatalf("GetMediaItem = %+v err=%v", gotM1, err)
	}
	if _, err := st.GetMediaItem(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing media item, got %v", err)
	}
	pinnedOnly, err := st.ListMediaItems(ctx, MediaFilter{CameraID: cam1.ID, PinnedOnly: true})
	if err != nil || len(pinnedOnly) != 1 || pinnedOnly[0].ID != m1.ID {
		t.Fatalf("ListMediaItems(PinnedOnly) = %+v err=%v", pinnedOnly, err)
	}
	recsOnly, err := st.ListMediaItems(ctx, MediaFilter{Kind: "recording", Limit: 1})
	if err != nil || len(recsOnly) != 1 || recsOnly[0].ID != m2.ID {
		t.Fatalf("ListMediaItems(Kind=recording) = %+v err=%v", recsOnly, err)
	}
	if err := st.DeleteMediaItem(ctx, m2.ID); err != nil {
		t.Fatalf("DeleteMediaItem: %v", err)
	}
	if err := st.DeleteMediaItem(ctx, m2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting already-deleted media item, got %v", err)
	}

	// ListAlertChannels, GetAlertChannel, UpdateAlertChannel
	ch, err := st.CreateAlertChannel(ctx, AlertChannel{
		Kind: "telegram", Name: "Bot 1", ConfigJSON: `{"chat_id":"1"}`, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}
	chList, err := st.ListAlertChannels(ctx)
	if err != nil || len(chList) != 1 || chList[0].ID != ch.ID {
		t.Fatalf("ListAlertChannels = %+v err=%v", chList, err)
	}
	ch.Name = "Bot 1 Updated"
	ch.Enabled = false
	ch.ConfigJSON = `{"chat_id":"2"}`
	if err := st.UpdateAlertChannel(ctx, ch); err != nil {
		t.Fatalf("UpdateAlertChannel: %v", err)
	}
	if err := st.UpdateAlertChannel(ctx, AlertChannel{ID: "missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing channel, got %v", err)
	}
	gotCh, err := st.GetAlertChannel(ctx, ch.ID)
	if err != nil || gotCh.Name != "Bot 1 Updated" || gotCh.Enabled || gotCh.ConfigJSON != `{"chat_id":"2"}` {
		t.Fatalf("GetAlertChannel = %+v err=%v", gotCh, err)
	}

	// ListAlertEvents and PruneAlertEvents
	tOld := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
	tMid := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC)
	_, _ = st.RecordAlertEvent(ctx, AlertEvent{CameraID: cam1.ID, RuleKey: "pi_overheat", DedupeKey: "d1", Message: "old", CreatedAt: tOld})
	_, _ = st.RecordAlertEvent(ctx, AlertEvent{CameraID: cam1.ID, RuleKey: "pi_overheat", DedupeKey: "d2", Message: "mid", CreatedAt: tMid})
	_, _ = st.RecordAlertEvent(ctx, AlertEvent{CameraID: cam1.ID, RuleKey: "pi_overheat", DedupeKey: "d3", Message: "new", CreatedAt: tNew})

	allEvs, err := st.ListAlertEvents(ctx, 10)
	if err != nil || len(allEvs) != 3 || allEvs[0].Message != "new" || allEvs[2].Message != "old" {
		t.Fatalf("ListAlertEvents = %+v err=%v", allEvs, err)
	}
	pruned, err := st.PruneAlertEvents(ctx, tMid.Add(time.Second))
	if err != nil || pruned != 2 {
		t.Fatalf("PruneAlertEvents = %d (err=%v), want 2", pruned, err)
	}
	remEvs, err := st.ListAlertEvents(ctx, 10)
	if err != nil || len(remEvs) != 1 || remEvs[0].Message != "new" {
		t.Fatalf("remaining alert events after prune = %+v err=%v", remEvs, err)
	}
}

func TestStoreOpenEnforces0600PermissionsAndRestoreRejectsBrokenFKAndForeignSchema(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. Fresh DB: dbPath, -wal, and -shm must have 0600 permissions after Open().
	freshDir := t.TempDir()
	freshPath := filepath.Join(freshDir, "fresh.db")
	st, err := Open(ctx, freshPath)
	if err != nil {
		t.Fatalf("Open fresh db: %v", err)
	}
	if _, err := st.CreateCamera(ctx, "Perm Check", "perm-check", "tok-perm-check"); err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	for _, p := range []string{freshPath, freshPath + "-wal", freshPath + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("fresh %s mode = %04o, want 0600", filepath.Base(p), perm)
		}
	}
	_ = st.Close()

	// 2. Upgraded install: loosen permissions on dbPath, -wal, -shm to 0644 and verify Open() tightens all to 0600.
	if err := os.Chmod(freshPath, 0o644); err != nil {
		t.Fatalf("chmod db 0644: %v", err)
	}
	if err := os.WriteFile(freshPath+"-wal", nil, 0o644); err != nil {
		t.Fatalf("write loose wal: %v", err)
	}
	if err := os.WriteFile(freshPath+"-shm", nil, 0o644); err != nil {
		t.Fatalf("write loose shm: %v", err)
	}
	_ = os.Chmod(freshPath+"-wal", 0o644)
	_ = os.Chmod(freshPath+"-shm", 0o644)

	stUpgraded, err := Open(ctx, freshPath)
	if err != nil {
		t.Fatalf("Open upgraded db: %v", err)
	}
	defer func() { _ = stUpgraded.Close() }()
	for _, p := range []string{freshPath, freshPath + "-wal", freshPath + "-shm"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat upgraded %s: %v", p, err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("upgraded %s mode = %04o, want 0600", filepath.Base(p), perm)
		}
	}

	compressFile := func(srcSQLite, dstZst string) {
		t.Helper()
		raw, err := os.ReadFile(srcSQLite)
		if err != nil {
			t.Fatalf("read %s: %v", srcSQLite, err)
		}
		f, err := os.Create(dstZst)
		if err != nil {
			t.Fatalf("create %s: %v", dstZst, err)
		}
		enc, err := zstd.NewWriter(f)
		if err != nil {
			_ = f.Close()
			t.Fatalf("zstd.NewWriter: %v", err)
		}
		if _, err := enc.Write(raw); err != nil {
			_ = enc.Close()
			_ = f.Close()
			t.Fatalf("zstd write: %v", err)
		}
		if err := enc.Close(); err != nil {
			_ = f.Close()
			t.Fatalf("zstd close: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("file close: %v", err)
		}
	}

	// 3. RestoreZstd must reject a backup with broken foreign keys.
	fkDir := t.TempDir()
	fkDBPath := filepath.Join(fkDir, "broken-fk.db")
	fkSt, err := Open(ctx, fkDBPath)
	if err != nil {
		t.Fatalf("Open broken-fk db: %v", err)
	}
	_ = fkSt.Close()

	rawFK, err := sql.Open("sqlite", fkDBPath)
	if err != nil {
		t.Fatalf("sql.Open broken-fk: %v", err)
	}
	if _, err := rawFK.ExecContext(ctx, `
		PRAGMA foreign_keys = OFF;
		INSERT INTO media_items(id, camera_id, kind, title, object_key, thumb_key, content_type, size_bytes, duration_sec, pinned, meta_json, created_at)
		VALUES('orphan-1', 'nonexistent-cam', 'snapshot', 'orphan', 'k-orphan', '', 'image/jpeg', 12, 0, 0, '{}', '2026-12-20T00:00:00.000000000Z');
	`); err != nil {
		_ = rawFK.Close()
		t.Fatalf("insert orphan media_item: %v", err)
	}
	_ = rawFK.Close()

	fkBackup := filepath.Join(fkDir, "broken-fk.db.zst")
	compressFile(fkDBPath, fkBackup)
	if err := RestoreZstd(fkBackup, filepath.Join(fkDir, "restore-fk.db")); err == nil {
		t.Fatal("expected RestoreZstd to reject backup with broken foreign keys")
	}

	// 4. RestoreZstd must reject foreign SQLite DBs containing an unrelated schema_migrations table
	// (both missing 001_init.sql and having 001_init.sql without application core tables).
	foreignDir := t.TempDir()
	foreign1Path := filepath.Join(foreignDir, "foreign1.db")
	fDB1, err := sql.Open("sqlite", foreign1Path)
	if err != nil {
		t.Fatalf("sql.Open foreign1: %v", err)
	}
	if _, err := fDB1.ExecContext(ctx, `
		CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL);
		INSERT INTO schema_migrations(version, applied_at) VALUES ('other_app_001.sql', '2026-12-20T00:00:00Z');
	`); err != nil {
		_ = fDB1.Close()
		t.Fatalf("init foreign1: %v", err)
	}
	_ = fDB1.Close()
	foreign1Zst := filepath.Join(foreignDir, "foreign1.db.zst")
	compressFile(foreign1Path, foreign1Zst)
	if err := RestoreZstd(foreign1Zst, filepath.Join(foreignDir, "out1.db")); err == nil {
		t.Fatal("expected RestoreZstd to reject foreign SQLite DB missing 001_init.sql")
	}

	foreign2Path := filepath.Join(foreignDir, "foreign2.db")
	fDB2, err := sql.Open("sqlite", foreign2Path)
	if err != nil {
		t.Fatalf("sql.Open foreign2: %v", err)
	}
	if _, err := fDB2.ExecContext(ctx, `
		CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL);
		INSERT INTO schema_migrations(version, applied_at) VALUES ('001_init.sql', '2026-12-20T00:00:00Z');
		CREATE TABLE users (id TEXT PRIMARY KEY);
	`); err != nil {
		_ = fDB2.Close()
		t.Fatalf("init foreign2: %v", err)
	}
	_ = fDB2.Close()
	foreign2Zst := filepath.Join(foreignDir, "foreign2.db.zst")
	compressFile(foreign2Path, foreign2Zst)
	if err := RestoreZstd(foreign2Zst, filepath.Join(foreignDir, "out2.db")); err == nil {
		t.Fatal("expected RestoreZstd to reject foreign SQLite DB missing core application tables")
	}
}

func TestStoreMutatorGuardsSessionEdgeCasesAndConcurrentBackupAndDelete(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "guards.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.EnsureBootstrapUser(ctx, "admin", "orig-pw-hash"); err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	u, err := st.GetUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	futureExp := time.Now().UTC().Add(time.Hour)
	for _, tok := range []string{"s-1", "s-2", "s-3"} {
		if err := st.CreateSession(ctx, tok, u.ID, futureExp); err != nil {
			t.Fatalf("CreateSession %s: %v", tok, err)
		}
	}

	// Guard: UpdateUserPassword rejects empty newPasswordHash without modifying user or sessions.
	for _, badHash := range []string{"", "   "} {
		if err := st.UpdateUserPassword(ctx, u.ID, badHash, "s-1"); err == nil {
			t.Fatalf("expected UpdateUserPassword(%q) rejected", badHash)
		}
	}
	// Guard: RotateUserPassword rejects empty newPasswordHash, empty newSessionHash, zero or expired newSessionExpiresAt.
	if err := st.RotateUserPassword(ctx, u.ID, "orig-pw-hash", "", "s-new", futureExp); err == nil {
		t.Fatal("expected RotateUserPassword to reject empty newPasswordHash")
	}
	if err := st.RotateUserPassword(ctx, u.ID, "orig-pw-hash", "   ", "s-new", futureExp); err == nil {
		t.Fatal("expected RotateUserPassword to reject whitespace newPasswordHash")
	}
	if err := st.RotateUserPassword(ctx, u.ID, "orig-pw-hash", "new-pw-hash", "", futureExp); err == nil {
		t.Fatal("expected RotateUserPassword to reject empty newSessionHash")
	}
	if err := st.RotateUserPassword(ctx, u.ID, "orig-pw-hash", "new-pw-hash", "s-new", time.Time{}); err == nil {
		t.Fatal("expected RotateUserPassword to reject zero newSessionExpiresAt")
	}
	if err := st.RotateUserPassword(ctx, u.ID, "orig-pw-hash", "new-pw-hash", "s-new", time.Now().UTC().Add(-time.Second)); err == nil {
		t.Fatal("expected RotateUserPassword to reject already-expired newSessionExpiresAt")
	}

	// Verify none of the failed guard calls modified password hash or sessions.
	gotU, err := st.GetUserByID(ctx, u.ID)
	if err != nil || gotU.PasswordHash != "orig-pw-hash" {
		t.Fatalf("password hash unexpectedly modified: %+v err=%v", gotU, err)
	}
	for _, tok := range []string{"s-1", "s-2", "s-3"} {
		if _, err := st.GetSessionUser(ctx, tok); err != nil {
			t.Fatalf("session %s unexpectedly modified/revoked: %v", tok, err)
		}
	}

	// DeleteUserSessions with non-empty exceptTokenHash keeps only that session.
	if err := st.DeleteUserSessions(ctx, u.ID, "s-2"); err != nil {
		t.Fatalf("DeleteUserSessions(except=s-2): %v", err)
	}
	if _, err := st.GetSessionUser(ctx, "s-2"); err != nil {
		t.Fatalf("expected s-2 retained, got %v", err)
	}
	for _, revoked := range []string{"s-1", "s-3"} {
		if _, err := st.GetSessionUser(ctx, revoked); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected %s revoked, got %v", revoked, err)
		}
	}

	// UpdateUserPassword with keepSessionHash == "" revokes all sessions.
	if err := st.CreateSession(ctx, "s-extra", u.ID, futureExp); err != nil {
		t.Fatalf("CreateSession s-extra: %v", err)
	}
	if err := st.UpdateUserPassword(ctx, u.ID, "updated-pw-hash", ""); err != nil {
		t.Fatalf("UpdateUserPassword(keep=''): %v", err)
	}
	for _, revoked := range []string{"s-2", "s-extra"} {
		if _, err := st.GetSessionUser(ctx, revoked); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected %s revoked when keepSessionHash is empty, got %v", revoked, err)
		}
	}

	// GetSessionUser fail-closed eviction on unparseable expires_at.
	if _, err := st.writer.ExecContext(ctx,
		`INSERT INTO sessions(token_hash, user_id, expires_at, created_at) VALUES(?, ?, ?, ?)`,
		"bad-exp-sess", u.ID, "not-a-valid-timestamp", formatTime(time.Now()),
	); err != nil {
		t.Fatalf("insert corrupt expires_at session: %v", err)
	}
	if _, err := st.GetSessionUser(ctx, "bad-exp-sess"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unparseable expires_at, got %v", err)
	}
	var badSessRem int
	if err := st.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, "bad-exp-sess").Scan(&badSessRem); err != nil || badSessRem != 0 {
		t.Fatalf("expected corrupt expires_at session evicted, remaining=%d err=%v", badSessRem, err)
	}

	// Camera mutator guards leave existing camera row untouched.
	if _, err := st.CreateCamera(ctx, "No Token Cam", "no-tok", ""); err == nil {
		t.Fatal("expected CreateCamera to reject empty tokenHash")
	}
	if _, err := st.CreateCamera(ctx, "Space Token Cam", "space-tok", "   "); err == nil {
		t.Fatal("expected CreateCamera to reject whitespace tokenHash")
	}
	cam, err := st.CreateCamera(ctx, "Guard Cam", "guard-cam", "valid-hash")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	if err := st.UpdateCameraTokenHash(ctx, cam.ID, ""); err == nil {
		t.Fatal("expected UpdateCameraTokenHash to reject empty newHash")
	}
	if err := st.UpdateCameraTokenHash(ctx, cam.ID, "  "); err == nil {
		t.Fatal("expected UpdateCameraTokenHash to reject whitespace newHash")
	}
	badCam := cam
	badCam.Name = "   "
	if err := st.UpdateCamera(ctx, badCam); err == nil {
		t.Fatal("expected UpdateCamera to reject empty/whitespace Name")
	}
	gotCam, err := st.GetCamera(ctx, cam.ID)
	if err != nil || gotCam.Name != "Guard Cam" || gotCam.TokenHash != "valid-hash" {
		t.Fatalf("failed camera guards mutated row: %+v err=%v", gotCam, err)
	}

	// BackupZstd concurrent with active WAL writers/readers, overwriting existing backup, and canceled-context cleanup.
	backupDir := filepath.Join(dir, "backups")
	backupPath := filepath.Join(backupDir, "live.db.zst")
	if err := os.MkdirAll(backupDir, 0o750); err != nil {
		t.Fatalf("mkdir backupDir: %v", err)
	}
	if err := os.WriteFile(backupPath, []byte("old-backup-content"), 0o600); err != nil {
		t.Fatalf("seed existing backup: %v", err)
	}

	stopRW := make(chan struct{})
	var rwWG sync.WaitGroup
	rwWG.Add(2)
	go func() {
		defer rwWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopRW:
				return
			default:
				_, _ = st.CreateMediaItem(ctx, MediaItem{
					CameraID:    cam.ID,
					Kind:        "snapshot",
					Title:       fmt.Sprintf("bw-%d", i),
					ObjectKey:   fmt.Sprintf("bw-key-%d", i),
					ContentType: "image/jpeg",
					SizeBytes:   64,
				})
			}
		}
	}()
	go func() {
		defer rwWG.Done()
		for {
			select {
			case <-stopRW:
				return
			default:
				_, _ = st.ListMediaItems(ctx, MediaFilter{CameraID: cam.ID, Limit: 5})
			}
		}
	}()

	size, err := st.BackupZstd(ctx, backupPath)
	close(stopRW)
	rwWG.Wait()
	if err != nil || size == 0 {
		t.Fatalf("concurrent BackupZstd overwrite failed: size=%d err=%v", size, err)
	}
	restoredPath := filepath.Join(dir, "concurrent-restored.db")
	if err := RestoreZstd(backupPath, restoredPath); err != nil {
		t.Fatalf("RestoreZstd of concurrent backup failed: %v", err)
	}

	// Canceled context must fail BackupZstd and leave no temp artifacts behind.
	cancelDir := filepath.Join(dir, "cancel-backup")
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.BackupZstd(canceledCtx, filepath.Join(cancelDir, "canceled.db.zst")); err == nil {
		t.Fatal("expected BackupZstd with canceled context to fail")
	}
	entries, err := os.ReadDir(cancelDir)
	if err != nil {
		t.Fatalf("ReadDir cancelDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("canceled BackupZstd leaked temp files: %v", entries)
	}

	// Race DeleteCameraReturningMediaKeys against concurrent CreateMediaItem calls.
	raceCam, err := st.CreateCamera(ctx, "Race Cam", "race-cam", "tok-race")
	if err != nil {
		t.Fatalf("CreateCamera raceCam: %v", err)
	}
	if _, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: raceCam.ID, Kind: "snapshot", Title: "pre", ObjectKey: "race-pre", ContentType: "image/jpeg", SizeBytes: 10,
	}); err != nil {
		t.Fatalf("CreateMediaItem pre: %v", err)
	}

	var raceWG sync.WaitGroup
	var mu sync.Mutex
	createdKeys := map[string]bool{"race-pre": true}
	startRace := make(chan struct{})
	for w := range 4 {
		raceWG.Add(1)
		go func(worker int) {
			defer raceWG.Done()
			<-startRace
			for i := range 25 {
				key := fmt.Sprintf("race-%d-%d", worker, i)
				_, err := st.CreateMediaItem(ctx, MediaItem{
					CameraID:    raceCam.ID,
					Kind:        "snapshot",
					Title:       key,
					ObjectKey:   key,
					ContentType: "image/jpeg",
					SizeBytes:   16,
				})
				if err == nil {
					mu.Lock()
					createdKeys[key] = true
					mu.Unlock()
				}
			}
		}(w)
	}

	var deletedKeys []MediaObjectKeys
	var delErr error
	raceWG.Add(1)
	go func() {
		defer raceWG.Done()
		<-startRace
		time.Sleep(2 * time.Millisecond)
		deletedKeys, delErr = st.DeleteCameraReturningMediaKeys(ctx, raceCam.ID)
	}()

	close(startRace)
	raceWG.Wait()

	if delErr != nil {
		t.Fatalf("DeleteCameraReturningMediaKeys raced failed: %v", delErr)
	}
	returnedSet := make(map[string]bool, len(deletedKeys))
	for _, k := range deletedKeys {
		returnedSet[k.ObjectKey] = true
	}
	for k := range createdKeys {
		if !returnedSet[k] {
			t.Fatalf("created media key %q was missed by DeleteCameraReturningMediaKeys (returned=%d, created=%d)", k, len(returnedSet), len(createdKeys))
		}
	}
	var leftover int
	if err := st.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_items WHERE camera_id = ?`, raceCam.ID).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("expected 0 leftover media_items after raced camera delete, got %d err=%v", leftover, err)
	}
}
