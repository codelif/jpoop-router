package captive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/codelif/pi-router/internal/config"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantOutcome Outcome
		wantMessage string
	}{
		{
			name: "quota message is classified",
			body: `<requestresponse>
				<status><![CDATA[LOGIN]]></status>
				<message><![CDATA[The data transfer limit has been exceeded.]]></message>
			</requestresponse>`,
			wantOutcome: OutcomeQuotaExceeded,
			wantMessage: "The data transfer limit has been exceeded.",
		},
		{
			name: "success status is classified",
			body: `<requestresponse>
				<status>LIVE</status>
				<message>You have successfully logged in</message>
			</requestresponse>`,
			wantOutcome: OutcomeAccepted,
		},
		{
			// A successful login routinely reports the account's remaining
			// allowance. Matching phrases before the status field would read
			// that as a quota failure and rotate away from a working account.
			name: "authoritative success wins over informational limit text",
			body: `<requestresponse>
				<status>LIVE</status>
				<message>Logged in; your data transfer limit has not been exceeded</message>
			</requestresponse>`,
			wantOutcome: OutcomeAccepted,
		},
		{
			name:        "invalid credentials are classified",
			body:        `<response><message>Invalid username or password</message></response>`,
			wantOutcome: OutcomeRejected,
		},
		{
			name:        "namespaced elements are still recognised",
			body:        `<ns:requestresponse xmlns:ns="urn:x"><ns:status>LIVE</ns:status></ns:requestresponse>`,
			wantOutcome: OutcomeAccepted,
		},
		{
			name:        "loginmessage is accepted as a message element",
			body:        `<r><status>FAIL</status><loginmessage>Your quota exceeded</loginmessage></r>`,
			wantOutcome: OutcomeQuotaExceeded,
			wantMessage: "Your quota exceeded",
		},
		{
			name:        "an html error page degrades to readable text",
			body:        `<html><body><h1>502 Bad Gateway</h1></body></html>`,
			wantOutcome: OutcomePortalError,
			wantMessage: "502 Bad Gateway",
		},
		{
			name:        "an unparseable body is not mistaken for success",
			body:        "\x00\x01 not xml at all",
			wantOutcome: OutcomePortalError,
		},
		{
			name:        "an empty body is a portal error",
			body:        "",
			wantOutcome: OutcomePortalError,
		},
		{
			name:        "an unrecognised status is a portal error, not a rejection",
			body:        `<r><status>PENDING</status><message>Please wait</message></r>`,
			wantOutcome: OutcomePortalError,
			wantMessage: "Please wait",
		},

		// The four cases below are the exact strings this deployment's gateway
		// has produced, copied out of the router's own event log. Every one of
		// them used to fall through to portal_error, which is why the console
		// could only ever say "portal error" about a perfectly diagnosable
		// account. They are the regression tests that matter.
		{
			name: "the gateway's own out-of-data wording is quota, not a portal error",
			body: `<requestresponse>
				<status><![CDATA[LOGIN]]></status>
				<message><![CDATA[Your data transfer has been exceeded, Please contact the administrator]]></message>
			</requestresponse>`,
			wantOutcome: OutcomeQuotaExceeded,
			wantMessage: "Your data transfer has been exceeded, Please contact the administrator",
		},
		{
			name: "the gateway's own concurrent-session wording is a session limit",
			body: `<requestresponse>
				<status><![CDATA[LOGIN]]></status>
				<message><![CDATA[Login failed. You have reached the maximum login limit.]]></message>
			</requestresponse>`,
			wantOutcome: OutcomeSessionLimit,
			wantMessage: "Login failed. You have reached the maximum login limit.",
		},
		{
			name: "the gateway's own time wording is an expired allowance",
			body: `<requestresponse>
				<status><![CDATA[LOGIN]]></status>
				<message><![CDATA[Periodic time over]]></message>
			</requestresponse>`,
			wantOutcome: OutcomeTimeExpired,
			wantMessage: "Periodic time over",
		},
		{
			name:        "a disabled account is not a wrong password",
			body:        `<r><status>LOGIN</status><message>Your account has been disabled. Please contact the administrator</message></r>`,
			wantOutcome: OutcomeAccountLocked,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Classify(tt.body)
			if got.Outcome != tt.wantOutcome {
				t.Errorf("outcome = %q, want %q (message %q)",
					got.Outcome, tt.wantOutcome, got.Message)
			}
			if tt.wantMessage != "" && got.Message != tt.wantMessage {
				t.Errorf("message = %q, want %q", got.Message, tt.wantMessage)
			}
			if got.Message == "" {
				t.Error("a result should always carry some message")
			}
		})
	}
}

func TestOutcomeTerminal(t *testing.T) {
	// Terminal outcomes are verdicts about the account and mean "move on".
	// Non-terminal ones mean "the same account may still work".
	for outcome, want := range map[Outcome]bool{
		OutcomeRejected:      true,
		OutcomeQuotaExceeded: true,
		OutcomeTimeExpired:   true,
		OutcomeAccountLocked: true,
		OutcomeNetworkError:  false,
		OutcomePortalError:   false,
		OutcomeAccepted:      false,
		// An account signed in on another device is not a verdict on the
		// account: it will work again the moment that device signs out.
		OutcomeSessionLimit: false,
	} {
		if got := outcome.Terminal(); got != want {
			t.Errorf("%s.Terminal() = %v, want %v", outcome, got, want)
		}
	}
}

