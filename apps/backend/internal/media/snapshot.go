package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	pendingTLFrameTTL  = 60 * time.Second
	maxPendingTLFrames = 128
)

type snapshotResult struct {
	item          store.MediaItem
	err           error
	busyStreaming bool
}

type pendingSnap struct {
	uploadToken string
	requestID   string
	ch          chan snapshotResult
}

type pendingTLFrame struct {
	uploadToken string
	requestID   string
	cameraID    string
	jobID       string
	layerNum    int
	expiresAt   time.Time
}

func (m *Manager) pruneExpiredPendingTLLocked(now time.Time) {
	for reqID, pt := range m.pendingTLByReqID {
		if now.After(pt.expiresAt) {
			delete(m.pendingTLByReqID, reqID)
			if cur, ok := m.pendingTLByToken[pt.uploadToken]; ok && cur == pt {
				delete(m.pendingTLByToken, pt.uploadToken)
			}
		}
	}
}

func (m *Manager) registerPendingTLFrame(uploadToken, requestID, cameraID, jobID string, layerNum int) *pendingTLFrame {
	now := time.Now()
	pt := &pendingTLFrame{
		uploadToken: uploadToken,
		requestID:   requestID,
		cameraID:    cameraID,
		jobID:       jobID,
		layerNum:    layerNum,
		expiresAt:   now.Add(pendingTLFrameTTL),
	}
	m.mu.Lock()
	m.pruneExpiredPendingTLLocked(now)
	if len(m.pendingTLByReqID) >= maxPendingTLFrames {
		var oldest *pendingTLFrame
		for _, cand := range m.pendingTLByReqID {
			if oldest == nil || cand.expiresAt.Before(oldest.expiresAt) {
				oldest = cand
			}
		}
		if oldest != nil {
			delete(m.pendingTLByReqID, oldest.requestID)
			if cur, ok := m.pendingTLByToken[oldest.uploadToken]; ok && cur == oldest {
				delete(m.pendingTLByToken, oldest.uploadToken)
			}
		}
	}
	m.pendingTLByReqID[requestID] = pt
	m.pendingTLByToken[uploadToken] = pt
	m.mu.Unlock()
	return pt
}

func (m *Manager) removePendingTLFrame(pt *pendingTLFrame) {
	if pt == nil {
		return
	}
	m.mu.Lock()
	if cur, ok := m.pendingTLByReqID[pt.requestID]; ok && cur == pt {
		delete(m.pendingTLByReqID, pt.requestID)
	}
	if cur, ok := m.pendingTLByToken[pt.uploadToken]; ok && cur == pt {
		delete(m.pendingTLByToken, pt.uploadToken)
	}
	m.mu.Unlock()
}

func (m *Manager) popPendingTLByReqID(requestID string) *pendingTLFrame {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredPendingTLLocked(now)
	pt, ok := m.pendingTLByReqID[requestID]
	if !ok {
		return nil
	}
	delete(m.pendingTLByReqID, pt.requestID)
	if cur, ok := m.pendingTLByToken[pt.uploadToken]; ok && cur == pt {
		delete(m.pendingTLByToken, pt.uploadToken)
	}
	return pt
}

func (m *Manager) popPendingTLByToken(uploadToken string) *pendingTLFrame {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredPendingTLLocked(now)
	pt, ok := m.pendingTLByToken[uploadToken]
	if !ok {
		return nil
	}
	delete(m.pendingTLByToken, pt.uploadToken)
	if cur, ok := m.pendingTLByReqID[pt.requestID]; ok && cur == pt {
		delete(m.pendingTLByReqID, pt.requestID)
	}
	return pt
}

func (m *Manager) registerPendingSnap(uploadToken, requestID string) *pendingSnap {
	ps := &pendingSnap{
		uploadToken: uploadToken,
		requestID:   requestID,
		ch:          make(chan snapshotResult, 1),
	}
	m.mu.Lock()
	m.pendingByToken[uploadToken] = ps
	m.pendingByReqID[requestID] = ps
	m.mu.Unlock()
	return ps
}

