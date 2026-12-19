package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type timelapseJob struct {
	id         string
	camera     store.Camera
	title      string
	framesDir  string
	frameCount int
	startedAt  time.Time
}

type snapshotResult struct {
	item store.MediaItem
	err  error
}

// Manager coordinates snapshots, MediaMTX staged clip uploads, hybrid print timelapses,
// Oracle Object Storage FIFO quota enforcement, and optional daily SQLite backups.
type Manager struct {
	store            *store.Store
	mediaStore       storage.MediaStore
	hub              *hub.Hub
	tokens           *auth.TokenManager
	alerts           *alerts.Engine
	transcoder       Transcoder
	stagingDir       string
	keyPrefix        string
	quotaBytes       int64
	rtspBaseURL      string
	internalMTXToken string
	quiesceAge       time.Duration
	logger           *slog.Logger

	mu             sync.Mutex
	activeJobs     map[string]*timelapseJob // cameraID -> active timelapse job
	pendingSnaps   map[string]chan snapshotResult
	uploadingFiles map[string]bool
}

// Options configures Manager.
type Options struct {
	Store            *store.Store
	MediaStore       storage.MediaStore
	Hub              *hub.Hub
	Tokens           *auth.TokenManager
	Alerts           *alerts.Engine
	Transcoder       Transcoder
	StagingDir       string
	KeyPrefix        string
	QuotaGB          int
	RTSPBaseURL      string
	InternalMTXToken string
	QuiesceAge       time.Duration
	Logger           *slog.Logger
}

// NewManager creates a media workflow Manager.
func NewManager(opts Options) *Manager {
	if opts.Transcoder == nil {
		opts.Transcoder = NewFFmpeg("ffmpeg")
	}
	if opts.QuiesceAge <= 0 {
		opts.QuiesceAge = 10 * time.Second
	}
	quota := int64(opts.QuotaGB) * (1 << 30)
	if quota <= 0 {
		quota = 18 * (1 << 30)
	}
	return &Manager{
		store:            opts.Store,
		mediaStore:       opts.MediaStore,
		hub:              opts.Hub,
		tokens:           opts.Tokens,
		alerts:           opts.Alerts,
		transcoder:       opts.Transcoder,
		stagingDir:       opts.StagingDir,
		keyPrefix:        opts.KeyPrefix,
		quotaBytes:       quota,
		rtspBaseURL:      strings.TrimRight(opts.RTSPBaseURL, "/"),
		internalMTXToken: opts.InternalMTXToken,
		quiesceAge:       opts.QuiesceAge,
		logger:           opts.Logger,
		activeJobs:       make(map[string]*timelapseJob),
		pendingSnaps:     make(map[string]chan snapshotResult),
		uploadingFiles:   make(map[string]bool),
	}
}

// QuotaBytes returns the configured maximum tracked bytes in MediaStore.
func (m *Manager) QuotaBytes() int64 { return m.quotaBytes }

// CaptureSnapshot grabs a JPEG respecting the Single-CSI-Owner rule:
//   - streaming active -> extract directly from internal MediaMTX RTSP via ffmpeg
//   - camera idle -> request rpicam-still capture over WSS and await HTTPS frame upload
func (m *Manager) CaptureSnapshot(ctx context.Context, cam store.Camera) (store.MediaItem, error) {
	if !m.hub.IsOnline(cam.ID) {
		return store.MediaItem{}, errors.New("camera is offline")
	}

	if m.hub.IsStreaming(cam.ID) {
		return m.captureSnapshotFromRTSP(ctx, cam)
	}

	uploadToken := m.tokens.MintUploadToken(cam.ID, "snapshot", "", 0, 30*time.Second)
	waitCh := make(chan snapshotResult, 1)

	m.mu.Lock()
	m.pendingSnaps[uploadToken] = waitCh
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.pendingSnaps, uploadToken)
		m.mu.Unlock()
	}()

	err := m.hub.SendCommand(cam.ID, protocol.TypeCaptureFrame, protocol.CaptureFrameCommand{
		Reason:      "snapshot",
		Controls:    cam.Controls,
		UploadToken: uploadToken,
	})
	if err != nil {
		return store.MediaItem{}, err
	}

	select {
	case <-ctx.Done():
		return store.MediaItem{}, ctx.Err()
	case <-time.After(15 * time.Second):
		return store.MediaItem{}, errors.New("timed out waiting for edge snapshot upload")
	case res := <-waitCh:
		if res.err != nil && strings.Contains(res.err.Error(), "busy_streaming") {
			return m.captureSnapshotFromRTSP(ctx, cam)
		}
		return res.item, res.err
	}
}

