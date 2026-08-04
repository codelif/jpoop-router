package web

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/daemon"
	"github.com/codelif/pi-router/internal/health"
	"github.com/codelif/pi-router/internal/ipc"
)

// historyDepth matches the daemon's ring: fifteen minutes at one sample per
// second. Holding our own copy is what lets the daemon send us one point per
// tick instead of nine hundred.
const historyDepth = 900

const (
	lanStreamInterval   = time.Second
	relayStreamInterval = 5 * time.Second
)

type streamFormat struct {
	v2              bool
	compactOverview bool
}

func streamInterval(relayed bool) time.Duration {
	if relayed {
		return relayStreamInterval
	}
	return lanStreamInterval
}

func streamFrameDelay(last, now time.Time, interval time.Duration) time.Duration {
	if last.IsZero() || now.Sub(last) >= interval {
		return 0
	}
	return last.Add(interval).Sub(now)
}

// Hub keeps the current state of the router and lets every connected dashboard
// take from it whatever it does not already have.
//
// The previous design broadcast one serialised snapshot to every subscriber
// and dropped it for anyone too slow to keep up. That is correct for whole
// snapshots — the next one supersedes the last — and wrong for deltas, where a
// dropped frame is a permanent hole. So the direction is inverted: the hub
// signals that something changed, and each connection works out what it is
// missing against its own cursor. Nothing can be lost, and a slow link
// naturally coalesces several ticks into one frame.
type Hub struct {
	log *slog.Logger

	mu sync.RWMutex
	// boot distinguishes this hub's sequence numbers from those of a previous
	// process, so a dashboard reconnecting across a restart resyncs instead of
	// resuming against numbers that no longer mean anything.
	boot     int64
	seq      uint64
	sections map[string]*section
	points   []health.Point

	subscribers map[chan struct{}]struct{}

	poke chan struct{}
}

// section is one part of the snapshot and the moment it last moved.
type section struct {
	raw json.RawMessage
	// changedSeq is the sequence at which this section last changed. A
	// connection sends a section when its own cursor predates that.
	changedSeq uint64
	emittedAt  time.Time
}

// cursor is how much of the state one connection already holds.
type cursor struct {
	boot int64
	seq  uint64
	// at is the timestamp of the newest history point the connection has.
	at int64
}

// NewHub builds a hub.
func NewHub(logger *slog.Logger) *Hub {
	return &Hub{
		log:         logger,
		boot:        time.Now().UnixNano(),
		sections:    map[string]*section{},
		subscribers: map[chan struct{}]struct{}{},
		poke:        make(chan struct{}, 1),
	}
}

// Poke requests an immediate refresh, called after any mutating request so the
// operator sees their own change land rather than waiting for the next tick.
// A poke reads through every cache and ignores every rate floor.
func (h *Hub) Poke() {
	select {
	case h.poke <- struct{}{}:
	default:
	}
}

// Run polls the daemon and wakes the connected dashboards.
func (h *Hub) Run(ctx context.Context, client *ipc.Client) {
	// One second matches the daemon's own sampling cadence; polling faster
	// would only resend identical data.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	// A slower cadence when nobody is watching. The daemon keeps working
	// either way; this only governs how often we ask it to serialise a
	// snapshot nobody will read.
	idleTicker := time.NewTicker(30 * time.Second)
	defer idleTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if h.subscriberCount() == 0 {
				continue
			}
			h.refresh(ctx, client, false)
		case <-idleTicker.C:
			if h.subscriberCount() > 0 {
				continue
			}
			h.refresh(ctx, client, false)
		case <-h.poke:
			h.refresh(ctx, client, true)
		}
	}
}

// refresh pulls the current state and records what moved.
func (h *Hub) refresh(ctx context.Context, client *ipc.Client, forced bool) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	params := daemon.SnapshotParams{
		HistorySince: h.newestPoint(),
		// A poke means an operator is waiting on the answer, so read through
		// the daemon's section caches rather than serving what they hold.
		Cached: !forced,
	}

	var raw json.RawMessage
	if err := client.Call(callCtx, ipc.MethodSnapshot, params, &raw); err != nil {
		h.log.Debug("could not refresh the snapshot", "error", err)
		return
	}

	if err := h.apply(raw, forced); err != nil {
		h.log.Debug("could not read the snapshot", "error", err)
		return
	}
	h.wake()
}

