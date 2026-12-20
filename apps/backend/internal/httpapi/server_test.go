package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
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

type countingMediaStore struct {
	storage.MediaStore
	headCalls     atomic.Int32
	getRangeCalls atomic.Int32
	putCalls      atomic.Int32
	deleteCalls   atomic.Int32
	listCalls     atomic.Int32
}

func (c *countingMediaStore) Head(ctx context.Context, key string) (storage.ObjectMeta, error) {
	c.headCalls.Add(1)
	return c.MediaStore.Head(ctx, key)
}

func (c *countingMediaStore) GetRange(ctx context.Context, key string, br *storage.ByteRange) (*storage.ObjectStream, error) {
	c.getRangeCalls.Add(1)
	return c.MediaStore.GetRange(ctx, key, br)
}

func (c *countingMediaStore) Put(ctx context.Context, key string, r io.Reader, size int64, ct string) error {
	c.putCalls.Add(1)
	return c.MediaStore.Put(ctx, key, r, size, ct)
}

func (c *countingMediaStore) Delete(ctx context.Context, key string) error {
	c.deleteCalls.Add(1)
	return c.MediaStore.Delete(ctx, key)
}

func (c *countingMediaStore) List(ctx context.Context, prefix string) ([]storage.ObjectMeta, error) {
	c.listCalls.Add(1)
	return c.MediaStore.List(ctx, prefix)
}

type fakeEdge struct {
	closed atomic.Bool
}

func (f *fakeEdge) Send(protocol.Envelope) error { return nil }
func (f *fakeEdge) Close() error {
	f.closed.Store(true)
	return nil
}

type testEnv struct {
	srv    *Server
	st     *store.Store
	ms     *countingMediaStore
	tokens *auth.TokenManager
	hub    *hub.Hub
	media  *media.Manager
	alerts *alerts.Engine
}

func newTestEnv(t *testing.T) *testEnv {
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

	localMS, err := storage.NewLocalStore(filepath.Join(tmp, "objects"))
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	ms := &countingMediaStore{MediaStore: localMS}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tokens := auth.NewTokenManager("internal-mtx-secret")
	h := hub.New(tokens, "cam.example.com:8890", "test-srt-passphrase-1234", time.Second, time.Second, logger)
	t.Cleanup(h.Close)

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
		BackupKeepDays:   14,
		Logger:           logger,
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = mediaMgr.Shutdown(shutCtx)
	})

	cfg := config.Config{
		HTTPAddr:       ":8080",
		PublicURL:      "https://cam.example.com",
		SRTPassphrase:  "test-srt-passphrase-1234",
		SecureCookie:   false,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("10.0.0.0/8")},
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
	return &testEnv{srv: srv, st: st, ms: ms, tokens: tokens, hub: h, media: mediaMgr, alerts: alertEng}
}

func loginSession(t *testing.T, srv *Server, username, password string) *http.Cookie {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
	req.RemoteAddr = "198.51.100.10:12345"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login(%s) = %d: %s", username, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatal("login did not set session cookie")
	return nil
}

func doAuthReq(srv *Server, cookie *http.Cookie, method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestEndToEndAuthCamerasMediaMTXAndRangeProxy(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	// 1. Health & Info
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d", rec.Code)
	}

	// 2. Unauthenticated camera list rejected
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/cameras", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v1/cameras = %d, want 401", rec.Code)
	}

	// 3. Login -> receive HttpOnly session cookie
	sessCookie := loginSession(t, env.srv, "admin", "test-admin-password")

	// 4. Create camera & check one-time token
	rec = doAuthReq(env.srv, sessCookie, http.MethodPost, "/api/v1/cameras", `{"name":"A1 Mini Bed","slug":"a1-mini"}`)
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
	rec = doAuthReq(env.srv, sessCookie, http.MethodPost, "/api/v1/cameras/"+createResp.Camera.ID+"/watch", `{}`)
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
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", bytes.NewReader(hookReq)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /internal/mediamtx/auth valid token = %d, want 200", rec.Code)
	}

	// MediaMTX webhook rejects invalid token (fail-closed)
	badHook, _ := json.Marshal(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1-mini", Protocol: "srt", User: "edge", Password: "wrong",
	})
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", bytes.NewReader(badHook)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /internal/mediamtx/auth bad token = %d, want 401", rec.Code)
	}
}

