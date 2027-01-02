// Package logger provides a structured request log with an SSE broadcaster
// so the management UI can stream live events.
package logger

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// NearMiss describes why a candidate mock didn't match a logged request,
// surfaced only when near-miss diagnostics were requested for that request.
type NearMiss struct {
	MockID string `json:"mock_id"`
	Reason string `json:"reason"`
}

// Entry is a single logged request/event.
type Entry struct {
	ID        string            `json:"id"`
	Timestamp time.Time         `json:"timestamp"`
	Protocol  string            `json:"protocol"`
	Method    string            `json:"method,omitempty"`
	Path      string            `json:"path"`
	Status    int               `json:"status,omitempty"`
	Duration  int64             `json:"duration_ms"`
	Headers   map[string]string `json:"headers,omitempty"`
	Body      string            `json:"body,omitempty"`
	MatchedID string            `json:"matched_id,omitempty"`
	// MatchedSource is the pack the matched mock came from
	// ("host/namespace/name"); empty for a local mock. A mock is identified
	// by its id within its source: a pack's mock and a local one may share
	// an id.
	MatchedSource string            `json:"matched_source,omitempty"`
	PathParams    map[string]string `json:"path_params,omitempty"`
	NearMisses    []NearMiss        `json:"near_misses,omitempty"`
}

// Logger stores recent entries and broadcasts to SSE subscribers.
type Logger struct {
	mu         sync.RWMutex
	entries    []Entry
	maxEntries int
	// subscribers is keyed by a sequence number Subscribe hands out, not
	// by the caller's id, so two subscribers sharing an id never replace
	// each other.
	subscribers map[uint64]chan Entry
	nextSub     uint64
}

// New creates a Logger that keeps at most maxEntries recent log entries.
func New(maxEntries int) *Logger {
	if maxEntries <= 0 {
		maxEntries = 500
	}
	return &Logger{
		maxEntries:  maxEntries,
		subscribers: make(map[uint64]chan Entry),
	}
}

// Log appends an entry and broadcasts it.
func (l *Logger) Log(e Entry) {
	if e.ID == "" {
		e.ID = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now()
	}

	l.mu.Lock()
	l.entries = append(l.entries, e)
	if len(l.entries) > l.maxEntries {
		l.entries = l.entries[len(l.entries)-l.maxEntries:]
	}
	// Broadcast while still holding the lock. The sends never block (a
	// full subscriber drops the entry), and a subscriber's cancel takes the
	// same lock to unregister and close its channel, so no send can reach
	// a closed channel.
	for _, ch := range l.subscribers {
		select {
		case ch <- e:
		default:
		}
	}
	l.mu.Unlock()
}

// Entries returns all stored entries (most recent last).
func (l *Logger) Entries() []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]Entry, len(l.entries))
	copy(out, l.entries)
	return out
}

// Clear removes all stored entries.
func (l *Logger) Clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = nil
}

// Matched reports whether e matched the mock with id mockID of source (""
// for the local config, else a pack's "host/namespace/name").
func (e Entry) Matched(source, mockID string) bool {
	return e.MatchedID == mockID && e.MatchedSource == source
}

// matchedBy reports whether e is a protocol entry (any protocol when
// protocol is "") that matched the mock with id mockID of source. Mock ids
// are only unique within one protocol of one source: a local HTTP mock and
// a pack's WebSocket mock may share an id.
func (e Entry) matchedBy(protocol, source, mockID string) bool {
	return (protocol == "" || e.Protocol == protocol) && e.Matched(source, mockID)
}

// ClearByMockID removes all log entries of protocol ("" for any) that
// matched the mock with the given id of source ("" for the local config).
func (l *Logger) ClearByMockID(protocol, source, mockID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	filtered := l.entries[:0]
	for _, e := range l.entries {
		if !e.matchedBy(protocol, source, mockID) {
			filtered = append(filtered, e)
		}
	}
	l.entries = filtered
}

// EntriesByMockID returns all log entries of protocol ("" for any) that
// matched the mock with the given id of source ("" for the local config).
func (l *Logger) EntriesByMockID(protocol, source, mockID string) []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []Entry
	for _, e := range l.entries {
		if e.matchedBy(protocol, source, mockID) {
			out = append(out, e)
		}
	}
	return out
}

// WaitFor blocks until at least count entries of protocol ("" for any)
// matching the mock with id mockID of source ("" for the local config)
// exist in the log, or until
// ctx is done. It returns the matching entries (up to that point) and an
// error if the context expired before the count was reached.
func (l *Logger) WaitFor(ctx context.Context, protocol, source, mockID string, count int) ([]Entry, error) {
	// Subscribe first to avoid missing events that arrive between the
	// initial check and the subscription being registered.
	subID := fmt.Sprintf("wait-%s-%s-%s-%d", protocol, source, mockID, time.Now().UnixNano())
	ch, cancel := l.Subscribe(subID)
	defer cancel()

	// Fast path — already satisfied after subscribing.
	if entries := l.EntriesByMockID(protocol, source, mockID); len(entries) >= count {
		return entries, nil
	}

	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return l.EntriesByMockID(protocol, source, mockID), ctx.Err()
			}
			if entries := l.EntriesByMockID(protocol, source, mockID); len(entries) >= count {
				return entries, nil
			}
		case <-ctx.Done():
			return l.EntriesByMockID(protocol, source, mockID), ctx.Err()
		}
	}
}

// Subscribe returns a channel that receives new log entries and a cancel func.
// id only names the subscriber for the caller; subscribers sharing an id are
// kept apart.
func (l *Logger) Subscribe(id string) (<-chan Entry, func()) {
	_ = id
	ch := make(chan Entry, 64)
	l.mu.Lock()
	l.nextSub++
	key := l.nextSub
	l.subscribers[key] = ch
	l.mu.Unlock()
	cancel := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		// Close only if still registered: once removed under the lock,
		// Log can no longer send to it. A second cancel is a no-op.
		if _, ok := l.subscribers[key]; ok {
			delete(l.subscribers, key)
			close(ch)
		}
	}
	return ch, cancel
}

// SubscriberCount reports how many active subscribers (e.g. SSE/log-stream
// connections) are currently registered. Useful for diagnostics, and for
// tests that need to wait for a subscription to actually be registered
// instead of sleeping for an arbitrary guess.
func (l *Logger) SubscriberCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.subscribers)
}

// ServeSSE handles an HTTP SSE connection, streaming new log entries.
func (l *Logger) ServeSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// No CORS headers here: whoever serves this sets them (the management
	// API's CORS middleware, as configured by api.cors).

	if r.Method == http.MethodHead {
		// Only the headers: a HEAD stream would never end.
		w.WriteHeader(http.StatusOK)
		return
	}

	subID := fmt.Sprintf("%d", time.Now().UnixNano())
	ch, cancel := l.Subscribe(subID)
	defer cancel()

	// Send the headers now, not with the first entry: the client sees the
	// stream is open even while nothing is logged.
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	for {
		select {
		case entry, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(entry)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}