// apply records what moved since the last tick.
func (h *Hub) apply(raw json.RawMessage, forced bool) error {
	sections, points, err := split(raw)
	if err != nil {
		return err
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	seq := h.seq
	h.appendPoints(points)

	now := time.Now()
	for name, raw := range sections {
		current, ok := h.sections[name]
		if !ok {
			h.sections[name] = &section{raw: raw, changedSeq: seq, emittedAt: now}
			continue
		}
		if string(current.raw) == string(raw) {
			continue
		}
		// Changed, but not yet due. Leave the stored copy alone so the change
		// is still pending and gets picked up at the next eligible tick.
		if !forced && now.Sub(current.emittedAt) < sectionFloor[name] {
			continue
		}
		current.raw = raw
		current.changedSeq = seq
		current.emittedAt = now
	}
	return nil
}

// wake signals every connection that there may be something to send.
func (h *Hub) wake() {
	h.mu.RLock()
	for channel := range h.subscribers {
		select {
		case channel <- struct{}{}:
		default:
			// Already signalled and not yet serviced. The connection reads the
			// hub's current state when it wakes, so one wake-up covers every
			// tick it slept through — coalescing, not dropping.
		}
	}
	h.mu.RUnlock()
}

// appendPoints adds newly sampled points, keeping the series bounded. The
// caller holds the lock.
func (h *Hub) appendPoints(points []health.Point) {
	for _, point := range points {
		if len(h.points) > 0 && point.At <= h.points[len(h.points)-1].At {
			continue
		}
		h.points = append(h.points, point)
	}
	if len(h.points) > historyDepth {
		h.points = append([]health.Point(nil), h.points[len(h.points)-historyDepth:]...)
	}
}

// newestPoint is the timestamp the daemon may start from.
func (h *Hub) newestPoint() int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.points) == 0 {
		return 0
	}
	return h.points[len(h.points)-1].At
}

func (h *Hub) subscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subscribers)
}

// Subscribe registers a viewer and returns its wake-up channel.
func (h *Hub) Subscribe() (<-chan struct{}, func()) {
	channel := make(chan struct{}, 1)

	h.mu.Lock()
	h.subscribers[channel] = struct{}{}
	h.mu.Unlock()

	// Signal once so a new connection paints from whatever is already known
	// rather than waiting for the next tick.
	select {
	case channel <- struct{}{}:
	default:
	}

	return channel, func() {
		h.mu.Lock()
		delete(h.subscribers, channel)
		h.mu.Unlock()
	}
}

// frame builds what one connection is missing.
//
// A section travels when the connection does not hold it, or when it changed
// after the connection's cursor. History is the exception: it is appended
// rather than replaced, so it travels as the points after the cursor — or, if
// the connection has fallen further behind than the series reaches, as the
// whole series in columnar form.
func (h *Hub) frame(want []string, held map[string]bool, cur cursor, format streamFormat) (payload []byte, next cursor, full bool, ok bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if len(h.sections) == 0 {
		return nil, cur, false, false
	}

	newest := int64(0)
	if len(h.points) > 0 {
		newest = h.points[len(h.points)-1].At
	}
	resync := cur.boot != h.boot || cur.seq > h.seq || cur.at > newest
	body := map[string]json.RawMessage{}
	requested := want

	for _, name := range requested {
		if name == secHistory {
			continue
		}
		current, exists := h.sections[name]
		if !exists {
			continue
		}
		if !resync && held[name] && current.changedSeq <= cur.seq {
			continue
		}
		encoded := current.raw
		if format.v2 && format.compactOverview {
			var err error
			switch name {
			case secUplink:
				encoded, err = only(encoded, "ssid", "signal_dbm", "channel")
			case secEvents:
				// Overview renders only these rows and fields. The Events view
				// fetches the complete log through its dedicated endpoint.
				encoded, err = projectOverviewEvents(encoded)
			}
			if err != nil {
				return nil, cur, false, false
			}
		}
		body[name] = encoded
	}
	full = resync

	next = cursor{boot: h.boot, seq: h.seq, at: cur.at}

	if slices.Contains(requested, secHistory) && len(h.points) > 0 {
		since := cur.at
		if resync || !held[secHistory] || since < h.points[0].At {
			// Too far behind to patch: send the series entire, but columnar,
			// which is a third of the objects it replaces.
			encoded, err := json.Marshal(encodeHistory(h.points))
			if err != nil {
				return nil, cur, false, false
			}
			body["history_c"] = encoded
			full = true
		} else if points := pointsAfter(h.points, since); len(points) > 0 {
			var value any = points
			if format.v2 {
				value = encodeHistoryPatch(points)
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, cur, false, false
			}
			body[secHistory] = encoded
		}
		next.at = h.points[len(h.points)-1].At
	}

	if len(body) == 0 {
		return nil, next, false, false
	}

	if !format.v2 {
		body["seq"] = json.RawMessage(strconv.FormatUint(h.seq, 10))
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, cur, false, false
	}
	return payload, next, full, true
}

