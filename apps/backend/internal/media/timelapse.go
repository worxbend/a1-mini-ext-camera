package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// ErrNoActiveTimelapse is returned when stopping a timelapse for a camera with no active job.
var ErrNoActiveTimelapse = errors.New("no active timelapse for camera")

type timelapseMeta struct {
	JobID       string    `json:"job_id"`
	CameraID    string    `json:"camera_id"`
	CameraSlug  string    `json:"camera_slug"`
	Title       string    `json:"title"`
	TriggerMode string    `json:"trigger_mode"`
	IntervalSec int       `json:"interval_sec"`
	OutputFPS   int       `json:"output_fps"`
	Manual      bool      `json:"manual"`
	StartedAt   time.Time `json:"started_at"`
}

type timelapseJob struct {
	id            string
	camera        store.Camera
	title         string
	framesDir     string
	triggerMode   string
	intervalSec   int
	outputFPS     int
	manual        bool
	startedAt     time.Time
	lastCaptureAt *time.Time
	lastLayer     int
	frameCount    int
	cancel        context.CancelFunc

	writeMu sync.Mutex // serializes atomic frame writes per job
}

func (j *timelapseJob) statusSnapshot() protocol.TimelapseStatus {
	started := j.startedAt
	st := protocol.TimelapseStatus{
		CameraID:    j.camera.ID,
		Active:      true,
		JobID:       j.id,
		SubtaskName: j.title,
		TriggerMode: j.triggerMode,
		FrameCount:  j.frameCount,
		LastLayer:   j.lastLayer,
		OutputFPS:   j.outputFPS,
		StartedAt:   &started,
		Manual:      j.manual,
	}
	if j.lastCaptureAt != nil {
		t := *j.lastCaptureAt
		st.LastCaptureAt = &t
	}
	return st
}

// ActiveTimelapse returns the currently active timelapse status for camID, or nil if none.
func (m *Manager) ActiveTimelapse(camID string) *protocol.TimelapseStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.activeJobs[camID]
	if !ok {
		return nil
	}
	st := job.statusSnapshot()
	return &st
}

// StartManualTimelapse starts an operator-initiated timelapse job for cam.
func (m *Manager) StartManualTimelapse(_ context.Context, cam store.Camera, req protocol.StartTimelapseRequest) (protocol.TimelapseStatus, error) {
	if err := req.Validate(); err != nil {
		return protocol.TimelapseStatus{}, err
	}
	triggerMode := req.TriggerMode
	if triggerMode == "" {
		triggerMode = "interval"
	}
	intervalSec := req.IntervalSec
	if intervalSec == 0 {
		intervalSec = cam.TimelapseConfig.IntervalSec
	}
	outputFPS := req.OutputFPS
	if outputFPS == 0 {
		outputFPS = cam.TimelapseConfig.OutputFPS
	}
	job, err := m.startTimelapseJob(cam, req.Title, triggerMode, intervalSec, outputFPS, true)
	if err != nil {
		return protocol.TimelapseStatus{}, err
	}
	m.mu.Lock()
	st := job.statusSnapshot()
	m.mu.Unlock()
	return st, nil
}

// FinishManualTimelapse finishes (assembles & uploads) or discards the active timelapse for cam.
func (m *Manager) FinishManualTimelapse(ctx context.Context, cam store.Camera, discard bool) (*store.MediaItem, error) {
	m.mu.Lock()
	_, ok := m.activeJobs[cam.ID]
	m.mu.Unlock()
	if !ok {
		return nil, ErrNoActiveTimelapse
	}
	if discard {
		m.AbortCameraTimelapse(cam.ID)
		return nil, nil
	}
	return m.finishTimelapseJob(ctx, cam, "manual")
}

