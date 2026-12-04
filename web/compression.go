package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/andybalholm/brotli"
)

const responseCompressionThreshold = 1024

type bufferedResponse struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newBufferedResponse() *bufferedResponse {
	return &bufferedResponse{header: make(http.Header)}
}

func (w *bufferedResponse) Header() http.Header { return w.header }

func (w *bufferedResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *bufferedResponse) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}

var compressibleResponsePaths = map[string]struct{}{
	"/api/usage":       {},
	"/api/samples":     {},
	"/api/diag":        {},
	"/api/uplink/scan": {},
	"/api/firmware":    {},
	"/api/backups":     {},
	"/api/fileserver":  {},
	"/api/usage.csv":   {},
}

// compressResponse buffers only the reviewed bulk paths above. Authentication
// remains outside this wrapper, so login failures and other oracle-sensitive
// responses never enter the compression path.
func compressResponse(path string, next func(http.ResponseWriter, *http.Request, session)) func(http.ResponseWriter, *http.Request, session) {
	if _, allowed := compressibleResponsePaths[path]; !allowed {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request, current session) {
		buffered := newBufferedResponse()
		next(buffered, r, current)

		status := buffered.status
		if status == 0 {
			status = http.StatusOK
		}
		body := buffered.body.Bytes()
		eligible := (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			status >= http.StatusOK && status < http.StatusMultipleChoices &&
			len(body) >= responseCompressionThreshold

		copyResponseHeaders(w.Header(), buffered.header)
		w.Header().Del("Content-Length")
		w.Header().Del("Content-Encoding")
		if !eligible {
			writeBufferedResponse(w, r, status, body)
			return
		}

		addVary(w.Header(), "Accept-Encoding")
		representations := map[string][]byte{"identity": body}
		available := map[string]bool{"identity": true}
		for _, encoding := range []string{"br", "gzip"} {
			compressed, err := encodeBody(encoding, body)
			if err == nil && len(compressed) < len(body) {
				representations[encoding] = compressed
				available[encoding] = true
			}
		}
		encoding, acceptable := negotiateEncoding(r.Header.Get("Accept-Encoding"), available)
		if !acceptable {
			http.Error(w, "no acceptable response encoding", http.StatusNotAcceptable)
			return
		}
		if encoding != "identity" {
			w.Header().Set("Content-Encoding", encoding)
		}
		writeBufferedResponse(w, r, status, representations[encoding])
	}
}

func writeBufferedResponse(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func copyResponseHeaders(dst, src http.Header) {
	for key, values := range src {
		dst.Del(key)
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func encodeBody(encoding string, body []byte) ([]byte, error) {
	var encoded bytes.Buffer
	var writer io.WriteCloser
	var err error
	switch encoding {
	case "br":
		writer = brotli.NewWriterLevel(&encoded, 5)
	case "gzip":
		writer, err = gzip.NewWriterLevel(&encoded, gzip.BestSpeed)
	default:
		return body, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err = writer.Write(body); err != nil {
		return nil, err
	}
	if err = writer.Close(); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

// negotiateEncoding applies RFC q-values to the available representations.
// Server preference breaks equal-quality ties: Brotli, gzip, then identity.
func negotiateEncoding(header string, available map[string]bool) (string, bool) {
	if strings.TrimSpace(header) == "" {
		return "identity", true
	}

	best, bestQuality := "", -1
	for _, encoding := range []string{"br", "gzip", "identity"} {
		if !available[encoding] {
			continue
		}
		quality := acceptedQuality(header, encoding)
		if quality > bestQuality {
			best, bestQuality = encoding, quality
		}
	}
	return best, bestQuality > 0
}

func acceptedQuality(header, encoding string) int {
	explicit, wildcard := -1, -1
	for part := range strings.SplitSeq(header, ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		name := strings.ToLower(strings.TrimSpace(fields[0]))
		if name == "" {
			continue
		}
		quality := 1000
		for _, field := range fields[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				quality = parseQuality(strings.TrimSpace(value))
			}
		}
		switch {
		case strings.EqualFold(name, encoding):
			explicit = max(explicit, quality)
		case name == "*":
			wildcard = max(wildcard, quality)
		}
	}
	if explicit >= 0 {
		return explicit
	}
	if encoding == "identity" {
		if wildcard == 0 {
			return 0
		}
		return 1000
	}
	return max(wildcard, 0)
}

func parseQuality(value string) int {
	whole, fraction, hasFraction := strings.Cut(value, ".")
	if whole != "0" && whole != "1" {
		return 0
	}
	if !hasFraction {
		if whole == "1" {
			return 1000
		}
		return 0
	}
	if len(fraction) > 3 {
		return 0
	}
	for _, digit := range fraction {
		if digit < '0' || digit > '9' || whole == "1" && digit != '0' {
			return 0
		}
	}
	for len(fraction) < 3 {
		fraction += "0"
	}
	quality, err := strconv.Atoi(fraction)
	if err != nil {
		return 0
	}
	if whole == "1" {
		return 1000
	}
	return quality
}

func addVary(header http.Header, name string) {
	for _, line := range header.Values("Vary") {
		for value := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(value), name) || strings.TrimSpace(value) == "*" {
				return
			}
		}
	}
	if existing := header.Get("Vary"); existing != "" {
		header.Set("Vary", existing+", "+name)
		return
	}
	header.Set("Vary", name)
}

func strongETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}
