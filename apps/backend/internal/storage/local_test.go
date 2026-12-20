package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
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
	if got := BuildBackupPrefix("prod/"); got != "prod/backups/sqlite/" {
		t.Fatalf("BuildBackupPrefix = %q, want prod/backups/sqlite/", got)
	}
	if got, err := BuildCameraPrefix("prod", "a1-mini"); err != nil || got != "prod/cameras/a1-mini/" {
		t.Fatalf("BuildCameraPrefix = %q err=%v, want prod/cameras/a1-mini/", got, err)
	}
	if got, err := BuildCameraPrefix("", "a1-mini"); err != nil || got != "cameras/a1-mini/" {
		t.Fatalf("BuildCameraPrefix(empty prefix) = %q err=%v, want cameras/a1-mini/", got, err)
	}

	for _, badSlug := range []string{"", "   ", ".", "..", "../escape", "a/b", "/a1-mini", "a1-mini/", `a\b`, `..\escape`} {
		if _, err := BuildObjectKey("", badSlug, MediaKindSnapshots, ts, "a.jpg"); err == nil {
			t.Fatalf("expected BuildObjectKey to reject camera slug %q", badSlug)
		}
		if _, err := BuildCameraPrefix("prod", badSlug); err == nil {
			t.Fatalf("expected BuildCameraPrefix to reject camera slug %q", badSlug)
		}
	}

	for _, badName := range []string{"", "   ", ".", "..", "dir/..", "/", `a\b.jpg`, `..\escape.jpg`, `\`} {
		if _, err := BuildObjectKey("prod", "a1-mini", MediaKindSnapshots, ts, badName); err == nil {
			t.Fatalf("expected BuildObjectKey to reject filename %q", badName)
		}
	}
}

func TestLocalStorePutGetRangeListAndDirectoryRejection(t *testing.T) {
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
	if err := store.Put(ctx, "cameras/a1-mini/snapshots/2026/12/empty.jpg", bytes.NewReader(nil), 0, "image/jpeg"); err != nil {
		t.Fatalf("Put empty failed: %v", err)
	}
	if err := store.Put(ctx, "backups/sqlite/a1cam-2026-12-20.db.zst", bytes.NewReader([]byte("zst")), 3, "application/zstd"); err != nil {
		t.Fatalf("Put backup failed: %v", err)
	}

	meta, err := store.Head(ctx, key)
	if err != nil {
		t.Fatalf("Head failed: %v", err)
	}
	if meta.SizeBytes != int64(len(payload)) {
		t.Fatalf("SizeBytes = %d, want %d", meta.SizeBytes, len(payload))
	}

	// Directory targets must be rejected as ErrNotFound.
	if _, err := store.Head(ctx, "cameras/a1-mini"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected Head on directory to return ErrNotFound, got %v", err)
	}
	if _, err := store.GetRange(ctx, "cameras/a1-mini", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected GetRange on directory to return ErrNotFound, got %v", err)
	}

	// Explicit byte range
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

	// Suffix range within bounds (bytes=-5 -> last 5 bytes)
	stream, err = store.GetRange(ctx, key, &ByteRange{Suffix: 5})
	if err != nil {
		t.Fatalf("GetRange suffix failed: %v", err)
	}
	got, _ = io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(got) != "bcdef" || stream.RangeStart != 11 || stream.RangeEnd != 15 || !stream.Partial {
		t.Fatalf("unexpected suffix result: got=%q stream=%+v", string(got), stream)
	}

	// Suffix range larger than total clamps to [0, total-1]
	stream, err = store.GetRange(ctx, key, &ByteRange{Suffix: 999})
	if err != nil {
		t.Fatalf("GetRange large suffix failed: %v", err)
	}
	got, _ = io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(got) != string(payload) || stream.RangeStart != 0 || stream.RangeEnd != 15 {
		t.Fatalf("unexpected clamped suffix result: got=%q stream=%+v", string(got), stream)
	}

	// Unsatisfiable ranges (empty object, out of bounds, inverted bounds, negative suffix)
	assert416 := func(name, objKey string, br *ByteRange, wantTotal int64) {
		t.Helper()
		_, err := store.GetRange(ctx, objKey, br)
		if !errors.Is(err, ErrRangeNotSatisfiable) {
			t.Fatalf("%s: expected ErrRangeNotSatisfiable, got %v", name, err)
		}
		var rns *RangeNotSatisfiableError
		if !errors.As(err, &rns) {
			t.Fatalf("%s: expected *RangeNotSatisfiableError, got %T (%v)", name, err, err)
		}
		if rns.TotalSize != wantTotal {
			t.Fatalf("%s: TotalSize = %d, want %d", name, rns.TotalSize, wantTotal)
		}
	}
	assert416("empty suffix", "cameras/a1-mini/snapshots/2026/12/empty.jpg", &ByteRange{Suffix: 5}, 0)
	assert416("empty start=0", "cameras/a1-mini/snapshots/2026/12/empty.jpg", &ByteRange{Start: 0, End: 0}, 0)
	assert416("past EOF", key, &ByteRange{Start: 16, End: 20}, 16)
	assert416("inverted range", key, &ByteRange{Start: 10, End: 5}, 16)
	assert416("negative suffix", key, &ByteRange{Suffix: -1}, 16)

	// List with prefix filtering and normalized slash keys
	camPrefix, err := BuildCameraPrefix("", "a1-mini")
	if err != nil {
		t.Fatalf("BuildCameraPrefix failed: %v", err)
	}
	camObjs, err := store.List(ctx, camPrefix)
	if err != nil {
		t.Fatalf("List camera prefix failed: %v", err)
	}
	if len(camObjs) != 2 || camObjs[0].Key != "cameras/a1-mini/snapshots/2026/12/empty.jpg" || camObjs[1].Key != key {
		t.Fatalf("unexpected List(camera): %+v", camObjs)
	}

	missingObjs, err := store.List(ctx, "does/not/exist/")
	if err != nil || len(missingObjs) != 0 {
		t.Fatalf("expected empty List for missing prefix, got %+v err=%v", missingObjs, err)
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := store.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after Delete, got %v", err)
	}
}

func TestLocalStoreRejectsInvalidAndMultiSlashRootKeys(t *testing.T) {
	t.Parallel()

	rootDir := t.TempDir()
	store, err := NewLocalStore(rootDir)
	if err != nil {
		t.Fatalf("NewLocalStore failed: %v", err)
	}

	ctx := context.Background()
	badKeys := []string{"", "/", "//", "///", "../escape", "a/../../escape"}

	for _, key := range badKeys {
		if err := store.Put(ctx, key, bytes.NewReader([]byte("x")), 1, "application/octet-stream"); err == nil {
			t.Fatalf("Put(%q) unexpectedly succeeded", key)
		}
		if _, err := store.Head(ctx, key); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("Head(%q) = %v, want invalid key error", key, err)
		}
		if _, err := store.GetRange(ctx, key, nil); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRange(%q) = %v, want invalid key error", key, err)
		}
		if err := store.Delete(ctx, key); err == nil {
			t.Fatalf("Delete(%q) unexpectedly succeeded", key)
		}
	}

	if st, err := os.Stat(rootDir); err != nil || !st.IsDir() {
		t.Fatalf("storage root damaged after invalid key calls: stat=%v err=%v", st, err)
	}
}
