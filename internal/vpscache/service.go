package vpscache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	HeaderFileDigest    = "X-File-Digest"
	HeaderChunkIndex    = "X-Chunk-Index"
	HeaderChunkProfile  = "X-Chunk-Profile"
	HeaderRawLength     = "X-Raw-Length"
	HeaderCacheable     = "X-Pi-Cacheable"
	maxConcurrentMisses = 16
	maxPendingFlights   = 32
)

var profilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Key is the immutable identity of one encoded chunk object.
type Key struct {
	Digest  string
	Chunk   uint64
	Profile string
}

func (k Key) String() string {
	return k.Digest + ":" + strconv.FormatUint(k.Chunk, 10) + ":" + k.Profile
}

// TokenVerifier is called before both cache hits and misses are served.
type TokenVerifier interface {
	Verify(token string, key Key) (CapabilityClaims, error)
}

// validateOriginResponse is the initial trust boundary: it does not invent a
// token parser, and caches only approval returned by the verified origin.
func validateOriginResponse(response *http.Response, key Key, claims CapabilityClaims) error {
	if response.StatusCode != http.StatusOK {
		return errors.New("origin status is not cacheable")
	}
	if response.Header.Get("Content-Range") != "" {
		return errors.New("partial origin response")
	}
	if encoding := response.Header.Get("Content-Encoding"); encoding != "" && encoding != "br" {
		return errors.New("origin used an unsupported chunk encoding")
	}
	if response.Header.Get(HeaderCacheable) != "public" {
		return errors.New("origin did not explicitly approve public caching")
	}
	if !strings.EqualFold(response.Header.Get(HeaderFileDigest), key.Digest) {
		return errors.New("origin file digest does not match request")
	}
	chunk, err := strconv.ParseUint(response.Header.Get(HeaderChunkIndex), 10, 64)
	if err != nil || chunk != key.Chunk {
		return errors.New("origin chunk index does not match request")
	}
	if response.Header.Get(HeaderChunkProfile) != key.Profile {
		return errors.New("origin chunk profile does not match request")
	}
	rawLength, err := strconv.ParseUint(response.Header.Get(HeaderRawLength), 10, 64)
	wantRaw := uint64(claims.ChunkSize)
	start := key.Chunk * uint64(claims.ChunkSize)
	if remaining := claims.Size - start; remaining < wantRaw {
		wantRaw = remaining
	}
	if err != nil || rawLength == 0 || rawLength != wantRaw {
		return errors.New("origin raw length is missing or invalid")
	}
	return nil
}

type flight struct {
	done    chan struct{}
	waiters int
	result  fetchResult
}

type fetchResult struct {
	path      string
	status    int
	size      int64
	headers   storedHeaders
	cacheable bool
	err       error
}

// Service owns the cache, constrained proxy, and HTTP server.
type Service struct {
	cfg      Config
	origin   *url.URL
	client   *http.Client
	store    *store
	verifier TokenVerifier
	log      *slog.Logger
	ctx      context.Context
	cancel   context.CancelFunc

	flightsMu sync.Mutex
	flights   map[string]*flight
	misses    chan struct{}
	ready     bool

	http *http.Server
}

// New opens and reconciles the cache. A nil verifier installs the production
// verifier backed by the fixed origin's HTTPS key endpoint.
func New(cfg Config, verifier TokenVerifier, logger *slog.Logger) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	origin, _ := cfg.originURL()
	client, err := cfg.httpClient()
	if err != nil {
		return nil, err
	}
	cache, err := openStore(cfg.CacheDir, cfg.CapacityBytes)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		cfg: cfg, origin: origin, client: client, store: cache,
		verifier: verifier, log: logger, ctx: ctx, cancel: cancel,
		flights: make(map[string]*flight), misses: make(chan struct{}, maxConcurrentMisses), ready: true,
	}
	if s.verifier == nil {
		s.verifier = newOriginVerifier(client, origin)
	}
	s.http = &http.Server{
		Addr:              cfg.Listen,
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	return s, nil
}

