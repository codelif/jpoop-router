package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

func compressionHandler(path string, status int, body []byte) http.Handler {
	handler := compressResponse(path, func(w http.ResponseWriter, _ *http.Request, _ session) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(w, r, session{})
	})
}

func decodeResponseBody(t *testing.T, response *httptest.ResponseRecorder) []byte {
	t.Helper()
	var reader io.Reader = response.Body
	switch response.Header().Get("Content-Encoding") {
	case "br":
		reader = brotli.NewReader(reader)
	case "gzip":
		gzipReader, err := gzip.NewReader(reader)
		if err != nil {
			t.Fatal(err)
		}
		defer gzipReader.Close()
		reader = gzipReader
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCompressResponseNegotiatesExactQualities(t *testing.T) {
	body := []byte(`{"rows":"` + strings.Repeat("campus-usage-", 200) + `"}`)
	tests := []struct {
		name   string
		header string
		want   string
	}{
		{"server tie preference", "gzip, br", "br"},
		{"gzip quality wins", "br;q=0.4, gzip;q=0.8, identity;q=0.2", "gzip"},
		{"identity quality wins", "br;q=0.5, gzip;q=0.4", ""},
		{"explicit refusal", "br;q=0, gzip", "gzip"},
		{"wildcard with gzip refused", "gzip;q=0, *", "br"},
		{"case insensitive", "GZip;Q=1, BR;q=0", "gzip"},
		{"invalid quality refused", "br;q=1.0000, gzip;q=0, identity", ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/usage", nil)
			request.Header.Set("Accept-Encoding", testCase.header)
			response := httptest.NewRecorder()
			compressionHandler("/api/usage", http.StatusOK, body).ServeHTTP(response, request)

			if got := response.Header().Get("Content-Encoding"); got != testCase.want {
				t.Fatalf("Content-Encoding = %q, want %q", got, testCase.want)
			}
			if got := decodeResponseBody(t, response); !bytes.Equal(got, body) {
				t.Fatalf("decoded response body changed: got %d bytes, want %d; prefix %q", len(got), len(body), got[:min(len(got), 40)])
			}
			if vary := response.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
				t.Fatalf("Vary = %q", vary)
			}
		})
	}
}

func TestEncodeBodyRoundTrips(t *testing.T) {
	body := bytes.Repeat([]byte("round-trip"), 200)
	for _, encoding := range []string{"br", "gzip"} {
		encoded, err := encodeBody(encoding, body)
		if err != nil {
			t.Fatal(err)
		}
		response := httptest.NewRecorder()
		response.Header().Set("Content-Encoding", encoding)
		response.Body.Write(encoded)
		if decoded := decodeResponseBody(t, response); !bytes.Equal(decoded, body) {
			t.Fatalf("%s round trip changed body", encoding)
		}
	}
}

func TestCompressResponseThresholdSuccessAndMethod(t *testing.T) {
	tests := []struct {
		name   string
		method string
		status int
		body   []byte
	}{
		{"tiny", http.MethodGet, http.StatusOK, bytes.Repeat([]byte("a"), responseCompressionThreshold-1)},
		{"error", http.MethodGet, http.StatusBadRequest, bytes.Repeat([]byte("a"), responseCompressionThreshold)},
		{"mutation", http.MethodPost, http.StatusOK, bytes.Repeat([]byte("a"), responseCompressionThreshold)},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, "/api/usage", nil)
			request.Header.Set("Accept-Encoding", "br")
			response := httptest.NewRecorder()
			compressionHandler("/api/usage", testCase.status, testCase.body).ServeHTTP(response, request)
			if encoding := response.Header().Get("Content-Encoding"); encoding != "" {
				t.Fatalf("Content-Encoding = %q", encoding)
			}
			if vary := response.Header().Get("Vary"); vary != "" {
				t.Fatalf("Vary = %q", vary)
			}
		})
	}
}

func TestCompressResponseUsesOnlySmallerEncoding(t *testing.T) {
	body := make([]byte, responseCompressionThreshold)
	var state uint32 = 1
	for index := range body {
		state = state*1664525 + 1013904223
		body[index] = byte(state >> 24)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/usage", nil)
	request.Header.Set("Accept-Encoding", "br")
	response := httptest.NewRecorder()
	compressionHandler("/api/usage", http.StatusOK, body).ServeHTTP(response, request)
	if encoding := response.Header().Get("Content-Encoding"); encoding != "" {
		t.Fatalf("incompressible body used %q", encoding)
	}
	if !bytes.Equal(response.Body.Bytes(), body) {
		t.Fatal("identity body changed")
	}
}

func TestCompressResponseRejectsWhenEverySmallerRepresentationIsRefused(t *testing.T) {
	body := bytes.Repeat([]byte("compressible"), 200)
	request := httptest.NewRequest(http.MethodGet, "/api/usage", nil)
	request.Header.Set("Accept-Encoding", "br;q=0, gzip;q=0, identity;q=0")
	response := httptest.NewRecorder()
	compressionHandler("/api/usage", http.StatusOK, body).ServeHTTP(response, request)
	if response.Code != http.StatusNotAcceptable {
		t.Fatalf("status = %d, want 406", response.Code)
	}
	if encoding := response.Header().Get("Content-Encoding"); encoding != "" {
		t.Fatalf("406 Content-Encoding = %q", encoding)
	}
}

func TestCompressResponseHEADHasRepresentationHeadersOnly(t *testing.T) {
	body := bytes.Repeat([]byte("head-response"), 200)
	request := httptest.NewRequest(http.MethodHead, "/api/usage", nil)
	request.Header.Set("Accept-Encoding", "br")
	response := httptest.NewRecorder()
	compressionHandler("/api/usage", http.StatusOK, body).ServeHTTP(response, request)
	if response.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("Content-Encoding = %q", response.Header().Get("Content-Encoding"))
	}
	if response.Body.Len() != 0 {
		t.Fatalf("HEAD response has %d body bytes", response.Body.Len())
	}
}

func TestCompressionAllowlistExcludesSensitiveRoutes(t *testing.T) {
	for _, path := range []string{
		"/api/session", "/api/totp/begin", "/api/snapshot", "/api/events",
		"/api/clients", "/api/sessions", "/api/browse/session", "/api/browse/file",
	} {
		body := bytes.Repeat([]byte("secret"), 300)
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept-Encoding", "br")
		response := httptest.NewRecorder()
		compressionHandler(path, http.StatusOK, body).ServeHTTP(response, request)
		if encoding := response.Header().Get("Content-Encoding"); encoding != "" {
			t.Errorf("%s used Content-Encoding %q", path, encoding)
		}
		if vary := response.Header().Get("Vary"); vary != "" {
			t.Errorf("%s used Vary %q", path, vary)
		}
	}
}
