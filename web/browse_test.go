package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/internal/smb"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestBrowser builds a browser over the development tree, with the router's
// account already in hand so no daemon is needed.
func newTestBrowser(t *testing.T) *Browser {
	t.Helper()

	cfg := &config.Config{}
	cfg.Fileserver = config.FileserverConfig{
		Enabled: true,
		Default: "fileserver2",
		Account: "2401030223",
		Driver:  config.FileserverDriverMemory,
		Hosts: []config.FileserverHost{
			{ID: "fileserver2", Label: "fileserver2", Auth: config.FileserverAuthRouter},
			{ID: "fileserver", Label: "fileserver", Auth: config.FileserverAuthUser},
		},
	}
	cfg.Downstream.CIDR = "192.168.50.1/24"
	// Validate resolves the prefix the relayed/LAN split depends on.
	if err := cfg.Validate(); err != nil {
		// The rest of the minimal config is absent; only the prefix matters
		// here, and Validate sets it before reporting the other problems.
		_ = err
	}

	browser, err := NewBrowser(cfg, ipc.NewClient(t.TempDir()+"/absent.sock"), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	browser.account = smb.Credential{Username: "2401030223", Password: "campus"}
	browser.accountFetched = time.Now()
	t.Cleanup(func() { browser.backend.Close() })
	return browser
}

func browseGet(t *testing.T, browser *Browser, path string, query url.Values, headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path+"?"+query.Encode(), nil)
	request.RemoteAddr = "192.168.50.42:51000"
	for key, values := range headers {
		request.Header[key] = values
	}
	recorder := httptest.NewRecorder()

	switch {
	case strings.HasSuffix(path, "/list"):
		browser.handleBrowseList(recorder, request)
	case strings.HasSuffix(path, "/file"):
		browser.handleBrowseFile(recorder, request)
	case strings.HasSuffix(path, "/hosts"):
		browser.handleBrowseHosts(recorder, request)
	default:
		t.Fatalf("no handler for %s", path)
	}
	return recorder
}

func TestBrowseListRejectsTraversal(t *testing.T) {
	browser := newTestBrowser(t)

	// The SMB client normalises separators without resolving `..`, so a path
	// that reaches it is sent to the server verbatim. These must die here.
	for _, path := range []string{
		"Coursework/../../etc/passwd",
		`Coursework\..\..\Windows`,
		"Coursework/./../../root",
		"Coursework/\x00",
		"Coursework/*",
		"Coursework/file.txt:stream",
	} {
		recorder := browseGet(t, browser, "/api/browse/list",
			url.Values{"path": {path}}, nil)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("path %q returned %d, want 400", path, recorder.Code)
		}
		var body apiError
		json.Unmarshal(recorder.Body.Bytes(), &body)
		if body.Code != smb.CodeInvalidPath {
			t.Errorf("path %q returned code %q", path, body.Code)
		}
	}
}

func TestBrowseListRejectsUnknownHosts(t *testing.T) {
	browser := newTestBrowser(t)

	// The host list is closed. Nothing anywhere takes an address, because a
	// browser that accepts one is a proxy into the campus network.
	for _, host := range []string{"fileserver3", "172.16.70.9", "evil.example.com", "../fileserver2"} {
		recorder := browseGet(t, browser, "/api/browse/list",
			url.Values{"host": {host}}, nil)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("host %q returned %d, want 404", host, recorder.Code)
		}
	}
}

