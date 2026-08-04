// Package web serves the router console.
//
// This process runs unprivileged. It terminates TLS, parses HTTP, and serves
// the dashboard, but holds no database handle, no encryption key, and no
// password verifier. Every privileged action is a named method call over the
// control socket, which the daemon authorises using the kernel-supplied
// identity of this process — not anything this process asserts.
package web

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/codelif/pi-router/internal/config"
	"github.com/codelif/pi-router/internal/ipc"
)

// Server is the console HTTP server.
type Server struct {
	cfg    *config.Config
	client *ipc.Client
	log    *slog.Logger
	http   *http.Server
	hub    *Hub
	source sourceClassifier

	// browser serves the public file browser, or is nil when the site has not
	// enabled one — in which case "/" is the console again and none of the
	// browse endpoints exist at all.
	browser *Browser

	// compressStream gzips the event stream. Resolved once here rather than
	// read per connection, so the padding that goes with it cannot be left on
	// while the compression it defends against is off.
	compressStream bool
}

// Options configures a Server.
type Options struct {
	Config  *config.Config
	Client  *ipc.Client
	Version string
	Logger  *slog.Logger
}

// New builds the console server.
func New(opts Options) (*Server, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &Server{
		cfg:            opts.Config,
		client:         opts.Client,
		log:            logger,
		hub:            NewHub(logger),
		source:         newSourceClassifier(opts.Config),
		compressStream: opts.Config.Web.CompressStream == nil || *opts.Config.Web.CompressStream,
	}

	if opts.Config.Fileserver.Enabled {
		browser, err := NewBrowser(opts.Config, opts.Client, logger)
		if err != nil {
			return nil, err
		}
		s.browser = browser
	}

	handler, err := s.routes(opts.Version)
	if err != nil {
		return nil, err
	}

	s.http = &http.Server{
		Addr:    opts.Config.Web.Listen,
		Handler: handler,
		// Generous read/write timeouts would let a slow client hold a
		// connection open indefinitely; the console's requests are all small
		// and fast, except the event stream, which sets its own.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: it would cut the long-lived event stream. Streams
		// are bounded by their own context instead.
		MaxHeaderBytes: 1 << 16,
		ErrorLog:       nil,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Prefer modern suites but keep enough compatibility for the
			// older Android and desktop browsers likely on a campus LAN.
			CurvePreferences: []tls.CurveID{
				tls.X25519, tls.CurveP256,
			},
		},
	}
	return s, nil
}

// Run serves until the context is cancelled.
func (s *Server) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.cfg.Web.Listen)
	if err != nil {
		return err
	}

	go s.hub.Run(ctx, s.client)
	if s.browser != nil {
		go s.browser.Run(ctx)
	}

	go func() {
		<-ctx.Done()
		// Give in-flight requests a moment, then stop. The event stream is
		// closed by its own context, so this does not wait on it.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.http.Shutdown(shutdownCtx)
	}()

	s.log.Info("console listening",
		"address", s.cfg.Web.Listen,
		"tls", true)

	err = s.http.ServeTLS(listener, s.cfg.Web.Cert, s.cfg.Web.Key)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// securityHeaders applies the response headers the console relies on.
//
// The content security policy is strict and the dashboard is built to fit it:
// no inline scripts or styles, and only relayed requests may try the pinned CDN
// font before falling back to the copy compiled into the UI.
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		fontSource := "font-src 'self'; "
		if s.source.relayed(r) {
			fontSource = "font-src 'self' https://cdn.jsdelivr.net; "
		}
		header.Set("Content-Security-Policy",
			"default-src 'none'; "+
				"script-src 'self'; "+
				"worker-src 'self'; "+
				"style-src 'self'; "+
				"img-src 'self' data:; "+
				fontSource+
				"connect-src 'self'; "+
				"form-action 'self'; "+
				"frame-ancestors 'none'; "+
				"base-uri 'none'; "+
				"object-src 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Cross-Origin-Opener-Policy", "same-origin")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Permissions-Policy",
			"geolocation=(), camera=(), microphone=(), payment=(), usb=()")

		// HSTS is deliberately omitted. The console is served with a private
		// CA on a LAN address; pinning HTTPS for the whole host would break
		// the recovery path if TLS material is ever lost, and there is no
		// plaintext listener to downgrade to in the first place.

		next.ServeHTTP(w, r)
	})
}

// noStore prevents caching of anything derived from router state.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, max-age=0")
		next.ServeHTTP(w, r)
	})
}

// recoverPanic keeps one bad request from taking the console down.
func recoverPanic(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				logger.Error("handler panicked",
					"path", r.URL.Path, "panic", recovered)
				// The response may be partly written; this is best effort.
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// clientAddress extracts the source address used for rate limiting and audit.
//
// Forwarding headers are honoured only from explicitly configured proxies. The
// previous implementation trusted a header whenever the request appeared to
// come from the router's own address — which every request relayed from the
// internet does — so any remote client could rewrite its own identity.
func (s *Server) clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}

	if len(s.cfg.Web.TrustedProxies) == 0 {
		return host
	}
	if !s.isTrustedProxy(host) {
		return host
	}
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		// Take the last entry, which the trusted proxy appended; earlier
		// entries are attacker-controlled.
		for i := len(forwarded) - 1; i >= 0; i-- {
			if forwarded[i] == ',' {
				candidate := trimSpace(forwarded[i+1:])
				if net.ParseIP(candidate) != nil {
					return candidate
				}
				break
			}
		}
		if candidate := trimSpace(forwarded); net.ParseIP(candidate) != nil {
			return candidate
		}
	}
	return host
}

func (s *Server) isTrustedProxy(host string) bool {
	addr := net.ParseIP(host)
	if addr == nil {
		return false
	}
	for _, entry := range s.cfg.Web.TrustedProxies {
		if _, network, err := net.ParseCIDR(entry); err == nil {
			if network.Contains(addr) {
				return true
			}
			continue
		}
		if entry == host {
			return true
		}
	}
	return false
}

func trimSpace(value string) string {
	start, end := 0, len(value)
	for start < end && (value[start] == ' ' || value[start] == '\t') {
		start++
	}
	for end > start && (value[end-1] == ' ' || value[end-1] == '\t') {
		end--
	}
	return value[start:end]
}
