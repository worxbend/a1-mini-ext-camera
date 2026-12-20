package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/media"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	maxCameraNameRunes = 100
	maxViewerIDLen     = 128
)

type cameraView struct {
	store.Camera
	StreamPath string            `json:"stream_path"`
	Runtime    hub.CameraRuntime `json:"runtime"`
}

func (s *Server) toCameraView(cam store.Camera) cameraView {
	return cameraView{
		Camera:     cam,
		StreamPath: cam.StreamPath(),
		Runtime:    s.cameraRuntime(cam.ID),
	}
}

func validateCameraName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(name)
	if n == 0 || n > maxCameraNameRunes {
		return "", fmt.Errorf("camera name must be 1..%d characters", maxCameraNameRunes)
	}
	return name, nil
}

func validateViewerID(viewerID string) error {
	if len(viewerID) > maxViewerIDLen {
		return fmt.Errorf("viewer_id must be at most %d ASCII characters", maxViewerIDLen)
	}
	for i := 0; i < len(viewerID); i++ {
		b := viewerID[i]
		if b < 0x20 || b > 0x7e {
			return errors.New("viewer_id must contain only printable ASCII characters")
		}
	}
	return nil
}

func isDuplicateSlugError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") && strings.Contains(msg, "slug")
}

func (s *Server) handleListCameras(w http.ResponseWriter, r *http.Request) {
	cams, err := s.deps.Store.ListCameras(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list cameras"})
		return
	}
	views := make([]cameraView, 0, len(cams))
	for _, c := range cams {
		views = append(views, s.toCameraView(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{"cameras": views})
}

func (s *Server) handleCreateCamera(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	var req struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if !decodeJSON(w, r, &req, 16<<10) {
		return
	}
	name, err := validateCameraName(req.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	slug := strings.TrimSpace(req.Slug)
	if slug == "" {
		slug = store.NormalizeSlug(name)
	}
	if err := store.ValidateSlug(slug); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	plainToken, hash, err := auth.GenerateCameraToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "generate token failed"})
		return
	}

	cam, err := s.deps.Store.CreateCamera(r.Context(), name, slug, hash)
	if err != nil {
		if isDuplicateSlugError(err) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "camera slug already exists"})
			return
		}
		s.deps.Logger.Error("create camera failed", "slug", slug, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "create camera failed"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"camera": s.toCameraView(cam),
		"token":  plainToken,
		"edge_yaml": fmt.Sprintf(
			"backend:\n  url: %s\n  token: %q\ncamera:\n  default_preset: %s\n",
			s.deps.Config.PublicURL, plainToken, cam.Profile.Preset,
		),
	})
}

func (s *Server) handleGetCamera(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"camera": s.toCameraView(cam)})
}

func (s *Server) handlePatchCamera(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}

	var req struct {
		Name            *string                   `json:"name"`
		Mode            *protocol.StreamMode      `json:"mode"`
		TimelapseConfig *protocol.TimelapseConfig `json:"timelapse_config"`
	}
	if !decodeJSON(w, r, &req, 32<<10) {
		return
	}
	if req.Name != nil {
		name, nameErr := validateCameraName(*req.Name)
		if nameErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": nameErr.Error()})
			return
		}
		cam.Name = name
	}
	if req.Mode != nil {
		if err := req.Mode.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cam.Mode = *req.Mode
	}
	if req.TimelapseConfig != nil {
		if err := req.TimelapseConfig.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cam.TimelapseConfig = req.TimelapseConfig.Normalize()
	}

	if err := s.deps.Store.UpdateCamera(r.Context(), cam); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "update camera failed"})
		return
	}
	_ = s.deps.Hub.SyncCameraConfig(cam)
	writeJSON(w, http.StatusOK, map[string]any{"camera": s.toCameraView(cam)})
}

