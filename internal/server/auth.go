package server

// Admin login.
//
// Forge has exactly one account: the admin password stored in config.json.
// There is no user table, no roles and no per-user isolation on purpose — the
// whole instance either opens to a logged-in browser or, when no password is
// configured, to anyone who can reach the port (which validate() only allows
// on a loopback bind).
//
// The browser session is a stateless signed cookie: its value carries the
// expiry and an HMAC whose key is derived from the password itself. Changing
// the password therefore invalidates every outstanding cookie at once, with no
// revocation table and no server-side session store.

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"forge/internal/logx"
)

const (
	// authCookieName is the session cookie. It is HttpOnly so page scripts can
	// never read it, and SameSite=Lax so a cross-site form post does not carry
	// it: that, plus the JSON-only body decoding, is what covers CSRF here.
	authCookieName = "forge_auth"
	// authCookieTTL is fixed rather than configurable: one knob for a single
	// account is enough surface, and 30 days of sliding renewal keeps a daily
	// user logged in indefinitely.
	authCookieTTL = 30 * 24 * time.Hour
	// loginMaxAttempts and loginBlockWindow bound brute force. The state is
	// ephemeral on purpose: it must not survive a restart, and it must never
	// reach SQLite.
	loginMaxAttempts  = 5
	loginBlockWindow  = 30 * time.Second
	authSigningPrefix = "forge-auth-v1|"
)

// loginLimiter blocks an address after repeated failures. It is keyed by IP
// rather than by account because there is only one account and a password
// guess is the whole attack.
type loginLimiter struct {
	mu       sync.Mutex
	failures map[string]int
	blocked  map[string]time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{failures: map[string]int{}, blocked: map[string]time.Time{}}
}

// allowed reports whether ip may attempt a login right now.
func (l *loginLimiter) allowed(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	until, ok := l.blocked[ip]
	if !ok {
		return true
	}
	if time.Now().After(until) {
		delete(l.blocked, ip)
		delete(l.failures, ip)
		return true
	}
	return false
}

// retryAfter reports how long the caller must wait, for the error message.
func (l *loginLimiter) retryAfter(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if until, ok := l.blocked[ip]; ok {
		return time.Until(until)
	}
	return 0
}

// fail records one wrong password and blocks the address once the window is
// exhausted.
func (l *loginLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failures[ip]++
	if l.failures[ip] >= loginMaxAttempts {
		l.blocked[ip] = time.Now().Add(loginBlockWindow)
		delete(l.failures, ip)
	}
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.failures, ip)
	delete(l.blocked, ip)
}

// authEnabled reports whether a login is required at all.
func (s *Server) authEnabled() bool {
	return strings.TrimSpace(s.cfg.Get().Server.AdminPassword) != ""
}

// publicAPIPath lists the endpoints reachable without a session. Health is the
// liveness probe, and the three auth endpoints are how a browser obtains or
// drops its cookie; everything else under /api/ is gated.
func publicAPIPath(path string) bool {
	switch path {
	case "/api/health", "/api/auth/me", "/api/auth/login", "/api/auth/logout":
		return true
	}
	return false
}

// authMiddleware enforces the admin login on every /api/ path. Static assets
// stay public: they are the login screen itself and contain no secrets.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || publicAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		password := strings.TrimSpace(s.cfg.Get().Server.AdminPassword)
		if password == "" {
			next.ServeHTTP(w, r)
			return
		}
		exp, ok := verifySessionCookie(r, password)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "authentication required",
				"auth":  "required",
			})
			return
		}
		// Sliding renewal: only re-sign once the remaining life has dropped
		// below a day, so an active user is never logged out by the fixed TTL
		// while a quiet one still expires.
		if time.Until(time.Unix(exp, 0)) < authCookieTTL-24*time.Hour {
			setAuthCookie(w, r, password)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	password := strings.TrimSpace(s.cfg.Get().Server.AdminPassword)
	required := password != ""
	authenticated := !required
	if required {
		_, ok := verifySessionCookie(r, password)
		authenticated = ok
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"required":      required,
		"authenticated": authenticated,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	password := strings.TrimSpace(s.cfg.Get().Server.AdminPassword)
	if password == "" {
		// Nothing to log into: report success so a stale UI cannot get stuck on
		// the gate after the password was cleared from config.json.
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "required": false})
		return
	}
	ip := clientIP(r)
	if !s.loginLimiter.allowed(ip) {
		wait := s.loginLimiter.retryAfter(ip).Round(time.Second)
		if wait < time.Second {
			wait = time.Second
		}
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())))
		logx.Warn("login blocked after repeated failures", "ip", ip)
		apiError(w, http.StatusTooManyRequests, "too many failed attempts, try again in "+wait.String())
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Password), []byte(password)) != 1 {
		s.loginLimiter.fail(ip)
		logx.Warn("login failed", "ip", ip)
		apiError(w, http.StatusUnauthorized, "invalid password")
		return
	}
	s.loginLimiter.reset(ip)
	setAuthCookie(w, r, password)
	logx.Info("admin login", "ip", ip)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "required": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	clearAuthCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// setAuthCookie writes a freshly signed session cookie.
func setAuthCookie(w http.ResponseWriter, r *http.Request, password string) {
	exp := time.Now().Add(authCookieTTL).Unix()
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    signSessionCookie(password, exp),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// Forge serves plain HTTP unless it sits behind a TLS proxy, so Secure
		// is derived from the request instead of being hardcoded.
		Secure:  r.TLS != nil,
		Expires: time.Unix(exp, 0),
		MaxAge:  int(authCookieTTL / time.Second),
	})
}

func clearAuthCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
		MaxAge:   -1,
	})
}

// signSessionCookie returns "base64url(exp).hex(HMAC)". The MAC covers the
// expiry, and its key is derived from the password, so rotating the password
// invalidates every cookie without any stored state.
func signSessionCookie(password string, exp int64) string {
	payload := strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, authKey(password))
	mac.Write([]byte(authSigningPrefix + payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + hex.EncodeToString(mac.Sum(nil))
}

// verifySessionCookie returns the expiry carried by a valid cookie.
func verifySessionCookie(r *http.Request, password string) (int64, bool) {
	cookie, err := r.Cookie(authCookieName)
	if err != nil || cookie.Value == "" {
		return 0, false
	}
	encoded, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return 0, false
	}
	exp, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	if time.Now().After(time.Unix(exp, 0)) {
		return 0, false
	}
	mac := hmac.New(sha256.New, authKey(password))
	mac.Write([]byte(authSigningPrefix + string(raw)))
	want := hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(signature), []byte(want)) != 1 {
		return 0, false
	}
	return exp, true
}

// authKey derives the cookie signing key from the admin password.
func authKey(password string) []byte {
	sum := sha256.Sum256([]byte(authSigningPrefix + password))
	return sum[:]
}

// clientIP extracts the peer address for the login limiter. Forwarded headers
// are deliberately ignored: trusting them without a proxy configuration would
// let a client pick its own bucket and defeat the limiter.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
