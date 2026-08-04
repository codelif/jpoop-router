package web

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"testing/fstest"
)

// testAssets mirrors what the build emits: two shells, a hashed asset, and the
// precompressed twin of each thing worth compressing.
func testAssets() fstest.MapFS {
	return fstest.MapFS{
		"index.html":                {Data: []byte("<!doctype html>browse")},
		"index.html.br":             {Data: []byte("brotli-browse-shell")},
		"index.html.gz":             {Data: []byte("gzip-browse-shell")},
		"admin.html":                {Data: []byte("<!doctype html>admin")},
		"admin.html.br":             {Data: []byte("brotli-admin-shell")},
		"assets/index-abc123.js":    {Data: []byte("console.log('browse')")},
		"assets/index-abc123.js.br": {Data: []byte("brotli-browse-js")},
		"assets/index-abc123.js.gz": {Data: []byte("gzip-browse-js")},
		"assets/plain-def456.css":   {Data: []byte("body{}")},
		"download-worker.js":        {Data: []byte("self.addEventListener('fetch',()=>{})")},
	}
}

func newStaticServer(t *testing.T) http.Handler {
	t.Helper()
	// A server with a browser configured; "/" is the file browser.
	server := &Server{log: discardLogger(), browser: &Browser{}}
	return server.staticHandler(testAssets())
}

func get(t *testing.T, handler http.Handler, path, encoding string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if encoding != "" {
		request.Header.Set("Accept-Encoding", encoding)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestStaticServesTheRightShell(t *testing.T) {
	handler := newStaticServer(t)

	cases := []struct {
		path string
		want string
	}{
		// The file browser took the front page.
		{"/", "browse"},
		{"/Coursework/Semester-3", "browse"},
		{"/anything", "browse"},
		// The dashboard moved here and keeps its own hash routes below it.
		{"/admin", "admin"},
		{"/admin/", "admin"},
		{"/admin/account", "admin"},
		// A near miss is not the dashboard.
		{"/administrative", "browse"},
	}

	for _, testCase := range cases {
		recorder := get(t, handler, testCase.path, "")
		if recorder.Code != http.StatusOK {
			t.Errorf("%s returned %d", testCase.path, recorder.Code)
			continue
		}
		if !strings.Contains(recorder.Body.String(), testCase.want) {
			t.Errorf("%s served %q, want the %s shell",
				testCase.path, recorder.Body.String(), testCase.want)
		}
		if contentType := recorder.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
			t.Errorf("%s served Content-Type %q", testCase.path, contentType)
		}
	}
}

func TestStaticFallsBackToTheConsoleWhenBrowsingIsOff(t *testing.T) {
	// Two reasons this must hold. A site that never enables the browser should
	// find the console where it has always been, and during an upgrade the new
	// binaries are installed before the configuration that enables the browser
	// reaches the router — serving the browse page in that window would give
	// visitors a spinner with no endpoints behind it.
	server := &Server{log: discardLogger()}
	handler := server.staticHandler(testAssets())

	for _, path := range []string{"/", "/anything", "/admin"} {
		recorder := get(t, handler, path, "")
		if !strings.Contains(recorder.Body.String(), "admin") {
			t.Errorf("%s served %q with browsing off, want the console",
				path, recorder.Body.String())
		}
	}
}

func TestStaticDoesNotServeShellsAsAssets(t *testing.T) {
	// "/admin.html" must not become a second, unversioned name for the
	// dashboard: a bookmark of it would outlive any rename of /admin.
	handler := newStaticServer(t)

	recorder := get(t, handler, "/admin.html", "")
	if !strings.Contains(recorder.Body.String(), "browse") {
		t.Fatalf("/admin.html served %q, want the browse shell via the fallback",
			recorder.Body.String())
	}
}

func TestStaticPrefersPrecompressed(t *testing.T) {
	handler := newStaticServer(t)

	cases := []struct {
		name     string
		accept   string
		want     string
		encoding string
	}{
		// Brotli first: meaningfully smaller than gzip on JavaScript, and the
		// bytes are leaving over a metered uplink.
		{"brotli preferred", "br, gzip", "brotli-browse-js", "br"},
		{"gzip when brotli is absent", "gzip", "gzip-browse-js", "gzip"},
		{"wildcard", "*", "brotli-browse-js", "br"},
		{"none offered", "", "console.log('browse')", ""},
		{"identity only", "identity", "console.log('browse')", ""},
		// A refusal must be honoured, or the client gets bytes it cannot read.
		{"brotli refused", "br;q=0, gzip", "gzip-browse-js", "gzip"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := get(t, handler, "/assets/index-abc123.js", testCase.accept)
			if body := recorder.Body.String(); body != testCase.want {
				t.Fatalf("body = %q, want %q", body, testCase.want)
			}
			if got := recorder.Header().Get("Content-Encoding"); got != testCase.encoding {
				t.Fatalf("Content-Encoding = %q, want %q", got, testCase.encoding)
			}
			// The type has to come from the name the client asked for; the
			// compressed file's own extension says nothing useful.
			if contentType := recorder.Header().Get("Content-Type"); !strings.Contains(contentType, "javascript") {
				t.Fatalf("Content-Type = %q, want a JavaScript type", contentType)
			}
			if testCase.encoding != "" {
				if vary := recorder.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
					t.Fatalf("Vary = %q, want it to name Accept-Encoding", vary)
				}
			}
		})
	}
}

