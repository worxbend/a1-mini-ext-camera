package hub

import (
	"context"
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

	ch, unsub := h.SubscribeBrowser("user-1", "sess-1")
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

	// Switch to always_on via SyncCameraConfig -> sends single start_stream with updated controls & fresh publish token.
	cam.Mode = protocol.StreamModeAlwaysOn
	cam.Controls.RotationDeg = 180
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig always_on: %v", err)
	}
	types := edge.types()
	if len(types) != 1 || types[0] != protocol.TypeStartStream {
		t.Fatalf("expected [start_stream], got %v", types)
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

type hookEdgeSender struct {
	mu      sync.Mutex
	sent    []protocol.Envelope
	onSend  func(protocol.Envelope) error
	closed  atomic.Bool
}

func (s *hookEdgeSender) Send(env protocol.Envelope) error {
	var fn func(protocol.Envelope) error
	s.mu.Lock()
	fn = s.onSend
	s.mu.Unlock()
	if fn != nil {
		if err := fn(env); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.sent = append(s.sent, env)
	s.mu.Unlock()
	return nil
}

func (s *hookEdgeSender) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *hookEdgeSender) types() []protocol.MessageType {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]protocol.MessageType, len(s.sent))
	for i, e := range s.sent {
		out[i] = e.Type
	}
	return out
}

func TestHubConcurrentAcquireViewerDeduplication(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-dedup", protocol.StreamModeOnDemand)
	var startCalls atomic.Int32
	edge := &hookEdgeSender{
		onSend: func(env protocol.Envelope) error {
			if env.Type == protocol.TypeStartStream {
				startCalls.Add(1)
				time.Sleep(15 * time.Millisecond)
			}
			return nil
		},
	}
	h.RegisterEdge(cam, edge)

	const callers = 16
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		vid := "viewer-" + string(rune('a'+i))
		go func() {
			defer wg.Done()
			tok, online, err := h.AcquireViewer(cam, vid, time.Minute)
			if err != nil || !online || tok == "" {
				t.Errorf("AcquireViewer(%s): online=%v tok=%q err=%v", vid, online, tok, err)
			}
		}()
	}
	wg.Wait()

	if got := startCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 start_stream across %d concurrent AcquireViewer calls, got %d", callers, got)
	}
	if rt := h.Runtime(cam.ID); rt.ViewerCount != callers {
		t.Fatalf("ViewerCount=%d, want %d", rt.ViewerCount, callers)
	}
}

func TestHubIdleTimerVsAcquireViewerRaceAndStoppingWake(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 25*time.Millisecond, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-idle-race", protocol.StreamModeOnDemand)
	stopEntered := make(chan struct{}, 1)
	releaseStop := make(chan struct{})
	edge := &hookEdgeSender{
		onSend: func(env protocol.Envelope) error {
			if env.Type == protocol.TypeStopStream {
				select {
				case stopEntered <- struct{}{}:
				default:
				}
				<-releaseStop
			}
			return nil
		},
	}
	sessID := h.RegisterEdge(cam, edge)

	if _, _, err := h.AcquireViewer(cam, "v1", time.Minute); err != nil {
		t.Fatalf("AcquireViewer v1: %v", err)
	}
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	h.ReleaseViewer(cam, "v1")

	// Wait until idleTimer has transitioned status to Stopping and is sending stop_stream.
	select {
	case <-stopEntered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for idleTimer to send stop_stream")
	}

	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusStopping {
		t.Fatalf("expected StreamStatusStopping while idleTimer runs, got %s", rt.Stream)
	}

	// Concurrent viewer arrives while status is Stopping -> must wake and send a fresh start_stream
	// strictly AFTER stop_stream (never letting stop_stream arrive after the waking start_stream).
	wakeDone := make(chan error, 1)
	go func() {
		_, online, err := h.AcquireViewer(cam, "v2", time.Minute)
		if err != nil {
			wakeDone <- err
			return
		}
		if !online {
			wakeDone <- errors.New("expected online=true")
			return
		}
		wakeDone <- nil
	}()

	waitUntil(t, time.Second, func() bool {
		return h.Runtime(cam.ID).Stream == protocol.StreamStatusStarting
	}, "expected StreamStatusStarting while AcquireViewer waits on cmdMu")

	close(releaseStop)
	if err := <-wakeDone; err != nil {
		t.Fatalf("AcquireViewer v2 during stopping: %v", err)
	}

	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusStarting {
		t.Fatalf("expected StreamStatusStarting after AcquireViewer during Stopping, got %s", rt.Stream)
	}
	waitUntil(t, 500*time.Millisecond, func() bool {
		types := edge.types()
		return len(types) == 3
	}, "expected [start_stream, stop_stream, start_stream]")

	types := edge.types()
	if len(types) != 3 || types[0] != protocol.TypeStartStream || types[1] != protocol.TypeStopStream || types[2] != protocol.TypeStartStream {
		t.Fatalf("stop_stream delivered out of order relative to waking start_stream: %v", types)
	}
}

