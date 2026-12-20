package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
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

	// Corrupt profile_json in cameras table must return an error from scanCamera.
	cam, err := st.CreateCamera(ctx, "Corrupt Test", "corrupt-cam", "tok-corrupt")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	if _, err := st.writer.ExecContext(ctx, `UPDATE cameras SET profile_json = '{not-json' WHERE id = ?`, cam.ID); err != nil {
		t.Fatalf("corrupt profile_json: %v", err)
	}
	if _, err := st.GetCamera(ctx, cam.ID); err == nil {
		t.Fatal("expected scanCamera to propagate json.Unmarshal error")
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
		t.Fatal("expected RestoreZstd to reject corrupt SQLite pages via quick_check")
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