func encodeHistoryPatch(points []health.Point) [][5]int64 {
	encoded := make([][5]int64, len(points))
	for i, point := range points {
		encoded[i] = [5]int64{
			point.At, point.RxBps, point.TxBps, int64(point.SignalDBm), point.TemperatureMC,
		}
	}
	return encoded
}

// pointsAfter returns the tail of a series newer than at.
func pointsAfter(points []health.Point, at int64) []health.Point {
	for i, point := range points {
		if point.At > at {
			return points[i:]
		}
	}
	return nil
}

// handleStream serves the dashboard's live update stream.
//
// Server-sent events rather than WebSockets: the traffic is entirely one-way,
// SSE reconnects automatically without client code, and it is plain HTTP, so
// it passes through the reverse relay without any protocol upgrade handling.
// The automatic reconnect is also what makes resuming free — the browser
// replays the last event id it saw, which is exactly the cursor.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request, sess session) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "internal",
			"streaming is not supported")
		return
	}

	view := r.URL.Query().Get("view")
	want := sectionsFor(view)
	held := heldSections(r.URL.Query().Get("have"))
	cur := parseCursor(resumeToken(r))
	format := streamFormat{
		v2:              r.URL.Query().Get("v") == "2",
		compactOverview: view == "overview" || view == "",
	}

	// A connection that claims no cursor holds nothing, whatever it says.
	if cur.boot == 0 {
		held = map[string]bool{}
	}

	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-store")
	header.Set("Connection", "keep-alive")
	// Without this, an intermediary that buffers responses would hold the
	// stream until it filled, making a live dashboard update in minute-long
	// bursts.
	header.Set("X-Accel-Buffering", "no")

	out := io.Writer(w)
	if s.compressStream {
		header.Add("Vary", "Accept-Encoding")
	}
	compressed := s.compressStream && acceptsEncoding(r.Header.Get("Accept-Encoding"), "gzip")
	if compressed {
		// Best speed: this runs on a Pi, and the win here comes from the
		// dictionary persisting across frames rather than from search depth.
		writer, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			compressed = false
		} else {
			header.Set("Content-Encoding", "gzip")
			defer writer.Close()
			out = writer
			flusher = flushBoth{writer, flusher}
		}
	}
	w.WriteHeader(http.StatusOK)

	updates, unsubscribe := s.hub.Subscribe()
	defer unsubscribe()
	interval := streamInterval(s.source.relayed(r))
	frameTimer := time.NewTimer(interval)
	if !frameTimer.Stop() {
		<-frameTimer.C
	}
	defer frameTimer.Stop()
	var frameDue <-chan time.Time
	var lastFrame time.Time
	pendingFrame := false

	// Comment lines keep the connection alive through proxies that time out
	// idle streams, and let the browser notice a dead connection promptly.
	keepAlive := time.NewTicker(20 * time.Second)
	defer keepAlive.Stop()
	sessionCheck := time.NewTicker(5 * time.Second)
	defer sessionCheck.Stop()

	ctx := r.Context()
	sendFrame := func() bool {
		pendingFrame = false
		frameDue = nil
		payload, next, full, ok := s.hub.frame(want, held, cur, format)
		if !ok {
			if s.hub.stateEmpty() {
				s.hub.Poke()
			}
			return true
		}
		name := "patch"
		if full {
			name = "snapshot"
		}
		if err := s.writeFrame(out, name, next, payload, compressed); err != nil {
			return false
		}
		flusher.Flush()
		lastFrame = time.Now()
		cur = next
		for _, section := range want {
			held[section] = true
		}
		return true
	}
	queueFrame := func() bool {
		pendingFrame = true
		if frameDue != nil {
			return true
		}
		delay := streamFrameDelay(lastFrame, time.Now(), interval)
		if delay == 0 {
			return sendFrame()
		}
		frameTimer.Reset(delay)
		frameDue = frameTimer.C
		return true
	}

	for {
		select {
		case <-ctx.Done():
			return

		case _, open := <-updates:
			if !open {
				return
			}
			if !queueFrame() {
				return
			}

		case <-frameDue:
			if pendingFrame && !sendFrame() {
				return
			}

		case <-sessionCheck.C:
			valid, err := s.sessionValid(ctx, sess.Token)
			if err != nil {
				s.log.Debug("could not revalidate stream session", "error", err)
				continue
			}
			if !valid {
				fmt.Fprint(out, "event: unauthorized\ndata: {}\n\n")
				flusher.Flush()
				return
			}

		case <-keepAlive.C:
			if _, err := fmt.Fprint(out, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) sessionValid(ctx context.Context, token string) (bool, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := s.client.Call(checkCtx, ipc.MethodSessionCheck,
		map[string]string{"token": token}, nil)
	if err == nil {
		return true, nil
	}
	var coded *ipc.Error
	if errors.As(err, &coded) && coded.Code == ipc.CodeDenied {
		return false, nil
	}
	return true, err
}

// stateEmpty reports whether the hub has yet to hear from the daemon.
func (h *Hub) stateEmpty() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.sections) == 0
}

