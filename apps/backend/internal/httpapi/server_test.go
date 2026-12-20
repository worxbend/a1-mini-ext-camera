package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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
	closed  atomic.Bool
	sendErr error
}

func (f *fakeEdge) Send(protocol.Envelope) error { return f.sendErr }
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

	// MediaMTX webhook allows valid playback token from internal peer
	hookReq, _ := json.Marshal(protocol.MediaMTXAuthRequest{
		Action: "read", Path: "cam_a1-mini", Protocol: "webrtc", Token: watchResp.PlaybackToken,
	})
	rec = httptest.NewRecorder()
	mtxReq := httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", bytes.NewReader(hookReq))
	mtxReq.RemoteAddr = "127.0.0.1:43210"
	env.srv.ServeHTTP(rec, mtxReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /internal/mediamtx/auth valid token = %d, want 200", rec.Code)
	}

	// MediaMTX webhook rejects invalid token (fail-closed)
	badHook, _ := json.Marshal(protocol.MediaMTXAuthRequest{
		Action: "publish", Path: "cam_a1-mini", Protocol: "srt", User: "edge", Password: "wrong",
	})
	rec = httptest.NewRecorder()
	badMtxReq := httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", bytes.NewReader(badHook))
	badMtxReq.RemoteAddr = "127.0.0.1:43210"
	env.srv.ServeHTTP(rec, badMtxReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /internal/mediamtx/auth bad token = %d, want 401", rec.Code)
	}
}

func TestCSRFGuardStrictOriginAndFetchSite(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")

	cases := []struct {
		name       string
		fetchSites []string
		origins    []string
		host       string
		xfp        string
		remote     string
		wantCode   int
	}{
		{"sec-fetch-site cross-site blocked", []string{"cross-site"}, nil, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"sec-fetch-site same-site blocked", []string{"same-site"}, nil, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"duplicate sec-fetch-site with cross-site blocked", []string{"same-origin", "cross-site"}, nil, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin null blocked", []string{"same-origin"}, []string{"null"}, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin mismatch blocked", []string{"same-origin"}, []string{"https://evil.example.com"}, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"duplicate origin headers blocked", []string{"same-origin"}, []string{"https://cam.example.com", "https://cam.example.com"}, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin with userinfo blocked", []string{"same-origin"}, []string{"https://user@cam.example.com"}, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin with trailing question mark blocked", []string{"same-origin"}, []string{"https://cam.example.com?"}, "cam.example.com", "", "198.51.100.1:1234", http.StatusForbidden},
		{"origin matches PublicURL allowed", []string{"same-origin"}, []string{"https://cam.example.com"}, "localhost:8080", "", "198.51.100.1:1234", http.StatusNoContent},
		{"untrusted X-Forwarded-Proto ignored", []string{"same-origin"}, []string{"https://local.test"}, "local.test", "https", "198.51.100.1:1234", http.StatusForbidden},
		{"trusted proxy X-Forwarded-Proto allowed", []string{"same-origin"}, []string{"https://local.test"}, "local.test", "https", "127.0.0.1:1234", http.StatusNoContent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
			req.Host = tc.host
			req.RemoteAddr = tc.remote
			for _, fs := range tc.fetchSites {
				req.Header.Add("Sec-Fetch-Site", fs)
			}
			for _, orig := range tc.origins {
				req.Header.Add("Origin", orig)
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
	camPrefix, err := storage.BuildCameraPrefix("", cam.Slug)
	if err != nil {
		t.Fatalf("BuildCameraPrefix: %v", err)
	}
	objs, _ := env.ms.List(ctx, camPrefix)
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

func TestAccessLoggingRedactionAndLevels(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	var logBuf bytes.Buffer
	env.srv.deps.Logger = slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// 1. /healthz 200 logged at DEBUG, query secrets & headers redacted/absent.
	req := httptest.NewRequest(http.MethodGet, "/healthz?token=TOP_SECRET_TOK&Password=MY_PASS&view=grid", nil)
	req.Header.Set("Authorization", "Bearer SECRET_AUTH_HDR")
	req.Header.Set("Cookie", "a1cam_session=SECRET_COOKIE_VAL")
	req.Header.Set("X-Upload-Token", "SECRET_UPLOAD_TOK")
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d", rec.Code)
	}

	// 2. Unauthenticated 401 logged at WARN.
	req401 := httptest.NewRequest(http.MethodGet, "/api/v1/cameras?access_token=ACC_TOK&secret=S1&key=K1&code=C1&jwt=J1", nil)
	rec401 := httptest.NewRecorder()
	env.srv.ServeHTTP(rec401, req401)
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/v1/cameras = %d", rec401.Code)
	}

	rawLogs := logBuf.String()
	for _, forbidden := range []string{
		"TOP_SECRET_TOK", "MY_PASS", "SECRET_AUTH_HDR", "SECRET_COOKIE_VAL", "SECRET_UPLOAD_TOK",
		"ACC_TOK", "S1", "K1", "C1", "J1",
	} {
		if strings.Contains(rawLogs, forbidden) {
			t.Fatalf("access logs leaked secret %q: %s", forbidden, rawLogs)
		}
	}

	lines := strings.Split(strings.TrimSpace(rawLogs), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 log lines, got %d: %s", len(lines), rawLogs)
	}
	var entry1, entry2 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry1); err != nil {
		t.Fatalf("parse log line 1: %v", err)
	}
	if entry1["level"] != "DEBUG" || entry1["path"] != "/healthz" {
		t.Fatalf("expected DEBUG log for 200 /healthz, got %+v", entry1)
	}
	if q, _ := entry1["query"].(string); !strings.Contains(q, "token=REDACTED") || !strings.Contains(q, "Password=REDACTED") || !strings.Contains(q, "view=grid") {
		t.Fatalf("unexpected sanitized query in log 1: %q", q)
	}

	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &entry2); err != nil {
		t.Fatalf("parse log line 2: %v", err)
	}
	if entry2["level"] != "WARN" || entry2["status"] != float64(401) {
		t.Fatalf("expected WARN log for 401, got %+v", entry2)
	}
}

func TestMultiHeaderProxyXFFXFPOriginPortsAndInternalMediaMTXPeerGuard(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	// 1. Multi-header X-Forwarded-For with IPv6 bracketed port & trusted proxy hop.
	r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	r.RemoteAddr = "127.0.0.1:8080"
	r.Header.Add("X-Forwarded-For", "192.0.2.99")
	r.Header.Add("X-Forwarded-For", "[2001:db8::42]:54321, 10.0.0.9")
	if got := env.srv.remoteIP(r); got != "2001:db8::42" {
		t.Fatalf("multi-header XFF remoteIP=%q, want 2001:db8::42", got)
	}

	// Malformed XFF token halts right-to-left walk without trusting spoofed left entries.
	rBad := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rBad.RemoteAddr = "127.0.0.1:8080"
	rBad.Header.Add("X-Forwarded-For", "198.51.100.77, not-an-ip, 10.0.0.9")
	if got := env.srv.remoteIP(rBad); got != "10.0.0.9" {
		t.Fatalf("malformed XFF remoteIP=%q, want 10.0.0.9", got)
	}

	// 2. Multi-header X-Forwarded-Proto picks rightmost valid http/https appended by nearest trusted proxy.
	rXFP := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rXFP.RemoteAddr = "127.0.0.1:8080"
	rXFP.Header.Add("X-Forwarded-Proto", "http")
	rXFP.Header.Add("X-Forwarded-Proto", "https")
	if got := env.srv.effectiveRequestScheme(rXFP); got != "https" {
		t.Fatalf("multi-header XFP scheme=%q, want https", got)
	}

	// 3. Default port normalization (:443 for https, :80 for http) in isAllowedOrigin.
	rOrig := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	rOrig.Host = "cam.example.com"
	if !env.srv.isAllowedOrigin(rOrig, "https://cam.example.com:443") {
		t.Fatal("expected https://cam.example.com:443 to match PublicURL https://cam.example.com")
	}
	rHTTP := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	rHTTP.Host = "local.test:80"
	if !env.srv.isAllowedOrigin(rHTTP, "http://local.test") {
		t.Fatal("expected http://local.test to match Host local.test:80")
	}

	// 4. /internal/mediamtx/auth peer IP guard: rejects public peer (403), allows loopback & Docker private IPs,
	// tolerates unknown MediaMTX fields, and rejects trailing JSON tokens.
	playTok := env.tokens.MintPlaybackToken("cam1", "cam_test", time.Minute)
	payloadWithUnknown := `{"action":"read","path":"cam_test","protocol":"webrtc","token":"` + playTok + `","future_mtx_field":"ignored"}`

	// External public peer -> 403 Forbidden.
	extReq := httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", strings.NewReader(payloadWithUnknown))
	extReq.RemoteAddr = "198.51.100.55:12345"
	extRec := httptest.NewRecorder()
	env.srv.ServeHTTP(extRec, extReq)
	if extRec.Code != http.StatusForbidden {
		t.Fatalf("external peer /internal/mediamtx/auth = %d, want 403", extRec.Code)
	}

	// Loopback and RFC1918/ULA private peers -> 200 OK (including unknown field tolerance).
	for _, peer := range []string{"127.0.0.1:9999", "[::1]:9999", "172.18.0.2:9999", "[fd00::2]:9999"} {
		req := httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", strings.NewReader(payloadWithUnknown))
		req.RemoteAddr = peer
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("internal peer %s /internal/mediamtx/auth = %d, want 200", peer, rec.Code)
		}
	}

	// Trailing JSON token on /internal/mediamtx/auth -> 400.
	trailReq := httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", strings.NewReader(payloadWithUnknown+`{"extra":1}`))
	trailReq.RemoteAddr = "127.0.0.1:9999"
	trailRec := httptest.NewRecorder()
	env.srv.ServeHTTP(trailRec, trailReq)
	if trailRec.Code != http.StatusBadRequest {
		t.Fatalf("trailing token /internal/mediamtx/auth = %d, want 400", trailRec.Code)
	}
}

