package hub

import (
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type fakeEdgeSender struct {
	mu      sync.Mutex
	sent    []protocol.Envelope
	closed  atomic.Bool
	sendErr error
}

func (f *fakeEdgeSender) Send(env protocol.Envelope) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, env)
	return nil
}

func (f *fakeEdgeSender) Close() error {
	f.closed.Store(true)
	return nil
}

func (f *fakeEdgeSender) setSendErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendErr = err
}

func (f *fakeEdgeSender) envelopes() []protocol.Envelope {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]protocol.Envelope, len(f.sent))
	copy(out, f.sent)
	return out
}

func (f *fakeEdgeSender) types() []protocol.MessageType {
	envs := f.envelopes()
	out := make([]protocol.MessageType, len(envs))
	for i, e := range envs {
		out[i] = e.Type
	}
	return out
}

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testCamera(id string, mode protocol.StreamMode) store.Camera {
	prof, _ := protocol.PresetProfile("1080p15")
	return store.Camera{
		ID:      id,
		Slug:    "a1-mini",
		Name:    "A1 Mini",
		Mode:    mode,
		Profile: prof,
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestHubOnDemandWakeAndIdleStop(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "example-passphrase-12345", 50*time.Millisecond, 50*time.Millisecond, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-1", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	if len(edge.types()) != 0 {
		t.Fatalf("expected no start_stream on connect when idle & on_demand, got %v", edge.types())
	}

	playTok, online, err := h.AcquireViewer(cam, "viewer-1", time.Minute)
	if err != nil || !online || playTok == "" {
		t.Fatalf("AcquireViewer: online=%v tok=%q err=%v", online, playTok, err)
	}
	if types := edge.types(); len(types) != 1 || types[0] != protocol.TypeStartStream {
		t.Fatalf("expected start_stream after AcquireViewer, got %v", types)
	}

	env, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, env)
	if !h.IsStreaming(cam.ID) {
		t.Fatal("expected IsStreaming=true")
	}

	h.ReleaseViewer(cam, "viewer-1")
	waitUntil(t, 500*time.Millisecond, func() bool {
		types := edge.types()
		return len(types) == 2 && types[1] == protocol.TypeStopStream
	}, "expected stop_stream after idle grace")
}

func TestHubFrameResultAndSendCommandWithID(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-1", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	var gotReqID string
	var gotRes protocol.FrameResultPayload
	var gotCamName string
	done := make(chan struct{})
	h.SetHooks(Hooks{
		OnFrameResult: func(c store.Camera, reqID string, res protocol.FrameResultPayload) {
			gotCamName = c.Name
			gotReqID = reqID
			gotRes = res
			close(done)
		},
	})

	if err := h.SendCommandWithID(cam.ID, protocol.TypeCaptureFrame, "req-42", protocol.CaptureFrameCommand{Reason: "snapshot"}); err != nil {
		t.Fatalf("SendCommandWithID: %v", err)
	}
	envs := edge.envelopes()
	if len(envs) != 1 || envs[0].RequestID != "req-42" || envs[0].Type != protocol.TypeCaptureFrame {
		t.Fatalf("unexpected sent envelope: %+v", envs)
	}

	// Update camera name via SyncCameraConfig and verify OnFrameResult receives the live camera config.
	cam.Name = "A1 Mini Updated"
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig: %v", err)
	}

	resEnv, _ := protocol.NewEnvelope(protocol.TypeFrameResult, "req-42", protocol.FrameResultPayload{
		Status: protocol.FrameResultBusyStreaming,
		Detail: "csi busy",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, resEnv)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for OnFrameResult")
	}
	if gotReqID != "req-42" || gotRes.Status != protocol.FrameResultBusyStreaming || gotCamName != "A1 Mini Updated" {
		t.Fatalf("unexpected OnFrameResult: reqID=%q res=%+v camName=%q", gotReqID, gotRes, gotCamName)
	}

	// TypeError should be logged without panicking or mutating stream state.
	errEnv, _ := protocol.NewEnvelope(protocol.TypeError, "req-99", protocol.ErrorPayload{
		Code:    "capture_failed",
		Message: "camera busy",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, errEnv)
}

