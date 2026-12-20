package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestBrowserWebSocketClosedOnLogoutAndPasswordRotation(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ts := httptest.NewServer(env.srv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/v1/events"

	dialBrowserWS := func(t *testing.T, cookie *http.Cookie) *websocket.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{
				"Cookie":         {cookie.String()},
				"Origin":         {"https://cam.example.com"},
				"Sec-Fetch-Site": {"same-origin"},
			},
		})
		if err != nil {
			t.Fatalf("dial browser WS: %v", err)
		}
		return conn
	}

	assertClosedPromptly := func(t *testing.T, conn *websocket.Conn, label string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _, err := conn.Read(ctx)
		if err == nil {
			t.Fatalf("%s: expected WS connection to close, but read succeeded", label)
		}
		if ctx.Err() != nil {
			t.Fatalf("%s: timed out waiting for WS close: %v", label, err)
		}
	}

	// 1. Logout immediately closes only the logged-out session's /ws/v1/events stream.
	sessA := loginSession(t, env.srv, "admin", "test-admin-password")
	sessB := loginSession(t, env.srv, "admin", "test-admin-password")
	connA := dialBrowserWS(t, sessA)
	defer func() { _ = connA.CloseNow() }()
	connB := dialBrowserWS(t, sessB)
	defer func() { _ = connB.CloseNow() }()

	if rec := doAuthReq(env.srv, sessA, http.MethodPost, "/api/v1/auth/logout", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d", rec.Code)
	}
	assertClosedPromptly(t, connA, "logout sessA")

	// sessB remains open and continues receiving live events.
	env.hub.Broadcast(protocol.BrowserEvent{
		Type:    protocol.BrowserEventAlert,
		Payload: map[string]string{"msg": "still alive"},
	})
	readCtx, readCancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, data, err := connB.Read(readCtx)
	readCancel()
	if err != nil || !strings.Contains(string(data), "still alive") {
		t.Fatalf("expected sessB WS to remain open after sessA logout: data=%q err=%v", string(data), err)
	}

	// 2. Password rotation immediately closes all existing /ws/v1/events connections for the user.
	sessC := loginSession(t, env.srv, "admin", "test-admin-password")
	connC := dialBrowserWS(t, sessC)
	defer func() { _ = connC.CloseNow() }()

	rec := doAuthReq(env.srv, sessC, http.MethodPost, "/api/v1/auth/password", `{"current_password":"test-admin-password","new_password":"rotated-strong-pass"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("change password = %d: %s", rec.Code, rec.Body.String())
	}
	assertClosedPromptly(t, connB, "password change closes sessB")
	assertClosedPromptly(t, connC, "password change closes old sessC")
}

func TestEdgeWebSocketSendCloseLargePayloadAndDeleteRotationRace(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	plainTok, tokHash, err := auth.GenerateCameraToken()
	if err != nil {
		t.Fatalf("GenerateCameraToken: %v", err)
	}
	cam, err := env.st.CreateCamera(ctx, "Edge Large Cam", "edge-large-cam", tokHash)
	if err != nil {
		t.Fatalf("CreateCamera: %v", err)
	}

	ts := httptest.NewServer(env.srv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/agent/v1/ws"

	dialEdge := func(tok string) (*websocket.Conn, *http.Response, error) {
		dCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return websocket.Dial(dCtx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
		})
	}

	conn, _, err := dialEdge(plainTok)
	if err != nil {
		t.Fatalf("dial edge: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	// Wait until Hub registers edge.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !env.hub.IsOnline(cam.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	if !env.hub.IsOnline(cam.ID) {
		t.Fatal("edge did not become online")
	}

	// 1. Test wsEdgeSender.Send by pushing a command from Hub to the live WS edge client.
	if err := env.hub.SendCommandWithID(cam.ID, protocol.TypeStopStream, "cmd-stop-1", nil); err != nil {
		t.Fatalf("hub.SendCommandWithID: %v", err)
	}
	rCtx, rCancel := context.WithTimeout(ctx, 2*time.Second)
	_, msgBytes, err := conn.Read(rCtx)
	rCancel()
	if err != nil {
		t.Fatalf("edge read command: %v", err)
	}
	var recvEnv protocol.Envelope
	if err := json.Unmarshal(msgBytes, &recvEnv); err != nil || recvEnv.Type != protocol.TypeStopStream || recvEnv.RequestID != "cmd-stop-1" {
		t.Fatalf("unexpected envelope received by edge: %s (err=%v)", string(msgBytes), err)
	}

	// 2. Large StreamStateEvent payload (~96 KiB < 128 KiB read limit) must succeed without dropping session.
	largeDetail := strings.Repeat("stderr-line-with-escaped-\"quotes\"\\n", 2600) // ~91 KiB
	largeEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusError,
		Detail: largeDetail,
	})
	largeBytes, _ := json.Marshal(largeEnv)
	if len(largeBytes) <= 32<<10 || len(largeBytes) >= edgeWSReadLimitBytes {
		t.Fatalf("unexpected test payload size %d (want between 32 KiB and 128 KiB)", len(largeBytes))
	}
	wCtx, wCancel := context.WithTimeout(ctx, 2*time.Second)
	if err := conn.Write(wCtx, websocket.MessageText, largeBytes); err != nil {
		wCancel()
		t.Fatalf("write large stream_state: %v", err)
	}
	wCancel()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rt := env.hub.Runtime(cam.ID); rt.Stream == protocol.StreamStatusError && len(rt.StreamError) == len(largeDetail) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rt := env.hub.Runtime(cam.ID); rt.Stream != protocol.StreamStatusError || len(rt.StreamError) != len(largeDetail) {
		t.Fatalf("large StreamStateEvent not applied: status=%s detailLen=%d", rt.Stream, len(rt.StreamError))
	}

	// 3. Test wsEdgeSender.Close via DisconnectEdge (closes WS promptly).
	env.hub.DisconnectEdge(cam.ID)
	cCtx, cCancel := context.WithTimeout(ctx, 2*time.Second)
	_, _, err = conn.Read(cCtx)
	timedOut := cCtx.Err() != nil
	cCancel()
	if err == nil || timedOut {
		t.Fatalf("expected DisconnectEdge to close edge WS promptly, err=%v timedOut=%v", err, timedOut)
	}

	// 4. Test wsEdgeSender.Close via RemoveCamera.
	conn2, _, err := dialEdge(plainTok)
	if err != nil {
		t.Fatalf("redial edge: %v", err)
	}
	defer func() { _ = conn2.CloseNow() }()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !env.hub.IsOnline(cam.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	env.hub.RemoveCamera(cam.ID)
	cCtx, cCancel = context.WithTimeout(ctx, 2*time.Second)
	_, _, err = conn2.Read(cCtx)
	timedOut = cCtx.Err() != nil
	cCancel()
	if err == nil || timedOut {
		t.Fatalf("expected RemoveCamera to close edge WS promptly, err=%v timedOut=%v", err, timedOut)
	}

	// 5. Concurrent token rotation and camera deletion reject/evict racing edge reconnects cleanly.
	cookie := loginSession(t, env.srv, "admin", "test-admin-password")
	rotRec := doAuthReq(env.srv, cookie, http.MethodPost, "/api/v1/cameras/"+cam.ID+"/rotate-token", "")
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate-token = %d: %s", rotRec.Code, rotRec.Body.String())
	}
	var rotResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rotRec.Body.Bytes(), &rotResp)

	// Old token must be rejected.
	if c, resp, err := dialEdge(plainTok); err == nil {
		_ = c.CloseNow()
		t.Fatal("expected old rotated token to be rejected")
	} else if resp != nil && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for rotated token, got %d", resp.StatusCode)
	}

	// Concurrent delete while edge connects with the new token -> no lingering online session.
	delDone := make(chan int, 1)
	go func() {
		r := doAuthReq(env.srv, cookie, http.MethodDelete, "/api/v1/cameras/"+cam.ID, "")
		delDone <- r.Code
	}()
	for i := 0; i < 6; i++ {
		if c, _, dErr := dialEdge(rotResp.Token); dErr == nil {
			_ = c.CloseNow()
		}
	}
	if code := <-delDone; code != http.StatusNoContent {
		t.Fatalf("DELETE camera = %d, want 204", code)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && env.hub.IsOnline(cam.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	if env.hub.IsOnline(cam.ID) {
		t.Fatal("deleted camera must not retain an online edge session")
	}

	// 6. Test wsEdgeSender.Close via Hub.Close.
	plainTok3, tokHash3, _ := auth.GenerateCameraToken()
	cam3, err := env.st.CreateCamera(ctx, "Edge Close Cam", "edge-close-cam", tokHash3)
	if err != nil {
		t.Fatalf("CreateCamera cam3: %v", err)
	}
	conn3, _, err := dialEdge(plainTok3)
	if err != nil {
		t.Fatalf("dial edge cam3: %v", err)
	}
	defer func() { _ = conn3.CloseNow() }()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !env.hub.IsOnline(cam3.ID) {
		time.Sleep(10 * time.Millisecond)
	}
	env.hub.Close()
	cCtx, cCancel = context.WithTimeout(ctx, 2*time.Second)
	_, _, err = conn3.Read(cCtx)
	timedOut = cCtx.Err() != nil
	cCancel()
	if err == nil || timedOut {
		t.Fatalf("expected Hub.Close to close edge WS promptly, err=%v timedOut=%v", err, timedOut)
	}
}

func TestBrowserWebSocketRaceWithLogoutAndPasswordChange(t *testing.T) {
	t.Parallel()

	assertNoLingeringSubscription := func(t *testing.T, env *testEnv, conns []*websocket.Conn, probeMarker string) {
		t.Helper()
		env.hub.Broadcast(protocol.BrowserEvent{
			Type:    protocol.BrowserEventAlert,
			Payload: map[string]string{"probe": probeMarker},
		})
		for idx, c := range conns {
			if c == nil {
				continue
			}
			defer func(conn *websocket.Conn) { _ = conn.CloseNow() }(c)
			rCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			for {
				_, data, err := c.Read(rCtx)
				if err != nil {
					if rCtx.Err() != nil {
						cancel()
						t.Fatalf("conn %d stayed subscribed after revocation (%s): %v", idx, probeMarker, err)
					}
					break
				}
				if strings.Contains(string(data), probeMarker) {
					cancel()
					t.Fatalf("conn %d received post-revocation event %q: %s", idx, probeMarker, string(data))
				}
			}
			cancel()
		}
	}

	// 1. Concurrent browser WS dials racing with POST /api/v1/auth/logout.
	t.Run("logout race", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		ts := httptest.NewServer(env.srv)
		defer ts.Close()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/v1/events"

		for round := 0; round < 4; round++ {
			sess := loginSession(t, env.srv, "admin", "test-admin-password")
			const dialers = 6
			conns := make([]*websocket.Conn, dialers)
			startCh := make(chan struct{})
			var wg sync.WaitGroup

			for i := 0; i < dialers; i++ {
				i := i
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startCh
					dCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					c, _, err := websocket.Dial(dCtx, wsURL, &websocket.DialOptions{
						HTTPHeader: http.Header{
							"Cookie":         {sess.String()},
							"Origin":         {"https://cam.example.com"},
							"Sec-Fetch-Site": {"same-origin"},
						},
					})
					if err == nil {
						conns[i] = c
					}
				}()
			}

			logoutCode := make(chan int, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				rec := doAuthReq(env.srv, sess, http.MethodPost, "/api/v1/auth/logout", "")
				logoutCode <- rec.Code
			}()

			close(startCh)
			wg.Wait()
			if code := <-logoutCode; code != http.StatusNoContent {
				t.Fatalf("round %d logout = %d, want 204", round, code)
			}
			assertNoLingeringSubscription(t, env, conns, "post-logout-probe")
		}
	})

	// 2. Concurrent browser WS dials racing with POST /api/v1/auth/password.
	t.Run("password change race", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		ts := httptest.NewServer(env.srv)
		defer ts.Close()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws/v1/events"

		curPass := "test-admin-password"
		for round := 0; round < 3; round++ {
			nextPass := "rotated-race-pass-" + string(rune('a'+round))
			sess := loginSession(t, env.srv, "admin", curPass)
			const dialers = 6
			conns := make([]*websocket.Conn, dialers)
			startCh := make(chan struct{})
			var wg sync.WaitGroup

			for i := 0; i < dialers; i++ {
				i := i
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startCh
					dCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					c, _, err := websocket.Dial(dCtx, wsURL, &websocket.DialOptions{
						HTTPHeader: http.Header{
							"Cookie":         {sess.String()},
							"Origin":         {"https://cam.example.com"},
							"Sec-Fetch-Site": {"same-origin"},
						},
					})
					if err == nil {
						conns[i] = c
					}
				}()
			}

			pwCode := make(chan int, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				body := `{"current_password":"` + curPass + `","new_password":"` + nextPass + `"}`
				req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password", strings.NewReader(body))
				req.RemoteAddr = "198.51.100." + string(rune('1'+round)) + ":4321"
				req.AddCookie(sess)
				rec := httptest.NewRecorder()
				env.srv.ServeHTTP(rec, req)
				pwCode <- rec.Code
			}()

			close(startCh)
			wg.Wait()
			if code := <-pwCode; code != http.StatusOK {
				t.Fatalf("round %d change password = %d, want 200", round, code)
			}
			curPass = nextPass
			assertNoLingeringSubscription(t, env, conns, "post-password-probe")
		}
	})
}
