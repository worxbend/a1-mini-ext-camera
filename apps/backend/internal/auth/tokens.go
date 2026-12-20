package auth

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

const (
	maxScopedTokens    = 4096
	tokenSweepCooldown = time.Second
)

// GenerateCameraToken creates a revocable bearer token ("a1cam_<random>") and its SHA-256 hex hash.
func GenerateCameraToken() (plain, hash string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	plain = "a1cam_" + base64.RawURLEncoding.EncodeToString(raw)
	return plain, HashToken(plain), nil
}

// GenerateSessionToken creates an opaque 256-bit random cookie token and its SHA-256 hex hash.
func GenerateSessionToken() (plain, hash string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	plain = base64.RawURLEncoding.EncodeToString(raw)
	return plain, HashToken(plain), nil
}

// HashToken returns the lowercase SHA-256 hex digest of a bearer or session token.
func HashToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// ScopedToken represents a short-lived MediaMTX publish/read or frame-upload token.
type ScopedToken struct {
	Action     string // "publish", "read", "upload"
	StreamPath string // e.g. "cam_a1mini"
	CameraID   string
	Reason     string // for upload: "snapshot" or "timelapse"
	PrintJobID string
	LayerNum   int
	ExpiresAt  time.Time
}

type tokenEntry struct {
	key   string
	token ScopedToken
}

// TokenManager issues and validates short-lived dynamic tokens for MediaMTX and edge frame uploads.
// Active tokens are bounded to maxTokens with O(1) LRU eviction after expired-token pruning.
type TokenManager struct {
	mu               sync.Mutex
	tokens           map[string]*list.Element
	lru              *list.List // front = newest/most recently used, back = oldest/LRU
	maxTokens        int
	lastSweep        time.Time
	internalMTXToken string
}

// NewTokenManager creates a fail-closed dynamic token verifier.
func NewTokenManager(internalMTXToken string) *TokenManager {
	return &TokenManager{
		tokens:           make(map[string]*list.Element),
		lru:              list.New(),
		maxTokens:        maxScopedTokens,
		internalMTXToken: internalMTXToken,
	}
}

func (m *TokenManager) removeLocked(elem *list.Element) {
	entry := m.lru.Remove(elem).(*tokenEntry)
	delete(m.tokens, entry.key)
}

func (m *TokenManager) pruneExpiredLocked(now time.Time) {
	for elem := m.lru.Front(); elem != nil; {
		next := elem.Next()
		if now.After(elem.Value.(*tokenEntry).token.ExpiresAt) {
			m.removeLocked(elem)
		}
		elem = next
	}
}

// MintPublishToken issues a short-lived camera-scoped SRT publish token.
func (m *TokenManager) MintPublishToken(cameraID, streamPath string, ttl time.Duration) string {
	return m.mint(ScopedToken{
		Action:     "publish",
		StreamPath: streamPath,
		CameraID:   cameraID,
		ExpiresAt:  time.Now().Add(ttl),
	})
}

// MintPlaybackToken issues a short-lived camera-scoped WHEP/LL-HLS read token.
func (m *TokenManager) MintPlaybackToken(cameraID, streamPath string, ttl time.Duration) string {
	return m.mint(ScopedToken{
		Action:     "read",
		StreamPath: streamPath,
		CameraID:   cameraID,
		ExpiresAt:  time.Now().Add(ttl),
	})
}

// MintUploadToken issues a one-time frame upload token for idle Pi JPEG captures.
func (m *TokenManager) MintUploadToken(cameraID, reason, printJobID string, layerNum int, ttl time.Duration) string {
	return m.mint(ScopedToken{
		Action:     "upload",
		CameraID:   cameraID,
		Reason:     reason,
		PrintJobID: printJobID,
		LayerNum:   layerNum,
		ExpiresAt:  time.Now().Add(ttl),
	})
}

// ConsumeUploadToken validates and removes a one-time frame upload token.
func (m *TokenManager) ConsumeUploadToken(token string) (ScopedToken, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	elem, ok := m.tokens[token]
	if !ok {
		return ScopedToken{}, false
	}
	st := elem.Value.(*tokenEntry).token
	if time.Now().After(st.ExpiresAt) {
		m.removeLocked(elem)
		return ScopedToken{}, false
	}
	if st.Action != "upload" {
		return ScopedToken{}, false
	}
	m.removeLocked(elem)
	return st, true
}

