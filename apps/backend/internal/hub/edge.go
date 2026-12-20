package hub

import (
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

func (h *Hub) enqueueHookLocked(cs *cameraState, fn func()) {
	if h.closed || cs.hookClosed || fn == nil {
		return
	}
	if cs.hookCh == nil {
		cs.hookCh = make(chan func(), hookQueueCap)
		ch := cs.hookCh
		h.hookWG.Add(1)
		go func() {
			defer h.hookWG.Done()
			for task := range ch {
				task()
			}
		}()
	}
	select {
	case cs.hookCh <- fn:
	default:
		h.logger.Warn("hub per-camera hook queue full, dropping callback")
	}
}

// RegisterEdge attaches a newly authenticated Pi edge session and starts streaming if viewers,
// recording, or 24/7 mode demand it.
func (h *Hub) RegisterEdge(cam store.Camera, sender EdgeSender) string {
	sessID := uuid.NewString()
	var oldSender EdgeSender
	var attempt *startAttempt

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		if sender != nil {
			_ = sender.Close()
		}
		return ""
	}
	cs := h.stateLocked(cam.ID)
	if cs.edge != nil {
		oldSender = cs.edge.sender
	}
	cancelTimer(&cs.offlineTimer, &cs.offlineGen)
	cancelTimer(&cs.retryTimer, &cs.retryGen)
	cs.retryAttempt = 0
	cs.edge = &edgeSession{id: sessID, camera: cam, sender: sender}
	cs.ctrlGen++
	cs.status = protocol.StreamStatusIdle
	cs.statusDetail = ""
	cs.startRequestID = ""
	cs.awaitingStartAck = false
	cs.updatedAt = time.Now().UTC()
	hooks := h.hooks
	if !cs.wasOnline {
		cs.wasOnline = true
		if hooks.OnOnlineChange != nil {
			cb := hooks.OnOnlineChange
			camCopy := cam
			h.enqueueHookLocked(cs, func() { cb(camCopy, true) })
		}
	}
	if h.isStreamDemandedLocked(cs) {
		attempt = h.prepareStartLocked(cs, &cam, false, true)
	}
	h.mu.Unlock()

	if oldSender != nil {
		_ = oldSender.Close()
	}

	if attempt != nil {
		_ = h.executeStart(attempt)
	} else {
		h.broadcastStatus(cam.ID)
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
	liveCam := cs.edge.camera
	h.detachEdgeLocked(liveCam, cs)
	h.mu.Unlock()

	h.broadcastStatus(cam.ID)
}

func (h *Hub) detachEdgeLocked(liveCam store.Camera, cs *cameraState) {
	cs.edge = nil
	cs.ctrlGen++
	cs.status = protocol.StreamStatusIdle
	cs.statusDetail = ""
	cs.startRequestID = ""
	cs.awaitingStartAck = false
	if cs.lastKnownPrinter != nil {
		cs.disconnectedSinceLastKnown = true
	}
	cs.updatedAt = time.Now().UTC()
	cancelTimer(&cs.idleTimer, &cs.idleGen)
	cancelTimer(&cs.retryTimer, &cs.retryGen)
	cs.retryAttempt = 0
	cancelTimer(&cs.offlineTimer, &cs.offlineGen)

	if h.closed {
		return
	}
	gen := cs.offlineGen
	camID := liveCam.ID
	offlineGrace := h.offlineGrace
	cs.offlineTimer = time.AfterFunc(offlineGrace, func() {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return
		}
		st, exists := h.cameras[camID]
		if !exists || st != cs || st.offlineGen != gen {
			h.mu.Unlock()
			return
		}
		st.offlineTimer = nil
		if st.edge != nil || !st.wasOnline {
			h.mu.Unlock()
			return
		}
		st.wasOnline = false
		hooks := h.hooks
		if hooks.OnOnlineChange != nil {
			cb := hooks.OnOnlineChange
			h.enqueueHookLocked(st, func() { cb(liveCam, false) })
		}
		h.mu.Unlock()
	})
}

// DisconnectEdge forcibly disconnects the active edge session (e.g. after camera token rotation).
func (h *Hub) DisconnectEdge(camID string) {
	h.mu.Lock()
	cs, ok := h.cameras[camID]
	if !ok || cs.edge == nil {
		h.mu.Unlock()
		return
	}
	sender := cs.edge.sender
	liveCam := cs.edge.camera
	h.detachEdgeLocked(liveCam, cs)
	h.mu.Unlock()

	if sender != nil {
		_ = sender.Close()
	}
	h.broadcastStatus(camID)
}

// RemoveCamera stops all timers, deletes runtime state, and closes any active edge connection
// outside the lock so no ghost offline alerts fire after camera deletion.
func (h *Hub) RemoveCamera(camID string) {
	var sender EdgeSender

	h.mu.Lock()
	cs, ok := h.cameras[camID]
	if !ok {
		h.mu.Unlock()
		return
	}
	cancelTimer(&cs.idleTimer, &cs.idleGen)
	cancelTimer(&cs.offlineTimer, &cs.offlineGen)
	cancelTimer(&cs.retryTimer, &cs.retryGen)
	if cs.edge != nil {
		sender = cs.edge.sender
		cs.edge = nil
	}
	if cs.hookCh != nil && !cs.hookClosed {
		cs.hookClosed = true
		close(cs.hookCh)
	}
	delete(h.cameras, camID)
	h.mu.Unlock()

	if sender != nil {
		_ = sender.Close()
	}
}