func TestHubStaleTimerReplacement(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 20*time.Millisecond, 25*time.Millisecond, newTestLogger())
	defer h.Close()

	var offlineHooks atomic.Int32
	h.SetHooks(Hooks{
		OnOnlineChange: func(_ store.Camera, online bool) {
			if !online {
				offlineHooks.Add(1)
			}
		},
	})

	cam := testCamera("cam-stale-timer", protocol.StreamModeOnDemand)
	edge1 := &fakeEdgeSender{}
	sess1 := h.RegisterEdge(cam, edge1)

	// Start stream, go live, release viewer -> schedules idle timer #1.
	_, _, _ = h.AcquireViewer(cam, "v1", time.Minute)
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sess1, liveEnv)
	h.ReleaseViewer(cam, "v1")

	// Rapidly acquire and release again before timer #1 fires -> bumps idleGen.
	time.Sleep(10 * time.Millisecond)
	_, _, _ = h.AcquireViewer(cam, "v2", time.Minute)
	time.Sleep(25 * time.Millisecond)

	// Timer #1 must NOT have stopped the stream while v2 is watching.
	for _, typ := range edge1.types() {
		if typ == protocol.TypeStopStream {
			t.Fatalf("stale idle timer fired while viewer v2 was active: %v", edge1.types())
		}
	}

	// Disconnect then quickly reconnect -> stale offlineTimer must NOT emit offline hook.
	h.UnregisterEdge(cam, sess1)
	time.Sleep(10 * time.Millisecond)
	edge2 := &fakeEdgeSender{}
	h.RegisterEdge(cam, edge2)
	time.Sleep(50 * time.Millisecond)
	if offlineHooks.Load() != 0 {
		t.Fatalf("expected 0 offline hooks after rapid reconnect, got %d", offlineHooks.Load())
	}
}

func TestHubSupersededSessionRollbackFencing(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	h.SetRetryBackoff(15*time.Millisecond, 30*time.Millisecond)
	defer h.Close()

	cam := testCamera("cam-fence", protocol.StreamModeAlwaysOn)

	sendStarted := make(chan struct{}, 1)
	allowFail := make(chan struct{})
	edge1 := &hookEdgeSender{
		onSend: func(env protocol.Envelope) error {
			if env.Type == protocol.TypeStartStream {
				select {
				case sendStarted <- struct{}{}:
				default:
				}
				<-allowFail
				return errors.New("stale session broken pipe")
			}
			return nil
		},
	}

	// Register edge1 (always_on triggers StartStream on edge1 which blocks in Send).
	regDone := make(chan struct{})
	go func() {
		defer close(regDone)
		h.RegisterEdge(cam, edge1)
	}()

	select {
	case <-sendStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for edge1 StartStream")
	}

	// Supersede edge1 with healthy edge2 while edge1 is still blocked in Send.
	edge2 := &fakeEdgeSender{}
	sess2Ch := make(chan string, 1)
	go func() {
		sess2Ch <- h.RegisterEdge(cam, edge2)
	}()

	waitUntil(t, time.Second, func() bool {
		return edge1.closed.Load()
	}, "expected edge1 to be closed when edge2 supersedes it")

	// Let edge1's Send return an error -> rollback MUST NOT touch edge2's Starting/Live state or schedule retries.
	close(allowFail)
	<-regDone
	sess2 := <-sess2Ch

	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusStarting || rt.StreamError != "" {
		t.Fatalf("superseded edge1 rollback clobbered edge2 Starting state: %+v", rt)
	}

	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sess2, liveEnv)
	time.Sleep(60 * time.Millisecond)

	rt := h.Runtime(cam.ID)
	if rt.Stream != protocol.StreamStatusLive || rt.StreamError != "" {
		t.Fatalf("superseded edge1 rollback clobbered edge2 state: %+v", rt)
	}
	if len(edge2.types()) != 1 {
		t.Fatalf("expected only initial start_stream on edge2 (no spurious retry), got %v", edge2.types())
	}
}

