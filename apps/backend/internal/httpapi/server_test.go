package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/alerts"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/hub"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/media"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/storage"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func newTestServer(t *testing.T) (*Server, *store.Store, storage.MediaStore, *auth.TokenManager) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()

	st, err := store.Open(ctx, filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hash, err := auth.HashPassword("test-admin-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if _, err := st.EnsureBootstrapUser(ctx, "admin", hash); err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}

	ms, err := storage.NewLocalStore(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tokens := auth.NewTokenManager("internal-mtx-secret")
	h := hub.New(tokens, "cam.example.com:8890", "test-srt-passphrase-1234", time.Second, time.Second, logger)
	alertEng := alerts.NewEngine(st, logger, h.Broadcast)
	mediaMgr := media.NewManager(media.Options{
		Store:            st,
		MediaStore:       ms,
		Hub:              h,
		Tokens:           tokens,
		Alerts:           alertEng,
		StagingDir:       filepath.Join(tmp, "staging"),
		QuotaGB:          18,
		RTSPBaseURL:      "rtsp://mediamtx:8554",
		InternalMTXToken: "internal-mtx-secret",
		Logger:           logger,
	})

	cfg := config.Config{
		HTTPAddr:      ":8080",
		PublicURL:     "https://cam.example.com",
		SRTPassphrase: "test-srt-passphrase-1234",
		SecureCookie:  false,
		Storage: config.StorageConfig{
			Driver:       config.StorageDriverLocal,
			LocalRootDir: filepath.Join(tmp, "objects"),
			StagingDir:   filepath.Join(tmp, "staging"),
			QuotaGB:      18,
		},
	}

	srv := NewServer(Dependencies{
		Version:    "test-dev",
		Config:     cfg,
		Store:      st,
		MediaStore: ms,
		Tokens:     tokens,
		Hub:        h,
		Media:      mediaMgr,
		Alerts:     alertEng,
		Logger:     logger,
	})
	return srv, st, ms, tokens
}

func TestEndToEndAuthCamerasMediaMTXAndRangeProxy(t *testing.T) {
	t.Parallel()

	srv, st, ms, _ := newTestServer(t)

	// 1. Health & Info
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d", rec.Code)
	}

	// 2. Unauthenticated camera list rejected
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/cameras", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v1/cameras = %d, want 401", rec.Code)
	}

	// 3. Login -> receive HttpOnly session cookie
	loginBody := bytes.NewBufferString(`{"username":"admin","password":"test-admin-password"}`)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", loginBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/login = %d: %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != sessionCookieName {
		t.Fatalf("expected session cookie, got %+v", cookies)
	}
	sessCookie := cookies[0]

	doAuth := func(method, target string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		req.AddCookie(sessCookie)
		r := httptest.NewRecorder()
		srv.ServeHTTP(r, req)
		return r
	}

	// 4. Create camera & check one-time token
	rec = doAuth(http.MethodPost, "/api/v1/cameras", `{"name":"A1 Mini Bed","slug":"a1-mini"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/cameras = %d: %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Camera struct {
			ID         string `json:"id"`
			StreamPath string `json:"stream_path"`
		} `json:"camera"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode createResp: %v", err)
	}
	if createResp.Camera.StreamPath != "cam_a1-mini" || createResp.Token == "" {
		t.Fatalf("unexpected createResp: %+v", createResp)
	}

	// 5. Watch camera -> receive playback token & verify MediaMTX auth webhook accepts it
	rec = doAuth(http.MethodPost, "/api/v1/cameras/"+createResp.Camera.ID+"/watch", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /watch = %d: %s", rec.Code, rec.Body.String())
	}
	var watchResp struct {
		PlaybackToken string `json:"playback_token"`
		WHEPURL       string `json:"whep_url"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &watchResp)
	if watchResp.WHEPURL != "/whep/cam_a1-mini/whep" || watchResp.PlaybackToken == "" {
		t.Fatalf("unexpected watchResp: %+v", watchResp)
	}

	// MediaMTX webhook allows valid playback token
	hookReq, _ := json.Marshal(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1-mini", Protocol: "webrtc", Token: watchResp.PlaybackToken,
	})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", bytes.NewReader(hookReq)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /internal/mediamtx/auth valid token = %d, want 200", rec.Code)
	}

	// MediaMTX webhook rejects invalid token (fail-closed)
	badHook, _ := json.Marshal(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1-mini", Protocol: "srt", User: "edge", Password: "wrong",
	})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", bytes.NewReader(badHook)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /internal/mediamtx/auth bad token = %d, want 401", rec.Code)
	}

	// 6. Same-origin HTTP Range proxy against MediaStore
	ctx := context.Background()
	key := "cameras/a1-mini/timelapses/2026/12/sample.mp4"
	content := []byte("0123456789abcdef")
	if err := ms.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "video/mp4"); err != nil {
		t.Fatalf("ms.Put: %v", err)
	}
	item, err := st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: createResp.Camera.ID, Kind: "timelapse", Title: "Benchy", ObjectKey: key, ContentType: "video/mp4", SizeBytes: int64(len(content)),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem: %v", err)
	}

	rangeReq := httptest.NewRequest(http.MethodGet, "/api/v1/media/"+item.ID+"/file", nil)
	rangeReq.AddCookie(sessCookie)
	rangeReq.Header.Set("Range", "bytes=4-9")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, rangeReq)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "456789" || rec.Header().Get("Content-Range") != "bytes 4-9/16" {
		t.Fatalf("Range proxy failed: code=%d body=%q range=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}
}