// HandleEdgeEnvelope processes an incoming message fenced to the currently active edge session.
func (h *Hub) HandleEdgeEnvelope(camID, sessID string, env protocol.Envelope) {
	now := time.Now().UTC()

	h.mu.RLock()
	cs, ok := h.cameras[camID]
	if !ok || cs.edge == nil || cs.edge.id != sessID {
		h.mu.RUnlock()
		return
	}
	cam := cs.edge.camera
	h.mu.RUnlock()

	switch env.Type {
	case protocol.TypeHello:
		var hello protocol.HelloPayload
		if err := env.DecodePayload(&hello); err != nil {
			return
		}
		h.mu.Lock()
		cs, ok := h.cameras[camID]
		if !ok || cs.edge == nil || cs.edge.id != sessID {
			h.mu.Unlock()
			return
		}
		cs.hello = &hello
		cs.updatedAt = now
		h.mu.Unlock()
		h.broadcastStatus(camID)

	case protocol.TypeStreamState:
		var st protocol.StreamStateEvent
		if err := env.DecodePayload(&st); err != nil {
			h.logger.Warn("edge reported malformed stream_state payload", "camera", cam.Slug, "error", err)
			return
		}
		if err := st.Validate(); err != nil {
			h.logger.Warn("edge reported invalid stream_state payload", "camera", cam.Slug, "error", err)
			return
		}
		var refreshAttempt *startAttempt
		h.mu.Lock()
		cs, ok := h.cameras[camID]
		if !ok || cs.edge == nil || cs.edge.id != sessID {
			h.mu.Unlock()
			return
		}
		if st.Status == protocol.StreamStatusIdle &&
			st.Detail == "" &&
			cs.status == protocol.StreamStatusStarting &&
			cs.awaitingStartAck &&
			h.isStreamDemandedLocked(cs) {
			h.mu.Unlock()
			return
		}
		cs.status = st.Status
		if st.Status == protocol.StreamStatusError {
			cs.statusDetail = st.Detail
		} else {
			cs.statusDetail = ""
		}
		cs.updatedAt = now
		switch st.Status {
		case protocol.StreamStatusStarting:
			cs.awaitingStartAck = false
		case protocol.StreamStatusLive:
			cs.awaitingStartAck = false
			cs.startRequestID = ""
			cancelTimer(&cs.retryTimer, &cs.retryGen)
			cs.retryAttempt = 0
			if !h.isStreamDemandedLocked(cs) && cs.idleTimer == nil {
				h.scheduleIdleStopLocked(cs.edge.camera, cs)
			}
		case protocol.StreamStatusIdle:
			cs.awaitingStartAck = false
			cs.startRequestID = ""
			if st.Detail == "token_refresh" && h.isStreamDemandedLocked(cs) {
				refreshAttempt = h.prepareStartLocked(cs, nil, true, true)
			}
		case protocol.StreamStatusStopping:
			cs.awaitingStartAck = false
		case protocol.StreamStatusError:
			cs.awaitingStartAck = false
			cs.startRequestID = ""
			if h.isStreamDemandedLocked(cs) {
				h.scheduleRetryLocked(cs)
			}
		}
		h.mu.Unlock()
		if refreshAttempt != nil {
			_ = h.executeStart(refreshAttempt)
			return
		}
		h.broadcastStatus(camID)

	case protocol.TypeTelemetry:
		var tel protocol.PiTelemetry
		if err := env.DecodePayload(&tel); err != nil {
			return
		}
		h.mu.Lock()
		cs, ok := h.cameras[camID]
		if !ok || cs.edge == nil || cs.edge.id != sessID {
			h.mu.Unlock()
			return
		}
		liveCam := cs.edge.camera
		telCopy := tel
		cs.telemetry = &telCopy
		cs.updatedAt = now
		if h.hooks.OnTelemetry != nil {
			cb := h.hooks.OnTelemetry
			h.enqueueHookLocked(cs, func() { cb(liveCam, telCopy) })
		}
		h.mu.Unlock()

		h.Broadcast(protocol.BrowserEvent{
			Type:      protocol.BrowserEventTelemetry,
			CameraID:  camID,
			Timestamp: now,
			Payload:   tel,
		})

	case protocol.TypePrinterState:
		var ps protocol.PrinterState
		if err := env.DecodePayload(&ps); err != nil {
			return
		}
		h.mu.Lock()
		cs, ok := h.cameras[camID]
		if !ok || cs.edge == nil || cs.edge.id != sessID {
			h.mu.Unlock()
			return
		}
		liveCam := cs.edge.camera
		psCopy := ps
		cs.printer = &psCopy
		cs.updatedAt = now

		var events []PrintEvent
		if !ps.Connected {
			cs.disconnectedSinceLastKnown = true
		} else if strings.TrimSpace(ps.GCodeState) != "" {
			if cs.lastKnownPrinter != nil {
				prev := *cs.lastKnownPrinter
				if cs.disconnectedSinceLastKnown {
					prev.Connected = false
				}
				events = detectPrintEvents(liveCam, prev, ps)
				if cs.disconnectedSinceLastKnown &&
					(prev.GCodeState == "RUNNING" || prev.GCodeState == "PAUSE") &&
					ps.GCodeState == "RUNNING" &&
					ps.SubtaskName != "" &&
					prev.SubtaskName != "" &&
					ps.SubtaskName != prev.SubtaskName &&
					ps.LayerNum <= 1 {
					events = append([]PrintEvent{{Kind: PrintStarted, Camera: liveCam, State: ps, Prev: prev}}, events...)
				}
			} else if ps.GCodeState == "RUNNING" {
				if !cs.disconnectedSinceLastKnown || ps.LayerNum <= 1 {
					events = append(events, PrintEvent{Kind: PrintStarted, Camera: liveCam, State: ps})
				}
			}
			lastCopy := ps
			cs.lastKnownPrinter = &lastCopy
			cs.disconnectedSinceLastKnown = false
		}

		if h.hooks.OnPrintEvent != nil {
			cb := h.hooks.OnPrintEvent
			for _, ev := range events {
				evCopy := ev
				h.enqueueHookLocked(cs, func() { cb(evCopy) })
			}
		}
		h.mu.Unlock()

		h.Broadcast(protocol.BrowserEvent{
			Type:      protocol.BrowserEventPrinterState,
			CameraID:  camID,
			Timestamp: now,
			Payload:   ps,
		})

	case protocol.TypeFrameResult:
		var res protocol.FrameResultPayload
		if err := env.DecodePayload(&res); err != nil {
			h.logger.Warn("edge reported malformed frame_result payload", "camera", cam.Slug, "request_id", env.RequestID, "error", err)
			return
		}
		if err := res.Validate(); err != nil {
			h.logger.Warn("edge reported invalid frame_result payload", "camera", cam.Slug, "request_id", env.RequestID, "error", err)
			return
		}
		h.mu.RLock()
		cs, ok := h.cameras[camID]
		if !ok || cs.edge == nil || cs.edge.id != sessID {
			h.mu.RUnlock()
			return
		}
		liveCam := cs.edge.camera
		onFrameResult := h.hooks.OnFrameResult
		h.mu.RUnlock()

		if onFrameResult != nil {
			onFrameResult(liveCam, env.RequestID, res)
		}

	case protocol.TypeError:
		var ep protocol.ErrorPayload
		if err := env.DecodePayload(&ep); err != nil {
			h.logger.Warn("edge reported malformed error payload", "camera", cam.Slug, "request_id", env.RequestID)
			return
		}
		h.logger.Warn("edge agent reported error",
			"camera", cam.Slug,
			"code", ep.Code,
			"message", ep.Message,
			"request_id", env.RequestID,
		)
		if env.RequestID != "" {
			transitioned := false
			h.mu.Lock()
			if cs, ok := h.cameras[camID]; ok &&
				cs.edge != nil &&
				cs.edge.id == sessID &&
				cs.status == protocol.StreamStatusStarting &&
				env.RequestID == cs.startRequestID {
				cs.status = protocol.StreamStatusError
				cs.statusDetail = ep.Message
				cs.awaitingStartAck = false
				cs.startRequestID = ""
				cs.updatedAt = now
				if h.isStreamDemandedLocked(cs) {
					h.scheduleRetryLocked(cs)
				}
				transitioned = true
			}
			h.mu.Unlock()
			if transitioned {
				h.broadcastStatus(camID)
			}
		}
	}
}