func TestStaticFallsBackWhenNothingIsPrecompressed(t *testing.T) {
	handler := newStaticServer(t)

	recorder := get(t, handler, "/assets/plain-def456.css", "br, gzip")
	if recorder.Body.String() != "body{}" {
		t.Fatalf("body = %q", recorder.Body.String())
	}
	if encoding := recorder.Header().Get("Content-Encoding"); encoding != "" {
		t.Fatalf("Content-Encoding = %q on an uncompressed asset", encoding)
	}
}

func TestStaticCachesHashedAssetsHard(t *testing.T) {
	handler := newStaticServer(t)

	hashed := get(t, handler, "/assets/index-abc123.js", "br")
	if cache := hashed.Header().Get("Cache-Control"); !strings.Contains(cache, "immutable") {
		t.Fatalf("hashed asset Cache-Control = %q", cache)
	}

	// The shell names the current bundle, so it must never be cached hard: a
	// stale one would load a bundle that no longer exists.
	shell := get(t, handler, "/", "br")
	if cache := shell.Header().Get("Cache-Control"); cache != "no-cache" {
		t.Fatalf("shell Cache-Control = %q, want no-cache", cache)
	}
}

func TestShellETagsAreRepresentationSpecificAndRevalidate(t *testing.T) {
	handler := newStaticServer(t)
	identity := get(t, handler, "/", "identity")
	brotliResponse := get(t, handler, "/", "br")
	if identity.Header().Get("ETag") == "" || brotliResponse.Header().Get("ETag") == "" {
		t.Fatal("a shell representation has no ETag")
	}
	if identity.Header().Get("ETag") == brotliResponse.Header().Get("ETag") {
		t.Fatal("shell representations share an ETag")
	}
	if vary := identity.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("identity Vary = %q", vary)
	}

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept-Encoding", "br")
	request.Header.Set("If-None-Match", brotliResponse.Header().Get("ETag"))
	revalidated := httptest.NewRecorder()
	handler.ServeHTTP(revalidated, request)
	if revalidated.Code != http.StatusNotModified || revalidated.Body.Len() != 0 {
		t.Fatalf("revalidation = %d with %d bytes", revalidated.Code, revalidated.Body.Len())
	}
	if revalidated.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("304 Content-Encoding = %q", revalidated.Header().Get("Content-Encoding"))
	}
}

func TestStaticStillJSONsUnknownAPIPaths(t *testing.T) {
	// A mistyped endpoint returning HTML is a confusing way to learn about a
	// typo.
	handler := newStaticServer(t)

	recorder := get(t, handler, "/api/nope", "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
	if !strings.Contains(recorder.Header().Get("Content-Type"), "json") {
		t.Fatalf("Content-Type = %q, want JSON", recorder.Header().Get("Content-Type"))
	}
}

func TestStaticServesDownloadWorkerWithNarrowUncachedScope(t *testing.T) {
	handler := newStaticServer(t)
	recorder := get(t, handler, "/download-worker.js", "")

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if contentType := recorder.Header().Get("Content-Type"); !strings.Contains(contentType, "javascript") {
		t.Fatalf("Content-Type = %q, want JavaScript", contentType)
	}
	if cache := recorder.Header().Get("Cache-Control"); !strings.Contains(cache, "no-store") {
		t.Fatalf("Cache-Control = %q, want no-store", cache)
	}
	if scope := recorder.Header().Get("Service-Worker-Allowed"); scope != "/_download/" {
		t.Fatalf("Service-Worker-Allowed = %q, want /_download/", scope)
	}
}

func TestMissingDownloadWorkerDoesNotFallThroughToHTML(t *testing.T) {
	assets := testAssets()
	delete(assets, "download-worker.js")
	server := &Server{log: discardLogger(), browser: &Browser{}}
	recorder := get(t, server.staticHandler(assets), "/download-worker.js", "")

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), "<!doctype html>") {
		t.Fatalf("missing worker fell through to HTML: %q", recorder.Body.String())
	}
}

func TestSecurityHeadersAllowOnlySelfWorkers(t *testing.T) {
	server := &Server{}
	handler := server.securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	recorder := get(t, handler, "/", "")

	policy := recorder.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "worker-src 'self'") {
		t.Fatalf("Content-Security-Policy = %q, want worker-src 'self'", policy)
	}
}

func TestSecurityHeadersAllowFontCDNOnlyForSocketClassifiedRelay(t *testing.T) {
	server := &Server{source: sourceClassifier{
		lan:  netip.MustParsePrefix("192.168.50.0/24"),
		self: netip.MustParseAddr("192.168.50.1"),
	}}
	handler := server.securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	request := httptest.NewRequest(http.MethodGet, "https://router.jpoop.in/", nil)
	request.RemoteAddr = "192.168.50.42:5000"
	request.Header.Set("X-Forwarded-For", "127.0.0.1")
	lan := httptest.NewRecorder()
	handler.ServeHTTP(lan, request)
	if policy := lan.Header().Get("Content-Security-Policy"); strings.Contains(policy, "cdn.jsdelivr.net") {
		t.Fatalf("LAN policy allows the CDN: %q", policy)
	}

	request = httptest.NewRequest(http.MethodGet, "https://192.168.50.1/", nil)
	request.RemoteAddr = "192.168.50.1:5000"
	request.Header.Set("X-Forwarded-For", "192.168.50.42")
	relayed := httptest.NewRecorder()
	handler.ServeHTTP(relayed, request)
	policy := relayed.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "font-src 'self' https://cdn.jsdelivr.net") {
		t.Fatalf("relay policy = %q", policy)
	}
	if strings.Count(policy, "https://cdn.jsdelivr.net") != 1 {
		t.Fatalf("CDN escaped font-src: %q", policy)
	}
	if referrer := relayed.Header().Get("Referrer-Policy"); referrer != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q", referrer)
	}
}
