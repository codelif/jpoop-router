package vpscache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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
)

const testDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type testVerifier struct {
	chunkSize uint32
}

type unavailableVerifier struct{}

func (unavailableVerifier) Verify(string, Key) (CapabilityClaims, error) {
	return CapabilityClaims{}, fmt.Errorf("%w: origin offline", ErrVerifierUnavailable)
}

func (v testVerifier) Verify(_ string, key Key) (CapabilityClaims, error) {
	chunkSize := v.chunkSize
	if chunkSize == 0 {
		chunkSize = 39
	}
	return CapabilityClaims{
		Version: CapabilityVersion, KeyID: strings.Repeat("a", 32), ObjectID: strings.Repeat("b", 32),
		Digest: key.Digest, Size: (key.Chunk + 1) * uint64(chunkSize), ChunkSize: chunkSize, ChunkCount: key.Chunk + 1,
		Profile: key.Profile, Public: true, Issued: 1, Expires: 2,
	}, nil
}

func newTestService(t *testing.T, handler http.Handler, capacity int64) (*Service, *httptest.Server) {
	t.Helper()
	origin := httptest.NewTLSServer(handler)
	t.Cleanup(origin.Close)
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	caFile := filepath.Join(t.TempDir(), "origin-ca.pem")
	if err := os.WriteFile(caFile, certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Listen:        "127.0.0.1:0",
		CacheDir:      t.TempDir(),
		CapacityBytes: capacity,
		OriginURL:     origin.URL,
		OriginCAFile:  caFile,
	}
	service, err := New(cfg, testVerifier{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	return service, origin
}

func approve(response http.ResponseWriter, request *http.Request, body []byte) {
	approveRaw(response, request, body, "39")
}

func approveRaw(response http.ResponseWriter, request *http.Request, body []byte, rawLength string) {
	response.Header().Set("Cache-Control", "no-store, no-transform")
	response.Header().Set(HeaderCacheable, "public")
	response.Header().Set(HeaderFileDigest, request.URL.Query().Get("digest"))
	response.Header().Set(HeaderChunkIndex, request.URL.Query().Get("chunk"))
	response.Header().Set(HeaderChunkProfile, request.URL.Query().Get("profile"))
	response.Header().Set(HeaderRawLength, rawLength)
	response.Header().Set("Content-Encoding", "br")
	response.Header().Set("Content-Type", "application/octet-stream")
	_, _ = response.Write(body)
}

func chunkURL(digest string, chunk int, profile string) string {
	return fmt.Sprintf("%s?digest=%s&chunk=%d&profile=%s", publicPath, digest, chunk, profile)
}

func perform(service *Service, method, target string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, nil)
	request.Header.Set("Authorization", "Pi-Chunk test-token")
	response := httptest.NewRecorder()
	service.ServeHTTP(response, request)
	return response
}

func TestHitMissAndOriginBoundary(t *testing.T) {
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.URL.Path != originPath {
			t.Errorf("origin path = %q, want %q", request.URL.Path, originPath)
		}
		for _, header := range []string{"Cookie", "Forwarded", "X-Forwarded-For", "X-Real-IP", "Via"} {
			if value := request.Header.Get(header); value != "" {
				t.Errorf("origin received %s = %q", header, value)
			}
		}
		if request.Header.Get("Authorization") != "Pi-Chunk test-token" {
			t.Errorf("origin Authorization was not preserved")
		}
		approve(response, request, []byte("encoded-chunk"))
	}), 1024)

	target := chunkURL(testDigest, 7, "br-v1")
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.Header.Set("Forwarded", "for=attacker")
	request.Header.Set("X-Forwarded-For", "attacker")
	request.Header.Set("X-Real-IP", "attacker")
	request.Header.Set("Via", "attacker")
	request.Header.Set("Authorization", "Pi-Chunk test-token")
	first := httptest.NewRecorder()
	service.ServeHTTP(first, request)
	second := perform(service, http.MethodGet, target)
	head := perform(service, http.MethodHead, target)

	for name, response := range map[string]*httptest.ResponseRecorder{"miss": first, "hit": second, "head": head} {
		if response.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body %q", name, response.Code, response.Body.String())
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store, no-transform" {
			t.Errorf("%s Cache-Control = %q", name, got)
		}
		if got := response.Header().Get("Content-Encoding"); got != "br" {
			t.Errorf("%s Content-Encoding = %q", name, got)
		}
		if got := response.Header().Get("Content-Type"); got != "application/octet-stream" {
			t.Errorf("%s Content-Type = %q", name, got)
		}
		if got := response.Header().Get(HeaderRawLength); got != "39" {
			t.Errorf("%s %s = %q", name, HeaderRawLength, got)
		}
	}
	if first.Body.String() != "encoded-chunk" || second.Body.String() != "encoded-chunk" {
		t.Fatalf("GET bodies = %q and %q", first.Body.String(), second.Body.String())
	}
	if head.Body.Len() != 0 {
		t.Fatalf("HEAD returned %d body bytes", head.Body.Len())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("origin calls = %d, want 1", got)
	}
}

