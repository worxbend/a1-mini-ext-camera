package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func TestBuildObjectAndBackupKeys(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, time.December, 19, 23, 0, 0, 0, time.UTC)
	key, err := BuildObjectKey("prod", "a1-mini", MediaKindTimelapses, ts, "benchy.mp4")
	if err != nil {
		t.Fatalf("BuildObjectKey failed: %v", err)
	}
	if want := "prod/cameras/a1-mini/timelapses/2026/12/benchy.mp4"; key != want {
		t.Fatalf("got %q, want %q", key, want)
	}

	backup := BuildBackupKey("", ts)
	if want := "backups/sqlite/a1cam-2026-12-19.db.zst"; backup != want {
		t.Fatalf("got %q, want %q", backup, want)
	}

	if _, err := BuildObjectKey("", "../escape", MediaKindSnapshots, ts, "a.jpg"); err == nil {
		t.Fatal("expected traversal camera slug to be rejected")
	}
}

func TestLocalStorePutGetRangeDelete(t *testing.T) {
	t.Parallel()

	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStore failed: %v", err)
	}

	ctx := context.Background()
	key := "cameras/a1-mini/snapshots/2026/12/frame.jpg"
	payload := []byte("0123456789abcdef")

	if err := store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "image/jpeg"); err != nil {
		t.Fatalf("Put failed: %v", err)
	}

	meta, err := store.Head(ctx, key)
	if err != nil {
		t.Fatalf("Head failed: %v", err)
	}
	if meta.SizeBytes != int64(len(payload)) {
		t.Fatalf("SizeBytes = %d, want %d", meta.SizeBytes, len(payload))
	}

	stream, err := store.GetRange(ctx, key, &ByteRange{Start: 4, End: 9})
	if err != nil {
		t.Fatalf("GetRange failed: %v", err)
	}
	got, err := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if err != nil {
		t.Fatalf("ReadAll failed: %v", err)
	}
	if string(got) != "456789" || !stream.Partial || stream.TotalSize != 16 {
		t.Fatalf("unexpected range result: got=%q partial=%v total=%d", string(got), stream.Partial, stream.TotalSize)
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := store.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after Delete, got %v", err)
	}
}
