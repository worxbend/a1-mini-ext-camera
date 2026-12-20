package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type fakeTranscoder struct {
	mu               sync.Mutex
	rtspFrame        []byte
	rtspErr          error
	rtspCalls        atomic.Int32
	assembleErr      error
	rotateErr        error
	rotateWriteDirty bool
	assembleDelay    time.Duration
	assembleStarted  chan struct{}
	assembleDone     atomic.Bool
}

func (f *fakeTranscoder) ExtractRTSPFrame(_ context.Context, _ string) ([]byte, error) {
	f.rtspCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rtspErr != nil {
		return nil, f.rtspErr
	}
	if f.rtspFrame != nil {
		return f.rtspFrame, nil
	}
	return []byte("fake-jpeg-frame"), nil
}

func (f *fakeTranscoder) GenerateThumbnail(_ context.Context, _, outputPath string) error {
	return os.WriteFile(outputPath, []byte("fake-thumb"), 0o640)
}

func (f *fakeTranscoder) AssembleTimelapse(_ context.Context, _, outputPath string, _, _ int) error {
	if f.assembleStarted != nil {
		select {
		case f.assembleStarted <- struct{}{}:
		default:
		}
	}
	if f.assembleDelay > 0 {
		time.Sleep(f.assembleDelay)
	}
	f.mu.Lock()
	err := f.assembleErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.WriteFile(outputPath, []byte("fake-timelapse-mp4"), 0o640); err != nil {
		return err
	}
	f.assembleDone.Store(true)
	return nil
}

func (f *fakeTranscoder) ApplyRotationMetadata(_ context.Context, inputPath, outputPath string, _ int) error {
	f.mu.Lock()
	err := f.rotateErr
	dirty := f.rotateWriteDirty
	f.mu.Unlock()
	if err != nil {
		if dirty {
			_ = os.WriteFile(outputPath, []byte("partial-bad-mp4"), 0o640)
		}
		return err
	}
	b, readErr := os.ReadFile(inputPath)
	if readErr != nil {
		return readErr
	}
	return os.WriteFile(outputPath, b, 0o640)
}

type mockEdgeSender struct {
	mu     sync.Mutex
	onSend func(env protocol.Envelope)
	sent   []protocol.Envelope
}

func (m *mockEdgeSender) Send(env protocol.Envelope) error {
	m.mu.Lock()
	m.sent = append(m.sent, env)
	cb := m.onSend
	m.mu.Unlock()
	if cb != nil {
		cb(env)
	}
	return nil
}

func (m *mockEdgeSender) Close() error { return nil }

func newTestMediaEnv(t *testing.T, tr Transcoder) (*Manager, *store.Store, storage.MediaStore, *hub.Hub, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ms, err := storage.NewLocalStore(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	tm := auth.NewTokenManager("internal-secret-xyz")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(tm, "localhost:8890", "", time.Second, time.Second, logger)
	t.Cleanup(h.Close)

	stagingDir := filepath.Join(tmp, "staging")
	mgr := NewManager(Options{
		Store:            st,
		MediaStore:       ms,
		Hub:              h,
		Tokens:           tm,
		Transcoder:       tr,
		StagingDir:       stagingDir,
		QuotaGB:          1,
		RTSPBaseURL:      "rtsp://mediamtx:8554",
		InternalMTXToken: "internal-secret-xyz",
		QuiesceAge:       5 * time.Millisecond,
		BackupKeepDays:   7,
		Logger:           logger,
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})
	return mgr, st, ms, h, stagingDir
}

func TestFFmpegRedactsRTSPSecretsAndRejectsEmptyOutput(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()

	// Script 1: leaks RTSP credentials and internal token to stderr and exits 1.
	errScript := filepath.Join(tmp, "ffmpeg-err.sh")
	errBody := "#!/bin/sh\necho \"Error opening input rtsp://internal:SUPER_SECRET_TOKEN@mediamtx:8554/cam_a1 with token SUPER_SECRET_TOKEN\" >&2\nexit 1\n"
	if err := os.WriteFile(errScript, []byte(errBody), 0o755); err != nil {
		t.Fatalf("write err script: %v", err)
	}

	ffErr := NewFFmpeg(errScript, "SUPER_SECRET_TOKEN")
	_, err := ffErr.ExtractRTSPFrame(context.Background(), "rtsp://internal:SUPER_SECRET_TOKEN@mediamtx:8554/cam_a1")
	if err == nil {
		t.Fatal("expected error from failing ffmpeg script")
	}
	if strings.Contains(err.Error(), "SUPER_SECRET_TOKEN") {
		t.Fatalf("ffmpeg error leaked RTSP secret: %v", err)
	}
	if !strings.Contains(err.Error(), "rtsp://***@mediamtx:8554/cam_a1") {
		t.Fatalf("expected redacted rtsp URL in error, got: %v", err)
	}

	// Script 2: exits 0 with 0 bytes on stdout -> must be rejected.
	emptyScript := filepath.Join(tmp, "ffmpeg-empty.sh")
	if err := os.WriteFile(emptyScript, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write empty script: %v", err)
	}
	ffEmpty := NewFFmpeg(emptyScript)
	if _, err := ffEmpty.ExtractRTSPFrame(context.Background(), "rtsp://mediamtx:8554/cam_a1"); err == nil {
		t.Fatal("expected 0-byte JPEG output to be rejected")
	}
}

func TestSnapshotHandleFrameResultFastFallbackAndRotationMeta(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{rtspFrame: []byte("rtsp-fallback-jpeg")}
	mgr, st, _, h, _ := newTestMediaEnv(t, tr)
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "A1 Mini", "a1-mini", "hash1")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	cam.Controls.RotationDeg = 90
	if err := st.UpdateCamera(ctx, cam); err != nil {
		t.Fatalf("UpdateCamera: %v", err)
	}

	var mode atomic.Int32 // 0 = busy_streaming, 1 = error
	edge := &mockEdgeSender{
		onSend: func(env protocol.Envelope) {
			if env.Type == protocol.TypeCaptureFrame {
				go func() {
					if mode.Load() == 0 {
						mgr.HandleFrameResult(env.RequestID, protocol.FrameResultPayload{
							Status: protocol.FrameResultBusyStreaming,
							Detail: "rpicam-vid active",
						})
					} else {
						mgr.HandleFrameResult(env.RequestID, protocol.FrameResultPayload{
							Status: protocol.FrameResultError,
							Detail: "csi sensor timeout",
						})
					}
				}()
			}
		},
	}
	h.RegisterEdge(cam, edge)

	// 1. busy_streaming immediately falls back to RTSP without waiting 15s.
	start := time.Now()
	item, err := mgr.CaptureSnapshot(ctx, cam)
	if err != nil {
		t.Fatalf("CaptureSnapshot fallback failed: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("fallback took too long: %s", time.Since(start))
	}
	if tr.rtspCalls.Load() != 1 {
		t.Fatalf("expected 1 RTSP fallback call, got %d", tr.rtspCalls.Load())
	}
	var meta protocol.MediaMeta
	if err := json.Unmarshal([]byte(item.MetaJSON), &meta); err != nil || meta.DisplayRotationDeg != 90 {
		t.Fatalf("expected display_rotation_deg=90 in snapshot meta_json, got %q", item.MetaJSON)
	}

	// 2. error fails fast with detail.
	mode.Store(1)
	start = time.Now()
	_, err = mgr.CaptureSnapshot(ctx, cam)
	if err == nil || !strings.Contains(err.Error(), "csi sensor timeout") {
		t.Fatalf("expected fast error with detail, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("fast error took too long: %s", time.Since(start))
	}
}

func TestStagingRecordingReconcileTimelapseAndQuotaPruning(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{}
	mgr, st, _, _, stagingDir := newTestMediaEnv(t, tr)
	mgr.quotaBytes = 40 // tiny test quota to verify FIFO pruning + pinned preservation
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "A1 Mini", "a1-mini", "hash1")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// 1. Staged MediaMTX fMP4 segment uploaded & deleted from local staging; hidden/temp files skipped.
	segDir := filepath.Join(stagingDir, "recordings", cam.StreamPath())
	if err := os.MkdirAll(segDir, 0o750); err != nil {
		t.Fatalf("mkdir segDir: %v", err)
	}
	segPath := filepath.Join(segDir, "2026-12-20_01-00-00.mp4")
	hiddenPath := filepath.Join(segDir, ".inprogress.mp4")
	if err := os.WriteFile(segPath, []byte("01234567890123456789"), 0o640); err != nil {
		t.Fatalf("write staged segment: %v", err)
	}
	if err := os.WriteFile(hiddenPath, []byte("skip-me"), 0o640); err != nil {
		t.Fatalf("write hidden file: %v", err)
	}
	time.Sleep(15 * time.Millisecond)

	mgr.ScanStagingRecordings(ctx)

	if _, err := os.Stat(segPath); !os.IsNotExist(err) {
		t.Fatalf("expected staged segment to be deleted after upload, err=%v", err)
	}
	if _, err := os.Stat(hiddenPath); err != nil {
		t.Fatalf("expected hidden file to be skipped, err=%v", err)
	}
	items, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "recording"})
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 uploaded recording, got %d (err=%v)", len(items), err)
	}
	// Pin the recording so FIFO quota pruner preserves it.
	if _, err := st.UpdateMediaItem(ctx, items[0].ID, items[0].Title, true); err != nil {
		t.Fatalf("pin recording: %v", err)
	}

	// 2. Hybrid timelapse staging -> assembly -> 2 objects uploaded -> staging deleted.
	if _, err := mgr.startTimelapseJob(cam, "benchy.3mf", "layer", 30, 24, false, false); err != nil {
		t.Fatalf("startTimelapseJob: %v", err)
	}
	if err := mgr.stageTimelapseFrame(cam, "", 1, []byte("frame-1")); err != nil {
		t.Fatalf("stage frame 1: %v", err)
	}
	if err := mgr.stageTimelapseFrame(cam, "", 2, []byte("frame-2")); err != nil {
		t.Fatalf("stage frame 2: %v", err)
	}
	if _, err := mgr.finishTimelapseJob(ctx, cam, "print_finished"); err != nil {
		t.Fatalf("finishTimelapseJob: %v", err)
	}

	tlItems, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
	if err != nil || len(tlItems) != 1 || tlItems[0].ThumbKey == "" {
		t.Fatalf("expected 1 timelapse with thumbnail, got %+v (err=%v)", tlItems, err)
	}

	// 3. Add a larger unpinned snapshot pushing total > 40 bytes -> pruner removes unpinned oldest while preserving pinned recording.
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
}

