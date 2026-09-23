package server

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/auth"
	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// csrfHeaderName is a non-simple custom header. A browser cannot attach it to a
// cross-site form/navigation request without triggering a CORS preflight, so
// its presence is sufficient proof the request came from our own SPA (which
// sets it on every XHR). It is the second accepted CSRF signal alongside an
// Origin/Referer host that matches the bind host.
const csrfHeaderName = "X-Indiepg-Csrf"

// sessionCookieName is the name of the signed session cookie. It is host-only,
// HttpOnly, SameSite=Strict, and Secure-aware so a stolen cookie cannot be read
// by JS or sent cross-site.
const sessionCookieName = "indiepg_session"

// ctxKey is an unexported context key type to avoid collisions.
type ctxKey int

const (
	ctxKeySession ctxKey = iota
)

// sessionFromContext returns the authenticated session attached by requireAuth,
// or nil if the request is unauthenticated.
func sessionFromContext(ctx context.Context) *auth.Session {
	s, _ := ctx.Value(ctxKeySession).(*auth.Session)
	return s
}

// requireAuth is middleware that enforces a valid session token. The token is
// read from the session cookie (browser) or the Authorization: Bearer header
// (API clients). On failure it writes a 401 with CodeAuth so the SPA can show
// the login screen.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, src := tokenWithSource(r)
		if token == "" {
			writeError(w, core.AuthError("authentication required"))
			return
		}
		// CSRF defense-in-depth: SameSite=Strict on the session cookie is the
		// primary control, but for cookie-authenticated unsafe methods we also
		// require a same-origin signal so SameSite is never the single point of
		// failure. Bearer/API-token clients are immune to CSRF and skipped.
		if src == tokenSourceCookie && isUnsafeMethod(r.Method) && !s.csrfOriginOK(r) {
			writeError(w, core.NewSafetyError(
				"cross-site request",
				[]string{"same-origin Origin/Referer or " + csrfHeaderName + " header"},
				"request origin not allowed for this cookie-authenticated action",
			))
			return
		}
		sess, err := s.auth.VerifyToken(r.Context(), token)
		if err != nil {
			// Always present a 401 regardless of the underlying reason
			// (tamper, expiry, missing secret) so we do not leak detail.
			writeError(w, core.AuthError("invalid or expired session"))
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeySession, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// isUnsafeMethod reports whether the HTTP method can change server state and so
// warrants the CSRF backstop. GET/HEAD/OPTIONS are safe by definition.
func isUnsafeMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// csrfOriginOK reports whether a cookie-authenticated unsafe request carries an
// acceptable same-origin signal. It accepts either (a) an Origin or Referer
// whose host matches the configured bind host, or (b) a non-simple custom
// header the SPA attaches and a cross-site attacker cannot forge without a
// preflight. When neither is present the request is rejected.
func (s *Server) csrfOriginOK(r *http.Request) bool {
	if r.Header.Get(csrfHeaderName) != "" {
		return true
	}
	want := hostOnly(s.cfg.BindAddr)
	// An empty/invalid bind host means we cannot establish an expected origin;
	// fall back to requiring the custom header (already checked above), so an
	// originless request is rejected rather than blindly allowed.
	if want == "" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		return originHostMatches(origin, want)
	}
	if ref := r.Header.Get("Referer"); ref != "" {
		return originHostMatches(ref, want)
	}
	// No Origin and no Referer on a state-changing request: treat as untrusted.
	return false
}

// originHostMatches parses a URL (Origin or Referer value) and reports whether
// its host matches want (host comparison only; ports are ignored so a TLS proxy
// rewriting the port still matches the bind host).
func originHostMatches(rawURL, want string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(hostOnly(u.Host), want)
}

// hostOnly returns the host portion of a host:port (or bare host) string,
// lower-cased. It tolerates values without a port.
func hostOnly(hostport string) string {
	if hostport == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return strings.ToLower(host)
	}
	return strings.ToLower(hostport)
}

// tokenSource identifies where a session token was read from. It lets CSRF
// defenses apply only to browser (cookie) flows while leaving Bearer/API-token
// clients, which are immune to CSRF, untouched.
type tokenSource int