func TestExplainCoversEveryOutcome(t *testing.T) {
	// The console leads with this phrase, so an outcome with no phrase of its
	// own would silently read as a generic portal error.
	for _, outcome := range []Outcome{
		OutcomeAccepted, OutcomeRejected, OutcomeQuotaExceeded, OutcomeTimeExpired,
		OutcomeSessionLimit, OutcomeAccountLocked, OutcomeNetworkError,
	} {
		if got := Explain(outcome); got == "" || got == Explain(OutcomePortalError) {
			t.Errorf("Explain(%s) = %q, want a phrase of its own", outcome, got)
		}
	}
}

func TestSophosLogoutPostsExpectedForm(t *testing.T) {
	var got struct{ mode, username, path, password string }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		got.mode = r.PostForm.Get("mode")
		got.username = r.PostForm.Get("username")
		got.password = r.PostForm.Get("password")
		got.path = r.URL.Path
		w.Write([]byte(`<requestresponse><status><![CDATA[LOGIN]]></status>` +
			`<message><![CDATA[You have successfully logged off]]></message></requestresponse>`))
	}))
	defer server.Close()

	driver, err := NewSophos(config.CaptiveConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.Logout(t.Context(), Client(5*time.Second), "2401030232"); err != nil {
		t.Fatalf("logout: %v", err)
	}

	// The portal's own page posts the logout opcode to a different endpoint
	// than the login one, and without a password.
	if got.path != "/logout.xml" {
		t.Errorf("path = %q, want /logout.xml", got.path)
	}
	if got.mode != "193" {
		t.Errorf("mode = %q, want 193", got.mode)
	}
	if got.username != "2401030232" {
		t.Errorf("username = %q", got.username)
	}
	if got.password != "" {
		t.Errorf("password = %q, want it never to be sent on logout", got.password)
	}
}

func TestSophosLogoutReportsRefusal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`<r><status>LIVE</status><message>Session still active</message></r>`))
	}))
	defer server.Close()

	driver, _ := NewSophos(config.CaptiveConfig{Endpoint: server.URL})
	err := driver.Logout(t.Context(), Client(5*time.Second), "user")
	if err == nil {
		t.Fatal("a portal that kept the session up must report an error")
	}
	if !strings.Contains(err.Error(), "Session still active") {
		t.Errorf("error = %q, want the portal's own wording", err)
	}
}

func TestTransportErrorsAreReadable(t *testing.T) {
	// Go's transport errors name the URL, the transport and the syscall. The
	// operator is asking a simpler question than that.
	driver, _ := NewSophos(config.CaptiveConfig{Endpoint: "http://127.0.0.1:1"})
	result := driver.Login(t.Context(), Client(2*time.Second), "user", "pass")
	if strings.Contains(result.Message, "dial tcp") || strings.Contains(result.Message, "Post \"") {
		t.Errorf("message = %q, want it not to leak Go's transport wording", result.Message)
	}
}

func TestSophosLoginPostsExpectedForm(t *testing.T) {
	var got struct {
		mode, username, password, productType string
		contentType                           string
		path                                  string
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		got.mode = r.PostForm.Get("mode")
		got.username = r.PostForm.Get("username")
		got.password = r.PostForm.Get("password")
		got.productType = r.PostForm.Get("producttype")
		got.contentType = r.Header.Get("Content-Type")
		got.path = r.URL.Path
		w.Write([]byte(`<r><status>LIVE</status><message>ok</message></r>`))
	}))
	defer server.Close()

	driver, err := NewSophos(config.CaptiveConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result := driver.Login(t.Context(), Client(5*time.Second), "2401030232", "s3cret")
	if result.Outcome != OutcomeAccepted {
		t.Fatalf("outcome = %q, want accepted", result.Outcome)
	}

	if got.path != "/login.xml" {
		t.Errorf("path = %q, want /login.xml", got.path)
	}
	if got.mode != "191" {
		t.Errorf("mode = %q, want 191", got.mode)
	}
	if got.username != "2401030232" || got.password != "s3cret" {
		t.Errorf("credentials = %q/%q", got.username, got.password)
	}
	if got.productType != "0" {
		t.Errorf("producttype = %q, want 0", got.productType)
	}
	if !strings.HasPrefix(got.contentType, "application/x-www-form-urlencoded") {
		t.Errorf("content type = %q", got.contentType)
	}
}

