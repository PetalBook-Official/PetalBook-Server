package assetpass

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetcache"
	"petalbook.app/server/internal/connections"
)

// spool is one read of a whole file from its host into a temporary file, which
// any number of readers follow while it is written. Its contents are checked
// as they arrive and their last bytes are given only when they are right
// (connections.VerifyContents).
type spool struct {
	p      *Passer
	key    string
	size   int64
	id     string
	f      *os.File
	cancel context.CancelFunc
	refs   int // guarded by p.mu
	timer  *time.Timer

	mu      sync.Mutex
	n       int64
	err     error // why it ended early
	over    bool
	changed chan struct{}
}

func (s Source) key() string { return s.Space + "/" + s.ID }

// followBehind is how far ahead of what has arrived a reader still follows a
// spool instead of asking the host for its part.
const followBehind = 8 << 20

// maySpool reports whether another spool may begin, of the file src. Callers
// hold the lock. When the places of the readers without an account are taken, a
// file that is one of those being read may still be shared: slow readers of a
// file never keep it from everybody else.
func (p *Passer) maySpool(src Source, r reader) bool {
	return p.making[src.Space] < p.limits.Spools && p.server < p.limits.Server &&
		(!r.anonymous || p.anon < p.limits.Anonymous || p.files[src.key()] > 0)
}

// join gives the spool of the file when one is under way and near start.
func (p *Passer) join(src Source, start int64) *spool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.joinable(src, start)
}

// joinable is join for callers that hold the lock.
func (p *Passer) joinable(src Source, start int64) *spool {
	s := p.spools[src.key()]
	if s == nil {
		return nil
	}
	s.mu.Lock()
	near := s.err == nil && start <= s.n+followBehind
	s.mu.Unlock()
	if !near || src.Size < 0 {
		return nil
	}
	s.refs++
	return s
}

// share reads the part from the file's spool, begun if there is none: then the
// reader's own place is the spool's until it ends, else it is given back.
func (p *Passer) share(ctx context.Context, src Source, start, length int64, pl *place) (*space.AssetPart, error) {
	var s *spool
	r := readerOf(ctx)
	err := p.until(ctx, func() bool {
		if s = p.spools[src.key()]; s != nil {
			s.refs++
			return true
		}
		if !p.maySpool(src, r) {
			return false
		}
		sctx, cancel := context.WithCancel(p.ctx)
		s = &spool{p: p, key: src.key(), size: src.Size, id: src.ID, cancel: cancel, refs: 1, changed: make(chan struct{})}
		p.spools[s.key] = s
		p.making[src.Space]++
		p.server++
		if r.anonymous {
			p.anon++
		}
		leave := pl.leave
		pl.leave = nil
		go func() {
			s.run(sctx, src, r.anonymous)
			if leave != nil {
				leave()
			}
		}()
		return true
	})
	if err != nil {
		return nil, err
	}
	pl.give()
	return s.part(ctx, start, length)
}

func (s *spool) run(ctx context.Context, src Source, anonymous bool) {
	p := s.p
	err := s.fill(ctx, src)
	if nc := (*space.NotCachedError)(nil); err != nil && !errors.As(err, &nc) {
		err = p.failure(ctx, src, err)
	}
	p.mu.Lock()
	if p.spools[s.key] == s {
		delete(p.spools, s.key)
	}
	if p.making[src.Space]--; p.making[src.Space] <= 0 {
		delete(p.making, src.Space)
	}
	p.server--
	if anonymous {
		p.anon--
	}
	p.wake()
	s.mu.Lock()
	s.over, s.err = true, err
	close(s.changed)
	s.mu.Unlock()
	last := s.refs == 0
	p.mu.Unlock()
	s.cancel()
	if last && s.f != nil {
		s.f.Close()
	}
}