func TestHubStreamRecoveryBackoffAndStartStreamSafety(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	h.SetRetryBackoff(20*time.Millisecond, 60*time.Millisecond)
	defer h.Close()

	cam := testCamera("cam-1", protocol.StreamModeAlwaysOn)

	// StartStream while offline must fail without mutating state to starting.
	if err := h.StartStream(cam); err == nil {
		t.Fatal("expected StartStream to fail while camera is offline")
	}
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusIdle {
		t.Fatalf("expected idle status after offline StartStream, got %s", rt.Stream)
	}

	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)
	if len(edge.types()) != 1 || edge.types()[0] != protocol.TypeStartStream {
		t.Fatalf("expected initial start_stream on always_on register, got %v", edge.types())
	}

	// Report error -> bounded backoff retry should issue a second start_stream with a fresh token.
	errEv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusError,
		Detail: "srt disconnected",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, errEv)

	waitUntil(t, 500*time.Millisecond, func() bool {
		return len(edge.envelopes()) >= 2
	}, "expected retry start_stream after StreamStatusError")

	envs := edge.envelopes()
	var cmd1, cmd2 protocol.StartStreamCommand
	_ = envs[0].DecodePayload(&cmd1)
	_ = envs[1].DecodePayload(&cmd2)
	if cmd1.PublishToken == "" || cmd2.PublishToken == "" || cmd1.PublishToken == cmd2.PublishToken {
		t.Fatalf("expected distinct fresh publish tokens, got %q and %q", cmd1.PublishToken, cmd2.PublishToken)
	}

	// Reporting live resets backoff.
	liveEv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEv)

	// If SendCommand fails in StartStream, status reverts and schedules a retry.
	edge.setSendErr(errors.New("ws write failed"))
	if err := h.StartStream(cam); err == nil {
		t.Fatal("expected StartStream error when sender fails")
	}
	if h.Runtime(cam.ID).Stream == protocol.StreamStatusStarting {
		t.Fatal("expected status not to remain starting after SendCommand failure")
	}

	// Clear error and confirm scheduled retry succeeds.
	before := len(edge.envelopes())
	edge.setSendErr(nil)
	waitUntil(t, 500*time.Millisecond, func() bool {
		return len(edge.envelopes()) > before
	}, "expected retry after StartStream SendCommand failure")
}

func TestHubRemoveCameraAndDisconnectEdge(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 50*time.Millisecond, 30*time.Millisecond, newTestLogger())
	defer h.Close()

	var mu sync.Mutex
	var onlineEvents []bool
	h.SetHooks(Hooks{
		OnOnlineChange: func(_ store.Camera, online bool) {
			mu.Lock()
			onlineEvents = append(onlineEvents, online)
			mu.Unlock()
		},
	})

	cam := testCamera("cam-remove", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	waitUntil(t, 500*time.Millisecond, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(onlineEvents) == 1 && onlineEvents[0]
	}, "expected initial online hook")

	// RemoveCamera closes sender and prevents ghost offline alert.
	h.RemoveCamera(cam.ID)
	if !edge.closed.Load() {
		t.Fatal("expected RemoveCamera to close active edge sender")
	}
	if h.IsOnline(cam.ID) {
		t.Fatal("expected IsOnline=false after RemoveCamera")
	}
	// Late UnregisterEdge from exited WS loop must be a no-op.
	h.UnregisterEdge(cam, sessID)
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	if len(onlineEvents) != 1 {
		t.Fatalf("expected no ghost offline alert after RemoveCamera, got %v", onlineEvents)
	}
	mu.Unlock()

	// DisconnectEdge closes sender on token rotation and marks camera offline.
	cam2 := testCamera("cam-rotate", protocol.StreamModeOnDemand)
	edge2 := &fakeEdgeSender{}
	h.RegisterEdge(cam2, edge2)
	h.DisconnectEdge(cam2.ID)
	if !edge2.closed.Load() {
		t.Fatal("expected DisconnectEdge to close active edge sender")
	}
	if h.IsOnline(cam2.ID) {
		t.Fatal("expected IsOnline=false after DisconnectEdge")
	}
}

func TestHubStaleSessionFencing(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-1", protocol.StreamModeOnDemand)
	edge1 := &fakeEdgeSender{}
	sess1 := h.RegisterEdge(cam, edge1)

	edge2 := &fakeEdgeSender{}
	sess2 := h.RegisterEdge(cam, edge2)
	if !edge1.closed.Load() {
		t.Fatal("expected old edge sender to be closed on reconnect")
	}

	// Envelope from stale session sess1 must be ignored.
	staleHello, _ := protocol.NewEnvelope(protocol.TypeHello, "", protocol.HelloPayload{Hostname: "stale-pi"})
	h.HandleEdgeEnvelope(cam.ID, sess1, staleHello)
	if rt := h.Runtime(cam.ID); rt.Hello != nil {
		t.Fatalf("expected stale session envelope to be dropped, got %+v", rt.Hello)
	}

	// Envelope from active session sess2 must be accepted.
	activeHello, _ := protocol.NewEnvelope(protocol.TypeHello, "", protocol.HelloPayload{Hostname: "active-pi"})
	h.HandleEdgeEnvelope(cam.ID, sess2, activeHello)
	if rt := h.Runtime(cam.ID); rt.Hello == nil || rt.Hello.Hostname != "active-pi" {
		t.Fatalf("expected active session hello, got %+v", rt.Hello)
	}
}

