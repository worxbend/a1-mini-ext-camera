package hub

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

type startAttempt struct {
	cam        store.Camera
	cs         *cameraState
	sessID     string
	sender     EdgeSender
	prevStatus protocol.StreamStatus
	ctrlGen    uint64
	requestID  string
}

func (h *Hub) isStreamDemandedLocked(cs *cameraState) bool {
	if cs.edge == nil {
		return false
	}
	return cs.edge.camera.Mode == protocol.StreamModeAlwaysOn || len(cs.viewers) > 0 || cs.recording
}

func (h *Hub) retryDelayLocked(attempt int) time.Duration {
	delay := h.retryBase
	if delay <= 0 {
		delay = defaultRetryBase
	}
	maxDelay := h.retryMax
	if maxDelay < delay {
		maxDelay = delay
	}
	for i := 0; i < attempt; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

// prepareStartLocked atomically validates preconditions and claims StreamStatusStarting under h.mu.Lock().
// When force is false, it requires active demand and refuses to duplicate an already-Live or Starting stream.
// When resetRetry is true, cs.retryAttempt is reset to 0.
func (h *Hub) prepareStartLocked(cs *cameraState, overrideCam *store.Camera, force bool, resetRetry bool) *startAttempt {
	if h.closed || cs == nil || cs.edge == nil {
		return nil
	}
	if overrideCam != nil {
		cs.edge.camera = *overrideCam
	}
	if !force {
		if !h.isStreamDemandedLocked(cs) {
			return nil
		}
		if cs.status == protocol.StreamStatusLive || cs.status == protocol.StreamStatusStarting {
			return nil
		}
	}
	cancelTimer(&cs.retryTimer, &cs.retryGen)
	if resetRetry {
		cs.retryAttempt = 0
	}
	cs.ctrlGen++
	reqID := uuid.NewString()
	attempt := &startAttempt{
		cam:        cs.edge.camera,
		cs:         cs,
		sessID:     cs.edge.id,
		sender:     cs.edge.sender,
		prevStatus: cs.status,
		ctrlGen:    cs.ctrlGen,
		requestID:  reqID,
	}
	cs.status = protocol.StreamStatusStarting
	cs.statusDetail = ""
	cs.startRequestID = reqID
	cs.awaitingStartAck = true
	cs.updatedAt = time.Now().UTC()
	return attempt
}

// executeStart mints a short-lived SRT publish token, sends start_stream to the captured session sender
// serialized by cs.cmdMu, and fences any error rollback to the captured session ID, sender, and generation.
func (h *Hub) executeStart(attempt *startAttempt) error {
	if attempt == nil {
		return nil
	}
	cam := attempt.cam

	attempt.cs.cmdMu.Lock()
	h.mu.RLock()
	stillCurrent := !h.closed &&
		h.cameras[cam.ID] == attempt.cs &&
		attempt.cs.edge != nil &&
		attempt.cs.edge.id == attempt.sessID &&
		attempt.cs.edge.sender == attempt.sender &&
		attempt.cs.ctrlGen == attempt.ctrlGen
	h.mu.RUnlock()
	if !stillCurrent {
		attempt.cs.cmdMu.Unlock()
		return nil
	}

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
	h.broadcastStatus(cam.ID)

	err := sendCommandToSender(attempt.sender, protocol.TypeStartStream, attempt.requestID, cmd)
	attempt.cs.cmdMu.Unlock()

	if err != nil {
		rolledBack := false
		h.mu.Lock()
		if st, exists := h.cameras[cam.ID]; exists &&
			st == attempt.cs &&
			!h.closed &&
			st.edge != nil &&
			st.edge.id == attempt.sessID &&
			st.edge.sender == attempt.sender &&
			st.ctrlGen == attempt.ctrlGen &&
			st.status == protocol.StreamStatusStarting {
			if attempt.prevStatus == protocol.StreamStatusIdle && !h.isStreamDemandedLocked(st) {
				st.status = protocol.StreamStatusIdle
				st.statusDetail = ""
			} else {
				st.status = protocol.StreamStatusError
				st.statusDetail = err.Error()
			}
			st.awaitingStartAck = false
			st.startRequestID = ""
			if h.isStreamDemandedLocked(st) {
				h.scheduleRetryLocked(st)
			}
			st.updatedAt = time.Now().UTC()
			rolledBack = true
		}
		h.mu.Unlock()
		if rolledBack {
			h.broadcastStatus(cam.ID)
		}
		return err
	}
	return nil
}

func (h *Hub) scheduleRetryLocked(cs *cameraState) {
	if h.closed || cs.edge == nil || !h.isStreamDemandedLocked(cs) {
		return
	}
	delay := h.retryDelayLocked(cs.retryAttempt)
	cs.retryAttempt++
	camID := cs.edge.camera.ID
	sessID := cs.edge.id

	cancelTimer(&cs.retryTimer, &cs.retryGen)
	gen := cs.retryGen
	cs.retryTimer = time.AfterFunc(delay, func() {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return
		}
		st, ok := h.cameras[camID]
		if !ok || st != cs || st.retryGen != gen {
			h.mu.Unlock()
			return
		}
		st.retryTimer = nil
		if st.edge == nil || st.edge.id != sessID {
			h.mu.Unlock()
			return
		}
		attempt := h.prepareStartLocked(st, nil, false, false)
		h.mu.Unlock()

		if attempt != nil {
			_ = h.executeStart(attempt)
		}
	})
}