func TestHubDetectPrintEventsLifecycleEdgeCases(t *testing.T) {
	t.Parallel()

	cam := testCamera("cam-print", protocol.StreamModeOnDemand)
	kinds := func(evs []PrintEvent) []PrintEventKind {
		out := make([]PrintEventKind, len(evs))
		for i, e := range evs {
			out[i] = e.Kind
		}
		return out
	}

	// PAUSE -> RUNNING must NOT emit PrintStarted.
	evs := detectPrintEvents(cam,
		protocol.PrinterState{Connected: true, GCodeState: "PAUSE", SubtaskName: "benchy.3mf", LayerNum: 10},
		protocol.PrinterState{Connected: true, GCodeState: "RUNNING", SubtaskName: "benchy.3mf", LayerNum: 10},
	)
	if len(evs) != 0 {
		t.Fatalf("PAUSE->RUNNING emitted unexpected events: %v", kinds(evs))
	}

	// PAUSE -> FAILED emits PrintFailed.
	evs = detectPrintEvents(cam,
		protocol.PrinterState{Connected: true, GCodeState: "PAUSE", SubtaskName: "benchy.3mf", LayerNum: 10},
		protocol.PrinterState{Connected: true, GCodeState: "FAILED", SubtaskName: "benchy.3mf", LayerNum: 10},
	)
	if got := kinds(evs); len(got) != 1 || got[0] != PrintFailed {
		t.Fatalf("PAUSE->FAILED got %v, want [print_failed]", got)
	}

	// PREPARE -> FAILED emits PrintFailed.
	evs = detectPrintEvents(cam,
		protocol.PrinterState{Connected: true, GCodeState: "PREPARE", SubtaskName: "benchy.3mf"},
		protocol.PrinterState{Connected: true, GCodeState: "FAILED", SubtaskName: "benchy.3mf"},
	)
	if got := kinds(evs); len(got) != 1 || got[0] != PrintFailed {
		t.Fatalf("PREPARE->FAILED got %v, want [print_failed]", got)
	}

	// PAUSE -> FINISH emits PrintFinished.
	evs = detectPrintEvents(cam,
		protocol.PrinterState{Connected: true, GCodeState: "PAUSE", SubtaskName: "benchy.3mf", LayerNum: 50},
		protocol.PrinterState{Connected: true, GCodeState: "FINISH", SubtaskName: "benchy.3mf", LayerNum: 50},
	)
	if got := kinds(evs); len(got) != 1 || got[0] != PrintFinished {
		t.Fatalf("PAUSE->FINISH got %v, want [print_finished]", got)
	}

	// Reconnect resume (prev.Connected == false) with matching SubtaskName must NOT emit PrintStarted.
	evs = detectPrintEvents(cam,
		protocol.PrinterState{Connected: false, GCodeState: "IDLE", SubtaskName: "benchy.3mf", LayerNum: 1},
		protocol.PrinterState{Connected: true, GCodeState: "RUNNING", SubtaskName: "benchy.3mf", LayerNum: 1},
	)
	if len(evs) != 0 {
		t.Fatalf("reconnect matching subtask emitted unexpected events: %v", kinds(evs))
	}

	// Reconnect resume (prev.Connected == false) with LayerNum > 1 must NOT emit PrintStarted (only LayerAdvanced if layer increased).
	evs = detectPrintEvents(cam,
		protocol.PrinterState{Connected: false, GCodeState: "", LayerNum: 5},
		protocol.PrinterState{Connected: true, GCodeState: "RUNNING", SubtaskName: "other.3mf", LayerNum: 6},
	)
	if got := kinds(evs); len(got) != 1 || got[0] != LayerAdvanced {
		t.Fatalf("reconnect mid-print got %v, want [layer_advanced]", got)
	}

	// Reconnect followed by brand-new print (different subtask, layer <= 1) DOES emit PrintStarted.
	evs = detectPrintEvents(cam,
		protocol.PrinterState{Connected: false, GCodeState: "IDLE", SubtaskName: "old.3mf", LayerNum: 0},
		protocol.PrinterState{Connected: true, GCodeState: "RUNNING", SubtaskName: "new.3mf", LayerNum: 1},
	)
	if got := kinds(evs); len(got) != 2 || got[0] != PrintStarted || got[1] != LayerAdvanced {
		t.Fatalf("fresh print after disconnect got %v, want [print_started layer_advanced]", got)
	}
}

func TestHubTokenRefreshIdleWakeWithoutErrorOrBackoff(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	h.SetRetryBackoff(5*time.Second, 30*time.Second) // long backoff proves no retry delay was used
	defer h.Close()

	ch, unsub := h.SubscribeBrowser("user-1", "sess-1")
	defer unsub()

	cam := testCamera("cam-refresh", protocol.StreamModeAlwaysOn)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	// Drain earlier browser events.
	for len(ch) > 0 {
		<-ch
	}

	// Edge reports Idle with detail="token_refresh" while always_on stream is demanded.
	refreshEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusIdle,
		Detail: "token_refresh",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, refreshEnv)

	envs := edge.envelopes()
	if len(envs) != 2 || envs[1].Type != protocol.TypeStartStream {
		t.Fatalf("expected immediate second start_stream on token_refresh, got %v", edge.types())
	}
	var cmd1, cmd2 protocol.StartStreamCommand
	_ = envs[0].DecodePayload(&cmd1)
	_ = envs[1].DecodePayload(&cmd2)
	if cmd2.PublishToken == "" || cmd2.PublishToken == cmd1.PublishToken {
		t.Fatalf("expected fresh publish token on token_refresh, got %q vs %q", cmd1.PublishToken, cmd2.PublishToken)
	}

	// Ensure StreamStatusError was never broadcast.
	for len(ch) > 0 {
		ev := <-ch
		if ev.Type == protocol.BrowserEventCameraStatus {
			if rt, ok := ev.Payload.(CameraRuntime); ok && rt.Stream == protocol.StreamStatusError {
				t.Fatalf("token_refresh must not flash StreamStatusError: %+v", rt)
			}
		}
	}
}