func TestHubOrderedPrintAndOnlineHooks(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, 20*time.Millisecond, newTestLogger())

	var mu sync.Mutex
	var events []PrintEventKind
	h.SetHooks(Hooks{
		OnPrintEvent: func(ev PrintEvent) {
			// Introduce slight delay on first event to catch unordered goroutine races.
			if ev.Kind == PrintStarted {
				time.Sleep(15 * time.Millisecond)
			}
			mu.Lock()
			events = append(events, ev.Kind)
			mu.Unlock()
		},
	})

	cam := testCamera("cam-1", protocol.StreamModeOnDemand)
	sessID := h.RegisterEdge(cam, &fakeEdgeSender{})

	sendState := func(st protocol.PrinterState) {
		env, _ := protocol.NewEnvelope(protocol.TypePrinterState, "", st)
		h.HandleEdgeEnvelope(cam.ID, sessID, env)
	}

	sendState(protocol.PrinterState{Connected: true, GCodeState: "IDLE", LayerNum: 0})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "RUNNING", LayerNum: 1, TotalLayerNum: 50})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "RUNNING", LayerNum: 2, TotalLayerNum: 50})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "FINISH", LayerNum: 50, TotalLayerNum: 50})

	// Close() must drain all queued hook callbacks in exact FIFO order.
	h.Close()

	mu.Lock()
	defer mu.Unlock()
	want := []PrintEventKind{PrintStarted, LayerAdvanced, LayerAdvanced, PrintFinished}
	if len(events) != len(want) {
		t.Fatalf("events=%v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events[%d]=%s, want %s (full: %v)", i, events[i], want[i], events)
		}
	}
}

func TestHubSetRecordingHonorsIdleTimer(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 40*time.Millisecond, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-1", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	h.RegisterEdge(cam, edge)

	_, _, _ = h.AcquireViewer(cam, "v1", time.Minute)
	h.SetRecording(cam.ID, true)
	h.ReleaseViewer(cam, "v1")

	// While recording is active, idle grace must NOT send stop_stream.
	time.Sleep(100 * time.Millisecond)
	for _, typ := range edge.types() {
		if typ == protocol.TypeStopStream {
			t.Fatalf("stop_stream must not be sent while recording is active: %v", edge.types())
		}
	}

	// Stopping recording reschedules idle timer and stops the stream after idle grace.
	h.SetRecording(cam.ID, false)
	waitUntil(t, 500*time.Millisecond, func() bool {
		types := edge.types()
		return len(types) >= 2 && types[len(types)-1] == protocol.TypeStopStream
	}, "expected stop_stream after SetRecording(false) and idle grace")
}

func TestHubSyncCameraConfigSweepExpiredViewersAndBrowserSubscribe(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 30*time.Millisecond, time.Second, newTestLogger())
	defer h.Close()

	ch, unsub := h.SubscribeBrowser()
	defer unsub()

	cam := testCamera("cam-1", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	h.RegisterEdge(cam, edge)

	// Verify browser received camera_status event.
	select {
	case ev := <-ch:
		if ev.Type != protocol.BrowserEventCameraStatus || ev.CameraID != cam.ID {
			t.Fatalf("unexpected browser event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for browser event")
	}

	// Switch to always_on via SyncCameraConfig -> sends update_controls and start_stream.
	cam.Mode = protocol.StreamModeAlwaysOn
	cam.Controls.RotationDeg = 180
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig always_on: %v", err)
	}
	types := edge.types()
	if len(types) != 2 || types[0] != protocol.TypeUpdateControls || types[1] != protocol.TypeStartStream {
		t.Fatalf("expected [update_controls start_stream], got %v", types)
	}

	// Switch back to on_demand and test SweepExpiredViewers.
	cam.Mode = protocol.StreamModeOnDemand
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig on_demand: %v", err)
	}
	_, _, _ = h.AcquireViewer(cam, "expired-viewer", 10*time.Millisecond)
	time.Sleep(25 * time.Millisecond)
	h.SweepExpiredViewers()

	if rt := h.Runtime(cam.ID); rt.ViewerCount != 0 {
		t.Fatalf("expected ViewerCount=0 after SweepExpiredViewers, got %d", rt.ViewerCount)
	}
	waitUntil(t, 500*time.Millisecond, func() bool {
		all := edge.types()
		return all[len(all)-1] == protocol.TypeStopStream
	}, "expected stop_stream after viewer lease expiry and idle grace")
}
