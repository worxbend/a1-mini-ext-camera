package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func TestEdgeWebSocketAuthDispatchAndDisconnect(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	plainTok, tokHash, err := auth.GenerateCameraToken()
	if err != nil {
		t.Fatalf("GenerateCameraToken: %v", err)
	}
	cam, err := env.st.CreateCamera(ctx, "Edge WS Cam", "edge-ws-cam", tokHash)
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	ts := httptest.NewServer(env.srv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/agent/v1/ws"

	// 1. Missing bearer token rejected with 401.
	_, resp, err := websocket.Dial(ctx, wsURL, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer token, got resp=%v err=%v", resp, err)
	}

	// 2. Invalid bearer token rejected with 401.
	_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer invalid-token"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with invalid token, got resp=%v err=%v", resp, err)
	}

	// 3. Valid bearer token connects and dispatches envelopes into Hub.
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + plainTok}},
	})
	if err != nil {
		t.Fatalf("websocket.Dial edge: %v", err)
	}

	helloEnv, _ := protocol.NewEnvelope(protocol.TypeHello, "", protocol.HelloPayload{
		EdgeVersion: "0.1.0-test",
		Hostname:    "pi-zero-2w",
		Arch:        "arm64",
	})
	helloBytes, _ := json.Marshal(helloEnv)
	if err := conn.Write(dialCtx, websocket.MessageText, helloBytes); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusLive,
	})
	liveBytes, _ := json.Marshal(liveEnv)
	if err := conn.Write(dialCtx, websocket.MessageText, liveBytes); err != nil {
		t.Fatalf("write stream_state: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rt := env.hub.Runtime(cam.ID)
		if rt.Online && rt.Hello != nil && rt.Hello.Hostname == "pi-zero-2w" && rt.Stream == protocol.StreamStatusLive {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rt := env.hub.Runtime(cam.ID)
	if !rt.Online || rt.Hello == nil || rt.Hello.Hostname != "pi-zero-2w" || rt.Stream != protocol.StreamStatusLive {
		t.Fatalf("unexpected hub runtime after edge envelopes: %+v", rt)
	}

	updatedCam, err := env.st.GetCamera(ctx, cam.ID)
	if err != nil || updatedCam.LastSeenAt == nil {
		t.Fatalf("expected camera last_seen_at updated on connect, cam=%+v err=%v", updatedCam, err)
	}

	// 4. Close connection -> Hub unregisters edge cleanly.
	_ = conn.Close(websocket.StatusNormalClosure, "bye")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !env.hub.IsOnline(cam.ID) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if env.hub.IsOnline(cam.ID) {
		t.Fatal("expected edge camera offline after WS close")
	}
}

func TestEdgeFrameUploadAuthBoundsAndStorage(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	cam, err := env.st.CreateCamera(ctx, "Frame Cam", "frame-cam", "tokhash-frame")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	// 1. Missing/invalid upload token -> 401.
	req := httptest.NewRequest(http.MethodPost, "/agent/v1/frames", bytes.NewReader([]byte("jpeg")))
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing upload token = %d, want 401", rec.Code)
	}

	// 2. Empty body -> 400.
	tokEmpty := env.tokens.MintUploadToken(cam.ID, "snapshot", "", 0, time.Minute)
	req = httptest.NewRequest(http.MethodPost, "/agent/v1/frames", bytes.NewReader(nil))
	req.Header.Set("X-Upload-Token", tokEmpty)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty frame body = %d, want 400", rec.Code)
	}

	// 3. Valid upload stores snapshot and returns 201.
	tokOK := env.tokens.MintUploadToken(cam.ID, "snapshot", "", 0, time.Minute)
	req = httptest.NewRequest(http.MethodPost, "/agent/v1/frames", bytes.NewReader([]byte("fake-jpeg-bytes")))
	req.Header.Set("X-Upload-Token", tokOK)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid frame upload = %d: %s", rec.Code, rec.Body.String())
	}

	// Reusing single-use token fails with 401.
	req = httptest.NewRequest(http.MethodPost, "/agent/v1/frames", bytes.NewReader([]byte("replay")))
	req.Header.Set("X-Upload-Token", tokOK)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed upload token = %d, want 401", rec.Code)
	}

	// 4. Oversized body (> 15 MiB) -> 413 Request Entity Too Large.
	tokBig := env.tokens.MintUploadToken(cam.ID, "snapshot", "", 0, time.Minute)
	oversized := make([]byte, maxFrameUploadBytes+1024)
	req = httptest.NewRequest(http.MethodPost, "/agent/v1/frames", bytes.NewReader(oversized))
	req.Header.Set("X-Upload-Token", tokBig)
	rec = httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized frame body = %d, want 413", rec.Code)
	}
}

func TestBrowserWebSocketCSRFInitialStatusAndLiveFanOut(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	cam, err := env.st.CreateCamera(ctx, "Browser WS Cam", "browser-ws-cam", "tokhash-bws")
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}
	sessCookie := loginSession(t, env.srv, "admin", "test-admin-password")

	ts := httptest.NewServer(env.srv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/v1/events"

	// 1. Unauthenticated rejected with 401.
	_, resp, err := websocket.Dial(ctx, wsURL, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without cookie, got resp=%v err=%v", resp, err)
	}

	// 2. Cross-origin / cross-scheme / bad Sec-Fetch-Site rejected with 403 by csrfGuard.
	badHeaders := []http.Header{
		{"Cookie": {sessCookie.String()}, "Origin": {"https://evil.example.com"}},
		{"Cookie": {sessCookie.String()}, "Origin": {"http://cam.example.com"}}, // cross-scheme vs https PublicURL
		{"Cookie": {sessCookie.String()}, "Sec-Fetch-Site": {"cross-site"}, "Origin": {"https://cam.example.com"}},
	}
	for i, hdr := range badHeaders {
		_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("case %d: expected 403 CSRF rejection, got resp=%v err=%v", i, resp, err)
		}
	}

	// 3. Valid same-origin Origin (matching PublicURL) connects, receives initial camera_status and live events.
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Cookie":         {sessCookie.String()},
			"Origin":         {"https://cam.example.com"},
			"Sec-Fetch-Site": {"same-origin"},
		},
	})
	if err != nil {
		t.Fatalf("websocket.Dial browser: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "done") }()

	// First event must be initial camera_status for our seeded camera.
	_, data, err := conn.Read(dialCtx)
	if err != nil {
		t.Fatalf("read initial browser event: %v", err)
	}
	var initialEv protocol.BrowserEvent
	if err := json.Unmarshal(data, &initialEv); err != nil {
		t.Fatalf("unmarshal initial event: %v", err)
	}
	if initialEv.Type != protocol.BrowserEventCameraStatus || initialEv.CameraID != cam.ID {
		t.Fatalf("unexpected initial event: %+v", initialEv)
	}

	// Broadcast a live telemetry event and verify fan-out delivery.
	env.hub.Broadcast(protocol.BrowserEvent{
		Type:     protocol.BrowserEventTelemetry,
		CameraID: cam.ID,
		Payload:  protocol.PiTelemetry{CPUTempC: 54.2},
	})
	_, data, err = conn.Read(dialCtx)
	if err != nil {
		t.Fatalf("read live fan-out event: %v", err)
	}
	var liveEv protocol.BrowserEvent
	if err := json.Unmarshal(data, &liveEv); err != nil {
		t.Fatalf("unmarshal live event: %v", err)
	}
	if liveEv.Type != protocol.BrowserEventTelemetry || liveEv.CameraID != cam.ID {
		t.Fatalf("unexpected live fan-out event: %+v", liveEv)
	}
}