func TestBrowseListReturnsSizesAndDates(t *testing.T) {
	browser := newTestBrowser(t)

	recorder := browseGet(t, browser, "/api/browse/list",
		url.Values{"path": {"Coursework/Semester-3"}}, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body)
	}

	var body struct {
		Entries []smb.Entry `json:"entries"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}

	var checked bool
	for _, entry := range body.Entries {
		if entry.Dir {
			continue
		}
		// The whole point of the listing: a name is not enough.
		if entry.Size <= 0 {
			t.Errorf("%s has no size", entry.Name)
		}
		if entry.MTime <= 0 {
			t.Errorf("%s has no modification date", entry.Name)
		}
		checked = true
	}
	if !checked {
		t.Fatal("no files in the listing to check")
	}
}

func TestBrowseListRevalidatesWithETag(t *testing.T) {
	browser := newTestBrowser(t)
	query := url.Values{"path": {"Coursework"}}

	first := browseGet(t, browser, "/api/browse/list", query, nil)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag on a listing")
	}
	// no-store would forbid the browser from keeping the response at all,
	// which makes the ETag useless; no-cache keeps it and revalidates.
	if cache := first.Header().Get("Cache-Control"); !strings.Contains(cache, "no-cache") {
		t.Fatalf("Cache-Control = %q, want no-cache so revalidation can happen", cache)
	}

	headers := http.Header{"If-None-Match": {etag}}
	second := browseGet(t, browser, "/api/browse/list", query, headers)
	if second.Code != http.StatusNotModified {
		t.Fatalf("revalidation returned %d, want 304", second.Code)
	}
	if second.Body.Len() != 0 {
		t.Fatalf("a 304 carried %d bytes", second.Body.Len())
	}

	// The wildcard and the list form both appear in the wild.
	for _, header := range []string{"*", `W/` + etag, `"other", ` + etag} {
		recorder := browseGet(t, browser, "/api/browse/list", query,
			http.Header{"If-None-Match": {header}})
		if recorder.Code != http.StatusNotModified {
			t.Errorf("If-None-Match %q returned %d, want 304", header, recorder.Code)
		}
	}

	// A different directory must not match the first one's tag.
	other := browseGet(t, browser, "/api/browse/list",
		url.Values{"path": {"Software"}}, headers)
	if other.Code == http.StatusNotModified {
		t.Fatal("a different listing matched the wrong ETag")
	}
}

func TestPublicBrowseListingsNegotiateCachedRepresentations(t *testing.T) {
	browser := newTestBrowser(t)
	query := url.Values{"path": {"Coursework/Semester-3"}}

	identity := browseGet(t, browser, "/api/browse/list", query, nil)
	brotliResponse := browseGet(t, browser, "/api/browse/list", query,
		http.Header{"Accept-Encoding": {"br"}})
	if brotliResponse.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("Content-Encoding = %q", brotliResponse.Header().Get("Content-Encoding"))
	}
	if got := decodeResponseBody(t, brotliResponse); !bytes.Equal(got, identity.Body.Bytes()) {
		t.Fatal("compressed listing changed its decoded JSON")
	}
	if identity.Header().Get("ETag") == brotliResponse.Header().Get("ETag") {
		t.Fatal("identity and Brotli listings share a strong ETag")
	}
	for _, name := range []string{"Cookie", "Accept-Encoding"} {
		if vary := brotliResponse.Header().Get("Vary"); !strings.Contains(vary, name) {
			t.Fatalf("Vary = %q, want %s", vary, name)
		}
	}
	if cache := brotliResponse.Header().Get("Cache-Control"); !strings.Contains(cache, "public") {
		t.Fatalf("Cache-Control = %q", cache)
	}

	matched := browseGet(t, browser, "/api/browse/list", query, http.Header{
		"Accept-Encoding": {"br"},
		"If-None-Match":   {brotliResponse.Header().Get("ETag")},
	})
	if matched.Code != http.StatusNotModified || matched.Body.Len() != 0 {
		t.Fatalf("Brotli revalidation = %d with %d bytes", matched.Code, matched.Body.Len())
	}
	wrongRepresentation := browseGet(t, browser, "/api/browse/list", query,
		http.Header{"If-None-Match": {brotliResponse.Header().Get("ETag")}})
	if wrongRepresentation.Code == http.StatusNotModified {
		t.Fatal("Brotli ETag matched the identity representation")
	}
}

func TestUserBrowseListingsRemainPrivateIdentity(t *testing.T) {
	browser := newTestBrowser(t)
	memory := browser.backend.(*smb.Memory)
	token, err := browser.sessions.Create("fileserver", smb.Credential{Username: "visitor", Password: memory.Password})
	if err != nil {
		t.Fatal(err)
	}
	response := browseGet(t, browser, "/api/browse/list", url.Values{"host": {"fileserver"}}, http.Header{
		"Cookie":          {browseCookie + "=" + token},
		"Accept-Encoding": {"br"},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("status %d: %s", response.Code, response.Body)
	}
	if encoding := response.Header().Get("Content-Encoding"); encoding != "" {
		t.Fatalf("Content-Encoding = %q", encoding)
	}
	if vary := response.Header().Get("Vary"); vary != "Cookie" {
		t.Fatalf("Vary = %q, want Cookie only", vary)
	}
	if cache := response.Header().Get("Cache-Control"); !strings.Contains(cache, "private") {
		t.Fatalf("Cache-Control = %q", cache)
	}
}

func TestBrowseDeniedFolderSaysWhy(t *testing.T) {
	browser := newTestBrowser(t)

	recorder := browseGet(t, browser, "/api/browse/list",
		url.Values{"path": {"Coursework/Faculty-only"}}, nil)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", recorder.Code)
	}

	var body apiError
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != smb.CodeDenied {
		t.Fatalf("code = %q, want %q", body.Code, smb.CodeDenied)
	}
	if body.Message == "" {
		t.Fatal("the refusal said nothing at all")
	}
	// And says it without naming the account. This host is browsed with the
	// router's own credential, the page has no login, and the hostname answers
	// to the internet — so naming it would publish a campus enrolment number
	// to anyone who clicked a locked folder.
	if strings.Contains(body.Message, "2401030223") {
		t.Fatalf("the refusal published the router's account: %q", body.Message)
	}
}

func TestBrowseDeniedFileAlsoKeepsTheAccountBack(t *testing.T) {
	// A refused download takes a different path through the SMB client than a
	// refused folder — a share mount rather than a directory read — and that
	// path had its own copy of the account name.
	browser := newTestBrowser(t)

	recorder := browseGet(t, browser, "/api/browse/file",
		url.Values{"path": {"Coursework/Marks-2026.xlsx"}}, nil)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), "2401030223") {
		t.Fatalf("the refusal published the router's account: %s", recorder.Body)
	}
}

func TestBrowseFileServesRanges(t *testing.T) {
	browser := newTestBrowser(t)
	query := url.Values{"path": {"Coursework/Semester-3/syllabus.pdf"}}

	whole := browseGet(t, browser, "/api/browse/file", query, nil)
	if whole.Code != http.StatusOK {
		t.Fatalf("status %d: %s", whole.Code, whole.Body)
	}
	if whole.Header().Get("Accept-Ranges") != "bytes" {
		t.Error("ranges are not advertised")
	}
	if disposition := whole.Header().Get("Content-Disposition"); !strings.Contains(disposition, "syllabus.pdf") {
		t.Errorf("Content-Disposition = %q", disposition)
	}

	// The reason this matters: an interrupted 350 MB download over a campus
	// link must resume, not restart.
	partial := browseGet(t, browser, "/api/browse/file", query,
		http.Header{"Range": {"bytes=100-199"}})
	if partial.Code != http.StatusPartialContent {
		t.Fatalf("a ranged request returned %d, want 206", partial.Code)
	}
	if got := partial.Body.Len(); got != 100 {
		t.Fatalf("a 100-byte range returned %d bytes", got)
	}
	if contentRange := partial.Header().Get("Content-Range"); !strings.HasPrefix(contentRange, "bytes 100-199/") {
		t.Fatalf("Content-Range = %q", contentRange)
	}
}

func TestBrowseFileRefusesDirectories(t *testing.T) {
	browser := newTestBrowser(t)

	for _, path := range []string{"", "Coursework", "Coursework/Semester-3"} {
		recorder := browseGet(t, browser, "/api/browse/file",
			url.Values{"path": {path}}, nil)
		if recorder.Code == http.StatusOK {
			t.Errorf("path %q was served as a file", path)
		}
	}
}

func TestBrowseUserHostNeedsCredentials(t *testing.T) {
	browser := newTestBrowser(t)

	recorder := browseGet(t, browser, "/api/browse/list",
		url.Values{"host": {"fileserver"}}, nil)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", recorder.Code)
	}
	var body apiError
	json.Unmarshal(recorder.Body.Bytes(), &body)
	if body.Code != "needs_credentials" {
		t.Fatalf("code = %q", body.Code)
	}
}

func TestBrowseSignInHoldsCredentialsInMemoryOnly(t *testing.T) {
	browser := newTestBrowser(t)
	memory := browser.backend.(*smb.Memory)

	signIn := func(username, password string) *httptest.ResponseRecorder {
		body := `{"host":"fileserver","username":"` + username +
			`","password":"` + password + `"}`
		request := httptest.NewRequest(http.MethodPost, "/api/browse/session",
			strings.NewReader(body))
		request.RemoteAddr = "192.168.50.42:51000"
		recorder := httptest.NewRecorder()
		browser.handleBrowseSignIn(recorder, request)
		return recorder
	}

	// A wrong password is reported now, not on the visitor's next click.
	if rejected := signIn("someone", "wrong"); rejected.Code != http.StatusUnauthorized {
		t.Fatalf("a bad password returned %d, want 401", rejected.Code)
	}

	accepted := signIn("someone", memory.Password)
	if accepted.Code != http.StatusOK {
		t.Fatalf("sign-in returned %d: %s", accepted.Code, accepted.Body)
	}

	var cookie *http.Cookie
	for _, candidate := range accepted.Result().Cookies() {
		if candidate.Name == browseCookie {
			cookie = candidate
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie was set")
	}
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("the session cookie is not locked down: %+v", cookie)
	}
	// A session-scoped cookie dies with the browser, which is where the
	// credential it points at lives.
	if !cookie.Expires.IsZero() || cookie.MaxAge > 0 {
		t.Errorf("the session cookie outlives the browser session: %+v", cookie)
	}
	// The cookie is a lookup token, not the credential.
	if strings.Contains(cookie.Value, "someone") || strings.Contains(cookie.Value, memory.Password) {
		t.Fatal("the cookie carries the credential itself")
	}
	// And what is held server-side is keyed by a hash of it, so leaking the
	// keys does not yield replayable cookies.
	for key := range browser.sessions.sessions {
		if key == cookie.Value {
			t.Fatal("the session is keyed by the raw token")
		}
	}

	// Now the host is browsable.
	request := httptest.NewRequest(http.MethodGet, "/api/browse/list?host=fileserver", nil)
	request.RemoteAddr = "192.168.50.42:51000"
	request.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	browser.handleBrowseList(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("browsing after sign-in returned %d: %s", recorder.Code, recorder.Body)
	}

	// Signing out forgets it immediately.
	out := httptest.NewRequest(http.MethodDelete, "/api/browse/session", nil)
	out.AddCookie(cookie)
	outRecorder := httptest.NewRecorder()
	browser.handleBrowseSignOut(outRecorder, out)
	if browser.sessions.Count() != 0 {
		t.Fatal("signing out left the credential behind")
	}
}