func (s *spool) fill(ctx context.Context, src Source) error {
	h, err := s.p.cache.Hold(src.Space, src.ID, src.Size)
	if err != nil {
		if errors.Is(err, assetcache.ErrNoRoom) {
			return noRoom(err)
		}
		return err
	}
	s.mu.Lock()
	s.f = h.File() // closed with the last of its readers
	s.mu.Unlock()
	c, err := src.Open(ctx, 0, -1)
	if err != nil {
		h.Drop()
		return err
	}
	defer c.Body.Close()
	s.p.note(src.Account, c.Rate)
	if c.Size >= 0 && c.Size != src.Size {
		h.Drop()
		if src.Forget != nil {
			src.Forget()
			return &space.NotCachedError{RetryAfter: failedRetry, Err: errOtherSize}
		}
		return connections.MismatchError("")
	}
	r, err := connections.VerifyContents(c.Body, src.ID, src.Size)
	if err != nil {
		h.Drop()
		return err
	}
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				h.Drop()
				if errors.Is(werr, assetcache.ErrNoRoom) {
					return noRoom(werr)
				}
				return werr
			}
			s.mu.Lock()
			s.n += int64(n)
			close(s.changed)
			s.changed = make(chan struct{})
			s.mu.Unlock()
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			h.Drop()
			return err
		}
	}
	if err := h.Commit(); err != nil {
		s.p.log.Warn("could not keep an attachment in its temporary file", "space", src.Space, "error", err)
	}
	return nil
}

func noRoom(err error) error {
	return &space.NotCachedError{Err: err, RetryAfter: time.Minute, Msg: "The server has no room to hold this attachment at the moment. Try again shortly."}
}

// leave gives a reader's place back. A spool nobody reads goes on for a moment.
func (s *spool) leave() {
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	s.refs--
	if s.refs > 0 {
		return
	}
	s.mu.Lock()
	over := s.over
	s.mu.Unlock()
	if over {
		if s.f != nil {
			s.f.Close()
		}
		return
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(p.linger, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if s.refs == 0 {
			// From here on nobody joins it: the next reader begins another.
			if p.spools[s.key] == s {
				delete(p.spools, s.key)
			}
			s.cancel()
		}
	})
}

// after waits until bytes past off have arrived.
func (s *spool) after(ctx context.Context, off int64, limit <-chan time.Time) error {
	for {
		s.mu.Lock()
		n, over, err, changed := s.n, s.over, s.err, s.changed
		s.mu.Unlock()
		switch {
		case n > off:
			return nil
		case err != nil:
			return err
		case over:
			return io.ErrUnexpectedEOF
		}
		select {
		case <-changed:
		case <-limit:
			return &space.NotCachedError{Fetching: true}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// part is a reader's view of the spool; the caller has taken its place.
func (s *spool) part(ctx context.Context, start, length int64) (*space.AssetPart, error) {
	leave := sync.OnceFunc(s.leave)
	if length < 0 || length > s.size-start {
		length = s.size - start
	}
	if length <= 0 {
		leave()
		return nil, &space.AssetRangeError{ID: s.id, Size: s.size}
	}
	t := time.NewTimer(s.p.wait)
	defer t.Stop()
	if err := s.after(ctx, start, t.C); err != nil {
		leave()
		return nil, err
	}
	return &space.AssetPart{Body: &follower{s: s, ctx: ctx, off: start, end: start + length, leave: leave}, ID: s.id, Size: s.size, Start: start, Length: length}, nil
}

type follower struct {
	s        *spool
	ctx      context.Context
	off, end int64
	leave    func()
}

func (f *follower) Read(p []byte) (int, error) {
	if f.off >= f.end {
		return 0, io.EOF
	}
	if err := f.s.after(f.ctx, f.off, nil); err != nil {
		return 0, err
	}
	f.s.mu.Lock()
	n := min(f.s.n, f.end) - f.off
	f.s.mu.Unlock()
	if int64(len(p)) > n {
		p = p[:n]
	}
	m, err := f.s.f.ReadAt(p, f.off)
	f.off += int64(m)
	if m > 0 {
		err = nil
	}
	return m, err
}

func (f *follower) Close() error {
	f.leave()
	return nil
}