func TestVerifierOutageReturnsGatewayErrorForOriginFallback(t *testing.T) {
	service, _ := newTestService(t, http.NotFoundHandler(), 1024)
	service.verifier = unavailableVerifier{}
	response := perform(service, http.MethodGet, chunkURL(testDigest, 0, "br-v1"))
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusBadGateway)
	}
}

func TestCachedObjectSurvivesRestart(t *testing.T) {
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		approve(response, request, []byte("persistent"))
	}), 1024)
	target := chunkURL(testDigest, 1, "p")
	if response := perform(service, http.MethodGet, target); response.Code != http.StatusOK {
		t.Fatalf("fill status = %d", response.Code)
	}
	service.Close()

	restarted, err := New(service.cfg, testVerifier{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	response := perform(restarted, http.MethodGet, target)
	if response.Code != http.StatusOK || response.Body.String() != "persistent" {
		t.Fatalf("restart response = %d %q", response.Code, response.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("origin calls = %d, want 1", got)
	}
}

func TestObjectLRUUsesActualEncodedBytes(t *testing.T) {
	var mu sync.Mutex
	calls := make(map[string]int)
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		digest := request.URL.Query().Get("digest")
		mu.Lock()
		calls[digest]++
		mu.Unlock()
		approveRaw(response, request, []byte(digest[:4]), "4")
	}), 8)
	service.verifier = testVerifier{chunkSize: 4}

	a := strings.Repeat("a", 64)
	b := strings.Repeat("b", 64)
	c := strings.Repeat("c", 64)
	for _, target := range []string{
		chunkURL(a, 0, "p"),
		chunkURL(b, 0, "p"),
		chunkURL(a, 0, "p"),
		chunkURL(c, 0, "p"),
	} {
		if response := perform(service, http.MethodGet, target); response.Code != http.StatusOK {
			t.Fatalf("request %s: status %d", target, response.Code)
		}
	}
	mu.Lock()
	if calls[a] != 1 || calls[b] != 1 || calls[c] != 1 {
		t.Fatalf("origin calls before eviction check = %#v", calls)
	}
	mu.Unlock()

	if response := perform(service, http.MethodGet, chunkURL(b, 0, "p")); response.Code != http.StatusOK {
		t.Fatalf("evicted request status = %d", response.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls[b] != 2 {
		t.Errorf("evicted object origin calls = %d, want 2", calls[b])
	}
}

func TestTruncatedOriginIsNotServedOrCached(t *testing.T) {
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		response.Header().Set("Cache-Control", "public")
		response.Header().Set(HeaderFileDigest, request.URL.Query().Get("digest"))
		response.Header().Set(HeaderChunkIndex, "0")
		response.Header().Set(HeaderChunkProfile, "p")
		response.Header().Set(HeaderRawLength, "10")
		response.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(response, "short")
	}), 1024)

	for range 2 {
		response := perform(service, http.MethodGet, chunkURL(testDigest, 0, "p"))
		if response.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, body %q", response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "short") {
			t.Fatal("partial origin body was exposed")
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("origin calls = %d, want 2", got)
	}
}

