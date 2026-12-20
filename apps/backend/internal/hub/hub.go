package hub

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	defaultRetryBase = 2 * time.Second
	defaultRetryMax  = 30 * time.Second
	hookQueueCap     = 64
)

// PrintEventKind identifies Bambu A1 mini lifecycle transitions detected from MQTT reports.
type PrintEventKind string

const (
	PrintStarted  PrintEventKind = "print_started"
	LayerAdvanced PrintEventKind = "layer_advanced"
	PrintFinished PrintEventKind = "print_finished"
	PrintFailed   PrintEventKind = "print_failed"
)

// PrintEvent notifies downstream media/timelapse and alerting subsystems.
type PrintEvent struct {
	Kind   PrintEventKind
	Camera store.Camera
	State  protocol.PrinterState
	Prev   protocol.PrinterState
}

// CameraRuntime is the live ephemeral status exposed to WebUI clients alongside stored Camera config.
type CameraRuntime struct {
	Online          bool                      `json:"online"`
	Stream          protocol.StreamStatus     `json:"stream_status"`
	StreamError     string                    `json:"stream_error,omitempty"`
	Recording       bool                      `json:"recording"`
	ViewerCount     int                       `json:"viewer_count"`
	Hello           *protocol.HelloPayload    `json:"hello,omitempty"`
	Telemetry       *protocol.PiTelemetry     `json:"telemetry,omitempty"`
	Printer         *protocol.PrinterState    `json:"printer,omitempty"`
	ActiveTimelapse *protocol.TimelapseStatus `json:"active_timelapse,omitempty"`
	UpdatedAt       *time.Time                `json:"updated_at,omitempty"`
}

// EdgeSender abstracts sending envelopes to a connected Pi edge WebSocket session.
type EdgeSender interface {
	Send(env protocol.Envelope) error
	Close() error
}

type edgeSession struct {
	id     string
	camera store.Camera
	sender EdgeSender
}

type browserSub struct {
	ch          chan protocol.BrowserEvent
	userID      string
	sessionHash string
}

type cameraState struct {
	cmdMu                      sync.Mutex // per-camera command serialization mutex; ALWAYS acquire outside h.mu
	edge                       *edgeSession
	status                     protocol.StreamStatus
	statusDetail               string
	recording                  bool
	hello                      *protocol.HelloPayload
	telemetry                  *protocol.PiTelemetry
	printer                    *protocol.PrinterState
	lastKnownPrinter           *protocol.PrinterState
	disconnectedSinceLastKnown bool
	updatedAt                  time.Time
	viewers                    map[string]time.Time
	idleTimer                  *time.Timer
	idleGen                    uint64
	offlineTimer               *time.Timer
	offlineGen                 uint64
	retryTimer                 *time.Timer
	retryGen                   uint64
	retryAttempt               int
	ctrlGen                    uint64
	startRequestID             string
	awaitingStartAck           bool
	wasOnline                  bool
	hookCh                     chan func()
	hookClosed                 bool
}

// Hooks lets higher layers (media/timelapse manager, alert engine) subscribe to hub domain events.
type Hooks struct {
	OnPrintEvent   func(PrintEvent)
	OnTelemetry    func(cam store.Camera, t protocol.PiTelemetry)
	OnOnlineChange func(cam store.Camera, online bool)
	OnFrameResult  func(cam store.Camera, requestID string, res protocol.FrameResultPayload)
}

// Hub coordinates connected Pi edge agents, on-demand viewer ref-counting, and browser event fan-out.
type Hub struct {
	mu            sync.RWMutex
	cameras       map[string]*cameraState
	browsers      map[string]*browserSub
	tokens        *auth.TokenManager
	srtPublicAddr string
	srtPassphrase string
	idleGrace     time.Duration
	offlineGrace  time.Duration
	retryBase     time.Duration
	retryMax      time.Duration
	logger        *slog.Logger
	hooks         Hooks
	hookWG        sync.WaitGroup
	closed        bool
}

