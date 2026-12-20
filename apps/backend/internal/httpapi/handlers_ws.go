package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type wsEdgeSender struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (w *wsEdgeSender) Send(env protocol.Envelope) error {
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
	cam, err := s.deps.Store.GetCameraByTokenHash(r.Context(), auth.HashToken(token))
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
	defer func() { _ = conn.CloseNow() }()

	sender := &wsEdgeSender{conn: conn}
	sessID := s.deps.Hub.RegisterEdge(cam, sender)
	defer s.deps.Hub.UnregisterEdge(cam, sessID)

	_ = s.deps.Store.TouchCameraLastSeen(r.Context(), cam.ID, time.Now().UTC())
	s.deps.Logger.Info("edge agent connected", "camera", cam.Slug, "session", sessID)

	// Periodic ping to detect dead Wi-Fi links promptly.
	pingDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-r.Context().Done():
				return
			case <-ticker.C:
				pctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				err := conn.Ping(pctx)
				cancel()
				if err != nil {
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()
	defer close(pingDone)

	for {
		_, data, err := conn.Read(r.Context())
		if err != nil {
			s.deps.Logger.Info("edge agent disconnected", "camera", cam.Slug, "error", err)
			return
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		_ = s.deps.Store.TouchCameraLastSeen(r.Context(), cam.ID, time.Now().UTC())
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

	jpegBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 15<<20))
	if err != nil || len(jpegBytes) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid frame body"})
		return
	}

	item, err := s.deps.Media.HandleUploadedFrame(r.Context(), uploadToken, tok, jpegBytes)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"status": "uploaded", "item_id": item.ID})
}

// handleBrowserWS streams live camera statuses, telemetry, printer HUD state, and alerts to authenticated browsers.
func (s *Server) handleBrowserWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()

	// Drain client frames so close/ping frames are handled properly.
	readCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.Read(readCtx); err != nil {
				return
			}
		}
	}()

	// Subscribe BEFORE sending initial camera_status snapshots so no live transitions are missed.
	eventsCh, unsub := s.deps.Hub.SubscribeBrowser()
	defer unsub()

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