func TestSophosLoginHandlesTransportFailure(t *testing.T) {
	// A refused connection is a network error, not a rejection: the account
	// is fine, the portal is unreachable, and rotating away from it would be
	// the wrong response.
	driver, err := NewSophos(config.CaptiveConfig{Endpoint: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	result := driver.Login(t.Context(), Client(2*time.Second), "user", "pass")
	if result.Outcome != OutcomeNetworkError {
		t.Errorf("outcome = %q, want network_error", result.Outcome)
	}
}

func TestSophosLoginTreatsHTTPErrorAsPortalError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "gateway down", http.StatusBadGateway)
	}))
	defer server.Close()

	driver, _ := NewSophos(config.CaptiveConfig{Endpoint: server.URL})
	result := driver.Login(t.Context(), Client(5*time.Second), "user", "pass")
	if result.Outcome != OutcomePortalError {
		t.Errorf("outcome = %q, want portal_error", result.Outcome)
	}
	if !strings.Contains(result.Message, "502") {
		t.Errorf("message = %q, want it to mention the status code", result.Message)
	}
}

func TestSophosLoginBoundsResponseSize(t *testing.T) {
	// A captive portal is exactly the kind of endpoint that might answer with
	// something enormous; the driver must not try to buffer all of it.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("<r><status>LIVE</status><message>"))
		chunk := strings.Repeat("A", 64*1024)
		for range 200 {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	driver, _ := NewSophos(config.CaptiveConfig{Endpoint: server.URL})
	done := make(chan Result, 1)
	go func() {
		done <- driver.Login(t.Context(), Client(10*time.Second), "user", "pass")
	}()
	select {
	case result := <-done:
		if len(result.Message) > 400 {
			t.Errorf("message length = %d, want it bounded", len(result.Message))
		}
	case <-time.After(20 * time.Second):
		t.Fatal("login did not return; the response read is unbounded")
	}
}

func TestProberRequiresExactResponse(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    bool
	}{
		{
			name:    "no content means online",
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
			want:    true,
		},
		{
			// A portal's whole job is answering requests it did not
			// originate. A 200 where 204 was promised is interception.
			name: "a 200 with a login page is not online",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("<html>please sign in</html>"))
			},
			want: false,
		},
		{
			name: "a redirect to the portal is not online",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://172.16.68.6:8090/", http.StatusFound)
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()

			prober := NewProber([]string{server.URL}, 5*time.Second, 1, 0)
			if got := prober.Online(t.Context()); got != tt.want {
				t.Errorf("Online() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProberHandlesUnreachableEndpoint(t *testing.T) {
	prober := NewProber([]string{"http://127.0.0.1:1/generate_204"}, time.Second, 1, 0)
	if prober.Online(t.Context()) {
		t.Error("an unreachable probe endpoint must not report online")
	}
}

func TestNewSelectsDriver(t *testing.T) {
	none, err := New(config.CaptiveConfig{Driver: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if none.Name() != "none" {
		t.Errorf("name = %q", none.Name())
	}
	// The no-portal driver must succeed without touching the network, so the
	// health loop has the same shape on every kind of uplink.
	if result := none.Login(context.Background(), nil, "", ""); result.Outcome != OutcomeAccepted {
		t.Errorf("none driver outcome = %q, want accepted", result.Outcome)
	}

	if _, err := New(config.CaptiveConfig{Driver: "sophos", Endpoint: "http://x"}); err != nil {
		t.Errorf("sophos driver: %v", err)
	}
	if _, err := New(config.CaptiveConfig{Driver: "meraki"}); err == nil {
		t.Error("expected an error for an unknown driver")
	}
}

func TestOneEndpointDownIsStillOnline(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer good.Close()

	prober := NewProber([]string{"http://127.0.0.1:1/generate_204", good.URL}, time.Second, 3, 10*time.Millisecond)
	check := prober.Check(t.Context())
	if check.Verdict != VerdictOnline || check.Rounds != 1 {
		t.Errorf("check = %+v, want online in one round", check)
	}
}

func TestInterceptionIsDefiniteSilenceIsNot(t *testing.T) {
	portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://172.16.68.6:8090/", http.StatusFound)
	}))
	defer portal.Close()

	// the portal answering is the session being gone; no point asking again
	check := NewProber([]string{portal.URL}, time.Second, 3, 10*time.Millisecond).Check(t.Context())
	if check.Verdict != VerdictCaptive || check.Rounds != 1 {
		t.Errorf("check = %+v, want captive after one round", check)
	}

	check = NewProber([]string{"http://127.0.0.1:1/"}, time.Second, 3, 10*time.Millisecond).Check(t.Context())
	if check.Verdict != VerdictUnreachable || check.Rounds != 3 {
		t.Errorf("check = %+v, want unreachable after every round", check)
	}
}

func TestKeepaliveAnswers(t *testing.T) {
	wrap := func(ack string) string {
		return `<?xml version='1.0' ?><liverequestresponse><ack><![CDATA[` + ack +
			`]]></ack><livemessage><![CDATA[]]></livemessage></liverequestresponse>`
	}
	for ack, want := range map[string]Liveness{
		"ack": LiveAck, "live_off": LiveOff, "login_again": LiveLost, "nack": LiveLost,
	} {
		got, err := parseLiveness(wrap(ack))
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", ack, got, err, want)
		}
	}
	if _, err := parseLiveness(wrap("bogus")); err == nil {
		t.Error("an unknown answer must be an error, not a verdict")
	}
}
