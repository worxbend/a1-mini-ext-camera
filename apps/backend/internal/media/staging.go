package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// RunStagingWatcher reconciles orphaned timelapses on startup and periodically,
// and uploads completed MediaMTX fMP4 segments in <stagingDir>/recordings
// to MediaStore, deleting staged files immediately.
func (m *Manager) RunStagingWatcher(ctx context.Context) {
	m.reconcileOrphanedTimelapses(ctx, m.workCtx)
	m.scanStagingRecordings(ctx, m.workCtx)

	scanTicker := time.NewTicker(5 * time.Second)
	defer scanTicker.Stop()
	reconcileTicker := time.NewTicker(reconcileOrphanEvery)
	defer reconcileTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-scanTicker.C:
			m.scanStagingRecordings(ctx, m.workCtx)
		case <-reconcileTicker.C:
			m.reconcileOrphanedTimelapses(ctx, m.workCtx)
		}
	}
}

// SweepStagingTmp removes leftover crash temporary files from <stagingDir>/tmp.
// Call synchronously at startup before launching background goroutines or serving HTTP requests.
func (m *Manager) SweepStagingTmp() {
	tmpRoot := filepath.Join(m.stagingDir, "tmp")
	entries, err := os.ReadDir(tmpRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		_ = os.RemoveAll(filepath.Join(tmpRoot, entry.Name()))
	}
}

// ScanStagingRecordings scans <stagingDir>/recordings/<streamPath>/*.mp4 and uploads quiescent segments.
func (m *Manager) ScanStagingRecordings(ctx context.Context) {
	m.scanStagingRecordings(ctx, ctx)
}

func (m *Manager) scanStagingRecordings(loopCtx, workCtx context.Context) {
	recRoot := filepath.Join(m.stagingDir, "recordings")
	pathDirs, err := os.ReadDir(recRoot)
	if err != nil {
		return
	}
	now := time.Now()

	for _, dirEntry := range pathDirs {
		if loopCtx.Err() != nil {
			return
		}
		if !dirEntry.IsDir() || strings.HasPrefix(dirEntry.Name(), ".") {
			continue
		}
		streamPath := dirEntry.Name()
		slug := strings.TrimPrefix(streamPath, "cam_")
		cam, err := m.store.GetCameraBySlug(loopCtx, slug)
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
			if f.IsDir() {
				continue
			}
			name := f.Name()
			if isStagingTempFile(name) {
				continue
			}
			if strings.HasSuffix(strings.ToLower(name), ".mp4") {
				mp4s = append(mp4s, filepath.Join(segDir, name))
			}
		}
		sort.Strings(mp4s)

		for _, fullPath := range mp4s {
			if loopCtx.Err() != nil {
				return
			}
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
			if !m.beginWork() {
				m.releaseUpload(fullPath)
				return
			}
			m.uploadStagedRecording(workCtx, cam, fullPath)
			m.wg.Done()
			m.releaseUpload(fullPath)
		}
	}
}

func isStagingTempFile(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	return strings.Contains(lower, ".tmp") ||
		strings.Contains(lower, ".part") ||
		strings.HasSuffix(lower, ".rot.mp4")
}

func (m *Manager) uploadStagedRecording(ctx context.Context, cam store.Camera, srcPath string) {
	tmpDir, err := m.tmpDir()
	if err != nil {
		m.logger.Warn("create staging tmp dir failed", "error", err)
		return
	}

	uploadPath := srcPath
	if rot := cam.Controls.DisplayRotationDeg(); rot == 90 || rot == 270 {
		rotPath := filepath.Join(tmpDir, fmt.Sprintf("rot-%s.mp4", uuid.NewString()))
		defer func() { _ = os.Remove(rotPath) }()
		if err := m.transcoder.ApplyRotationMetadata(ctx, srcPath, rotPath, rot); err == nil {
			uploadPath = rotPath
		} else {
			m.logger.Warn("apply rotation metadata failed; uploading unrotated segment", "file", srcPath, "error", err)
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
	thumbTmp := filepath.Join(tmpDir, fmt.Sprintf("thumb-%s.jpg", id))
	defer func() { _ = os.Remove(thumbTmp) }()
	if err := m.transcoder.GenerateThumbnail(ctx, uploadPath, thumbTmp); err == nil {
		if tb, err := os.ReadFile(thumbTmp); err == nil && len(tb) > 0 {
			if tk, err := storage.BuildObjectKey(m.keyPrefix, cam.Slug, storage.MediaKindRecordings, now, id+".jpg"); err == nil {
				if err := m.mediaStore.Put(ctx, tk, bytes.NewReader(tb), int64(len(tb)), "image/jpeg"); err == nil {
					thumbKey = tk
				}
			}
		}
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
		m.rollbackDeleteObject(ctx, objKey)
		m.rollbackDeleteObject(ctx, thumbKey)
		return
	}

	// Delete local staging file immediately after durable Object Storage commit.
	_ = os.Remove(srcPath)

	m.hub.Broadcast(protocol.BrowserEvent{
		Type:      protocol.BrowserEventMediaCreated,
		CameraID:  cam.ID,
		Timestamp: now,
		Payload:   item,
	})
	m.EnforceQuota(ctx)
}

// DeleteCameraMedia aborts any active timelapse, removes local staged recordings, deletes all tracked
// media objects and thumbnails, and sweeps any unindexed objects under the camera's storage prefix.
func (m *Manager) DeleteCameraMedia(ctx context.Context, cam store.Camera) error {
	m.AbortCameraTimelapse(cam.ID)

	_ = os.RemoveAll(filepath.Join(m.stagingDir, "recordings", cam.StreamPath()))

	deleted := make(map[string]struct{})
	deleteKey := func(key string) error {
		if key == "" {
			return nil
		}
		if _, seen := deleted[key]; seen {
			return nil
		}
		if err := m.mediaStore.Delete(ctx, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("delete object %q: %w", key, err)
		}
		deleted[key] = struct{}{}
		return nil
	}

	keys, err := m.store.ListCameraMediaKeys(ctx, cam.ID)
	if err != nil {
		return fmt.Errorf("list camera media keys: %w", err)
	}
	for _, k := range keys {
		if err := deleteKey(k.ObjectKey); err != nil {
			return err
		}
		if err := deleteKey(k.ThumbKey); err != nil {
			return err
		}
	}

	prefix, err := storage.BuildCameraPrefix(m.keyPrefix, cam.Slug)
	if err != nil {
		return fmt.Errorf("build camera storage prefix: %w", err)
	}
	unindexed, err := m.mediaStore.List(ctx, prefix)
	if err != nil {
		return fmt.Errorf("list camera storage prefix %q: %w", prefix, err)
	}
	for _, obj := range unindexed {
		if err := deleteKey(obj.Key); err != nil {
			return err
		}
	}
	return nil
}
