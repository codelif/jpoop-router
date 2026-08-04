package web

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/web/ui"
)

// sessionCookie is the name of the session cookie.
const sessionCookie = "pi_router_session"

// maxBodySize bounds a request body. Every console request is a small JSON
// object; anything larger is a mistake or an attack.
const maxBodySize = 64 * 1024

// routes builds the handler tree.
func (s *Server) routes(version string) (http.Handler, error) {
	mux := http.NewServeMux()

	assets, err := ui.Assets()
	if err != nil {
		return nil, err
	}

	// --- unauthenticated ---
	mux.HandleFunc("POST /api/session", s.handleLogin)
	mux.HandleFunc("GET /api/health", s.handleLiveness)

	// --- authenticated ---
	mux.Handle("GET /api/session", s.authenticated(s.handleSessionProbe))
	mux.Handle("GET /api/snapshot", s.authenticated(s.handleSnapshot))
	mux.Handle("GET /api/events", s.authenticated(s.handleEvents))
	mux.Handle("GET /api/usage", s.authenticated(s.handleUsage))
	mux.Handle("GET /api/samples", s.authenticated(s.handleSamples))
	mux.Handle("GET /api/clients", s.authenticated(s.handleClients))
	mux.Handle("GET /api/sessions", s.authenticated(s.handleSessions))
	mux.Handle("GET /api/uplink/scan", s.authenticated(s.handleScan))
	mux.Handle("GET /api/usage.csv", s.authenticated(s.handleUsageCSV))
	mux.Handle("GET /api/firmware", s.authenticated(s.handleFirmwareStatus))
	mux.Handle("GET /api/backups", s.authenticated(s.handleBackups))
	mux.Handle("GET /api/stream", s.authenticated(s.handleStream))

	mux.Handle("DELETE /api/session", s.authenticated(s.handleLogout))
	mux.Handle("POST /api/session/revoke-all", s.authenticated(s.handleRevokeAll))
	mux.Handle("POST /api/sessions/revoke", s.authenticated(s.handleRevokeSession))
	mux.Handle("POST /api/password", s.authenticated(s.handleChangePassword))
	mux.Handle("POST /api/totp/begin", s.authenticated(s.handleTOTPBegin))
	mux.Handle("POST /api/totp/confirm", s.authenticated(s.handleTOTPConfirm))
	mux.Handle("POST /api/totp/disable", s.authenticated(s.handleTOTPDisable))

	mux.Handle("POST /api/credentials", s.authenticated(s.handleSaveCredential))
	mux.Handle("POST /api/credentials/toggle", s.authenticated(s.handleToggleCredential))
	mux.Handle("POST /api/credentials/archive", s.authenticated(s.handleArchiveCredential))
	mux.Handle("POST /api/credentials/move", s.authenticated(s.handleMoveCredential))
	mux.Handle("POST /api/credentials/prefer", s.authenticated(s.handlePreferCredential))

	mux.Handle("POST /api/egress/mode", s.authenticated(s.handleSetEgressMode))
	mux.Handle("POST /api/egress/restart", s.authenticated(s.handleRestartTunnel))
	mux.Handle("POST /api/health/run", s.authenticated(s.handleRunHealth))
	mux.Handle("POST /api/captive/login", s.authenticated(s.handleCaptiveLogin))
	mux.Handle("POST /api/uplink/select", s.authenticated(s.handleSelectUplink))
	mux.Handle("POST /api/clients/label", s.authenticated(s.handleLabelClient))
	mux.Handle("POST /api/clients/block", s.authenticated(s.handleBlockClient))

	// --- static UI ---
	mux.Handle("GET /", s.staticHandler(assets))

	var handler http.Handler = mux
	handler = noStore(handler)
	handler = securityHeaders(handler)
	handler = recoverPanic(s.log, handler)
	return handler, nil
}

// staticHandler serves the compiled dashboard.
func (s *Server) staticHandler(assets fs.FS) http.Handler {
	fileServer := http.FileServerFS(assets)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}

		if _, err := fs.Stat(assets, path); err != nil {
			// The dashboard is a single-page app: unknown paths are routes it
			// handles itself, so serve the shell rather than a 404. API paths
			// are excluded because a mistyped endpoint returning HTML is a
			// confusing way to learn about a typo.
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, http.StatusNotFound, "not_found", "no such endpoint")
				return
			}
			r = r.Clone(r.Context())
			r.URL.Path = "/"
			serveIndex(w, r, assets)
			return
		}

		// Hashed asset filenames are safe to cache hard; everything else is
		// re-fetched, which matters because index.html names the current
		// bundle and a stale one would load a bundle that no longer exists.
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		fileServer.ServeHTTP(w, r)
	})
}

