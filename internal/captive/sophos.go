package captive

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/codelif/pi-router/internal/config"
)

// Sophos speaks the Sophos/Cyberoam captive portal dialect: a form POST to
// login.xml which answers with a small XML document.
type Sophos struct {
	endpoint string
	timeout  time.Duration
}

// NewSophos builds a Sophos driver.
func NewSophos(cfg config.CaptiveConfig) (*Sophos, error) {
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("captive: endpoint: %w", err)
	}
	return &Sophos{
		endpoint: strings.TrimRight(endpoint.String(), "/"),
		timeout:  cfg.LoginTimeout.Or(15 * time.Second),
	}, nil
}

// Name implements Driver.
func (*Sophos) Name() string { return "sophos" }

// Login implements Driver.
//
// Note that this exchange is plain HTTP. The gateway only serves its usable
// login endpoint over HTTP, so the password crosses the campus segment without
// transport protection. Nothing this router does can fix that; it is why
// captive credentials are treated as low-value and rotated rather than
// protected. See docs/security.md.
func (s *Sophos) Login(ctx context.Context, client *http.Client, username, password string) Result {
	form := url.Values{
		"mode":     {"191"}, // the vendor's opaque "log in" opcode
		"username": {username},
		"password": {password},
		// A cache-busting nonce; the portal ignores stale-looking requests.
		"a":           {nonce()},
		"producttype": {"0"},
	}

	body, result := s.post(ctx, client, "/login.xml", form)
	if result != nil {
		return *result
	}
	return Classify(body)
}

// Logout implements Driver.
//
// The opcode and the endpoint both differ from login — the portal's own page
// posts mode=193 to logout.xml — and the request carries no password: the
// gateway ends the session belonging to the source device, which is why this
// works for the router's own session and cannot touch anybody else's.
func (s *Sophos) Logout(ctx context.Context, client *http.Client, username string) error {
	form := url.Values{
		"mode":        {"193"}, // the vendor's opaque "log out" opcode
		"username":    {username},
		"a":           {nonce()},
		"producttype": {"0"},
	}

	body, result := s.post(ctx, client, "/logout.xml", form)
	if result != nil {
		return errors.New(result.Message)
	}

	status, message := parsePortalXML(body)
	// LOGIN is the vendor's name for "not signed in", which is exactly the
	// state we asked for. An empty answer is the older firmware's way of
	// saying the same thing.
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "login", "logout", "logged out", "":
		return nil
	}
	return errors.New(fallback(message, status))
}

// post performs one form POST and returns the body, or a non-nil Result when
// the exchange failed before a body could be classified.
func (s *Sophos) post(ctx context.Context, client *http.Client, path string, form url.Values) (string, *Result) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.endpoint+path, strings.NewReader(form.Encode()))
	if err != nil {
		return "", &Result{Outcome: OutcomeNetworkError, Message: cleanError(err)}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	response, err := client.Do(request)
	if err != nil {
		// The URL can embed the endpoint but never the password, since that
		// travels in the body. Still, use only the error's own text.
		return "", &Result{Outcome: OutcomeNetworkError, Message: cleanError(err)}
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return "", &Result{
			Outcome: OutcomePortalError,
			Message: fmt.Sprintf("the portal answered HTTP %d", response.StatusCode),
		}
	}

	// Bound the read: a captive portal is exactly the kind of endpoint that
	// might answer with something enormous.
	body, err := io.ReadAll(io.LimitReader(response.Body, 256*1024))
	if err != nil {
		return "", &Result{Outcome: OutcomeNetworkError, Message: cleanError(err)}
	}
	return string(body), nil
}

// nonce is the cache-busting parameter the portal's own page sends.
func nonce() string { return strconv.FormatInt(time.Now().UnixMilli()*10, 10) }

// verdicts maps the portal's wording onto outcomes, in priority order.
//
// Every phrase here was either observed in this deployment's event log or is
// a documented sibling from the same vendor string table. The vendor is not
// consistent about tense or punctuation between firmware versions, so the
// phrases are deliberately the shortest fragment that stays unambiguous —
// "data transfer has been exceeded" rather than the full sentence, because
// the trailing "Please contact the administrator" is not always there.
//
// Order matters where two tables could both match: an account that is out of
// data and also signed in elsewhere should read as the thing the operator can
// act on.
var verdicts = []struct {
	outcome Outcome
	phrases []string
}{
	{OutcomeSessionLimit, []string{
		// Observed: "Login failed. You have reached the maximum login limit."
		"maximum login limit",
		"maximum concurrent",
		"already logged in",
		"login limit reached",
		"maximum number of user",
	}},
	{OutcomeQuotaExceeded, []string{
		"data transfer has been exceeded", // observed
		"data transfer limit has been exceeded",
		"transfer limit has been exceeded",
		"quota exceeded",
		"quota has been exceeded",
		"limit exceeded",
	}},
	{OutcomeTimeExpired, []string{
		"periodic time over", // observed
		"your time is over",
		"time limit has been exceeded",
		"surfing time",
		"validity has expired",
	}},
	{OutcomeAccountLocked, []string{
		"account has been disabled",
		"account is disabled",
		"account has expired",
		"account is locked",
		"user is inactive",
	}},
	{OutcomeRejected, []string{
		"invalid",
		"incorrect",
		"authentication failed",
		"could not be authenticated",
		"wrong username",
	}},
}

// acceptedStatuses are the status values that mean a session was granted.
var acceptedStatuses = map[string]bool{
	"live": true, "success": true, "ok": true,
}

