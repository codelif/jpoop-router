package web

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	pathpkg "path"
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

	// --- the public file browser ---
	//
	// Deliberately outside s.authenticated: this is the front page of the
	// router's hostname and answers to anyone. It is read-only, it reaches
	// only the hosts named in configuration, and it holds no console
	// privilege whatsoever — a request here cannot see or change a single
	// thing about the router itself.
	if s.browser != nil {
		mux.HandleFunc("GET /api/browse/hosts", s.browser.handleBrowseHosts)
		mux.HandleFunc("GET /api/browse/list", s.browser.handleBrowseList)
		mux.HandleFunc("GET /api/browse/file", s.browser.handleBrowseFile)
		mux.HandleFunc("POST /api/browse/download-manifest", s.browser.handleDownloadManifest)
		mux.HandleFunc("GET /api/browse/chunk-key", s.browser.handleChunkKey)
		mux.HandleFunc("GET /api/browse/chunk/public", s.browser.handlePublicChunk)
		mux.HandleFunc("HEAD /api/browse/chunk/public", s.browser.handlePublicChunk)
		mux.HandleFunc("GET /api/browse/chunk/origin", s.browser.handlePublicChunk)
		mux.HandleFunc("HEAD /api/browse/chunk/origin", s.browser.handlePublicChunk)
		mux.HandleFunc("GET /api/browse/chunk/private", s.browser.handlePrivateChunk)
		mux.HandleFunc("HEAD /api/browse/chunk/private", s.browser.handlePrivateChunk)
		mux.HandleFunc("POST /api/browse/session", s.browser.handleBrowseSignIn)
		mux.HandleFunc("DELETE /api/browse/session", s.browser.handleBrowseSignOut)

		// What the browser is costing, for the dashboard. Authenticated,
		// because the people using the browser have no business seeing how
		// much of the day's allowance is left.
		mux.Handle("GET /api/fileserver", s.authenticated(compressResponse("/api/fileserver", s.browser.handleFileserverStatus)))
	}

	// --- authenticated ---
	mux.Handle("GET /api/session", s.authenticated(s.handleSessionProbe))
	mux.Handle("GET /api/snapshot", s.authenticated(s.handleSnapshot))
	mux.Handle("GET /api/events", s.authenticated(s.handleEvents))
	mux.Handle("GET /api/usage", s.authenticated(compressResponse("/api/usage", s.handleUsage)))
	mux.Handle("GET /api/samples", s.authenticated(compressResponse("/api/samples", s.handleSamples)))
	mux.Handle("GET /api/diag", s.authenticated(compressResponse("/api/diag", s.handleDiag)))
	mux.Handle("GET /api/clients", s.authenticated(s.handleClients))
	mux.Handle("GET /api/sessions", s.authenticated(s.handleSessions))
	mux.Handle("GET /api/uplink/scan", s.authenticated(compressResponse("/api/uplink/scan", s.handleScan)))
	mux.Handle("GET /api/usage.csv", s.authenticated(compressResponse("/api/usage.csv", s.handleUsageCSV)))
	mux.Handle("GET /api/firmware", s.authenticated(compressResponse("/api/firmware", s.handleFirmwareStatus)))
	mux.Handle("GET /api/backups", s.authenticated(compressResponse("/api/backups", s.handleBackups)))
	mux.Handle("GET /api/stream", s.authenticated(s.handleStream))

	mux.Handle("DELETE /api/session", s.authenticated(s.handleLogout))
	mux.Handle("POST /api/session/revoke-all", s.authenticated(s.handleRevokeAll))
	mux.Handle("POST /api/sessions/revoke", s.authenticated(s.handleRevokeSession))
	mux.Handle("POST /api/password", s.authenticated(s.handleChangePassword))
	mux.Handle("POST /api/totp/begin", s.authenticated(s.handleTOTPBegin))
	mux.Handle("POST /api/totp/confirm", s.authenticated(s.handleTOTPConfirm))
	mux.Handle("POST /api/totp/disable", s.authenticated(s.handleTOTPDisable))

	mux.Handle("GET /api/credentials/archived", s.authenticated(s.handleArchivedCredentials))
	mux.Handle("POST /api/credentials", s.authenticated(s.handleSaveCredential))
	mux.Handle("POST /api/credentials/toggle", s.authenticated(s.handleToggleCredential))
	mux.Handle("POST /api/credentials/archive", s.authenticated(s.handleArchiveCredential))
	mux.Handle("POST /api/credentials/restore", s.authenticated(s.handleRestoreCredential))
	mux.Handle("POST /api/credentials/move", s.authenticated(s.handleMoveCredential))
	mux.Handle("POST /api/credentials/reorder", s.authenticated(s.handleReorderCredentials))
	mux.Handle("POST /api/credentials/prefer", s.authenticated(s.handlePreferCredential))
	mux.Handle("POST /api/credentials/limits", s.authenticated(s.handleCredentialLimits))

	mux.Handle("POST /api/egress/mode", s.authenticated(s.handleSetEgressMode))
	mux.Handle("POST /api/egress/restart", s.authenticated(s.handleRestartTunnel))
	mux.Handle("POST /api/health/run", s.authenticated(s.handleRunHealth))
	mux.Handle("POST /api/captive/login", s.authenticated(s.handleCaptiveLogin))
	mux.Handle("POST /api/uplink/select", s.authenticated(s.handleSelectUplink))
	mux.Handle("POST /api/clients/label", s.authenticated(s.handleLabelClient))
	mux.Handle("POST /api/clients/block", s.authenticated(s.handleBlockClient))
	mux.Handle("POST /api/clients/limits", s.authenticated(s.handleClientLimits))
	mux.Handle("POST /api/clients/rates", s.authenticated(s.handleClientRates))

	// --- static UI ---
	mux.Handle("GET /", s.staticHandler(assets))

	var handler http.Handler = mux
	handler = noStore(handler)
	handler = s.securityHeaders(handler)
	handler = recoverPanic(s.log, handler)
	return handler, nil
}

