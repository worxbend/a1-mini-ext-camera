package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type fakeCamera struct {
	mu        sync.Mutex
	streaming bool
	active    *protocol.StartStreamCommand
}

func (f *fakeCamera) StartStream(_ context.Context, cmd protocol.StartStreamCommand, onState func(protocol.StreamStatus, string)) error {
	f.mu.Lock()
	f.streaming = true
	c := cmd
	f.active = &c
	f.mu.Unlock()
	if onState != nil {
		onState(protocol.StreamStatusLive, "")
	}
	return nil
}

func (f *fakeCamera) StopStream() {
	f.mu.Lock()
	f.streaming = false
	f.active = nil
	f.mu.Unlock()
}

func (f *fakeCamera) ActiveCommand() (protocol.StartStreamCommand, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.streaming || f.active == nil {
		return protocol.StartStreamCommand{}, false
	}
	return *f.active, true
}

func (f *fakeCamera) IsStreaming() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.streaming
}

func (f *fakeCamera) CaptureStill(_ context.Context, _ protocol.CameraControls) ([]byte, error) {
	return []byte("jpeg-still-bytes"), nil
}

func TestAgentConnectHelloStreamAndIdleStillUpload(t *testing.T) {
	t.Parallel()

	var uploaded atomic.Bool
	var gotHello, gotLive atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/agent/v1/frames", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Upload-Token") != "up-tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) == "jpeg-still-bytes" {
			uploaded.Store(true)
		}
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("/agent/v1/ws", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer a1cam_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		// Read hello
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var env protocol.Envelope
		_ = json.Unmarshal(data, &env)
		if env.Type == protocol.TypeHello {
			gotHello.Store(true)
		}

		// Ask idle edge for a snapshot frame
		capEnv, _ := protocol.NewEnvelope(protocol.TypeCaptureFrame, "r1", protocol.CaptureFrameCommand{
			Reason:      "snapshot",
			UploadToken: "up-tok-1",
		})
		b, _ := json.Marshal(capEnv)
		_ = conn.Write(r.Context(), websocket.MessageText, b)

		// Ask edge to start stream
		prof, _ := protocol.PresetProfile("1080p15")
		startEnv, _ := protocol.NewEnvelope(protocol.TypeStartStream, "r2", protocol.StartStreamCommand{
			Profile:      prof,
			SRTAddress:   "cam.example.com:8890",
			StreamPath:   "cam_a1mini",
			PublishUser:  "edge",
			PublishToken: "tok",
		})
		b, _ = json.Marshal(startEnv)
		_ = conn.Write(r.Context(), websocket.MessageText, b)

		for {
			_, msg, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var in protocol.Envelope
			if json.Unmarshal(msg, &in) == nil && in.Type == protocol.TypeStreamState {
				var st protocol.StreamStateEvent
				if in.DecodePayload(&st) == nil && st.Status == protocol.StreamStatusLive {
					gotLive.Store(true)
				}
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"
	cfg.Telemetry.IntervalSec = 10

	ag := New("test", cfg, &fakeCamera{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	go ag.Run(ctx)

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if gotHello.Load() && uploaded.Load() && gotLive.Load() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out: hello=%v uploaded=%v live=%v", gotHello.Load(), uploaded.Load(), gotLive.Load())
}
