package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/camera"
	"github.com/worxbend/a1-mini-ext-camera/apps/edge/internal/config"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type fakeCamera struct {
	mu           sync.Mutex
	streaming    bool
	active       *protocol.StartStreamCommand
	startErr     error
	startDelay   time.Duration
	livenessErr  error
	captureHook  func(context.Context) ([]byte, error)
	onStart      func(protocol.StartStreamCommand)
	onStop       func()
	events       []string
	activeStarts atomic.Int32
	maxOverlap   atomic.Int32
}

func (f *fakeCamera) CheckLiveness() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.livenessErr
}

func (f *fakeCamera) StartStream(_ context.Context, cmd protocol.StartStreamCommand, onState func(protocol.StreamStatus, string)) error {
	cur := f.activeStarts.Add(1)
	for {
		prev := f.maxOverlap.Load()
		if cur <= prev || f.maxOverlap.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.activeStarts.Add(-1)

	if f.startDelay > 0 {
		time.Sleep(f.startDelay)
	}

	f.mu.Lock()
	if f.startErr != nil {
		err := f.startErr
		f.mu.Unlock()
		return err
	}
	f.streaming = true
	c := cmd
	f.active = &c
	f.events = append(f.events, "start:"+cmd.Profile.Preset)
	hook := f.onStart
	f.mu.Unlock()

	if hook != nil {
		hook(cmd)
	}
	if onState != nil {
		onState(protocol.StreamStatusLive, "")
	}
	return nil
}

func (f *fakeCamera) StopStream() {
	f.mu.Lock()
	f.streaming = false
	f.active = nil
	f.events = append(f.events, "stop")
	hook := f.onStop
	f.mu.Unlock()

	if hook != nil {
		hook()
	}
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

func (f *fakeCamera) CaptureStill(ctx context.Context, _ protocol.CameraControls) ([]byte, error) {
	if f.captureHook != nil {
		return f.captureHook(ctx)
	}
	return []byte("jpeg-still-bytes"), nil
}

func (f *fakeCamera) Events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.events))
	copy(out, f.events)
	return out
}

func testStartCmd(preset string) protocol.StartStreamCommand {
	prof, ok := protocol.PresetProfile(preset)
	if !ok {
		prof, _ = protocol.PresetProfile("1080p15")
	}
	return protocol.StartStreamCommand{
		Profile:      prof,
		Controls:     protocol.CameraControls{RotationDeg: 0, AWB: "auto"},
		SRTAddress:   "cam.example.com:8890",
		StreamPath:   "cam_a1mini",
		PublishUser:  "edge",
		PublishToken: "tok",
	}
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

		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var env protocol.Envelope
		_ = json.Unmarshal(data, &env)
		if env.Type == protocol.TypeHello {
			gotHello.Store(true)
		}

		capEnv, _ := protocol.NewEnvelope(protocol.TypeCaptureFrame, "r1", protocol.CaptureFrameCommand{
			Reason:      "snapshot",
			UploadToken: "up-tok-1",
		})
		b, _ := json.Marshal(capEnv)
		_ = conn.Write(r.Context(), websocket.MessageText, b)

		startEnv, _ := protocol.NewEnvelope(protocol.TypeStartStream, "r2", testStartCmd("1080p15"))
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

	done := make(chan struct{})
	go func() {
		defer close(done)
		ag.Run(ctx)
	}()

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if gotHello.Load() && uploaded.Load() && gotLive.Load() {
			cancel()
			<-done
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatalf("timed out: hello=%v uploaded=%v live=%v", gotHello.Load(), uploaded.Load(), gotLive.Load())
}

func TestOrderedControlCommandDispatchAndCoalescing(t *testing.T) {
	t.Parallel()

	cam := &fakeCamera{startDelay: 40 * time.Millisecond}
	gotIdle := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		// Read hello
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}

		send := func(msgType protocol.MessageType, reqID string, payload any) {
			env, _ := protocol.NewEnvelope(msgType, reqID, payload)
			b, _ := json.Marshal(env)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}

		p720, _ := protocol.PresetProfile("720p24")
		p480, _ := protocol.PresetProfile("480p15")

		// Burst: start(1080p15) -> update(720p24) -> update(480p15) -> stop.
		// The serialized control worker must run strictly in order without overlap,
		// coalescing back-to-back update_controls and ending stopped.
		send(protocol.TypeStartStream, "1", testStartCmd("1080p15"))
		send(protocol.TypeUpdateControls, "2", protocol.UpdateControlsCommand{Profile: p720})
		send(protocol.TypeUpdateControls, "3", protocol.UpdateControlsCommand{Profile: p480})
		send(protocol.TypeStopStream, "4", nil)

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var in protocol.Envelope
			if json.Unmarshal(data, &in) == nil && in.Type == protocol.TypeStreamState {
				var st protocol.StreamStateEvent
				if in.DecodePayload(&st) == nil && st.Status == protocol.StreamStatusIdle {
					select {
					case gotIdle <- struct{}{}:
					default:
					}
				}
			}
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"
	cfg.Telemetry.IntervalSec = 10

	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.collectMetric = func(context.Context) protocol.PiTelemetry { return protocol.PiTelemetry{} }

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		ag.Run(ctx)
	}()

	select {
	case <-gotIdle:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for ordered stop_stream idle event")
	}

	if cam.maxOverlap.Load() > 1 {
		t.Fatalf("expected serialized StartStream calls (maxOverlap=1), got %d", cam.maxOverlap.Load())
	}
	if cam.IsStreaming() {
		t.Fatal("expected camera to be stopped after trailing stop_stream")
	}

	events := cam.Events()
	if len(events) < 2 || events[0] != "start:1080p15" || events[len(events)-1] != "stop" {
		t.Fatalf("unexpected ordered camera events: %v", events)
	}

	cancel()
	<-done
}

