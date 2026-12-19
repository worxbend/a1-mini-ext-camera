package media

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
)

type fakeTranscoder struct{}

func (f *fakeTranscoder) ExtractRTSPFrame(_ context.Context, _ string) ([]byte, error) {
	return []byte("fake-jpeg-frame"), nil
}

func (f *fakeTranscoder) GenerateThumbnail(_ context.Context, _, outputPath string) error {
	return os.WriteFile(outputPath, []byte("fake-thumb"), 0o640)
}

func (f *fakeTranscoder) AssembleTimelapse(_ context.Context, _, outputPath string, _, _ int) error {
	return os.WriteFile(outputPath, []byte("fake-timelapse-mp4"), 0o640)
}

func (f *fakeTranscoder) ApplyRotationMetadata(_ context.Context, inputPath, outputPath string, _ int) error {
	b, err := os.ReadFile(inputPath)
	if err != nil {
		return err
	}
	return os.WriteFile(outputPath, b, 0o640)
}

func TestStagingRecordingReconcileTimelapseAndQuotaPruning(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	ms, err := storage.NewLocalStore(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	tm := auth.NewTokenManager("internal")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(tm, "localhost:8890", "", time.Second, time.Second, logger)

	stagingDir := filepath.Join(tmp, "staging")
	mgr := NewManager(Options{
		Store:            st,
		MediaStore:       ms,
		Hub:              h,
		Tokens:           tm,
		Transcoder:       &fakeTranscoder{},
		StagingDir:       stagingDir,
		QuotaGB:          1,
		RTSPBaseURL:      "rtsp://mediamtx:8554",
		InternalMTXToken: "internal",
		QuiesceAge:       5 * time.Millisecond,
		Logger:           logger,
	})
	mgr.quotaBytes = 40 // tiny test quota to verify FIFO pruning + pinned preservation

	cam, err := st.CreateCamera(ctx, "A1 Mini", "a1-mini", "hash1")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// 1. Staged MediaMTX fMP4 segment uploaded & deleted from local staging
	segDir := filepath.Join(stagingDir, "recordings", cam.StreamPath())
	if err := os.MkdirAll(segDir, 0o750); err != nil {
		t.Fatalf("mkdir segDir: %v", err)
	}
	segPath := filepath.Join(segDir, "2026-12-20_01-00-00.mp4")
	if err := os.WriteFile(segPath, []byte("01234567890123456789"), 0o640); err != nil {
		t.Fatalf("write staged segment: %v", err)
	}
	time.Sleep(15 * time.Millisecond)

	mgr.ScanStagingRecordings(ctx)

	if _, err := os.Stat(segPath); !os.IsNotExist(err) {
		t.Fatalf("expected staged segment to be deleted after upload, err=%v", err)
	}
	items, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "recording"})
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 uploaded recording, got %d (err=%v)", len(items), err)
	}
	// Pin the recording so FIFO quota pruner preserves it
	if _, err := st.UpdateMediaItem(ctx, items[0].ID, items[0].Title, true); err != nil {
		t.Fatalf("pin recording: %v", err)
	}

	// 2. Hybrid timelapse staging -> assembly -> 2 objects uploaded -> staging deleted
	mgr.startTimelapseJob(cam, "benchy.3mf")
	if err := mgr.stageTimelapseFrame(cam, "", []byte("frame-1")); err != nil {
		t.Fatalf("stage frame 1: %v", err)
	}
	if err := mgr.stageTimelapseFrame(cam, "", []byte("frame-2")); err != nil {
		t.Fatalf("stage frame 2: %v", err)
	}
	mgr.finishTimelapseJob(ctx, cam, "print_finished")

	tlItems, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
	if err != nil || len(tlItems) != 1 || tlItems[0].ThumbKey == "" {
		t.Fatalf("expected 1 timelapse with thumbnail, got %+v (err=%v)", tlItems, err)
	}

	// 3. Add a larger unpinned snapshot pushing total > 40 bytes -> pruner removes unpinned oldest while preserving pinned recording
	if _, err := mgr.saveSnapshotBytes(ctx, cam, make([]byte, 30), "big-snap"); err != nil {
		t.Fatalf("saveSnapshotBytes: %v", err)
	}
	mgr.EnforceQuota(ctx)

	remaining, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID})
	if err != nil {
		t.Fatalf("ListMediaItems: %v", err)
	}
	pinnedKept := false
	for _, it := range remaining {
		if it.ID == items[0].ID {
			pinnedKept = true
		}
	}
	if !pinnedKept {
		t.Fatal("expected pinned recording to survive FIFO quota pruning")
	}

	// 4. Daily SQLite zstd backup uploads cleanly to MediaStore
	if err := mgr.RunDailyBackup(ctx); err != nil {
		t.Fatalf("RunDailyBackup: %v", err)
	}
}
