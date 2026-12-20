package httpapi

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/worxbend/a1-mini-ext-camera/apps/backend/internal/auth"
	"github.com/worxbend/a1-mini-ext-camera/pkg/protocol"
)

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

	user, err := s.deps.Store.GetUserByUsername(r.Context(), username)
	if err != nil || !auth.VerifyPassword(req.Password, user.PasswordHash) {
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
	u := currentUser(r)
	rlKey := u.ID + "|" + s.remoteIP(r)
	if allowed, retry := s.passwordRL.AllowWithRetry(rlKey); !allowed {
		writeRateLimited(w, retry, "too many password change attempts, please wait")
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
	if err := s.deps.Store.CreateSession(r.Context(), newSessHash, u.ID, expiresAt); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to store rotated session"})
		return
	}

	if err := s.deps.Store.UpdateUserPassword(r.Context(), u.ID, newPasswordHash, newSessHash); err != nil {
		_ = s.deps.Store.DeleteSession(r.Context(), newSessHash)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update password"})
		return
	}

	s.setSessionCookie(w, newPlain, expiresAt)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		_ = s.deps.Store.DeleteSession(r.Context(), auth.HashToken(cookie.Value))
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

func (s *Server) isTrustedProxyRequest(r *http.Request) bool {
	peerAddr, _ := parseRemoteAddr(r.RemoteAddr)
	return s.deps.Config.IsTrustedProxy(peerAddr)
}

func (s *Server) remoteIP(r *http.Request) string {
	peerAddr, peerStr := parseRemoteAddr(r.RemoteAddr)
	if !s.deps.Config.IsTrustedProxy(peerAddr) {
		return peerStr
	}

	xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if xff == "" {
		return peerStr
	}

	parts := strings.Split(xff, ",")
	var leftmostValid string
	for i := len(parts) - 1; i >= 0; i-- {
		token := strings.TrimSpace(parts[i])
		if token == "" {
			continue
		}
		addr, err := netip.ParseAddr(token)
		if err != nil {
			// Stop trusting malformed XFF chain entries.
			break
		}
		unmapped := addr.Unmap()
		leftmostValid = unmapped.String()
		if !s.deps.Config.IsTrustedProxy(unmapped) {
			return unmapped.String()
		}
	}
	if leftmostValid != "" {
		return leftmostValid
	}
	return peerStr
}