func TestDisconnectDrainsSessionWorkersBeforeStopStream(t *testing.T) {
	t.Parallel()

	captureStarted := make(chan struct{}, 1)
	var captureExited atomic.Bool
	var telemetryExitedAfterCancel atomic.Bool
	var stopSawCaptureStillRunning atomic.Bool

	cam := &fakeCamera{
		captureHook: func(ctx context.Context) ([]byte, error) {
			select {
			case captureStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			// Small delay to prove connectAndServe waits for wg.Wait() before returning to StopStream.
			time.Sleep(40 * time.Millisecond)
			captureExited.Store(true)
			return nil, ctx.Err()
		},
		onStop: func() {
			if !captureExited.Load() {
				stopSawCaptureStillRunning.Store(true)
			}
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		// Read hello
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}

		// Trigger a blocking capture_frame, wait for it to start, then drop the WS connection.
		capEnv, _ := protocol.NewEnvelope(protocol.TypeCaptureFrame, "cap-1", protocol.CaptureFrameCommand{
			Reason:      "snapshot",
			UploadToken: "tok",
		})
		b, _ := json.Marshal(capEnv)
		_ = conn.Write(r.Context(), websocket.MessageText, b)

		select {
		case <-captureStarted:
		case <-time.After(2 * time.Second):
			return
		}
		_ = conn.Close(websocket.StatusGoingAway, "disconnect test")
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"

	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.telemetryInterval = 20 * time.Millisecond
	ag.collectMetric = func(ctx context.Context) protocol.PiTelemetry {
		if ctx.Err() != nil {
			telemetryExitedAfterCancel.Store(true)
		}
		return protocol.PiTelemetry{}
	}

	helloDone, err := ag.connectAndServe(context.Background())
	if !helloDone {
		t.Fatalf("expected helloDone=true, err=%v", err)
	}
	if !captureExited.Load() {
		t.Fatal("connectAndServe returned before capture worker exited")
	}
	cam.StopStream()
	if stopSawCaptureStillRunning.Load() {
		t.Fatal("StopStream ran while a session capture worker was still active")
	}
	_ = telemetryExitedAfterCancel.Load()
}

func TestReconnectBackoffResetsAfterHelloHandshake(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		// First 2 attempts fail at HTTP upgrade before hello handshake.
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// 3rd attempt completes hello handshake, then disconnects cleanly.
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "drop after hello")
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"

	ag := New("test", cfg, &fakeCamera{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.baseBackoff = 20 * time.Millisecond
	ag.maxBackoff = 200 * time.Millisecond
	ag.collectMetric = func(context.Context) protocol.PiTelemetry { return protocol.PiTelemetry{} }

	var backoffsMu sync.Mutex
	var backoffs []time.Duration
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ag.onBackoff = func(d time.Duration) {
		backoffsMu.Lock()
		backoffs = append(backoffs, d)
		count := len(backoffs)
		backoffsMu.Unlock()
		if count >= 3 {
			cancel()
		}
	}

	ag.Run(ctx)

	backoffsMu.Lock()
	defer backoffsMu.Unlock()
	if len(backoffs) < 3 {
		t.Fatalf("expected at least 3 backoff observations, got %v", backoffs)
	}
	// Attempt 1 fails -> 20ms; Attempt 2 fails -> 40ms; Attempt 3 completes hello & drops -> resets to 20ms.
	if backoffs[0] != 20*time.Millisecond || backoffs[1] != 40*time.Millisecond || backoffs[2] != 20*time.Millisecond {
		t.Fatalf("expected backoffs [20ms 40ms 20ms], got %v", backoffs)
	}
}

func TestThermalGuardrailDebounceClampingHysteresisAndRecovery(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.Thermal.WarnTempC = 72.0
	cfg.Thermal.StepDownTempC = 82.0

	cam := &fakeCamera{}
	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))

	now := time.Date(2026, time.December, 20, 4, 0, 0, 0, time.UTC)
	ag.now = func() time.Time { return now }
	ag.thermalHotSamples = 3
	ag.thermalCoolSamples = 3
	ag.thermalCooldown = 30 * time.Second

	ctx := context.Background()

	// Start streaming at 1080p15 via handleControlCommand so desired profile is persisted.
	startEnv, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s1", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, startEnv)
	active, ok := cam.ActiveCommand()
	if !ok || active.Profile.Preset != "1080p15" {
		t.Fatalf("expected initial 1080p15 stream, got active=%v ok=%v", active.Profile, ok)
	}

	// 1) Debounce: 2 hot samples must NOT step down, and a normal sample resets the hot streak.
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 83.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 84.0})
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "1080p15" {
		t.Fatalf("stepped down prematurely after 2 hot samples: %+v", active.Profile)
	}
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 75.0}) // resets hot streak
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 83.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 83.5})
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "1080p15" {
		t.Fatalf("expected hot streak reset after deadband sample, got %+v", active.Profile)
	}

	// 2) StartStream error during step-down must NOT set thermalStepped = true.
	cam.mu.Lock()
	cam.startErr = errors.New("temporary restart error")
	cam.mu.Unlock()
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 84.0})
	ag.mu.Lock()
	steppedAfterErr := ag.thermalStepped
	ag.mu.Unlock()
	if steppedAfterErr {
		t.Fatal("thermalStepped must remain false when StartStream fails")
	}

	// Clear error: next hot sample triggers step-down to 480p15.
	cam.mu.Lock()
	cam.startErr = nil
	cam.mu.Unlock()
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 84.5})

	active, ok = cam.ActiveCommand()
	if !ok || active.Profile.Preset != "480p15" {
		t.Fatalf("expected thermal step-down to 480p15, got %+v", active.Profile)
	}

	// 3) Command clamping while hot: update_controls to 720p24 + rotation 180 persists desired
	// profile/controls, while active pipeline stays clamped to 480p15 (with updated controls!).
	p720, _ := protocol.PresetProfile("720p24")
	updControls := protocol.CameraControls{RotationDeg: 180, HFlip: true, AWB: "daylight"}
	updEnv, _ := protocol.NewEnvelope(protocol.TypeUpdateControls, "u1", protocol.UpdateControlsCommand{
		Profile:  p720,
		Controls: updControls,
	})
	ag.handleControlCommand(ctx, updEnv)

	active, _ = cam.ActiveCommand()
	if active.Profile.Preset != "480p15" {
		t.Fatalf("expected active stream clamped to 480p15 while hot, got %+v", active.Profile)
	}
	if active.Controls != updControls {
		t.Fatalf("expected controls update applied while clamped, got %+v", active.Controls)
	}

	// Same for start_stream while hot: persists desired 1080p15, clamps active to 480p15.
	startWhileHot := testStartCmd("1080p15")
	startWhileHot.Controls = updControls
	startEnv2, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s2", startWhileHot)
	ag.handleControlCommand(ctx, startEnv2)
	active, _ = cam.ActiveCommand()
	if active.Profile.Preset != "480p15" {
		t.Fatalf("expected start_stream clamped to 480p15 while hot, got %+v", active.Profile)
	}

	// 4) Hysteresis without flapping:
	// Cool samples BEFORE cooldown elapses must NOT restore.
	now = now.Add(10 * time.Second)
	for range 4 {
		ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 65.0})
	}
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "480p15" {
		t.Fatalf("restored before cooldown elapsed: %+v", active.Profile)
	}

	// Advance past cooldown, but feed deadband samples (71.0 > 72-2=70.0) and throttled sample.
	now = now.Add(25 * time.Second)
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 71.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 68.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 68.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 68.0, ThrottledNow: true}) // resets cool streak!
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "480p15" {
		t.Fatalf("expected no recovery while ThrottledNow or in deadband, got %+v", active.Profile)
	}

	// 5) Automatic profile recovery after 3 consecutive cool samples (<= 70.0C and !ThrottledNow).
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 70.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 69.5})
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "480p15" {
		t.Fatalf("restored prematurely after 2 cool samples: %+v", active.Profile)
	}
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 69.0})

	active, ok = cam.ActiveCommand()
	if !ok || active.Profile.Preset != "1080p15" {
		t.Fatalf("expected automatic recovery to desired 1080p15, got %+v", active.Profile)
	}
	if active.Controls != updControls {
		t.Fatalf("expected restored stream to keep desired controls %+v, got %+v", updControls, active.Controls)
	}
}