// AbortCameraTimelapse stops any active timelapse for camID and removes its staged frames.
func (m *Manager) AbortCameraTimelapse(camID string) {
	m.mu.Lock()
	job, ok := m.activeJobs[camID]
	if ok {
		delete(m.activeJobs, camID)
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	if job.cancel != nil {
		job.cancel()
	}
	job.writeMu.Lock()
	_ = os.RemoveAll(job.framesDir)
	job.writeMu.Unlock()

	m.broadcastTimelapseStatus(protocol.TimelapseStatus{
		CameraID: camID,
		Active:   false,
	})
}

// HandlePrintEvent drives automatic hybrid timelapses from Bambu Lab A1 mini lifecycle events.
func (m *Manager) HandlePrintEvent(ctx context.Context, ev hub.PrintEvent) {
	cam := ev.Camera
	if !cam.TimelapseConfig.Enabled {
		return
	}

	switch ev.Kind {
	case hub.PrintStarted:
		_, _ = m.startTimelapseJob(
			cam,
			ev.State.SubtaskName,
			cam.TimelapseConfig.TriggerMode,
			cam.TimelapseConfig.IntervalSec,
			cam.TimelapseConfig.OutputFPS,
			false,
		)
	case hub.LayerAdvanced:
		mode := cam.TimelapseConfig.Normalize().TriggerMode
		if mode == "interval" {
			return
		}
		m.captureTimelapseTick(ctx, cam, ev.State.LayerNum)
	case hub.PrintFinished, hub.PrintFailed:
		_, _ = m.finishTimelapseJob(ctx, cam, string(ev.Kind))
	}
}

func clampIntervalSec(sec int) int {
	if sec < 5 {
		return 5
	}
	if sec > 3600 {
		return 3600
	}
	return sec
}

func clampOutputFPS(fps int) int {
	if fps < 10 {
		return 24
	}
	if fps > 60 {
		return 60
	}
	return fps
}

func (m *Manager) startTimelapseJob(cam store.Camera, subtask, triggerMode string, intervalSec, outputFPS int, manual bool) (*timelapseJob, error) {
	jobID := uuid.NewString()
	framesDir := filepath.Join(m.stagingDir, "timelapses", jobID)
	if err := os.MkdirAll(framesDir, 0o750); err != nil {
		m.logger.Error("create timelapse staging dir failed", "error", err)
		return nil, err
	}

	title := strings.TrimSpace(subtask)
	if title == "" {
		if manual {
			title = fmt.Sprintf("Timelapse %s", time.Now().UTC().Format("2006-01-02 15:04"))
		} else {
			title = fmt.Sprintf("Print %s", time.Now().UTC().Format("2006-01-02 15:04"))
		}
	}

	if triggerMode == "" {
		triggerMode = "layer"
	}
	intervalSec = clampIntervalSec(intervalSec)
	outputFPS = clampOutputFPS(outputFPS)
	now := time.Now().UTC()

	meta := timelapseMeta{
		JobID:       jobID,
		CameraID:    cam.ID,
		CameraSlug:  cam.Slug,
		Title:       title,
		TriggerMode: triggerMode,
		IntervalSec: intervalSec,
		OutputFPS:   outputFPS,
		Manual:      manual,
		StartedAt:   now,
	}
	if err := writeJSONAtomic(filepath.Join(framesDir, "meta.json"), meta); err != nil {
		_ = os.RemoveAll(framesDir)
		m.logger.Error("write timelapse meta.json failed", "error", err)
		return nil, err
	}

	job := &timelapseJob{
		id:          jobID,
		camera:      cam,
		title:       title,
		framesDir:   framesDir,
		triggerMode: triggerMode,
		intervalSec: intervalSec,
		outputFPS:   outputFPS,
		manual:      manual,
		startedAt:   now,
	}

	var superseded *timelapseJob
	var tickCtx context.Context
	startTicker := false

	m.mu.Lock()
	if old, exists := m.activeJobs[cam.ID]; exists {
		superseded = old
	}
	if (triggerMode == "interval" || triggerMode == "both") && !m.shuttingDown {
		tickCtx, job.cancel = context.WithCancel(context.Background())
		m.wg.Add(1)
		startTicker = true
	}
	m.activeJobs[cam.ID] = job
	status := job.statusSnapshot()
	m.mu.Unlock()

	if superseded != nil {
		if superseded.cancel != nil {
			superseded.cancel()
		}
		superseded.writeMu.Lock()
		_ = os.RemoveAll(superseded.framesDir)
		superseded.writeMu.Unlock()
	}

	if startTicker {
		tickInterval := time.Duration(intervalSec) * m.intervalTickUnit
		go m.runTimelapseIntervalTicker(tickCtx, job, tickInterval)
	}

	m.broadcastTimelapseStatus(status)
	m.logger.Info("started timelapse staging",
		"camera", cam.Slug,
		"job_id", jobID,
		"title", title,
		"trigger_mode", triggerMode,
		"interval_sec", intervalSec,
		"manual", manual,
	)
	return job, nil
}

func (m *Manager) runTimelapseIntervalTicker(ctx context.Context, job *timelapseJob, interval time.Duration) {
	defer m.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.mu.Lock()
			cur, ok := m.activeJobs[job.camera.ID]
			active := ok && cur == job
			cam := job.camera
			layer := job.lastLayer
			m.mu.Unlock()
			if !active {
				return
			}
			// Refresh camera controls from store if available.
			if refreshed, err := m.store.GetCamera(ctx, cam.ID); err == nil {
				cam = refreshed
			}
			m.captureTimelapseForJob(ctx, cam, job.id, layer)
		}
	}
}