func TestIntervalManualTimelapseAndOrphanReconciliation(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{rtspFrame: []byte("interval-frame")}
	mgr, st, _, h, stagingDir := newTestMediaEnv(t, tr)
	mgr.intervalTickUnit = 5 * time.Millisecond // 5s clamped -> 25ms tick in tests
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "A1 Mini", "a1-mini", "hash1")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// Register live streaming edge so interval ticks extract via RTSP (Single-CSI-Owner).
	sessID := h.RegisterEdge(cam, &mockEdgeSender{})
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	status, err := mgr.StartManualTimelapse(ctx, cam, protocol.StartTimelapseRequest{
		Title:       "Manual Benchy",
		TriggerMode: "interval",
		IntervalSec: 5,
		OutputFPS:   24,
	})
	if err != nil || !status.Active || !status.Manual {
		t.Fatalf("StartManualTimelapse: status=%+v err=%v", status, err)
	}

	// Wait for at least 2 interval frames to be captured.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cur := mgr.ActiveTimelapse(cam.ID); cur != nil && cur.FrameCount >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cur := mgr.ActiveTimelapse(cam.ID)
	if cur == nil || cur.FrameCount < 2 {
		t.Fatalf("expected >=2 interval frames, got %+v", cur)
	}

	// Finish manual timelapse -> produces durable MediaItem and clears ActiveTimelapse.
	item, err := mgr.FinishManualTimelapse(ctx, cam, false)
	if err != nil || item == nil || item.Kind != "timelapse" {
		t.Fatalf("FinishManualTimelapse: item=%+v err=%v", item, err)
	}
	if mgr.ActiveTimelapse(cam.ID) != nil {
		t.Fatal("expected ActiveTimelapse=nil after finish")
	}

	// Stopping when no active timelapse returns ErrNoActiveTimelapse.
	if _, err := mgr.FinishManualTimelapse(ctx, cam, false); !errors.Is(err, ErrNoActiveTimelapse) {
		t.Fatalf("expected ErrNoActiveTimelapse, got %v", err)
	}

	// Crash reconciliation: simulate an orphaned timelapse directory left on disk.
	orphanDir := filepath.Join(stagingDir, "timelapses", "orphan-job-1")
	if err := os.MkdirAll(orphanDir, 0o750); err != nil {
		t.Fatalf("mkdir orphanDir: %v", err)
	}
	meta := timelapseMeta{
		JobID:       "orphan-job-1",
		CameraID:    cam.ID,
		CameraSlug:  cam.Slug,
		Title:       "Crashed Print",
		TriggerMode: "layer",
		IntervalSec: 30,
		OutputFPS:   24,
		StartedAt:   time.Now().UTC().Add(-time.Hour),
	}
	_ = writeJSONAtomic(filepath.Join(orphanDir, "meta.json"), meta)
	_ = os.WriteFile(filepath.Join(orphanDir, "frame_000001.jpg"), []byte("f1"), 0o640)
	_ = os.WriteFile(filepath.Join(orphanDir, "frame_000002.jpg"), []byte("f2"), 0o640)

	// First fail assembly -> directory must be preserved!
	tr.mu.Lock()
	tr.assembleErr = errors.New("transient ffmpeg failure")
	tr.mu.Unlock()
	mgr.ReconcileOrphanedTimelapses(ctx)
	if _, err := os.Stat(orphanDir); err != nil {
		t.Fatalf("expected orphan dir preserved after failed assembly, err=%v", err)
	}

	// Now allow assembly -> directory reconciled into durable timelapse and deleted!
	tr.mu.Lock()
	tr.assembleErr = nil
	tr.mu.Unlock()
	mgr.ReconcileOrphanedTimelapses(ctx)
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("expected orphan dir removed after successful reconciliation, err=%v", err)
	}
	tlItems, _ := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
	if len(tlItems) != 2 {
		t.Fatalf("expected 2 timelapses (manual + recovered), got %d", len(tlItems))
	}
}

func TestRotationTempFailureCleanupAndDeleteCameraMedia(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{
		rotateErr:        errors.New("ffmpeg rotate failed"),
		rotateWriteDirty: true,
	}
	mgr, st, ms, _, stagingDir := newTestMediaEnv(t, tr)
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "Rotated Cam", "rot-cam", "hash-rot")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	cam.Controls.RotationDeg = 90
	_ = st.UpdateCamera(ctx, cam)

	segDir := filepath.Join(stagingDir, "recordings", cam.StreamPath())
	_ = os.MkdirAll(segDir, 0o750)
	segPath := filepath.Join(segDir, "clip.mp4")
	_ = os.WriteFile(segPath, []byte("mp4-bytes-here"), 0o640)
	time.Sleep(15 * time.Millisecond)

	mgr.ScanStagingRecordings(ctx)

	// Verify tmp/ has no leftover .rot.mp4 files after rotation failure.
	tmpEntries, _ := os.ReadDir(filepath.Join(stagingDir, "tmp"))
	if len(tmpEntries) != 0 {
		t.Fatalf("expected staging/tmp to be clean after failed rotation, got %d files", len(tmpEntries))
	}

	// Start a timelapse and add an unindexed object under the camera prefix.
	_, _ = mgr.startTimelapseJob(cam, "Active Job", "layer", 30, 24, false, false)
	unindexedKey := "cameras/rot-cam/snapshots/2026/12/stray.jpg"
	if err := ms.Put(ctx, unindexedKey, bytes.NewReader([]byte("stray")), 5, "image/jpeg"); err != nil {
		t.Fatalf("put stray object: %v", err)
	}

	// DeleteCameraMedia must abort timelapse, remove staging dir, tracked objects, and unindexed prefix objects.
	if err := mgr.DeleteCameraMedia(ctx, cam); err != nil {
		t.Fatalf("DeleteCameraMedia: %v", err)
	}
	if mgr.ActiveTimelapse(cam.ID) != nil {
		t.Fatal("expected active timelapse aborted")
	}
	if _, err := os.Stat(segDir); !os.IsNotExist(err) {
		t.Fatalf("expected recordings staging dir removed, err=%v", err)
	}
	camPrefix, err := storage.BuildCameraPrefix("", cam.Slug)
	if err != nil {
		t.Fatalf("BuildCameraPrefix: %v", err)
	}
	remainingObjs, err := ms.List(ctx, camPrefix)
	if err != nil || len(remainingObjs) != 0 {
		t.Fatalf("expected 0 remaining objects under camera prefix, got %+v (err=%v)", remainingObjs, err)
	}
}

func TestBackupKeepDaysPruningAndShutdownDrain(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{
		assembleDelay:   60 * time.Millisecond,
		assembleStarted: make(chan struct{}, 1),
	}
	mgr, st, ms, _, _ := newTestMediaEnv(t, tr)
	mgr.backupKeepDays = 7
	ctx := context.Background()

	// Seed two old backups (30 days old and 10 days old) and one recent backup (2 days old).
	now := time.Now().UTC()
	oldKey1 := storage.BuildBackupKey("", now.Add(-30*24*time.Hour))
	oldKey2 := storage.BuildBackupKey("", now.Add(-10*24*time.Hour))
	recentKey := storage.BuildBackupKey("", now.Add(-2*24*time.Hour))
	for _, k := range []string{oldKey1, oldKey2, recentKey} {
		if err := ms.Put(ctx, k, bytes.NewReader([]byte("zst")), 3, "application/zstd"); err != nil {
			t.Fatalf("seed backup %s: %v", k, err)
		}
	}

	if err := mgr.RunDailyBackup(ctx); err != nil {
		t.Fatalf("RunDailyBackup: %v", err)
	}

	objs, err := ms.List(ctx, storage.BuildBackupPrefix(""))
	if err != nil {
		t.Fatalf("List backups: %v", err)
	}
	keys := make(map[string]bool)
	for _, o := range objs {
		keys[o.Key] = true
	}
	if keys[oldKey1] || keys[oldKey2] {
		t.Fatalf("expected expired backups pruned, remaining=%v", keys)
	}
	todayKey := storage.BuildBackupKey("", now)
	if !keys[todayKey] || !keys[recentKey] {
		t.Fatalf("expected recent + today backups retained, remaining=%v", keys)
	}

	// Verify Shutdown drains an in-flight timelapse assembly cleanly.
	cam, err := st.CreateCamera(ctx, "Drain Cam", "drain-cam", "hash-drain")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	_, _ = mgr.startTimelapseJob(cam, "Drain Print", "layer", 30, 24, false, false)
	_ = mgr.stageTimelapseFrame(cam, "", 1, []byte("f1"))
	_ = mgr.stageTimelapseFrame(cam, "", 2, []byte("f2"))

	go func() {
		_, _ = mgr.finishTimelapseJob(ctx, cam, "print_finished")
	}()
	select {
	case <-tr.assembleStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for timelapse assembly to start")
	}

	shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := mgr.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if !tr.assembleDone.Load() {
		t.Fatal("expected Shutdown to wait for in-flight timelapse assembly to finish")
	}
}