func (s *Server) handleDeleteCamera(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cam, err := s.deps.Store.GetCamera(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}

	if s.deps.Hub.Runtime(id).Recording && s.deps.MediaMTX != nil {
		if recErr := s.deps.MediaMTX.SetRecording(r.Context(), cam.StreamPath(), false); recErr != nil {
			s.deps.Logger.Warn("stop recording during camera delete failed", "camera", cam.Slug, "error", recErr)
		}
	}

	s.deps.Hub.RemoveCamera(id)
	if s.deps.Tokens != nil {
		s.deps.Tokens.RevokeCamera(id)
	}

	if s.deps.Media != nil {
		if err := s.deps.Media.DeleteCameraMedia(r.Context(), cam); err != nil {
			s.deps.Logger.Error("camera storage cleanup failed", "camera", cam.Slug, "error", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to clean up camera media storage"})
			return
		}
	}

	residualKeys, err := s.deps.Store.DeleteCameraReturningMediaKeys(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete camera failed"})
		return
	}

	// Evict any edge session or token that raced with Object Storage cleanup before DB deletion committed.
	s.deps.Hub.RemoveCamera(id)
	if s.deps.Tokens != nil {
		s.deps.Tokens.RevokeCamera(id)
	}

	// Sweep any residual objects inserted concurrently between DeleteCameraMedia and atomic DB delete.
	if len(residualKeys) > 0 && s.deps.MediaStore != nil {
		sweepCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		defer cancel()
		seen := make(map[string]struct{}, len(residualKeys)*2)
		sweepKey := func(k string) {
			if k == "" {
				return
			}
			if _, ok := seen[k]; ok {
				return
			}
			seen[k] = struct{}{}
			if delErr := s.deps.MediaStore.Delete(sweepCtx, k); delErr != nil && !errors.Is(delErr, storage.ErrNotFound) {
				s.deps.Logger.Warn("residual camera media delete failed", "camera", cam.Slug, "key", k, "error", delErr)
			}
		}
		for _, rk := range residualKeys {
			sweepKey(rk.ObjectKey)
			sweepKey(rk.ThumbKey)
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRotateCameraToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	id := r.PathValue("id")
	plain, hash, err := auth.GenerateCameraToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "token generation failed"})
		return
	}
	if err := s.deps.Store.UpdateCameraTokenHash(r.Context(), id, hash); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "rotate token failed"})
		return
	}

	s.deps.Hub.DisconnectEdge(id)
	if s.deps.Tokens != nil {
		s.deps.Tokens.RevokeCamera(id)
	}

	writeJSON(w, http.StatusOK, map[string]string{"token": plain})
}

func (s *Server) handleWatchStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}

	var req struct {
		ViewerID string `json:"viewer_id"`
	}
	if !decodeOptionalJSON(w, r, &req, 8<<10) {
		return
	}
	viewerID := strings.TrimSpace(req.ViewerID)
	if viewerID == "" {
		viewerID = uuid.NewString()
	} else if err := validateViewerID(viewerID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	playToken, online, startErr := s.deps.Hub.AcquireViewer(cam, viewerID, 45*time.Second)
	if startErr != nil {
		s.deps.Logger.Warn("wake stream error", "camera", cam.Slug, "error", startErr)
	}

	streamPath := cam.StreamPath()
	writeJSON(w, http.StatusOK, map[string]any{
		"viewer_id":      viewerID,
		"online":         online,
		"stream_path":    streamPath,
		"playback_token": playToken,
		"whep_url":       fmt.Sprintf("/whep/%s/whep", streamPath),
		"hls_url":        fmt.Sprintf("/hls/%s/index.m3u8?token=%s", streamPath, playToken),
		"runtime":        s.cameraRuntime(cam.ID),
	})
}

