package web

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/codelif/pi-router/internal/smb"
	"github.com/codelif/pi-router/internal/vpscache"
)

const (
	chunkSize       = 1 << 20
	chunkProfile    = "br6-1m-v2"
	capabilityLife  = vpscache.MaxCapabilityLifetime
	chunkCacheable  = "X-Pi-Cacheable"
	chunkAuthScheme = "Pi-Chunk "
	maxVersionBytes = 32 << 20
)

var (
	errSourceChanged    = errors.New("source changed while checksumming")
	errManifestTooLarge = errors.New("progressive manifest metadata is too large")
)

type fileVersion struct {
	objectID string
	host     string
	path     smb.Path
	scope    string
	digest   string
	chunks   [][sha256.Size]byte
	size     int64
	mtime    time.Time
	profile  string
	public   bool
	expires  time.Time
}

type versionStore struct {
	mu       sync.Mutex
	entries  map[string]*list.Element
	order    *list.List
	limit    int
	bytes    int64
	maxBytes int64
	now      func() time.Time
}

type versionEntry struct {
	id      string
	version *fileVersion
}

func newVersionStore(limit int, maxBytes int64) *versionStore {
	return &versionStore{entries: make(map[string]*list.Element), order: list.New(), limit: limit,
		maxBytes: maxBytes, now: time.Now}
}

func (s *versionStore) Put(version *fileVersion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	metadataBytes := int64(len(version.chunks)) * sha256.Size
	if metadataBytes > s.maxBytes {
		return
	}
	for s.order.Len() >= s.limit || s.bytes+metadataBytes > s.maxBytes {
		s.removeLocked(s.order.Back())
	}
	s.entries[version.objectID] = s.order.PushFront(&versionEntry{id: version.objectID, version: version})
	s.bytes += metadataBytes
}

func (s *versionStore) Get(id string) (*fileVersion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	element := s.entries[id]
	if element == nil {
		return nil, false
	}
	version := element.Value.(*versionEntry).version
	if !s.now().Before(version.expires) {
		s.removeLocked(element)
		return nil, false
	}
	s.order.MoveToFront(element)
	return version, true
}

func (s *versionStore) sweepLocked() {
	for element := s.order.Back(); element != nil; {
		previous := element.Prev()
		if !s.now().Before(element.Value.(*versionEntry).version.expires) {
			s.removeLocked(element)
		}
		element = previous
	}
}

func (s *versionStore) removeLocked(element *list.Element) {
	if element == nil {
		return
	}
	s.order.Remove(element)
	entry := element.Value.(*versionEntry)
	s.bytes -= int64(len(entry.version.chunks)) * sha256.Size
	delete(s.entries, entry.id)
}

type manifestFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  manifestResult
}

type manifestResult struct {
	version    *fileVersion
	capability string
	err        error
}

func (b *Browser) handleDownloadManifest(w http.ResponseWriter, r *http.Request) {
	if !checkRequestOrigin(r) {
		writeError(w, http.StatusForbidden, "forbidden", "cross-origin request rejected")
		return
	}
	var params struct {
		Host string `json:"host"`
		Path string `json:"path"`
	}
	if !decode(w, r, &params) {
		return
	}
	host, cred, ok := b.resolveID(w, r, params.Host)
	if !ok {
		return
	}
	path, err := smb.ParsePath(params.Path)
	if err != nil {
		writeBrowseError(w, err)
		return
	}
	if path.Rest == "" {
		writeError(w, http.StatusBadRequest, "invalid", "that names a share, not a file")
		return
	}
	if !b.manifestRate.Allow(b.source(r)) {
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many files are being prepared from this address. Try again shortly.")
		return
	}

	key := host.ID + "\x00" + path.String() + "\x00" + cred.Fingerprint()
	flight := b.joinManifestFlight(key, host, cred, path, b.source(r))
	defer b.leaveManifestFlight(flight)
	select {
	case <-r.Context().Done():
		return
	case <-flight.done:
	}
	result := flight.result
	if result.err != nil {
		if errors.Is(result.err, errSourceChanged) {
			writeError(w, http.StatusConflict, "stale", "the file changed while its checksum was being computed")
			return
		}
		if errors.Is(result.err, errManifestTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "This file is too large for progressive download metadata. The normal download is still available.")
			return
		}
		writeBrowseError(w, result.err)
		return
	}
	version := result.version
	name := version.path.Rest
	if index := strings.LastIndexByte(name, '/'); index >= 0 {
		name = name[index+1:]
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"filename":     name,
		"size":         version.size,
		"mtime":        version.mtime.Unix(),
		"digest":       version.digest,
		"chunk_size":   chunkSize,
		"chunk_count":  len(version.chunks),
		"chunk_hashes": encodeChunkHashes(version.chunks),
		"profile":      version.profile,
		"public":       version.public,
		"cacheable":    version.public,
		"relayed":      b.relayed(r),
		"capability":   result.capability,
	})
}

