package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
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

	byTok, err := st.GetCameraByTokenHash(ctx, "camhash1")
	if err != nil || byTok.ID != cam.ID {
		t.Fatalf("GetCameraByTokenHash: %+v err=%v", byTok, err)
	}

	// Media + FIFO ordering respecting pinned items
	m1, err := st.CreateMediaItem(ctx, MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "old pinned", ObjectKey: "k1", ContentType: "image/jpeg", SizeBytes: 1000, Pinned: true,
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

	total, err := st.TotalMediaBytes(ctx)
	if err != nil || total != 3500 {
		t.Fatalf("TotalMediaBytes = %d (err=%v), want 3500", total, err)
	}

	prunable, err := st.ListUnpinnedOldest(ctx, 10)
	if err != nil || len(prunable) != 1 || prunable[0].ID != m2.ID {
		t.Fatalf("ListUnpinnedOldest = %+v (err=%v), want only %s", prunable, err, m2.ID)
	}
	if _, err := st.UpdateMediaItem(ctx, m1.ID, "renamed", false); err != nil {
		t.Fatalf("UpdateMediaItem: %v", err)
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
