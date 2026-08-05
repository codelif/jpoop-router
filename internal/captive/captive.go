// Package captive authenticates the router against an upstream captive portal.
//
// Portals are vendor-specific and none of them are documented, so each dialect
// lives behind the Driver interface. Everything above this package deals only
// in outcomes — accepted, rejected, out of quota — and never in the wire
// format of any particular vendor.
package captive

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/codelif/pi-router/internal/config"
)

// Outcome classifies a login attempt.
type Outcome string

// Login outcomes. The distinction between them drives retry policy: a
// rejection or an exhausted quota means "try a different account", while a
// network error means "try the same one again shortly".
const (
	// OutcomeAccepted means the portal granted a session.
	OutcomeAccepted Outcome = "accepted"
	// OutcomeRejected means the credentials were refused.
	OutcomeRejected Outcome = "rejected"
	// OutcomeQuotaExceeded means the account is out of data allowance.
	OutcomeQuotaExceeded Outcome = "quota_exceeded"
	// OutcomeTimeExpired means the account's time allowance is spent. The
	// gateway keeps this separate from the data allowance and so do we: one
	// resets on the billing cycle, the other on the clock.
	OutcomeTimeExpired Outcome = "time_expired"
	// OutcomeSessionLimit means the account is signed in on another device and
	// the portal will not grant a second session. Nothing is wrong with the
	// account, and the router cannot fix it: the gateway binds a session to
	// the MAC that opened it, so only that device can sign it out.
	OutcomeSessionLimit Outcome = "session_limit"
	// OutcomeAccountLocked means the account is disabled or expired upstream.
	OutcomeAccountLocked Outcome = "account_locked"
	// OutcomePortalError means the portal answered, but not intelligibly.
	OutcomePortalError Outcome = "portal_error"
	// OutcomeNetworkError means the portal could not be reached at all.
	OutcomeNetworkError Outcome = "network_error"
)

// Terminal reports whether the outcome is a verdict about the account itself
// rather than a transient condition. Terminal outcomes should move on to the
// next credential; non-terminal ones are worth retrying with the same one.
func (o Outcome) Terminal() bool {
	switch o {
	case OutcomeRejected, OutcomeQuotaExceeded, OutcomeTimeExpired, OutcomeAccountLocked:
		return true
	default:
		return false
	}
}

// Explain renders an outcome as the short, stable phrase the console shows.
//
// The portal's own wording is kept alongside it as detail, but it is not fit
// to lead with: it is vendor English written for a student staring at a login
// page, not for an operator scanning a list of twelve accounts.
func Explain(outcome Outcome) string {
	switch outcome {
	case OutcomeAccepted:
		return "signed in"
	case OutcomeRejected:
		return "wrong password"
	case OutcomeQuotaExceeded:
		return "out of data"
	case OutcomeTimeExpired:
		return "out of time"
	case OutcomeSessionLimit:
		return "in use elsewhere"
	case OutcomeAccountLocked:
		return "account locked"
	case OutcomeNetworkError:
		return "gateway unreachable"
	default:
		return "portal error"
	}
}

// Result is a driver's verdict on one login attempt.
type Result struct {
	Outcome Outcome
	// Message is the portal's own wording, preserved because it is often the
	// only clue about why an account stopped working.
	Message string
}

// Driver speaks one captive portal dialect.
type Driver interface {
	// Name identifies the driver in logs and configuration.
	Name() string
	// Login attempts to authenticate. It must not return an error for a
	// refused login: that is a Result, not a failure.
	Login(ctx context.Context, client *http.Client, username, password string) Result
	// Logout ends the session this router holds for the account.
	//
	// Only the device that opened a session can end it, so this is meaningful
	// exactly when the router itself is the one signed in. An error means the
	// portal was not persuaded; the caller decides whether that is fatal.
	Logout(ctx context.Context, client *http.Client, username string) error
}

// New builds the driver named by the configuration.
func New(cfg config.CaptiveConfig) (Driver, error) {
	switch cfg.Driver {
	case "none", "":
		return NoneDriver{}, nil
	case "sophos":
		return NewSophos(cfg)
	default:
		return nil, fmt.Errorf("captive: unsupported driver %q", cfg.Driver)
	}
}

// NoneDriver is used on uplinks with no captive portal. It reports success
// without touching the network, so the health loop's structure does not have
// to change between portal and non-portal deployments.
type NoneDriver struct{}

// Name implements Driver.
func (NoneDriver) Name() string { return "none" }

// Login implements Driver.
func (NoneDriver) Login(context.Context, *http.Client, string, string) Result {
	return Result{Outcome: OutcomeAccepted, Message: "no captive portal is configured"}
}

// Logout implements Driver. There is no session to end.
func (NoneDriver) Logout(context.Context, *http.Client, string) error { return nil }

// Client builds an HTTP client for portal and probe traffic.
//
// Proxy environment variables are deliberately ignored: this traffic has to go
// out the physical uplink. Routing a captive portal login through the tunnel
// the login is supposed to enable would deadlock at boot.
func Client(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 15 * time.Second,
			}).DialContext,
			MaxIdleConns:          4,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   8 * time.Second,
			ExpectContinueTimeout: time.Second,
			DisableCompression:    true,
		},
		// Redirects are the portal's interception, not a successful probe.
		// Following them would make a hijacked request look like connectivity.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Prober tests whether the router currently has unrestricted internet access.
type Prober struct {
	url    string
	client *http.Client
}

// NewProber builds a connectivity prober.
func NewProber(probeURL string, timeout time.Duration) *Prober {
	return &Prober{url: probeURL, client: Client(timeout)}
}

// ErrProbeInconclusive means the probe could not be completed.
var ErrProbeInconclusive = errors.New("captive: connectivity probe was inconclusive")

// Online reports whether the probe endpoint answered exactly as expected.
//
// The check is deliberately strict. A captive portal's whole purpose is to
// answer requests it did not originate, so anything other than the exact
// expected response — a redirect, a login page, a 200 with content where 204
// was promised — means we are still behind the portal.
func (p *Prober) Online(ctx context.Context) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return false
	}
	// Some portals serve cached 204s to known probe URLs; defeat any cache in
	// the path so we are testing the network, not a stale answer.
	request.Header.Set("Cache-Control", "no-cache")
	request.Header.Set("Pragma", "no-cache")

	response, err := p.client.Do(request)
	if err != nil {
		return false
	}
	defer func() {
		response.Body.Close()
	}()
	return response.StatusCode == http.StatusNoContent
}
