package api

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// The drop area's live stream (Core's docs/api.md, "Drop area" and its "As built"): server-sent events, in memory. A map
// from person to their open streams; a change of the person's items is published to those of that person only, as the
// kind of change, the item's id and its kind (never the content), and the other device asks the list again. Nothing is
// stored per stream and one process holds them all (the data directory has one process).

const (
	// dropStreamsMax is how many streams one person has open at most: the oldest closes when another opens.
	dropStreamsMax = 8
	// dropStreamAge is how long a stream lives at most: whatever else fails, a sign-out or a disabled account ends one
	// at the next reconnect.
	dropStreamAge = 10 * time.Minute
	// dropRecheck is how often a stream asks again whether its session and person are still good (one lookup in the
	// session cache, which a sign-out and a disabled account evict).
	dropRecheck = time.Minute
	// dropAlive is how often a stream says that it is alive: an event, which the page hears (a comment it would not), so
	// that it knows a dead connection from a quiet one; a proxy keeps the connection, and a dead client is found.
	dropAlive = 25 * time.Second
	// dropStreamBuffer is how many events a stream holds for a slow reader before it is told to ask again.
	dropStreamBuffer = 32
	// dropWriteWindow is how long one write may take: the server's own write deadline (minutes, for slow downloads)
	// would end a stream that is quiet, so each write moves it.
	dropWriteWindow = 30 * time.Second
)

type dropEvent struct{ op, id, kind string }

type dropSub struct {
	ch   chan dropEvent
	done chan struct{}
	// lost: an event was dropped for want of room: the stream says resync before the next one.
	lost atomic.Bool
	// evicted: the stream was closed to make room for the person's newest one.
	evicted atomic.Bool
	once    sync.Once
}

func (s *dropSub) close() { s.once.Do(func() { close(s.done) }) }

type dropHub struct {
	mu     sync.Mutex
	subs   map[string][]*dropSub
	closed bool
}

func newDropHub() *dropHub { return &dropHub{subs: map[string][]*dropSub{}} }

// subscribe adds a stream of the person, closing their oldest when they have too many. ok is false once the hub is closed.
func (h *dropHub) subscribe(user string) (sub *dropSub, unsubscribe func(), ok bool) {
	sub = &dropSub{ch: make(chan dropEvent, dropStreamBuffer), done: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, nil, false
	}
	l := h.subs[user]
	if len(l) >= dropStreamsMax {
		l[0].evicted.Store(true)
		l[0].close()
		l = l[1:]
	}
	h.subs[user] = append(l, sub)
	return sub, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		l := h.subs[user]
		for i, x := range l {
			if x == sub {
				l = append(l[:i:i], l[i+1:]...)
				break
			}
		}
		if len(l) == 0 {
			delete(h.subs, user)
		} else {
			h.subs[user] = l
		}
	}, true
}

// publish tells the person's streams (and no one else's); it never waits for a reader.
func (h *dropHub) publish(user, op, id, kind string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range h.subs[user] {
		select {
		case sub.ch <- dropEvent{op, id, kind}:
		default:
			sub.lost.Store(true)
		}
	}
}

// resyncUsers tells the streams of each person that what they hold may have changed (the sweep deleted their items).
func (h *dropHub) resyncUsers(users []string) {
	for _, u := range users {
		h.publish(u, "resync", "", "")
	}
}

// close ends every stream (the server is stopping) and refuses new ones.
func (h *dropHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for _, l := range h.subs {
		for _, s := range l {
			s.close()
		}
	}
	h.subs = map[string][]*dropSub{}
}

// dropEvents is GET /api/drop/events.
func (s *server) dropEvents(c *call) {
	sub, unsubscribe, ok := s.drops.hub.subscribe(c.user().ID)
	if !ok {
		writeError(c.w, http.StatusServiceUnavailable, "temporarily_unavailable", "The server is stopping.")
		return
	}
	defer unsubscribe()
	// The session the stream was opened with: asked about again every dropRecheck, so that a revoked session or a
	// disabled person does not keep hearing the drop area for the rest of the stream's life.
	cookie := ""
	if ck, err := c.r.Cookie(s.auth.SessionCookieName()); err == nil {
		cookie = ck.Value
	}
	every := s.opt.DropRecheck
	if every <= 0 {
		every = dropRecheck
	}
	rc := http.NewResponseController(c.w)
	h := c.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // a reverse proxy that buffers would hold the events back
	send := func(format string, args ...any) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(dropWriteWindow))
		if _, err := fmt.Fprintf(c.w, format, args...); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	if !send("retry: 5000\n: connected\n\n") {
		return
	}
	quiet := s.opt.DropAlive
	if quiet <= 0 {
		quiet = dropAlive
	}
	alive := time.NewTicker(quiet)
	defer alive.Stop()
	age := time.NewTimer(dropStreamAge)
	defer age.Stop()
	recheck := time.NewTicker(every)
	defer recheck.Stop()
	for {
		select {
		case <-c.r.Context().Done():
			return
		case <-sub.done:
			// Pushed out by the person's newest stream: said, so that the page does not open another at once (which
			// would push out one of the others, and so on round).
			if sub.evicted.Load() {
				send("event: evicted\ndata: {}\n\n")
			}
			return
		case <-age.C:
			return
		case <-recheck.C:
			if _, err := s.auth.Authenticate(c.r.Context(), cookie); err != nil {
				return
			}
		case <-alive.C:
			if !send("event: alive\ndata: {}\n\n") {
				return
			}
		case ev := <-sub.ch:
			lost := sub.lost.Swap(false)
			if lost && !send("event: resync\ndata: {}\n\n") {
				return
			}
			if ev.op == "resync" {
				if !lost && !send("event: resync\ndata: {}\n\n") {
					return
				}
				continue
			}
			if !send("event: %s\ndata: {\"id\":%q,\"kind\":%q}\n\n", ev.op, ev.id, ev.kind) {
				return
			}
		}
	}
}