func TestHubSyncCameraConfigLiveIdleMetadataAndOffline(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 30*time.Millisecond, time.Second, newTestLogger())
	defer h.Close()

	// Offline SyncCameraConfig must be a no-op and NOT allocate state in h.cameras.
	offlineCam := testCamera("cam-offline", protocol.StreamModeAlwaysOn)
	if err := h.SyncCameraConfig(offlineCam); err != nil {
		t.Fatalf("SyncCameraConfig offline: %v", err)
	}
	h.mu.RLock()
	_, allocated := h.cameras[offlineCam.ID]
	h.mu.RUnlock()
	if allocated {
		t.Fatal("SyncCameraConfig should not allocate cameraState for offline camera")
	}

	cam := testCamera("cam-sync", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	// 1. Metadata-only change while idle -> sends nothing.
	cam.Name = "Renamed Idle"
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig metadata idle: %v", err)
	}
	if len(edge.types()) != 0 {
		t.Fatalf("expected 0 commands for metadata-only change while idle, got %v", edge.types())
	}

	// 2. Controls change while idle -> sends update_controls only.
	cam.Controls.EV = 0.5
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig controls idle: %v", err)
	}
	if types := edge.types(); len(types) != 1 || types[0] != protocol.TypeUpdateControls {
		t.Fatalf("expected [update_controls] while idle, got %v", types)
	}

	// 3. Start stream & go Live.
	_, _, _ = h.AcquireViewer(cam, "v1", time.Minute)
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)
	beforeCount := len(edge.envelopes())

	// 4. Metadata-only change while Live -> must NOT interrupt stream.
	cam.Name = "Renamed Live"
	cam.TimelapseConfig.IntervalSec = 60
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig metadata live: %v", err)
	}
	if len(edge.envelopes()) != beforeCount {
		t.Fatalf("metadata-only SyncCameraConfig interrupted live stream: %v", edge.types())
	}

	// 5. Controls/profile change while Live -> invokes StartStream with fresh publish token.
	cam.Controls.RotationDeg = 180
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig controls live: %v", err)
	}
	envs := edge.envelopes()
	if len(envs) != beforeCount+1 || envs[len(envs)-1].Type != protocol.TypeStartStream {
		t.Fatalf("expected StartStream on controls change while live, got %v", edge.types())
	}
	var startCmd protocol.StartStreamCommand
	_ = envs[len(envs)-1].DecodePayload(&startCmd)
	if startCmd.Controls.RotationDeg != 180 || startCmd.PublishToken == "" {
		t.Fatalf("unexpected start_stream command after live controls change: %+v", startCmd)
	}
}

func TestHubConcurrentSyncCameraConfigAndStartStreamOrdering(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-order", protocol.StreamModeOnDemand)
	updateEntered := make(chan struct{}, 1)
	releaseUpdate := make(chan struct{})
	edge := &hookEdgeSender{
		onSend: func(env protocol.Envelope) error {
			if env.Type == protocol.TypeUpdateControls {
				select {
				case updateEntered <- struct{}{}:
				default:
				}
				<-releaseUpdate
			}
			return nil
		},
	}
	h.RegisterEdge(cam, edge)

	// Trigger update_controls while idle; it blocks in Send while holding cmdMu.
	cam1 := cam
	cam1.Controls.EV = 0.5
	syncDone := make(chan error, 1)
	go func() {
		syncDone <- h.SyncCameraConfig(cam1)
	}()
	select {
	case <-updateEntered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for update_controls to enter Send")
	}

	// Concurrent StartStream with newer controls must wait for cmdMu and deliver AFTER update_controls.
	cam2 := cam1
	cam2.Controls.EV = 1.0
	startDone := make(chan error, 1)
	go func() {
		startDone <- h.StartStream(cam2)
	}()
	waitUntil(t, time.Second, func() bool {
		return h.Runtime(cam.ID).Stream == protocol.StreamStatusStarting
	}, "expected Starting state while StartStream waits on cmdMu")

	close(releaseUpdate)
	if err := <-syncDone; err != nil {
		t.Fatalf("SyncCameraConfig: %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("StartStream: %v", err)
	}

	types := edge.types()
	if len(types) != 2 || types[0] != protocol.TypeUpdateControls || types[1] != protocol.TypeStartStream {
		t.Fatalf("expected [update_controls, start_stream], got %v", types)
	}
}

func TestHubSetRecordingWakeNoAllocAndSyncRecoveryFromErrorStopping(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	// SetRecording(false) on unknown camera must NOT allocate cameraState.
	h.SetRecording("cam-unknown", false)
	h.mu.RLock()
	_, allocated := h.cameras["cam-unknown"]
	h.mu.RUnlock()
	if allocated {
		t.Fatal("SetRecording(false) must not allocate cameraState for unknown camera")
	}

	// SetRecording(true) wakes Idle, Error, and Stopping streams.
	cam := testCamera("cam-rec-wake", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	// 1. Wake from Idle.
	h.SetRecording(cam.ID, true)
	if types := edge.types(); len(types) != 1 || types[0] != protocol.TypeStartStream {
		t.Fatalf("expected SetRecording(true) to wake Idle stream, got %v", types)
	}

	// 2. Transition to Error, clear recording, then SetRecording(true) wakes Error.
	h.SetRecording(cam.ID, false)
	errEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusError, Detail: "encoder error",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, errEnv)
	h.SetRecording(cam.ID, true)
	if types := edge.types(); len(types) != 2 || types[1] != protocol.TypeStartStream {
		t.Fatalf("expected SetRecording(true) to wake Error stream, got %v", types)
	}

	// 3. SyncCameraConfig recovers demanded stream from Error and Stopping immediately.
	h.HandleEdgeEnvelope(cam.ID, sessID, errEnv) // recording is still true -> demanded
	cam.Controls.EV = -0.5
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig from Error: %v", err)
	}
	if types := edge.types(); len(types) != 3 || types[2] != protocol.TypeStartStream {
		t.Fatalf("expected SyncCameraConfig to recover demanded Error stream, got %v", types)
	}

	// Force Stopping while still demanded, then SyncCameraConfig with changed controls -> immediate wake.
	h.mu.Lock()
	h.cameras[cam.ID].status = protocol.StreamStatusStopping
	h.mu.Unlock()
	cam.Controls.EV = 0.25
	if err := h.SyncCameraConfig(cam); err != nil {
		t.Fatalf("SyncCameraConfig from Stopping: %v", err)
	}
	if types := edge.types(); len(types) != 4 || types[3] != protocol.TypeStartStream {
		t.Fatalf("expected SyncCameraConfig to recover demanded Stopping stream, got %v", types)
	}

	// SetRecording on closed Hub returns early without panicking or allocating.
	h.Close()
	h.SetRecording("cam-after-close", true)
	h.mu.RLock()
	_, allocClosed := h.cameras["cam-after-close"]
	h.mu.RUnlock()
	if allocClosed {
		t.Fatal("SetRecording on closed Hub must return early without allocating")
	}
}