func TestFFmpegDisplayRotationFlagsAndValidation(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "args.txt")
	captureScript := filepath.Join(tmp, "fake-ffmpeg.sh")
	scriptBody := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + argsFile + "\"\n"
	if err := os.WriteFile(captureScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write fake-ffmpeg: %v", err)
	}
	ff := NewFFmpeg(captureScript)

	readArgs := func() []string {
		t.Helper()
		b, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("read args: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		return lines
	}
	indexOf := func(slice []string, target string) int {
		for i, v := range slice {
			if v == target {
				return i
			}
		}
		return -1
	}

	// 1. ApplyRotationMetadata: 90 CW -> -display_rotation:v:0 -90 BEFORE -i.
	if err := ff.ApplyRotationMetadata(context.Background(), "/in.mp4", "/out.mp4", 90); err != nil {
		t.Fatalf("ApplyRotationMetadata 90: %v", err)
	}
	args := readArgs()
	rotIdx := indexOf(args, "-display_rotation:v:0")
	inIdx := indexOf(args, "-i")
	if rotIdx < 0 || inIdx < 0 || rotIdx >= inIdx || args[rotIdx+1] != "-90" {
		t.Fatalf("expected -display_rotation:v:0 -90 before -i, got %v", args)
	}
	if indexOf(args, "-metadata:s:v:0") != -1 {
		t.Fatalf("deprecated -metadata:s:v:0 must not be used: %v", args)
	}

	// 2. ApplyRotationMetadata: 270 CW -> -display_rotation:v:0 90 BEFORE -i.
	if err := ff.ApplyRotationMetadata(context.Background(), "/in.mp4", "/out.mp4", 270); err != nil {
		t.Fatalf("ApplyRotationMetadata 270: %v", err)
	}
	args = readArgs()
	rotIdx = indexOf(args, "-display_rotation:v:0")
	inIdx = indexOf(args, "-i")
	if rotIdx < 0 || rotIdx >= inIdx || args[rotIdx+1] != "90" {
		t.Fatalf("expected -display_rotation:v:0 90 before -i, got %v", args)
	}

	// 3. Invalid rotation rejected.
	for _, bad := range []int{0, 45, 180, -90} {
		if err := ff.ApplyRotationMetadata(context.Background(), "/in.mp4", "/out.mp4", bad); err == nil {
			t.Fatalf("expected ApplyRotationMetadata(%d) to fail", bad)
		}
	}

	// 4. AssembleTimelapse: -noautorotate -display_rotation:v:0 -90 BEFORE -i.
	if err := ff.AssembleTimelapse(context.Background(), tmp, filepath.Join(tmp, "out.mp4"), 24, 90); err != nil {
		t.Fatalf("AssembleTimelapse 90: %v", err)
	}
	args = readArgs()
	noAutoIdx := indexOf(args, "-noautorotate")
	rotIdx = indexOf(args, "-display_rotation:v:0")
	inIdx = indexOf(args, "-i")
	if noAutoIdx < 0 || rotIdx < 0 || inIdx < 0 || noAutoIdx >= inIdx || rotIdx >= inIdx || args[rotIdx+1] != "-90" {
		t.Fatalf("expected -noautorotate -display_rotation:v:0 -90 before -i, got %v", args)
	}
	if err := ff.AssembleTimelapse(context.Background(), tmp, filepath.Join(tmp, "out.mp4"), 24, 180); err == nil {
		t.Fatal("expected AssembleTimelapse with invalid display rotation 180 to fail")
	}

	// 5. Optional real ffmpeg/ffprobe verification of MP4 Display Matrix if installed.
	if ffmpegPath, err := exec.LookPath("ffmpeg"); err == nil {
		if ffprobePath, err := exec.LookPath("ffprobe"); err == nil {
			framesDir := filepath.Join(tmp, "real_frames")
			_ = os.MkdirAll(framesDir, 0o750)
			for i := 1; i <= 2; i++ {
				framePath := filepath.Join(framesDir, "frame_00000"+string(rune('0'+i))+".jpg")
				gen := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-y",
					"-f", "lavfi", "-i", "color=c=blue:s=64x48:d=0.1", "-frames:v", "1", framePath)
				if out, gErr := gen.CombinedOutput(); gErr != nil {
					t.Skipf("ffmpeg lavfi color unavailable: %v (%s)", gErr, string(out))
				}
			}
			realFF := NewFFmpeg(ffmpegPath)
			outMP4 := filepath.Join(tmp, "rotated.mp4")
			if err := realFF.AssembleTimelapse(context.Background(), framesDir, outMP4, 24, 90); err != nil {
				t.Fatalf("real AssembleTimelapse: %v", err)
			}
			probe := exec.Command(ffprobePath, "-v", "error", "-select_streams", "v:0",
				"-show_entries", "stream_side_data=rotation", "-of", "default=noprint_wrappers=1:nokey=1", outMP4)
			out, pErr := probe.Output()
			if pErr == nil && strings.TrimSpace(string(out)) != "" {
				if strings.TrimSpace(string(out)) != "-90" {
					t.Fatalf("ffprobe display matrix rotation=%q, want -90", strings.TrimSpace(string(out)))
				}
			}
		}
	}
}

type posterTrackingTranscoder struct {
	fakeTranscoder
	mu         sync.Mutex
	thumbIn    string
	thumbErr   error
	thumbBytes []byte
}

func (p *posterTrackingTranscoder) GenerateThumbnail(_ context.Context, inputPath, outputPath string) error {
	p.mu.Lock()
	p.thumbIn = inputPath
	err := p.thumbErr
	tb := p.thumbBytes
	p.mu.Unlock()
	if err != nil {
		return err
	}
	if tb == nil {
		tb = []byte("upright-mp4-poster")
	}
	return os.WriteFile(outputPath, tb, 0o640)
}

func TestTimelapsePosterGenerationPausePreservationManualImmunityAndConflict(t *testing.T) {
	t.Parallel()

	tr := &posterTrackingTranscoder{}
	mgr, st, ms, h, stagingDir := newTestMediaEnv(t, tr)
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "A1 Mini", "a1-mini", "hash-tl")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	sessID := h.RegisterEdge(cam, &mockEdgeSender{})
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	// 1. Start manual timelapse with trigger_mode="layer" while automatic TimelapseConfig.Enabled=false.
	cam.TimelapseConfig.Enabled = false
	cam.TimelapseConfig.IntervalSec = 45
	_ = st.UpdateCamera(ctx, cam)

	status, err := mgr.StartManualTimelapse(ctx, cam, protocol.StartTimelapseRequest{
		Title:       "Manual Layer Job",
		TriggerMode: "layer",
		IntervalSec: 15,
		OutputFPS:   24,
	})
	if err != nil {
		t.Fatalf("StartManualTimelapse: %v", err)
	}
	if status.IntervalSec != 15 {
		t.Fatalf("expected IntervalSec=15 in TimelapseStatus, got %d", status.IntervalSec)
	}

	// Second StartManualTimelapse must return ErrTimelapseAlreadyActive without deleting frames.
	if _, err := mgr.StartManualTimelapse(ctx, cam, protocol.StartTimelapseRequest{Title: "Conflict"}); !errors.Is(err, ErrTimelapseAlreadyActive) {
		t.Fatalf("expected ErrTimelapseAlreadyActive, got %v", err)
	}

	// PrintStarted must preserve the manual job.
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.PrintStarted,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "other.3mf"},
	})
	if cur := mgr.ActiveTimelapse(cam.ID); cur == nil || !cur.Manual || cur.JobID != status.JobID {
		t.Fatalf("PrintStarted clobbered manual job: %+v", cur)
	}

	// LayerAdvanced must capture frames for manual layer job even when TimelapseConfig.Enabled == false!
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", LayerNum: 1},
	})
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", LayerNum: 2},
	})
	if cur := mgr.ActiveTimelapse(cam.ID); cur == nil || cur.FrameCount != 2 {
		t.Fatalf("expected 2 frames captured for manual layer job, got %+v", cur)
	}

	// PrintFinished and PrintFailed must ignore manual jobs.
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{Kind: hub.PrintFinished, Camera: cam})
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{Kind: hub.PrintFailed, Camera: cam})
	if cur := mgr.ActiveTimelapse(cam.ID); cur == nil || cur.JobID != status.JobID {
		t.Fatalf("manual job must remain active across PrintFinished/PrintFailed: %+v", cur)
	}

	// Finish manual job -> poster must be generated from outMP4 and temp file cleaned up.
	item, err := mgr.FinishManualTimelapse(ctx, cam, false)
	if err != nil || item == nil || item.ThumbKey == "" {
		t.Fatalf("FinishManualTimelapse: item=%+v err=%v", item, err)
	}
	tr.mu.Lock()
	thumbIn := tr.thumbIn
	tr.mu.Unlock()
	if !strings.HasSuffix(thumbIn, ".mp4") {
		t.Fatalf("expected GenerateThumbnail called on outMP4, got %q", thumbIn)
	}
	stream, err := ms.GetRange(ctx, item.ThumbKey, nil)
	if err != nil {
		t.Fatalf("GetRange thumb: %v", err)
	}
	thumbData, _ := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if string(thumbData) != "upright-mp4-poster" {
		t.Fatalf("thumb bytes=%q, want upright-mp4-poster", string(thumbData))
	}
	tmpEntries, _ := os.ReadDir(filepath.Join(stagingDir, "tmp"))
	if len(tmpEntries) != 0 {
		t.Fatalf("expected staging/tmp empty after poster cleanup, got %d files", len(tmpEntries))
	}

	// 2. Automatic job: PAUSE -> RUNNING and same-subtask PrintStarted must preserve active job & frames.
	cam.TimelapseConfig.Enabled = true
	cam.TimelapseConfig.TriggerMode = "layer"
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.PrintStarted,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "benchy.3mf"},
	})
	autoJob := mgr.ActiveTimelapse(cam.ID)
	if autoJob == nil || autoJob.Manual {
		t.Fatalf("expected active automatic job, got %+v", autoJob)
	}
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "benchy.3mf", LayerNum: 1},
	})
	// Simulate PAUSE -> RUNNING PrintStarted event.
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.PrintStarted,
		Camera: cam,
		Prev:   protocol.PrinterState{GCodeState: "PAUSE"},
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "benchy.3mf"},
	})
	if cur := mgr.ActiveTimelapse(cam.ID); cur == nil || cur.JobID != autoJob.JobID || cur.FrameCount != 1 {
		t.Fatalf("PAUSE->RUNNING clobbered active job: %+v", cur)
	}
}