// adminPrefix is where the operator's dashboard lives.
//
// It moved off "/" when the file browser took the front page. The two are
// separate compiled bundles rather than one application behind a route, so
// that a visitor reading a file list never downloads the charting, streaming,
// and command-palette code they will never run.
const adminPrefix = "/admin"

// shellFor picks which compiled page answers a path.
//
// browsing says whether the file browser is configured. When it is not, "/" is
// the console again: serving the browse page with no endpoints behind it would
// give a visitor a spinner that never resolves, and an operator a front page
// that looks broken. This is also what makes the upgrade safe — the new
// binaries install before the configuration that enables the browser reaches
// the router, and in that window the console is simply where it always was.
func shellFor(path string, browsing bool) string {
	if !browsing {
		return "admin.html"
	}
	if path == adminPrefix || strings.HasPrefix(path, adminPrefix+"/") {
		return "admin.html"
	}
	return "index.html"
}

// brandAsset names the unhashed files both pages reference from their <head>:
// the favicon, the touch icon, and the image a link preview shows.
var brandAsset = map[string]bool{
	"logo.svg":     true,
	"icon-180.png": true,
	"og.png":       true,
}

// staticHandler serves the compiled pages.
func (s *Server) staticHandler(assets fs.FS) http.Handler {
	fileServer := http.FileServerFS(assets)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")

		// Never serve a shell as though it were an asset: "/admin.html" must
		// not be a second, unversioned name for the dashboard, because a
		// bookmark of it would survive a rename of the route it belongs to.
		// The root is a route too, and goes through the same decision, so that
		// disabling the browser puts the console back on the front page.
		isShell := path == "" || path == "index.html" || path == "admin.html"

		if _, err := fs.Stat(assets, path); err != nil || isShell {
			// Both pages are single-page apps: unknown paths are routes they
			// handle themselves, so serve the right shell rather than a 404.
			// API paths are excluded because a mistyped endpoint returning
			// HTML is a confusing way to learn about a typo.
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, http.StatusNotFound, "not_found", "no such endpoint")
				return
			}
			serveShell(w, r, assets, shellFor(r.URL.Path, s.browser != nil))
			return
		}

		// Hashed asset filenames are safe to cache hard; everything else is
		// re-fetched, which matters because index.html names the current
		// bundle and a stale one would load a bundle that no longer exists.
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}

		// The brand files carry no hash, so they cannot be immutable — but the
		// favicon is fetched again on every page a visitor opens, and over the
		// relay that is a wasted round trip a day's worth of times. A day of
		// cache costs a day's delay on the only occasion it is ever wrong.
		if brandAsset[path] {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}

		if servePrecompressed(w, r, assets, path) {
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}