func TestHubStopStreamSendCommandAndRunMaintenance(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	// Offline StopStream and SendCommand return errors.
	if err := h.StopStream("missing"); err == nil {
		t.Fatal("expected error from StopStream on offline camera")
	}
	if err := h.SendCommand("missing", protocol.TypeStopStream, nil); err == nil {
		t.Fatal("expected error from SendCommand on offline camera")
	}

	cam := testCamera("cam-ops", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	if err := h.StartStream(cam); err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	// StopStream transitions active stream to Stopping and sends stop_stream.
	if err := h.StopStream(cam.ID); err != nil {
		t.Fatalf("StopStream: %v", err)
	}
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusStopping {
		t.Fatalf("expected StreamStatusStopping after StopStream, got %s", rt.Stream)
	}
	if types := edge.types(); len(types) != 2 || types[1] != protocol.TypeStopStream {
		t.Fatalf("expected [start_stream, stop_stream], got %v", types)
	}

	// SendCommand sends envelope with generated RequestID.
	if err := h.SendCommand(cam.ID, protocol.TypeUpdateControls, protocol.UpdateControlsCommand{
		Profile:  cam.Profile,
		Controls: cam.Controls,
	}); err != nil {
		t.Fatalf("SendCommand: %v", err)
	}
	envs := edge.envelopes()
	if len(envs) != 3 || envs[2].Type != protocol.TypeUpdateControls || envs[2].RequestID == "" {
		t.Fatalf("unexpected SendCommand envelope: %+v", envs)
	}

	// RunMaintenance exits cleanly on context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	maintDone := make(chan struct{})
	go func() {
		defer close(maintDone)
		h.RunMaintenance(ctx)
	}()
	cancel()
	select {
	case <-maintDone:
	case <-time.After(time.Second):
		t.Fatal("RunMaintenance did not exit promptly after context cancel")
	}
}

func TestHubEdgeEventValidationTeardownIdleAndStartErrorTransition(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	h.SetRetryBackoff(20*time.Millisecond, 60*time.Millisecond)
	defer h.Close()

	var frameResultCalls atomic.Int32
	h.SetHooks(Hooks{
		OnFrameResult: func(_ store.Camera, _ string, _ protocol.FrameResultPayload) {
			frameResultCalls.Add(1)
		},
	})

	cam := testCamera("cam-val", protocol.StreamModeAlwaysOn)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	// Initial always_on StartStream put camera in Starting with awaitingStartAck=true.
	envs := edge.envelopes()
	if len(envs) != 1 || envs[0].RequestID == "" {
		t.Fatalf("expected initial start_stream with request_id, got %+v", envs)
	}
	startReqID := envs[0].RequestID

	// 1. Invalid StreamStateEvent (unknown status or null byte) must be dropped without mutating state.
	badState1, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: "bogus"})
	badState2, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusError, Detail: "bad\x00detail"})
	h.HandleEdgeEnvelope(cam.ID, sessID, badState1)
	h.HandleEdgeEnvelope(cam.ID, sessID, badState2)
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusStarting {
		t.Fatalf("invalid StreamStateEvent mutated state: %+v", rt)
	}

	// 2. Invalid FrameResultPayload (unknown status or null byte) must be dropped without invoking OnFrameResult.
	badFrame1, _ := protocol.NewEnvelope(protocol.TypeFrameResult, "req-1", protocol.FrameResultPayload{Status: "bogus"})
	badFrame2, _ := protocol.NewEnvelope(protocol.TypeFrameResult, "req-2", protocol.FrameResultPayload{Status: protocol.FrameResultError, Detail: "bad\x00"})
	h.HandleEdgeEnvelope(cam.ID, sessID, badFrame1)
	h.HandleEdgeEnvelope(cam.ID, sessID, badFrame2)
	if frameResultCalls.Load() != 0 {
		t.Fatalf("expected invalid FrameResultPayload to be dropped, calls=%d", frameResultCalls.Load())
	}

	// 3. Bare Idle("") from superseded pipeline teardown must be ignored while Starting + awaitingStartAck + demanded.
	teardownIdle, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle, Detail: ""})
	h.HandleEdgeEnvelope(cam.ID, sessID, teardownIdle)
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusStarting {
		t.Fatalf("bare teardown Idle should be ignored while Starting & awaitingStartAck, got %+v", rt)
	}

	// 4. Non-matching TypeError must NOT mutate Starting state.
	otherErr, _ := protocol.NewEnvelope(protocol.TypeError, "unrelated-req", protocol.ErrorPayload{Code: "other", Message: "ignore me"})
	h.HandleEdgeEnvelope(cam.ID, sessID, otherErr)
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusStarting {
		t.Fatalf("unrelated TypeError mutated Starting state: %+v", rt)
	}

	// 5. Matching TypeError (env.RequestID == startRequestID) transitions Starting -> Error and schedules retry.
	matchErr, _ := protocol.NewEnvelope(protocol.TypeError, startReqID, protocol.ErrorPayload{Code: "start_failed", Message: "srt handshake failed"})
	h.HandleEdgeEnvelope(cam.ID, sessID, matchErr)
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusError || rt.StreamError != "srt handshake failed" {
		t.Fatalf("matching TypeError did not transition to Error: %+v", rt)
	}
	waitUntil(t, 500*time.Millisecond, func() bool {
		return len(edge.envelopes()) >= 2
	}, "expected retry start_stream after matching TypeError")
}