func TestAsyncPrintFinishedDedupAndRollbackSurvivesCancelledCtx(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{
		assembleDelay:   120 * time.Millisecond,
		assembleStarted: make(chan struct{}, 2),
	}
	mgr, st, ms, h, stagingDir := newTestMediaEnv(t, tr)
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "Async Cam", "async-cam", "hash-async")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	sessID := h.RegisterEdge(cam, &mockEdgeSender{})
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	cam.TimelapseConfig.Enabled = true
	cam.TimelapseConfig.TriggerMode = "layer"
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.PrintStarted,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "fast-finish.3mf"},
	})
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", LayerNum: 1},
	})
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", LayerNum: 2},
	})

	// 1. PrintFinished returns immediately and detaches active job synchronously.
	start := time.Now()
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.PrintFinished,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "FINISH", SubtaskName: "fast-finish.3mf"},
	})
	if elapsed := time.Since(start); elapsed >= 80*time.Millisecond {
		t.Fatalf("HandlePrintEvent(PrintFinished) blocked for %s", elapsed)
	}
	if mgr.ActiveTimelapse(cam.ID) != nil {
		t.Fatal("expected active timelapse detached synchronously on PrintFinished")
	}

	// Wait for async assembly to start, then concurrently invoke ReconcileOrphanedTimelapses.
	select {
	case <-tr.assembleStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async assembly to start")
	}
	mgr.ReconcileOrphanedTimelapses(ctx)

	// Wait for async assembly to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
		if len(items) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	items, _ := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
	if len(items) != 1 {
		t.Fatalf("expected exactly 1 timelapse (no duplicate from ReconcileOrphanedTimelapses), got %d", len(items))
	}

	// 2. Rollback cleanup survives canceled caller ctx (object is deleted from MediaStore even when DB fails on canceled ctx).
	cancelCtx, cancel := context.WithCancel(ctx)
	// Wrap ms to cancel ctx right after Put succeeds, causing store.CreateMediaItem(cancelCtx, ...) to fail!
	cancelOnPutMS := &hookMediaStore{
		MediaStore: ms,
		afterPut: func() {
			cancel()
		},
	}
	mgr.mediaStore = cancelOnPutMS
	if _, err := mgr.saveSnapshotBytes(cancelCtx, cam, []byte("snap-bytes"), "Cancel Test"); err == nil {
		t.Fatal("expected saveSnapshotBytes to fail when ctx canceled before DB insert")
	}
	if cancelOnPutMS.deleteCalls.Load() != 1 {
		t.Fatalf("expected rollback Delete to run despite canceled caller ctx, deleteCalls=%d", cancelOnPutMS.deleteCalls.Load())
	}
	camPrefix, _ := storage.BuildCameraPrefix("", cam.Slug)
	objs, _ := ms.List(ctx, camPrefix)
	for _, o := range objs {
		if strings.Contains(o.Key, "/snapshots/") {
			t.Fatalf("leaked untracked snapshot object %q after rollback", o.Key)
		}
	}

	// 3. Startup tmp sweep cleans leftover crash files.
	tmpDir := filepath.Join(stagingDir, "tmp")
	_ = os.MkdirAll(tmpDir, 0o750)
	staleFile := filepath.Join(tmpDir, "rot-crashed.mp4")
	_ = os.WriteFile(staleFile, []byte("leftover"), 0o640)
	mgr.SweepStagingTmp()
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale tmp file swept, err=%v", err)
	}
}

type hookMediaStore struct {
	storage.MediaStore
	afterPut    func()
	deleteCalls atomic.Int32
}

func (h *hookMediaStore) Put(ctx context.Context, key string, r io.Reader, size int64, ct string) error {
	err := h.MediaStore.Put(ctx, key, r, size, ct)
	if err == nil && h.afterPut != nil {
		h.afterPut()
	}
	return err
}

func (h *hookMediaStore) Delete(ctx context.Context, key string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	h.deleteCalls.Add(1)
	return h.MediaStore.Delete(ctx, key)
}

type blockingPutMediaStore struct {
	storage.MediaStore
	putStarted chan struct{}
	allowPut   chan struct{}
}

func (b *blockingPutMediaStore) Put(ctx context.Context, key string, r io.Reader, size int64, ct string) error {
	select {
	case b.putStarted <- struct{}{}:
	default:
	}
	select {
	case <-b.allowPut:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.MediaStore.Put(ctx, key, r, size, ct)
}

func TestRunStagingWatcherInFlightUploadDrainOnShutdown(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{}
	mgr, st, ms, _, stagingDir := newTestMediaEnv(t, tr)
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "Watcher Drain", "watcher-drain", "hash-wd")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	bp := &blockingPutMediaStore{
		MediaStore: ms,
		putStarted: make(chan struct{}, 1),
		allowPut:   make(chan struct{}),
	}
	mgr.mediaStore = bp

	segDir := filepath.Join(stagingDir, "recordings", cam.StreamPath())
	if err := os.MkdirAll(segDir, 0o750); err != nil {
		t.Fatalf("mkdir segDir: %v", err)
	}
	segPath := filepath.Join(segDir, "seg-drain.mp4")
	if err := os.WriteFile(segPath, []byte("recording-data"), 0o640); err != nil {
		t.Fatalf("write seg: %v", err)
	}
	time.Sleep(15 * time.Millisecond)

	loopCtx, cancelLoop := context.WithCancel(ctx)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		mgr.RunStagingWatcher(loopCtx)
	}()

	select {
	case <-bp.putStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for staged upload to start")
	}

	// Cancel loop scheduling context FIRST, just like main.go shutdown.
	// The in-flight upload on mgr.workCtx must NOT be aborted!
	cancelLoop()

	shutDone := make(chan error, 1)
	go func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		shutDone <- mgr.Shutdown(shutCtx)
	}()

	// Give Shutdown a moment to begin waiting, then let the upload finish.
	time.Sleep(30 * time.Millisecond)
	close(bp.allowPut)

	if err := <-shutDone; err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	<-watcherDone

	items, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "recording"})
	if err != nil || len(items) != 1 {
		t.Fatalf("expected in-flight upload to complete cleanly during Shutdown drain, got %d items (err=%v)", len(items), err)
	}
	if _, err := os.Stat(segPath); !os.IsNotExist(err) {
		t.Fatalf("expected staged segment deleted after drained upload, err=%v", err)
	}
}

type blockingContextTranscoder struct {
	fakeTranscoder
	started  chan struct{}
	canceled chan struct{}
}

func (b *blockingContextTranscoder) AssembleTimelapse(ctx context.Context, _, outputPath string, _, _ int) error {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	select {
	case b.canceled <- struct{}{}:
	default:
	}
	return ctx.Err()
}

