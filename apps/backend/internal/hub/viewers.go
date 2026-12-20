package hub

import (
	"errors"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// AcquireViewer registers/renews a viewer lease and wakes the Pi stream if needed.
func (h *Hub) AcquireViewer(cam store.Camera, viewerID string, leaseTTL time.Duration) (playbackToken string, online bool, err error) {
	if leaseTTL <= 0 {
		leaseTTL = 45 * time.Second
	}
	var attempt *startAttempt

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return "", false, errors.New("hub is closed")
	}
	cs := h.stateLocked(cam.ID)
	cs.viewers[viewerID] = time.Now().Add(leaseTTL)
	cancelTimer(&cs.idleTimer, &cs.idleGen)
	online = cs.edge != nil
	if online && (cs.status == protocol.StreamStatusIdle || cs.status == protocol.StreamStatusError || cs.status == protocol.StreamStatusStopping) {
		attempt = h.prepareStartLocked(cs, &cam, false, true)
	}
	h.mu.Unlock()

	playbackToken = h.tokens.MintPlaybackToken(cam.ID, cam.StreamPath(), 15*time.Minute)
	if attempt != nil {
		err = h.executeStart(attempt)
	} else {
		h.broadcastStatus(cam.ID)
	}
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
		if !h.isStreamDemandedLocked(cs) {
			cancelTimer(&cs.retryTimer, &cs.retryGen)
			cs.retryAttempt = 0
			h.scheduleIdleStopLocked(cam, cs)
		}
	}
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
			if cs.edge != nil && !h.isStreamDemandedLocked(cs) {
				cancelTimer(&cs.retryTimer, &cs.retryGen)
				cs.retryAttempt = 0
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
	if h.closed || len(cs.viewers) > 0 || cam.Mode == protocol.StreamModeAlwaysOn || cs.recording || cs.edge == nil {
		return
	}
	cancelTimer(&cs.idleTimer, &cs.idleGen)
	gen := cs.idleGen
	camID := cam.ID
	grace := h.idleGrace
	cs.idleTimer = time.AfterFunc(grace, func() {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return
		}
		st, exists := h.cameras[camID]
		if !exists || st != cs || st.idleGen != gen {
			h.mu.Unlock()
			return
		}
		st.idleTimer = nil
		if len(st.viewers) > 0 || st.recording || st.edge == nil || st.edge.camera.Mode == protocol.StreamModeAlwaysOn {
			h.mu.Unlock()
			return
		}
		cancelTimer(&st.retryTimer, &st.retryGen)
		st.retryAttempt = 0
		if st.status == protocol.StreamStatusIdle || st.status == protocol.StreamStatusStopping {
			h.mu.Unlock()
			return
		}
		st.ctrlGen++
		ctrlGen := st.ctrlGen
		sessID := st.edge.id
		sender := st.edge.sender
		st.status = protocol.StreamStatusStopping
		st.statusDetail = ""
		st.awaitingStartAck = false
		st.startRequestID = ""
		st.updatedAt = time.Now().UTC()
		h.mu.Unlock()

		h.broadcastStatus(camID)

		cs.cmdMu.Lock()
		defer cs.cmdMu.Unlock()

		h.mu.RLock()
		stillCurrent := !h.closed &&
			h.cameras[camID] == cs &&
			cs.edge != nil &&
			cs.edge.id == sessID &&
			cs.edge.sender == sender &&
			cs.ctrlGen == ctrlGen &&
			cs.status == protocol.StreamStatusStopping &&
			!h.isStreamDemandedLocked(cs)
		h.mu.RUnlock()
		if !stillCurrent {
			return
		}
		_ = sendCommandToSender(sender, protocol.TypeStopStream, "", nil)
	})
}