func (m *Manager) captureTimelapseTick(ctx context.Context, cam store.Camera, layerNum int) {
	m.mu.Lock()
	job, ok := m.activeJobs[cam.ID]
	m.mu.Unlock()
	if !ok {
		var err error
		job, err = m.startTimelapseJob(
			cam,
			"",
			cam.TimelapseConfig.TriggerMode,
			cam.TimelapseConfig.IntervalSec,
			cam.TimelapseConfig.OutputFPS,
			false,
		)
		if err != nil || job == nil {
			return
		}
	}
	m.captureTimelapseForJob(ctx, cam, job.id, layerNum)
}

func (m *Manager) captureTimelapseForJob(ctx context.Context, cam store.Camera, jobID string, layerNum int) {
	if !m.hub.IsOnline(cam.ID) {
		return
	}
	// Single-CSI-owner rule: extract on OCI if streaming, capture on Pi if idle.
	if m.hub.IsStreaming(cam.ID) {
		jpegBytes, err := m.transcoder.ExtractRTSPFrame(ctx, m.internalRTSPURL(cam.StreamPath()))
		if err != nil {
			m.logger.Warn("active-stream timelapse frame extract failed", "camera", cam.Slug, "error", err)
			return
		}
		if err := m.stageTimelapseFrame(cam, jobID, layerNum, jpegBytes); err != nil {
			m.logger.Warn("stage timelapse frame failed", "camera", cam.Slug, "error", err)
		}
		return
	}

	tok := m.tokens.MintUploadToken(cam.ID, "timelapse", jobID, layerNum, 30*time.Second)
	_ = m.hub.SendCommand(cam.ID, protocol.TypeCaptureFrame, protocol.CaptureFrameCommand{
		Reason:      "timelapse",
		PrintJobID:  jobID,
		LayerNum:    layerNum,
		Controls:    cam.Controls,
		UploadToken: tok,
	})
}

func (m *Manager) stageTimelapseFrame(cam store.Camera, jobID string, layerNum int, jpegBytes []byte) error {
	if len(jpegBytes) == 0 {
		return errors.New("empty timelapse frame")
	}

	m.mu.Lock()
	job, ok := m.activeJobs[cam.ID]
	if !ok || (jobID != "" && job.id != jobID) {
		m.mu.Unlock()
		return errors.New("no matching active timelapse job")
	}
	m.mu.Unlock()

	job.writeMu.Lock()
	defer job.writeMu.Unlock()

	m.mu.Lock()
	if cur, exists := m.activeJobs[cam.ID]; !exists || cur != job {
		m.mu.Unlock()
		return errors.New("timelapse job no longer active")
	}
	nextIdx := job.frameCount + 1
	framesDir := job.framesDir
	m.mu.Unlock()

	finalPath := filepath.Join(framesDir, fmt.Sprintf("frame_%06d.jpg", nextIdx))
	if err := writeFileAtomic(finalPath, jpegBytes); err != nil {
		return err
	}

	now := time.Now().UTC()
	m.mu.Lock()
	job.frameCount = nextIdx
	job.lastCaptureAt = &now
	if layerNum > job.lastLayer {
		job.lastLayer = layerNum
	}
	status := job.statusSnapshot()
	m.mu.Unlock()

	m.broadcastTimelapseStatus(status)
	return nil
}

