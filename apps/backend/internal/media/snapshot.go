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
	if !m.hub.IsOnline(cam.ID) {
		return store.MediaItem{}, errors.New("camera is offline")
	}

	if m.hub.IsStreaming(cam.ID) {
		return m.captureSnapshotFromRTSP(ctx, cam)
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
	case <-ctx.Done():
		return store.MediaItem{}, ctx.Err()
	case <-timer.C:
		return store.MediaItem{}, errors.New("timed out waiting for edge snapshot upload")
	case res := <-ps.ch:
		if res.busyStreaming {
			return m.captureSnapshotFromRTSP(ctx, cam)
		}
		return res.item, res.err
	}
}

// HandleFrameResult resolves a pending snapshot wait immediately when the edge agent reports
// busy_streaming (triggering instant RTSP fallback) or an error (failing fast).
func (m *Manager) HandleFrameResult(requestID string, res protocol.FrameResultPayload) {
	if requestID == "" || res.Status == protocol.FrameResultUploaded {
		return
	}
	ps := m.popPendingByReqID(requestID)
	if ps == nil {
		return
	}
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
			return
		}
		if ps := m.popPendingByToken(uploadToken); ps != nil {
			select {
			case ps.ch <- snapshotResult{item: item, err: err}:
			default:
			}
		}
	}

	if len(jpegBytes) == 0 {
		err := errors.New("empty frame upload")
		notifyPending(store.MediaItem{}, err)
		return store.MediaItem{}, err
	}
	cam, err := m.store.GetCamera(ctx, tok.CameraID)
	if err != nil {
		notifyPending(store.MediaItem{}, err)
		return store.MediaItem{}, err
	}

	if tok.Reason == "timelapse" {
		if err := m.stageTimelapseFrame(cam, tok.PrintJobID, tok.LayerNum, jpegBytes); err != nil {
			return store.MediaItem{}, err
		}
		return store.MediaItem{}, nil
	}

	item, err := m.saveSnapshotBytes(ctx, cam, jpegBytes, fmt.Sprintf("Snapshot %s", time.Now().UTC().Format("2006-01-02 15:04:05")))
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