func TestThermalGuardrailPixelRateBitrateAndThrottledNow(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.Thermal.WarnTempC = 72.0
	cfg.Thermal.StepDownTempC = 82.0

	cam := &fakeCamera{}
	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.thermalHotSamples = 2

	// Same width as 480p15 (854), but higher FPS (30) and higher bitrate (1500 kbps).
	customHighRate := testStartCmd("480p15")
	customHighRate.Profile = protocol.StreamProfile{
		Preset:      "custom",
		Width:       854,
		Height:      480,
		FPS:         30,
		BitrateKbps: 1500,
		KeyframeSec: 2,
	}

	ctx := context.Background()
	startEnv, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s1", customHighRate)
	ag.handleControlCommand(ctx, startEnv)

	// Trigger step-down via ThrottledNow even though CPUTempC is below StepDownTempC.
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 76.0, ThrottledNow: true})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 76.0, ThrottledNow: true})

	active, ok := cam.ActiveCommand()
	if !ok || active.Profile.Preset != "480p15" || active.Profile.FPS != 15 || active.Profile.BitrateKbps != 700 {
		t.Fatalf("expected step-down from 480p30/1500kbps to 480p15/700kbps via ThrottledNow, got %+v", active.Profile)
	}
}

func TestPingTimeoutCancelsDeadSession(t *testing.T) {
	t.Parallel()

	unblockSrv := make(chan struct{})
	defer close(unblockSrv)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		// Read hello, then stall without reading so server never sends Pong frames.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		select {
		case <-unblockSrv:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"

	ag := New("test", cfg, &fakeCamera{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.pingInterval = 30 * time.Millisecond
	ag.pongTimeout = 50 * time.Millisecond
	ag.telemetryInterval = 10 * time.Second
	ag.collectMetric = func(context.Context) protocol.PiTelemetry { return protocol.PiTelemetry{} }

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	helloDone, err := ag.connectAndServe(ctx)
	if !helloDone {
		t.Fatalf("expected helloDone=true, err=%v", err)
	}
	if err == nil {
		t.Fatal("expected ping timeout to close dead session with error")
	}
	if ctx.Err() != nil {
		t.Fatal("dead session timed out parent ctx instead of being closed by pingLoop")
	}
}

func TestExpiredPublishTokenLocalRestartsEmitTokenRefresh(t *testing.T) {
	t.Parallel()

	var statesMu sync.Mutex
	var states []protocol.StreamStateEvent
	stateCh := make(chan protocol.StreamStateEvent, 16)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var env protocol.Envelope
			if json.Unmarshal(data, &env) == nil && env.Type == protocol.TypeStreamState {
				var st protocol.StreamStateEvent
				if env.DecodePayload(&st) == nil {
					statesMu.Lock()
					states = append(states, st)
					statesMu.Unlock()
					select {
					case stateCh <- st:
					default:
					}
				}
			}
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"
	cfg.Thermal.WarnTempC = 72.0
	cfg.Thermal.StepDownTempC = 82.0

	cam := &fakeCamera{}
	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.telemetryInterval = time.Hour
	ag.pingInterval = time.Hour
	ag.thermalHotSamples = 2
	ag.thermalCoolSamples = 2
	ag.thermalCooldown = 30 * time.Second

	var clockMu sync.Mutex
	now := time.Date(2026, time.December, 20, 6, 0, 0, 0, time.UTC)
	ag.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sessDone := make(chan struct{})
	go func() {
		defer close(sessDone)
		_, _ = ag.connectAndServe(ctx)
	}()

	// Wait until WSS connection is established.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ag.mu.Lock()
		connected := ag.conn != nil
		ag.mu.Unlock()
		if connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	waitForTokenRefresh := func(label string) {
		t.Helper()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for {
			select {
			case st := <-stateCh:
				if st.Status == protocol.StreamStatusIdle && st.Detail == "token_refresh" {
					return
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for token_refresh during %s", label)
			}
		}
	}

	// 1) Thermal step-down with expired token (>4m): stops stream, emits token_refresh, latches thermalStepped.
	start1, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s1", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start1)
	advance(4*time.Minute + time.Second)

	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 85.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 85.0})
	waitForTokenRefresh("thermal step-down")
	if cam.IsStreaming() {
		t.Fatal("expected stream stopped while awaiting fresh publish token on thermal step-down")
	}

	// Backend responds with fresh StartStream (1080p15): must clamp to 480p15 because thermalStepped was preserved.
	start2, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s2", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start2)
	active, ok := cam.ActiveCommand()
	if !ok || active.Profile.Preset != "480p15" {
		t.Fatalf("expected refreshed stream clamped to 480p15 while thermally stepped, got ok=%v prof=%+v", ok, active.Profile)
	}

	// 2) Live update_controls with expired token: stops stream, emits token_refresh, preserves thermalStepped.
	advance(4*time.Minute + time.Second)
	p720, _ := protocol.PresetProfile("720p24")
	updEnv, _ := protocol.NewEnvelope(protocol.TypeUpdateControls, "u1", protocol.UpdateControlsCommand{
		Profile:  p720,
		Controls: protocol.CameraControls{RotationDeg: 180, AWB: "auto"},
	})
	ag.handleControlCommand(ctx, updEnv)
	waitForTokenRefresh("live update_controls")
	if cam.IsStreaming() {
		t.Fatal("expected stream stopped while awaiting fresh publish token on update_controls")
	}

	// Fresh StartStream arrives while still hot -> still clamped to 480p15.
	start3, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s3", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start3)
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "480p15" {
		t.Fatalf("expected thermal clamping preserved across update_controls token_refresh, got %+v", active.Profile)
	}

	// 3) Thermal recovery with expired token: clears thermalStepped, stops stream, emits token_refresh.
	advance(4*time.Minute + time.Second)
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 65.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 65.0})
	waitForTokenRefresh("thermal recovery")
	if cam.IsStreaming() {
		t.Fatal("expected stream stopped while awaiting fresh publish token on thermal recovery")
	}

	// Fresh StartStream arrives after recovery -> runs unclamped at 1080p15.
	start4, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s4", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start4)
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "1080p15" {
		t.Fatalf("expected unclamped 1080p15 after thermal recovery token_refresh, got %+v", active.Profile)
	}

	cancel()
	<-sessDone
}

