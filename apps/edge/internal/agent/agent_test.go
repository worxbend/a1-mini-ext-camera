package agent

import (
	"context"
	"encoding/json"
	"errors"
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
	mu           sync.Mutex
	streaming    bool
	active       *protocol.StartStreamCommand
	startErr     error
	startDelay   time.Duration
	captureHook  func(context.Context) ([]byte, error)
	onStart      func(protocol.StartStreamCommand)
	onStop       func()
	events       []string
	activeStarts atomic.Int32
	maxOverlap   atomic.Int32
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
