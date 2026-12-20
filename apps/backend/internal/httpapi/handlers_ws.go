package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	edgeLastSeenThrottle        = 30 * time.Second
	edgeLastSeenTimeout         = 2 * time.Second
	browserSessionVerifyTimeout = 2 * time.Second
	edgeWSReadLimitBytes        = 128 << 10
	maxFrameUploadBytes         = 15 << 20
)

type wsEdgeSender struct {
	conn *websocket.Conn
	ctx  context.Context
	mu   sync.Mutex
}

func (w *wsEdgeSender) Send(env protocol.Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	baseCtx := w.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()
	return w.conn.Write(ctx, websocket.MessageText, b)
}

func (w *wsEdgeSender) Close() error {
	return w.conn.CloseNow()
}

// handleEdgeWS upgrades authenticated Pi Zero 2 W edge daemons to a bidirectional WSS control link.
func (s *Server) handleEdgeWS(w http.ResponseWriter, r *http.Request) {
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(authHdr, "Bearer ") {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing bearer token"})
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
	tokenHash := auth.HashToken(token)
	cam, err := s.deps.Store.GetCameraByTokenHash(r.Context(), tokenHash)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid camera token"})
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // edge agents are non-browser TLS clients authenticating via bearer token
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(edgeWSReadLimitBytes)
	defer func() { _ = conn.CloseNow() }()

	sessCtx, cancelSess := context.WithCancel(r.Context())
	defer cancelSess()

	// Re-verify before RegisterEdge so deletes/rotations during upgrade do not emit online hooks.
	preCtx, preCancel := context.WithTimeout(sessCtx, edgeLastSeenTimeout)
	preCam, preErr := s.deps.Store.GetCameraByTokenHash(preCtx, tokenHash)
	preCancel()
	if preErr != nil || preCam.ID != cam.ID {
		return
	}

	sender := &wsEdgeSender{conn: conn, ctx: sessCtx}
	sessID := s.deps.Hub.RegisterEdge(cam, sender)
	if sessID == "" {
		return
	}
	defer s.deps.Hub.UnregisterEdge(cam, sessID)

	// Re-verify immediately after RegisterEdge to close any delete/rotation race during registration.
	postCtx, postCancel := context.WithTimeout(sessCtx, edgeLastSeenTimeout)
	postCam, postErr := s.deps.Store.GetCameraByTokenHash(postCtx, tokenHash)
	if postErr != nil || postCam.ID != cam.ID {
		if _, getErr := s.deps.Store.GetCamera(postCtx, cam.ID); errors.Is(getErr, store.ErrNotFound) {
			postCancel()
			s.deps.Hub.RemoveCamera(cam.ID)
			return
		}
		postCancel()
		s.deps.Hub.UnregisterEdge(cam, sessID)
		return
	}
	postCancel()

	var lastTouched time.Time
	touchLastSeen := func() {
		now := time.Now().UTC()
		if !lastTouched.IsZero() && now.Sub(lastTouched) < edgeLastSeenThrottle {
			return
		}
		tctx, tcancel := context.WithTimeout(sessCtx, edgeLastSeenTimeout)
		defer tcancel()
		if err := s.deps.Store.TouchCameraLastSeen(tctx, cam.ID, now); err == nil {
			lastTouched = now
		}
	}

	touchLastSeen()
	s.deps.Logger.Info("edge agent connected", "camera", cam.Slug, "session", sessID)

	// Periodic ping to detect dead Wi-Fi links promptly, joined before handler return.
	var pingWG sync.WaitGroup
	pingWG.Add(1)
	go func() {
		defer pingWG.Done()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-ticker.C:
				pctx, cancel := context.WithTimeout(sessCtx, 5*time.Second)
				err := conn.Ping(pctx)
				cancel()
				if err != nil {
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()
	defer func() {
		cancelSess()
		pingWG.Wait()
	}()

	for {
		_, data, err := conn.Read(sessCtx)
		if err != nil {
			s.deps.Logger.Info("edge agent disconnected", "camera", cam.Slug, "error", err)
			return
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		touchLastSeen()
		s.deps.Hub.HandleEdgeEnvelope(cam.ID, sessID, env)
	}
}

// handleEdgeFrameUpload receives single-frame JPEG uploads from idle Pi agents.
func (s *Server) handleEdgeFrameUpload(w http.ResponseWriter, r *http.Request) {
	uploadToken := strings.TrimSpace(r.Header.Get("X-Upload-Token"))
	tok, ok := s.deps.Tokens.ConsumeUploadToken(uploadToken)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid or expired upload token"})
		return
	}

	jpegBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFrameUploadBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "frame body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid frame body"})
		return
	}
	if len(jpegBytes) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid frame body"})
		return
	}

	item, err := s.deps.Media.HandleUploadedFrame(r.Context(), uploadToken, tok, jpegBytes)
	if err != nil {
		s.deps.Logger.Error("handle uploaded frame failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "frame upload failed"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"status": "uploaded", "item_id": item.ID})
}

// handleBrowserWS streams live camera statuses, telemetry, printer HUD state, and alerts to authenticated browsers.
// Route is guarded by csrfGuard (enforcing Sec-Fetch-Site and scheme+host against PublicURL/r.Host) + requireAuth.
func (s *Server) handleBrowserWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()

	// Drain control frames cleanly and cancel readCtx when client disconnects.
	readCtx := conn.CloseRead(r.Context())

	// Subscribe BEFORE sending initial camera_status snapshots so no live transitions are missed.
	user := currentUser(r)
	sessHash := currentSessionHash(r)
	eventsCh, unsub := s.deps.Hub.SubscribeBrowser(user.ID, sessHash)
	defer unsub()

	// Re-verify session after SubscribeBrowser to close any race with concurrent logout or password change.
	verifyCtx, verifyCancel := context.WithTimeout(readCtx, browserSessionVerifyTimeout)
	verifiedUser, verifyErr := s.deps.Store.GetSessionUser(verifyCtx, sessHash)
	verifyCancel()
	if verifyErr != nil || verifiedUser.ID != user.ID {
		return
	}

	if cams, err := s.deps.Store.ListCameras(readCtx); err == nil {
		for _, c := range cams {
			ev := protocol.BrowserEvent{
				Type:      protocol.BrowserEventCameraStatus,
				CameraID:  c.ID,
				Timestamp: time.Now().UTC(),
				Payload:   s.cameraRuntime(c.ID),
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			wctx, wCancel := context.WithTimeout(readCtx, 5*time.Second)
			err = conn.Write(wctx, websocket.MessageText, b)
			wCancel()
			if err != nil {
				return
			}
		}
	}

	pingTicker := time.NewTicker(25 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-readCtx.Done():
			return
		case <-pingTicker.C:
			pctx, pCancel := context.WithTimeout(readCtx, 5*time.Second)
			err := conn.Ping(pctx)
			pCancel()
			if err != nil {
				return
			}
		case ev, ok := <-eventsCh:
			if !ok {
				return
			}
			b, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			wctx, wCancel := context.WithTimeout(readCtx, 5*time.Second)
			err = conn.Write(wctx, websocket.MessageText, b)
			wCancel()
			if err != nil {
				return
			}
		}
	}
}