func TestCancelledWaiterDoesNotCancelFill(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		close(started)
		<-release
		approve(response, request, []byte("complete"))
	}), 1024)

	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodGet, chunkURL(testDigest, 0, "p"), nil).WithContext(ctx)
	request.Header.Set("Authorization", "Pi-Chunk test-token")
	done := make(chan struct{})
	go func() {
		service.ServeHTTP(httptest.NewRecorder(), request)
		close(done)
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	close(release)

	response := perform(service, http.MethodGet, chunkURL(testDigest, 0, "p"))
	if response.Code != http.StatusOK || response.Body.String() != "complete" {
		t.Fatalf("second response = %d %q", response.Code, response.Body.String())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("origin calls = %d, want 1", got)
	}
}

func TestConcurrentMissesCoalesce(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		once.Do(func() { close(started) })
		<-release
		approve(response, request, []byte("one-fill"))
	}), 1024)

	const clients = 12
	results := make(chan *httptest.ResponseRecorder, clients)
	for range clients {
		go func() {
			results <- perform(service, http.MethodGet, chunkURL(testDigest, 3, "p"))
		}()
	}
	<-started
	close(release)
	for range clients {
		response := <-results
		if response.Code != http.StatusOK || response.Body.String() != "one-fill" {
			t.Fatalf("response = %d %q", response.Code, response.Body.String())
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("origin calls = %d, want 1", got)
	}
}

func TestRejectsPathsMethodsAndInvalidKeys(t *testing.T) {
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}), 1024)
	tests := []struct {
		method string
		target string
		status int
	}{
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, publicPath + "/", http.StatusNotFound},
		{http.MethodPost, chunkURL(testDigest, 0, "p"), http.StatusMethodNotAllowed},
		{http.MethodGet, publicPath + "?digest=short&chunk=0&profile=p", http.StatusBadRequest},
		{http.MethodGet, publicPath + "?digest=" + testDigest + "&chunk=00&profile=p", http.StatusBadRequest},
		{http.MethodGet, publicPath + "?digest=" + testDigest + "&chunk=0&chunk=1&profile=p", http.StatusBadRequest},
		{http.MethodGet, publicPath + "?digest=" + testDigest + "&chunk=0&profile=../p", http.StatusBadRequest},
	}
	for _, test := range tests {
		response := perform(service, test.method, test.target)
		if response.Code != test.status {
			t.Errorf("%s %s status = %d, want %d", test.method, test.target, response.Code, test.status)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("rejected requests reached origin %d times", calls.Load())
	}
	duplicate := httptest.NewRequest(http.MethodGet, chunkURL(testDigest, 0, "p"), nil)
	duplicate.Header["Authorization"] = []string{"Pi-Chunk one", "Pi-Chunk two"}
	duplicateResponse := httptest.NewRecorder()
	service.ServeHTTP(duplicateResponse, duplicate)
	if duplicateResponse.Code != http.StatusForbidden {
		t.Fatalf("duplicate authorization status = %d", duplicateResponse.Code)
	}
	for _, endpoint := range []string{"/healthz", "/readyz"} {
		if response := perform(service, http.MethodGet, endpoint); response.Code != http.StatusOK {
			t.Errorf("%s status = %d", endpoint, response.Code)
		}
	}
}

func TestPrivateAndErrorResponsesAreNotCached(t *testing.T) {
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		call := calls.Add(1)
		if call <= 2 {
			response.Header().Set("Cache-Control", "private")
			response.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(response, "private")
			return
		}
		response.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(response, "error")
	}), 1024)
	target := chunkURL(testDigest, 0, "p")
	for range 2 {
		response := perform(service, http.MethodGet, target)
		if response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "private") {
			t.Fatalf("private response = %d %q", response.Code, response.Body.String())
		}
	}
	for range 2 {
		response := perform(service, http.MethodGet, target)
		if response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "error") {
			t.Fatalf("error response = %d %q", response.Code, response.Body.String())
		}
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("origin calls = %d, want 4", got)
	}
}