func TestBrowseSessionIsBoundToItsHost(t *testing.T) {
	// A credential proved against one file server must not be offered to
	// another the visitor happens to switch to in the dropdown.
	sessions := newBrowseSessions(time.Minute, time.Hour, 16)
	token, err := sessions.Create("fileserver", smb.Credential{Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := sessions.Lookup(token, "fileserver"); !ok {
		t.Fatal("the session does not answer for its own host")
	}
	if _, ok := sessions.Lookup(token, "fileserver2"); ok {
		t.Fatal("the session answered for a different host")
	}
	if _, ok := sessions.Lookup("some-other-token", "fileserver"); ok {
		t.Fatal("an unknown token was accepted")
	}
}

func TestBrowseSessionExpires(t *testing.T) {
	sessions := newBrowseSessions(30*time.Minute, 2*time.Hour, 16)
	now := time.Now()
	sessions.now = func() time.Time { return now }

	token, _ := sessions.Create("fileserver", smb.Credential{Username: "u", Password: "p"})

	// Idle expiry.
	now = now.Add(31 * time.Minute)
	if _, ok := sessions.Lookup(token, "fileserver"); ok {
		t.Fatal("an idle session survived")
	}

	// Hard ceiling, despite continuous use.
	now = time.Now()
	sessions.now = func() time.Time { return now }
	fresh, _ := sessions.Create("fileserver", smb.Credential{Username: "u", Password: "p"})
	for range 10 {
		now = now.Add(15 * time.Minute)
		sessions.Lookup(fresh, "fileserver")
	}
	if _, ok := sessions.Lookup(fresh, "fileserver"); ok {
		t.Fatal("an actively used session outlived the hard ceiling")
	}

	sessions.Sweep()
	if sessions.Count() != 0 {
		t.Fatalf("sweeping left %d sessions", sessions.Count())
	}
}

func TestSharedRelayClassifierUsesTheSourceAddress(t *testing.T) {
	browser := newTestBrowser(t)

	// The budget is the only thing between an open file browser and a month's
	// quota, so it must not be steerable by anything a client controls.
	cases := []struct {
		remote  string
		host    string
		forward string
		relayed bool
	}{
		{"192.168.50.42:5000", "192.168.50.1", "", false},
		// The relay opens its forward outward, so its ssh client dials the
		// console from the router itself: every request from the internet
		// arrives from the router's own address. Reading that as "on the LAN"
		// is what a plain prefix check does, and it meant the budget could
		// never bind on the only traffic it exists to bound.
		{"192.168.50.1:5000", "router.jpoop.in", "", true},
		{"192.168.50.1:5000", "192.168.50.1", "", true},
		{"127.0.0.1:5000", "router.jpoop.in", "", true},
		{"10.0.0.5:5000", "192.168.50.1", "", true},
		// A forwarding header claiming to be on the LAN must not make a
		// relayed request free.
		{"127.0.0.1:5000", "192.168.50.1", "192.168.50.9", true},
		{"garbage", "192.168.50.1", "", true},
	}

	for _, testCase := range cases {
		request := httptest.NewRequest(http.MethodGet, "https://"+testCase.host+"/api/browse/list", nil)
		request.RemoteAddr = testCase.remote
		if testCase.forward != "" {
			request.Header.Set("X-Forwarded-For", testCase.forward)
		}
		if got := browser.relayed(request); got != testCase.relayed {
			t.Errorf("relayed(%s, host %s) = %v, want %v",
				testCase.remote, testCase.host, got, testCase.relayed)
		}
	}
}

func TestBudgetRefusesRelayedDownloadsOnly(t *testing.T) {
	browser := newTestBrowser(t)
	browser.usage.budget = 1000
	browser.usage.Record("fileserver2", true, 2000, 0)

	query := url.Values{"path": {"Coursework/Semester-3/syllabus.pdf"}}

	// From the internet: refused, with a message that says what and when.
	relayed := httptest.NewRequest(http.MethodGet, "/api/browse/file?"+query.Encode(), nil)
	relayed.RemoteAddr = "127.0.0.1:5000"
	relayedRecorder := httptest.NewRecorder()
	browser.handleBrowseFile(relayedRecorder, relayed)
	if relayedRecorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("an over-budget relayed download returned %d, want 503", relayedRecorder.Code)
	}
	var body apiError
	json.Unmarshal(relayedRecorder.Body.Bytes(), &body)
	if !strings.Contains(body.Message, "local network are unaffected") {
		t.Errorf("the refusal does not explain the LAN exception: %q", body.Message)
	}

	// From the LAN: unaffected, because those bytes never cross the uplink and
	// refusing them protects a quota nobody is spending.
	lan := browseGet(t, browser, "/api/browse/file", query, nil)
	if lan.Code != http.StatusOK {
		t.Fatalf("a LAN download was refused with %d: %s", lan.Code, lan.Body)
	}
}

func TestUsageMeterCountsRelayedSeparately(t *testing.T) {
	meter := newUsageMeter(nil, 0)
	meter.Record("fileserver2", true, 500, 1)
	meter.Record("fileserver2", false, 9000, 1)

	used, _ := meter.Remaining()
	if used != 500 {
		t.Fatalf("relayed total = %d, want only the relayed bytes", used)
	}
	if meter.Exhausted(true) {
		t.Fatal("an unlimited budget reported itself exhausted")
	}

	meter.budget = 400
	if !meter.Exhausted(true) {
		t.Fatal("the budget did not bind on the relayed path")
	}
	if meter.Exhausted(false) {
		t.Fatal("the budget bound on the LAN path, which costs nothing")
	}
}

func TestUsageMeterRollsOverAtMidnight(t *testing.T) {
	meter := newUsageMeter(nil, 1000)
	now := time.Now()
	meter.now = func() time.Time { return now }
	meter.day = "2026-08-04"

	meter.Record("fileserver2", true, 2000, 1)
	if !meter.Exhausted(true) {
		t.Fatal("the budget did not bind")
	}

	now = now.Add(48 * time.Hour)
	if meter.Exhausted(true) {
		t.Fatal("the budget did not reset with the day")
	}
}

func TestCountingWriterReportsProgressively(t *testing.T) {
	// A download abandoned halfway must still count what it cost, which means
	// reporting as it goes rather than only at the end.
	var reported int64
	counter := &countingWriter{
		inner:  io.Discard.(interface{ Write([]byte) (int, error) }),
		report: func(bytes int64) { reported += bytes },
	}

	chunk := make([]byte, 1<<20)
	for range 6 {
		counter.Write(chunk)
	}
	if reported == 0 {
		t.Fatal("nothing was reported during a 6 MB transfer")
	}
	total := counter.Done()
	if total != 6<<20 || reported != total {
		t.Fatalf("counted %d, reported %d, want %d", total, reported, 6<<20)
	}
}

func TestContentDispositionSurvivesHostileNames(t *testing.T) {
	cases := []struct {
		name     string
		mustNot  string
		mustHave string
	}{
		{`report".pdf`, `report".pdf`, "filename*=UTF-8''"},
		// The danger in a name like this is the line break, not the words
		// after it: stripped from the ASCII fallback and percent-encoded in
		// the UTF-8 form, it can no longer start a header of its own.
		{"line\r\nInjected: yes", "\r\n", "%0D%0A"},
		{"résumé.pdf", "", "r%C3%A9sum%C3%A9.pdf"},
		{"notes-📚.pdf", "📚", "notes-%F0%9F%93%9A.pdf"},
		{`back\slash.txt`, `back\slash`, "filename*=UTF-8''"},
	}

	for _, testCase := range cases {
		header := contentDisposition(testCase.name)
		if testCase.mustNot != "" && strings.Contains(header, testCase.mustNot) {
			t.Errorf("%q produced %q, which still contains %q",
				testCase.name, header, testCase.mustNot)
		}
		if !strings.Contains(header, testCase.mustHave) {
			t.Errorf("%q produced %q, want it to contain %q",
				testCase.name, header, testCase.mustHave)
		}
		// A header value cannot contain a bare newline under any circumstance.
		if strings.ContainsAny(header, "\r\n") {
			t.Errorf("%q produced a header with a line break: %q", testCase.name, header)
		}
		fallback, _, _ := strings.Cut(header, "; filename*=")
		for _, value := range []byte(fallback) {
			if value < 0x20 || value > 0x7e {
				t.Errorf("%q produced non-printable ASCII fallback %q", testCase.name, fallback)
				break
			}
		}
	}
}

func TestTransferLimits(t *testing.T) {
	limits := newTransferLimits(2, 1)

	first, reason := limits.Acquire("a")
	if first == nil {
		t.Fatalf("the first slot was refused: %s", reason)
	}
	if _, reason := limits.Acquire("a"); reason == "" {
		t.Fatal("a second slot for the same source was allowed")
	}

	second, reason := limits.Acquire("b")
	if second == nil {
		t.Fatalf("a different source was refused: %s", reason)
	}
	if _, reason := limits.Acquire("c"); reason == "" {
		t.Fatal("the global cap did not bind")
	}

	first()
	first() // releasing twice must not corrupt the count
	if limits.InFlight() != 1 {
		t.Fatalf("in flight = %d after a double release, want 1", limits.InFlight())
	}
	if third, _ := limits.Acquire("c"); third == nil {
		t.Fatal("a freed slot was not reusable")
	}
}

func TestBrowseRateDelaysRatherThanRefusing(t *testing.T) {
	// Refusal cannot be the answer: every relayed request shares one source
	// address, so it would let one visitor lock out everyone behind the relay.
	rate := newBrowseRate(60, 2*time.Second)
	now := time.Now()
	rate.now = func() time.Time { return now }

	for range 60 {
		if delay := rate.Delay("one"); delay != 0 {
			t.Fatalf("a request inside the burst was delayed by %s", delay)
		}
	}
	delay := rate.Delay("one")
	if delay <= 0 {
		t.Fatal("an over-budget request was not delayed")
	}
	if delay > 2*time.Second {
		t.Fatalf("delay %s exceeds the ceiling", delay)
	}
	// A different source is unaffected.
	if delay := rate.Delay("two"); delay != 0 {
		t.Fatalf("an unrelated source was delayed by %s", delay)
	}
	// The allowance refills.
	now = now.Add(time.Minute)
	if delay := rate.Delay("one"); delay != 0 {
		t.Fatalf("the allowance did not refill: %s", delay)
	}
}

func TestListingCache(t *testing.T) {
	cache := newListingCache(time.Minute, 2)
	now := time.Now()
	cache.now = func() time.Time { return now }

	cache.Put("a", []byte("body-a"), false)
	if response, ok := cache.Get("a"); !ok || string(response.representations["identity"].body) != "body-a" {
		t.Fatalf("cache miss on a fresh entry: %#v %v", response, ok)
	}

	// Expiry.
	now = now.Add(2 * time.Minute)
	if _, ok := cache.Get("a"); ok {
		t.Fatal("an expired entry was served")
	}

	// Bounded: the map is keyed partly by paths a visitor supplies.
	now = time.Now()
	cache.Put("a", []byte("1"), false)
	cache.Put("b", []byte("2"), false)
	cache.Put("c", []byte("3"), false)
	if len(cache.entries) > 2 {
		t.Fatalf("the cache holds %d entries, want at most 2", len(cache.entries))
	}
}

func TestListingCacheKeyIncludesTheCredential(t *testing.T) {
	// Two visitors with different credentials see different things on the same
	// path, and one must never be served the other's listing.
	browser := newTestBrowser(t)
	memory := browser.backend.(*smb.Memory)

	first := smb.Credential{Username: "alice", Password: memory.Password}
	second := smb.Credential{Username: "bob", Password: memory.Password}
	if first.Fingerprint() == second.Fingerprint() {
		t.Fatal("two different credentials share a cache key")
	}
}

func TestShellRouting(t *testing.T) {
	cases := []struct{ path, want string }{
		{"/", "index.html"},
		{"/Coursework", "index.html"},
		{"/anything/else", "index.html"},
		{"/admin", "admin.html"},
		{"/admin/", "admin.html"},
		{"/admin/account", "admin.html"},
		// Not the dashboard: a prefix match on the string alone would send
		// this to the wrong page.
		{"/administrative", "index.html"},
		{"/admins", "index.html"},
	}
	for _, testCase := range cases {
		if got := shellFor(testCase.path, true); got != testCase.want {
			t.Errorf("shellFor(%q) = %q, want %q", testCase.path, got, testCase.want)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	cases := []struct {
		value int64
		want  string
	}{
		{0, "0 B"},
		{999, "999 B"},
		{1000, "1 kB"},
		{1_500_000, "1.5 MB"},
		{20_000_000_000, "20 GB"},
	}
	for _, testCase := range cases {
		if got := formatBytes(testCase.value); got != testCase.want {
			t.Errorf("formatBytes(%d) = %q, want %q", testCase.value, got, testCase.want)
		}
	}
}

func TestBrowseFileSurvivesTheOpenContext(t *testing.T) {
	// The bug this guards against: bounding the open with a timeout context and
	// cancelling it as soon as Open returned. That reads as careful, and it is
	// wrong — the SMB client ties the returned handle to the context that
	// opened it, so every subsequent read failed and the download 500'd after
	// the headers had already gone out.
	//
	// The memory backend now carries the context onto its handle the same way,
	// so this fails if the handler ever goes back to cancelling early.
	browser := newTestBrowser(t)
	query := url.Values{"path": {"Coursework/Semester-3/lecture-04.mp4"}}

	recorder := browseGet(t, browser, "/api/browse/file", query, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body)
	}
	if got := int64(recorder.Body.Len()); got != 356_745_216 {
		t.Fatalf("served %d bytes, want the whole file", got)
	}
}

func TestBrowseFileAbortsWhenTheClientGoesAway(t *testing.T) {
	// The other half: the handle must still be tied to the request, so a
	// visitor who closes the tab stops the router pulling bytes it is paying
	// for off the file server.
	browser := newTestBrowser(t)

	request := httptest.NewRequest(http.MethodGet,
		"/api/browse/file?path="+url.QueryEscape("Coursework/Semester-3/syllabus.pdf"), nil)
	request.RemoteAddr = "192.168.50.42:51000"
	ctx, cancel := context.WithCancel(request.Context())
	request = request.WithContext(ctx)
	cancel()

	recorder := httptest.NewRecorder()
	browser.handleBrowseFile(recorder, request)

	if recorder.Code == http.StatusOK {
		t.Fatal("a cancelled request was served a file")
	}
	// Nothing of the file itself: syllabus.pdf is over a megabyte, so anything
	// beyond a short error body means bytes were pulled off the file server for
	// a client that had already gone.
	if recorder.Body.Len() > 512 {
		t.Fatalf("a cancelled request was served %d bytes", recorder.Body.Len())
	}
}

func TestFeaturedRootHidesNothingItCannotReveal(t *testing.T) {
	// The root of a featured host shows the short list and says there is more;
	// asking for all of it runs the ordinary enumeration. The point of the
	// design is that nothing becomes unreachable, so both halves are asserted
	// together.
	browser := newTestBrowser(t)
	browser.cfg.Hosts[0].FeaturedShares = []string{"Coursework", "Software"}

	type listing struct {
		Entries []smb.Entry `json:"entries"`
		More    bool        `json:"more"`
	}

	read := func(query url.Values) listing {
		t.Helper()
		recorder := browseGet(t, browser, "/api/browse/list", query, nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status %d: %s", recorder.Code, recorder.Body)
		}
		var body listing
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	featured := read(url.Values{"path": {""}})
	if len(featured.Entries) != 2 || !featured.More {
		t.Fatalf("featured root: %d entries, more=%v", len(featured.Entries), featured.More)
	}

	full := read(url.Values{"path": {""}, "all": {"1"}})
	if len(full.Entries) <= len(featured.Entries) {
		t.Fatalf("show-all returned %d entries, featured had %d",
			len(full.Entries), len(featured.Entries))
	}
	if full.More {
		t.Error("the full list claimed there was more")
	}
}

func TestShowAllDoesNotShareTheFeaturedCacheEntry(t *testing.T) {
	// The two answers to the same path are different documents. A cache key or
	// an ETag that ignored `all` would serve three shares to somebody who asked
	// for every one of them, or the reverse — and the listing cache lives for
	// ten seconds, so it would be a common way to see it.
	browser := newTestBrowser(t)
	browser.cfg.Hosts[0].FeaturedShares = []string{"Coursework"}

	short := browseGet(t, browser, "/api/browse/list", url.Values{"path": {""}}, nil)
	full := browseGet(t, browser, "/api/browse/list", url.Values{"path": {""}, "all": {"1"}}, nil)

	if short.Body.String() == full.Body.String() {
		t.Fatal("show-all was answered from the featured cache entry")
	}
	if shortTag, fullTag := short.Header().Get("ETag"), full.Header().Get("ETag"); shortTag == fullTag {
		t.Fatalf("both listings carry ETag %s, so a revalidation crosses them", shortTag)
	}

	// And the featured answer is still the featured answer afterwards, rather
	// than having been overwritten by the fuller one.
	again := browseGet(t, browser, "/api/browse/list", url.Values{"path": {""}}, nil)
	if again.Body.String() != short.Body.String() {
		t.Fatal("the featured listing changed after a show-all request")
	}
}