func TestTimelapseOwnershipRacesShutdownCancelAndManualProtection(t *testing.T) {
	t.Parallel()

	// 1. Concurrent ReconcileOrphanedTimelapses vs start/abort + concurrent manual-vs-PrintStarted protection.
	tr := &fakeTranscoder{}
	mgr, st, _, h, _ := newTestMediaEnv(t, tr)
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "Race Cam", "race-cam", "hash-race")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	sessID := h.RegisterEdge(cam, &mockEdgeSender{})
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	stopReconcile := make(chan struct{})
	var recWG sync.WaitGroup
	recWG.Add(1)
	go func() {
		defer recWG.Done()
		for {
			select {
			case <-stopReconcile:
				return
			default:
				mgr.ReconcileOrphanedTimelapses(ctx)
			}
		}
	}()

	for i := 0; i < 15; i++ {
		if _, err := mgr.startTimelapseJob(cam, fmt.Sprintf("Print %d", i), "layer", 30, 24, false, false); err != nil {
			t.Fatalf("startTimelapseJob %d: %v", i, err)
		}
		_ = mgr.stageTimelapseFrame(cam, "", 1, []byte("f1"))
		_ = mgr.stageTimelapseFrame(cam, "", 2, []byte("f2"))
		mgr.AbortCameraTimelapse(cam.ID)
	}
	close(stopReconcile)
	recWG.Wait()

	// None of the aborted jobs should have been mistakenly reconciled into durable timelapses.
	items, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
	if err != nil || len(items) != 0 {
		t.Fatalf("expected 0 timelapses from concurrent abort+reconcile, got %d (err=%v)", len(items), err)
	}

	// Concurrent automatic startTimelapseJob / PrintStarted cannot supersede an active manual job.
	manualSt, err := mgr.StartManualTimelapse(ctx, cam, protocol.StartTimelapseRequest{Title: "Operator Manual", TriggerMode: "layer"})
	if err != nil {
		t.Fatalf("StartManualTimelapse: %v", err)
	}
	var raceWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		raceWG.Add(1)
		go func(idx int) {
			defer raceWG.Done()
			mgr.HandlePrintEvent(ctx, hub.PrintEvent{
				Kind:   hub.PrintStarted,
				Camera: cam,
				State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: fmt.Sprintf("auto-%d.3mf", idx)},
			})
			_, _ = mgr.startTimelapseJob(cam, fmt.Sprintf("direct-auto-%d", idx), "layer", 30, 24, false, false)
		}(i)
	}
	raceWG.Wait()
	cur := mgr.ActiveTimelapse(cam.ID)
	if cur == nil || !cur.Manual || cur.JobID != manualSt.JobID {
		t.Fatalf("manual job was clobbered by concurrent PrintStarted: %+v", cur)
	}
	mgr.AbortCameraTimelapse(cam.ID)

	// 2. Shutdown cancels/unblocks in-flight FinishManualTimelapse on a live caller context,
	// and post-shutdown startTimelapseJob / FinishManualTimelapse reject while preserving framesDir.
	blockTr := &blockingContextTranscoder{
		started:  make(chan struct{}, 1),
		canceled: make(chan struct{}, 1),
	}
	mgr2, st2, _, _, _ := newTestMediaEnv(t, blockTr)
	cam2, _ := st2.CreateCamera(ctx, "Cancel Cam", "cancel-cam", "hash-c2")
	cam3, _ := st2.CreateCamera(ctx, "Preserve Cam", "preserve-cam", "hash-c3")

	job2, err := mgr2.startTimelapseJob(cam2, "InFlight", "layer", 30, 24, true, true)
	if err != nil {
		t.Fatalf("start job2: %v", err)
	}
	_ = mgr2.stageTimelapseFrame(cam2, job2.id, 1, []byte("f1"))
	_ = mgr2.stageTimelapseFrame(cam2, job2.id, 2, []byte("f2"))

	job3, err := mgr2.startTimelapseJob(cam3, "Preserved", "layer", 30, 24, true, true)
	if err != nil {
		t.Fatalf("start job3: %v", err)
	}
	_ = mgr2.stageTimelapseFrame(cam3, job3.id, 1, []byte("f1"))
	_ = mgr2.stageTimelapseFrame(cam3, job3.id, 2, []byte("f2"))

	finishErrCh := make(chan error, 1)
	go func() {
		// Live context.Background() caller (simulating HTTP request that hasn't timed out yet).
		_, fErr := mgr2.FinishManualTimelapse(context.Background(), cam2, false)
		finishErrCh <- fErr
	}()

	select {
	case <-blockTr.started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for FinishManualTimelapse to enter AssembleTimelapse")
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer shutCancel()
	if err := mgr2.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected Shutdown DeadlineExceeded, got %v", err)
	}
	select {
	case <-blockTr.canceled:
	case <-time.After(time.Second):
		t.Fatal("expected Shutdown to cancel in-flight FinishManualTimelapse work context")
	}
	if err := <-finishErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected FinishManualTimelapse to fail with context.Canceled, got %v", err)
	}

	// Post-shutdown startTimelapseJob and finishTimelapseJob reject immediately and preserve framesDir.
	if _, err := mgr2.startTimelapseJob(cam2, "AfterShut", "layer", 30, 24, false, false); err == nil {
		t.Fatal("expected startTimelapseJob to fail after Shutdown")
	}
	if _, err := mgr2.FinishManualTimelapse(context.Background(), cam3, false); err == nil {
		t.Fatal("expected FinishManualTimelapse to fail after Shutdown")
	}
	if _, err := os.Stat(job3.framesDir); err != nil {
		t.Fatalf("expected job3 framesDir preserved on disk after shutdown rejection, err=%v", err)
	}
}

func TestHandleUploadedFrameIdleTimelapseMidPrintSubtaskBothModeAndThumbnailFFmpeg(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{rtspFrame: []byte("both-mode-frame")}
	mgr, st, _, h, _ := newTestMediaEnv(t, tr)
	mgr.intervalTickUnit = 4 * time.Millisecond // 5s clamped -> 20ms tick
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "Upload Cam", "upload-cam", "hash-up")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	cam.TimelapseConfig = protocol.TimelapseConfig{
		Enabled:     true,
		TriggerMode: "both",
		IntervalSec: 5,
		OutputFPS:   24,
	}
	_ = st.UpdateCamera(ctx, cam)

	// Idle edge sender that immediately handles capture_frame via HandleUploadedFrame.
	var uploadBehavior atomic.Int32 // 0=ok, 1=empty error, 2=missing cam error
	edge := &mockEdgeSender{
		onSend: func(env protocol.Envelope) {
			if env.Type != protocol.TypeCaptureFrame {
				return
			}
			var cmd protocol.CaptureFrameCommand
			if err := env.DecodePayload(&cmd); err != nil {
				return
			}
			go func() {
				tok, ok := mgr.tokens.ConsumeUploadToken(cmd.UploadToken)
				if !ok {
					return
				}
				switch uploadBehavior.Load() {
				case 0:
					_, _ = mgr.HandleUploadedFrame(ctx, cmd.UploadToken, tok, []byte("valid-idle-jpeg"))
				case 1:
					_, _ = mgr.HandleUploadedFrame(ctx, cmd.UploadToken, tok, nil)
				case 2:
					tok.CameraID = "nonexistent-camera-id"
					_, _ = mgr.HandleUploadedFrame(ctx, cmd.UploadToken, tok, []byte("jpeg"))
				}
			}()
		},
	}
	sessID := h.RegisterEdge(cam, edge)

	// 1. HandleUploadedFrame success unblocks CaptureSnapshot promptly.
	start := time.Now()
	snap, err := mgr.CaptureSnapshot(ctx, cam)
	if err != nil || snap.Kind != "snapshot" {
		t.Fatalf("idle CaptureSnapshot failed: item=%+v err=%v", snap, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("idle CaptureSnapshot took too long: %s", time.Since(start))
	}

	// 2. Early empty-frame error notifies pending CaptureSnapshot fast (no 15s wait).
	uploadBehavior.Store(1)
	start = time.Now()
	if _, err := mgr.CaptureSnapshot(ctx, cam); err == nil || !strings.Contains(err.Error(), "empty frame") {
		t.Fatalf("expected fast empty-frame error, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("early empty-frame error timed out: %s", time.Since(start))
	}

	// 3. Early GetCamera error notifies pending CaptureSnapshot fast.
	uploadBehavior.Store(2)
	start = time.Now()
	if _, err := mgr.CaptureSnapshot(ctx, cam); err == nil || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected fast store.ErrNotFound error, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("early GetCamera error timed out: %s", time.Since(start))
	}

	// 4. Mid-print LayerAdvanced recovery (no prior PrintStarted) preserves SubtaskName
	// AND idle timelapse upload routes through HandleUploadedFrame -> stageTimelapseFrame.
	uploadBehavior.Store(0)
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "midprint_benchy.3mf", LayerNum: 7},
	})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cur := mgr.ActiveTimelapse(cam.ID); cur != nil && cur.FrameCount >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cur := mgr.ActiveTimelapse(cam.ID)
	if cur == nil || cur.SubtaskName != "midprint_benchy.3mf" || cur.FrameCount < 1 {
		t.Fatalf("expected mid-print LayerAdvanced job with preserved SubtaskName and >=1 frame, got %+v", cur)
	}

	// 5. Concurrent "both" trigger mode (interval ticks + LayerAdvanced) under -race while streaming live.
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	var layerWG sync.WaitGroup
	for layer := 8; layer <= 15; layer++ {
		layer := layer
		layerWG.Add(1)
		go func() {
			defer layerWG.Done()
			mgr.HandlePrintEvent(ctx, hub.PrintEvent{
				Kind:   hub.LayerAdvanced,
				Camera: cam,
				State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "midprint_benchy.3mf", LayerNum: layer},
			})
		}()
	}
	time.Sleep(70 * time.Millisecond)
	layerWG.Wait()

	cur = mgr.ActiveTimelapse(cam.ID)
	if cur == nil || cur.FrameCount < 9 {
		t.Fatalf("expected combined layer+interval frames in 'both' mode, got %+v", cur)
	}
	mgr.AbortCameraTimelapse(cam.ID)

	// 6. FFmpeg.GenerateThumbnail CLI args and secret redaction.
	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "thumb-args.txt")
	okScript := filepath.Join(tmp, "thumb-ok.sh")
	_ = os.WriteFile(okScript, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \""+argsFile+"\"\n"), 0o755)
	ff := NewFFmpeg(okScript, "SECRET_THUMB_TOKEN")
	if err := ff.GenerateThumbnail(ctx, "/in/clip.mp4", "/out/thumb.jpg"); err != nil {
		t.Fatalf("GenerateThumbnail: %v", err)
	}
	rawArgs, _ := os.ReadFile(argsFile)
	gotArgs := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	wantArgs := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", "/in/clip.mp4", "-frames:v", "1", "-vf", "scale=480:-2", "-q:v", "5", "/out/thumb.jpg"}
	if len(gotArgs) != len(wantArgs) {
		t.Fatalf("GenerateThumbnail args=%v, want %v", gotArgs, wantArgs)
	}
	for i := range wantArgs {
		if gotArgs[i] != wantArgs[i] {
			t.Fatalf("GenerateThumbnail arg[%d]=%q, want %q (all=%v)", i, gotArgs[i], wantArgs[i], gotArgs)
		}
	}

	errScript := filepath.Join(tmp, "thumb-err.sh")
	_ = os.WriteFile(errScript, []byte("#!/bin/sh\necho \"failed with SECRET_THUMB_TOKEN\" >&2\nexit 1\n"), 0o755)
	ffErr := NewFFmpeg(errScript, "SECRET_THUMB_TOKEN")
	if err := ffErr.GenerateThumbnail(ctx, "/in/clip.mp4", "/out/thumb.jpg"); err == nil {
		t.Fatal("expected GenerateThumbnail error")
	} else if strings.Contains(err.Error(), "SECRET_THUMB_TOKEN") || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("GenerateThumbnail error did not redact secret: %v", err)
	}
}