func TestInvalidCommandsPreserveStateAndMalformedCaptureReturnsError(t *testing.T) {
	t.Parallel()

	errCh := make(chan protocol.Envelope, 8)
	frameResCh := make(chan protocol.Envelope, 8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		// Wait for hello
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}

		writeRaw := func(env protocol.Envelope) {
			b, _ := json.Marshal(env)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}

		// 1) Valid StartStream (1080p15, RotationDeg=180)
		validStart := testStartCmd("1080p15")
		validStart.Controls = protocol.CameraControls{RotationDeg: 180, AWB: "auto"}
		env, _ := protocol.NewEnvelope(protocol.TypeStartStream, "start-ok", validStart)
		writeRaw(env)

		// 2) Invalid UpdateControls (unsupported RotationDeg=45)
		badUpdEnv, _ := protocol.NewEnvelope(protocol.TypeUpdateControls, "upd-bad", protocol.UpdateControlsCommand{
			Profile:  validStart.Profile,
			Controls: protocol.CameraControls{RotationDeg: 45, AWB: "auto"},
		})
		writeRaw(badUpdEnv)

		// 3) Invalid StartStream (bad SRTAddress)
		badStart := validStart
		badStart.SRTAddress = "not-a-host-port"
		badStartEnv, _ := protocol.NewEnvelope(protocol.TypeStartStream, "start-bad", badStart)
		writeRaw(badStartEnv)

		// 4) Malformed capture_frame payload (valid JSON envelope, wrong payload type for CaptureFrameCommand)
		writeRaw(protocol.Envelope{
			Type:      protocol.TypeCaptureFrame,
			RequestID: "cap-malformed",
			Timestamp: time.Now().UTC(),
			Payload:   json.RawMessage(`{"reason":123}`),
		})

		// 5) Invalid capture_frame payload (missing upload_token)
		badCapEnv, _ := protocol.NewEnvelope(protocol.TypeCaptureFrame, "cap-invalid", protocol.CaptureFrameCommand{
			Reason: protocol.FrameCaptureReasonSnapshot,
		})
		writeRaw(badCapEnv)

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var in protocol.Envelope
			if json.Unmarshal(data, &in) != nil {
				continue
			}
			switch in.Type {
			case protocol.TypeError:
				errCh <- in
			case protocol.TypeFrameResult:
				frameResCh <- in
			}
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"

	cam := &fakeCamera{}
	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.telemetryInterval = time.Hour
	ag.pingInterval = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ag.connectAndServe(ctx)
	}()

	gotErrors := make(map[string]protocol.ErrorPayload)
	gotFrames := make(map[string]protocol.FrameResultPayload)
	for len(gotErrors) < 2 || len(gotFrames) < 2 {
		select {
		case e := <-errCh:
			var p protocol.ErrorPayload
			_ = e.DecodePayload(&p)
			gotErrors[e.RequestID] = p
		case f := <-frameResCh:
			var p protocol.FrameResultPayload
			_ = f.DecodePayload(&p)
			gotFrames[f.RequestID] = p
		case <-ctx.Done():
			t.Fatalf("timed out: errors=%+v frames=%+v", gotErrors, gotFrames)
		}
	}

	// Verify invalid commands sent TypeError and preserved prior profile/controls & active stream.
	if _, ok := gotErrors["upd-bad"]; !ok {
		t.Fatalf("expected TypeError for upd-bad, got %+v", gotErrors)
	}
	if _, ok := gotErrors["start-bad"]; !ok {
		t.Fatalf("expected TypeError for start-bad, got %+v", gotErrors)
	}
	if res := gotFrames["cap-malformed"]; res.Status != protocol.FrameResultError {
		t.Fatalf("expected FrameResultError for cap-malformed, got %+v", res)
	}
	if res := gotFrames["cap-invalid"]; res.Status != protocol.FrameResultError {
		t.Fatalf("expected FrameResultError for cap-invalid, got %+v", res)
	}

	ag.mu.Lock()
	prof := ag.profile
	ctrls := ag.controls
	ag.mu.Unlock()
	if prof.Preset != "1080p15" || ctrls.RotationDeg != 180 {
		t.Fatalf("invalid commands mutated agent state: prof=%+v ctrls=%+v", prof, ctrls)
	}
	if active, ok := cam.ActiveCommand(); !ok || active.Profile.Preset != "1080p15" || active.Controls.RotationDeg != 180 {
		t.Fatalf("invalid commands disrupted active stream: ok=%v active=%+v", ok, active)
	}

	cancel()
	<-done
}

