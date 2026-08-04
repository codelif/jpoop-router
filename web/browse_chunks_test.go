package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codelif/pi-router/internal/ipc"
	"github.com/codelif/pi-router/internal/smb"
	"github.com/codelif/pi-router/internal/vpscache"
)

type manifestBody struct {
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	Digest      string `json:"digest"`
	ChunkSize   int    `json:"chunk_size"`
	ChunkCount  int    `json:"chunk_count"`
	ChunkHashes string `json:"chunk_hashes"`
	Profile     string `json:"profile"`
	Public      bool   `json:"public"`
	Cacheable   bool   `json:"cacheable"`
	Relayed     bool   `json:"relayed"`
	Capability  string `json:"capability"`
}

func requestManifest(t *testing.T, browser *Browser, host, path string, cookie *http.Cookie) (*httptest.ResponseRecorder, manifestBody) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"host": host, "path": path})
	request := httptest.NewRequest(http.MethodPost, "/api/browse/download-manifest", bytes.NewReader(body))
	request.RemoteAddr = "192.168.50.42:5000"
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	browser.handleDownloadManifest(response, request)
	var manifest manifestBody
	if response.Code == http.StatusOK {
		if err := json.Unmarshal(response.Body.Bytes(), &manifest); err != nil {
			t.Fatal(err)
		}
	}
	return response, manifest
}

func requestChunk(browser *Browser, handler func(http.ResponseWriter, *http.Request), manifest manifestBody, chunk uint64, cookie *http.Cookie, remote string) *httptest.ResponseRecorder {
	return requestChunkMethod(browser, handler, http.MethodGet, manifest, chunk, cookie, remote)
}

