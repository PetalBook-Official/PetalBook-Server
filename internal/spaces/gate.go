package spaces

import (
	"context"
	"sync"
	"time"
)

// gate counts the changes of a place under way, and lets none start while the space is
// leaving the place.
type gate struct {
	gmu    sync.Mutex
	puts   int           // the changes under way
	closed bool          // the space is leaving the place: none starts
	idle   chan struct{} // closed when the last one ends, while closed
	opened chan struct{} // closed when they may start again, while closed
}

func (g *gate) busy() bool {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	return g.puts > 0
}

// begin starts a change; false when the space is leaving the place.
func (g *gate) begin() bool {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	if g.closed {
		return false
	}
	g.puts++
	return true
}

func (g *gate) end() {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	g.puts--
	if g.puts == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// shut lets no change start any more and waits for those under way: afterwards the
// place has all that the space will ever have there, until open.
func (g *gate) shut(ctx context.Context) error {
	g.gmu.Lock()
	if !g.closed {
		g.closed, g.opened = true, make(chan struct{})
	}
	if g.puts > 0 && g.idle == nil {
		g.idle = make(chan struct{})
	}
	idle := g.idle
	g.gmu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) open() {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	if g.closed {
		g.closed = false
		close(g.opened)
	}
}

// waitOpen waits until changes may start, at most for d.
func (g *gate) waitOpen(ctx context.Context, d time.Duration) {
	g.gmu.Lock()
	closed, opened := g.closed, g.opened
	g.gmu.Unlock()
	if !closed {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-opened:
	case <-timer.C:
	case <-ctx.Done():
	}
}