func (m *Manager) finishTimelapseJob(ctx context.Context, cam store.Camera, outcome string) (*store.MediaItem, error) {
	m.mu.Lock()
	job, ok := m.activeJobs[cam.ID]
	if ok {
		delete(m.activeJobs, cam.ID)
	}
	tracked := false
	if ok && !m.shuttingDown {
		m.wg.Add(1)
		tracked = true
	}
	m.mu.Unlock()
	if !ok {
		return nil, nil
	}
	if tracked {
		defer m.wg.Done()
	}

	if job.cancel != nil {
		job.cancel()
	}

	m.broadcastTimelapseStatus(protocol.TimelapseStatus{
		CameraID: cam.ID,
		Active:   false,
	})

	// Wait for any in-flight atomic frame write to complete before reading final count.
	job.writeMu.Lock()
	frameCount := job.frameCount
	framesDir := job.framesDir
	title := job.title
	fps := job.outputFPS
	job.writeMu.Unlock()

	if frameCount < 2 {
		m.logger.Info("skipping timelapse assembly (fewer than 2 frames)", "camera", cam.Slug, "frames", frameCount)
		_ = os.RemoveAll(framesDir)
		return nil, nil
	}

	return m.assembleAndStoreTimelapse(ctx, cam, framesDir, title, outcome, frameCount, fps)
}

func (m *Manager) assembleAndStoreTimelapse(
	ctx context.Context,
	cam store.Camera,
	framesDir, title, outcome string,
	frameCount, fps int,
) (*store.MediaItem, error) {
	fps = clampOutputFPS(fps)
	now := time.Now().UTC()

	tmpDir, err := m.tmpDir()
	if err != nil {
		m.logger.Error("create tmp dir for timelapse failed", "camera", cam.Slug, "error", err)
		return nil, err
	}
	id := uuid.NewString()
	outMP4 := filepath.Join(tmpDir, fmt.Sprintf("timelapse-%s.mp4", id))
	defer func() { _ = os.Remove(outMP4) }()

	if err := m.transcoder.AssembleTimelapse(ctx, framesDir, outMP4, fps, cam.Controls.DisplayRotationDeg()); err != nil {
		m.logger.Error("assemble timelapse failed (preserving frames for recovery)", "camera", cam.Slug, "error", err)
		return nil, err
	}

	mp4File, err := os.Open(outMP4)
	if err != nil {
		m.logger.Error("open assembled timelapse", "error", err)
		return nil, err
	}
	st, err := mp4File.Stat()
	if err != nil {
		_ = mp4File.Close()
		return nil, err
	}

	objKey, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindTimelapses, now, id+".mp4")
	if err != nil {
		_ = mp4File.Close()
		return nil, err
	}
	if err := m.mediaStore.Put(ctx, objKey, mp4File, st.Size(), "video/mp4"); err != nil {
		_ = mp4File.Close()
		m.logger.Error("upload timelapse mp4 failed (preserving frames for recovery)", "error", err)
		return nil, err
	}
	_ = mp4File.Close()

	// Upload final frame as poster thumbnail (2nd and final OCI PUT for the whole timelapse).
	thumbKey := ""
	lastFramePath := filepath.Join(framesDir, fmt.Sprintf("frame_%06d.jpg", frameCount))
	if posterBytes, err := os.ReadFile(lastFramePath); err == nil && len(posterBytes) > 0 {
		if tk, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindTimelapses, now, id+".jpg"); err == nil {
			if err := m.mediaStore.Put(ctx, tk, bytes.NewReader(posterBytes), int64(len(posterBytes)), "image/jpeg"); err == nil {
				thumbKey = tk
			}
		}
	}

	metaBytes, _ := json.Marshal(protocol.MediaMeta{
		DisplayRotationDeg: cam.Controls.DisplayRotationDeg(),
		Frames:             frameCount,
		FPS:                fps,
	})

	durationSec := max(frameCount/fps, 1)
	item, err := m.store.CreateMediaItem(ctx, store.MediaItem{
		ID:          id,
		CameraID:    cam.ID,
		Kind:        "timelapse",
		Title:       fmt.Sprintf("%s (%s)", title, outcome),
		ObjectKey:   objKey,
		ThumbKey:    thumbKey,
		ContentType: "video/mp4",
		SizeBytes:   st.Size(),
		DurationSec: durationSec,
		MetaJSON:    string(metaBytes),
		CreatedAt:   now,
	})
	if err != nil {
		_ = m.mediaStore.Delete(ctx, objKey)
		if thumbKey != "" {
			_ = m.mediaStore.Delete(ctx, thumbKey)
		}
		return nil, err
	}

	// Only remove staged frames after durable MediaStore.Put + SQLite commit succeed.
	_ = os.RemoveAll(framesDir)

	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      protocol.BrowserEventMediaCreated,
		CameraID:  cam.ID,
		Timestamp: now,
		Payload:   item,
	})
	m.EnforceQuota(ctx)
	return &item, nil
}