// New constructs a Hub for edge/browser coordination.
func New(tokens *auth.TokenManager, srtPublicAddr, srtPassphrase string, idleGrace, offlineGrace time.Duration, logger *slog.Logger) *Hub {
	if idleGrace <= 0 {
		idleGrace = 60 * time.Second
	}
	if offlineGrace <= 0 {
		offlineGrace = 60 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Hub{
		cameras:       make(map[string]*cameraState),
		browsers:      make(map[string]*browserSub),
		tokens:        tokens,
		srtPublicAddr: srtPublicAddr,
		srtPassphrase: srtPassphrase,
		idleGrace:     idleGrace,
		offlineGrace:  offlineGrace,
		retryBase:     defaultRetryBase,
		retryMax:      defaultRetryMax,
		logger:        logger,
	}
}

// SetRetryBackoff configures the bounded exponential backoff used for stream error recovery.
func (h *Hub) SetRetryBackoff(base, maxDelay time.Duration) {
	if base <= 0 {
		base = defaultRetryBase
	}
	if maxDelay < base {
		maxDelay = base
	}
	h.mu.Lock()
	h.retryBase = base
	h.retryMax = maxDelay
	h.mu.Unlock()
}

// SetHooks registers lifecycle callbacks.
func (h *Hub) SetHooks(hooks Hooks) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hooks = hooks
}

func (h *Hub) stateLocked(camID string) *cameraState {
	cs, ok := h.cameras[camID]
	if !ok {
		cs = &cameraState{
			status:  protocol.StreamStatusIdle,
			viewers: make(map[string]time.Time),
		}
		h.cameras[camID] = cs
	}
	return cs
}

func cancelTimer(t **time.Timer, gen *uint64) {
	*gen++
	if *t != nil {
		(*t).Stop()
		*t = nil
	}
}

// IsStreaming reports whether the Pi currently holds the CSI camera for live video.
func (h *Hub) IsStreaming(camID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	cs, ok := h.cameras[camID]
	if !ok || cs.edge == nil {
		return false
	}
	return cs.status == protocol.StreamStatusLive || cs.status == protocol.StreamStatusStarting
}

// IsOnline reports whether an edge agent is currently connected for camID.
func (h *Hub) IsOnline(camID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	cs, ok := h.cameras[camID]
	return ok && cs.edge != nil
}

// Runtime returns a point-in-time snapshot of live camera status.
func (h *Hub) Runtime(camID string) CameraRuntime {
	h.mu.RLock()
	defer h.mu.RUnlock()
	cs, ok := h.cameras[camID]
	if !ok {
		return CameraRuntime{Stream: protocol.StreamStatusIdle}
	}
	streamErr := ""
	if cs.status == protocol.StreamStatusError {
		streamErr = cs.statusDetail
	}
	rt := CameraRuntime{
		Online:      cs.edge != nil,
		Stream:      cs.status,
		StreamError: streamErr,
		Recording:   cs.recording,
		ViewerCount: len(cs.viewers),
		Hello:       cs.hello,
		Telemetry:   cs.telemetry,
		Printer:     cs.printer,
	}
	if !cs.updatedAt.IsZero() {
		t := cs.updatedAt
		rt.UpdatedAt = &t
	}
	return rt
}

// RunMaintenance periodically expires stale viewer leases and short-lived tokens.
func (h *Hub) RunMaintenance(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.SweepExpiredViewers()
			if h.tokens != nil {
				h.tokens.Prune()
			}
		}
	}
}

// Close stops all timers, closes per-camera hook dispatch queues, and waits for queued hooks to finish.
func (h *Hub) Close() {
	var senders []EdgeSender

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	for _, cs := range h.cameras {
		cancelTimer(&cs.idleTimer, &cs.idleGen)
		cancelTimer(&cs.offlineTimer, &cs.offlineGen)
		cancelTimer(&cs.retryTimer, &cs.retryGen)
		if cs.edge != nil {
			senders = append(senders, cs.edge.sender)
			cs.edge = nil
		}
		if cs.hookCh != nil && !cs.hookClosed {
			cs.hookClosed = true
			close(cs.hookCh)
		}
	}
	for id, sub := range h.browsers {
		delete(h.browsers, id)
		close(sub.ch)
	}
	h.mu.Unlock()

	for _, sender := range senders {
		_ = sender.Close()
	}
	h.hookWG.Wait()
}