// precompressed lists the encodings the build produces, best first.
//
// Brotli is meaningfully smaller than gzip on JavaScript — enough to matter
// when the bytes are leaving over a campus uplink — and every browser that can
// reach this console over TLS supports it.
var precompressed = []struct{ encoding, suffix string }{
	{"br", ".br"},
	{"gzip", ".gz"},
}

// servePrecompressed hands out the .br or .gz built beside an asset.
//
// The console's own event stream is compressed already; its static files were
// not, which meant the largest thing this router serves went out verbatim. The
// files are compressed once at build time rather than per request, because the
// Pi is busy doing tunnel crypto and these bytes are identical between deploys.
//
// Returns false when there is nothing precompressed to serve, leaving the
// caller to send the file as it is.
func servePrecompressed(w http.ResponseWriter, r *http.Request, assets fs.FS, path string) bool {
	identity, err := fs.Stat(assets, path)
	if err != nil {
		return false
	}

	available := map[string]bool{"identity": true}
	for _, candidate := range precompressed {
		if info, statErr := fs.Stat(assets, path+candidate.suffix); statErr == nil && info.Size() < identity.Size() {
			available[candidate.encoding] = true
		}
	}
	if available["br"] || available["gzip"] {
		addVary(w.Header(), "Accept-Encoding")
	}
	encoding, acceptable := negotiateEncoding(r.Header.Get("Accept-Encoding"), available)
	if !acceptable {
		http.Error(w, "no acceptable response encoding", http.StatusNotAcceptable)
		return true
	}
	if encoding == "identity" {
		return false
	}

	var suffix string
	for _, candidate := range precompressed {
		if candidate.encoding == encoding {
			suffix = candidate.suffix
			break
		}
	}
	file, err := assets.Open(path + suffix)
	if err != nil {
		return false
	}
	defer file.Close()

	seeker, ok := file.(io.ReadSeeker)
	if !ok {
		return false
	}

	header := w.Header()
	// The compressed file has no useful extension of its own, so the type
	// has to come from the name the client actually asked for.
	if contentType := mime.TypeByExtension(pathpkg.Ext(path)); contentType != "" {
		header.Set("Content-Type", contentType)
	}
	header.Set("Content-Encoding", encoding)
	header.Del("Content-Length")

	http.ServeContent(w, r, path+suffix, time.Time{}, seeker)
	return true
}

func serveShell(w http.ResponseWriter, r *http.Request, assets fs.FS, name string) {
	identity, err := fs.ReadFile(assets, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "that page is unavailable")
		return
	}

	type shellRepresentation struct {
		body []byte
		etag string
	}
	representations := map[string]shellRepresentation{
		"identity": {body: identity, etag: strongETag(identity)},
	}
	for _, candidate := range precompressed {
		body, readErr := fs.ReadFile(assets, name+candidate.suffix)
		if readErr == nil && len(body) < len(identity) {
			representations[candidate.encoding] = shellRepresentation{body: body, etag: strongETag(body)}
		}
	}

	header := w.Header()
	header.Set("Cache-Control", "no-cache")
	header.Set("Content-Type", "text/html; charset=utf-8")
	if len(representations) > 1 {
		addVary(header, "Accept-Encoding")
	}
	available := make(map[string]bool, len(representations))
	for encoding := range representations {
		available[encoding] = true
	}
	encoding, acceptable := negotiateEncoding(r.Header.Get("Accept-Encoding"), available)
	if !acceptable {
		http.Error(w, "no acceptable response encoding", http.StatusNotAcceptable)
		return
	}
	representation := representations[encoding]
	header.Set("ETag", representation.etag)
	if encoding != "identity" {
		header.Set("Content-Encoding", encoding)
	} else {
		header.Del("Content-Encoding")
	}
	if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, representation.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeBufferedResponse(w, r, http.StatusOK, representation.body)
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
	return checkRequestOrigin(r)
}

func checkRequestOrigin(r *http.Request) bool {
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
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return parsed.User == nil && parsed.Scheme == scheme && parsed.Host == r.Host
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
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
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