func serveIndex(w http.ResponseWriter, r *http.Request, assets fs.FS) {
	file, err := assets.Open("index.html")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "the dashboard is unavailable")
		return
	}
	defer file.Close()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if seeker, ok := file.(io.ReadSeeker); ok {
		http.ServeContent(w, r, "index.html", time.Time{}, seeker)
		return
	}
	io.Copy(w, file)
}

// session is the authenticated context attached to a request.
type session struct {
	Token string
	CSRF  string
}

// authenticated wraps a handler with session and CSRF enforcement.
func (s *Server) authenticated(next func(http.ResponseWriter, *http.Request, session)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err != nil || cookie.Value == "" {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "sign in to continue")
			return
		}

		var result struct {
			CSRF      string `json:"csrf"`
			ExpiresAt int64  `json:"expires_at"`
		}
		err = s.client.Call(r.Context(), ipc.MethodSessionCheck,
			map[string]string{"token": cookie.Value}, &result)
		if err != nil {
			clearSessionCookie(w)
			writeError(w, http.StatusUnauthorized, "unauthenticated", "your session has expired")
			return
		}

		// Hand the token back on safe requests so a reloaded page can recover
		// it. The console keeps it in memory only, so without this a refresh
		// leaves a valid session that cannot perform a single mutation until
		// the operator signs out and back in.
		//
		// Safe to expose here: the token is bound to a session the caller
		// already holds, and same-origin policy stops another origin reading a
		// response header. It is what proves a request came from our own page,
		// not a second secret.
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			w.Header().Set("X-CSRF-Token", result.CSRF)
		}

		// State-changing requests need both a matching CSRF token and a
		// same-origin check. SameSite=Strict already blocks most of this, but
		// it is a browser behaviour rather than a guarantee, and older
		// browsers on a campus network are exactly the ones that lack it.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !s.checkOrigin(r) {
				writeError(w, http.StatusForbidden, "forbidden", "cross-origin request rejected")
				return
			}
			if submitted := r.Header.Get("X-CSRF-Token"); submitted == "" ||
				!constantTimeEqual(submitted, result.CSRF) {
				writeError(w, http.StatusForbidden, "forbidden", "invalid request token")
				return
			}
		}

		next(w, r, session{Token: cookie.Value, CSRF: result.CSRF})
	})
}

// checkOrigin verifies that a state-changing request came from our own page.
func (s *Server) checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Some clients omit Origin on same-origin requests; fall back to
		// Referer, and accept the request only if one of them matches.
		origin = r.Header.Get("Referer")
	}
	if origin == "" {
		// No origin information at all is not a browser form post, so it
		// cannot be a cross-site request forgery. The CSRF token still
		// applies and is what protects this path.
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return parsed.Host == r.Host
}

// constantTimeEqual compares two tokens without leaking their contents through
// timing.
func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range len(a) {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

// --- helpers ---------------------------------------------------------------

// apiError is the error shape the dashboard consumes.
type apiError struct {
	Error   string `json:"error"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiError{Error: message, Code: code, Message: message})
}

// writeIPCError maps a daemon error onto an HTTP status.
//
// The distinction matters to the dashboard: an invariant violation ("at least
// one credential must remain enabled") should be shown to the operator as
// written, while an internal failure should not.
func writeIPCError(w http.ResponseWriter, err error) {
	var coded *ipc.Error
	if !errors.As(err, &coded) {
		writeError(w, http.StatusBadGateway, "unavailable",
			"the router daemon is not responding")
		return
	}
	status := http.StatusInternalServerError
	switch coded.Code {
	case ipc.CodeInvalid:
		status = http.StatusBadRequest
	case ipc.CodeNotFound:
		status = http.StatusNotFound
	case ipc.CodeDenied:
		status = http.StatusForbidden
	case ipc.CodeUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeError(w, status, coded.Code, coded.Message)
}

// decode reads a bounded JSON body.
func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	decoder := json.NewDecoder(r.Body)
	// Reject unknown fields so a typo in a client request is not silently
	// interpreted as a default.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid", "malformed request body")
		return false
	}
	return true
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
}