// SyncCameraConfig updates cached camera settings and pushes controls / mode changes to the Pi.
func (h *Hub) SyncCameraConfig(cam store.Camera) error {
	var (
		attempt    *startAttempt
		sendUpdate bool
		cs         *cameraState
		sessID     string
		sender     EdgeSender
		ctrlGen    uint64
	)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	st, ok := h.cameras[cam.ID]
	if !ok || st.edge == nil {
		h.mu.Unlock()
		return nil
	}
	cs = st
	prevCam := cs.edge.camera
	cs.edge.camera = cam

	profileOrControlsChanged := prevCam.Profile != cam.Profile || prevCam.Controls != cam.Controls
	needStart := false

	if cam.Mode == protocol.StreamModeAlwaysOn {
		cancelTimer(&cs.idleTimer, &cs.idleGen)
		if cs.status == protocol.StreamStatusIdle || cs.status == protocol.StreamStatusError || cs.status == protocol.StreamStatusStopping {
			needStart = true
		}
	} else if !h.isStreamDemandedLocked(cs) {
		cancelTimer(&cs.retryTimer, &cs.retryGen)
		cs.retryAttempt = 0
		h.scheduleIdleStopLocked(cam, cs)
	}

	switch {
	case needStart || (profileOrControlsChanged && h.isStreamDemandedLocked(cs)):
		cancelTimer(&cs.idleTimer, &cs.idleGen)
		attempt = h.prepareStartLocked(cs, &cam, true, true)
	case profileOrControlsChanged:
		cs.ctrlGen++
		ctrlGen = cs.ctrlGen
		sessID = cs.edge.id
		sender = cs.edge.sender
		sendUpdate = true
	}
	h.mu.Unlock()

	if attempt != nil {
		return h.executeStart(attempt)
	}
	if sendUpdate {
		cs.cmdMu.Lock()
		defer cs.cmdMu.Unlock()

		h.mu.RLock()
		stillCurrent := !h.closed &&
			h.cameras[cam.ID] == cs &&
			cs.edge != nil &&
			cs.edge.id == sessID &&
			cs.edge.sender == sender &&
			cs.ctrlGen == ctrlGen
		h.mu.RUnlock()
		if !stillCurrent {
			return nil
		}
		return sendCommandToSender(sender, protocol.TypeUpdateControls, "", protocol.UpdateControlsCommand{
			Profile:  cam.Profile,
			Controls: cam.Controls,
		})
	}
	return nil
}

// StartStream verifies online status, mints a short-lived SRT publish token, and sends start_stream to the Pi.
func (h *Hub) StartStream(cam store.Camera) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("camera edge agent is offline")
	}
	cs, ok := h.cameras[cam.ID]
	if !ok || cs.edge == nil {
		h.mu.Unlock()
		return errors.New("camera edge agent is offline")
	}
	attempt := h.prepareStartLocked(cs, &cam, true, true)
	if attempt != nil && !h.isStreamDemandedLocked(cs) && cs.idleTimer == nil {
		h.scheduleIdleStopLocked(cs.edge.camera, cs)
	}
	h.mu.Unlock()

	if attempt == nil {
		return errors.New("camera edge agent is offline")
	}
	return h.executeStart(attempt)
}