func (m *Manager) captureSnapshotFromRTSP(ctx context.Context, cam store.Camera) (store.MediaItem, error) {
	rtspURL := m.internalRTSPURL(cam.StreamPath())
	jpegBytes, err := m.transcoder.ExtractRTSPFrame(ctx, rtspURL)
	if err != nil {
		return store.MediaItem{}, fmt.Errorf("extract active-stream snapshot: %w", err)
	}
	return m.saveSnapshotBytes(ctx, cam, jpegBytes, fmt.Sprintf("Snapshot %s", time.Now().UTC().Format("2006-01-02 15:04:05")))
}

// HandleUploadedFrame stores an uploaded JPEG from an idle Pi agent (snapshot or timelapse frame).
func (m *Manager) HandleUploadedFrame(ctx context.Context, uploadToken string, tok auth.ScopedToken, jpegBytes []byte) (store.MediaItem, error) {
	cam, err := m.store.GetCamera(ctx, tok.CameraID)
	if err != nil {
		return store.MediaItem{}, err
	}

	if tok.Reason == "timelapse" {
		if err := m.stageTimelapseFrame(cam, tok.PrintJobID, jpegBytes); err != nil {
			return store.MediaItem{}, err
		}
		return store.MediaItem{}, nil
	}

	item, err := m.saveSnapshotBytes(ctx, cam, jpegBytes, fmt.Sprintf("Snapshot %s", time.Now().UTC().Format("2006-01-02 15:04:05")))
	m.mu.Lock()
	ch, waiting := m.pendingSnaps[uploadToken]
	m.mu.Unlock()
	if waiting {
		ch <- snapshotResult{item: item, err: err}
	}
	return item, err
}

func (m *Manager) saveSnapshotBytes(ctx context.Context, cam store.Camera, jpegBytes []byte, title string) (store.MediaItem, error) {
	now := time.Now().UTC()
	id := uuid.NewString()
	objKey, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindSnapshots, now, id+".jpg")
	if err != nil {
		return store.MediaItem{}, err
	}

	if err := m.mediaStore.Put(ctx, objKey, bytes.NewReader(jpegBytes), int64(len(jpegBytes)), "image/jpeg"); err != nil {
		return store.MediaItem{}, fmt.Errorf("upload snapshot: %w", err)
	}

	item, err := m.store.CreateMediaItem(ctx, store.MediaItem{
		ID:          id,
		CameraID:    cam.ID,
		Kind:        "snapshot",
		Title:       title,
		ObjectKey:   objKey,
		ThumbKey:    objKey, // JPEG snapshots serve directly as their own thumbnail
		ContentType: "image/jpeg",
		SizeBytes:   int64(len(jpegBytes)),
		CreatedAt:   now,
	})
	if err != nil {
		_ = m.mediaStore.Delete(ctx, objKey)
		return store.MediaItem{}, err
	}

	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      "media_created",
		CameraID:  cam.ID,
		Timestamp: now,
		Payload:   item,
	})
	go m.EnforceQuota(context.Background())
	return item, nil
}

// HandlePrintEvent drives automatic hybrid timelapses from Bambu Lab A1 mini lifecycle events.
func (m *Manager) HandlePrintEvent(ctx context.Context, ev hub.PrintEvent) {
	cam := ev.Camera
	if !cam.TimelapseConfig.Enabled {
		return
	}

	switch ev.Kind {
	case hub.PrintStarted:
		m.startTimelapseJob(cam, ev.State.SubtaskName)
	case hub.LayerAdvanced:
		if cam.TimelapseConfig.TriggerMode == "interval" {
			return
		}
		m.captureTimelapseTick(ctx, cam, ev.State.LayerNum)
	case hub.PrintFinished, hub.PrintFailed:
		m.finishTimelapseJob(ctx, cam, string(ev.Kind))
	}
}

func (m *Manager) startTimelapseJob(cam store.Camera, subtask string) {
	jobID := uuid.NewString()
	framesDir := filepath.Join(m.stagingDir, "timelapses", jobID)
	if err := os.MkdirAll(framesDir, 0o750); err != nil {
		m.logger.Error("create timelapse staging dir failed", "error", err)
		return
	}
	title := strings.TrimSpace(subtask)
	if title == "" {
		title = fmt.Sprintf("Print %s", time.Now().UTC().Format("2006-01-02 15:04"))
	}

	m.mu.Lock()
	m.activeJobs[cam.ID] = &timelapseJob{
		id:        jobID,
		camera:    cam,
		title:     title,
		framesDir: framesDir,
		startedAt: time.Now().UTC(),
	}
	m.mu.Unlock()
	m.logger.Info("started print timelapse staging", "camera", cam.Slug, "job_id", jobID, "title", title)
}