func TestAuthNoStoreHeadersDummyHashAndConcurrentPasswordChange(t *testing.T) {
	t.Parallel()

	// Verify dummy Argon2id PHC hash exercises Argon2id verification cleanly without matching.
	if auth.VerifyPassword("any-password", dummyArgon2PHCHash) {
		t.Fatal("dummyArgon2PHCHash must never verify true")
	}

	env := newTestEnv(t)

	// 1. Verify Cache-Control: no-store on login, me, create camera, rotate token, watch start, change password.
	loginBody := `{"username":"admin","password":"test-admin-password"}`
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(loginBody))
	loginReq.RemoteAddr = "198.51.100.10:12345"
	loginRec := httptest.NewRecorder()
	env.srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || loginRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("login code=%d Cache-Control=%q", loginRec.Code, loginRec.Header().Get("Cache-Control"))
	}
	var cookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == sessionCookieName {
			cookie = c
		}
	}

	meRec := doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/auth/me", "")
	if meRec.Code != http.StatusOK || meRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("me code=%d Cache-Control=%q", meRec.Code, meRec.Header().Get("Cache-Control"))
	}

	camRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras", `{"name":"Header Cam","slug":"hdr-cam"}`)
	if camRec.Code != http.StatusCreated || camRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create camera code=%d Cache-Control=%q", camRec.Code, camRec.Header().Get("Cache-Control"))
	}
	var created struct {
		Camera struct {
			ID string `json:"id"`
		} `json:"camera"`
	}
	_ = json.Unmarshal(camRec.Body.Bytes(), &created)

	rotRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+created.Camera.ID+"/rotate-token", "")
	if rotRec.Code != http.StatusOK || rotRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("rotate-token code=%d Cache-Control=%q", rotRec.Code, rotRec.Header().Get("Cache-Control"))
	}

	watchRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+created.Camera.ID+"/watch", `{}`)
	if watchRec.Code != http.StatusOK || watchRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("watch code=%d Cache-Control=%q", watchRec.Code, watchRec.Header().Get("Cache-Control"))
	}

	// 2. Concurrent password changes from two distinct sessions: exactly one succeeds (200),
	// the loser gets 409 Conflict (or 401 if session already revoked), and only the winner's session remains valid.
	sess1 := loginSession(t, env.srv, "admin", "test-admin-password")
	sess2 := loginSession(t, env.srv, "admin", "test-admin-password")

	type pwResult struct {
		code       int
		cacheCtrl  string
		newCookie  *http.Cookie
	}
	results := make([]pwResult, 2)
	var wg sync.WaitGroup
	startCh := make(chan struct{})
	for i, sc := range []*http.Cookie{sess1, sess2} {
		i, sc := i, sc
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			body := `{"current_password":"test-admin-password","new_password":"rotated-pass-` + string(rune('1'+i)) + `"}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password", strings.NewReader(body))
			req.RemoteAddr = "198.51.100." + string(rune('1'+i)) + ":9000"
			req.AddCookie(sc)
			rec := httptest.NewRecorder()
			env.srv.ServeHTTP(rec, req)
			var nc *http.Cookie
			for _, c := range rec.Result().Cookies() {
				if c.Name == sessionCookieName {
					nc = c
				}
			}
			results[i] = pwResult{code: rec.Code, cacheCtrl: rec.Header().Get("Cache-Control"), newCookie: nc}
		}()
	}
	close(startCh)
	wg.Wait()

	okCount := 0
	var winnerCookie *http.Cookie
	for _, r := range results {
		if r.cacheCtrl != "no-store" && r.code != http.StatusUnauthorized {
			t.Fatalf("expected Cache-Control: no-store on password change, got code=%d cc=%q", r.code, r.cacheCtrl)
		}
		if r.code == http.StatusOK {
			okCount++
			winnerCookie = r.newCookie
		} else if r.code != http.StatusConflict && r.code != http.StatusUnauthorized {
			t.Fatalf("unexpected loser status %d (want 409 or 401)", r.code)
		}
	}
	if okCount != 1 || winnerCookie == nil {
		t.Fatalf("expected exactly 1 winner in concurrent password change, got results=%+v", results)
	}
	if r := doAuthReq(env.srv, winnerCookie, http.MethodGet, "/api/v1/auth/me", ""); r.Code != http.StatusOK {
		t.Fatalf("winner rotated session invalid: %d", r.Code)
	}
}

func TestStrictJSONDecodingCameraValidationConflictsAndPerRuleAlerts(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")

	// 1. Trailing JSON tokens -> 400.
	rec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras", `{"name":"A1","slug":"a1-one"}{"extra":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON token = %d, want 400", rec.Code)
	}

	// 2. Unknown JSON field -> 400.
	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras", `{"name":"A1","slug":"a1-one","bogus":123}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown JSON field = %d, want 400", rec.Code)
	}

	// 3. Oversized JSON body -> 413 Request Entity Too Large.
	bigBody := `{"name":"` + strings.Repeat("a", 20<<10) + `"}`
	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras", bigBody)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized JSON body = %d, want 413", rec.Code)
	}

	// 4. Duplicate camera slug -> 409 Conflict without leaking raw SQLite error.
	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras", `{"name":"First Cam","slug":"dup-slug"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first create = %d: %s", rec.Code, rec.Body.String())
	}
	var firstCam struct {
		Camera struct {
			ID string `json:"id"`
		} `json:"camera"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &firstCam)
	camID := firstCam.Camera.ID

	dupRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras", `{"name":"Second Cam","slug":"dup-slug"}`)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate slug = %d, want 409 (body=%s)", dupRec.Code, dupRec.Body.String())
	}
	if strings.Contains(dupRec.Body.String(), "SQLITE") || strings.Contains(dupRec.Body.String(), "UNIQUE constraint") {
		t.Fatalf("duplicate slug leaked raw SQLite error: %s", dupRec.Body.String())
	}

	// 5. Blank camera name on PATCH rejected 400; >100 rune name rejected 400.
	if r := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/cameras/"+camID, `{"name":"   "}`); r.Code != http.StatusBadRequest {
		t.Fatalf("blank PATCH camera name = %d, want 400", r.Code)
	}
	if r := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/cameras/"+camID, `{"name":"`+strings.Repeat("x", 101)+`"}`); r.Code != http.StatusBadRequest {
		t.Fatalf(">100 rune PATCH camera name = %d, want 400", r.Code)
	}

	// 6. Controls.Normalize() and TimelapseConfig.Normalize() persist normalized defaults.
	ctrlRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+camID+"/controls", `{
		"controls": {"rotation_deg": 90, "awb": ""},
		"timelapse_config": {"enabled": true, "trigger_mode": "", "interval_sec": 30, "output_fps": 24}
	}`)
	if ctrlRec.Code != http.StatusOK {
		t.Fatalf("controls update = %d: %s", ctrlRec.Code, ctrlRec.Body.String())
	}
	updatedCam, _ := env.st.GetCamera(context.Background(), camID)
	if updatedCam.Controls.AWB != "auto" || updatedCam.TimelapseConfig.TriggerMode != "layer" {
		t.Fatalf("expected normalized AWB=auto and TriggerMode=layer, got %+v / %+v", updatedCam.Controls, updatedCam.TimelapseConfig)
	}

	// 7. Invalid viewer_id on /watch (control chars, >128 chars, bad JSON).
	for _, body := range []string{
		`{"viewer_id":"bad\u0007ctrl"}`,
		`{"viewer_id":"` + strings.Repeat("v", 129) + `"}`,
		`{not-json`,
	} {
		r := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+camID+"/watch", body)
		if r.Code != http.StatusBadRequest {
			t.Fatalf("invalid watch payload %q = %d, want 400", body, r.Code)
		}
	}

	// 8. Second POST /timelapse/start while active returns 409 Conflict.
	if r := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+camID+"/timelapse/start", `{"title":"First"}`); r.Code != http.StatusOK {
		t.Fatalf("first start timelapse = %d: %s", r.Code, r.Body.String())
	}
	if r := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+camID+"/timelapse/start", `{"title":"Second"}`); r.Code != http.StatusConflict {
		t.Fatalf("second start timelapse = %d, want 409 (body=%s)", r.Code, r.Body.String())
	}

	// 9. Per-rule alert threshold validation & alert channel PATCH validation.
	if r := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/rules/print_started", `{"threshold_value":50}`); r.Code != http.StatusBadRequest {
		t.Fatalf("threshold on print_started = %d, want 400", r.Code)
	}
	if r := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/rules/quota_warn", `{"threshold_value":150}`); r.Code != http.StatusBadRequest {
		t.Fatalf("quota_warn=150 = %d, want 400", r.Code)
	}
	if r := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/rules/pi_overheat", `{"threshold_value":20}`); r.Code != http.StatusBadRequest {
		t.Fatalf("pi_overheat=20 = %d, want 400", r.Code)
	}

	// Alert channel create normalizes whitespace & PATCH supports clear_secret + rejects non-object config.
	chRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/alerts/channels", `{
		"kind": "webhook",
		"name": "Padded Hook",
		"config": {"url": "  https://hooks.example.com/ok  ", "secret": "my-hmac-secret"}
	}`)
	if chRec.Code != http.StatusCreated {
		t.Fatalf("create padded webhook = %d: %s", chRec.Code, chRec.Body.String())
	}
	var chResp struct {
		Channel protocol.AlertChannelView `json:"channel"`
	}
	_ = json.Unmarshal(chRec.Body.Bytes(), &chResp)
	if r := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/channels/"+chResp.Channel.ID, `{"config":[1,2,3]}`); r.Code != http.StatusBadRequest {
		t.Fatalf("non-object config PATCH = %d, want 400", r.Code)
	}
	clrRec := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/channels/"+chResp.Channel.ID, `{"config":{"clear_secret":true}}`)
	if clrRec.Code != http.StatusOK {
		t.Fatalf("clear_secret PATCH = %d: %s", clrRec.Code, clrRec.Body.String())
	}
	var clrResp struct {
		Channel protocol.AlertChannelView `json:"channel"`
	}
	_ = json.Unmarshal(clrRec.Body.Bytes(), &clrResp)
	if clrResp.Channel.ConfigSummary.HasSecret {
		t.Fatalf("expected HasSecret=false after clear_secret, got %+v", clrResp.Channel)
	}
}

type failingDeleteMediaStore struct {
	storage.MediaStore
	deleteErr error
}

func (f *failingDeleteMediaStore) Delete(ctx context.Context, key string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.MediaStore.Delete(ctx, key)
}

func TestMediaProxyErrorHeadersHEADEmptyBodyIMSRangesAndSanitizedDelete(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	cam, _ := env.st.CreateCamera(ctx, "Range Cam", "range-cam", "h-rng")
	videoKey := "cameras/range-cam/timelapses/2026/12/v.mp4"
	thumbKey := "cameras/range-cam/timelapses/2026/12/v.jpg"
	snapKey := "cameras/range-cam/snapshots/2026/12/s.jpg"
	videoContent := []byte("0123456789abcdef") // 16 bytes
	thumbContent := []byte("thumb")            // 5 bytes
	snapContent := []byte("snapshot-jpeg")     // 13 bytes

	_ = env.ms.Put(ctx, videoKey, bytes.NewReader(videoContent), int64(len(videoContent)), "video/mp4")
	_ = env.ms.Put(ctx, thumbKey, bytes.NewReader(thumbContent), int64(len(thumbContent)), "image/jpeg")
	_ = env.ms.Put(ctx, snapKey, bytes.NewReader(snapContent), int64(len(snapContent)), "image/jpeg")

	videoItem, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "Vid", ObjectKey: videoKey, ThumbKey: thumbKey,
		ContentType: "video/mp4", SizeBytes: int64(len(videoContent)),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem video: %v", err)
	}
	noThumbKey := "cameras/range-cam/timelapses/2026/12/v-nothumb.mp4"
	_ = env.ms.Put(ctx, noThumbKey, bytes.NewReader(videoContent), int64(len(videoContent)), "video/mp4")
	noThumbItem, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "NoThumb", ObjectKey: noThumbKey, ThumbKey: "",
		ContentType: "video/mp4", SizeBytes: int64(len(videoContent)),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem noThumb: %v", err)
	}
	missingObjItem, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "Missing", ObjectKey: "cameras/range-cam/timelapses/2026/12/gone.mp4",
		ThumbKey: "cameras/range-cam/timelapses/2026/12/gone.jpg", ContentType: "video/mp4", SizeBytes: 999,
	})
	if err != nil {
		t.Fatalf("CreateMediaItem missing: %v", err)
	}
	snapItem, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "Snap", ObjectKey: snapKey, ThumbKey: snapKey,
		ContentType: "image/jpeg", SizeBytes: int64(len(snapContent)),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem snap: %v", err)
	}

	assertNoCacheHeaders := func(t *testing.T, rec *httptest.ResponseRecorder, label string) {
		t.Helper()
		for _, hdr := range []string{"ETag", "Last-Modified", "Accept-Ranges", "Cache-Control"} {
			if v := rec.Header().Get(hdr); v != "" {
				t.Fatalf("%s unexpectedly set header %s=%q on error status %d", label, hdr, v, rec.Code)
			}
		}
	}

	// 1. Missing storage object 404 must NOT carry ETag/Cache-Control/Last-Modified/Accept-Ranges.
	rec := doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/media/"+missingObjItem.ID+"/file", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing object GET = %d, want 404", rec.Code)
	}
	assertNoCacheHeaders(t, rec, "GET missing object 404")

	// 2. HEAD error paths return empty body (RFC 9110 §9.3.2) and no cache headers.
	for _, path := range []string{
		"/api/v1/media/does-not-exist/file",
		"/api/v1/media/" + noThumbItem.ID + "/thumb",
		"/api/v1/media/" + missingObjItem.ID + "/file",
	} {
		rec = doAuthReq(env.srv, cookie, http.MethodHead, path, "")
		if rec.Code != http.StatusNotFound || rec.Body.Len() != 0 {
			t.Fatalf("HEAD %s = code %d bodyLen=%d, want 404 with empty body", path, rec.Code, rec.Body.Len())
		}
		assertNoCacheHeaders(t, rec, "HEAD "+path)
	}

	// 3. If-Modified-Since returns 304 Not Modified with ZERO MediaStore calls.
	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)
	imsReq := httptest.NewRequest(http.MethodGet, "/api/v1/media/"+videoItem.ID+"/file", nil)
	imsReq.AddCookie(cookie)
	imsReq.Header.Set("If-Modified-Since", time.Now().UTC().Add(time.Minute).Format(http.TimeFormat))
	imsRec := httptest.NewRecorder()
	env.srv.ServeHTTP(imsRec, imsReq)
	if imsRec.Code != http.StatusNotModified || imsRec.Header().Get("ETag") == "" {
		t.Fatalf("If-Modified-Since = code %d ETag=%q, want 304 with ETag", imsRec.Code, imsRec.Header().Get("ETag"))
	}
	if env.ms.headCalls.Load() != 0 || env.ms.getRangeCalls.Load() != 0 {
		t.Fatalf("If-Modified-Since 304 made storage calls: head=%d getRange=%d", env.ms.headCalls.Load(), env.ms.getRangeCalls.Load())
	}

	// 4. Thumbnail 416 Content-Range:
	// (a) Video thumbnail present -> Content-Range uses thumb size (5), NOT video size (16), and no cache headers.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/media/"+videoItem.ID+"/thumb", nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=100-200")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */5" {
		t.Fatalf("video thumb 416: code=%d cr=%q, want 416 bytes */5", rec.Code, rec.Header().Get("Content-Range"))
	}
	assertNoCacheHeaders(t, rec, "video thumb 416")

	// (b) Missing video thumbnail with malformed range -> Head fails -> MUST omit Content-Range (never substitute MP4 size 999!).
	req = httptest.NewRequest(http.MethodGet, "/api/v1/media/"+missingObjItem.ID+"/thumb", nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=10-5")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "" {
		t.Fatalf("missing thumb 416 should omit Content-Range, got code=%d cr=%q", rec.Code, rec.Header().Get("Content-Range"))
	}

	// (c) Snapshot thumbnail (ThumbKey == ObjectKey) -> 416 uses item.SizeBytes (13) with ZERO Head calls.
	env.ms.headCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, "/api/v1/media/"+snapItem.ID+"/thumb", nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=99-100")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */13" {
		t.Fatalf("snapshot thumb 416: code=%d cr=%q, want 416 bytes */13", rec.Code, rec.Header().Get("Content-Range"))
	}
	if env.ms.headCalls.Load() != 0 {
		t.Fatalf("snapshot thumb 416 should skip Head, got headCalls=%d", env.ms.headCalls.Load())
	}

	// 5. Signed ranges rejected 416; overflow endStr/suffix clamped per RFC 9110 §14.1.2; multi-header Range -> 200 OK.
	for _, badRange := range []string{"bytes=+0-5", "bytes=0-+5", "bytes=-+4", "bytes=--4"} {
		req = httptest.NewRequest(http.MethodGet, "/api/v1/media/"+videoItem.ID+"/file", nil)
		req.AddCookie(cookie)
		req.Header.Set("Range", badRange)
		rec = httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("signed range %q = %d, want 416", badRange, rec.Code)
		}
	}

	// Overflow endStr -> clamped to EOF (-1) -> serves 206 bytes 2-15/16.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/media/"+videoItem.ID+"/file", nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=2-999999999999999999999999999")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "23456789abcdef" {
		t.Fatalf("overflow endStr range: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Overflow suffix -> clamped to MaxInt64 -> serves 206 full 16 bytes.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/media/"+videoItem.ID+"/file", nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=-999999999999999999999999999")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != string(videoContent) {
		t.Fatalf("overflow suffix range: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Multiple Range headers -> combined with "," -> falls back to 200 OK full body.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/media/"+videoItem.ID+"/file", nil)
	req.AddCookie(cookie)
	req.Header.Add("Range", "bytes=0-1")
	req.Header.Add("Range", "bytes=4-5")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(videoContent) {
		t.Fatalf("multi-header Range should fall back to 200 full body, got code=%d body=%q", rec.Code, rec.Body.String())
	}

	// 6. handleDeleteMedia sanitizes storage errors (never leaks OCI bucket/namespace/URL/opc-request-id).
	failMS := &failingDeleteMediaStore{
		MediaStore: env.ms,
		deleteErr:  errors.New("oci delete https://objectstorage.eu-frankfurt-1.oraclecloud.com/n/secretns/b/secretbucket opc-request-id=REQ12345"),
	}
	failMediaMgr := media.NewManager(media.Options{
		Store:      env.st,
		MediaStore: failMS,
		Hub:        env.hub,
		Tokens:     env.tokens,
		StagingDir: t.TempDir(),
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = failMediaMgr.Shutdown(shutCtx)
	})
	env.srv.deps.Media = failMediaMgr

	delRec := doAuthReq(env.srv, cookie, http.MethodDelete, "/api/v1/media/"+videoItem.ID, "")
	if delRec.Code != http.StatusInternalServerError {
		t.Fatalf("failing delete media = %d, want 500", delRec.Code)
	}
	if strings.Contains(delRec.Body.String(), "secretns") || strings.Contains(delRec.Body.String(), "secretbucket") || strings.Contains(delRec.Body.String(), "REQ12345") {
		t.Fatalf("delete media response leaked raw storage error: %s", delRec.Body.String())
	}
	if !strings.Contains(delRec.Body.String(), "delete media failed") {
		t.Fatalf("expected sanitized delete media error, got %s", delRec.Body.String())
	}
}

func TestLoginEmptyPasswordFastFailAndInternalPeerForwardingRejection(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)

	// 1. Empty password / empty username / >1024-byte password fail fast with 401
	// for both existing ("admin") and unknown ("ghost") users without running Argon2id.
	cases := []struct {
		name string
		body string
	}{
		{"existing user empty password", `{"username":"admin","password":""}`},
		{"unknown user empty password", `{"username":"ghost","password":""}`},
		{"empty username", `{"username":"   ","password":"some-password"}`},
		{"overlong password existing user", `{"username":"admin","password":"` + strings.Repeat("a", 1025) + `"}`},
		{"overlong password unknown user", `{"username":"ghost","password":"` + strings.Repeat("a", 1025) + `"}`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(tc.body))
			req.RemoteAddr = "198.51.100." + string(rune('1'+i)) + ":9999"
			rec := httptest.NewRecorder()
			env.srv.ServeHTTP(rec, req)
			elapsed := time.Since(start)
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "invalid username or password") {
				t.Fatalf("got code=%d body=%s", rec.Code, rec.Body.String())
			}
			// Argon2id (m=65536, t=3) takes tens of ms; fast-fail should complete well under 15ms.
			if elapsed > 50*time.Millisecond {
				t.Fatalf("expected fast-fail without Argon2id, took %s", elapsed)
			}
		})
	}

	// 2. /internal/mediamtx/auth rejects proxy forwarding headers even from loopback/private peers,
	// and rejects public IPs even if listed in TrustedProxies.
	env.srv.deps.Config.TrustedProxies = append(env.srv.deps.Config.TrustedProxies, netip.MustParsePrefix("203.0.113.0/24"))
	playTok := env.tokens.MintPlaybackToken("cam1", "cam_test", time.Minute)
	validBody := `{"action":"read","path":"cam_test","protocol":"webrtc","token":"` + playTok + `"}`

	rejectCases := []struct {
		name   string
		remote string
		hdrKey string
		hdrVal string
	}{
		{"loopback with X-Forwarded-For", "127.0.0.1:9999", "X-Forwarded-For", "198.51.100.1"},
		{"private with Forwarded", "172.18.0.2:9999", "Forwarded", "for=198.51.100.1"},
		{"loopback with X-Forwarded-Host", "127.0.0.1:9999", "X-Forwarded-Host", "cam.example.com"},
		{"public IP in TrustedProxies", "203.0.113.10:9999", "", ""},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/internal/mediamtx/auth", strings.NewReader(validBody))
			req.RemoteAddr = tc.remote
			if tc.hdrKey != "" {
				req.Header.Set(tc.hdrKey, tc.hdrVal)
			}
			rec := httptest.NewRecorder()
			env.srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s: got %d, want 403", tc.name, rec.Code)
			}
		})
	}
}

type failingSnapshotTranscoder struct {
	err error
}

func (f *failingSnapshotTranscoder) ExtractRTSPFrame(context.Context, string) ([]byte, error) {
	return nil, f.err
}
func (f *failingSnapshotTranscoder) GenerateThumbnail(context.Context, string, string) error {
	return nil
}
func (f *failingSnapshotTranscoder) AssembleTimelapse(context.Context, string, string, int, int) error {
	return nil
}
func (f *failingSnapshotTranscoder) ApplyRotationMetadata(context.Context, string, string, int) error {
	return nil
}

func TestSanitizedSnapshotRecordingErrorsAndAlertChannelStrictNestedConfig(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	cam, err := env.st.CreateCamera(ctx, "Err Cam", "err-cam", "hash-err")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// 1. Offline camera returns safe domain error "camera is offline".
	rec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/snapshot", "")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "camera is offline") {
		t.Fatalf("offline snapshot = %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Streaming camera with raw ffmpeg/OCI error -> sanitized "snapshot capture failed" with zero secret leakage.
	sessID := env.hub.RegisterEdge(cam, &fakeEdge{})
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	env.hub.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	failMgr := media.NewManager(media.Options{
		Store:      env.st,
		MediaStore: env.ms,
		Hub:        env.hub,
		Tokens:     env.tokens,
		Transcoder: &failingSnapshotTranscoder{err: errors.New("ffmpeg rtsp://internal:RAW_MTX_SECRET@mediamtx:8554 failed oci bucket=secretbucket")},
		StagingDir: t.TempDir(),
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = failMgr.Shutdown(shutCtx)
	})
	env.srv.deps.Media = failMgr

	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/snapshot", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("failing snapshot = %d, want 502", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "RAW_MTX_SECRET") || strings.Contains(rec.Body.String(), "secretbucket") {
		t.Fatalf("snapshot error leaked internal details: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "snapshot capture failed") {
		t.Fatalf("expected sanitized snapshot error, got %s", rec.Body.String())
	}

	// 3. setRecording with failing MediaMTX API -> sanitized "failed to update recording state".
	badMTX := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal mediamtx secret stacktrace"))
	}))
	defer badMTX.Close()
	env.srv.deps.MediaMTX = mediamtx.NewClient(badMTX.URL, "MTX_INTERNAL_TOK")

	rec = doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/recording/start", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("failing recording start = %d, want 502", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "MTX_INTERNAL_TOK") || strings.Contains(rec.Body.String(), "stacktrace") || strings.Contains(rec.Body.String(), badMTX.URL) {
		t.Fatalf("recording error leaked MediaMTX details: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "failed to update recording state") {
		t.Fatalf("expected sanitized recording error, got %s", rec.Body.String())
	}

	// 4. POST and PATCH alert channels reject unknown nested config keys with 400.
	if r := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/alerts/channels", `{
		"kind":"webhook","name":"Bad Nested","config":{"url":"https://hooks.example.com/a1","extra_nested":true}
	}`); r.Code != http.StatusBadRequest {
		t.Fatalf("POST alert channel with unknown nested key = %d, want 400", r.Code)
	}
	okCh := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/alerts/channels", `{
		"kind":"webhook","name":"Valid Hook","config":{"url":"https://hooks.example.com/a1"}
	}`)
	if okCh.Code != http.StatusCreated {
		t.Fatalf("POST valid alert channel = %d: %s", okCh.Code, okCh.Body.String())
	}
	var chResp struct {
		Channel protocol.AlertChannelView `json:"channel"`
	}
	_ = json.Unmarshal(okCh.Body.Bytes(), &chResp)
	if r := doAuthReq(env.srv, cookie, http.MethodPatch, "/api/v1/alerts/channels/"+chResp.Channel.ID, `{
		"config":{"url":"https://hooks.example.com/a2","unknown_nested":123}
	}`); r.Code != http.StatusBadRequest {
		t.Fatalf("PATCH alert channel with unknown nested key = %d, want 400", r.Code)
	}
}

func TestMediaProxyZeroWasted416CallsRangeIfRangeMultiINMHeadAndDownload(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	cam, _ := env.st.CreateCamera(ctx, "EdgeRange Cam", "edgerange-cam", "h-er")
	videoKey := "cameras/edgerange-cam/timelapses/2026/12/v.mp4"
	thumbKey := "cameras/edgerange-cam/timelapses/2026/12/v.jpg"
	videoContent := []byte("0123456789abcdef") // 16 bytes
	thumbContent := []byte("thumb")            // 5 bytes

	_ = env.ms.Put(ctx, videoKey, bytes.NewReader(videoContent), int64(len(videoContent)), "video/mp4")
	_ = env.ms.Put(ctx, thumbKey, bytes.NewReader(thumbContent), int64(len(thumbContent)), "image/jpeg")

	item, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "Clip",
		ObjectKey: videoKey, ThumbKey: thumbKey,
		ContentType: "video/mp4", SizeBytes: int64(len(videoContent)),
		CreatedAt: time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("CreateMediaItem: %v", err)
	}
	fileURL := "/api/v1/media/" + item.ID + "/file"
	thumbURL := "/api/v1/media/" + item.ID + "/thumb"
	fileETag := `"` + item.ID + `-file"`
	lastMod := item.CreatedAt.UTC().Truncate(time.Second)

	// 1. Out-of-bounds file range short-circuits locally with ZERO GetRange and ZERO Head calls!
	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)
	req := httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=16-20")
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */16" {
		t.Fatalf("out-of-bounds file range: code=%d cr=%q", rec.Code, rec.Header().Get("Content-Range"))
	}
	if env.ms.headCalls.Load() != 0 || env.ms.getRangeCalls.Load() != 0 {
		t.Fatalf("out-of-bounds file range should make 0 storage calls, got head=%d getRange=%d", env.ms.headCalls.Load(), env.ms.getRangeCalls.Load())
	}

	// 2. Thumbnail 416 uses RangeNotSatisfiableError.TotalSize (5) with ZERO Head calls!
	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, thumbURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=50-60")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */5" {
		t.Fatalf("thumb 416: code=%d cr=%q", rec.Code, rec.Header().Get("Content-Range"))
	}
	if env.ms.headCalls.Load() != 0 || env.ms.getRangeCalls.Load() != 1 {
		t.Fatalf("thumb 416 should skip Head using TotalSize: head=%d getRange=%d", env.ms.headCalls.Load(), env.ms.getRangeCalls.Load())
	}

	// 3. Multi-header If-None-Match returns 304 with ZERO storage calls.
	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Add("If-None-Match", `"other-etag"`)
	req.Header.Add("If-None-Match", fileETag)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("multi-header If-None-Match = %d, want 304", rec.Code)
	}
	if env.ms.headCalls.Load() != 0 || env.ms.getRangeCalls.Load() != 0 {
		t.Fatalf("multi-header INM 304 made storage calls: head=%d getRange=%d", env.ms.headCalls.Load(), env.ms.getRangeCalls.Load())
	}

	// 4. Internal whitespace Range and zero-suffix Range return 416.
	for _, bad := range []string{"bytes=0 - 5", "bytes=- 4", "bytes=-0"} {
		req = httptest.NewRequest(http.MethodGet, fileURL, nil)
		req.AddCookie(cookie)
		req.Header.Set("Range", bad)
		rec = httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("Range %q = %d, want 416", bad, rec.Code)
		}
	}

	// 5. Open-ended "bytes=4-" returns 206 with bytes 4..15.
	req = httptest.NewRequest(http.MethodGet, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=4-")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "456789abcdef" || rec.Header().Get("Content-Range") != "bytes 4-15/16" {
		t.Fatalf("open-ended range: code=%d body=%q cr=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}

	// 6. If-Range matrix: strong ETag, weak ETag, matching HTTP-date, mismatching HTTP-date.
	ifRangeCases := []struct {
		name     string
		ifRange  string
		wantCode int
		wantBody string
	}{
		{"strong ETag matches", fileETag, http.StatusPartialContent, "0123"},
		{"weak ETag never matches", "W/" + fileETag, http.StatusOK, string(videoContent)},
		{"matching HTTP-date", lastMod.Format(http.TimeFormat), http.StatusPartialContent, "0123"},
		{"mismatching HTTP-date", lastMod.Add(-time.Minute).Format(http.TimeFormat), http.StatusOK, string(videoContent)},
	}
	for _, tc := range ifRangeCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, fileURL, nil)
			req.AddCookie(cookie)
			req.Header.Set("Range", "bytes=0-3")
			req.Header.Set("If-Range", tc.ifRange)
			rec := httptest.NewRecorder()
			env.srv.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode || rec.Body.String() != tc.wantBody {
				t.Fatalf("If-Range=%q: got code=%d body=%q, want code=%d body=%q", tc.ifRange, rec.Code, rec.Body.String(), tc.wantCode, tc.wantBody)
			}
		})
	}

	// 7. HEAD + Range returns 200 OK full Content-Length with empty body; HEAD + If-None-Match returns 304 with 0 storage calls.
	req = httptest.NewRequest(http.MethodHead, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=0-3")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "16" {
		t.Fatalf("HEAD+Range: code=%d bodyLen=%d cl=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
	}

	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)
	req = httptest.NewRequest(http.MethodHead, fileURL, nil)
	req.AddCookie(cookie)
	req.Header.Set("If-None-Match", fileETag)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || env.ms.headCalls.Load() != 0 {
		t.Fatalf("HEAD+INM: code=%d bodyLen=%d headCalls=%d", rec.Code, rec.Body.Len(), env.ms.headCalls.Load())
	}

	// 8. ?download=1 sets Content-Disposition attachment filename for mp4 and jpg.
	rec = doAuthReq(env.srv, cookie, http.MethodGet, fileURL+"?download=1", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Disposition") != `attachment; filename="`+item.ID+`.mp4"` {
		t.Fatalf("mp4 ?download=1: code=%d cd=%q", rec.Code, rec.Header().Get("Content-Disposition"))
	}
	rec = doAuthReq(env.srv, cookie, http.MethodGet, thumbURL+"?download=1", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Disposition") != `attachment; filename="`+item.ID+`.jpg"` {
		t.Fatalf("jpg ?download=1: code=%d cd=%q", rec.Code, rec.Header().Get("Content-Disposition"))
	}
}

func TestMediaProxyZeroByteRangeNotSatisfiableWithoutHeadCalls(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	cam, err := env.st.CreateCamera(ctx, "Zero Byte Cam", "zero-byte-cam", "h-zb")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// 1. 0-byte thumbnail (separate ThumbKey from video).
	videoKey := "cameras/zero-byte-cam/timelapses/2026/12/v.mp4"
	emptyThumbKey := "cameras/zero-byte-cam/timelapses/2026/12/v-empty.jpg"
	_ = env.ms.Put(ctx, videoKey, bytes.NewReader([]byte("0123456789abcdef")), 16, "video/mp4")
	_ = env.ms.Put(ctx, emptyThumbKey, bytes.NewReader(nil), 0, "image/jpeg")
	thumbItem, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "timelapse", Title: "EmptyThumb",
		ObjectKey: videoKey, ThumbKey: emptyThumbKey, ContentType: "video/mp4", SizeBytes: 16,
	})
	if err != nil {
		t.Fatalf("CreateMediaItem thumbItem: %v", err)
	}

	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/media/"+thumbItem.ID+"/thumb", nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=0-3")
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */0" {
		t.Fatalf("0-byte thumb range: code=%d cr=%q, want 416 bytes */0", rec.Code, rec.Header().Get("Content-Range"))
	}
	if env.ms.headCalls.Load() != 0 {
		t.Fatalf("0-byte thumb 416 should not call MediaStore.Head, got headCalls=%d", env.ms.headCalls.Load())
	}

	// 2. 0-byte object whose SQLite SizeBytes is stale (non-zero, e.g. 64).
	emptyObjKey := "cameras/zero-byte-cam/snapshots/2026/12/stale.jpg"
	_ = env.ms.Put(ctx, emptyObjKey, bytes.NewReader(nil), 0, "image/jpeg")
	staleItem, err := env.st.CreateMediaItem(ctx, store.MediaItem{
		CameraID: cam.ID, Kind: "snapshot", Title: "StaleZero",
		ObjectKey: emptyObjKey, ThumbKey: emptyObjKey, ContentType: "image/jpeg", SizeBytes: 64,
	})
	if err != nil {
		t.Fatalf("CreateMediaItem staleItem: %v", err)
	}

	env.ms.headCalls.Store(0)
	env.ms.getRangeCalls.Store(0)
	req = httptest.NewRequest(http.MethodGet, "/api/v1/media/"+staleItem.ID+"/file", nil)
	req.AddCookie(cookie)
	req.Header.Set("Range", "bytes=0-10")
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || rec.Header().Get("Content-Range") != "bytes */0" {
		t.Fatalf("0-byte stale SizeBytes range: code=%d cr=%q, want 416 bytes */0", rec.Code, rec.Header().Get("Content-Range"))
	}
	if env.ms.headCalls.Load() != 0 {
		t.Fatalf("0-byte stale SizeBytes 416 should not call MediaStore.Head, got headCalls=%d", env.ms.headCalls.Load())
	}
}

func TestRestartStreamPasswordLimitsAndAdditionalHTTPRoutes(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	ctx := context.Background()

	// 1. GET /api/v1/info
	infoRec := httptest.NewRecorder()
	env.srv.ServeHTTP(infoRec, httptest.NewRequest(http.MethodGet, "/api/v1/info", nil))
	if infoRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/info = %d: %s", infoRec.Code, infoRec.Body.String())
	}
	var infoResp struct {
		Service        string   `json:"service"`
		Version        string   `json:"version"`
		StorageDriver  string   `json:"storage_driver"`
		IngestProtocol string   `json:"ingest_protocol"`
		BambuMQTTMode  string   `json:"bambu_mqtt_mode"`
		Playback       []string `json:"playback"`
	}
	if err := json.Unmarshal(infoRec.Body.Bytes(), &infoResp); err != nil {
		t.Fatalf("decode /api/v1/info: %v", err)
	}
	if infoResp.Service != "a1cam-backend" || infoResp.StorageDriver != "local" || infoResp.IngestProtocol != "srt" || infoResp.BambuMQTTMode != "read-only" {
		t.Fatalf("unexpected /api/v1/info response: %+v", infoResp)
	}

	// 2. Seed camera, verify GET /api/v1/cameras, handleRestartStream (409 offline, 202 online, 502 transport failure).
	cam, err := env.st.CreateCamera(ctx, "Routes Cam", "routes-cam", "h-routes")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	listRec := doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/cameras", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/cameras = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Cameras []cameraView `json:"cameras"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil || len(listResp.Cameras) != 1 || listResp.Cameras[0].ID != cam.ID {
		t.Fatalf("unexpected GET /api/v1/cameras: %s (err=%v)", listRec.Body.String(), err)
	}

	// Offline restart -> 409 "camera is offline".
	offRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/restart", "")
	if offRec.Code != http.StatusConflict || !strings.Contains(offRec.Body.String(), "camera is offline") {
		t.Fatalf("offline restart = %d: %s", offRec.Code, offRec.Body.String())
	}

	// Online restart -> 202 "restarting".
	edgeOK := &fakeEdge{}
	env.hub.RegisterEdge(cam, edgeOK)
	okRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/restart", "")
	if okRec.Code != http.StatusAccepted || !strings.Contains(okRec.Body.String(), "restarting") {
		t.Fatalf("online restart = %d: %s", okRec.Code, okRec.Body.String())
	}

	// Failing transport restart -> sanitized 502 "failed to restart stream" (never leaks raw error).
	edgeFail := &fakeEdge{sendErr: errors.New("raw internal ws write pipe secret-addr=10.9.8.7")}
	env.hub.RegisterEdge(cam, edgeFail)
	failRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/restart", "")
	if failRec.Code != http.StatusBadGateway {
		t.Fatalf("transport failure restart = %d, want 502 (body=%s)", failRec.Code, failRec.Body.String())
	}
	if strings.Contains(failRec.Body.String(), "secret-addr") || strings.Contains(failRec.Body.String(), "pipe") {
		t.Fatalf("restart error leaked raw transport error: %s", failRec.Body.String())
	}
	if !strings.Contains(failRec.Body.String(), "failed to restart stream") {
		t.Fatalf("expected sanitized restart error, got %s", failRec.Body.String())
	}

	// 3. DELETE /api/v1/cameras/{id}/watch releases viewer lease.
	env.hub.RegisterEdge(cam, &fakeEdge{})
	watchRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/watch", `{"viewer_id":"v-del-test"}`)
	if watchRec.Code != http.StatusOK || env.hub.Runtime(cam.ID).ViewerCount != 1 {
		t.Fatalf("watch start failed: code=%d vc=%d", watchRec.Code, env.hub.Runtime(cam.ID).ViewerCount)
	}
	delWatchRec := doAuthReq(env.srv, cookie, http.MethodDelete, "/api/v1/cameras/"+cam.ID+"/watch?viewer_id=v-del-test", "")
	if delWatchRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /watch = %d, want 204", delWatchRec.Code)
	}
	if env.hub.Runtime(cam.ID).ViewerCount != 0 {
		t.Fatalf("expected ViewerCount=0 after DELETE /watch, got %d", env.hub.Runtime(cam.ID).ViewerCount)
	}

	// 4. POST /api/v1/cameras/{id}/recording/stop updates MediaMTX + Hub recording state.
	var mtxRecCalls atomic.Int32
	mtxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mtxRecCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer mtxSrv.Close()
	env.srv.deps.MediaMTX = mediamtx.NewClient(mtxSrv.URL, "internal-tok")

	startRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/recording/start", "")
	if startRec.Code != http.StatusOK || !env.hub.Runtime(cam.ID).Recording {
		t.Fatalf("recording/start = %d rec=%v", startRec.Code, env.hub.Runtime(cam.ID).Recording)
	}
	stopRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/recording/stop", "")
	if stopRec.Code != http.StatusOK || env.hub.Runtime(cam.ID).Recording {
		t.Fatalf("recording/stop = %d rec=%v body=%s", stopRec.Code, env.hub.Runtime(cam.ID).Recording, stopRec.Body.String())
	}
	if mtxRecCalls.Load() < 2 {
		t.Fatalf("expected MediaMTX called for start and stop, calls=%d", mtxRecCalls.Load())
	}

	// 5. DELETE /api/v1/alerts/channels/{id} (204 / 404) & GET /api/v1/alerts/events.
	ch, err := env.st.CreateAlertChannel(ctx, store.AlertChannel{
		Kind: "webhook", Name: "Delete Me", ConfigJSON: `{"url":"https://hooks.example.com/del"}`, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateAlertChannel: %v", err)
	}
	delChRec := doAuthReq(env.srv, cookie, http.MethodDelete, "/api/v1/alerts/channels/"+ch.ID, "")
	if delChRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE alert channel = %d, want 204", delChRec.Code)
	}
	delCh404 := doAuthReq(env.srv, cookie, http.MethodDelete, "/api/v1/alerts/channels/"+ch.ID, "")
	if delCh404.Code != http.StatusNotFound {
		t.Fatalf("DELETE missing alert channel = %d, want 404", delCh404.Code)
	}

	if _, err := env.st.RecordAlertEvent(ctx, store.AlertEvent{
		CameraID: cam.ID, RuleKey: "print_finished", DedupeKey: "ev:1", Message: "Print done",
	}); err != nil {
		t.Fatalf("RecordAlertEvent: %v", err)
	}
	evRec := doAuthReq(env.srv, cookie, http.MethodGet, "/api/v1/alerts/events", "")
	if evRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/alerts/events = %d: %s", evRec.Code, evRec.Body.String())
	}
	var evResp struct {
		Events []store.AlertEvent `json:"events"`
	}
	if err := json.Unmarshal(evRec.Body.Bytes(), &evResp); err != nil || len(evResp.Events) != 1 || evResp.Events[0].Message != "Print done" {
		t.Fatalf("unexpected alert events response: %s (err=%v)", evRec.Body.String(), err)
	}

	// 6. POST /api/v1/auth/password validation 400s, per-IP rate limiting, and per-account rate limiting.
	// Use a dedicated fresh testEnv for clean rate-limiter buckets.
	pwEnvIP := newTestEnv(t)
	pwCookieIP := loginSession(t, pwEnvIP.srv, "admin", "test-admin-password")
	// Validation 400s (missing current_password / short new_password / >1024-byte new_password).
	for _, body := range []string{
		`{"current_password":"","new_password":"long-valid-password"}`,
		`{"current_password":"test-admin-password","new_password":"short"}`,
		`{"current_password":"test-admin-password","new_password":"` + strings.Repeat("x", 1025) + `"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password", strings.NewReader(body))
		req.RemoteAddr = "198.51.100.20:1111"
		req.AddCookie(pwCookieIP)
		rec := httptest.NewRecorder()
		pwEnvIP.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("password validation %s = %d, want 400 (body=%s)", body, rec.Code, rec.Body.String())
		}
	}
	// Exhaust remaining 2 tokens from the same IP (burst=5) -> 6th request gets 429 + Retry-After from per-IP limiter.
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password", strings.NewReader(`{"current_password":"wrong","new_password":"brand-new-password"}`))
		req.RemoteAddr = "198.51.100.20:1111"
		req.AddCookie(pwCookieIP)
		rec := httptest.NewRecorder()
		pwEnvIP.srv.ServeHTTP(rec, req)
		if i < 2 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("per-IP password attempt %d = %d, want 401", i, rec.Code)
		}
		if i == 2 {
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("expected per-IP 429 with Retry-After, got code=%d ra=%q body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
			}
		}
	}

	// Per-account rate limiting across distinct client IPs (burst=5).
	pwEnvAcct := newTestEnv(t)
	pwCookieAcct := loginSession(t, pwEnvAcct.srv, "admin", "test-admin-password")
	for i := 0; i < 6; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password", strings.NewReader(`{"current_password":"wrong","new_password":"brand-new-password"}`))
		req.RemoteAddr = "198.51.100." + string(rune('1'+i)) + ":2222"
		req.AddCookie(pwCookieAcct)
		rec := httptest.NewRecorder()
		pwEnvAcct.srv.ServeHTTP(rec, req)
		if i < 5 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("per-account password attempt %d = %d, want 401", i, rec.Code)
		}
		if i == 5 {
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("expected per-account 429 with Retry-After, got code=%d ra=%q body=%s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
			}
		}
	}
}