func requestChunkMethod(browser *Browser, handler func(http.ResponseWriter, *http.Request), method string, manifest manifestBody, chunk uint64, cookie *http.Cookie, remote string) *httptest.ResponseRecorder {
	query := url.Values{
		"digest": {manifest.Digest}, "chunk": {strconvFormat(chunk)}, "profile": {manifest.Profile},
	}
	request := httptest.NewRequest(method, "/api/browse/chunk/public?"+query.Encode(), nil)
	request.RemoteAddr = remote
	request.Header.Set("Authorization", "Pi-Chunk "+manifest.Capability)
	if cookie != nil {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	handler(response, request)
	return response
}

func strconvFormat(value uint64) string {
	return fmt.Sprintf("%d", value)
}

func TestPublicManifestChunkCompressionAndEncodedUsage(t *testing.T) {
	browser := newTestBrowser(t)
	response, manifest := requestManifest(t, browser, "fileserver2", "Software/notes.txt", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("manifest status = %d: %s", response.Code, response.Body.String())
	}
	if !manifest.Public || !manifest.Cacheable || manifest.Size != 2048 || manifest.ChunkCount != 1 || manifest.ChunkSize != chunkSize {
		t.Fatalf("manifest = %+v", manifest)
	}
	chunk := requestChunk(browser, browser.handlePublicChunk, manifest, 0, nil, "127.0.0.1:5000")
	if chunk.Code != http.StatusOK {
		t.Fatalf("chunk status = %d: %s", chunk.Code, chunk.Body.String())
	}
	if chunk.Header().Get("Content-Encoding") != "br" || chunk.Header().Get(chunkCacheable) != "public" {
		t.Fatalf("chunk headers = %v", chunk.Header())
	}
	if chunk.Header().Get("Cache-Control") != "no-store, no-transform" ||
		chunk.Header().Get(vpscache.HeaderRawLength) != "2048" {
		t.Fatalf("chunk cache/raw headers = %v", chunk.Header())
	}
	used, _ := browser.usage.Remaining()
	if used != int64(chunk.Body.Len()) {
		t.Fatalf("usage = %d, encoded body = %d", used, chunk.Body.Len())
	}
	head := requestChunkMethod(browser, browser.handlePublicChunk, http.MethodHead, manifest, 0, nil, "127.0.0.1:5000")
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != chunk.Header().Get("Content-Length") {
		t.Fatalf("HEAD chunk = %d, body %d, length %q", head.Code, head.Body.Len(), head.Header().Get("Content-Length"))
	}
	if after, _ := browser.usage.Remaining(); after != used {
		t.Fatalf("HEAD counted %d payload bytes, total changed from %d to %d", after-used, used, after)
	}
}

func TestPrivateManifestRequiresMatchingLiveSession(t *testing.T) {
	browser := newTestBrowser(t)
	password := browser.backend.(*smb.Memory).Password
	credential := smb.Credential{Username: "student", Password: password}
	token, _ := browser.sessions.Create("fileserver", credential)
	cookie := &http.Cookie{Name: browseCookie, Value: token}
	response, manifest := requestManifest(t, browser, "fileserver", "Software/notes.txt", cookie)
	if response.Code != http.StatusOK || manifest.Public || manifest.Cacheable {
		t.Fatalf("private manifest = %d %+v: %s", response.Code, manifest, response.Body.String())
	}
	if public := requestChunk(browser, browser.handlePublicChunk, manifest, 0, nil, "192.168.50.42:5000"); public.Code != http.StatusForbidden {
		t.Fatalf("private capability on public route = %d", public.Code)
	}
	if missing := requestChunk(browser, browser.handlePrivateChunk, manifest, 0, nil, "192.168.50.42:5000"); missing.Code != http.StatusUnauthorized {
		t.Fatalf("private chunk without session = %d", missing.Code)
	}
	chunk := requestChunk(browser, browser.handlePrivateChunk, manifest, 0, cookie, "192.168.50.42:5000")
	if chunk.Code != http.StatusOK || chunk.Header().Get(chunkCacheable) != "" {
		t.Fatalf("private chunk = %d, headers %v", chunk.Code, chunk.Header())
	}
	otherToken, _ := browser.sessions.Create("fileserver", smb.Credential{Username: "other", Password: password})
	otherCookie := &http.Cookie{Name: browseCookie, Value: otherToken}
	if other := requestChunk(browser, browser.handlePrivateChunk, manifest, 0, otherCookie, "192.168.50.42:5000"); other.Code != http.StatusForbidden {
		t.Fatalf("private chunk under another credential scope = %d", other.Code)
	}
	browser.sessions.Forget(token)
	if expired := requestChunk(browser, browser.handlePrivateChunk, manifest, 0, cookie, "192.168.50.42:5000"); expired.Code != http.StatusUnauthorized {
		t.Fatalf("private chunk after sign-out = %d", expired.Code)
	}
}

type blobBackend struct {
	mu           sync.Mutex
	data         []byte
	mtime        time.Time
	readBytes    atomic.Int64
	opens        atomic.Int32
	readStarted  chan struct{}
	readGate     chan struct{}
	cancelled    chan struct{}
	reportedSize int64
	mutateOnce   func(*blobBackend)
	startOnce    sync.Once
	mutate       sync.Once
}

func (b *blobBackend) List(context.Context, smb.Host, smb.Credential, smb.Path) (smb.Listing, error) {
	return smb.Listing{}, nil
}
func (b *blobBackend) Close() error { return nil }
func (b *blobBackend) Open(ctx context.Context, _ smb.Host, _ smb.Credential, _ smb.Path) (smb.File, error) {
	b.opens.Add(1)
	b.mu.Lock()
	data := append([]byte(nil), b.data...)
	mtime := b.mtime
	b.mu.Unlock()
	size := int64(len(data))
	if b.reportedSize > 0 {
		size = b.reportedSize
	}
	return &blobFile{Reader: bytes.NewReader(data), ctx: ctx, backend: b, size: size, mtime: mtime}, nil
}

type blobFile struct {
	*bytes.Reader
	ctx     context.Context
	backend *blobBackend
	size    int64
	mtime   time.Time
}

func (f *blobFile) Read(p []byte) (int, error) {
	if f.backend.readStarted != nil {
		f.backend.startOnce.Do(func() { close(f.backend.readStarted) })
	}
	if f.backend.readGate != nil {
		select {
		case <-f.backend.readGate:
		case <-f.ctx.Done():
			if f.backend.cancelled != nil {
				select {
				case <-f.backend.cancelled:
				default:
					close(f.backend.cancelled)
				}
			}
			return 0, f.ctx.Err()
		}
	}
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := f.Reader.Read(p)
	f.backend.readBytes.Add(int64(n))
	if n > 0 && f.Reader.Len() == 0 && f.backend.mutateOnce != nil {
		f.backend.mutate.Do(func() { f.backend.mutateOnce(f.backend) })
	}
	return n, err
}
func (f *blobFile) Close() error       { return nil }
func (f *blobFile) Size() int64        { return f.size }
func (f *blobFile) ModTime() time.Time { return f.mtime }

func browserWithBlob(t *testing.T, data []byte) (*Browser, *blobBackend) {
	t.Helper()
	browser := newTestBrowser(t)
	backend := &blobBackend{data: append([]byte(nil), data...), mtime: time.Unix(1_700_000_000, 0)}
	browser.backend = backend
	return browser, backend
}

func TestManifestFreshRehashSingleflightAndMetadataRetry(t *testing.T) {
	data := bytes.Repeat([]byte("checksum"), 1024)
	browser, backend := browserWithBlob(t, data)
	firstResponse, first := requestManifest(t, browser, "fileserver2", "Share/file.bin", nil)
	secondResponse, second := requestManifest(t, browser, "fileserver2", "Share/file.bin", nil)
	if firstResponse.Code != http.StatusOK || secondResponse.Code != http.StatusOK {
		t.Fatalf("sequential manifests = %d/%d", firstResponse.Code, secondResponse.Code)
	}
	firstClaims, _ := vpscache.ParseCapability(first.Capability)
	secondClaims, _ := vpscache.ParseCapability(second.Capability)
	if firstClaims.ObjectID == secondClaims.ObjectID || backend.readBytes.Load() != int64(len(data)*2) {
		t.Fatalf("sequential object ids/bytes = %s/%s, %d", firstClaims.ObjectID, secondClaims.ObjectID, backend.readBytes.Load())
	}

	blockedBrowser, blocked := browserWithBlob(t, data)
	blocked.readStarted = make(chan struct{})
	blocked.readGate = make(chan struct{})
	results := make(chan manifestBody, 2)
	go func() {
		_, manifest := requestManifest(t, blockedBrowser, "fileserver2", "Share/file.bin", nil)
		results <- manifest
	}()
	<-blocked.readStarted
	go func() {
		_, manifest := requestManifest(t, blockedBrowser, "fileserver2", "Share/file.bin", nil)
		results <- manifest
	}()
	time.Sleep(20 * time.Millisecond)
	close(blocked.readGate)
	a, b := <-results, <-results
	aClaims, _ := vpscache.ParseCapability(a.Capability)
	bClaims, _ := vpscache.ParseCapability(b.Capability)
	if aClaims.ObjectID != bClaims.ObjectID || blocked.readBytes.Load() != int64(len(data)) {
		t.Fatalf("singleflight ids/bytes = %s/%s, %d", aClaims.ObjectID, bClaims.ObjectID, blocked.readBytes.Load())
	}

	retryBrowser, retry := browserWithBlob(t, []byte("old-content"))
	retry.mutateOnce = func(b *blobBackend) {
		b.mu.Lock()
		b.data = []byte("new-content")
		b.mtime = b.mtime.Add(time.Second)
		b.mu.Unlock()
	}
	response, manifest := requestManifest(t, retryBrowser, "fileserver2", "Share/file.bin", nil)
	want := sha256.Sum256([]byte("new-content"))
	if response.Code != http.StatusOK || manifest.Digest != hex.EncodeToString(want[:]) || retry.readBytes.Load() != 22 {
		t.Fatalf("retry manifest = %d %+v, bytes %d", response.Code, manifest, retry.readBytes.Load())
	}
}

func TestManifestCancellationStopsDetachedRead(t *testing.T) {
	browser, backend := browserWithBlob(t, []byte("blocked"))
	backend.readStarted = make(chan struct{})
	backend.readGate = make(chan struct{})
	backend.cancelled = make(chan struct{})
	body := strings.NewReader(`{"host":"fileserver2","path":"Share/file.bin"}`)
	request := httptest.NewRequest(http.MethodPost, "/api/browse/download-manifest", body)
	request.RemoteAddr = "192.168.50.42:5000"
	ctx, cancel := context.WithCancel(request.Context())
	request = request.WithContext(ctx)
	done := make(chan struct{})
	go func() {
		browser.handleDownloadManifest(httptest.NewRecorder(), request)
		close(done)
	}()
	<-backend.readStarted
	cancel()
	select {
	case <-backend.cancelled:
	case <-time.After(time.Second):
		t.Fatal("cancelling the only waiter did not stop the SMB read")
	}
	<-done
}

func TestExactLastZeroIdentityAndStaleChunks(t *testing.T) {
	data := bytes.Repeat([]byte("A"), chunkSize+17)
	browser, backend := browserWithBlob(t, data)
	response, manifest := requestManifest(t, browser, "fileserver2", "Share/file.bin", nil)
	if response.Code != http.StatusOK || manifest.ChunkCount != 2 {
		t.Fatalf("manifest = %d %+v", response.Code, manifest)
	}
	last := requestChunk(browser, browser.handlePublicChunk, manifest, 1, nil, "192.168.50.42:5000")
	if last.Code != http.StatusOK || last.Header().Get(vpscache.HeaderRawLength) != "17" {
		t.Fatalf("last chunk = %d, headers %v", last.Code, last.Header())
	}
	backend.mu.Lock()
	backend.data[0] = 'B'
	backend.mu.Unlock()
	stale := requestChunk(browser, browser.handlePublicChunk, manifest, 0, nil, "192.168.50.42:5000")
	if stale.Code != http.StatusConflict || stale.Body.Len() == 0 || stale.Header().Get(vpscache.HeaderFileDigest) != "" {
		t.Fatalf("stale chunk = %d %q", stale.Code, stale.Body.String())
	}

	zeroBrowser, _ := browserWithBlob(t, nil)
	zeroResponse, zero := requestManifest(t, zeroBrowser, "fileserver2", "Share/empty.bin", nil)
	if zeroResponse.Code != http.StatusOK || zero.Size != 0 || zero.ChunkCount != 0 {
		t.Fatalf("zero manifest = %d %+v", zeroResponse.Code, zero)
	}
	if zero.ChunkHashes != "" {
		t.Fatalf("zero-byte chunk hashes = %q, want empty", zero.ChunkHashes)
	}

	random := make([]byte, chunkSize)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	identityBrowser, _ := browserWithBlob(t, random)
	_, identityManifest := requestManifest(t, identityBrowser, "fileserver2", "Share/random.bin", nil)
	identity := requestChunk(identityBrowser, identityBrowser.handlePublicChunk, identityManifest, 0, nil, "192.168.50.42:5000")
	if identity.Code != http.StatusOK || identity.Header().Get("Content-Encoding") != "" || identity.Body.Len() != chunkSize {
		t.Fatalf("identity chunk = %d, encoding %q, size %d", identity.Code, identity.Header().Get("Content-Encoding"), identity.Body.Len())
	}
}

func TestManifestCarriesEveryRawChunkHash(t *testing.T) {
	data := bytes.Repeat([]byte("hash-me"), chunkSize/7+2)
	browser, _ := browserWithBlob(t, data)
	response, manifest := requestManifest(t, browser, "fileserver2", "Share/file.bin", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("manifest status = %d: %s", response.Code, response.Body.String())
	}
	raw, err := base64.RawURLEncoding.DecodeString(manifest.ChunkHashes)
	if err != nil || len(raw) != manifest.ChunkCount*sha256.Size {
		t.Fatalf("chunk hashes decode = %d bytes, %v", len(raw), err)
	}
	for index := 0; index < manifest.ChunkCount; index++ {
		start := index * chunkSize
		end := min(start+chunkSize, len(data))
		want := sha256.Sum256(data[start:end])
		if !bytes.Equal(raw[index*sha256.Size:(index+1)*sha256.Size], want[:]) {
			t.Fatalf("chunk %d hash does not match raw bytes", index)
		}
	}
}

func TestManifestRejectsOversizedHashVectorBeforeReading(t *testing.T) {
	browser, backend := browserWithBlob(t, nil)
	backend.reportedSize = int64(maxVersionBytes/sha256.Size+1) * chunkSize
	response, _ := requestManifest(t, browser, "fileserver2", "Share/huge.bin", nil)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized manifest status = %d: %s", response.Code, response.Body.String())
	}
	if backend.readBytes.Load() != 0 {
		t.Fatalf("oversized manifest read %d bytes before rejection", backend.readBytes.Load())
	}
}