func (b *Browser) joinManifestFlight(key string, host smb.Host, cred smb.Credential, path smb.Path, source string) *manifestFlight {
	b.manifestMu.Lock()
	if existing := b.manifestFlights[key]; existing != nil {
		existing.waiters++
		b.manifestMu.Unlock()
		return existing
	}
	ctx, cancel := context.WithCancel(context.Background())
	flight := &manifestFlight{done: make(chan struct{}), cancel: cancel, waiters: 1}
	b.manifestFlights[key] = flight
	b.manifestMu.Unlock()

	go func() {
		result := b.buildManifest(ctx, host, cred, path, source)
		b.manifestMu.Lock()
		flight.result = result
		delete(b.manifestFlights, key)
		close(flight.done)
		b.manifestMu.Unlock()
	}()
	return flight
}

func (b *Browser) leaveManifestFlight(flight *manifestFlight) {
	b.manifestMu.Lock()
	defer b.manifestMu.Unlock()
	flight.waiters--
	if flight.waiters != 0 {
		return
	}
	select {
	case <-flight.done:
	default:
		flight.cancel()
	}
}

func (b *Browser) buildManifest(ctx context.Context, host smb.Host, cred smb.Credential, path smb.Path, source string) manifestResult {
	release, reason := b.transfers.Acquire(source)
	if release == nil {
		return manifestResult{err: &smb.Error{Code: smb.CodeBusy, Message: reason}}
	}
	defer release()
	if !b.acquireChecksum(ctx) {
		return manifestResult{err: ctx.Err()}
	}
	defer b.releaseChecksum()

	version, err := b.hashStableFile(ctx, host, cred, path)
	if err != nil {
		b.noteAuthFailure(ctx, host, err)
		return manifestResult{err: err}
	}
	token, err := b.signVersion(version)
	if err != nil {
		return manifestResult{err: &smb.Error{Code: smb.CodeInternal, Message: "Could not sign that download."}}
	}
	b.versions.Put(version)
	return manifestResult{version: version, capability: token}
}

func (b *Browser) hashStableFile(ctx context.Context, host smb.Host, cred smb.Credential, path smb.Path) (*fileVersion, error) {
	for attempt := 0; attempt < 2; attempt++ {
		version, beforeSize, beforeTime, readErr := b.hashFile(ctx, host, cred, path)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if beforeTime.IsZero() && readErr != nil && !errors.Is(readErr, errSourceChanged) {
			return nil, readErr
		}
		after, statErr := b.backend.Open(ctx, host, cred, path)
		changed := statErr != nil
		if statErr == nil {
			changed = after.Size() != beforeSize || !after.ModTime().Equal(beforeTime)
			after.Close()
		}
		if changed || errors.Is(readErr, errSourceChanged) {
			if attempt == 0 {
				continue
			}
			return nil, errSourceChanged
		}
		if readErr != nil {
			return nil, readErr
		}
		return version, nil
	}
	return nil, errSourceChanged
}

func (b *Browser) hashFile(ctx context.Context, host smb.Host, cred smb.Credential, path smb.Path) (*fileVersion, int64, time.Time, error) {
	file, err := b.backend.Open(ctx, host, cred, path)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	defer file.Close()
	size, mtime := file.Size(), file.ModTime()
	if size < 0 {
		return nil, size, mtime, &smb.Error{Code: smb.CodeInternal, Message: "The file server reported an invalid file size."}
	}
	count := uint64(size) / chunkSize
	if uint64(size)%chunkSize != 0 {
		count++
	}
	if count > uint64(maxVersionBytes/sha256.Size) {
		return nil, size, mtime, errManifestTooLarge
	}
	chunks := make([][sha256.Size]byte, 0, int(min(count, 1024)))
	full := sha256.New()
	buffer := make([]byte, chunkSize)
	remaining := size
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return nil, size, mtime, err
		}
		length := int64(chunkSize)
		if remaining < length {
			length = remaining
		}
		raw := buffer[:int(length)]
		if _, err := io.ReadFull(file, raw); err != nil {
			return nil, size, mtime, errSourceChanged
		}
		_, _ = full.Write(raw)
		chunks = append(chunks, sha256.Sum256(raw))
		remaining -= length
	}
	var extra [1]byte
	if n, err := file.Read(extra[:]); n != 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return nil, size, mtime, errSourceChanged
	}
	objectRaw := make([]byte, 16)
	if _, err := rand.Read(objectRaw); err != nil {
		return nil, size, mtime, err
	}
	return &fileVersion{
		objectID: hex.EncodeToString(objectRaw), host: host.ID, path: path,
		scope: cred.Fingerprint(), digest: hex.EncodeToString(full.Sum(nil)), chunks: chunks,
		size: size, mtime: mtime, profile: chunkProfile, public: host.Auth == smb.AuthRouter,
		expires: time.Now().Add(capabilityLife),
	}, size, mtime, nil
}