// StopStream tells a connected Pi to halt capture cleanly and cancels pending recovery retries.
func (h *Hub) StopStream(camID string) error {
	var (
		cs            *cameraState
		sessID        string
		sender        EdgeSender
		ctrlGen       uint64
		statusChanged bool
	)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return errors.New("camera edge agent is offline")
	}
	if st, ok := h.cameras[camID]; ok {
		cancelTimer(&st.retryTimer, &st.retryGen)
		st.retryAttempt = 0
		if st.edge != nil {
			cs = st
			sessID = st.edge.id
			sender = st.edge.sender
			st.ctrlGen++
			ctrlGen = st.ctrlGen
			st.awaitingStartAck = false
			st.startRequestID = ""
			if st.status != protocol.StreamStatusIdle && st.status != protocol.StreamStatusStopping {
				st.status = protocol.StreamStatusStopping
				st.statusDetail = ""
				st.updatedAt = time.Now().UTC()
				statusChanged = true
			}
		}
	}
	h.mu.Unlock()

	if cs == nil || sender == nil {
		return errors.New("camera edge agent is offline")
	}
	if statusChanged {
		h.broadcastStatus(camID)
	}

	cs.cmdMu.Lock()
	defer cs.cmdMu.Unlock()

	h.mu.RLock()
	stillCurrent := !h.closed &&
		h.cameras[camID] == cs &&
		cs.edge != nil &&
		cs.edge.id == sessID &&
		cs.edge.sender == sender &&
		cs.ctrlGen == ctrlGen
	h.mu.RUnlock()
	if !stillCurrent {
		return nil
	}
	return sendCommandToSender(sender, protocol.TypeStopStream, "", nil)
}

// SetRecording updates the in-memory recording indicator, wakes/schedules idle-stop as needed, and notifies browsers.
func (h *Hub) SetRecording(camID string, active bool) {
	var attempt *startAttempt

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	var cs *cameraState
	if active {
		cs = h.stateLocked(camID)
	} else {
		var ok bool
		cs, ok = h.cameras[camID]
		if !ok {
			h.mu.Unlock()
			return
		}
	}
	cs.recording = active
	cs.updatedAt = time.Now().UTC()
	if active {
		cancelTimer(&cs.idleTimer, &cs.idleGen)
		if cs.edge != nil && (cs.status == protocol.StreamStatusIdle || cs.status == protocol.StreamStatusError || cs.status == protocol.StreamStatusStopping) {
			attempt = h.prepareStartLocked(cs, nil, false, true)
		}
	} else if cs.edge != nil && !h.isStreamDemandedLocked(cs) {
		cancelTimer(&cs.retryTimer, &cs.retryGen)
		cs.retryAttempt = 0
		h.scheduleIdleStopLocked(cs.edge.camera, cs)
	}
	h.mu.Unlock()

	if attempt != nil {
		_ = h.executeStart(attempt)
	} else {
		h.broadcastStatus(camID)
	}
}

// SendCommand sends a typed command envelope with a fresh request ID to a connected Pi agent.
func (h *Hub) SendCommand(camID string, msgType protocol.MessageType, payload any) error {
	return h.SendCommandWithID(camID, msgType, uuid.NewString(), payload)
}

// SendCommandWithID sends a typed command envelope with a caller-specified request ID to a connected Pi agent.
func (h *Hub) SendCommandWithID(camID string, msgType protocol.MessageType, requestID string, payload any) error {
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
	return sendCommandToSender(sender, msgType, requestID, payload)
}

func sendCommandToSender(sender EdgeSender, msgType protocol.MessageType, requestID string, payload any) error {
	if sender == nil {
		return errors.New("camera edge agent is offline")
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	env, err := protocol.NewEnvelope(msgType, requestID, payload)
	if err != nil {
		return err
	}
	return sender.Send(env)
}