func detectPrintEvents(cam store.Camera, prev, curr protocol.PrinterState) []PrintEvent {
	var out []PrintEvent
	if prev.GCodeState != "RUNNING" && prev.GCodeState != "PAUSE" && curr.GCodeState == "RUNNING" {
		reconnectResume := !prev.Connected && ((prev.SubtaskName != "" && curr.SubtaskName == prev.SubtaskName) || curr.LayerNum > 1)
		if !reconnectResume {
			out = append(out, PrintEvent{Kind: PrintStarted, Camera: cam, State: curr, Prev: prev})
		}
	}
	if curr.GCodeState == "RUNNING" && curr.LayerNum > prev.LayerNum && curr.LayerNum > 0 {
		out = append(out, PrintEvent{Kind: LayerAdvanced, Camera: cam, State: curr, Prev: prev})
	}
	if (prev.GCodeState == "RUNNING" || prev.GCodeState == "PAUSE") && curr.GCodeState == "FINISH" {
		out = append(out, PrintEvent{Kind: PrintFinished, Camera: cam, State: curr, Prev: prev})
	}
	if (prev.GCodeState == "RUNNING" || prev.GCodeState == "PAUSE" || prev.GCodeState == "PREPARE") && curr.GCodeState == "FAILED" {
		out = append(out, PrintEvent{Kind: PrintFailed, Camera: cam, State: curr, Prev: prev})
	}
	return out
}