func (s *Server) handleWatchStop(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	viewerID := strings.TrimSpace(r.URL.Query().Get("viewer_id"))
	if viewerID != "" {
		s.deps.Hub.ReleaseViewer(cam, viewerID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCameraControls(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}

	var req protocol.UpdateCameraControlsRequest
	if !decodeJSON(w, r, &req, 32<<10) {
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if req.Preset != "" {
		if p, ok := protocol.PresetProfile(req.Preset); ok {
			cam.Profile = p
		}
	}
	if req.Profile != nil {
		cam.Profile = *req.Profile
	}
	if req.Controls != nil {
		cam.Controls = req.Controls.Normalize()
	}
	if req.Mode != nil {
		cam.Mode = *req.Mode
	}
	if req.TimelapseConfig != nil {
		cam.TimelapseConfig = req.TimelapseConfig.Normalize()
	}

	if err := s.deps.Store.UpdateCamera(r.Context(), cam); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "save camera controls failed"})
		return
	}
	_ = s.deps.Hub.SyncCameraConfig(cam)

	writeJSON(w, http.StatusOK, map[string]any{"camera": s.toCameraView(cam)})
}

func (s *Server) handleRestartStream(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}
	if err := s.deps.Hub.StartStream(cam); err != nil {
		s.deps.Logger.Warn("restart stream failed", "camera", cam.Slug, "error", err)
		if isOfflineError(err) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "camera is offline"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to restart stream"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "restarting"})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}

	item, err := s.deps.Media.CaptureSnapshot(r.Context(), cam)
	if err != nil {
		s.deps.Logger.Warn("capture snapshot failed", "camera", cam.Slug, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": sanitizeSnapshotError(err)})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"item":     item,
		"file_url": fmt.Sprintf("/api/v1/media/%s/file", item.ID),
	})
}

func isOfflineError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "camera is offline") || strings.Contains(msg, "edge agent is offline")
}

func sanitizeSnapshotError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if isOfflineError(err) {
		return "camera is offline"
	}
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timed out") {
		return "snapshot capture timed out"
	}
	return "snapshot capture failed"
}

func (s *Server) handleRecordingStart(w http.ResponseWriter, r *http.Request) {
	s.setRecording(w, r, true)
}

func (s *Server) handleRecordingStop(w http.ResponseWriter, r *http.Request) {
	s.setRecording(w, r, false)
}

func (s *Server) setRecording(w http.ResponseWriter, r *http.Request, enabled bool) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}
	if enabled && s.deps.Hub.IsOnline(cam.ID) && !s.deps.Hub.IsStreaming(cam.ID) {
		_ = s.deps.Hub.StartStream(cam)
	}
	if s.deps.MediaMTX != nil {
		if err := s.deps.MediaMTX.SetRecording(r.Context(), cam.StreamPath(), enabled); err != nil {
			s.deps.Logger.Warn("mediamtx set recording failed", "camera", cam.Slug, "enabled", enabled, "error", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to update recording state"})
			return
		}
	}
	s.deps.Hub.SetRecording(cam.ID, enabled)
	writeJSON(w, http.StatusOK, map[string]any{"recording": enabled})
}

func (s *Server) handleStartTimelapse(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}

	var req protocol.StartTimelapseRequest
	if !decodeOptionalJSON(w, r, &req, 16<<10) {
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	status, err := s.deps.Media.StartManualTimelapse(r.Context(), cam, req)
	if errors.Is(err, media.ErrTimelapseAlreadyActive) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to start timelapse"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"timelapse": status})
}

func (s *Server) handleStopTimelapse(w http.ResponseWriter, r *http.Request) {
	cam, err := s.deps.Store.GetCamera(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "load camera failed"})
		return
	}

	var req protocol.StopTimelapseRequest
	if !decodeOptionalJSON(w, r, &req, 8<<10) {
		return
	}

	item, err := s.deps.Media.FinishManualTimelapse(r.Context(), cam, req.Discard)
	if errors.Is(err, media.ErrNoActiveTimelapse) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		s.deps.Logger.Warn("finish manual timelapse failed", "camera", cam.Slug, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to finalize timelapse"})
		return
	}
	if req.Discard {
		writeJSON(w, http.StatusOK, map[string]any{"status": "discarded"})
		return
	}
	resp := map[string]any{"status": "stopped"}
	if item != nil {
		resp["item"] = item
	}
	writeJSON(w, http.StatusOK, resp)
}