func (m *Manager) captureTimelapseTick(ctx context.Context, cam store.Camera, layerNum int) {
	m.mu.Lock()
	job, ok := m.activeJobs[cam.ID]
	m.mu.Unlock()
	if !ok {
		m.startTimelapseJob(cam, "")
		m.mu.Lock()
		job = m.activeJobs[cam.ID]
		m.mu.Unlock()
		if job == nil {
			return
		}
	}

	// Single-CSI-owner rule: extract on OCI if streaming, capture on Pi if idle.
	if m.hub.IsStreaming(cam.ID) {
		jpegBytes, err := m.transcoder.ExtractRTSPFrame(ctx, m.internalRTSPURL(cam.StreamPath()))
		if err != nil {
			m.logger.Warn("active-stream timelapse frame extract failed", "camera", cam.Slug, "error", err)
			return
		}
		if err := m.stageTimelapseFrame(cam, job.id, jpegBytes); err != nil {
			m.logger.Warn("stage timelapse frame failed", "camera", cam.Slug, "error", err)
		}
		return
	}

	tok := m.tokens.MintUploadToken(cam.ID, "timelapse", job.id, layerNum, 30*time.Second)
	_ = m.hub.SendCommand(cam.ID, protocol.TypeCaptureFrame, protocol.CaptureFrameCommand{
		Reason:      "timelapse",
		PrintJobID:  job.id,
		LayerNum:    layerNum,
		Controls:    cam.Controls,
		UploadToken: tok,
	})
}

func (m *Manager) stageTimelapseFrame(cam store.Camera, jobID string, jpegBytes []byte) error {
	m.mu.Lock()
	job, ok := m.activeJobs[cam.ID]
	if !ok || (jobID != "" && job.id != jobID) {
		m.mu.Unlock()
		return errors.New("no matching active timelapse job")
	}
	job.frameCount++
	framePath := filepath.Join(job.framesDir, fmt.Sprintf("frame_%06d.jpg", job.frameCount))
	m.mu.Unlock()

	return os.WriteFile(framePath, jpegBytes, 0o640)
}

func (m *Manager) finishTimelapseJob(ctx context.Context, cam store.Camera, outcome string) {
	m.mu.Lock()
	job, ok := m.activeJobs[cam.ID]
	if ok {
		delete(m.activeJobs, cam.ID)
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	defer func() { _ = os.RemoveAll(job.framesDir) }()

	if job.frameCount < 2 {
		m.logger.Info("skipping timelapse assembly (fewer than 2 frames)", "camera", cam.Slug, "frames", job.frameCount)
		return
	}

	now := time.Now().UTC()
	outMP4 := filepath.Join(job.framesDir, "timelapse.mp4")
	fps := cam.TimelapseConfig.OutputFPS
	if fps < 10 {
		fps = 24
	}
	if err := m.transcoder.AssembleTimelapse(ctx, job.framesDir, outMP4, fps, cam.Controls.DisplayRotationDeg()); err != nil {
		m.logger.Error("assemble timelapse failed", "camera", cam.Slug, "error", err)
		return
	}

	mp4File, err := os.Open(outMP4)
	if err != nil {
		m.logger.Error("open assembled timelapse", "error", err)
		return
	}
	st, err := mp4File.Stat()
	if err != nil {
		_ = mp4File.Close()
		return
	}

	id := uuid.NewString()
	objKey, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindTimelapses, now, id+".mp4")
	if err != nil {
		_ = mp4File.Close()
		return
	}
	if err := m.mediaStore.Put(ctx, objKey, mp4File, st.Size(), "video/mp4"); err != nil {
		_ = mp4File.Close()
		m.logger.Error("upload timelapse mp4 failed", "error", err)
		return
	}
	_ = mp4File.Close()

	// Upload final frame as poster thumbnail (2nd and final OCI PUT for the whole print!)
	thumbKey := ""
	lastFramePath := filepath.Join(job.framesDir, fmt.Sprintf("frame_%06d.jpg", job.frameCount))
	if posterBytes, err := os.ReadFile(lastFramePath); err == nil {
		if tk, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindTimelapses, now, id+".jpg"); err == nil {
			if err := m.mediaStore.Put(ctx, tk, bytes.NewReader(posterBytes), int64(len(posterBytes)), "image/jpeg"); err == nil {
				thumbKey = tk
			}
		}
	}

	durationSec := max(job.frameCount/fps, 1)
	item, err := m.store.CreateMediaItem(ctx, store.MediaItem{
		ID:          id,
		CameraID:    cam.ID,
		Kind:        "timelapse",
		Title:       fmt.Sprintf("%s (%s)", job.title, outcome),
		ObjectKey:   objKey,
		ThumbKey:    thumbKey,
		ContentType: "video/mp4",
		SizeBytes:   st.Size(),
		DurationSec: durationSec,
		MetaJSON:    fmt.Sprintf(`{"frames":%d,"fps":%d}`, job.frameCount, fps),
		CreatedAt:   now,
	})
	if err != nil {
		_ = m.mediaStore.Delete(ctx, objKey)
		if thumbKey != "" {
			_ = m.mediaStore.Delete(ctx, thumbKey)
		}
		return
	}

	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      "media_created",
		CameraID:  cam.ID,
		Timestamp: now,
		Payload:   item,
	})
	m.EnforceQuota(ctx)
}