func TestVersionStoreBoundsAggregateChunkHashBytes(t *testing.T) {
	store := newVersionStore(512, 2*sha256.Size)
	now := time.Now().Add(time.Hour)
	store.Put(&fileVersion{objectID: strings.Repeat("1", 32), chunks: make([][sha256.Size]byte, 2), expires: now})
	store.Put(&fileVersion{objectID: strings.Repeat("2", 32), chunks: make([][sha256.Size]byte, 1), expires: now})
	if _, ok := store.Get(strings.Repeat("1", 32)); ok {
		t.Fatal("version store retained metadata beyond its byte cap")
	}
	if store.bytes != sha256.Size || store.order.Len() != 1 {
		t.Fatalf("version store bytes/records = %d/%d", store.bytes, store.order.Len())
	}
}

func TestManifestRateIsIndependentPerSource(t *testing.T) {
	rate := newManifestRate(2)
	now := time.Unix(1_700_000_000, 0)
	rate.now = func() time.Time { return now }
	if !rate.Allow("a") {
		t.Fatal("manifest rate rejected the first request")
	}
	if !rate.Allow("a") {
		t.Fatal("manifest rate rejected its allowed burst")
	}
	if rate.Allow("a") {
		t.Fatal("manifest rate did not enforce its source bucket")
	}
	if !rate.Allow("b") {
		t.Fatal("one source exhausted another source's manifest bucket")
	}
	now = now.Add(30 * time.Second)
	if !rate.Allow("a") {
		t.Fatal("manifest rate did not refill")
	}
}