// ServeHTTP exposes only the public chunk and liveness endpoints.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.EscapedPath() {
	case "/healthz":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "ok\n")
		}
	case "/readyz":
		if !s.ready {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		if verifier, ok := s.verifier.(interface{ Ready(context.Context) error }); ok {
			if err := verifier.Ready(r.Context()); err != nil {
				http.Error(w, "origin not ready", http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "ready\n")
		}
	case publicPath:
		s.handleChunk(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Service) handleChunk(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.RequestURI()) > 8192 || (r.Body != nil && r.Body != http.NoBody) || r.Header.Get("Range") != "" {
		http.Error(w, "invalid chunk request", http.StatusBadRequest)
		return
	}
	if len(r.Header.Values("Cookie")) != 0 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	key, err := parseKey(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	token, err := authorizationToken(r.Header)
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	claims, err := s.verifier.Verify(token, key)
	if errors.Is(err, ErrVerifierUnavailable) {
		http.Error(w, "verifier unavailable", http.StatusBadGateway)
		return
	}
	if err != nil || validateClaims(claims) != nil || !claims.Public ||
		claims.Digest != key.Digest || claims.Profile != key.Profile || key.Chunk >= claims.ChunkCount {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if object, ok := s.store.get(key.String()); ok {
		defer object.Close()
		s.writeObject(w, r, key, object.file, http.StatusOK, object.size, object.headers)
		return
	}

	call := s.joinFlight(key, claims, r)
	defer s.leaveFlight(call)
	select {
	case <-r.Context().Done():
		return
	case <-call.done:
	}
	result := call.result
	if result.err != nil {
		s.log.Warn("chunk origin fetch failed", "key", key.String(), "error", result.err)
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	object, ok := s.store.get(key.String())
	if !ok {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	defer object.Close()
	s.writeObject(w, r, key, object.file, result.status, object.size, object.headers)
}

func parseKey(query url.Values) (Key, error) {
	if len(query) != 3 {
		return Key{}, errors.New("only digest, chunk, and profile are accepted")
	}
	for _, name := range []string{"digest", "chunk", "profile"} {
		if len(query[name]) != 1 {
			return Key{}, fmt.Errorf("exactly one %s is required", name)
		}
	}
	digest := query.Get("digest")
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
		return Key{}, errors.New("digest must be a full lowercase SHA-256 digest")
	}
	chunkText := query.Get("chunk")
	chunk, err := strconv.ParseUint(chunkText, 10, 64)
	if err != nil || strconv.FormatUint(chunk, 10) != chunkText {
		return Key{}, errors.New("chunk must be a canonical non-negative integer")
	}
	profile := query.Get("profile")
	if !profilePattern.MatchString(profile) {
		return Key{}, errors.New("profile is invalid")
	}
	return Key{Digest: digest, Chunk: chunk, Profile: profile}, nil
}

func (s *Service) joinFlight(key Key, claims CapabilityClaims, request *http.Request) *flight {
	cacheKey := key.String()
	s.flightsMu.Lock()
	if existing := s.flights[cacheKey]; existing != nil {
		existing.waiters++
		s.flightsMu.Unlock()
		return existing
	}
	if len(s.flights) >= maxPendingFlights {
		s.flightsMu.Unlock()
		call := &flight{done: make(chan struct{}), waiters: 1,
			result: fetchResult{err: errors.New("too many pending cache fills")}}
		close(call.done)
		return call
	}
	call := &flight{done: make(chan struct{}), waiters: 1}
	s.flights[cacheKey] = call
	s.flightsMu.Unlock()

	requestCopy := request.Clone(s.ctx)
	go func() {
		result := s.fetch(requestCopy, key, claims)
		s.flightsMu.Lock()
		call.result = result
		delete(s.flights, cacheKey)
		close(call.done)
		remove := call.waiters == 0 && !result.cacheable
		s.flightsMu.Unlock()
		if remove {
			_ = os.Remove(result.path)
		}
	}()
	return call
}

func (s *Service) leaveFlight(call *flight) {
	s.flightsMu.Lock()
	call.waiters--
	select {
	case <-call.done:
		remove := call.waiters == 0 && !call.result.cacheable
		path := call.result.path
		s.flightsMu.Unlock()
		if remove {
			_ = os.Remove(path)
		}
	default:
		s.flightsMu.Unlock()
	}
}

func (s *Service) fetch(publicRequest *http.Request, key Key, claims CapabilityClaims) fetchResult {
	select {
	case s.misses <- struct{}{}:
		defer func() { <-s.misses }()
	case <-s.ctx.Done():
		return fetchResult{err: s.ctx.Err()}
	}

	originURL := *s.origin
	originURL.RawQuery = publicRequest.URL.RawQuery
	request, err := http.NewRequestWithContext(s.ctx, http.MethodGet, originURL.String(), nil)
	if err != nil {
		return fetchResult{err: err}
	}
	request.Header.Set("Authorization", publicRequest.Header.Get("Authorization"))
	response, err := s.client.Do(request)
	if err != nil {
		return fetchResult{err: err}
	}
	defer response.Body.Close()
	if err := validateOriginResponse(response, key, claims); err != nil {
		return fetchResult{err: fmt.Errorf("reject origin response: %w", err)}
	}

	maximum := int64(claims.ChunkSize)
	if remaining := claims.Size - key.Chunk*uint64(claims.ChunkSize); remaining < uint64(maximum) {
		maximum = int64(remaining)
	}
	reservation, err := s.store.reserve(maximum)
	if err != nil {
		return fetchResult{err: err}
	}
	defer reservation.release()
	temp, err := s.store.newTemp(reservation)
	if err != nil {
		return fetchResult{err: err}
	}
	path := temp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(path)
		}
	}()

	hash := sha256.New()
	written, copyErr := copyBounded(io.MultiWriter(temp, hash), response.Body, maximum)
	if copyErr == nil && response.ContentLength >= 0 && written != response.ContentLength {
		copyErr = io.ErrUnexpectedEOF
	}
	if copyErr == nil {
		copyErr = temp.Sync()
	}
	if closeErr := temp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return fetchResult{err: fmt.Errorf("read complete origin response: %w", copyErr)}
	}

	headers := storedHeaders{
		ContentEncoding: response.Header.Get("Content-Encoding"),
		ContentType:     response.Header.Get("Content-Type"),
		RawLength:       response.Header.Get(HeaderRawLength),
	}
	result := fetchResult{path: path, status: response.StatusCode, size: written, headers: headers}
	digest := hex.EncodeToString(hash.Sum(nil))
	item, err := s.store.put(key.String(), temp, written, digest, headers, reservation)
	if err != nil {
		return fetchResult{err: err}
	}
	keep = true
	result.path = filepath.Join(s.store.objects, item.File)
	result.cacheable = true
	return result
}

func copyBounded(destination io.Writer, source io.Reader, maximum int64) (int64, error) {
	written, err := io.CopyN(destination, source, maximum)
	if err != nil && !errors.Is(err, io.EOF) {
		return written, err
	}
	if errors.Is(err, io.EOF) {
		return written, nil
	}
	var extra [1]byte
	n, err := io.ReadFull(source, extra[:])
	if n != 0 {
		return written, errors.New("origin response exceeds cache capacity")
	}
	if errors.Is(err, io.EOF) {
		return written, nil
	}
	return written, err
}

func (s *Service) writeObject(w http.ResponseWriter, request *http.Request, key Key, source io.Reader, status int, size int64, headers storedHeaders) {
	if headers.ContentEncoding != "" {
		w.Header().Set("Content-Encoding", headers.ContentEncoding)
	}
	if headers.ContentType != "" {
		w.Header().Set("Content-Type", headers.ContentType)
	}
	if headers.RawLength != "" {
		w.Header().Set(HeaderRawLength, headers.RawLength)
	}
	w.Header().Set(HeaderFileDigest, key.Digest)
	w.Header().Set(HeaderChunkIndex, strconv.FormatUint(key.Chunk, 10))
	w.Header().Set(HeaderChunkProfile, key.Profile)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(status)
	if request.Method == http.MethodGet {
		_, _ = io.Copy(w, source)
	}
}

func authorizationToken(header http.Header) (string, error) {
	values := header.Values("Authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Pi-Chunk ") {
		return "", errors.New("missing chunk authorization")
	}
	token := strings.TrimPrefix(values[0], "Pi-Chunk ")
	if token == "" || strings.TrimSpace(token) != token || strings.ContainsAny(token, " \t,") {
		return "", errors.New("malformed chunk authorization")
	}
	return token, nil
}

// Run binds the configured loopback address and gracefully drains on cancel.
func (s *Service) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = s.http.Shutdown(shutdownCtx)
		case <-done:
		}
	}()
	err = s.http.Serve(listener)
	close(done)
	s.cancel()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close cancels detached origin fills and releases idle origin connections.
func (s *Service) Close() {
	s.cancel()
	if transport, ok := s.client.Transport.(*http.Transport); ok {
		transport.CloseIdleConnections()
	}
}
