package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// Server wires HTTP routes for the OCI control-plane backend.
type Server struct {
	version       string
	storageDriver string
	startedAt     time.Time
	logger        *slog.Logger
	mux           *http.ServeMux
}

// NewServer constructs an HTTP API handler with fail-closed MediaMTX auth defaults.
func NewServer(version, storageDriver string, logger *slog.Logger) *Server {
	s := &Server{
		version:       version,
		storageDriver: storageDriver,
		startedAt:     time.Now().UTC(),
		logger:        logger,
		mux:           http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/info", s.handleInfo)
	s.mux.HandleFunc("POST /internal/mediamtx/auth", s.handleMediaMTXAuth)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"version":    s.version,
		"uptime_sec": int64(time.Since(s.startedAt).Seconds()),
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, _ *http.Request) {
	defaultProfile, _ := protocol.PresetProfile("1080p15")
	writeJSON(w, http.StatusOK, map[string]any{
		"service":         "a1cam-backend",
		"version":         s.version,
		"storage_driver":  s.storageDriver,
		"default_profile": defaultProfile,
		"ingest_protocol": "srt",
		"playback":        []string{"webrtc-whep", "ll-hls"},
		"bambu_mqtt_mode": "read-only",
	})
}

// handleMediaMTXAuth validates publish/read tokens from MediaMTX's authHTTPAddress hook.
// Until Phase 1 token issuance is wired up, this endpoint intentionally fails closed.
func (s *Server) handleMediaMTXAuth(w http.ResponseWriter, r *http.Request) {
	var req protocol.MediaMTXAuthRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid auth payload"})
		return
	}
	s.logger.Warn("mediamtx auth denied (token verifier not yet configured)",
		"action", req.Action,
		"path", req.Path,
		"protocol", req.Protocol,
	)
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