func TestCSRFGuardStrictOriginAndFetchSite(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")

	cases := []struct {
		name      string
		fetchSite string
		origin    string
		host      string
		xfp       string
		remote    string
		wantCode  int
	}{
		{"sec-fetch-site cross-site blocked", "cross-site", "", "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"sec-fetch-site same-site blocked", "same-site", "", "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin null blocked", "same-origin", "null", "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin mismatch blocked", "same-origin", "https://evil.example.com", "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin matches PublicURL allowed", "same-origin", "https://cam.example.com", "localhost:8080", "", "198.51.100.1:1234", http.StatusNoContent},
		{"untrusted X-Forwarded-Proto ignored", "same-origin", "https://local.test", "local.test", "https", "198.51.100.1:1234", http.StatusForbidden},
		{"trusted proxy X-Forwarded-Proto allowed", "same-origin", "https://local.test", "local.test", "https", "127.0.0.1:1234", http.StatusNoContent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
			req.Host = tc.host
			req.RemoteAddr = tc.remote
			if tc.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.xfp != "" {
				req.Header.Set("X-Forwarded-Proto", tc.xfp)
			}
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			env.srv.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("got status %d, want %d (body=%s)", rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}
}

func TestTrustedProxyXFFAndLoginRateLimitsWithRetryAfter(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	// Spoofed X-Forwarded-For from an untrusted peer must NOT bypass per-IP rate limiting.
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(`{"username":"nobody","password":"bad"}`))
		req.RemoteAddr = "203.0.113.50:9000"
		req.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('1'+i)))
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if i < 5 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i, rec.Code)
		}
		if i == 5 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("attempt 5 from untrusted peer with spoofed XFF: got %d, want 429", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("expected Retry-After header on 429 response")
			}
		}
	}

	// Trusted proxy right-to-left XFF walk + per-account rate limit across distinct client IPs.
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewBufferString(`{"username":"admin","password":"wrong-password"}`))
		req.RemoteAddr = "127.0.0.1:8080" // trusted proxy
		// Leftmost is spoofed, next is real client IP, rightmost is internal trusted proxy hop.
		req.Header.Set("X-Forwarded-For", "192.0.2.1, 198.51.100."+string(rune('2'+i))+", 10.0.0.5")
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if i < 5 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("account attempt %d: got %d, want 401", i, rec.Code)
		}
		if i == 5 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("account attempt 5 across distinct IPs: got %d, want 429", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("expected Retry-After header on per-account 429")
			}
		}
	}
}

func TestPasswordChangeRevokesOtherSessionsAndRotatesCookie(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	sessA := loginSession(t, env.srv, "admin", "test-admin-password")
	sessB := loginSession(t, env.srv, "admin", "test-admin-password")

	// Wrong current password rejected.
	rec := doAuthReq(env.srv, sessA, http.MethodPost, "/api/v1/auth/password", `{"current_password":"wrong","new_password":"new-strong-password"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong current password = %d, want 401", rec.Code)
	}

	// Valid password change rotates sessA and revokes sessB + old sessA.
	rec = doAuthReq(env.srv, sessA, http.MethodPost, "/api/v1/auth/password", `{"current_password":"test-admin-password","new_password":"new-strong-password"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("change password = %d: %s", rec.Code, rec.Body.String())
	}

	var rotatedCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			rotatedCookie = c
		}
	}
	if rotatedCookie == nil || rotatedCookie.Value == sessA.Value {
		t.Fatalf("expected rotated session cookie, got %+v", rotatedCookie)
	}

	// Old session A and session B must now be revoked.
	if r := doAuthReq(env.srv, sessA, http.MethodGet, "/api/v1/auth/me", ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("old sessA should be revoked, got %d", r.Code)
	}
	if r := doAuthReq(env.srv, sessB, http.MethodGet, "/api/v1/auth/me", ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("other sessB should be revoked, got %d", r.Code)
	}

	// Rotated session works.
	if r := doAuthReq(env.srv, rotatedCookie, http.MethodGet, "/api/v1/auth/me", ""); r.Code != http.StatusOK {
		t.Fatalf("rotated cookie should be valid, got %d", r.Code)
	}

	// Login with new password succeeds.
	_ = loginSession(t, env.srv, "admin", "new-strong-password")
}