func TestCaptureSemSaturationReturnsCaptureQueueBusy(t *testing.T) {
	t.Parallel()

	capStarted := make(chan struct{}, 1)
	releaseCap := make(chan struct{})
	busyResultCh := make(chan protocol.FrameResultPayload, 1)

	cam := &fakeCamera{
		captureHook: func(ctx context.Context) ([]byte, error) {
			select {
			case capStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseCap:
				return []byte("jpeg"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/v1/frames" {
			w.WriteHeader(http.StatusCreated)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}

		sendCap := func(reqID string) {
			env, _ := protocol.NewEnvelope(protocol.TypeCaptureFrame, reqID, protocol.CaptureFrameCommand{
				Reason:      protocol.FrameCaptureReasonSnapshot,
				UploadToken: "tok-" + reqID,
			})
			b, _ := json.Marshal(env)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}

		// Fill the single semaphore slot, then send a second capture_frame immediately.
		sendCap("c1")
		select {
		case <-capStarted:
		case <-time.After(2 * time.Second):
			return
		}
		sendCap("c2")

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var in protocol.Envelope
			if json.Unmarshal(data, &in) == nil && in.Type == protocol.TypeFrameResult && in.RequestID == "c2" {
				var res protocol.FrameResultPayload
				if in.DecodePayload(&res) == nil {
					busyResultCh <- res
					return
				}
			}
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"

	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.captureConcurrency = 1
	ag.telemetryInterval = time.Hour
	ag.pingInterval = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ag.connectAndServe(ctx)
	}()

	select {
	case res := <-busyResultCh:
		if res.Status != protocol.FrameResultError || res.Detail != "capture queue busy" {
			t.Fatalf("unexpected busy response: %+v", res)
		}
	case <-time.After(2 * time.Second):
		close(releaseCap)
		cancel()
		<-done
		t.Fatal("timed out waiting for capture queue busy response")
	}

	close(releaseCap)
	cancel()
	<-done
}

func TestControlQueueCloseAndDisconnectDiscardBufferedItems(t *testing.T) {
	t.Parallel()

	// 1) Direct controlQueue unit check: close() clears items and pop() checks closed/ctx before dequeuing.
	q := newControlQueue()
	q.push(protocol.Envelope{Type: protocol.TypeStartStream, RequestID: "1"})
	q.push(protocol.Envelope{Type: protocol.TypeUpdateControls, RequestID: "2"})

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := q.pop(cancelledCtx); ok {
		t.Fatal("expected pop with cancelled ctx to return false before dequeuing buffered items")
	}

	q.close()
	q.mu.Lock()
	remaining := q.items
	q.mu.Unlock()
	if remaining != nil {
		t.Fatalf("expected close() to clear q.items to nil, got len=%d", len(remaining))
	}
	if _, ok := q.pop(context.Background()); ok {
		t.Fatal("expected pop on closed queue to return false")
	}

	// 2) End-to-end session disconnect: buffered commands behind an in-flight StartStream are discarded.
	firstStartEntered := make(chan struct{})
	releaseFirstStart := make(chan struct{})
	var startCount atomic.Int32
	cam := &fakeCamera{
		onStart: func(cmd protocol.StartStreamCommand) {
			if startCount.Add(1) == 1 {
				close(firstStartEntered)
				<-releaseFirstStart
			}
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		send := func(mt protocol.MessageType, id string, payload any) {
			env, _ := protocol.NewEnvelope(mt, id, payload)
			b, _ := json.Marshal(env)
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
		p720, _ := protocol.PresetProfile("720p24")
		send(protocol.TypeStartStream, "1", testStartCmd("1080p15"))
		select {
		case <-firstStartEntered:
		case <-time.After(2 * time.Second):
			return
		}
		// Queue additional control commands while worker is blocked in StartStream #1, then drop WS.
		send(protocol.TypeUpdateControls, "2", protocol.UpdateControlsCommand{Profile: p720})
		send(protocol.TypeStartStream, "3", testStartCmd("480p15"))
		time.Sleep(30 * time.Millisecond)
		_ = conn.Close(websocket.StatusGoingAway, "disconnect with queued commands")
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"

	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.telemetryInterval = time.Hour
	ag.pingInterval = time.Hour

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ag.connectAndServe(context.Background())
	}()

	select {
	case <-firstStartEntered:
	case <-time.After(2 * time.Second):
		close(releaseFirstStart)
		t.Fatal("timed out waiting for first StartStream")
	}
	// Let server push queued items and close the socket, then unblock the first StartStream.
	time.Sleep(80 * time.Millisecond)
	close(releaseFirstStart)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("connectAndServe did not exit after disconnect")
	}

	if got := startCount.Load(); got != 1 {
		t.Fatalf("expected buffered control commands discarded on disconnect (1 StartStream total), got %d", got)
	}
}

func TestThermalGuardrailIdleLatchingThrottledOnlyRecoveryAndTelemetryOrder(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.Thermal.WarnTempC = 72.0
	cfg.Thermal.StepDownTempC = 82.0

	cam := &fakeCamera{}
	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.thermalHotSamples = 2
	ag.thermalCoolSamples = 2
	ag.thermalCooldown = 30 * time.Second

	var clockMu sync.Mutex
	now := time.Date(2026, time.December, 20, 7, 0, 0, 0, time.UTC)
	ag.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	ctx := context.Background()

	// 1) Idle overheat latching: overheat while NOT streaming latches thermalStepped=true and resets hotStreak.
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 84.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 85.0})

	ag.mu.Lock()
	stepped := ag.thermalStepped
	hotStreak := ag.hotStreak
	ag.mu.Unlock()
	if !stepped || hotStreak != 0 {
		t.Fatalf("expected thermalStepped=true and hotStreak=0 while idle, got stepped=%v hotStreak=%d", stepped, hotStreak)
	}

	// Subsequent start_stream (1080p15) must clamp immediately to 480p15 with a single StartStream call.
	startEnv, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s1", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, startEnv)
	if active, ok := cam.ActiveCommand(); !ok || active.Profile.Preset != "480p15" {
		t.Fatalf("expected idle-latched start_stream clamped to 480p15, got ok=%v prof=%+v", ok, active.Profile)
	}
	if events := cam.Events(); len(events) != 1 || events[0] != "start:480p15" {
		t.Fatalf("expected single clamped start without double-start, got events=%v", events)
	}

	// 2) ThrottledNow-only recovery without thermal_zone0 (CPUTempC == 0):
	// Advance past cooldown and send CPUTempC=0, ThrottledNow=false samples.
	clockMu.Lock()
	now = now.Add(35 * time.Second)
	clockMu.Unlock()

	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 0, ThrottledNow: false})
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "480p15" {
		t.Fatalf("recovered prematurely after 1 cool sample: %+v", active.Profile)
	}
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 0, ThrottledNow: false})
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "1080p15" {
		t.Fatalf("expected ThrottledNow-only recovery without thermal_zone0 to restore 1080p15, got %+v", active.Profile)
	}

	// Also verify ThrottledNow-only step-down when CPUTempC == 0.
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 0, ThrottledNow: true})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 0, ThrottledNow: true})
	if active, _ := cam.ActiveCommand(); active.Profile.Preset != "480p15" {
		t.Fatalf("expected ThrottledNow-only step-down without thermal_zone0 to clamp to 480p15, got %+v", active.Profile)
	}
}