const (
	tokenSourceNone tokenSource = iota
	tokenSourceCookie
	tokenSourceBearer
)

// tokenFromRequest extracts a session token from the cookie or Authorization
// header. The cookie takes precedence for browser flows.
func tokenFromRequest(r *http.Request) string {
	token, _ := tokenWithSource(r)
	return token
}

// tokenWithSource extracts the session token and reports whether it came from
// the session cookie or the Authorization: Bearer header. The cookie takes
// precedence, matching browser flows.
func tokenWithSource(r *http.Request) (string, tokenSource) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		return c.Value, tokenSourceCookie
	}
	authz := r.Header.Get("Authorization")
	if authz != "" {
		const prefix = "Bearer "
		if len(authz) > len(prefix) && strings.EqualFold(authz[:len(prefix)], prefix) {
			return strings.TrimSpace(authz[len(prefix):]), tokenSourceBearer
		}
	}
	return "", tokenSourceNone
}

// setSessionCookie writes the signed session token as a hardened cookie. secure
// reflects whether the request arrived over TLS so local-HTTP development still
// works while production over TLS gets the Secure flag.
func setSessionCookie(w http.ResponseWriter, token string, ttl time.Duration, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		Expires:  time.Now().Add(ttl),
		MaxAge:   int(ttl.Seconds()),
	})
}

// clearSessionCookie expires the session cookie on logout.
func clearSessionCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

// isSecureRequest reports whether the session cookie should carry the Secure
// attribute. It is true when the request reached us over TLS directly (r.TLS)
// OR when a fronting reverse proxy reports the browser leg was HTTPS via
// X-Forwarded-Proto=https.
//
// The panel itself only ever serves plain HTTP and is meant to run behind a
// TLS-terminating proxy (Caddy/nginx auto-HTTPS), so without honoring the
// forwarded header the cookie would silently lose Secure in the common
// deployment — a novice fronting the panel with auto-HTTPS would get a
// non-Secure session cookie exposed to a network MITM on any accidental
// plain-HTTP request. Honoring the header is safe-by-default: it can only ADD
// Secure, never strip it (r.TLS is checked first and cannot be turned off by a
// header). The worst a client spoofing X-Forwarded-Proto=https over plain HTTP
// can do is make its OWN cookie Secure and therefore unusable over that
// connection — it cannot downgrade anyone or read another session. Local
// plain-HTTP dev (no proxy, no header) still gets a non-Secure cookie so it
// keeps working.
func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// securityHeaders sets conservative headers for every response. The panel is
// a private single-admin tool; a strict CSP and frame denial are appropriate.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; "+
				"object-src 'none'; frame-ancestors 'none'; base-uri 'self'")
		next.ServeHTTP(w, r)
	})
}

// recoverer converts a panic in any handler into a 500 JSON error and logs the
// stack. Library code must not panic, but a third-party handler bug must never
// take the whole server down.
func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic in handler",
					"method", r.Method, "path", r.URL.Path,
					"panic", rec, "stack", string(debug.Stack()))
				writeError(w, core.InternalError("internal server error"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// statusRecorder captures the response status for access logging.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

// Unwrap exposes the underlying ResponseWriter to http.ResponseController, so a
// handler behind accessLog can still clear its write deadline (see
// extendForLongOperation) or flush. Without it every such call fails with
// "feature not supported".
func (sr *statusRecorder) Unwrap() http.ResponseWriter { return sr.ResponseWriter }

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if sr.status == 0 {
		sr.status = http.StatusOK
	}
	n, err := sr.ResponseWriter.Write(b)
	sr.bytes += n
	return n, err
}

// accessLog logs one structured line per request at debug level (info for
// server errors), without leaking query strings that may contain secrets.
func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(sr, r)
		if sr.status == 0 {
			sr.status = http.StatusOK
		}
		dur := time.Since(start)
		args := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", sr.status,
			"bytes", sr.bytes,
			"duration_ms", dur.Milliseconds(),
		}
		if sr.status >= 500 {
			s.log.Error("request", args...)
		} else {
			s.log.Debug("request", args...)
		}
	})
}