func TestHubMQTTReconnectDeltaPrintTracking(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())

	var mu sync.Mutex
	var events []PrintEventKind
	h.SetHooks(Hooks{
		OnPrintEvent: func(ev PrintEvent) {
			mu.Lock()
			events = append(events, ev.Kind)
			mu.Unlock()
		},
	})

	cam := testCamera("cam-mqtt", protocol.StreamModeOnDemand)
	sessID := h.RegisterEdge(cam, &fakeEdgeSender{})
	sendState := func(st protocol.PrinterState) {
		env, _ := protocol.NewEnvelope(protocol.TypePrinterState, "", st)
		h.HandleEdgeEnvelope(cam.ID, sessID, env)
	}

	// Active print starts cleanly.
	sendState(protocol.PrinterState{Connected: true, GCodeState: "IDLE"})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "RUNNING", SubtaskName: "benchy.3mf", LayerNum: 10})

	// MQTT disconnects -> UI sees disconnected, lastKnownPrinter preserved.
	sendState(protocol.PrinterState{Connected: false, GCodeState: ""})
	if rt := h.Runtime(cam.ID); rt.Printer == nil || rt.Printer.Connected {
		t.Fatalf("expected UI printer state Connected=false, got %+v", rt.Printer)
	}

	// Reconnects with temp-only delta (empty GCodeState) -> UI updates temps, no print events fired.
	sendState(protocol.PrinterState{Connected: true, GCodeState: "", NozzleTempC: 215.5})
	if rt := h.Runtime(cam.ID); rt.Printer == nil || !rt.Printer.Connected || rt.Printer.NozzleTempC != 215.5 {
		t.Fatalf("expected UI printer state updated with temp-only delta, got %+v", rt.Printer)
	}

	// Follow-up RUNNING for same print -> must NOT emit spurious PrintStarted (only LayerAdvanced for layer 11).
	sendState(protocol.PrinterState{Connected: true, GCodeState: "RUNNING", SubtaskName: "benchy.3mf", LayerNum: 11})

	// Another disconnect + temp-only delta, then FINISH -> MUST emit PrintFinished!
	sendState(protocol.PrinterState{Connected: false, GCodeState: ""})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "", BedTempC: 60.0})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "FINISH", SubtaskName: "benchy.3mf", LayerNum: 50})

	// Start a second print, disconnect + temp-only delta, then FAILED -> MUST emit PrintFailed!
	sendState(protocol.PrinterState{Connected: true, GCodeState: "RUNNING", SubtaskName: "part2.3mf", LayerNum: 1})
	sendState(protocol.PrinterState{Connected: false, GCodeState: ""})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "", NozzleTempC: 180.0})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "FAILED", SubtaskName: "part2.3mf", LayerNum: 3})

	h.Close()

	mu.Lock()
	defer mu.Unlock()
	want := []PrintEventKind{
		PrintStarted, LayerAdvanced, // initial RUNNING layer 10
		LayerAdvanced,               // reconnect resume RUNNING layer 11 (NO spurious PrintStarted!)
		PrintFinished,               // disconnect + temp-only -> FINISH
		PrintStarted,                // part2.3mf RUNNING layer 1 (prev FINISH had layer 50)
		PrintFailed,                 // disconnect + temp-only -> FAILED
	}
	if len(events) != len(want) {
		t.Fatalf("events=%v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events[%d]=%s, want %s (full=%v)", i, events[i], want[i], events)
		}
	}
}

