package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/media"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/mediamtx"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const sessionCookieName = "a1cam_session"

type contextKey string

const userContextKey contextKey = "auth_user"

// Dependencies bundles all services required by the HTTP/WSS control plane.
type Dependencies struct {
	Version    string
	Config     config.Config
	Store      *store.Store
	MediaStore storage.MediaStore
	Tokens     *auth.TokenManager
	Hub        *hub.Hub
	Media      *media.Manager
	MediaMTX   *mediamtx.Client
	Alerts     *alerts.Engine
	Logger     *slog.Logger
}

// Server wires all REST, WebSocket, and internal MediaMTX webhook routes.
type Server struct {
	deps           Dependencies
	startedAt      time.Time
	loginRL        *auth.RateLimiter
	loginAccountRL *auth.RateLimiter
	passwordRL     *auth.RateLimiter
	mux            *http.ServeMux
}

// NewServer constructs the full OCI control-plane HTTP handler.
func NewServer(deps Dependencies) *Server {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	s := &Server{
		deps:           deps,
		startedAt:      time.Now().UTC(),
		loginRL:        auth.NewRateLimiter(5, 10),
		loginAccountRL: auth.NewRateLimiter(5, 10),
		passwordRL:     auth.NewRateLimiter(5, 5),
		mux:            http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	// Public health & service metadata
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/info", s.handleInfo)

	// Owner auth
	s.mux.HandleFunc("POST /api/v1/auth/login", s.csrfGuard(s.handleLogin))
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.csrfGuard(s.handleLogout))
	s.mux.HandleFunc("POST /api/v1/auth/password", s.csrfGuard(s.requireAuth(s.handleChangePassword)))
	s.mux.HandleFunc("GET /api/v1/auth/me", s.requireAuth(s.handleMe))

	// Cameras & live streaming controls
	s.mux.HandleFunc("GET /api/v1/cameras", s.requireAuth(s.handleListCameras))
	s.mux.HandleFunc("POST /api/v1/cameras", s.csrfGuard(s.requireAuth(s.handleCreateCamera)))
	s.mux.HandleFunc("GET /api/v1/cameras/{id}", s.requireAuth(s.handleGetCamera))
	s.mux.HandleFunc("PATCH /api/v1/cameras/{id}", s.csrfGuard(s.requireAuth(s.handlePatchCamera)))
	s.mux.HandleFunc("DELETE /api/v1/cameras/{id}", s.csrfGuard(s.requireAuth(s.handleDeleteCamera)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/rotate-token", s.csrfGuard(s.requireAuth(s.handleRotateCameraToken)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/watch", s.csrfGuard(s.requireAuth(s.handleWatchStart)))
	s.mux.HandleFunc("DELETE /api/v1/cameras/{id}/watch", s.csrfGuard(s.requireAuth(s.handleWatchStop)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/controls", s.csrfGuard(s.requireAuth(s.handleCameraControls)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/restart", s.csrfGuard(s.requireAuth(s.handleRestartStream)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/snapshot", s.csrfGuard(s.requireAuth(s.handleSnapshot)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/recording/start", s.csrfGuard(s.requireAuth(s.handleRecordingStart)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/recording/stop", s.csrfGuard(s.requireAuth(s.handleRecordingStop)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/timelapse/start", s.csrfGuard(s.requireAuth(s.handleStartTimelapse)))
	s.mux.HandleFunc("POST /api/v1/cameras/{id}/timelapse/stop", s.csrfGuard(s.requireAuth(s.handleStopTimelapse)))

	// Media gallery & same-origin Oracle Object Storage HTTP Range proxy
	s.mux.HandleFunc("GET /api/v1/media", s.requireAuth(s.handleListMedia))
	s.mux.HandleFunc("GET /api/v1/media/{id}/file", s.requireAuth(s.handleMediaFile))
	s.mux.HandleFunc("GET /api/v1/media/{id}/thumb", s.requireAuth(s.handleMediaThumb))
	s.mux.HandleFunc("PATCH /api/v1/media/{id}", s.csrfGuard(s.requireAuth(s.handlePatchMedia)))
	s.mux.HandleFunc("DELETE /api/v1/media/{id}", s.csrfGuard(s.requireAuth(s.handleDeleteMedia)))

	// Admin operations
	s.mux.HandleFunc("POST /api/v1/admin/backup", s.csrfGuard(s.requireAuth(s.handleTriggerBackup)))

	// Alerts
	s.mux.HandleFunc("GET /api/v1/alerts/channels", s.requireAuth(s.handleListAlertChannels))
	s.mux.HandleFunc("POST /api/v1/alerts/channels", s.csrfGuard(s.requireAuth(s.handleCreateAlertChannel)))
	s.mux.HandleFunc("PATCH /api/v1/alerts/channels/{id}", s.csrfGuard(s.requireAuth(s.handleUpdateAlertChannel)))
	s.mux.HandleFunc("DELETE /api/v1/alerts/channels/{id}", s.csrfGuard(s.requireAuth(s.handleDeleteAlertChannel)))
	s.mux.HandleFunc("POST /api/v1/alerts/channels/{id}/test", s.csrfGuard(s.requireAuth(s.handleTestAlertChannel)))
	s.mux.HandleFunc("GET /api/v1/alerts/rules", s.requireAuth(s.handleListAlertRules))
	s.mux.HandleFunc("PATCH /api/v1/alerts/rules/{rule_key}", s.csrfGuard(s.requireAuth(s.handleUpdateAlertRule)))
	s.mux.HandleFunc("GET /api/v1/alerts/events", s.requireAuth(s.handleListAlertEvents))

	// Realtime WebSockets
	s.mux.HandleFunc("GET /ws/v1/events", s.requireAuth(s.handleBrowserWS))
	s.mux.HandleFunc("GET /agent/v1/ws", s.handleEdgeWS)
	s.mux.HandleFunc("POST /agent/v1/frames", s.handleEdgeFrameUpload)

	// Internal MediaMTX auth webhook (private Docker network only)
	s.mux.HandleFunc("POST /internal/mediamtx/auth", s.handleMediaMTXAuth)
}

func (s *Server) cameraRuntime(camID string) hub.CameraRuntime {
	rt := s.deps.Hub.Runtime(camID)
	if s.deps.Media != nil {
		rt.ActiveTimelapse = s.deps.Media.ActiveTimelapse(camID)
	}
	return rt
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"version":    s.deps.Version,
		"uptime_sec": int64(time.Since(s.startedAt).Seconds()),
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, _ *http.Request) {
	defaultProfile, _ := protocol.PresetProfile("1080p15")
	driver := string(s.deps.Config.Storage.Driver)
	if s.deps.MediaStore != nil {
		driver = s.deps.MediaStore.Driver()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":         "a1cam-backend",
		"version":         s.deps.Version,
		"storage_driver":  driver,
		"default_profile": defaultProfile,
		"ingest_protocol": "srt",
		"playback":        []string{"webrtc-whep", "ll-hls"},
		"bambu_mqtt_mode": "read-only",
	})
}

func (s *Server) handleMediaMTXAuth(w http.ResponseWriter, r *http.Request) {
	var req protocol.MediaMTXAuthRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid auth payload"})
		return
	}
	if s.deps.Tokens == nil || !s.deps.Tokens.ValidateMediaMTX(req) {
		s.deps.Logger.Warn("mediamtx auth denied",
			"action", req.Action,
			"path", req.Path,
			"protocol", req.Protocol,
		)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || strings.TrimSpace(cookie.Value) == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		user, err := s.deps.Store.GetSessionUser(r.Context(), auth.HashToken(cookie.Value))
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "session expired or invalid"})
			return
		}
		ctx := context.WithValue(r.Context(), userContextKey, user)
		next(w, r.WithContext(ctx))
	}
}