// ReconcileOrphanedTimelapses recovers staged timelapse directories left on disk after a crash or upload failure.
func (m *Manager) ReconcileOrphanedTimelapses(ctx context.Context) {
	tlRoot := filepath.Join(m.stagingDir, "timelapses")
	entries, err := os.ReadDir(tlRoot)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() {
			continue
		}
		jobID := entry.Name()
		if m.isJobActive(jobID) {
			continue
		}

		framesDir := filepath.Join(tlRoot, jobID)
		metaBytes, err := os.ReadFile(filepath.Join(framesDir, "meta.json"))
		if err != nil {
			_ = os.RemoveAll(framesDir)
			continue
		}
		var meta timelapseMeta
		if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.CameraID == "" {
			_ = os.RemoveAll(framesDir)
			continue
		}

		cam, err := m.store.GetCamera(ctx, meta.CameraID)
		if errors.Is(err, store.ErrNotFound) {
			_ = os.RemoveAll(framesDir)
			continue
		}
		if err != nil {
			continue
		}

		frameCount := countStagedFrames(framesDir)
		if frameCount < 2 {
			_ = os.RemoveAll(framesDir)
			continue
		}

		if !m.beginWork() {
			return
		}
		_, err = m.assembleAndStoreTimelapse(ctx, cam, framesDir, meta.Title, "recovered", frameCount, meta.OutputFPS)
		m.wg.Done()
		if err != nil {
			m.logger.Warn("reconcile orphaned timelapse failed; will retry next startup", "job_id", jobID, "error", err)
		}
	}
}

func (m *Manager) isJobActive(jobID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, job := range m.activeJobs {
		if job.id == jobID {
			return true
		}
	}
	return false
}

func countStagedFrames(framesDir string) int {
	entries, err := os.ReadDir(framesDir)
	if err != nil {
		return 0
	}
	var frames []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "frame_") && strings.HasSuffix(name, ".jpg") {
			frames = append(frames, name)
		}
	}
	sort.Strings(frames)
	return len(frames)
}

func (m *Manager) broadcastTimelapseStatus(st protocol.TimelapseStatus) {
	if m.hub == nil {
		return
	}
	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      protocol.BrowserEventTimelapseStatus,
		CameraID:  st.CameraID,
		Timestamp: time.Now().UTC(),
		Payload:   st,
	})
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
