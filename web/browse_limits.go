package web

import (
	"container/list"
	"sync"
	"time"
)

// listingCache holds recent directory listings, already serialised.
//
// It is the difference between browsing costing a round trip to the file
// server per click and costing nothing at all. Going into a folder and back
// out is the most common thing anyone does here, and the second half of that
// is a request for something read seconds ago.
//
// Entries are stored as finished response bodies rather than as structures, so
// a hit writes bytes straight to the socket without re-encoding, and the ETag
// is computed once for the life of the entry.
type listingCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   *list.List
	ttl     time.Duration
	limit   int
	now     func() time.Time
}

type cacheEntry struct {
	key      string
	response listingResponse
	expires  time.Time
}

type listingRepresentation struct {
	body []byte
	etag string
}

type listingResponse struct {
	representations map[string]listingRepresentation
	public          bool
}

func newListingResponse(body []byte, public bool) listingResponse {
	response := listingResponse{
		representations: map[string]listingRepresentation{
			"identity": {body: body, etag: strongETag(body)},
		},
		public: public,
	}
	if !public {
		return response
	}
	for _, encoding := range []string{"br", "gzip"} {
		compressed, err := encodeBody(encoding, body)
		if err == nil && len(compressed) < len(body) {
			response.representations[encoding] = listingRepresentation{
				body: compressed,
				etag: strongETag(compressed),
			}
		}
	}
	return response
}

func newListingCache(ttl time.Duration, limit int) *listingCache {
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	if limit <= 0 {
		limit = 512
	}
	return &listingCache{
		entries: map[string]*list.Element{},
		order:   list.New(),
		ttl:     ttl,
		limit:   limit,
		now:     time.Now,
	}
}

// Get returns a cached set of response representations.
func (c *listingCache) Get(key string) (listingResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	element, ok := c.entries[key]
	if !ok {
		return listingResponse{}, false
	}
	entry := element.Value.(*cacheEntry)
	if c.now().After(entry.expires) {
		c.order.Remove(element)
		delete(c.entries, key)
		return listingResponse{}, false
	}
	c.order.MoveToFront(element)
	return entry.response, true
}

// Put stores a body and builds public compressed representations once.
func (c *listingCache) Put(key string, body []byte, public bool) listingResponse {
	response := newListingResponse(body, public)
	c.mu.Lock()
	defer c.mu.Unlock()

	if element, ok := c.entries[key]; ok {
		entry := element.Value.(*cacheEntry)
		entry.response, entry.expires = response, c.now().Add(c.ttl)
		c.order.MoveToFront(element)
		return response
	}
	for c.order.Len() >= c.limit {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*cacheEntry).key)
	}
	entry := &cacheEntry{key: key, response: response, expires: c.now().Add(c.ttl)}
	c.entries[key] = c.order.PushFront(entry)
	return response
}

// --- request rate ----------------------------------------------------------

// browseRate throttles listing requests per source address.
//
// It delays rather than refuses, for the same reason the login limiter does:
// every request relayed from the internet arrives from one source address, so
// refusing past a threshold would let one visitor's impatience lock out
// everyone else arriving the same way. A delay costs the noisy caller time and
// costs a normal one nothing, because a normal one never reaches the ceiling.
type browseRate struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket

	perMinute int
	maxDelay  time.Duration
	now       func() time.Time
}

type rateBucket struct {
	// tokens is a fractional allowance refilled continuously, which is
	// smoother than a window that lets a caller spend a whole minute's budget
	// in the first second of it.
	tokens float64
	seen   time.Time
}

// manifestRate separately bounds expensive full-file manifest hashing. It
// refuses only sustained preparation bursts; chunk serving has its own limits.
type manifestRate struct {
	mu        sync.Mutex
	buckets   map[string]*rateBucket
	perMinute int
	now       func() time.Time
}