func (m *Manager) removePendingSnap(ps *pendingSnap) {
	m.mu.Lock()
	if cur, ok := m.pendingByToken[ps.uploadToken]; ok && cur == ps {
		delete(m.pendingByToken, ps.uploadToken)
	}
	if cur, ok := m.pendingByReqID[ps.requestID]; ok && cur == ps {
		delete(m.pendingByReqID, ps.requestID)
	}
	m.mu.Unlock()
}

func (m *Manager) popPendingByToken(uploadToken string) *pendingSnap {
	m.mu.Lock()
	defer m.mu.Unlock()
	ps, ok := m.pendingByToken[uploadToken]
	if !ok {
		return nil
	}
	delete(m.pendingByToken, ps.uploadToken)
	if cur, ok := m.pendingByReqID[ps.requestID]; ok && cur == ps {
		delete(m.pendingByReqID, ps.requestID)
	}
	return ps
}

func (m *Manager) popPendingByReqID(requestID string) *pendingSnap {
	m.mu.Lock()
	defer m.mu.Unlock()
	ps, ok := m.pendingByReqID[requestID]
	if !ok {
		return nil
	}
	delete(m.pendingByReqID, ps.requestID)
	if cur, ok := m.pendingByToken[ps.uploadToken]; ok && cur == ps {
		delete(m.pendingByToken, ps.uploadToken)
	}
	return ps
}

// CaptureSnapshot grabs a JPEG respecting the Single-CSI-Owner rule:
//   - streaming active -> extract directly from internal MediaMTX RTSP via ffmpeg
//   - camera idle -> request rpicam-still capture over WSS and await HTTPS frame upload
func (m *Manager) CaptureSnapshot(ctx context.Context, cam store.Camera) (store.MediaItem, error) {
	if !m.beginWork() {
		return store.MediaItem{}, errors.New("media manager is shutting down")
	}
	defer m.wg.Done()

	workCtx, cancelWork := m.bindWorkContext(ctx)
	defer cancelWork()

	if !m.hub.IsOnline(cam.ID) {
		return store.MediaItem{}, errors.New("camera is offline")
	}

	if m.hub.IsStreaming(cam.ID) {
		return m.captureSnapshotFromRTSP(workCtx, cam)
	}

	uploadToken := m.tokens.MintUploadToken(cam.ID, "snapshot", "", 0, 30*time.Second)
	requestID := uuid.NewString()
	ps := m.registerPendingSnap(uploadToken, requestID)
	defer m.removePendingSnap(ps)

	err := m.hub.SendCommandWithID(cam.ID, protocol.TypeCaptureFrame, requestID, protocol.CaptureFrameCommand{
		Reason:      "snapshot",
		Controls:    cam.Controls,
		UploadToken: uploadToken,
	})
	if err != nil {
		return store.MediaItem{}, err
	}

	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()

	select {
	case <-workCtx.Done():
		return store.MediaItem{}, workCtx.Err()
	case <-timer.C:
		return store.MediaItem{}, errors.New("timed out waiting for edge snapshot upload")
	case res := <-ps.ch:
		if res.busyStreaming {
			return m.captureSnapshotFromRTSP(workCtx, cam)
		}
		return res.item, res.err
	}
}

// HandleFrameResult resolves a pending snapshot wait or pending idle timelapse frame capture
// immediately when the edge agent reports busy_streaming (triggering instant RTSP fallback)
// or an error (failing fast and cleaning up pending state).
func (m *Manager) HandleFrameResult(requestID string, res protocol.FrameResultPayload) {
	if requestID == "" {
		return
	}
	if res.Status == protocol.FrameResultUploaded {
		_ = m.popPendingTLByReqID(requestID)
		return
	}
	if ps := m.popPendingByReqID(requestID); ps != nil {
		var sr snapshotResult
		if res.Status == protocol.FrameResultBusyStreaming {
			sr = snapshotResult{busyStreaming: true, err: errors.New("busy_streaming")}
		} else {
			detail := strings.TrimSpace(res.Detail)
			if detail == "" {
				detail = string(res.Status)
			}
			sr = snapshotResult{err: fmt.Errorf("edge snapshot failed: %s", detail)}
		}
		select {
		case ps.ch <- sr:
		default:
		}
		return
	}

	pt := m.popPendingTLByReqID(requestID)
	if pt == nil {
		return
	}
	if res.Status != protocol.FrameResultBusyStreaming {
		detail := strings.TrimSpace(res.Detail)
		if detail == "" {
			detail = string(res.Status)
		}
		m.logger.Warn("edge timelapse frame capture failed",
			"camera_id", pt.cameraID,
			"job_id", pt.jobID,
			"detail", detail,
		)
		return
	}
	if !m.beginWork() {
		return
	}
	go func() {
		defer m.wg.Done()
		m.fallbackTimelapseFrameFromRTSP(m.workCtx, pt.cameraID, pt.jobID, pt.layerNum)
	}()
}