// Classify turns a portal response body into an outcome.
//
// The portal's own status field is authoritative and is checked first. This
// ordering is not cosmetic: a successful login frequently returns a message
// like "your data transfer limit has not been exceeded", and matching on
// phrases before status would read that as a quota failure and rotate away
// from an account that just worked perfectly well.
func Classify(body string) Result {
	status, message := parsePortalXML(body)

	if acceptedStatuses[strings.ToLower(strings.TrimSpace(status))] {
		return Result{Outcome: OutcomeAccepted, Message: fallback(message, status)}
	}

	combined := strings.ToLower(status + " " + message)
	for _, verdict := range verdicts {
		for _, phrase := range verdict.phrases {
			if strings.Contains(combined, phrase) {
				return Result{Outcome: verdict.outcome, Message: fallback(message, status)}
			}
		}
	}
	return Result{
		Outcome: OutcomePortalError,
		Message: fallback(message, status),
	}
}

// parsePortalXML pulls the status and message out of a portal response.
//
// The document shape varies between firmware versions — different root
// elements, different namespaces, CDATA or not — so rather than bind to a
// struct we walk the tokens and pick out the elements we recognise by local
// name. A body that is not XML at all is treated as a bare message.
func parsePortalXML(body string) (status, message string) {
	decoder := xml.NewDecoder(strings.NewReader(body))
	// Portals have been seen emitting Latin-1; without this the decoder
	// rejects the document outright and we lose the message.
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil
	}
	decoder.Strict = false

	var current string
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			// Malformed past this point; keep whatever we already recognised.
			break
		}
		switch typed := token.(type) {
		case xml.StartElement:
			current = strings.ToLower(typed.Name.Local)
		case xml.EndElement:
			current = ""
		case xml.CharData:
			text := strings.TrimSpace(string(typed))
			if text == "" {
				continue
			}
			switch current {
			case "status":
				if status == "" {
					status = collapse(text, 80)
				}
			case "message", "loginmessage":
				if message == "" {
					message = collapse(text, 300)
				}
			}
		}
	}

	// Neither element was found — either the body is not XML at all, or it is
	// a shape we do not recognise, such as an upstream proxy's HTML error
	// page. Either way its visible text is the only diagnostic available, and
	// surfacing it beats reporting that the portal said nothing.
	if status == "" && message == "" {
		return "", stripTags(body)
	}
	return status, message
}

// stripTags reduces a non-XML response to readable text, so an HTML error page
// still yields something an operator can act on.
func stripTags(body string) string {
	var builder strings.Builder
	depth := 0
	for _, char := range body {
		switch char {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
				builder.WriteByte(' ')
			}
		default:
			if depth == 0 {
				builder.WriteRune(char)
			}
		}
	}
	return collapse(builder.String(), 300)
}

// collapse squeezes whitespace and truncates on a rune boundary.
func collapse(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > limit {
		value = strings.ToValidUTF8(value[:limit], "")
	}
	return value
}

func fallback(message, status string) string {
	if message != "" {
		return message
	}
	if status != "" {
		return status
	}
	return "the captive portal returned no message"
}

// cleanError renders a transport error without letting a multi-line or
// oversized message into the audit log.
//
// Go's transport errors name the URL, the transport and the syscall — true,
// but three layers deeper than the question the operator is asking, which is
// whether the gateway is reachable. Recognised causes are restated in plain
// words; anything unrecognised is passed through, because a message nobody
// anticipated is still better than a message nobody wrote.
func cleanError(err error) string {
	text := collapse(err.Error(), 300)
	lower := strings.ToLower(text)
	for _, known := range []struct{ needle, plain string }{
		{"network is unreachable", "the campus network is unreachable from the uplink"},
		{"no route to host", "there is no route to the campus gateway"},
		{"connection refused", "the campus gateway refused the connection"},
		{"connection reset", "the campus gateway reset the connection"},
		{"no such host", "the campus gateway's name could not be resolved"},
		{"i/o timeout", "the campus gateway did not answer in time"},
		{"context deadline exceeded", "the campus gateway did not answer in time"},
		{"tls handshake", "the campus gateway's TLS handshake failed"},
	} {
		if strings.Contains(lower, known.needle) {
			return known.plain
		}
	}
	return text
}

// Keepalive implements Keepaliver: the same request the portal's own page
// makes on a timer.
func (s *Sophos) Keepalive(ctx context.Context, client *http.Client, username string) (Liveness, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	query := url.Values{
		"mode":        {"192"},
		"username":    {strings.ToLower(username)},
		"a":           {strconv.FormatInt(time.Now().UnixMilli(), 10)},
		"producttype": {"0"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.endpoint+"/live?"+query.Encode(), nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", errors.New(cleanError(err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the portal answered HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return "", errors.New(cleanError(err))
	}
	return parseLiveness(string(body))
}

func parseLiveness(body string) (Liveness, error) {
	var answer struct {
		Ack string `xml:"ack"`
	}
	if err := xml.Unmarshal([]byte(body), &answer); err != nil {
		return "", fmt.Errorf("unreadable keepalive answer: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(answer.Ack)) {
	case "ack":
		return LiveAck, nil
	case "live_off":
		return LiveOff, nil
	case "nack", "login_again":
		return LiveLost, nil
	}
	return "", fmt.Errorf("unrecognised keepalive answer %q", collapse(answer.Ack, 40))
}