func TestManifestRateSourceMapIsBounded(t *testing.T) {
	rate := newManifestRate(1)
	rate.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	for index := 0; index < 4096; index++ {
		if !rate.Allow(fmt.Sprint(index)) {
			t.Fatalf("source %d was refused before the map bound", index)
		}
	}
	if rate.Allow("overflow") || len(rate.buckets) != 4096 {
		t.Fatalf("manifest source map grew to %d entries", len(rate.buckets))
	}
}

func TestSigningKeyPathUsesExistingFallbackOnlyWhenUnset(t *testing.T) {
	fallback := filepath.Join(t.TempDir(), "chunk-key.pem")
	if got := signingKeyPath("/configured/key", fallback); got != "/configured/key" {
		t.Fatalf("configured key = %q", got)
	}
	if got := signingKeyPath("", fallback); got != "" {
		t.Fatalf("missing fallback key = %q", got)
	}
	if err := os.WriteFile(fallback, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := signingKeyPath("", fallback); got != fallback {
		t.Fatalf("existing fallback key = %q", got)
	}
}

func TestManifestAndBrowseSessionMutationsRejectCrossOrigin(t *testing.T) {
	browser := newTestBrowser(t)
	for _, call := range []func(http.ResponseWriter, *http.Request){
		browser.handleDownloadManifest, browser.handleBrowseSignIn, browser.handleBrowseSignOut,
	} {
		request := httptest.NewRequest(http.MethodPost, "https://router.example/api/browse/session", strings.NewReader(`{}`))
		request.Header.Set("Origin", "https://evil.example")
		response := httptest.NewRecorder()
		call(response, request)
		if response.Code != http.StatusForbidden {
			t.Errorf("cross-origin mutation status = %d", response.Code)
		}
	}
}

func TestManifestBodyAndVersionRecordsAreBounded(t *testing.T) {
	browser := newTestBrowser(t)
	request := httptest.NewRequest(http.MethodPost, "/api/browse/download-manifest",
		strings.NewReader(`{"host":"fileserver2","path":"Software/notes.txt","padding":"`+strings.Repeat("x", maxBodySize)+`"}`))
	response := httptest.NewRecorder()
	browser.handleDownloadManifest(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("oversized manifest status = %d", response.Code)
	}

	store := newVersionStore(1, maxVersionBytes)
	now := time.Now()
	store.Put(&fileVersion{objectID: strings.Repeat("1", 32), expires: now.Add(time.Hour)})
	store.Put(&fileVersion{objectID: strings.Repeat("2", 32), expires: now.Add(time.Hour)})
	if _, ok := store.Get(strings.Repeat("1", 32)); ok || store.order.Len() != 1 {
		t.Fatalf("version store retained %d records past its bound", store.order.Len())
	}
}

func TestUsageFlushSeedsWithoutPendingEntries(t *testing.T) {
	dir, err := os.MkdirTemp("", "usage-seed")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "control.sock")
	server, err := ipc.NewServer(ipc.ServerOptions{
		Path: path, AllowedUIDs: map[uint32]string{uint32(os.Getuid()): "test"}, Logger: discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server.Handle(ipc.MethodFileserverUsage, func(context.Context, *ipc.Call) (any, error) {
		calls.Add(1)
		return map[string]int64{"relayed_today": 777}, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { _ = server.Serve(ctx) })
	defer func() {
		cancel()
		_ = server.Close()
		wg.Wait()
	}()
	client := ipc.NewClient(path)
	defer client.Close()
	meter := newUsageMeter(client, 1000)
	if err := meter.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if used, _ := meter.Remaining(); used != 777 || calls.Load() != 1 {
		t.Fatalf("seeded usage/calls = %d/%d, want 777/1", used, calls.Load())
	}
	if err := meter.Flush(t.Context()); err != nil || calls.Load() != 1 {
		t.Fatalf("second empty flush = %v, calls %d", err, calls.Load())
	}
}

var _ io.ReadSeeker = (*blobFile)(nil)