func TestPartialResponsesAreNotCached(t *testing.T) {
	var calls atomic.Int32
	service, _ := newTestService(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		response.Header().Set("Cache-Control", "public")
		response.Header().Set("Content-Range", "bytes 0-3/8")
		response.Header().Set(HeaderFileDigest, request.URL.Query().Get("digest"))
		response.Header().Set(HeaderChunkIndex, "0")
		response.Header().Set(HeaderChunkProfile, "p")
		response.Header().Set(HeaderRawLength, "8")
		response.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(response, "half")
	}), 1024)
	for range 2 {
		response := perform(service, http.MethodGet, chunkURL(testDigest, 0, "p"))
		if response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "half") {
			t.Fatalf("partial response = %d %q", response.Code, response.Body.String())
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("origin calls = %d, want 2", got)
	}
}

func TestStartupReconcilesIncompleteAndCorruptObjects(t *testing.T) {
	dir := t.TempDir()
	cache, err := openStore(dir, 1024)
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := cache.reserve(8)
	if err != nil {
		t.Fatal(err)
	}
	temp, err := cache.newTemp(reserved)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = temp.WriteString("complete")
	_ = temp.Sync()
	_ = temp.Close()
	hash := "eebbf6457e46a7f63acdf9b97390f790ba443d60cfa44b607da7e5c40aa1cc1d"
	item, err := cache.put("key", temp, 8, hash, storedHeaders{RawLength: "8"}, reserved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache.objects, item.File), []byte("corrupt!"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(cache.objects, strings.Repeat("f", 64)+".chunk")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	incompleteIndex := filepath.Join(dir, ".index-crash")
	if err := os.WriteFile(incompleteIndex, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openStore(dir, 1024); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(incompleteIndex); !os.IsNotExist(err) {
		t.Fatalf("incomplete index was not removed: %v", err)
	}
	files, err := os.ReadDir(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("reconciliation left objects: %v", files)
	}
}

func putTestObject(t *testing.T, cache *store, key string, data []byte) {
	t.Helper()
	reserved, err := cache.reserve(int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer reserved.release()
	temp, err := cache.newTemp(reserved)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := temp.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := temp.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := temp.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if _, err := cache.put(key, temp, int64(len(data)), hex.EncodeToString(sum[:]),
		storedHeaders{RawLength: fmt.Sprint(len(data))}, reserved); err != nil {
		t.Fatal(err)
	}
}

func TestStoreReservationsBoundConcurrentTemps(t *testing.T) {
	cache, err := openStore(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	first, err := cache.reserve(6)
	if err != nil {
		t.Fatal(err)
	}
	temp, err := cache.newTemp(first)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = temp.Close()
		_ = os.Remove(temp.Name())
	}()
	if _, err := cache.reserve(5); err == nil {
		t.Fatal("concurrent temp reservations exceeded payload capacity")
	}
	if cache.used+cache.reserved > cache.capacity {
		t.Fatalf("used + reserved = %d, capacity = %d", cache.used+cache.reserved, cache.capacity)
	}
	first.release()
	second, err := cache.reserve(5)
	if err != nil {
		t.Fatal(err)
	}
	second.release()
	if cache.reserved != 0 {
		t.Fatalf("released reservations left %d bytes", cache.reserved)
	}
}

func TestStoreDoesNotEvictOpenObject(t *testing.T) {
	cache, err := openStore(t.TempDir(), 6)
	if err != nil {
		t.Fatal(err)
	}
	putTestObject(t, cache, "active", []byte("123456"))
	object, ok := cache.get("active")
	if !ok {
		t.Fatal("stored object was not readable")
	}
	if _, err := cache.reserve(6); err == nil {
		t.Fatal("reservation evicted an object being served")
	}
	if _, err := os.Stat(object.file.Name()); err != nil {
		t.Fatalf("active object was removed: %v", err)
	}
	if err := object.Close(); err != nil {
		t.Fatal(err)
	}
	reserved, err := cache.reserve(6)
	if err != nil {
		t.Fatal(err)
	}
	defer reserved.release()
	if _, ok := cache.state.Entries["active"]; ok {
		t.Fatal("inactive object was not evicted")
	}
}

func TestStorePersistsAccessTouchOnNextMutation(t *testing.T) {
	cache, err := openStore(t.TempDir(), 16)
	if err != nil {
		t.Fatal(err)
	}
	putTestObject(t, cache, "first", []byte("1234"))
	before, err := os.ReadFile(cache.index)
	if err != nil {
		t.Fatal(err)
	}
	object, ok := cache.get("first")
	if !ok {
		t.Fatal("stored object was not readable")
	}
	if err := object.Close(); err != nil {
		t.Fatal(err)
	}
	afterHit, err := os.ReadFile(cache.index)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, afterHit) {
		t.Fatal("cache hit rewrote the index")
	}
	putTestObject(t, cache, "second", []byte("5678"))
	var persisted diskIndex
	data, err := os.ReadFile(cache.index)
	if err != nil || json.Unmarshal(data, &persisted) != nil {
		t.Fatalf("read mutated index: %v", err)
	}
	if persisted.Entries["first"].Access <= 1 {
		t.Fatalf("later mutation did not persist access touch: %+v", persisted.Entries["first"])
	}
}

func TestPendingUniqueFlightsAreBounded(t *testing.T) {
	release := make(chan struct{})
	service, _ := newTestService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		approve(w, r, []byte("encoded"))
	}), 4096)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	calls := make([]*flight, 0, maxPendingFlights)
	for index := 0; index < maxPendingFlights; index++ {
		digest := fmt.Sprintf("%064x", index+1)
		key := Key{Digest: digest, Chunk: 0, Profile: "p"}
		claims, _ := (testVerifier{}).Verify("", key)
		request := httptest.NewRequest(http.MethodGet, chunkURL(digest, 0, "p"), nil)
		request.Header.Set("Authorization", "Pi-Chunk test-token")
		calls = append(calls, service.joinFlight(key, claims, request))
	}
	service.flightsMu.Lock()
	pending := len(service.flights)
	service.flightsMu.Unlock()
	if pending != maxPendingFlights {
		t.Fatalf("pending flights = %d, want %d", pending, maxPendingFlights)
	}
	extraKey := Key{Digest: strings.Repeat("f", 64), Chunk: 0, Profile: "p"}
	extraClaims, _ := (testVerifier{}).Verify("", extraKey)
	extraRequest := httptest.NewRequest(http.MethodGet, chunkURL(extraKey.Digest, 0, "p"), nil)
	extra := service.joinFlight(extraKey, extraClaims, extraRequest)
	select {
	case <-extra.done:
		if extra.result.err == nil {
			t.Fatal("flight beyond the pending bound did not fail")
		}
	case <-time.After(time.Second):
		t.Fatal("flight beyond the pending bound spawned work")
	}
	service.leaveFlight(extra)
	close(release)
	for _, call := range calls {
		select {
		case <-call.done:
			service.leaveFlight(call)
		case <-time.After(5 * time.Second):
			t.Fatal("bounded flight did not finish")
		}
	}
}