type selectiveDeleteMediaStore struct {
	storage.MediaStore
	mu      sync.Mutex
	onDel   func(key string) error
	deleted []string
}

func (s *selectiveDeleteMediaStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	fn := s.onDel
	s.mu.Unlock()
	if fn != nil {
		if err := fn(key); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.deleted = append(s.deleted, key)
	s.mu.Unlock()
	return s.MediaStore.Delete(ctx, key)
}

func TestDeleteMediaQuotaEdgeCasesAndPostPruneQuotaWarn(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{}
	mgr, st, ms, _, _ := newTestMediaEnv(t, tr)
	ctx := context.Background()

	var alertEventsMu sync.Mutex
	var alertEvents []protocol.BrowserEvent
	alertEng := alerts.NewEngine(st, slog.New(slog.NewTextHandler(io.Discard, nil)), func(ev protocol.BrowserEvent) {
		alertEventsMu.Lock()
		alertEvents = append(alertEvents, ev)
		alertEventsMu.Unlock()
	})
	mgr.alerts = alertEng

	cam, err := st.CreateCamera(ctx, "Quota Cam", "quota-cam", "hash-q")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// 1. DeleteMedia deletes both ObjectKey and ThumbKey, treats storage.ErrNotFound as success,
	// warns on non-NotFound thumb error without failing DB delete, and tolerates nil hub.
	selMS := &selectiveDeleteMediaStore{MediaStore: ms}
	mgr.mediaStore = selMS

	obj1 := "cameras/quota-cam/timelapses/2026/12/a.mp4"
	thumb1 := "cameras/quota-cam/timelapses/2026/12/a.jpg"
	_ = ms.Put(ctx, obj1, bytes.NewReader([]byte("mp4")), 3, "video/mp4")
	_ = ms.Put(ctx, thumb1, bytes.NewReader([]byte("jpg")), 3, "image/jpeg")
	it1, _ := st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "T1", ObjectKey: obj1, ThumbKey: thumb1, ContentType: "video/mp4", SizeBytes: 3,
	})
	if err := mgr.DeleteMedia(ctx, it1.ID); err != nil {
		t.Fatalf("DeleteMedia with thumb: %v", err)
	}
	if _, err := ms.Head(ctx, thumb1); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected thumbnail deleted, err=%v", err)
	}

	// Missing remote object + failing thumbnail delete + nil hub still succeeds and removes SQLite row.
	savedHub := mgr.hub
	mgr.hub = nil
	selMS.mu.Lock()
	selMS.onDel = func(key string) error {
		if strings.HasSuffix(key, ".jpg") {
			return errors.New("transient thumb error")
		}
		return storage.ErrNotFound
	}
	selMS.mu.Unlock()
	it2, _ := st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "T2", ObjectKey: "cameras/quota-cam/timelapses/2026/12/missing.mp4",
		ThumbKey: "cameras/quota-cam/timelapses/2026/12/thumb.jpg", ContentType: "video/mp4", SizeBytes: 10,
	})
	if err := mgr.DeleteMedia(ctx, it2.ID); err != nil {
		t.Fatalf("DeleteMedia with NotFound object + thumb warn + nil hub failed: %v", err)
	}
	if _, err := st.GetMediaItem(ctx, it2.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected DB row removed, err=%v", err)
	}
	mgr.hub = savedHub
	selMS.mu.Lock()
	selMS.onDel = nil
	selMS.mu.Unlock()

	// 2. EnforceQuota post-prune quota_warn evaluation:
	// Quota = 100 bytes; 3 unpinned 40-byte items (total=120 > 100).
	// Pruning removes 1 oldest item -> post-prune total=80 (80% < 90% threshold) -> NO quota_warn!
	mgr.quotaBytes = 100
	baseT := time.Now().UTC().Add(-time.Hour)
	for i := 0; i < 3; i++ {
		k := fmt.Sprintf("cameras/quota-cam/snapshots/2026/12/s%d.jpg", i)
		_ = ms.Put(ctx, k, bytes.NewReader(make([]byte, 40)), 40, "image/jpeg")
		_, _ = st.CreateMediaItem(ctx, store.MediaItem{
			CameraID: cam.ID, Kind: "snapshot", Title: fmt.Sprintf("S%d", i),
			ObjectKey: k, ThumbKey: k, ContentType: "image/jpeg", SizeBytes: 40,
			CreatedAt: baseT.Add(time.Duration(i) * time.Minute),
		})
	}
	mgr.EnforceQuota(ctx)
	totalAfter, _ := st.TotalMediaBytes(ctx)
	if totalAfter != 80 {
		t.Fatalf("totalAfter=%d, want 80", totalAfter)
	}
	alertEventsMu.Lock()
	if len(alertEvents) != 0 {
		t.Fatalf("expected 0 quota_warn alerts when post-prune usage is 80%%, got %d", len(alertEvents))
	}
	alertEventsMu.Unlock()

	// 3. Concurrent delete during EnforceQuota (store.ErrNotFound on oldest candidate) must NOT stall pruning!
	// Add 2 more 40-byte items (total = 160 > 100). Intercept Delete of the oldest item's key to delete the DB row
	// before DeleteMedia finishes -> DeleteMedia returns store.ErrNotFound, and EnforceQuota must continue pruning!
	for i := 3; i < 5; i++ {
		k := fmt.Sprintf("cameras/quota-cam/snapshots/2026/12/s%d.jpg", i)
		_ = ms.Put(ctx, k, bytes.NewReader(make([]byte, 40)), 40, "image/jpeg")
		_, _ = st.CreateMediaItem(ctx, store.MediaItem{
			CameraID: cam.ID, Kind: "snapshot", Title: fmt.Sprintf("S%d", i),
			ObjectKey: k, ThumbKey: k, ContentType: "image/jpeg", SizeBytes: 40,
			CreatedAt: baseT.Add(time.Duration(i) * time.Minute),
		})
	}
	cands, _ := st.ListUnpinnedOldest(ctx, 1)
	if len(cands) != 1 {
		t.Fatalf("expected oldest candidate, got %d", len(cands))
	}
	raceItem := cands[0]
	var triggeredOnce atomic.Bool
	selMS.mu.Lock()
	selMS.onDel = func(key string) error {
		if key == raceItem.ObjectKey && triggeredOnce.CompareAndSwap(false, true) {
			// Simulate concurrent user delete removing the row right before DeleteMediaItem runs.
			_ = st.DeleteMediaItem(ctx, raceItem.ID)
		}
		return nil
	}
	selMS.mu.Unlock()
	mgr.EnforceQuota(ctx)
	selMS.mu.Lock()
	selMS.onDel = nil
	selMS.mu.Unlock()

	totalAfterRace, _ := st.TotalMediaBytes(ctx)
	if totalAfterRace > mgr.quotaBytes {
		t.Fatalf("EnforceQuota stalled after concurrent delete: totalAfterRace=%d > quota=%d", totalAfterRace, mgr.quotaBytes)
	}

	// 4. All-pinned stop condition + post-prune quota_warn firing when pinned usage >= 90%.
	remItems, _ := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID})
	for _, it := range remItems {
		_, _ = st.UpdateMediaItem(ctx, it.ID, it.Title, true)
	}
	pinKey := "cameras/quota-cam/snapshots/2026/12/pinned-big.jpg"
	_ = ms.Put(ctx, pinKey, bytes.NewReader(make([]byte, 50)), 50, "image/jpeg")
	_, _ = st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "PinnedBig",
		ObjectKey: pinKey, ThumbKey: pinKey, ContentType: "image/jpeg", SizeBytes: 50, Pinned: true,
	})
	// Total is now > 100 and 100% pinned -> EnforceQuota must stop cleanly and fire quota_warn!
	mgr.EnforceQuota(ctx)
	alertEventsMu.Lock()
	gotAlerts := len(alertEvents)
	alertEventsMu.Unlock()
	if gotAlerts != 1 {
		t.Fatalf("expected 1 post-prune quota_warn alert when pinned usage >= 90%%, got %d", gotAlerts)
	}
}