func newManifestRate(perMinute int) *manifestRate {
	if perMinute <= 0 {
		perMinute = 30
	}
	return &manifestRate{buckets: make(map[string]*rateBucket), perMinute: perMinute, now: time.Now}
}

func (r *manifestRate) Allow(source string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	burst := float64(min(r.perMinute, 4))
	bucket := r.buckets[source]
	if bucket == nil {
		if len(r.buckets) >= 4096 {
			for key, existing := range r.buckets {
				if now.Sub(existing.seen) > 5*time.Minute {
					delete(r.buckets, key)
				}
			}
		}
		if len(r.buckets) >= 4096 {
			return false
		}
		bucket = &rateBucket{tokens: burst, seen: now}
		r.buckets[source] = bucket
	}
	bucket.tokens = min(burst, bucket.tokens+now.Sub(bucket.seen).Seconds()*burst/60)
	bucket.seen = now
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}

func newBrowseRate(perMinute int, maxDelay time.Duration) *browseRate {
	if perMinute <= 0 {
		perMinute = 120
	}
	if maxDelay <= 0 {
		maxDelay = 2 * time.Second
	}
	return &browseRate{
		buckets:   map[string]*rateBucket{},
		perMinute: perMinute,
		maxDelay:  maxDelay,
		now:       time.Now,
	}
}

// Delay returns how long this request should be held before being served.
func (r *browseRate) Delay(source string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	rate := float64(r.perMinute) / 60.0
	burst := float64(r.perMinute)

	bucket, ok := r.buckets[source]
	if !ok {
		// Reclaim abandoned buckets while we are here; there is no other
		// sweeper and the map is keyed by attacker-supplied addresses.
		if len(r.buckets) > 4096 {
			for key, existing := range r.buckets {
				if now.Sub(existing.seen) > 5*time.Minute {
					delete(r.buckets, key)
				}
			}
		}
		bucket = &rateBucket{tokens: burst, seen: now}
		r.buckets[source] = bucket
	}

	bucket.tokens += now.Sub(bucket.seen).Seconds() * rate
	bucket.tokens = min(bucket.tokens, burst)
	bucket.seen = now

	if bucket.tokens >= 1 {
		bucket.tokens--
		return 0
	}
	// Out of allowance: charge the token anyway, so sustained pressure keeps
	// increasing the deficit, and wait for it to be earned back.
	bucket.tokens--
	delay := time.Duration(-bucket.tokens / rate * float64(time.Second))
	return min(delay, r.maxDelay)
}

// --- concurrency -----------------------------------------------------------

// transferLimits bounds downloads in flight, globally and per source.
//
// The global cap is the one that matters. A per-source cap cannot be the
// primary defence here because everything arriving through the relay shares
// one address; it exists to stop a single LAN client with a download manager
// from taking every slot.
type transferLimits struct {
	mu       sync.Mutex
	total    int
	perSlot  map[string]int
	maxTotal int
	maxPer   int
}

func newTransferLimits(maxTotal, maxPer int) *transferLimits {
	if maxTotal <= 0 {
		maxTotal = 8
	}
	if maxPer <= 0 {
		maxPer = 3
	}
	return &transferLimits{
		perSlot:  map[string]int{},
		maxTotal: maxTotal,
		maxPer:   maxPer,
	}
}

// Acquire takes a slot, reporting why it could not when it fails.
func (t *transferLimits) Acquire(source string) (release func(), reason string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.total >= t.maxTotal {
		return nil, "The file browser is serving as many downloads as it can right now. Try again in a moment."
	}
	if t.perSlot[source] >= t.maxPer {
		return nil, "You already have the maximum number of downloads running. Let one finish first."
	}

	t.total++
	t.perSlot[source]++
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.total--
			if t.perSlot[source] <= 1 {
				delete(t.perSlot, source)
			} else {
				t.perSlot[source]--
			}
		})
	}, ""
}

// InFlight reports current downloads, for the operator's dashboard.
func (t *transferLimits) InFlight() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.total
}
