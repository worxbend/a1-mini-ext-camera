package hub

import (
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// AcquireViewer registers/renews a viewer lease and wakes the Pi stream if needed.
func (h *Hub) AcquireViewer(cam store.Camera, viewerID string, leaseTTL time.Duration) (playbackToken string, online bool, err error) {
	if leaseTTL <= 0 {
		leaseTTL = 45 * time.Second
	}
	var needStart bool

	h.mu.Lock()
	cs := h.stateLocked(cam.ID)
	cs.viewers[viewerID] = time.Now().Add(leaseTTL)
	stopTimer(&cs.idleTimer)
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
		h.scheduleIdleStopLocked(cam, cs)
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
	if h.closed || len(cs.viewers) > 0 || cam.Mode == protocol.StreamModeAlwaysOn || cs.recording || cs.edge == nil {
		return
	}
	stopTimer(&cs.idleTimer)
	grace := h.idleGrace
	cs.idleTimer = time.AfterFunc(grace, func() {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return
		}
		st, exists := h.cameras[cam.ID]
		if !exists || len(st.viewers) > 0 || st.recording || st.edge == nil || st.edge.camera.Mode == protocol.StreamModeAlwaysOn {
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
		_ = h.StopStream(cam.ID)
	})
}