func TestBackupUTCDayBoundarySingleRetentionAndShutdownCancel(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{}
	mgr, _, ms, _, _ := newTestMediaEnv(t, tr)
	mgr.backupKeepDays = 3
	ctx := context.Background()

	// 1. Single expired backup must be retained even if far past BackupKeepDays.
	ancientKey := storage.BuildBackupKey("", time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	strayKey := storage.BuildBackupPrefix("") + "README.txt"
	zeroDateKey := storage.BuildBackupPrefix("") + "a1cam-0001-01-01.db.zst"
	for _, k := range []string{ancientKey, strayKey, zeroDateKey} {
		if err := ms.Put(ctx, k, bytes.NewReader([]byte("x")), 1, "application/octet-stream"); err != nil {
			t.Fatalf("Put %s: %v", k, err)
		}
	}
	if err := mgr.pruneOldBackups(ctx, time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("pruneOldBackups single: %v", err)
	}
	for _, k := range []string{ancientKey, strayKey, zeroDateKey} {
		if _, err := ms.Head(ctx, k); err != nil {
			t.Fatalf("expected %s retained, err=%v", k, err)
		}
	}

	// 2. Deterministic UTC day-boundary retention across early morning (00:01Z) and late night (23:59Z).
	for _, ts := range []time.Time{
		time.Date(2026, 12, 20, 0, 1, 0, 0, time.UTC),
		time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC),
	} {
		subMS, _ := storage.NewLocalStore(filepath.Join(t.TempDir(), "objs"))
		subMgr := NewManager(Options{MediaStore: subMS, BackupKeepDays: 3, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})

		// Seed 5 consecutive days: Dec 16, 17, 18, 19, 20.
		for day := 16; day <= 20; day++ {
			k := storage.BuildBackupKey("", time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC))
			_ = subMS.Put(ctx, k, bytes.NewReader([]byte("zst")), 3, "application/zstd")
		}
		if err := subMgr.pruneOldBackups(ctx, ts); err != nil {
			t.Fatalf("pruneOldBackups(%s): %v", ts, err)
		}
		// KeepDays=3 on Dec 20 -> keeps Dec 18, 19, 20 (exactly 3) and prunes Dec 16, 17!
		for day := 16; day <= 20; day++ {
			k := storage.BuildBackupKey("", time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC))
			_, err := subMS.Head(ctx, k)
			shouldExist := day >= 18
			if shouldExist && err != nil {
				t.Fatalf("at %s: expected day %d kept, err=%v", ts.Format(time.RFC3339), day, err)
			}
			if !shouldExist && !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("at %s: expected day %d pruned, err=%v", ts.Format(time.RFC3339), day, err)
			}
		}
		shutCtx, cancel := context.WithTimeout(ctx, time.Second)
		_ = subMgr.Shutdown(shutCtx)
		cancel()
	}

	// 3. Shutdown cancels an in-flight RunDailyBackup running on a live caller context.
	bp := &blockingPutMediaStore{
		MediaStore: ms,
		putStarted: make(chan struct{}, 1),
		allowPut:   make(chan struct{}),
	}
	mgr.mediaStore = bp

	backupErrCh := make(chan error, 1)
	go func() {
		backupErrCh <- mgr.RunDailyBackup(context.Background())
	}()
	select {
	case <-bp.putStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for RunDailyBackup to enter MediaStore.Put")
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := mgr.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected Shutdown DeadlineExceeded on hung backup, got %v", err)
	}
	if err := <-backupErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected RunDailyBackup canceled on Shutdown expiry, got %v", err)
	}
}

func TestFFmpegExtractRTSPFrameTimeoutArgs(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	argsFile := filepath.Join(tmp, "rtsp-args.txt")
	script := filepath.Join(tmp, "fake-ffmpeg-rtsp.sh")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + argsFile + "\"\nprintf 'fake-jpeg'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg script: %v", err)
	}

	ff := NewFFmpeg(script)
	out, err := ff.ExtractRTSPFrame(context.Background(), "rtsp://mediamtx:8554/cam_a1")
	if err != nil {
		t.Fatalf("ExtractRTSPFrame: %v", err)
	}
	if string(out) != "fake-jpeg" {
		t.Fatalf("ExtractRTSPFrame stdout=%q, want fake-jpeg", string(out))
	}

	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	args := strings.Split(strings.TrimSpace(string(raw)), "\n")
	indexOf := func(target string) int {
		for i, a := range args {
			if a == target {
				return i
			}
		}
		return -1
	}

	rtspIdx := indexOf("-rtsp_transport")
	toIdx := indexOf("-timeout")
	inIdx := indexOf("-i")
	if indexOf("-rw_timeout") != -1 {
		t.Fatalf("deprecated -rw_timeout must not be passed for RTSP: %v", args)
	}
	if rtspIdx < 0 || toIdx < 0 || inIdx < 0 || rtspIdx >= inIdx || toIdx >= inIdx {
		t.Fatalf("expected -rtsp_transport tcp and -timeout 10000000 before -i, got %v", args)
	}
	if args[rtspIdx+1] != "tcp" || args[toIdx+1] != rtspTimeoutMicros {
		t.Fatalf("unexpected RTSP transport/timeout values: %v", args)
	}
}