func TestTelemetryLoopReportsPostGuardrailMetricsOnTransitionTick(t *testing.T) {
	t.Parallel()

	telCh := make(chan protocol.PiTelemetry, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var in protocol.Envelope
			if json.Unmarshal(data, &in) == nil && in.Type == protocol.TypeTelemetry {
				var m protocol.PiTelemetry
				if in.DecodePayload(&m) == nil {
					select {
					case telCh <- m:
					default:
					}
				}
			}
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"
	cfg.Thermal.WarnTempC = 72.0
	cfg.Thermal.StepDownTempC = 82.0

	cam := &fakeCamera{}
	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.telemetryInterval = 25 * time.Millisecond
	ag.pingInterval = time.Hour
	ag.thermalHotSamples = 1 // first hot telemetry tick steps down from 1080p15 -> 480p15
	ag.collectMetric = func(context.Context) protocol.PiTelemetry {
		return protocol.PiTelemetry{CPUTempC: 85.0}
	}

	// Pre-start stream at 1080p15 so the very first telemetry tick transitions it to 480p15.
	startEnv, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s1", testStartCmd("1080p15"))
	ag.handleControlCommand(context.Background(), startEnv)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = ag.connectAndServe(ctx)
	}()

	select {
	case firstTel := <-telCh:
		// 480p15 profile is 700 kbps @ 15 fps (not 1080p15's 2200 kbps).
		if firstTel.StreamBitrateK != 700 || firstTel.StreamFPS != 15 {
			t.Fatalf("transition telemetry tick reported pre-guardrail metrics: bitrate=%d fps=%.1f (want 700/15)",
				firstTel.StreamBitrateK, firstTel.StreamFPS)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for telemetry tick")
	}

	cancel()
	<-done
}

func TestWSSReconnectReplaysCachedPrinterStateAfterHello(t *testing.T) {
	t.Parallel()

	type sessionMsgs struct {
		types []protocol.MessageType
		state *protocol.PrinterState
	}
	sessionsCh := make(chan sessionMsgs, 4)

	var connNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connNum.Add(1)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		var sm sessionMsgs
		for range 2 {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var env protocol.Envelope
			if json.Unmarshal(data, &env) != nil {
				return
			}
			sm.types = append(sm.types, env.Type)
			if env.Type == protocol.TypePrinterState {
				var ps protocol.PrinterState
				if env.DecodePayload(&ps) == nil {
					sm.state = &ps
				}
			}
		}
		sessionsCh <- sm
		if n == 1 {
			_ = conn.Close(websocket.StatusGoingAway, "force reconnect")
		} else {
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"
	cfg.Printer.Enabled = true

	var snapMu sync.Mutex
	curSnap := protocol.PrinterState{
		Connected:   true,
		GCodeState:  "RUNNING",
		SubtaskName: "benchy.3mf",
		LayerNum:    12,
	}

	ag := New("test", cfg, &fakeCamera{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.baseBackoff = 20 * time.Millisecond
	ag.maxBackoff = 40 * time.Millisecond
	ag.telemetryInterval = time.Hour
	ag.pingInterval = time.Hour
	ag.SetPrinterSnapshot(func() (protocol.PrinterState, bool) {
		snapMu.Lock()
		defer snapMu.Unlock()
		return curSnap, true
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		ag.Run(ctx)
	}()

	// Session 1 receives Hello then initial PrinterState.
	var s1 sessionMsgs
	select {
	case s1 = <-sessionsCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for session 1 replay")
	}
	if len(s1.types) != 2 || s1.types[0] != protocol.TypeHello || s1.types[1] != protocol.TypePrinterState {
		t.Fatalf("session 1 message order = %v, want [hello printer_state]", s1.types)
	}
	if s1.state == nil || s1.state.LayerNum != 12 || s1.state.SubtaskName != "benchy.3mf" {
		t.Fatalf("unexpected session 1 replayed state: %+v", s1.state)
	}

	// Update state while reconnecting.
	snapMu.Lock()
	curSnap.LayerNum = 25
	snapMu.Unlock()

	// Session 2 receives Hello then updated PrinterState immediately on reconnect.
	var s2 sessionMsgs
	select {
	case s2 = <-sessionsCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for session 2 reconnect replay")
	}
	if len(s2.types) != 2 || s2.types[0] != protocol.TypeHello || s2.types[1] != protocol.TypePrinterState {
		t.Fatalf("session 2 message order = %v, want [hello printer_state]", s2.types)
	}
	if s2.state == nil || s2.state.LayerNum != 25 {
		t.Fatalf("unexpected session 2 replayed state: %+v", s2.state)
	}

	cancel()
	<-done
}

func TestAgentCheckLivenessHeartbeatAndCameraPropagation(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cam := &fakeCamera{}
	ag := New("test", cfg, cam, slog.New(slog.NewTextHandler(io.Discard, nil)))

	now := time.Date(2026, time.December, 20, 8, 0, 0, 0, time.UTC)
	ag.now = func() time.Time { return now }
	ag.livenessMaxAge = 20 * time.Second
	ag.touchHeartbeat()

	if err := ag.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy liveness initially, got %v", err)
	}

	now = now.Add(21 * time.Second)
	if err := ag.CheckLiveness(); err == nil {
		t.Fatal("expected CheckLiveness error when heartbeat is stale")
	}

	ag.touchHeartbeat()
	if err := ag.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy after heartbeat refresh, got %v", err)
	}

	cam.mu.Lock()
	cam.livenessErr = errors.New("camera opMu wedged")
	cam.mu.Unlock()
	if err := ag.CheckLiveness(); err == nil {
		t.Fatal("expected CheckLiveness to propagate camera supervisor liveness error")
	}
}

func writeEdgeTestScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	syscall.ForkLock.Lock()
	err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return p
}

func TestAgentWithRealSupervisorExactStreamStateSequence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	csiLockDir := filepath.Join(dir, "csi.lock")
	overlapFile := filepath.Join(dir, "overlap.flag")

	vidBin := writeEdgeTestScript(t, dir, "fake-vid.sh", fmt.Sprintf(`
if ! mkdir %q 2>/dev/null; then
  echo "VID_OVERLAP" > %q
  exit 2
fi
trap 'rmdir %q 2>/dev/null; exit 0' TERM INT
sleep 60
`, csiLockDir, overlapFile, csiLockDir))
	ffBin := writeEdgeTestScript(t, dir, "fake-ff.sh", `sleep 60`)
	stillBin := writeEdgeTestScript(t, dir, "fake-still.sh", `printf "FAKEJPEG"`)

	var statesMu sync.Mutex
	var states []protocol.StreamStateEvent
	stateCh := make(chan protocol.StreamStateEvent, 64)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var env protocol.Envelope
			if json.Unmarshal(data, &env) == nil && env.Type == protocol.TypeStreamState {
				var st protocol.StreamStateEvent
				if env.DecodePayload(&st) == nil {
					statesMu.Lock()
					states = append(states, st)
					statesMu.Unlock()
					stateCh <- st
				}
			}
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"
	cfg.Thermal.WarnTempC = 72.0
	cfg.Thermal.StepDownTempC = 82.0

	sup := camera.NewSupervisor(vidBin, stillBin, ffBin, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer sup.StopStream()

	ag := New("test", cfg, sup, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.telemetryInterval = time.Hour
	ag.pingInterval = time.Hour
	ag.thermalHotSamples = 2
	ag.thermalCoolSamples = 2
	ag.thermalCooldown = 30 * time.Second

	var clockMu sync.Mutex
	now := time.Date(2026, time.December, 20, 9, 0, 0, 0, time.UTC)
	ag.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sessDone := make(chan struct{})
	go func() {
		defer close(sessDone)
		_, _ = ag.connectAndServe(ctx)
	}()

	// Wait until WSS session is active.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ag.mu.Lock()
		connected := ag.conn != nil
		ag.mu.Unlock()
		if connected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	readEvent := func(label string, want protocol.StreamStateEvent) {
		t.Helper()
		select {
		case got := <-stateCh:
			if got != want {
				t.Fatalf("%s: got stream state %+v, want %+v", label, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for %+v", label, want)
		}
	}

	// 1) Initial StartStream -> [Starting(""), Live("")]
	start1, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s1", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start1)
	readEvent("initial start", protocol.StreamStateEvent{Status: protocol.StreamStatusStarting})
	readEvent("initial live", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})

	// CaptureStill must be rejected while live stream owns CSI.
	if _, err := sup.CaptureStill(ctx, protocol.CameraControls{}); !errors.Is(err, camera.ErrBusyStreaming) {
		t.Fatalf("expected ErrBusyStreaming while live, got %v", err)
	}

	// 2) Live replacement via UpdateControls (fresh token) -> [Starting(""), Live("")] with ZERO Idle("").
	p720, _ := protocol.PresetProfile("720p24")
	updLive, _ := protocol.NewEnvelope(protocol.TypeUpdateControls, "u-live", protocol.UpdateControlsCommand{
		Profile:  p720,
		Controls: protocol.CameraControls{RotationDeg: 180, AWB: "auto"},
	})
	ag.handleControlCommand(ctx, updLive)
	readEvent("replace start", protocol.StreamStateEvent{Status: protocol.StreamStatusStarting})
	readEvent("replace live", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})

	// 3a) token_refresh via thermal step-down -> ONLY [Idle("token_refresh")] (no intermediate Idle("")).
	advance(4*time.Minute + time.Second)
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 85.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 85.0})
	readEvent("thermal step-down token_refresh", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle, Detail: "token_refresh"})

	// Fresh StartStream after thermal step-down token_refresh -> [Starting(""), Live("")].
	start2, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s2", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start2)
	readEvent("post step-down start", protocol.StreamStateEvent{Status: protocol.StreamStatusStarting})
	readEvent("post step-down live", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})

	// 3b) token_refresh via live update_controls -> ONLY [Idle("token_refresh")] (no intermediate Idle("")).
	advance(4*time.Minute + time.Second)
	updExpired, _ := protocol.NewEnvelope(protocol.TypeUpdateControls, "u-exp", protocol.UpdateControlsCommand{
		Profile:  p720,
		Controls: protocol.CameraControls{RotationDeg: 0, AWB: "auto"},
	})
	ag.handleControlCommand(ctx, updExpired)
	readEvent("update_controls token_refresh", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle, Detail: "token_refresh"})

	// Fresh StartStream after update_controls token_refresh -> [Starting(""), Live("")].
	start3, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s3", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start3)
	readEvent("post update_controls start", protocol.StreamStateEvent{Status: protocol.StreamStatusStarting})
	readEvent("post update_controls live", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})

	// 3c) token_refresh via thermal recovery -> ONLY [Idle("token_refresh")] (no intermediate Idle("")).
	advance(4*time.Minute + time.Second)
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 65.0})
	ag.checkThermalGuardrail(ctx, protocol.PiTelemetry{CPUTempC: 65.0})
	readEvent("thermal recovery token_refresh", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle, Detail: "token_refresh"})

	// Fresh StartStream after recovery token_refresh -> [Starting(""), Live("")].
	start4, _ := protocol.NewEnvelope(protocol.TypeStartStream, "s4", testStartCmd("1080p15"))
	ag.handleControlCommand(ctx, start4)
	readEvent("post recovery start", protocol.StreamStateEvent{Status: protocol.StreamStatusStarting})
	readEvent("post recovery live", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})

	// 4) TypeStopStream while live -> single [Idle("")], zero duplicate Idle("").
	stopEnv1, _ := protocol.NewEnvelope(protocol.TypeStopStream, "stop-1", nil)
	ag.handleControlCommand(ctx, stopEnv1)
	readEvent("stop while live", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle})

	select {
	case extra := <-stateCh:
		t.Fatalf("unexpected duplicate stream state event after TypeStopStream: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}

	// CaptureStill must succeed immediately once CSI is released.
	img, err := sup.CaptureStill(ctx, protocol.CameraControls{})
	if err != nil || string(img) != "FAKEJPEG" {
		t.Fatalf("expected CaptureStill to succeed after stop_stream, got err=%v payload=%q", err, string(img))
	}

	// 5) TypeStopStream while already idle -> still emits a single [Idle("")].
	stopEnv2, _ := protocol.NewEnvelope(protocol.TypeStopStream, "stop-2", nil)
	ag.handleControlCommand(ctx, stopEnv2)
	readEvent("stop while idle", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle})

	cancel()
	<-sessDone

	if raw, err := os.ReadFile(overlapFile); err == nil {
		t.Fatalf("CSI overlap detected (Invariant #1 violated): %s", string(raw))
	}

	wantSeq := []protocol.StreamStateEvent{
		{Status: protocol.StreamStatusStarting},
		{Status: protocol.StreamStatusLive},
		{Status: protocol.StreamStatusStarting},
		{Status: protocol.StreamStatusLive},
		{Status: protocol.StreamStatusIdle, Detail: "token_refresh"},
		{Status: protocol.StreamStatusStarting},
		{Status: protocol.StreamStatusLive},
		{Status: protocol.StreamStatusIdle, Detail: "token_refresh"},
		{Status: protocol.StreamStatusStarting},
		{Status: protocol.StreamStatusLive},
		{Status: protocol.StreamStatusIdle, Detail: "token_refresh"},
		{Status: protocol.StreamStatusStarting},
		{Status: protocol.StreamStatusLive},
		{Status: protocol.StreamStatusIdle},
		{Status: protocol.StreamStatusIdle},
	}

	statesMu.Lock()
	defer statesMu.Unlock()
	if !slices.Equal(states, wantSeq) {
		t.Fatalf("exact StreamStateEvent sequence mismatch:\ngot:  %+v\nwant: %+v", states, wantSeq)
	}
}

