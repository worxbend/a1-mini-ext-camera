package auth

import (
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

// TokenManager issues and validates short-lived dynamic tokens for MediaMTX and edge frame uploads.
type TokenManager struct {
	mu               sync.RWMutex
	tokens           map[string]ScopedToken
	internalMTXToken string
}

// NewTokenManager creates a fail-closed dynamic token verifier.
func NewTokenManager(internalMTXToken string) *TokenManager {
	return &TokenManager{
		tokens:           make(map[string]ScopedToken),
		internalMTXToken: internalMTXToken,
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
	st, ok := m.tokens[token]
	if !ok || st.Action != "upload" || time.Now().After(st.ExpiresAt) {
		delete(m.tokens, token)
		return ScopedToken{}, false
	}
	delete(m.tokens, token)
	return st, true
}

// RevokeCamera invalidates all active publish, playback, and upload tokens for cameraID.
func (m *TokenManager) RevokeCamera(cameraID string) {
	if cameraID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range m.tokens {
		if v.CameraID == cameraID {
			delete(m.tokens, k)
		}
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

	m.mu.RLock()
	st, ok := m.tokens[candidate]
	m.mu.RUnlock()
	if !ok || time.Now().After(st.ExpiresAt) {
		return false
	}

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
	for k, v := range m.tokens {
		if now.After(v.ExpiresAt) {
			delete(m.tokens, k)
		}
	}
}

func (m *TokenManager) mint(st ScopedToken) string {
	raw := make([]byte, 24)
	_, _ = rand.Read(raw)
	tok := base64.RawURLEncoding.EncodeToString(raw)

	m.mu.Lock()
	if len(m.tokens) > 2048 {
		now := time.Now()
		for k, v := range m.tokens {
			if now.After(v.ExpiresAt) {
				delete(m.tokens, k)
			}
		}
	}
	m.tokens[tok] = st
	m.mu.Unlock()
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
