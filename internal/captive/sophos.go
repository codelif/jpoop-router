package captive

import (
	"context"
	"encoding/xml"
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
		"a":           {strconv.FormatInt(time.Now().UnixMilli()*10, 10)},
		"producttype": {"0"},
	}

	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.endpoint+"/login.xml", strings.NewReader(form.Encode()))
	if err != nil {
		return Result{Outcome: OutcomeNetworkError, Message: err.Error()}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	response, err := client.Do(request)
	if err != nil {
		// The URL can embed the endpoint but never the password, since that
		// travels in the body. Still, use only the error's own text.
		return Result{Outcome: OutcomeNetworkError, Message: cleanError(err)}
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return Result{
			Outcome: OutcomePortalError,
			Message: fmt.Sprintf("portal returned HTTP %d", response.StatusCode),
		}
	}

	// Bound the read: a captive portal is exactly the kind of endpoint that
	// might answer with something enormous.
	body, err := io.ReadAll(io.LimitReader(response.Body, 256*1024))
	if err != nil {
		return Result{Outcome: OutcomeNetworkError, Message: cleanError(err)}
	}
	return Classify(string(body))
}

// quotaPhrases and rejectionPhrases are matched against the portal's message
// only after its status field has been considered.
var (
	quotaPhrases = []string{
		"quota exceeded",
		"quota has been exceeded",
		"transfer limit has been exceeded",
		"limit exceeded",
		"data transfer limit has been exceeded",
	}
	rejectionPhrases = []string{
		"invalid",
		"incorrect",
		"authentication failed",
		"could not be authenticated",
		"wrong username",
	}
	// acceptedStatuses are the status values that mean a session was granted.
	acceptedStatuses = map[string]bool{
		"live": true, "success": true, "ok": true,
	}
)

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
	for _, phrase := range quotaPhrases {
		if strings.Contains(combined, phrase) {
			return Result{Outcome: OutcomeQuotaExceeded, Message: fallback(message, status)}
		}
	}
	for _, phrase := range rejectionPhrases {
		if strings.Contains(combined, phrase) {
			return Result{Outcome: OutcomeRejected, Message: fallback(message, status)}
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
func cleanError(err error) string {
	return collapse(err.Error(), 300)
}
