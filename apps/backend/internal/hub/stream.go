package hub

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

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

func (h *Hub) scheduleRetryLocked(cs *cameraState) {
	if h.closed || cs.edge == nil || !h.isStreamDemandedLocked(cs) {
		return
	}
	delay := h.retryDelayLocked(cs.retryAttempt)
	cs.retryAttempt++
	camID := cs.edge.camera.ID
	sessID := cs.edge.id

	stopTimer(&cs.retryTimer)
	cs.retryTimer = time.AfterFunc(delay, func() {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return
		}
		st, ok := h.cameras[camID]
		if !ok || st.edge == nil || st.edge.id != sessID {
			h.mu.Unlock()
			return
		}
		if !h.isStreamDemandedLocked(st) {
			h.mu.Unlock()
			return
		}
		if st.status == protocol.StreamStatusLive || st.status == protocol.StreamStatusStarting {
			h.mu.Unlock()
			return
		}
		liveCam := st.edge.camera
		h.mu.Unlock()

		_ = h.StartStream(liveCam)
	})
}

// SyncCameraConfig updates cached camera settings and pushes controls / mode changes to the Pi.
func (h *Hub) SyncCameraConfig(cam store.Camera) error {
	var needStart, online bool

	h.mu.Lock()
	cs := h.stateLocked(cam.ID)
	if cs.edge != nil {
		cs.edge.camera = cam
		online = true
		if cam.Mode == protocol.StreamModeAlwaysOn {
			stopTimer(&cs.idleTimer)
			if cs.status == protocol.StreamStatusIdle || cs.status == protocol.StreamStatusError {
				needStart = true
			}
		} else if len(cs.viewers) == 0 && !cs.recording {
			h.scheduleIdleStopLocked(cam, cs)
		}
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

// StartStream verifies online status, mints a short-lived SRT publish token, and sends start_stream to the Pi.
func (h *Hub) StartStream(cam store.Camera) error {
	h.mu.Lock()
	cs, ok := h.cameras[cam.ID]
	if !ok || cs.edge == nil {
		h.mu.Unlock()
		return errors.New("camera edge agent is offline")
	}
	stopTimer(&cs.retryTimer)
	prevStatus := cs.status
	cs.edge.camera = cam
	cs.status = protocol.StreamStatusStarting
	cs.statusDetail = ""
	cs.updatedAt = time.Now().UTC()
	h.mu.Unlock()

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

	if err := h.SendCommand(cam.ID, protocol.TypeStartStream, cmd); err != nil {
		h.mu.Lock()
		if st, exists := h.cameras[cam.ID]; exists && st.status == protocol.StreamStatusStarting {
			if st.edge == nil {
				st.status = protocol.StreamStatusIdle
				st.statusDetail = ""
			} else {
				if prevStatus == protocol.StreamStatusIdle && !h.isStreamDemandedLocked(st) {
					st.status = protocol.StreamStatusIdle
				} else {
					st.status = protocol.StreamStatusError
				}
				st.statusDetail = err.Error()
				if h.isStreamDemandedLocked(st) {
					h.scheduleRetryLocked(st)
				}
			}
			st.updatedAt = time.Now().UTC()
		}
		h.mu.Unlock()
		h.broadcastStatus(cam.ID)
		return err
	}
	return nil
}

// StopStream tells a connected Pi to halt capture cleanly and cancels pending recovery retries.
func (h *Hub) StopStream(camID string) error {
	h.mu.Lock()
	if cs, ok := h.cameras[camID]; ok {
		stopTimer(&cs.retryTimer)
		cs.retryAttempt = 0
	}
	h.mu.Unlock()
	return h.SendCommand(camID, protocol.TypeStopStream, nil)
}

// SetRecording updates the in-memory recording indicator, adjusts the idle-stop timer, and notifies browsers.
func (h *Hub) SetRecording(camID string, active bool) {
	h.mu.Lock()
	cs := h.stateLocked(camID)
	cs.recording = active
	cs.updatedAt = time.Now().UTC()
	if active {
		stopTimer(&cs.idleTimer)
	} else if cs.edge != nil {
		h.scheduleIdleStopLocked(cs.edge.camera, cs)
	}
	h.mu.Unlock()
	h.broadcastStatus(camID)
}

// SendCommand sends a typed command envelope with a fresh request ID to a connected Pi agent.
func (h *Hub) SendCommand(camID string, msgType protocol.MessageType, payload any) error {
	return h.SendCommandWithID(camID, msgType, uuid.NewString(), payload)
}

// SendCommandWithID sends a typed command envelope with a caller-specified request ID to a connected Pi agent.
func (h *Hub) SendCommandWithID(camID string, msgType protocol.MessageType, requestID string, payload any) error {
	if requestID == "" {
		requestID = uuid.NewString()
	}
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
	env, err := protocol.NewEnvelope(msgType, requestID, payload)
	if err != nil {
		return err
	}
	return sender.Send(env)
}