func TestHubRecordingSurvivesTransientEdgeDisconnect(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 50*time.Millisecond, 50*time.Millisecond, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-rec-persist", protocol.StreamModeOnDemand)
	edge1 := &fakeEdgeSender{}
	sess1 := h.RegisterEdge(cam, edge1)

	h.SetRecording(cam.ID, true)
	if types := edge1.types(); len(types) != 1 || types[0] != protocol.TypeStartStream {
		t.Fatalf("expected initial start_stream for recording, got %v", types)
	}

	// Transient edge disconnect must preserve Runtime().Recording == true.
	h.UnregisterEdge(cam, sess1)
	if rt := h.Runtime(cam.ID); !rt.Recording || rt.Online {
		t.Fatalf("expected Recording=true, Online=false after disconnect, got %+v", rt)
	}

	// Reconnecting edge immediately wakes stream due to preserved recording demand.
	edge2 := &fakeEdgeSender{}
	h.RegisterEdge(cam, edge2)
	if rt := h.Runtime(cam.ID); !rt.Recording || !rt.Online {
		t.Fatalf("expected Recording=true, Online=true after reconnect, got %+v", rt)
	}
	if types := edge2.types(); len(types) != 1 || types[0] != protocol.TypeStartStream {
		t.Fatalf("expected start_stream on RegisterEdge with active recording, got %v", types)
	}

	// Explicit SetRecording(false) clears recording and stops stream after idle grace.
	h.SetRecording(cam.ID, false)
	if rt := h.Runtime(cam.ID); rt.Recording {
		t.Fatalf("expected Recording=false after SetRecording(false), got %+v", rt)
	}
	waitUntil(t, 500*time.Millisecond, func() bool {
		types := edge2.types()
		return len(types) == 2 && types[1] == protocol.TypeStopStream
	}, "expected stop_stream after SetRecording(false) and idle grace")
}

func TestHubUndemandedStartStreamAndLiveSchedulesIdleStop(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", 35*time.Millisecond, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-undemanded", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	// 1. Calling StartStream on an undemanded on_demand camera schedules idle stop.
	if err := h.StartStream(cam); err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	if types := edge.types(); len(types) != 1 || types[0] != protocol.TypeStartStream {
		t.Fatalf("expected [start_stream], got %v", types)
	}
	waitUntil(t, 500*time.Millisecond, func() bool {
		types := edge.types()
		return len(types) == 2 && types[1] == protocol.TypeStopStream
	}, "expected stop_stream after idleGrace for undemanded StartStream")

	// Edge reports Idle after stop_stream, then unsolicited StreamStatusLive while undemanded -> also schedules idle stop.
	idleEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle})
	h.HandleEdgeEnvelope(cam.ID, sessID, idleEnv)
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)

	waitUntil(t, 500*time.Millisecond, func() bool {
		types := edge.types()
		return len(types) == 3 && types[2] == protocol.TypeStopStream
	}, "expected stop_stream after idleGrace for undemanded StreamStatusLive")
}

func TestHubStreamErrorHygieneOnNonErrorStatesAndIdleRollback(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	cam := testCamera("cam-err-hygiene", protocol.StreamModeOnDemand)
	edge := &fakeEdgeSender{}
	sessID := h.RegisterEdge(cam, edge)

	// 1. Undemanded token_refresh leaves status Idle and Runtime().StreamError == "".
	refreshEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusIdle,
		Detail: "token_refresh",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, refreshEnv)
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusIdle || rt.StreamError != "" {
		t.Fatalf("undemanded token_refresh leaked StreamError: %+v", rt)
	}

	// 2. Non-error state with detail clears previous error detail.
	errEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusError,
		Detail: "pipeline crashed",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, errEnv)
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusError || rt.StreamError != "pipeline crashed" {
		t.Fatalf("expected StreamError populated for Error state, got %+v", rt)
	}
	liveEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{
		Status: protocol.StreamStatusLive,
		Detail: "non-error detail",
	})
	h.HandleEdgeEnvelope(cam.ID, sessID, liveEnv)
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusLive || rt.StreamError != "" {
		t.Fatalf("expected StreamError empty for Live state, got %+v", rt)
	}

	// Return to Idle so executeStart failure rolls back to Idle.
	idleEnv, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusIdle})
	h.HandleEdgeEnvelope(cam.ID, sessID, idleEnv)

	// 3. executeStart idle rollback (undemanded on_demand camera) leaves StreamError == "".
	edge.setSendErr(errors.New("ws send failed"))
	if err := h.StartStream(cam); err == nil {
		t.Fatal("expected StartStream error on failing sender")
	}
	if rt := h.Runtime(cam.ID); rt.Stream != protocol.StreamStatusIdle || rt.StreamError != "" {
		t.Fatalf("executeStart idle rollback leaked StreamError: %+v", rt)
	}
}