func TestAlertChannelsRedactionSecretMergeAndAlertRulesCRUD(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")

	// Create Telegram channel -> response must NOT leak bot_token or raw config_json.
	rec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/alerts/channels", `{
		"kind": "telegram",
		"name": "Ops Bot",
		"config": {"bot_token": "123456:TOP_SECRET_BOT", "chat_id": "-1001"}
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create alert channel = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "TOP_SECRET_BOT") || strings.Contains(rec.Body.String(), "config_json") {
		t.Fatalf("create channel response leaked secret: %s", rec.Body.String())
	}
	var createResp struct {
		Channel protocol.AlertChannelView `json:"channel"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode channel view: %v", err)
	}
	if !createResp.Channel.ConfigSummary.HasBotToken || createResp.Channel.ConfigSummary.ChatID != "-1001" {
		t.Fatalf("unexpected channel summary: %+v", createResp.Channel.ConfigSummary)
	}

	// PATCH with null config keeps config intact.
	rec = doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/channels/"+createResp.Channel.ID, `{"name":"Ops Bot 2","config":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch null config = %d: %s", rec.Code, rec.Body.String())
	}

	// PATCH with masked sentinel preserves stored bot_token while updating chat_id.
	rec = doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/channels/"+createResp.Channel.ID, `{
		"config": {"bot_token": "***", "chat_id": "-1002"}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch sentinel config = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "TOP_SECRET_BOT") {
		t.Fatalf("patch response leaked secret: %s", rec.Body.String())
	}
	stored, err := env.st.GetAlertChannel(context.Background(), createResp.Channel.ID)
	if err != nil {
		t.Fatalf("GetAlertChannel: %v", err)
	}
	if !strings.Contains(stored.ConfigJSON, "TOP_SECRET_BOT") || !strings.Contains(stored.ConfigJSON, "-1002") {
		t.Fatalf("expected stored secret preserved and chat_id updated, got %s", stored.ConfigJSON)
	}

	// List alert channels also redacted.
	rec = doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/alerts/channels", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "TOP_SECRET_BOT") {
		t.Fatalf("GET alert channels leaked secret or failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Test alert channel against blocked loopback returns sanitized 502 without leaking secret.
	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/alerts/channels", `{
		"kind": "telegram",
		"name": "Bad Loopback",
		"config": {"bot_token": "999:LEAK_CHECK_SECRET", "chat_id": "1", "api_base_url": "http://127.0.0.1:1"}
	}`)
	var badCh struct {
		Channel protocol.AlertChannelView `json:"channel"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &badCh)
	testRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/alerts/channels/"+badCh.Channel.ID+"/test", "")
	if testRec.Code != http.StatusBadGateway || strings.Contains(testRec.Body.String(), "LEAK_CHECK_SECRET") {
		t.Fatalf("expected sanitized 502 on test alert failure, got %d: %s", testRec.Code, testRec.Body.String())
	}

	// Alert rules CRUD: GET /api/v1/alerts/rules and PATCH /api/v1/alerts/rules/{rule_key}.
	rec = doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/alerts/rules", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/alerts/rules = %d: %s", rec.Code, rec.Body.String())
	}
	var rulesResp struct {
		Rules []protocol.AlertRule `json:"rules"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rulesResp)
	if len(rulesResp.Rules) != 8 {
		t.Fatalf("expected 8 seeded alert rules, got %d", len(rulesResp.Rules))
	}

	rec = doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/rules/pi_overheat", `{"enabled":false,"threshold_value":78.5,"cooldown_sec":1200}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH alert rule = %d: %s", rec.Code, rec.Body.String())
	}
	var updatedRule struct {
		Rule protocol.AlertRule `json:"rule"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &updatedRule)
	if updatedRule.Rule.Enabled || updatedRule.Rule.ThresholdValue == nil || *updatedRule.Rule.ThresholdValue != 78.5 || updatedRule.Rule.CooldownSec != 1200 {
		t.Fatalf("unexpected updated rule: %+v", updatedRule.Rule)
	}
}

func TestCameraRotateTokenAndDeleteStorageCleanup(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	cam, err := env.st.CreateCamera(ctx, "Cleanup Cam", "cleanup-cam", "tokhash")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// Connect fake edge & mint a playback token.
	edge1 := &fakeEdge{}
	env.hub.RegisterEdge(cam, edge1)
	playTok := env.tokens.MintPlaybackToken(cam.ID, cam.StreamPath(), time.Minute)

	// Rotate token -> disconnects edge1 and revokes playback token.
	rec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/rotate-token", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate-token = %d: %s", rec.Code, rec.Body.String())
	}
	if !edge1.closed.Load() {
		t.Fatal("expected rotate-token to disconnect active edge")
	}
	if env.tokens.ValidateMediaMTX(protocol.MediaMTXAuthRequest{Action: "read", Path: cam.StreamPath(), Protocol: "webrtc", Token: playTok}) {
		t.Fatal("expected rotate-token to revoke existing playback tokens")
	}

	// Re-connect edge2, seed stored media object + unindexed stray object.
	edge2 := &fakeEdge{}
	env.hub.RegisterEdge(cam, edge2)
	key1 := "cameras/cleanup-cam/snapshots/2026/12/a.jpg"
	key2 := "cameras/cleanup-cam/snapshots/2026/12/stray.jpg"
	_ = env.ms.Put(ctx, key1, bytes.NewReader([]byte("img")), 3, "image/jpeg")
	_ = env.ms.Put(ctx, key2, bytes.NewReader([]byte("stray")), 5, "image/jpeg")
	_, _ = env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "Snap", ObjectKey: key1, ThumbKey: key1, ContentType: "image/jpeg", SizeBytes: 3,
	})

	// Delete camera -> disconnects edge2, deletes all storage objects, deletes camera row.
	rec = doAuthReq(env.srv, cookie, http.MethodDelete, "/api/v1/cameras/"+cam.ID, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE camera = %d: %s", rec.Code, rec.Body.String())
	}
	if !edge2.closed.Load() {
		t.Fatal("expected DELETE camera to close active edge")
	}
	objs, _ := env.ms.List(ctx, storage.BuildCameraPrefix("", cam.Slug))
	if len(objs) != 0 {
		t.Fatalf("expected all camera storage objects deleted, got %+v", objs)
	}
	if _, err := env.st.GetCamera(ctx, cam.ID); err == nil {
		t.Fatal("expected camera row deleted")
	}
}

func TestMediaProxyHEADRangeETag304AndByKindStats(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	cam, _ := env.st.CreateCamera(ctx, "Media Cam", "media-cam", "h1")
	key := "cameras/media-cam/timelapses/2026/12/video.mp4"
	content := []byte("0123456789abcdef")
	if err := env.ms.Put(ctx, key, bytes.NewReader(content), int64(len(content)), "video/mp4"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	item, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "Video", ObjectKey: key, ContentType: "video/mp4", SizeBytes: int64(len(content)),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem: %v", err)
	}

	// 1. GET /api/v1/media includes by_kind stats.
	rec := doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/media", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/media = %d", rec.Code)
	}
	var listResp struct {
		ByKind map[string]store.MediaKindStat `json:"by_kind"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if listResp.ByKind["timelapse"].Count != 1 || listResp.ByKind["timelapse"].Bytes != 16 {
		t.Fatalf("unexpected by_kind stats: %+v", listResp.ByKind)
	}

	// Reset counters before media proxy assertions.
	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)

	fileURL := "/api/v1/media/" + item.ID + "/file"

	// 2. HEAD calls MediaStore.Head (never GetRange) and returns ETag + Content-Length.
	req := httptest.NewRequest(http.MethodHead, fileURL, nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "16" {
		t.Fatalf("HEAD failed: code=%d bodyLen=%d cl=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
	}
	etag := rec.Header().Get("ETag")
	if etag != `"`+item.ID+`-file"` {
		t.Fatalf("unexpected ETag %q", etag)
	}
	if env.ms.headCalls.Load() != 1 || env.ms.getRangeCalls.Load() != 0 {
		t.Fatalf("HEAD storage calls: head=%d getRange=%d, want 1 and 0", env.ms.headCalls.Load(), env.ms.getRangeCalls.Load())
	}

	// 3. If-None-Match matching ETag returns 304 Not Modified with ZERO MediaStore calls.
	req = httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d, want 304", rec.Code)
	}
	if env.ms.headCalls.Load() != 1 || env.ms.getRangeCalls.Load() != 0 {
		t.Fatalf("304 should make zero MediaStore calls: head=%d getRange=%d", env.ms.headCalls.Load(), env.ms.getRangeCalls.Load())
	}

	// 4. Case-insensitive suffix range BYTES=-4 -> 206 with last 4 bytes.
	req = httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "BYTES=-4")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "cdef" || rec.Header().Get("Content-Range") != "bytes 12-15/16" {
		t.Fatalf("suffix range failed: code=%d body=%q cr=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}

	// 5. Out-of-bounds range -> 416 with Content-Range: bytes */16.
	req = httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=100-200")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */16" {
		t.Fatalf("unsatisfiable range: code=%d cr=%q", rec.Code, rec.Header().Get("Content-Range"))
	}

	// 6. Unknown range unit and multi-range both fall back to 200 OK full body.
	for _, hdr := range []string{"items=0-5", "bytes=0-1, 4-5"} {
		req = httptest.NewRequest(http.MethodGet, fileURL, nil)
		req.AddCookie(cookie)
		req.Header.Set("Range", hdr)
		rec = httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != string(content) {
			t.Fatalf("Range %q should fall back to 200 full body, got code=%d body=%q", hdr, rec.Code, rec.Body.String())
		}
	}

	// 7. If-Range mismatch falls back to 200 OK full body.
	req = httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=0-3")
	req.Header.Set("If-Range", `"different-etag"`)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(content) {
		t.Fatalf("If-Range mismatch should serve 200 full body, got code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestManualTimelapseAndBackupRoutes(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	cam, err := env.st.CreateCamera(ctx, "TL Cam", "tl-cam", "h2")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// Start manual timelapse.
	rec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/timelapse/start", `{"title":"Nozzle Test","trigger_mode":"layer","output_fps":24}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("start timelapse = %d: %s", rec.Code, rec.Body.String())
	}

	// GET camera runtime exposes active_timelapse.
	rec = doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/cameras/"+cam.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET camera = %d", rec.Code)
	}
	var camResp struct {
		Camera struct {
			Runtime hub.CameraRuntime `json:"runtime"`
		} `json:"camera"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &camResp)
	if camResp.Camera.Runtime.ActiveTimelapse == nil || !camResp.Camera.Runtime.ActiveTimelapse.Active || camResp.Camera.Runtime.ActiveTimelapse.SubtaskName != "Nozzle Test" {
		t.Fatalf("expected active_timelapse in camera runtime, got %+v", camResp.Camera.Runtime.ActiveTimelapse)
	}

	// Stop manual timelapse (discard=true).
	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/timelapse/stop", `{"discard":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop timelapse = %d: %s", rec.Code, rec.Body.String())
	}

	// Stopping again when inactive returns 404.
	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/timelapse/stop", `{}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stop inactive timelapse = %d, want 404", rec.Code)
	}

	// Trigger SQLite backup route.
	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/admin/backup", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/admin/backup = %d: %s", rec.Code, rec.Body.String())
	}
	backups, err := env.ms.List(ctx, storage.BuildBackupPrefix(""))
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 backup uploaded, got %+v (err=%v)", backups, err)
	}
}