func encodeChunkHashes(chunks [][sha256.Size]byte) string {
	if len(chunks) == 0 {
		return ""
	}
	raw := make([]byte, len(chunks)*sha256.Size)
	for index := range chunks {
		copy(raw[index*sha256.Size:], chunks[index][:])
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (b *Browser) signVersion(version *fileVersion) (string, error) {
	issued := time.Now()
	version.expires = issued.Add(capabilityLife)
	return b.signer.Sign(vpscache.CapabilityClaims{
		ObjectID: version.objectID, Digest: version.digest, Size: uint64(version.size),
		ChunkSize: chunkSize, ChunkCount: uint64(len(version.chunks)), Profile: version.profile,
		Public: version.public, Issued: issued.Unix(), Expires: version.expires.Unix(),
	})
}

func (b *Browser) handleChunkKey(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{
		"key_id": b.signer.KeyID(), "public_key": base64.RawURLEncoding.EncodeToString(b.signer.PublicKey()),
	})
}

func (b *Browser) handlePublicChunk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	version, claims, ok := b.authorizeChunk(w, r, true)
	if !ok {
		return
	}
	configured, exists := b.cfg.Host(version.host)
	if !exists || configured.Auth != string(smb.AuthRouter) {
		writeError(w, http.StatusForbidden, "forbidden", "that capability is not public")
		return
	}
	cred, err := b.routerAccount(r.Context())
	if err != nil {
		writeBrowseError(w, err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(version.scope), []byte(cred.Fingerprint())) != 1 {
		writeError(w, http.StatusConflict, "stale", "the file-server credential has changed")
		return
	}
	b.serveVerifiedChunk(w, r, version, claims, b.toSMBHost(configured), cred, true)
}

func (b *Browser) handlePrivateChunk(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store, no-transform")
	version, claims, ok := b.authorizeChunk(w, r, false)
	if !ok {
		return
	}
	configured, exists := b.cfg.Host(version.host)
	if !exists || configured.Auth != string(smb.AuthUser) {
		writeError(w, http.StatusForbidden, "forbidden", "that capability is not private")
		return
	}
	cred, signedIn := b.sessions.Lookup(browseToken(r), version.host)
	if !signedIn {
		writeError(w, http.StatusUnauthorized, "needs_credentials", "Sign in again to continue this download.")
		return
	}
	if subtle.ConstantTimeCompare([]byte(version.scope), []byte(cred.Fingerprint())) != 1 {
		writeError(w, http.StatusForbidden, "forbidden", "this download belongs to a different browse session")
		return
	}
	b.serveVerifiedChunk(w, r, version, claims, b.toSMBHost(configured), cred, false)
}

func (b *Browser) authorizeChunk(w http.ResponseWriter, r *http.Request, public bool) (*fileVersion, vpscache.CapabilityClaims, bool) {
	digest, chunk, profile, err := parseChunkQuery(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid", err.Error())
		return nil, vpscache.CapabilityClaims{}, false
	}
	token, err := chunkToken(r.Header)
	if err != nil {
		writeError(w, http.StatusForbidden, "forbidden", "invalid chunk capability")
		return nil, vpscache.CapabilityClaims{}, false
	}
	claims, err := vpscache.VerifyCapability(token, b.signer.PublicKey(), time.Now())
	if err != nil || claims.Public != public || claims.Digest != digest || claims.Profile != profile || chunk >= claims.ChunkCount {
		writeError(w, http.StatusForbidden, "forbidden", "invalid chunk capability")
		return nil, vpscache.CapabilityClaims{}, false
	}
	version, ok := b.versions.Get(claims.ObjectID)
	if !ok || !versionMatchesClaims(version, claims) {
		writeError(w, http.StatusGone, "expired", "that download capability is no longer available")
		return nil, vpscache.CapabilityClaims{}, false
	}
	return version, claims, true
}

func versionMatchesClaims(version *fileVersion, claims vpscache.CapabilityClaims) bool {
	return version.objectID == claims.ObjectID && version.digest == claims.Digest &&
		uint64(version.size) == claims.Size && claims.ChunkSize == chunkSize &&
		uint64(len(version.chunks)) == claims.ChunkCount && version.profile == claims.Profile &&
		version.public == claims.Public && version.expires.Unix() == claims.Expires
}

func parseChunkQuery(query url.Values) (string, uint64, string, error) {
	if len(query) != 3 || len(query["digest"]) != 1 || len(query["chunk"]) != 1 || len(query["profile"]) != 1 {
		return "", 0, "", errors.New("digest, chunk, and profile are required exactly once")
	}
	digest := query.Get("digest")
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || strings.ToLower(digest) != digest {
		return "", 0, "", errors.New("digest must be a full lowercase SHA-256 digest")
	}
	chunkText := query.Get("chunk")
	chunk, err := strconv.ParseUint(chunkText, 10, 64)
	if err != nil || strconv.FormatUint(chunk, 10) != chunkText {
		return "", 0, "", errors.New("chunk must be a canonical non-negative integer")
	}
	profile := query.Get("profile")
	if profile != chunkProfile {
		return "", 0, "", errors.New("chunk profile is invalid")
	}
	return digest, chunk, profile, nil
}

func chunkToken(header http.Header) (string, error) {
	values := header.Values("Authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], chunkAuthScheme) {
		return "", errors.New("missing capability")
	}
	token := strings.TrimPrefix(values[0], chunkAuthScheme)
	if token == "" || strings.TrimSpace(token) != token || strings.ContainsAny(token, " \t,") {
		return "", errors.New("malformed capability")
	}
	return token, nil
}

func (b *Browser) serveVerifiedChunk(w http.ResponseWriter, r *http.Request, version *fileVersion, claims vpscache.CapabilityClaims, host smb.Host, cred smb.Credential, public bool) {
	relayed := b.relayed(r)
	if b.usage.Exhausted(relayed) {
		writeError(w, http.StatusServiceUnavailable, "budget", "the relayed file-browser allowance is exhausted")
		return
	}
	release, reason := b.transfers.Acquire(b.source(r))
	if release == nil {
		writeError(w, http.StatusServiceUnavailable, "busy", reason)
		return
	}
	defer release()
	if !b.acquireChecksum(r.Context()) {
		return
	}
	defer b.releaseChecksum()

	index := mustChunkIndex(r.URL.Query().Get("chunk"))
	start64 := uint64(claims.ChunkSize) * index
	remaining := claims.Size - start64
	rawLength := uint64(claims.ChunkSize)
	if remaining < rawLength {
		rawLength = remaining
	}
	file, err := b.backend.Open(r.Context(), host, cred, version.path)
	if err != nil {
		b.noteAuthFailure(r.Context(), host, err)
		writeBrowseError(w, err)
		return
	}
	defer file.Close()
	if file.Size() != version.size || !file.ModTime().Equal(version.mtime) {
		writeError(w, http.StatusConflict, "stale", "the source file has changed")
		return
	}
	if _, err := file.Seek(int64(start64), io.SeekStart); err != nil {
		writeBrowseError(w, err)
		return
	}
	raw := make([]byte, int(rawLength))
	if _, err := io.ReadFull(file, raw); err != nil {
		writeError(w, http.StatusConflict, "stale", "the source file has changed")
		return
	}
	sum := sha256.Sum256(raw)
	if subtle.ConstantTimeCompare(sum[:], version.chunks[index][:]) != 1 {
		writeError(w, http.StatusConflict, "stale", "the source chunk has changed")
		return
	}

	var compressed bytes.Buffer
	encoder := brotli.NewWriterLevel(&compressed, 6)
	_, writeErr := encoder.Write(raw)
	closeErr := encoder.Close()
	if writeErr != nil || closeErr != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not encode that chunk")
		return
	}
	body := raw
	encoding := ""
	if compressed.Len() < len(raw) {
		body = compressed.Bytes()
		encoding = "br"
	}

	header := w.Header()
	header.Set("Cache-Control", "no-store, no-transform")
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	header.Set(vpscache.HeaderFileDigest, version.digest)
	header.Set(vpscache.HeaderChunkIndex, strconv.FormatUint(index, 10))
	header.Set(vpscache.HeaderChunkProfile, version.profile)
	header.Set(vpscache.HeaderRawLength, strconv.FormatUint(rawLength, 10))
	if public {
		header.Set(chunkCacheable, "public")
	}
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
	}
	w.WriteHeader(http.StatusOK)
	written := 0
	if r.Method == http.MethodGet {
		written, _ = w.Write(body)
	}
	b.usage.Record(host.ID, relayed, int64(written), 1)
}

func mustChunkIndex(value string) uint64 {
	parsed, _ := strconv.ParseUint(value, 10, 64)
	return parsed
}

func (b *Browser) acquireChecksum(ctx context.Context) bool {
	select {
	case b.checksums <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (b *Browser) releaseChecksum() { <-b.checksums }