func TestHubOfflineTimerAndReconnectOnlineHooks(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, 30*time.Millisecond, newTestLogger())
	defer h.Close()

	var mu sync.Mutex
	var events []bool
	h.SetHooks(Hooks{
		OnOnlineChange: func(_ store.Camera, online bool) {
			mu.Lock()
			events = append(events, online)
			mu.Unlock()
		},
	})

	cam := testCamera("cam-offline-hook", protocol.StreamModeOnDemand)
	sess1 := h.RegisterEdge(cam, &fakeEdgeSender{})
	waitUntil(t, 500*time.Millisecond, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 1 && events[0]
	}, "expected initial OnOnlineChange(true)")

	// Disconnect and wait past offlineGrace -> OnOnlineChange(false) fires.
	h.UnregisterEdge(cam, sess1)
	waitUntil(t, 500*time.Millisecond, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 2 && !events[1]
	}, "expected OnOnlineChange(false) after offlineGrace")

	// Reconnect after offline grace -> re-emits OnOnlineChange(true).
	h.RegisterEdge(cam, &fakeEdgeSender{})
	waitUntil(t, 500*time.Millisecond, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) == 3 && events[2]
	}, "expected OnOnlineChange(true) on reconnect after offlineGrace")
}

func TestHubDisconnectBrowserSessionAndUser(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	chA1, unsubA1 := h.SubscribeBrowser("user-a", "sess-a1")
	defer unsubA1()
	chA2, unsubA2 := h.SubscribeBrowser("user-a", "sess-a2")
	defer unsubA2()
	chA3, unsubA3 := h.SubscribeBrowser("user-a", "sess-a3")
	defer unsubA3()
	chB1, unsubB1 := h.SubscribeBrowser("user-b", "sess-b1")
	defer unsubB1()

	isClosed := func(ch <-chan protocol.BrowserEvent) bool {
		select {
		case _, ok := <-ch:
			return !ok
		default:
			return false
		}
	}

	// Empty-argument calls are no-ops.
	h.DisconnectBrowserSession("")
	h.DisconnectBrowserUser("", "sess-a1")
	if isClosed(chA1) || isClosed(chA2) || isClosed(chA3) || isClosed(chB1) {
		t.Fatal("empty-argument disconnect calls must be no-ops")
	}

	// DisconnectBrowserSession closes only matching session.
	h.DisconnectBrowserSession("sess-a1")
	if !isClosed(chA1) {
		t.Fatal("expected chA1 closed by DisconnectBrowserSession")
	}
	if isClosed(chA2) || isClosed(chA3) || isClosed(chB1) {
		t.Fatal("DisconnectBrowserSession closed unrelated channels")
	}

	// DisconnectBrowserUser with keepSessionHash preserves kept session and other users.
	h.DisconnectBrowserUser("user-a", "sess-a2")
	if !isClosed(chA3) {
		t.Fatal("expected chA3 closed by DisconnectBrowserUser")
	}
	if isClosed(chA2) || isClosed(chB1) {
		t.Fatal("DisconnectBrowserUser closed kept session or other user's session")
	}

	// DisconnectBrowserUser with empty keepSessionHash closes all remaining sessions for user-a.
	h.DisconnectBrowserUser("user-a", "")
	if !isClosed(chA2) {
		t.Fatal("expected chA2 closed by DisconnectBrowserUser with empty keepSessionHash")
	}
	if isClosed(chB1) {
		t.Fatal("DisconnectBrowserUser affected other user's session")
	}
}

func TestHubRetryDelayLockedExponentialDoublingAndCapping(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, newTestLogger())
	defer h.Close()

	h.SetRetryBackoff(2*time.Second, 30*time.Second)

	want := []time.Duration{
		2 * time.Second,  // attempt 0
		4 * time.Second,  // attempt 1
		8 * time.Second,  // attempt 2
		16 * time.Second, // attempt 3
		30 * time.Second, // attempt 4 (capped)
		30 * time.Second, // attempt 5 (stays capped)
		30 * time.Second, // attempt 6 (no overflow)
	}
	h.mu.RLock()
	for attempt, exp := range want {
		if got := h.retryDelayLocked(attempt); got != exp {
			h.mu.RUnlock()
			t.Fatalf("retryDelayLocked(%d) = %s, want %s", attempt, got, exp)
		}
	}
	// Very large attempt count must cap without integer overflow.
	if got := h.retryDelayLocked(100); got != 30*time.Second {
		h.mu.RUnlock()
		t.Fatalf("retryDelayLocked(100) = %s, want 30s", got)
	}
	h.mu.RUnlock()
}