func TestSupersededTimelapseFinalizationMidPrintIntervalAndBusyStreamingFallback(t *testing.T) {
	t.Parallel()

	tr := &fakeTranscoder{rtspFrame: []byte("rtsp-tl-frame")}
	mgr, st, _, h, _ := newTestMediaEnv(t, tr)
	mgr.intervalTickUnit = 50 * time.Millisecond // 5s clamped -> 250ms tick
	ctx := context.Background()

	cam, err := st.CreateCamera(ctx, "Hybrid Cam", "hybrid-cam", "hash-hyb")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	cam.TimelapseConfig = protocol.TimelapseConfig{
		Enabled:     true,
		TriggerMode: "layer",
		IntervalSec: 5,
		OutputFPS:   24,
	}
	if err := st.UpdateCamera(ctx, cam); err != nil {
		t.Fatalf("UpdateCamera: %v", err)
	}

	// 1. Superseding an active automatic job with >= 2 frames finalizes it asynchronously with "(superseded)".
	job1, err := mgr.startTimelapseJob(cam, "print-one.3mf", "layer", 30, 24, false, false)
	if err != nil {
		t.Fatalf("start job1: %v", err)
	}
	if err := mgr.stageTimelapseFrame(cam, job1.id, 1, []byte("f1")); err != nil {
		t.Fatalf("stage job1 f1: %v", err)
	}
	if err := mgr.stageTimelapseFrame(cam, job1.id, 2, []byte("f2")); err != nil {
		t.Fatalf("stage job1 f2: %v", err)
	}

	// Supersede job1 with job2.
	job2, err := mgr.startTimelapseJob(cam, "print-two.3mf", "layer", 30, 24, false, false)
	if err != nil {
		t.Fatalf("start job2: %v", err)
	}
	if cur := mgr.ActiveTimelapse(cam.ID); cur == nil || cur.JobID != job2.id {
		t.Fatalf("expected active job2, got %+v", cur)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
		if len(items) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	items, err := st.ListMediaItems(ctx, store.MediaFilter{CameraID: cam.ID, Kind: "timelapse"})
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Title, "print-one.3mf (superseded)") {
		t.Fatalf("expected superseded timelapse finalized, got %+v (err=%v)", items, err)
	}
	if _, err := os.Stat(job1.framesDir); !os.IsNotExist(err) {
		t.Fatalf("expected superseded job1 framesDir removed after upload, err=%v", err)
	}

	// Superseding job2 (< 2 frames) removes job2.framesDir immediately without creating a timelapse.
	if err := mgr.stageTimelapseFrame(cam, job2.id, 1, []byte("only-one")); err != nil {
		t.Fatalf("stage job2 f1: %v", err)
	}
	job3, err := mgr.startTimelapseJob(cam, "print-three.3mf", "layer", 30, 24, false, false)
	if err != nil {
		t.Fatalf("start job3: %v", err)
	}
	if _, err := os.Stat(job2.framesDir); !os.IsNotExist(err) {
		t.Fatalf("expected <2-frame superseded job2 framesDir removed immediately, err=%v", err)
	}
	mgr.AbortCameraTimelapse(cam.ID)
	_ = job3

	// 2. Mid-print LayerAdvanced in interval mode recovers an active interval job, seeds lastLayer,
	// and updates lastLayer + broadcasts TimelapseStatus on subsequent LayerAdvanced events.
	ch, unsub := h.SubscribeBrowser("user-1", "sess-tl")
	defer unsub()

	cam.TimelapseConfig = protocol.TimelapseConfig{
		Enabled:     true,
		TriggerMode: "interval",
		IntervalSec: 3600, // very long tick so interval ticker won't interfere with layer assertions
		OutputFPS:   24,
	}
	_ = st.UpdateCamera(ctx, cam)

	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "interval-recover.3mf", LayerNum: 12},
	})
	cur := mgr.ActiveTimelapse(cam.ID)
	if cur == nil || cur.TriggerMode != "interval" || cur.SubtaskName != "interval-recover.3mf" || cur.LastLayer != 12 {
		t.Fatalf("expected mid-print interval recovery with LastLayer=12, got %+v", cur)
	}

	// Drain initial broadcasts before checking layer update broadcast.
	for len(ch) > 0 {
		<-ch
	}
	mgr.HandlePrintEvent(ctx, hub.PrintEvent{
		Kind:   hub.LayerAdvanced,
		Camera: cam,
		State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "interval-recover.3mf", LayerNum: 15},
	})
	cur = mgr.ActiveTimelapse(cam.ID)
	if cur == nil || cur.LastLayer != 15 {
		t.Fatalf("expected interval LastLayer updated to 15, got %+v", cur)
	}
	gotBroadcast := false
	for len(ch) > 0 {
		ev := <-ch
		if ev.Type == protocol.BrowserEventTimelapseStatus {
			if stPayload, ok := ev.Payload.(protocol.TimelapseStatus); ok && stPayload.LastLayer == 15 {
				gotBroadcast = true
			}
		}
	}
	if !gotBroadcast {
		t.Fatal("expected BrowserEventTimelapseStatus broadcast with updated LastLayer=15")
	}
	mgr.AbortCameraTimelapse(cam.ID)

	// 3. Idle captureTimelapseForJob sends with SendCommandWithID and falls back to RTSP on busy_streaming.
	cam.TimelapseConfig = protocol.TimelapseConfig{
		Enabled:     true,
		TriggerMode: "layer",
		IntervalSec: 30,
		OutputFPS:   24,
	}
	_ = st.UpdateCamera(ctx, cam)

	var sentReqIDs []string
	var reqMu sync.Mutex
	var replyMode atomic.Int32 // 0 = busy_streaming, 1 = error
	edge := &mockEdgeSender{
		onSend: func(env protocol.Envelope) {
			if env.Type != protocol.TypeCaptureFrame {
				return
			}
			reqMu.Lock()
			sentReqIDs = append(sentReqIDs, env.RequestID)
			reqMu.Unlock()
			go func() {
				if replyMode.Load() == 0 {
					mgr.HandleFrameResult(env.RequestID, protocol.FrameResultPayload{
						Status: protocol.FrameResultBusyStreaming,
						Detail: "rpicam-vid active",
					})
				} else {
					mgr.HandleFrameResult(env.RequestID, protocol.FrameResultPayload{
						Status: protocol.FrameResultError,
						Detail: "csi failed",
					})
				}
			}()
		},
	}
	h.RegisterEdge(cam, edge)

	tlJob, err := mgr.startTimelapseJob(cam, "busy-fallback.3mf", "layer", 30, 24, false, false)
	if err != nil {
		t.Fatalf("start busy-fallback job: %v", err)
	}
	tr.rtspCalls.Store(0)
	mgr.captureTimelapseForJob(ctx, cam, tlJob.id, 3)

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stCur := mgr.ActiveTimelapse(cam.ID); stCur != nil && stCur.FrameCount == 1 && stCur.LastLayer == 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stCur := mgr.ActiveTimelapse(cam.ID)
	if stCur == nil || stCur.FrameCount != 1 || stCur.LastLayer != 3 {
		t.Fatalf("expected busy_streaming fallback to stage 1 RTSP frame at layer 3, got %+v", stCur)
	}
	if tr.rtspCalls.Load() != 1 {
		t.Fatalf("expected 1 RTSP extraction on busy_streaming fallback, got %d", tr.rtspCalls.Load())
	}

	// Non-busy error cleans up pendingTLByReqID without calling RTSP.
	replyMode.Store(1)
	mgr.captureTimelapseForJob(ctx, cam, tlJob.id, 4)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.pendingTLByReqID)
		mgr.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mgr.mu.Lock()
	pendingLeft := len(mgr.pendingTLByReqID)
	pendingTokLeft := len(mgr.pendingTLByToken)
	mgr.mu.Unlock()
	if pendingLeft != 0 || pendingTokLeft != 0 {
		t.Fatalf("expected pending TL maps cleaned up after error, got req=%d tok=%d", pendingLeft, pendingTokLeft)
	}
	if tr.rtspCalls.Load() != 1 {
		t.Fatalf("expected no RTSP fallback on non-busy error, got rtspCalls=%d", tr.rtspCalls.Load())
	}
	reqMu.Lock()
	if len(sentReqIDs) != 2 || sentReqIDs[0] == "" || sentReqIDs[1] == "" {
		t.Fatalf("expected non-empty request IDs on capture_frame commands, got %v", sentReqIDs)
	}
	reqMu.Unlock()
}

type blockingRTSPTranscoder struct {
	fakeTranscoder
	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
}

func (b *blockingRTSPTranscoder) ExtractRTSPFrame(ctx context.Context, _ string) ([]byte, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return []byte("released-jpeg"), nil
	case <-ctx.Done():
		select {
		case b.canceled <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	}
}

func TestShutdownDrainAndCancellationForSnapshotsUploadsAndPrintEventRTSP(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// 1. CaptureSnapshot (active RTSP): Shutdown waits for drain and cancels when drain budget expires.
	t.Run("CaptureSnapshot shutdown cancel", func(t *testing.T) {
		tr := &blockingRTSPTranscoder{
			started:  make(chan struct{}, 1),
			canceled: make(chan struct{}, 1),
			release:  make(chan struct{}),
		}
		mgr, st, _, h, _ := newTestMediaEnv(t, tr)
		cam, err := st.CreateCamera(ctx, "Snap Shut", "snap-shut", "h-ss")
		if err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}
		sessID := h.RegisterEdge(cam, &mockEdgeSender{})
		liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
		h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

		errCh := make(chan error, 1)
		go func() {
			_, snapErr := mgr.CaptureSnapshot(context.Background(), cam)
			errCh <- snapErr
		}()
		select {
		case <-tr.started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for CaptureSnapshot RTSP extract")
		}

		shutCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		if err := mgr.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		select {
		case <-tr.canceled:
		case <-time.After(time.Second):
			t.Fatal("expected CaptureSnapshot RTSP extract canceled on Shutdown timeout")
		}
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("CaptureSnapshot err = %v, want context.Canceled", err)
		}
	})

	// 2. HandleUploadedFrame: Shutdown drains an in-flight upload cleanly before returning.
	t.Run("HandleUploadedFrame shutdown drain", func(t *testing.T) {
		tr := &fakeTranscoder{}
		mgr, st, ms, _, _ := newTestMediaEnv(t, tr)
		cam, err := st.CreateCamera(ctx, "Up Shut", "up-shut", "h-us")
		if err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}
		bp := &blockingPutMediaStore{
			MediaStore: ms,
			putStarted: make(chan struct{}, 1),
			allowPut:   make(chan struct{}),
		}
		mgr.mediaStore = bp

		tokStr := mgr.tokens.MintUploadToken(cam.ID, "snapshot", "", 0, time.Minute)
		tok, ok := mgr.tokens.ConsumeUploadToken(tokStr)
		if !ok {
			t.Fatal("ConsumeUploadToken failed")
		}

		upErrCh := make(chan error, 1)
		go func() {
			_, uErr := mgr.HandleUploadedFrame(context.Background(), tokStr, tok, []byte("jpeg-data"))
			upErrCh <- uErr
		}()
		select {
		case <-bp.putStarted:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for HandleUploadedFrame Put")
		}

		shutDone := make(chan error, 1)
		go func() {
			sCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			shutDone <- mgr.Shutdown(sCtx)
		}()
		time.Sleep(30 * time.Millisecond)
		select {
		case err := <-shutDone:
			t.Fatalf("Shutdown returned early before HandleUploadedFrame finished: %v", err)
		default:
		}

		close(bp.allowPut)
		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
		if err := <-upErrCh; err != nil {
			t.Fatalf("HandleUploadedFrame failed during drain: %v", err)
		}
	})

	// 3. HandlePrintEvent RTSP extraction: Shutdown cancels in-flight LayerAdvanced RTSP extract cleanly.
	t.Run("HandlePrintEvent RTSP shutdown cancel", func(t *testing.T) {
		tr := &blockingRTSPTranscoder{
			started:  make(chan struct{}, 1),
			canceled: make(chan struct{}, 1),
			release:  make(chan struct{}),
		}
		mgr, st, _, h, _ := newTestMediaEnv(t, tr)
		cam, err := st.CreateCamera(ctx, "PE Shut", "pe-shut", "h-ps")
		if err != nil {
			t.Fatalf("CreateCamera: %v", err)
		}
		cam.TimelapseConfig = protocol.TimelapseConfig{
			Enabled:     true,
			TriggerMode: "layer",
			IntervalSec: 30,
			OutputFPS:   24,
		}
		_ = st.UpdateCamera(ctx, cam)

		sessID := h.RegisterEdge(cam, &mockEdgeSender{})
		liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
		h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			mgr.HandlePrintEvent(context.Background(), hub.PrintEvent{
				Kind:   hub.LayerAdvanced,
				Camera: cam,
				State:  protocol.PrinterState{GCodeState: "RUNNING", SubtaskName: "shut.3mf", LayerNum: 1},
			})
		}()
		select {
		case <-tr.started:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for HandlePrintEvent RTSP extract")
		}

		shutCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		if err := mgr.Shutdown(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want DeadlineExceeded", err)
		}
		select {
		case <-tr.canceled:
		case <-time.After(time.Second):
			t.Fatal("expected HandlePrintEvent RTSP extract canceled on Shutdown timeout")
		}
		select {
		case <-doneCh:
		case <-time.After(time.Second):
			t.Fatal("HandlePrintEvent did not exit after Shutdown cancellation")
		}
	})
}