// writeFrame emits one server-sent event.
//
// The id carries the cursor, so the browser's own reconnect handling replays
// it as Last-Event-ID and the resume needs no server-side state at all.
func (s *Server) writeFrame(w io.Writer, name string, cur cursor, data []byte, padded bool) error {
	// Compressing a stream that carries DHCP-supplied hostnames beside
	// credential usernames gives an on-path observer a length oracle. Padding
	// each frame by a random amount of incompressible data costs a few dozen
	// bytes and leaves that oracle with nothing to measure. The console
	// ignores comment lines, as does every SSE implementation.
	if padded {
		if pad := randomPad(); pad != "" {
			if _, err := fmt.Fprintf(w, ": %s\n", pad); err != nil {
				return err
			}
		}
	}
	// The daemon's JSON is compact and contains no newlines, so a single data
	// line is sufficient; a multi-line payload would need each line prefixed.
	_, err := fmt.Fprintf(w, "id: %d:%d:%d\nevent: %s\ndata: %s\n\n",
		cur.boot, cur.seq, cur.at, name, data)
	return err
}

// randomPad returns up to 32 bytes of incompressible filler. Random data is
// used deliberately: anything structured would compress away, taking the
// length randomisation with it.
func randomPad() string {
	limit, err := rand.Int(rand.Reader, big.NewInt(33))
	if err != nil {
		return ""
	}
	buffer := make([]byte, limit.Int64())
	if _, err := rand.Read(buffer); err != nil {
		return ""
	}
	return hex.EncodeToString(buffer)
}

// resumeToken prefers the browser's replayed event id over the query string.
// The query string is only right at the moment the connection is opened; after
// an automatic reconnect the header is the one that has moved on.
func resumeToken(r *http.Request) string {
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		return id
	}
	return r.URL.Query().Get("since")
}

// parseCursor reads a "boot:seq:at" token. Anything malformed yields the zero
// cursor, which means a full sync — always safe, merely larger.
func parseCursor(token string) cursor {
	parts := strings.Split(token, ":")
	if len(parts) != 3 {
		return cursor{}
	}
	boot, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return cursor{}
	}
	seq, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return cursor{}
	}
	at, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return cursor{}
	}
	return cursor{boot: boot, seq: seq, at: at}
}

// heldSections reads the comma-separated list of sections the console says it
// already has, which is how a view change costs a delta rather than a resync.
func heldSections(list string) map[string]bool {
	held := map[string]bool{}
	for name := range strings.SplitSeq(list, ",") {
		if name = strings.TrimSpace(name); name != "" {
			held[name] = true
		}
	}
	return held
}

func acceptsEncoding(header, encoding string) bool {
	for part := range strings.SplitSeq(header, ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), encoding) && strings.TrimSpace(fields[0]) != "*" {
			continue
		}
		accepted := true
		for _, field := range fields[1:] {
			key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
			if ok && strings.EqualFold(key, "q") {
				quality, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err == nil && quality <= 0 {
					accepted = false
				}
			}
		}
		return accepted
	}
	return false
}

// flushBoth flushes the compressor before the response, so a frame reaches the
// browser instead of waiting in the deflate window for the next one.
type flushBoth struct {
	gzip *gzip.Writer
	http http.Flusher
}

func (f flushBoth) Flush() {
	f.gzip.Flush()
	f.http.Flush()
}