// RunStagingWatcher reconciles completed MediaMTX fMP4 segments in /data/staging/recordings
// on startup and periodically, uploading them to MediaStore and removing staged files.
func (m *Manager) RunStagingWatcher(ctx context.Context) {
	m.ScanStagingRecordings(ctx)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.ScanStagingRecordings(ctx)
		}
	}
}

// ScanStagingRecordings scans <stagingDir>/recordings/<streamPath>/*.mp4 and uploads quiescent segments.
func (m *Manager) ScanStagingRecordings(ctx context.Context) {
	recRoot := filepath.Join(m.stagingDir, "recordings")
	pathDirs, err := os.ReadDir(recRoot)
	if err != nil {
		return
	}
	now := time.Now()

	for _, dirEntry := range pathDirs {
		if !dirEntry.IsDir() {
			continue
		}
		streamPath := dirEntry.Name()
		slug := strings.TrimPrefix(streamPath, "cam_")
		cam, err := m.store.GetCameraBySlug(ctx, slug)
		if err != nil {
			continue
		}

		segDir := filepath.Join(recRoot, streamPath)
		files, err := os.ReadDir(segDir)
		if err != nil {
			continue
		}

		mp4s := make([]string, 0, len(files))
		for _, f := range files {
			if !f.IsDir() && strings.HasSuffix(strings.ToLower(f.Name()), ".mp4") {
				mp4s = append(mp4s, filepath.Join(segDir, f.Name()))
			}
		}
		sort.Strings(mp4s)

		for _, fullPath := range mp4s {
			st, err := os.Stat(fullPath)
			if err != nil || st.Size() == 0 {
				continue
			}
			// Wait until MediaMTX stops writing to the segment.
			if now.Sub(st.ModTime()) < m.quiesceAge {
				continue
			}
			if !m.claimUpload(fullPath) {
				continue
			}
			m.uploadStagedRecording(ctx, cam, fullPath)
			m.releaseUpload(fullPath)
		}
	}
}

func (m *Manager) uploadStagedRecording(ctx context.Context, cam store.Camera, srcPath string) {
	uploadPath := srcPath
	if rot := cam.Controls.DisplayRotationDeg(); rot == 90 || rot == 270 {
		rotPath := srcPath + ".rot.mp4"
		if err := m.transcoder.ApplyRotationMetadata(ctx, srcPath, rotPath, rot); err == nil {
			uploadPath = rotPath
			defer func() { _ = os.Remove(rotPath) }()
		}
	}

	f, err := os.Open(uploadPath)
	if err != nil {
		return
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return
	}

	now := time.Now().UTC()
	id := uuid.NewString()
	objKey, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindRecordings, now, id+".mp4")
	if err != nil {
		_ = f.Close()
		return
	}

	if err := m.mediaStore.Put(ctx, objKey, f, st.Size(), "video/mp4"); err != nil {
		_ = f.Close()
		m.logger.Warn("upload staged recording failed (will retry)", "file", srcPath, "error", err)
		return
	}
	_ = f.Close()

	thumbKey := ""
	thumbTmp := srcPath + ".thumb.jpg"
	if err := m.transcoder.GenerateThumbnail(ctx, uploadPath, thumbTmp); err == nil {
		if tb, err := os.ReadFile(thumbTmp); err == nil {
			if tk, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindRecordings, now, id+".jpg"); err == nil {
				if err := m.mediaStore.Put(ctx, tk, bytes.NewReader(tb), int64(len(tb)), "image/jpeg"); err == nil {
					thumbKey = tk
				}
			}
		}
		_ = os.Remove(thumbTmp)
	}

	item, err := m.store.CreateMediaItem(ctx, store.MediaItem{
		ID:          id,
		CameraID:    cam.ID,
		Kind:        "recording",
		Title:       fmt.Sprintf("Clip %s", now.Format("2006-01-02 15:04")),
		ObjectKey:   objKey,
		ThumbKey:    thumbKey,
		ContentType: "video/mp4",
		SizeBytes:   st.Size(),
		CreatedAt:   now,
	})
	if err != nil {
		_ = m.mediaStore.Delete(ctx, objKey)
		if thumbKey != "" {
			_ = m.mediaStore.Delete(ctx, thumbKey)
		}
		return
	}

	// Delete local staging file immediately after durable Object Storage commit.
	_ = os.Remove(srcPath)

	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      "media_created",
		CameraID:  cam.ID,
		Timestamp: now,
		Payload:   item,
	})
	m.EnforceQuota(ctx)
}

