package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/codelif/pi-router/internal/ipc"
)

// Hub fans one snapshot out to every connected dashboard.
//
// Each open dashboard could poll the daemon independently, but on a router
// with four cores that means N times the work to produce N identical answers.
// Instead the hub polls once and broadcasts, so a second viewer costs a
// serialise and a write rather than a whole snapshot.
type Hub struct {
	log *slog.Logger

	mu          sync.RWMutex
	subscribers map[chan []byte]struct{}
	latest      []byte

	poke chan struct{}
}

// NewHub builds a hub.
func NewHub(logger *slog.Logger) *Hub {
	return &Hub{
		log:         logger,
		subscribers: map[chan []byte]struct{}{},
		poke:        make(chan struct{}, 1),
	}
}

// Poke requests an immediate refresh, called after any mutating request so the
// operator sees their own change land rather than waiting for the next tick.
func (h *Hub) Poke() {
	select {
	case h.poke <- struct{}{}:
	default:
	}
}

// Run polls the daemon and broadcasts snapshots.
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
			h.refresh(ctx, client)
		case <-idleTicker.C:
			if h.subscriberCount() > 0 {
				continue
			}
			h.refresh(ctx, client)
		case <-h.poke:
			h.refresh(ctx, client)
		}
	}
}

func (h *Hub) refresh(ctx context.Context, client *ipc.Client) {
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var snapshot json.RawMessage
	if err := client.Call(callCtx, ipc.MethodSnapshot, nil, &snapshot); err != nil {
		h.log.Debug("could not refresh the snapshot", "error", err)
		return
	}

	h.mu.Lock()
	h.latest = snapshot
	subscribers := make([]chan []byte, 0, len(h.subscribers))
	for channel := range h.subscribers {
		subscribers = append(subscribers, channel)
	}
	h.mu.Unlock()

	for _, channel := range subscribers {
		select {
		case channel <- snapshot:
		default:
			// A dashboard on a slow link falls behind. Dropping the update is
			// correct: these are snapshots, not events, so the next one
			// supersedes this one entirely and blocking would stall every
			// other viewer.
		}
	}
}

func (h *Hub) subscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subscribers)
}

// Subscribe registers a viewer, returning the channel and an unsubscribe.
func (h *Hub) Subscribe() (<-chan []byte, []byte, func()) {
	channel := make(chan []byte, 2)

	h.mu.Lock()
	h.subscribers[channel] = struct{}{}
	latest := h.latest
	h.mu.Unlock()

	return channel, latest, func() {
		h.mu.Lock()
		if _, ok := h.subscribers[channel]; ok {
			delete(h.subscribers, channel)
			close(channel)
		}
		h.mu.Unlock()
	}
}

// handleStream serves the dashboard's live update stream.
//
// Server-sent events rather than WebSockets: the traffic is entirely one-way,
// SSE reconnects automatically without client code, and it is plain HTTP, so
// it passes through the reverse relay without any protocol upgrade handling.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request, _ session) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "internal",
			"streaming is not supported")
		return
	}

	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-store")
	header.Set("Connection", "keep-alive")
	// Without this, an intermediary that buffers responses would hold the
	// stream until it filled, making a live dashboard update in minute-long
	// bursts.
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	updates, latest, unsubscribe := s.hub.Subscribe()
	defer unsubscribe()

	// Send whatever we already have immediately, so the dashboard paints on
	// connect rather than after the first tick.
	if latest != nil {
		writeEvent(w, "snapshot", latest)
		flusher.Flush()
	} else {
		s.hub.Poke()
	}

	// Comment lines keep the connection alive through proxies that time out
	// idle streams, and let the browser notice a dead connection promptly.
	keepAlive := time.NewTicker(20 * time.Second)
	defer keepAlive.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return

		case snapshot, ok := <-updates:
			if !ok {
				return
			}
			if _, err := writeEvent(w, "snapshot", snapshot); err != nil {
				return
			}
			flusher.Flush()

		case <-keepAlive.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeEvent emits one server-sent event.
func writeEvent(w http.ResponseWriter, name string, data []byte) (int, error) {
	// The daemon's JSON is compact and contains no newlines, so a single data
	// line is sufficient; a multi-line payload would need each line prefixed.
	return fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
}