func (s *Server) csrfGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if site := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); site != "" {
			if !strings.EqualFold(site, "same-origin") {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request blocked"})
				return
			}
		}

		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			if !s.isAllowedOrigin(r, origin) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin mismatch blocked"})
				return
			}
		}

		next(w, r)
	}
}

func (s *Server) isAllowedOrigin(r *http.Request, rawOrigin string) bool {
	if strings.EqualFold(rawOrigin, "null") {
		return false
	}
	u, err := url.Parse(rawOrigin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	origScheme := strings.ToLower(u.Scheme)
	origHost := strings.ToLower(u.Host)
	if origScheme != "http" && origScheme != "https" {
		return false
	}

	if pub := strings.TrimSpace(s.deps.Config.PublicURL); pub != "" {
		if pu, err := url.Parse(pub); err == nil && pu.Scheme != "" && pu.Host != "" {
			if strings.EqualFold(pu.Scheme, origScheme) && strings.EqualFold(pu.Host, origHost) {
				return true
			}
		}
	}

	effScheme := s.effectiveRequestScheme(r)
	effHost := strings.ToLower(strings.TrimSpace(r.Host))
	return effHost != "" && origScheme == effScheme && origHost == effHost
}

func (s *Server) effectiveRequestScheme(r *http.Request) string {
	if s.isTrustedProxyRequest(r) {
		if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
			first, _, _ := strings.Cut(proto, ",")
			p := strings.ToLower(strings.TrimSpace(first))
			if p == "http" || p == "https" {
				return p
			}
		}
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

func currentUser(r *http.Request) store.User {
	u, _ := r.Context().Value(userContextKey).(store.User)
	return u
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