func TestAgentCheckLivenessLockFreeAndMonotonicClock(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	ag := New("test", cfg, &fakeCamera{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.livenessMaxAge = 20 * time.Second

	// Default time.Now() preserves Go's monotonic clock reading inside atomic.Pointer[time.Time].
	ag.touchHeartbeat()
	stored := ag.lastHeartbeat.Load()
	if stored == nil {
		t.Fatal("expected lastHeartbeat to be non-nil after touchHeartbeat")
	}
	if !strings.Contains(stored.String(), " m=") {
		t.Fatalf("expected lastHeartbeat to preserve Go monotonic reading, got %q", stored.String())
	}

	// Lock-free CheckLiveness must never block even while mu and streamMu are both held.
	ag.streamMu.Lock()
	ag.mu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- ag.CheckLiveness()
	}()
	select {
	case err := <-done:
		if err != nil {
			ag.mu.Unlock()
			ag.streamMu.Unlock()
			t.Fatalf("expected healthy lock-free CheckLiveness, got %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		ag.mu.Unlock()
		ag.streamMu.Unlock()
		t.Fatal("CheckLiveness blocked while mu/streamMu were held")
	}
	ag.mu.Unlock()
	ag.streamMu.Unlock()

	// Verify monotonic-preserving progression and backward wall-clock safety.
	base := time.Now()
	var clockMu sync.Mutex
	cur := base
	ag.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	ag.touchHeartbeat()

	// Simulated backward clock step -> negative elapsed age -> healthy.
	clockMu.Lock()
	cur = base.Add(-5 * time.Minute)
	clockMu.Unlock()
	if err := ag.CheckLiveness(); err != nil {
		t.Fatalf("expected healthy on backward clock delta, got %v", err)
	}

	// Forward advance past livenessMaxAge -> error.
	clockMu.Lock()
	cur = base.Add(21 * time.Second)
	clockMu.Unlock()
	if err := ag.CheckLiveness(); err == nil {
		t.Fatal("expected CheckLiveness error when elapsed monotonic duration exceeds limit")
	}
}

func TestConcurrentSendPrinterStateNeverOvertakesHello(t *testing.T) {
	t.Parallel()

	const wantSessions = 6
	firstTypes := make(chan protocol.MessageType, wantSessions*2)
	var sessionCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()

		// Read the very first frame on this session.
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			return
		}
		firstTypes <- env.Type

		// Drain a couple more frames so concurrent SendPrinterState writes can succeed, then force reconnect.
		for range 3 {
			readCtx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
			_, _, err := conn.Read(readCtx)
			cancel()
			if err != nil {
				break
			}
		}
		sessionCount.Add(1)
		_ = conn.Close(websocket.StatusGoingAway, "cycle session")
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"
	cfg.Printer.Enabled = true

	ag := New("test", cfg, &fakeCamera{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ag.baseBackoff = 5 * time.Millisecond
	ag.maxBackoff = 15 * time.Millisecond
	ag.telemetryInterval = time.Hour
	ag.pingInterval = time.Hour

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Continuously spam SendPrinterState from multiple goroutines across every connect/reconnect.
	var spamWG sync.WaitGroup
	for g := range 4 {
		spamWG.Add(1)
		go func(worker int) {
			defer spamWG.Done()
			layer := 1
			for ctx.Err() == nil {
				ag.SendPrinterState(protocol.PrinterState{
					Connected:   true,
					GCodeState:  "RUNNING",
					SubtaskName: fmt.Sprintf("worker-%d.3mf", worker),
					LayerNum:    layer,
					UpdatedAt:   time.Now().UTC(),
				})
				layer++
				time.Sleep(time.Millisecond)
			}
		}(g)
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		ag.Run(ctx)
	}()

	for i := range wantSessions {
		select {
		case got := <-firstTypes:
			if got != protocol.TypeHello {
				cancel()
				spamWG.Wait()
				<-runDone
				t.Fatalf("session %d first frame = %q, want %q", i+1, got, protocol.TypeHello)
			}
		case <-ctx.Done():
			spamWG.Wait()
			<-runDone
			t.Fatalf("timed out waiting for session %d (completed=%d)", i+1, sessionCount.Load())
		}
	}

	cancel()
	spamWG.Wait()
	<-runDone
}

func TestUploadFrameReusesKeepAliveConnection(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	remoteAddrs := make(map[string]int)
	var newConns atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		remoteAddrs[r.RemoteAddr]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"uploaded","media_id":"snap-123"}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	cfg := config.Default()
	cfg.Backend.URL = srv.URL
	cfg.Backend.Token = "a1cam_test"

	ag := New("test", cfg, &fakeCamera{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Use an isolated transport with MaxConnsPerHost=1 so back-to-back calls wait for
	// readLoop to return the drained connection to the idle pool instead of racing a new dial.
	// If uploadFrame fails to drain 2xx bodies, net/http tears down the connection and dials
	// a brand new TCP socket on every upload (causing distinctAddrs == uploads and newConns == uploads).
	tr := &http.Transport{MaxConnsPerHost: 1}
	ag.httpClient = &http.Client{Timeout: 15 * time.Second, Transport: tr}
	defer tr.CloseIdleConnections()

	const uploads = 5
	for i := range uploads {
		if err := ag.uploadFrame(context.Background(), fmt.Sprintf("tok-%d", i), []byte("fake-jpeg-payload")); err != nil {
			t.Fatalf("uploadFrame %d failed: %v", i, err)
		}
	}

	mu.Lock()
	distinctAddrs := len(remoteAddrs)
	mu.Unlock()
	if distinctAddrs != 1 {
		t.Fatalf("expected all %d uploads to reuse 1 TCP connection, saw %d distinct remote addrs: %v", uploads, distinctAddrs, remoteAddrs)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected exactly 1 StateNew connection across %d uploads, got %d", uploads, got)
	}
}