// RevokeCamera invalidates all active publish, playback, and upload tokens for cameraID.
func (m *TokenManager) RevokeCamera(cameraID string) {
	if cameraID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for elem := m.lru.Front(); elem != nil; {
		next := elem.Next()
		if elem.Value.(*tokenEntry).token.CameraID == cameraID {
			m.removeLocked(elem)
		}
		elem = next
	}
}

// ValidateMediaMTX checks a MediaMTX authHTTPAddress webhook request.
func (m *TokenManager) ValidateMediaMTX(req protocol.MediaMTXAuthRequest) bool {
	// Internal backend access to MediaMTX Control API (:9997) and internal RTSP (:8554).
	if m.internalMTXToken != "" && (req.Action == "api" || (req.Action == "read" && req.Protocol == "rtsp" && req.Path != "")) {
		if req.User == "internal" && subtle.ConstantTimeCompare([]byte(req.Password), []byte(m.internalMTXToken)) == 1 {
			return true
		}
		if req.Token != "" && subtle.ConstantTimeCompare([]byte(req.Token), []byte(m.internalMTXToken)) == 1 {
			return true
		}
	}

	if req.Path == "" {
		return false
	}

	candidate := extractCandidateToken(req)
	if candidate == "" {
		return false
	}

	now := time.Now()
	m.mu.Lock()
	elem, ok := m.tokens[candidate]
	if !ok {
		m.mu.Unlock()
		return false
	}
	st := elem.Value.(*tokenEntry).token
	if now.After(st.ExpiresAt) {
		m.removeLocked(elem)
		m.mu.Unlock()
		return false
	}
	m.lru.MoveToFront(elem)
	m.mu.Unlock()

	if st.StreamPath == "" || st.StreamPath != req.Path {
		return false
	}

	switch req.Action {
	case "publish":
		return st.Action == "publish" && req.Protocol == "srt" && req.User == "edge"
	case "read":
		return st.Action == "read" && (req.Protocol == "webrtc" || req.Protocol == "hls")
	default:
		return false
	}
}

// Prune removes expired tokens from memory.
func (m *TokenManager) Prune() {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(now)
	m.lastSweep = now
}

func (m *TokenManager) mint(st ScopedToken) string {
	raw := make([]byte, 24)
	_, _ = rand.Read(raw)
	tok := base64.RawURLEncoding.EncodeToString(raw)

	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()

	maxCap := m.maxTokens
	if maxCap <= 0 {
		maxCap = maxScopedTokens
	}
	if len(m.tokens) >= maxCap {
		// Evict any expired entries at the LRU tail in O(1) each.
		for back := m.lru.Back(); back != nil && len(m.tokens) >= maxCap; {
			prev := back.Prev()
			if now.After(back.Value.(*tokenEntry).token.ExpiresAt) {
				m.removeLocked(back)
				back = prev
				continue
			}
			break
		}
		// Sweep expired tokens at most once per cooldown to avoid O(N) mutex stalls under burst mints.
		if len(m.tokens) >= maxCap && (m.lastSweep.IsZero() || now.Sub(m.lastSweep) >= tokenSweepCooldown) {
			m.pruneExpiredLocked(now)
			m.lastSweep = now
		}
		// Enforce hard max capacity via O(1) LRU eviction.
		for len(m.tokens) >= maxCap {
			back := m.lru.Back()
			if back == nil {
				break
			}
			m.removeLocked(back)
		}
	}

	m.tokens[tok] = m.lru.PushFront(&tokenEntry{key: tok, token: st})
	return tok
}

func extractCandidateToken(req protocol.MediaMTXAuthRequest) string {
	if req.Token != "" {
		return req.Token
	}
	if req.Password != "" {
		return req.Password
	}
	if req.Query != "" {
		if vals, err := url.ParseQuery(strings.TrimPrefix(req.Query, "?")); err == nil {
			if t := vals.Get("token"); t != "" {
				return t
			}
			if t := vals.Get("jwt"); t != "" {
				return t
			}
		}
	}
	return ""
}
