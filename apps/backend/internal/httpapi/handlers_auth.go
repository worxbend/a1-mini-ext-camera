package httpapi

import (
	"errors"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/store"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

// dummyArgon2PHCHash is a precomputed constant Argon2id PHC hash with identical parameters
// (m=65536, t=3, p=2, 16-byte salt, 32-byte key) used to equalize login latency on unknown usernames.
const dummyArgon2PHCHash = "$argon2id$v=19$m=65536,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func writeRateLimited(w http.ResponseWriter, retryAfter time.Duration, msg string) {
	secs := max(int(math.Ceil(retryAfter.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": msg})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, plain string, expiresAt time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    plain,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   int((7 * 24 * time.Hour).Seconds()),
		HttpOnly: true,
		Secure:   s.deps.Config.SecureCookie,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	clientIP := s.remoteIP(r)
	if allowed, retry := s.loginRL.AllowWithRetry(clientIP); !allowed {
		writeRateLimited(w, retry, "too many login attempts, please wait")
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req, 16<<10) {
		return
	}

	username := strings.TrimSpace(req.Username)
	if username != "" {
		if allowed, retry := s.loginAccountRL.AllowWithRetry("acct:" + strings.ToLower(username)); !allowed {
			writeRateLimited(w, retry, "too many login attempts for this account, please wait")
			return
		}
	}
	if username == "" || req.Password == "" || len(req.Password) > 1024 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}

	user, err := s.deps.Store.GetUserByUsername(r.Context(), username)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			_ = auth.VerifyPassword(req.Password, dummyArgon2PHCHash)
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	if !auth.VerifyPassword(req.Password, user.PasswordHash) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}

	plain, hash, err := auth.GenerateSessionToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create session"})
		return
	}

	expiresAt := time.Now().UTC().Add(7 * 24 * time.Hour)
	if err := s.deps.Store.CreateSession(r.Context(), hash, user.ID, expiresAt); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to store session"})
		return
	}

	s.setSessionCookie(w, plain, expiresAt)

	writeJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{
			"id":       user.ID,
			"username": user.Username,
		},
	})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	u := currentUser(r)
	rlKey := u.ID + "|" + s.remoteIP(r)
	if allowed, retry := s.passwordRL.AllowWithRetry(rlKey); !allowed {
		writeRateLimited(w, retry, "too many password change attempts, please wait")
		return
	}
	if allowed, retry := s.passwordAccountRL.AllowWithRetry("acct:" + u.ID); !allowed {
		writeRateLimited(w, retry, "too many password change attempts for this account, please wait")
		return
	}

	var req protocol.ChangePasswordRequest
	if !decodeJSON(w, r, &req, 16<<10) {
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	if !auth.VerifyPassword(req.CurrentPassword, u.PasswordHash) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "current password is incorrect"})
		return
	}

	newPasswordHash, err := auth.HashPassword(req.NewPassword)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	newPlain, newSessHash, err := auth.GenerateSessionToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to rotate session"})
		return
	}

	expiresAt := time.Now().UTC().Add(7 * 24 * time.Hour)
	err = s.deps.Store.RotateUserPassword(r.Context(), u.ID, u.PasswordHash, newPasswordHash, newSessHash, expiresAt)
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "password was changed concurrently; please retry"})
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update password"})
		return
	}

	if s.deps.Hub != nil {
		s.deps.Hub.DisconnectBrowserUser(u.ID, newSessHash)
	}

	s.setSessionCookie(w, newPlain, expiresAt)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		sessHash := auth.HashToken(cookie.Value)
		_ = s.deps.Store.DeleteSession(r.Context(), sessHash)
		if s.deps.Hub != nil {
			s.deps.Hub.DisconnectBrowserSession(sessHash)
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.deps.Config.SecureCookie,
		SameSite: http.SameSiteLaxMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	u := currentUser(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{
			"id":       u.ID,
			"username": u.Username,
		},
	})
}

func parseRemoteAddr(remoteAddr string) (netip.Addr, string) {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		host = strings.TrimSpace(remoteAddr)
	}
	host = strings.Trim(host, "[]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, host
	}
	return addr.Unmap(), addr.Unmap().String()
}

func parseXFFToken(raw string) (netip.Addr, bool) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(token); err == nil {
		return addr.Unmap(), true
	}
	if strings.HasPrefix(token, "[") && strings.HasSuffix(token, "]") {
		if addr, err := netip.ParseAddr(token[1 : len(token)-1]); err == nil {
			return addr.Unmap(), true
		}
		return netip.Addr{}, false
	}
	host, port, err := net.SplitHostPort(token)
	if err != nil || port == "" {
		return netip.Addr{}, false
	}
	if _, err := strconv.Atoi(port); err != nil {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap(), true
	}
	return netip.Addr{}, false
}

func (s *Server) isTrustedProxyRequest(r *http.Request) bool {
	peerAddr, _ := parseRemoteAddr(r.RemoteAddr)
	return s.deps.Config.IsTrustedProxy(peerAddr)
}

func (s *Server) remoteIP(r *http.Request) string {
	peerAddr, peerStr := parseRemoteAddr(r.RemoteAddr)
	if !s.deps.Config.IsTrustedProxy(peerAddr) {
		return peerStr
	}

	headers := r.Header.Values("X-Forwarded-For")
	if len(headers) == 0 {
		return peerStr
	}

	var leftmostValid string
	for hIdx := len(headers) - 1; hIdx >= 0; hIdx-- {
		parts := strings.Split(headers[hIdx], ",")
		for i := len(parts) - 1; i >= 0; i-- {
			token := strings.TrimSpace(parts[i])
			if token == "" {
				continue
			}
			addr, ok := parseXFFToken(token)
			if !ok {
				// Stop trusting malformed XFF chain entries.
				if leftmostValid != "" {
					return leftmostValid
				}
				return peerStr
			}
			leftmostValid = addr.String()
			if !s.deps.Config.IsTrustedProxy(addr) {
				return addr.String()
			}
		}
	}
	if leftmostValid != "" {
		return leftmostValid
	}
	return peerStr
}