// DeleteMedia removes both the remote object(s) in MediaStore and the SQLite metadata row.
func (m *Manager) DeleteMedia(ctx context.Context, id string) error {
	item, err := m.store.GetMediaItem(ctx, id)
	if err != nil {
		return err
	}
	if err := m.mediaStore.Delete(ctx, item.ObjectKey); err != nil {
		return fmt.Errorf("delete object %q: %w", item.ObjectKey, err)
	}
	if item.ThumbKey != "" && item.ThumbKey != item.ObjectKey {
		_ = m.mediaStore.Delete(ctx, item.ThumbKey)
	}
	if err := m.store.DeleteMediaItem(ctx, id); err != nil {
		return err
	}
	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      "media_deleted",
		CameraID:  item.CameraID,
		Timestamp: time.Now().UTC(),
		Payload:   map[string]string{"id": id},
	})
	return nil
}

// EnforceQuota prunes oldest non-pinned media items until TotalMediaBytes <= QuotaBytes.
func (m *Manager) EnforceQuota(ctx context.Context) {
	total, err := m.store.TotalMediaBytes(ctx)
	if err != nil {
		return
	}

	if m.alerts != nil && total > (m.quotaBytes*9)/10 {
		_, _ = m.alerts.Fire(ctx, "", "quota_warn", "quota_warn",
			fmt.Sprintf("Object Storage usage reached %.2f GB of %.2f GB quota", float64(total)/(1<<30), float64(m.quotaBytes)/(1<<30)),
			6*time.Hour,
		)
	}

	for total > m.quotaBytes {
		candidates, err := m.store.ListUnpinnedOldest(ctx, 20)
		if err != nil || len(candidates) == 0 {
			break
		}
		deletedAny := false
		for _, item := range candidates {
			if total <= m.quotaBytes {
				break
			}
			if err := m.DeleteMedia(ctx, item.ID); err != nil {
				m.logger.Warn("quota prune delete failed", "id", item.ID, "error", err)
				continue
			}
			total -= item.SizeBytes
			deletedAny = true
		}
		if !deletedAny {
			break
		}
	}
}

// RunDailyBackup creates a consistent zstd-compressed SQLite backup and uploads it to MediaStore.
func (m *Manager) RunDailyBackup(ctx context.Context) error {
	now := time.Now().UTC()
	tmpPath := filepath.Join(m.stagingDir, fmt.Sprintf("backup-%d.db.zst", now.UnixNano()))
	defer func() { _ = os.Remove(tmpPath) }()

	size, err := m.store.BackupZstd(ctx, tmpPath)
	if err != nil {
		return err
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	key := storage.BuildBackupKey(m.keyPrefix, now)
	if err := m.mediaStore.Put(ctx, key, f, size, "application/zstd"); err != nil {
		return fmt.Errorf("upload sqlite backup %q: %w", key, err)
	}
	m.logger.Info("uploaded daily SQLite backup", "key", key, "size_bytes", size)
	return nil
}

func (m *Manager) internalRTSPURL(streamPath string) string {
	u, err := url.Parse(m.rtspBaseURL)
	if err != nil {
		return m.rtspBaseURL + "/" + streamPath
	}
	if m.internalMTXToken != "" {
		u.User = url.UserPassword("internal", m.internalMTXToken)
	}
	u.Path = "/" + strings.TrimLeft(streamPath, "/")
	return u.String()
}

func (m *Manager) claimUpload(path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploadingFiles[path] {
		return false
	}
	m.uploadingFiles[path] = true
	return true
}

func (m *Manager) releaseUpload(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.uploadingFiles, path)
}
