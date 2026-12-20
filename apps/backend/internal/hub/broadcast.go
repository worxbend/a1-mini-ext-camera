package hub

import (
	"time"

	"github.com/google/uuid"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// SubscribeBrowser registers a WebUI realtime event listener associated with a user and session hash.
func (h *Hub) SubscribeBrowser(userID, sessionHash string) (<-chan protocol.BrowserEvent, func()) {
	id := uuid.NewString()
	ch := make(chan protocol.BrowserEvent, 32)
	h.mu.Lock()
	if h.closed {
		close(ch)
		h.mu.Unlock()
		return ch, func() {}
	}
	h.browsers[id] = &browserSub{
		ch:          ch,
		userID:      userID,
		sessionHash: sessionHash,
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if existing, ok := h.browsers[id]; ok {
			delete(h.browsers, id)
			close(existing.ch)
		}
		h.mu.Unlock()
	}
}

// DisconnectBrowserSession closes all active browser event streams associated with sessionHash.
func (h *Hub) DisconnectBrowserSession(sessionHash string) {
	if sessionHash == "" {
		return
	}
	h.mu.Lock()
	for id, sub := range h.browsers {
		if sub.sessionHash == sessionHash {
			delete(h.browsers, id)
			close(sub.ch)
		}
	}
	h.mu.Unlock()
}

// DisconnectBrowserUser closes all active browser event streams for userID except keepSessionHash.
func (h *Hub) DisconnectBrowserUser(userID, keepSessionHash string) {
	if userID == "" {
		return
	}
	h.mu.Lock()
	for id, sub := range h.browsers {
		if sub.userID == userID && (keepSessionHash == "" || sub.sessionHash != keepSessionHash) {
			delete(h.browsers, id)
			close(sub.ch)
		}
	}
	h.mu.Unlock()
}

// Broadcast pushes a BrowserEvent to all connected WebUI subscribers without blocking.
func (h *Hub) Broadcast(ev protocol.BrowserEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.closed {
		return
	}
	for _, sub := range h.browsers {
		select {
		case sub.ch <- ev:
		default:
		}
	}
}

func (h *Hub) broadcastStatus(camID string) {
	rt := h.Runtime(camID)
	h.Broadcast(protocol.BrowserEvent{
		Type:      protocol.BrowserEventCameraStatus,
		CameraID:  camID,
		Timestamp: time.Now().UTC(),
		Payload:   rt,
	})
}