func TestRejectedOriginCreatesNoPayloadTemp(t *testing.T) {
	service, _ := newTestService(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "untrusted")
	}), 1024)
	response := perform(service, http.MethodGet, chunkURL(testDigest, 0, "p"))
	if response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "untrusted") {
		t.Fatalf("response = %d %q", response.Code, response.Body.String())
	}
	files, err := os.ReadDir(service.store.objects)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 || service.store.reserved != 0 {
		t.Fatalf("rejected response left files/reservations: %v/%d", files, service.store.reserved)
	}
}

func TestUnknownKeyRefreshIsThrottled(t *testing.T) {
	now := time.Now()
	current, _ := NewCapabilitySigner("")
	var keyCalls atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != keyPath {
			http.NotFound(w, r)
			return
		}
		keyCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"key_id": current.KeyID(), "public_key": base64.RawURLEncoding.EncodeToString(current.PublicKey()),
		})
	}))
	defer origin.Close()
	originURL, _ := url.Parse(origin.URL)
	verifier := newOriginVerifier(origin.Client(), originURL)
	verifier.now = func() time.Time { return now }
	key := Key{Digest: testDigest, Chunk: 0, Profile: "p"}
	sign := func(signer *CapabilitySigner) string {
		token, err := signer.Sign(CapabilityClaims{
			ObjectID: strings.Repeat("1", 32), Digest: testDigest, Size: 39, ChunkSize: 39,
			ChunkCount: 1, Profile: "p", Public: true, Issued: now.Add(-time.Minute).Unix(),
			Expires: now.Add(time.Hour).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	if _, err := verifier.Verify(sign(current), key); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		unknown, _ := NewCapabilitySigner("")
		if _, err := verifier.Verify(sign(unknown), key); err == nil {
			t.Fatal("unknown key was accepted")
		}
	}
	if got := keyCalls.Load(); got != 2 {
		t.Fatalf("key endpoint calls = %d, want initial load plus one unknown-key refresh", got)
	}
}

func TestProductionVerifierCoversMissHitCookieRefreshAndRestart(t *testing.T) {
	now := time.Now()
	signer, _ := NewCapabilitySigner("")
	other, _ := NewCapabilitySigner("")
	current := signer
	var keyCalls, originCalls atomic.Int32
	var keyMu sync.Mutex
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case keyPath:
			keyCalls.Add(1)
			keyMu.Lock()
			selected := current
			keyMu.Unlock()
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"key_id": selected.KeyID(), "public_key": base64.RawURLEncoding.EncodeToString(selected.PublicKey()),
			})
		case originPath:
			originCalls.Add(1)
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Pi-Chunk ") {
				t.Error("origin did not receive chunk authorization")
			}
			approve(w, r, []byte("encoded"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	caFile := filepath.Join(t.TempDir(), "origin-ca.pem")
	if err := os.WriteFile(caFile, certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Listen: "127.0.0.1:0", CacheDir: t.TempDir(), CapacityBytes: 1024,
		OriginURL: origin.URL, OriginCAFile: caFile}
	service, err := New(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	sign := func(with *CapabilitySigner, digest string, public bool, expires time.Time) string {
		t.Helper()
		token, err := with.Sign(CapabilityClaims{
			ObjectID: strings.Repeat("1", 32), Digest: digest, Size: 39, ChunkSize: 39, ChunkCount: 1,
			Profile: "p", Public: public, Issued: now.Add(-time.Hour).Unix(), Expires: expires.Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	request := func(target, token string, cookie bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Header.Set("Authorization", "Pi-Chunk "+token)
		if cookie {
			r.Header.Set("Cookie", "browse=secret")
		}
		w := httptest.NewRecorder()
		service.ServeHTTP(w, r)
		return w
	}
	target := chunkURL(testDigest, 0, "p")
	token := sign(signer, testDigest, true, now.Add(time.Hour))
	for _, phase := range []string{"miss", "hit"} {
		if response := request(target, token, false); response.Code != http.StatusOK {
			t.Fatalf("%s status = %d: %s", phase, response.Code, response.Body.String())
		}
	}
	if keyCalls.Load() != 1 || originCalls.Load() != 1 {
		t.Fatalf("after hit key/origin calls = %d/%d, want 1/1", keyCalls.Load(), originCalls.Load())
	}
	if response := request(target, token, true); response.Code != http.StatusForbidden {
		t.Fatalf("cookie-bearing request status = %d", response.Code)
	}
	if response := request(target, sign(signer, testDigest, false, now.Add(time.Hour)), false); response.Code != http.StatusForbidden {
		t.Fatalf("private capability status = %d", response.Code)
	}
	if response := request(target, sign(signer, testDigest, true, now.Add(-time.Minute)), false); response.Code != http.StatusForbidden {
		t.Fatalf("expired capability status = %d", response.Code)
	}

	service.Close()
	restarted, err := New(service.cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	service = restarted
	if response := request(target, token, false); response.Code != http.StatusOK {
		t.Fatalf("restart hit status = %d: %s", response.Code, response.Body.String())
	}
	if originCalls.Load() != 1 || keyCalls.Load() != 2 {
		t.Fatalf("restart key/origin calls = %d/%d, want 2/1", keyCalls.Load(), originCalls.Load())
	}

	keyMu.Lock()
	current = other
	keyMu.Unlock()
	otherDigest := strings.Repeat("c", 64)
	if response := request(chunkURL(otherDigest, 0, "p"), sign(other, otherDigest, true, now.Add(time.Hour)), false); response.Code != http.StatusOK {
		t.Fatalf("refreshed-key miss status = %d: %s", response.Code, response.Body.String())
	}
	if keyCalls.Load() != 3 {
		t.Fatalf("unknown key caused %d total key fetches, want 3", keyCalls.Load())
	}
}
