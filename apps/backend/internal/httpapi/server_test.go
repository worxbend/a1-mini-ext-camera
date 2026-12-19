package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestHealthAndInfoEndpoints(t *testing.T) {
	t.Parallel()

	srv := NewServer("test-dev", "oci", slog.New(slog.NewTextHandler(io.Discard, nil)))

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/info = %d, want 200", rec.Code)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal /api/v1/info: %v", err)
	}
	if payload["storage_driver"] != "oci" {
		t.Fatalf("storage_driver = %v, want oci", payload["storage_driver"])
	}
}

func TestMediaMTXAuthFailsClosed(t *testing.T) {
	t.Parallel()

	srv := NewServer("test-dev", "local", slog.New(slog.NewTextHandler(io.Discard, nil)))

	body, err := json.Marshal(protocol.MediaMTXAuthRequest{
		Action:   "publish",
		Path:     "cam_a1mini",
		Protocol: "srt",
		User:     "edge",
		Password: "invalid",
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", bytes.NewReader(body)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /internal/mediamtx/auth = %d, want 401", rec.Code)
	}
}
