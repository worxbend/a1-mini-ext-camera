package hub

import (
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type fakeEdgeSender struct {
	mu   sync.Mutex
	sent []protocol.Envelope
}

func (f *fakeEdgeSender) Send(env protocol.Envelope) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, env)
	return nil
}

func (f *fakeEdgeSender) Close() error { return nil }

func (f *fakeEdgeSender) types() []protocol.MessageType {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]protocol.MessageType, len(f.sent))
	for i, e := range f.sent {
		out[i] = e.Type
	}
	return out
}

func TestHubOnDemandWakeAndIdleStop(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "example-passphrase-12345", 50*time.Millisecond, 50*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))

	prof, _ := protocol.PresetProfile("1080p15")
	cam := store.Camera{
		ID:      "cam-1",
		Slug:    "a1-mini",
		Name:    "A1 Mini",
		Mode:    protocol.StreamModeOnDemand,
		Profile: prof,
	}

	edge := &fakeEdgeSender{}
	h.RegisterEdge(cam, edge)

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

	// Simulate edge reporting live
	env, _ := protocol.NewEnvelope(protocol.TypeStreamState, "", protocol.StreamStateEvent{Status: protocol.StreamStatusLive})
	h.HandleEdgeEnvelope(cam, env)
	if !h.IsStreaming(cam.ID) {
		t.Fatal("expected IsStreaming=true")
	}

	// Release viewer -> idle grace timer (50ms) should send stop_stream
	h.ReleaseViewer(cam, "viewer-1")
	time.Sleep(120 * time.Millisecond)

	types := edge.types()
	if len(types) != 2 || types[1] != protocol.TypeStopStream {
		t.Fatalf("expected stop_stream after idle grace, got %v", types)
	}
}

func TestHubPrintLifecycleDetection(t *testing.T) {
	t.Parallel()

	tm := auth.NewTokenManager("internal")
	h := New(tm, "cam.example.com:8890", "", time.Second, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))

	var mu sync.Mutex
	var events []PrintEventKind
	h.SetHooks(Hooks{
		OnPrintEvent: func(ev PrintEvent) {
			mu.Lock()
			events = append(events, ev.Kind)
			mu.Unlock()
		},
	})

	cam := store.Camera{ID: "cam-1", Slug: "a1-mini"}
	sendState := func(st protocol.PrinterState) {
		env, _ := protocol.NewEnvelope(protocol.TypePrinterState, "", st)
		h.HandleEdgeEnvelope(cam, env)
		time.Sleep(20 * time.Millisecond)
	}

	sendState(protocol.PrinterState{Connected: true, GCodeState: "IDLE", LayerNum: 0})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "RUNNING", LayerNum: 1, TotalLayerNum: 50})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "RUNNING", LayerNum: 2, TotalLayerNum: 50})
	sendState(protocol.PrinterState{Connected: true, GCodeState: "FINISH", LayerNum: 50, TotalLayerNum: 50})

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 3 {
		t.Fatalf("expected print_started, layer_advanced, print_finished; got %v", events)
	}
}
