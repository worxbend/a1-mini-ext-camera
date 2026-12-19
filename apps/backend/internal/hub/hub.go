package hub

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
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
	Kind    PrintEventKind
	Camera  store.Camera
	State   protocol.PrinterState
	Prev    protocol.PrinterState
}

// CameraRuntime is the live ephemeral status exposed to WebUI clients alongside stored Camera config.
type CameraRuntime struct {
	Online      bool                    `json:"online"`
	Stream      protocol.StreamStatus   `json:"stream_status"`
	StreamError string                  `json:"stream_error,omitempty"`
	Recording   bool                    `json:"recording"`
	ViewerCount int                     `json:"viewer_count"`
	Hello       *protocol.HelloPayload  `json:"hello,omitempty"`
	Telemetry   *protocol.PiTelemetry   `json:"telemetry,omitempty"`
	Printer     *protocol.PrinterState  `json:"printer,omitempty"`
	UpdatedAt   *time.Time              `json:"updated_at,omitempty"`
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

type cameraState struct {
	edge         *edgeSession
	status       protocol.StreamStatus
	statusDetail string
	recording    bool
	hello        *protocol.HelloPayload
	telemetry    *protocol.PiTelemetry
	printer      *protocol.PrinterState
	updatedAt    time.Time
	viewers      map[string]time.Time
	idleTimer    *time.Timer
	offlineTimer *time.Timer
	wasOnline    bool
}

// Hooks lets higher layers (media/timelapse manager, alert engine) subscribe to hub domain events.
type Hooks struct {
	OnPrintEvent   func(PrintEvent)
	OnTelemetry    func(cam store.Camera, t protocol.PiTelemetry)
	OnOnlineChange func(cam store.Camera, online bool)
}

// Hub coordinates connected Pi edge agents, on-demand viewer ref-counting, and browser event fan-out.
type Hub struct {
	mu            sync.RWMutex
	cameras       map[string]*cameraState
	browsers      map[string]chan protocol.BrowserEvent
	tokens        *auth.TokenManager
	srtPublicAddr string
	srtPassphrase string
	idleGrace     time.Duration
	offlineGrace  time.Duration
	logger        *slog.Logger
	hooks         Hooks
}

// New constructs a Hub for edge/browser coordination.
func New(tokens *auth.TokenManager, srtPublicAddr, srtPassphrase string, idleGrace, offlineGrace time.Duration, logger *slog.Logger) *Hub {
	if idleGrace <= 0 {
		idleGrace = 60 * time.Second
	}
	if offlineGrace <= 0 {
		offlineGrace = 60 * time.Second
	}
	return &Hub{
		cameras:       make(map[string]*cameraState),
		browsers:      make(map[string]chan protocol.BrowserEvent),
		tokens:        tokens,
		srtPublicAddr: srtPublicAddr,
		srtPassphrase: srtPassphrase,
		idleGrace:     idleGrace,
		offlineGrace:  offlineGrace,
		logger:        logger,
	}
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

// RegisterEdge attaches a newly authenticated Pi edge session and starts streaming if viewers or 24/7 mode demand it.
func (h *Hub) RegisterEdge(cam store.Camera, sender EdgeSender) string {
	sessID := uuid.NewString()
	var oldSender EdgeSender
	var shouldStart bool
	var notifyOnline bool

	h.mu.Lock()
	cs := h.stateLocked(cam.ID)
	if cs.edge != nil {
		oldSender = cs.edge.sender
	}
	if cs.offlineTimer != nil {
		cs.offlineTimer.Stop()
		cs.offlineTimer = nil
	}
	cs.edge = &edgeSession{id: sessID, camera: cam, sender: sender}
	cs.status = protocol.StreamStatusIdle
	cs.statusDetail = ""
	cs.updatedAt = time.Now().UTC()
	if !cs.wasOnline {
		cs.wasOnline = true
		notifyOnline = true
	}
	shouldStart = cam.Mode == protocol.StreamModeAlwaysOn || len(cs.viewers) > 0
	hooks := h.hooks
	h.mu.Unlock()

	if oldSender != nil {
		_ = oldSender.Close()
	}

	h.broadcastStatus(cam.ID)
	if notifyOnline && hooks.OnOnlineChange != nil {
		go hooks.OnOnlineChange(cam, true)
	}
	if shouldStart {
		_ = h.StartStream(cam)
	}
	return sessID
}

// UnregisterEdge detaches an edge session if it is still the active session for cam.ID.
func (h *Hub) UnregisterEdge(cam store.Camera, sessID string) {
	h.mu.Lock()
	cs, ok := h.cameras[cam.ID]
	if !ok || cs.edge == nil || cs.edge.id != sessID {
		h.mu.Unlock()
		return
	}
	cs.edge = nil
	cs.status = protocol.StreamStatusIdle
	cs.recording = false
	cs.updatedAt = time.Now().UTC()
	if cs.idleTimer != nil {
		cs.idleTimer.Stop()
		cs.idleTimer = nil
	}
	offlineGrace := h.offlineGrace
	hooks := h.hooks
	cs.offlineTimer = time.AfterFunc(offlineGrace, func() {
		h.mu.Lock()
		st, exists := h.cameras[cam.ID]
		if !exists || st.edge != nil {
			h.mu.Unlock()
			return
		}
		st.wasOnline = false
		h.mu.Unlock()
		if hooks.OnOnlineChange != nil {
			hooks.OnOnlineChange(cam, false)
		}
	})
	h.mu.Unlock()

	h.broadcastStatus(cam.ID)
}

// HandleEdgeEnvelope processes an incoming message from a Pi edge agent.
func (h *Hub) HandleEdgeEnvelope(cam store.Camera, env protocol.Envelope) {
	now := time.Now().UTC()
	switch env.Type {
	case protocol.TypeHello:
		var hello protocol.HelloPayload
		if err := env.DecodePayload(&hello); err == nil {
			h.mu.Lock()
			cs := h.stateLocked(cam.ID)
			cs.hello = &hello
			cs.updatedAt = now
			h.mu.Unlock()
			h.broadcastStatus(cam.ID)
		}

	case protocol.TypeStreamState:
		var st protocol.StreamStateEvent
		if err := env.DecodePayload(&st); err == nil {
			h.mu.Lock()
			cs := h.stateLocked(cam.ID)
			cs.status = st.Status
			cs.statusDetail = st.Detail
			cs.updatedAt = now
			h.mu.Unlock()
			h.broadcastStatus(cam.ID)
		}

	case protocol.TypeTelemetry:
		var tel protocol.PiTelemetry
		if err := env.DecodePayload(&tel); err == nil {
			h.mu.Lock()
			cs := h.stateLocked(cam.ID)
			cs.telemetry = &tel
			cs.updatedAt = now
			hooks := h.hooks
			h.mu.Unlock()

			h.Broadcast(protocol.BrowserEvent{
				Type:      "telemetry",
				CameraID:  cam.ID,
				Timestamp: now,
				Payload:   tel,
			})
			if hooks.OnTelemetry != nil {
				go hooks.OnTelemetry(cam, tel)
			}
		}

	case protocol.TypePrinterState:
		var ps protocol.PrinterState
		if err := env.DecodePayload(&ps); err == nil {
			var events []PrintEvent
			h.mu.Lock()
			cs := h.stateLocked(cam.ID)
			var prev protocol.PrinterState
			hasPrev := cs.printer != nil
			if hasPrev {
				prev = *cs.printer
			}
			psCopy := ps
			cs.printer = &psCopy
			cs.updatedAt = now
			hooks := h.hooks
			h.mu.Unlock()

			if hasPrev {
				events = detectPrintEvents(cam, prev, ps)
			} else if ps.GCodeState == "RUNNING" {
				events = append(events, PrintEvent{Kind: PrintStarted, Camera: cam, State: ps})
			}

			h.Broadcast(protocol.BrowserEvent{
				Type:      "printer_state",
				CameraID:  cam.ID,
				Timestamp: now,
				Payload:   ps,
			})
			if hooks.OnPrintEvent != nil {
				for _, ev := range events {
					go hooks.OnPrintEvent(ev)
				}
			}
		}
	}
}

func detectPrintEvents(cam store.Camera, prev, curr protocol.PrinterState) []PrintEvent {
	var out []PrintEvent
	if prev.GCodeState != "RUNNING" && curr.GCodeState == "RUNNING" {
		out = append(out, PrintEvent{Kind: PrintStarted, Camera: cam, State: curr, Prev: prev})
	}
	if curr.GCodeState == "RUNNING" && curr.LayerNum > prev.LayerNum && curr.LayerNum > 0 {
		out = append(out, PrintEvent{Kind: LayerAdvanced, Camera: cam, State: curr, Prev: prev})
	}
	if prev.GCodeState == "RUNNING" && curr.GCodeState == "FINISH" {
		out = append(out, PrintEvent{Kind: PrintFinished, Camera: cam, State: curr, Prev: prev})
	}
	if prev.GCodeState == "RUNNING" && curr.GCodeState == "FAILED" {
		out = append(out, PrintEvent{Kind: PrintFailed, Camera: cam, State: curr, Prev: prev})
	}
	return out
}

// AcquireViewer registers/renews a viewer lease and wakes the Pi stream if needed.
func (h *Hub) AcquireViewer(cam store.Camera, viewerID string, leaseTTL time.Duration) (playbackToken string, online bool, err error) {
	if leaseTTL <= 0 {
		leaseTTL = 45 * time.Second
	}
	var needStart bool

	h.mu.Lock()
	cs := h.stateLocked(cam.ID)
	cs.viewers[viewerID] = time.Now().Add(leaseTTL)
	if cs.idleTimer != nil {
		cs.idleTimer.Stop()
		cs.idleTimer = nil
	}
	online = cs.edge != nil
	if online && (cs.status == protocol.StreamStatusIdle || cs.status == protocol.StreamStatusError) {
		needStart = true
	}
	h.mu.Unlock()

	playbackToken = h.tokens.MintPlaybackToken(cam.ID, cam.StreamPath(), 15*time.Minute)
	if needStart {
		err = h.StartStream(cam)
	}
	h.broadcastStatus(cam.ID)
	return playbackToken, online, err
}

// ReleaseViewer removes a viewer lease and schedules idle stop_stream when refcount hits zero.
func (h *Hub) ReleaseViewer(cam store.Camera, viewerID string) {
	h.mu.Lock()
	cs, ok := h.cameras[cam.ID]
	if !ok {
		h.mu.Unlock()
		return
	}
	delete(cs.viewers, viewerID)
	if cs.edge != nil {
		cs.edge.camera = cam
	}
	h.scheduleIdleStopLocked(cam, cs)
	h.mu.Unlock()

	h.broadcastStatus(cam.ID)
}

// SweepExpiredViewers removes stale viewer leases whose browsers closed without DELETE /watch.
func (h *Hub) SweepExpiredViewers() {
	now := time.Now()
	var changed []string

	h.mu.Lock()
	for camID, cs := range h.cameras {
		removed := false
		for vid, exp := range cs.viewers {
			if now.After(exp) {
				delete(cs.viewers, vid)
				removed = true
			}
		}
		if removed {
			changed = append(changed, camID)
			if cs.edge != nil {
				h.scheduleIdleStopLocked(cs.edge.camera, cs)
			}
		}
	}
	h.mu.Unlock()

	for _, id := range changed {
		h.broadcastStatus(id)
	}
}

func (h *Hub) scheduleIdleStopLocked(cam store.Camera, cs *cameraState) {
	if len(cs.viewers) > 0 || cam.Mode == protocol.StreamModeAlwaysOn || cs.edge == nil {
		return
	}
	if cs.idleTimer != nil {
		cs.idleTimer.Stop()
	}
	grace := h.idleGrace
	cs.idleTimer = time.AfterFunc(grace, func() {
		h.mu.Lock()
		st, exists := h.cameras[cam.ID]
		if !exists || len(st.viewers) > 0 || st.edge == nil || st.edge.camera.Mode == protocol.StreamModeAlwaysOn {
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		_ = h.StopStream(cam.ID)
	})
}

// SyncCameraConfig updates cached camera settings and pushes controls / mode changes to the Pi.
func (h *Hub) SyncCameraConfig(cam store.Camera) error {
	var needStart, needScheduleStop, online bool

	h.mu.Lock()
	cs := h.stateLocked(cam.ID)
	if cs.edge != nil {
		cs.edge.camera = cam
		online = true
		if cam.Mode == protocol.StreamModeAlwaysOn && (cs.status == protocol.StreamStatusIdle || cs.status == protocol.StreamStatusError) {
			needStart = true
		} else if cam.Mode == protocol.StreamModeOnDemand && len(cs.viewers) == 0 {
			needScheduleStop = true
		}
	}
	if needScheduleStop {
		h.scheduleIdleStopLocked(cam, cs)
	}
	h.mu.Unlock()

	if !online {
		return nil
	}
	if err := h.SendCommand(cam.ID, protocol.TypeUpdateControls, protocol.UpdateControlsCommand{
		Profile:  cam.Profile,
		Controls: cam.Controls,
	}); err != nil {
		return err
	}
	if needStart {
		return h.StartStream(cam)
	}
	return nil
}

// StartStream mints a short-lived SRT publish token and sends start_stream to the connected Pi.
func (h *Hub) StartStream(cam store.Camera) error {
	pubToken := h.tokens.MintPublishToken(cam.ID, cam.StreamPath(), 5*time.Minute)
	cmd := protocol.StartStreamCommand{
		Profile:       cam.Profile,
		Controls:      cam.Controls,
		SRTAddress:    h.srtPublicAddr,
		StreamPath:    cam.StreamPath(),
		PublishUser:   "edge",
		PublishToken:  pubToken,
		SRTPassphrase: h.srtPassphrase,
	}
	h.mu.Lock()
	cs := h.stateLocked(cam.ID)
	cs.status = protocol.StreamStatusStarting
	h.mu.Unlock()
	h.broadcastStatus(cam.ID)

	return h.SendCommand(cam.ID, protocol.TypeStartStream, cmd)
}

// StopStream tells a connected Pi to halt capture cleanly.
func (h *Hub) StopStream(camID string) error {
	return h.SendCommand(camID, protocol.TypeStopStream, nil)
}

// SetRecording updates the in-memory recording indicator and notifies browsers.
func (h *Hub) SetRecording(camID string, active bool) {
	h.mu.Lock()
	cs := h.stateLocked(camID)
	cs.recording = active
	h.mu.Unlock()
	h.broadcastStatus(camID)
}

// SendCommand sends a typed command envelope to a connected Pi agent.
func (h *Hub) SendCommand(camID string, msgType protocol.MessageType, payload any) error {
	h.mu.RLock()
	cs, ok := h.cameras[camID]
	var sender EdgeSender
	if ok && cs.edge != nil {
		sender = cs.edge.sender
	}
	h.mu.RUnlock()

	if sender == nil {
		return errors.New("camera edge agent is offline")
	}
	env, err := protocol.NewEnvelope(msgType, uuid.NewString(), payload)
	if err != nil {
		return err
	}
	return sender.Send(env)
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
	rt := CameraRuntime{
		Online:      cs.edge != nil,
		Stream:      cs.status,
		StreamError: cs.statusDetail,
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

// SubscribeBrowser registers a WebUI realtime event listener.
func (h *Hub) SubscribeBrowser() (<-chan protocol.BrowserEvent, func()) {
	id := uuid.NewString()
	ch := make(chan protocol.BrowserEvent, 32)
	h.mu.Lock()
	h.browsers[id] = ch
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if existing, ok := h.browsers[id]; ok {
			delete(h.browsers, id)
			close(existing)
		}
		h.mu.Unlock()
	}
}

// Broadcast pushes a BrowserEvent to all connected WebUI subscribers without blocking.
func (h *Hub) Broadcast(ev protocol.BrowserEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, ch := range h.browsers {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (h *Hub) broadcastStatus(camID string) {
	rt := h.Runtime(camID)
	h.Broadcast(protocol.BrowserEvent{
		Type:      "camera_status",
		CameraID:  camID,
		Timestamp: time.Now().UTC(),
		Payload:   rt,
	})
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
			h.tokens.Prune()
		}
	}
}