func (m *Manager) captureSnapshotFromRTSP(ctx context.Context, cam store.Camera) (store.MediaItem, error) {
	rtspURL := m.internalRTSPURL(cam.StreamPath())
	jpegBytes, err := m.transcoder.ExtractRTSPFrame(ctx, rtspURL)
	if err != nil {
		return store.MediaItem{}, fmt.Errorf("extract active-stream snapshot: %w", err)
	}
	if len(jpegBytes) == 0 {
		return store.MediaItem{}, errors.New("extract active-stream snapshot: empty frame")
	}
	return m.saveSnapshotBytes(ctx, cam, jpegBytes, fmt.Sprintf("Snapshot %s", time.Now().UTC().Format("2006-01-02 15:04:05")))
}

// HandleUploadedFrame stores an uploaded JPEG from an idle Pi agent (snapshot or timelapse frame).
func (m *Manager) HandleUploadedFrame(ctx context.Context, uploadToken string, tok auth.ScopedToken, jpegBytes []byte) (store.MediaItem, error) {
	notifyPending := func(item store.MediaItem, err error) {
		if tok.Reason == "timelapse" {
			_ = m.popPendingTLByToken(uploadToken)
			return
		}
		if ps := m.popPendingByToken(uploadToken); ps != nil {
			select {
			case ps.ch <- snapshotResult{item: item, err: err}:
			default:
			}
		}
	}

	if !m.beginWork() {
		err := errors.New("media manager is shutting down")
		notifyPending(store.MediaItem{}, err)
		return store.MediaItem{}, err
	}
	defer m.wg.Done()

	workCtx, cancelWork := m.bindWorkContext(ctx)
	defer cancelWork()

	if len(jpegBytes) == 0 {
		err := errors.New("empty frame upload")
		notifyPending(store.MediaItem{}, err)
		return store.MediaItem{}, err
	}
	cam, err := m.store.GetCamera(workCtx, tok.CameraID)
	if err != nil {
		notifyPending(store.MediaItem{}, err)
		return store.MediaItem{}, err
	}

	if tok.Reason == "timelapse" {
		_ = m.popPendingTLByToken(uploadToken)
		if err := m.stageTimelapseFrame(cam, tok.PrintJobID, tok.LayerNum, jpegBytes); err != nil {
			return store.MediaItem{}, err
		}
		return store.MediaItem{}, nil
	}

	item, err := m.saveSnapshotBytes(workCtx, cam, jpegBytes, fmt.Sprintf("Snapshot %s", time.Now().UTC().Format("2006-01-02 15:04:05")))
	notifyPending(item, err)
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

	metaJSON := "{}"
	if rot := cam.Controls.DisplayRotationDeg(); rot != 0 {
		if b, mErr := json.Marshal(protocol.MediaMeta{DisplayRotationDeg: rot}); mErr == nil {
			metaJSON = string(b)
		}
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
		MetaJSON:    metaJSON,
		CreatedAt:   now,
	})
	if err != nil {
		m.rollbackDeleteObject(ctx, objKey)
		return store.MediaItem{}, err
	}

	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      protocol.BrowserEventMediaCreated,
		CameraID:  cam.ID,
		Timestamp: now,
		Payload:   item,
	})
	m.triggerAsyncQuota()
	return item, nil
}
