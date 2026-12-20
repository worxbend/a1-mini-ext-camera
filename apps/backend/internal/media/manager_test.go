package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	mgr.sweepStagingTmp()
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
