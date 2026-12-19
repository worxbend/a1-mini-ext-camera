package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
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
		Runtime:    s.deps.Hub.Runtime(cam.ID),
	}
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
	var req struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if !decodeJSON(w, r, &req, 16<<10) {
		return
	}
	slug := strings.TrimSpace(req.Slug)
	if slug == "" {
		slug = store.NormalizeSlug(req.Name)
	}
	plainToken, hash, err := auth.GenerateCameraToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "generate token failed"})
		return
	}

	cam, err := s.deps.Store.CreateCamera(r.Context(), req.Name, slug, hash)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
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
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		cam.Name = strings.TrimSpace(*req.Name)
	}
	if req.Mode != nil {
		if *req.Mode != protocol.StreamModeOnDemand && *req.Mode != protocol.StreamModeAlwaysOn {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid mode"})
			return
		}
		cam.Mode = *req.Mode
	}
	if req.TimelapseConfig != nil {
		if err := req.TimelapseConfig.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cam.TimelapseConfig = *req.TimelapseConfig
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
	if err := s.deps.Store.DeleteCamera(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "camera not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete camera failed"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRotateCameraToken(w http.ResponseWriter, r *http.Request) {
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
	writeJSON(w, http.StatusOK, map[string]string{"token": plain})
}

func (s *Server) handleWatchStart(w http.ResponseWriter, r *http.Request) {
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
	_ = decodeJSON(w, r, &req, 8<<10) // optional body
	viewerID := strings.TrimSpace(req.ViewerID)
	if viewerID == "" {
		viewerID = uuid.NewString()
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
		"runtime":        s.deps.Hub.Runtime(cam.ID),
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

	var req struct {
		Preset          string                    `json:"preset"`
		Profile         *protocol.StreamProfile   `json:"profile"`
		Controls        *protocol.CameraControls  `json:"controls"`
		Mode            *protocol.StreamMode      `json:"mode"`
		TimelapseConfig *protocol.TimelapseConfig `json:"timelapse_config"`
	}
	if !decodeJSON(w, r, &req, 32<<10) {
		return
	}

	if req.Preset != "" {
		p, ok := protocol.PresetProfile(req.Preset)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown preset"})
			return
		}
		cam.Profile = p
	}
	if req.Profile != nil {
		if err := req.Profile.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cam.Profile = *req.Profile
	}
	if req.Controls != nil {
		if err := req.Controls.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cam.Controls = *req.Controls
	}
	if req.Mode != nil {
		if *req.Mode != protocol.StreamModeOnDemand && *req.Mode != protocol.StreamModeAlwaysOn {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid stream mode"})
			return
		}
		cam.Mode = *req.Mode
	}
	if req.TimelapseConfig != nil {
		if err := req.TimelapseConfig.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cam.TimelapseConfig = *req.TimelapseConfig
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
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
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"item":     item,
		"file_url": fmt.Sprintf("/api/v1/media/%s/file", item.ID),
	})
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
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
	}
	s.deps.Hub.SetRecording(cam.ID, enabled)
	writeJSON(w, http.StatusOK, map[string]any{"recording": enabled})
}
