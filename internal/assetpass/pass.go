// Package assetpass passes the contents of attachments through from where they
// are stored to who reads them (docs/api.md, "The attachment cache"): the bytes
// go out as they arrive and are not stored.
//
// It bounds how many files are read at once. Readers beyond the bound of a
// space, and readers of the middle of a file whose host only sends it from the
// start, share one read of the host: it goes into a temporary file that is read
// while it is written (spool.go).
package assetpass

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetcache"
	"petalbook.app/server/internal/connections"
)

// Limits are how many files are read from hosts at once.
type Limits struct {
	Space     int // of one space, straight to the reader
	Spools    int // of one space, into temporary files
	Server    int // in all
	Anonymous int // in all, for readers without an account, straight
	Reader    int // that one person has open
	Address   int // that one address has open, for readers without an account
	// Reader and Address do not count who follows a shared read: that asks
	// nothing of the host. The one who began it has it counted until it ends.
}

// DefaultLimits are the server's.
var DefaultLimits = Limits{Space: 4, Spools: 2, Server: 32, Anonymous: 8, Reader: 8, Address: 3}

const (
	// maxSkip is how much of a file a host may send in vain before the part
	// that was asked for: beyond it the file goes into a temporary file.
	maxSkip = 4 << 20
	// failedRetry is when to ask again for a file whose host failed, and
	// busyRetry when too many files are being read.
	failedRetry = 30 * time.Second
	busyRetry   = 10 * time.Second
	// longestLow bounds how long a host's limit is believed.
	longestLow = time.Hour
)

// Source is a file to pass through.
type Source struct {
	Space, ID string
	Size      int64 // -1 when it is not known
	// Account names whose allowance at the host the reads use ("" for a store
	// that has none).
	Account string
	// Open reads n bytes from byte from (n < 0: to the end) and Stat asks for
	// the size, as connections.ContentReader does.
	Open func(ctx context.Context, from, n int64) (*connections.Contents, error)
	Stat func(ctx context.Context) (int64, connections.RateState, error)
	// Learned is told the size when it was not known, and Mismatch when the
	// host's file is not the one the id names. Forget takes back what Learned
	// was told: a host that answers with something else once (a page saying it
	// is down) must not decide the size for good. All may be nil; without
	// Forget the size is known for certain.
	Learned  func(size int64)
	Forget   func()
	Mismatch func()
}

// Passer is safe for concurrent use.
type Passer struct {
	ctx    context.Context
	cache  *assetcache.Cache
	limits Limits
	wait   time.Duration
	linger time.Duration
	now    func() time.Time
	log    *slog.Logger

	mu      sync.Mutex
	changed chan struct{} // closed when a place is given back
	server  int
	anon    int
	spaces  map[string]int
	files   map[string]int // files read straight, by Source.key
	readers map[string]int
	spools  map[string]*spool
	making  map[string]int       // spools of each space
	low     map[string]time.Time // accounts with little allowance left, and until when
}

// Options configures New.
type Options struct {
	Cache  *assetcache.Cache
	Limits Limits        // DefaultLimits when zero
	Wait   time.Duration // for a place and for the first byte (default space.FetchWait)
	// Linger is how long a shared read goes on when nobody reads it: a player
	// that moves in a film leaves and comes back (default 15 s).
	Linger time.Duration
	Now    func() time.Time
	Logger *slog.Logger
}

// New gives a Passer whose shared reads end with ctx.
func New(ctx context.Context, o Options) *Passer {
	p := &Passer{ctx: ctx, cache: o.Cache, limits: o.Limits, wait: o.Wait, linger: o.Linger, now: o.Now, log: o.Logger,
		changed: make(chan struct{}), spaces: map[string]int{}, files: map[string]int{}, readers: map[string]int{}, spools: map[string]*spool{}, making: map[string]int{}, low: map[string]time.Time{}}
	if p.limits == (Limits{}) {
		p.limits = DefaultLimits
	}
	if p.wait <= 0 {
		p.wait = space.FetchWait
	}
	if p.linger <= 0 {
		p.linger = 15 * time.Second
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.log == nil {
		p.log = slog.New(slog.DiscardHandler)
	}
	return p
}

type readerKey struct{}

type reader struct {
	key       string
	anonymous bool
}

// WithReader says who reads with ctx: key names a person or an address.
func WithReader(ctx context.Context, key string, anonymous bool) context.Context {
	return context.WithValue(ctx, readerKey{}, reader{key, anonymous})
}

func readerOf(ctx context.Context) reader {
	r, _ := ctx.Value(readerKey{}).(reader)
	return r
}

// --- places -------------------------------------------------------------------------

func (p *Passer) wake() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// enter takes one of the reader's own places. When has, called with the lock,
// answers true while it waits, no place is needed and leave is nil.
func (p *Passer) enter(ctx context.Context, r reader, has func() bool) (leave func(), err error) {
	most := p.limits.Reader
	if r.anonymous && p.limits.Address > 0 {
		most = p.limits.Address
	}
	needless := false
	err = p.until(ctx, func() bool {
		if needless = has(); needless {
			return true
		}
		if r.key != "" && p.readers[r.key] >= most {
			return false
		}
		p.readers[r.key]++
		return true
	})
	if err != nil || needless {
		return nil, err
	}
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.readers[r.key]--; p.readers[r.key] <= 0 {
			delete(p.readers, r.key)
		}
		p.wake()
	}), nil
}

// until waits for try, called with the lock, to answer true.
func (p *Passer) until(ctx context.Context, try func() bool) error {
	timer := time.NewTimer(p.wait)
	defer timer.Stop()
	for {
		p.mu.Lock()
		if try() {
			p.mu.Unlock()
			return nil
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			return &space.NotCachedError{Fetching: true, RetryAfter: busyRetry, Msg: "Too many large attachments are being read at the moment. Try again shortly."}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// direct takes a place for a read that goes straight to the reader. Callers
// hold the lock.
func (p *Passer) direct(src Source, r reader) (func(), bool) {
	sp, key := src.Space, src.key()
	if p.spaces[sp] >= p.limits.Space || p.server >= p.limits.Server || r.anonymous && p.anon >= p.limits.Anonymous {
		return nil, false
	}
	p.spaces[sp]++
	p.files[key]++
	p.server++
	if r.anonymous {
		p.anon++
	}
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.spaces[sp]--; p.spaces[sp] <= 0 {
			delete(p.spaces, sp)
		}
		if p.files[key]--; p.files[key] <= 0 {
			delete(p.files, key)
		}
		p.server--
		if r.anonymous {
			p.anon--
		}
		p.wake()
	}), true
}

// --- the host's allowance -----------------------------------------------------------

func (p *Passer) isLow(account string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.low[account]
	if ok && !p.now().Before(until) {
		delete(p.low, account)
		return false
	}
	return ok
}

func (p *Passer) setLow(account string, until time.Time) {
	if account == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if most := p.now().Add(longestLow); until.After(most) {
		until = most
	}
	if until.After(p.low[account]) {
		p.low[account] = until
	}
}

// note remembers an account with under a fifth of its allowance left.
func (p *Passer) note(account string, r connections.RateState) {
	if r.Limit > 0 && r.Remaining >= 0 && r.Remaining*5 < r.Limit && r.Reset.After(p.now()) {
		p.setLow(account, r.Reset)
	}
}

// failure is the error of a host as the caller of a Passer gets it.
func (p *Passer) failure(ctx context.Context, src Source, err error) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	var he *connections.Error
	if errors.Is(err, connections.ErrContentMismatch) {
		if src.Forget != nil {
			src.Forget()
		}
		if src.Mismatch != nil {
			src.Mismatch()
		}
		return &space.UnavailableError{Msg: "The attachment is not what was stored under its name.", Err: err}
	}
	if errors.As(err, &he) {
		switch he.Code {
		case connections.CodeRateLimited:
			p.setLow(src.Account, p.now().Add(he.RetryAfter))
			return &space.NotCachedError{Err: err, RetryAfter: he.RetryAfter, Msg: "The repository's host is limiting this server for a moment. Try again later."}
		case connections.CodeNotFound, connections.CodeRefused, connections.CodeTooLarge, connections.CodeInvalid:
			// Not to be had this way: Git may still have it.
			return space.ErrNotPassed
		}
	}
	return &space.NotCachedError{Err: err, RetryAfter: failedRetry, Msg: "The attachment cannot be read from where it is stored at the moment. Try again shortly."}
}

// --- opening ------------------------------------------------------------------------

// size asks for the size of a file when it is not known.
func (p *Passer) size(ctx context.Context, src *Source) error {
	if src.Size >= 0 {
		return nil
	}
	if connections.EmptyBlob(src.ID) {
		src.Size = 0
		return nil
	}
	var done func()
	if err := p.until(ctx, func() (ok bool) { done, ok = p.direct(*src, readerOf(ctx)); return ok }); err != nil {
		return err
	}
	defer done()
	n, rate, err := src.Stat(ctx)
	if err != nil {
		return p.failure(ctx, *src, err)
	}
	p.note(src.Account, rate)
	p.learned(src, n)
	return nil
}

func (p *Passer) learned(src *Source, n int64) {
	src.Size = n
	if src.Learned != nil {
		src.Learned(n)
	}
}

// Stat is AssetPasser.StatPart.
func (p *Passer) Stat(ctx context.Context, src Source) (space.AssetInfo, error) {
	if src.Size < 0 && p.isLow(src.Account) {
		return space.AssetInfo{}, space.ErrNotPassed
	}
	if err := p.size(ctx, &src); err != nil {
		return space.AssetInfo{}, err
	}
	return space.AssetInfo{ID: src.ID, Size: src.Size}, nil
}

// Open is AssetPasser.OpenPart. A file that turns out to be one the cache keeps
// is ErrNotPassed.
func (p *Passer) Open(ctx context.Context, src Source, want space.AssetRange) (*space.AssetPart, error) {
	var pl place
	part, err := p.open(ctx, src, want, &pl)
	if err != nil {
		pl.give()
		return nil, err
	}
	part.Body = &body{ReadCloser: part.Body, p: p, ctx: ctx, src: src, done: pl.give}
	return part, nil
}

// place is one of a reader's own places, while it has one.
type place struct{ leave func() }

func (pl *place) give() {
	if pl.leave != nil {
		pl.leave()
		pl.leave = nil
	}
}

func (p *Passer) open(ctx context.Context, src Source, want space.AssetRange, pl *place) (*space.AssetPart, error) {
	// A suffix, and a part past the end, need the size first.
	if want.Kind == space.AssetSuffix {
		if src.Size < 0 {
			var err error
			if pl.leave, err = p.enter(ctx, readerOf(ctx), func() bool { return false }); err != nil {
				return nil, err
			}
		}
		if err := p.size(ctx, &src); err != nil {
			return nil, err
		}
	}
	for again := false; ; again = true {
		start, length := want.From, int64(-1)
		if src.Size >= 0 {
			var ok bool
			if start, length, ok = want.Resolve(src.Size); !ok {
				return nil, &space.AssetRangeError{ID: src.ID, Size: src.Size}
			}
			if length == 0 {
				return &space.AssetPart{Body: io.NopCloser(eof{}), ID: src.ID}, nil
			}
		} else if want.Kind == space.AssetWhole {
			start = 0
		} else if want.Kind == space.AssetSpan && want.To < farOff {
			length = want.To - want.From + 1
		}
		if s := p.join(src, start); s != nil {
			pl.give()
			return s.part(ctx, start, length)
		}
		if p.isLow(src.Account) {
			return nil, space.ErrNotPassed
		}
		var done func()
		var s *spool
		if pl.leave == nil {
			var err error
			if pl.leave, err = p.enter(ctx, readerOf(ctx), func() bool { s = p.joinable(src, start); return s != nil }); err != nil {
				return nil, err
			}
			if s != nil {
				return s.part(ctx, start, length)
			}
		}
		err := p.until(ctx, func() (ok bool) {
			if done, ok = p.direct(src, readerOf(ctx)); ok {
				return true
			}
			if s = p.spools[src.key()]; s != nil {
				s.refs++
				return true
			}
			// Full, but not with this file: one read for all who want it.
			return src.Size >= 0 && p.maySpool(src, readerOf(ctx))
		})
		if err != nil {
			return nil, err
		}
		switch {
		case s != nil:
			pl.give()
			if src.Size < 0 {
				start, length, _ = want.Resolve(s.size)
			}
			return s.part(ctx, start, length)
		case done == nil:
			return p.share(ctx, src, start, length, pl)
		}
		part, skip, err := p.straight(ctx, &src, start, length, done)
		switch {
		case err == errOtherSize:
			if again {
				return nil, &space.NotCachedError{RetryAfter: failedRetry, Msg: "The attachment cannot be read from where it is stored at the moment. Try again shortly."}
			}
			src.Size = -1
			continue
		case errors.Is(err, connections.ErrRangeNotSatisfiable) && src.Size < 0:
			if err := p.size(ctx, &src); err != nil {
				return nil, err
			}
			continue
		case skip:
			if src.Size < 0 {
				return nil, space.ErrNotPassed
			}
			start, length, _ = want.Resolve(src.Size)
			return p.share(ctx, src, start, length, pl)
		}
		return part, err
	}
}

// errOtherSize: the host's file has another size than it said before.
var errOtherSize = errors.New("the size of the file is another one")

// farOff is past the end of any file: a range that ends there goes to the end.
const farOff = int64(1) << 62

type eof struct{}

func (eof) Read([]byte) (int, error) { return 0, io.EOF }

// straight reads the part from the host for one reader. skip says that the host
// would send too much before it.
func (p *Passer) straight(ctx context.Context, src *Source, start, length int64, done func()) (part *space.AssetPart, skip bool, err error) {
	n := length
	if src.Size >= 0 && start+length == src.Size {
		n = -1
	}
	c, err := src.Open(ctx, start, n)
	if err != nil {
		done()
		if errors.Is(err, connections.ErrRangeNotSatisfiable) {
			return nil, false, err
		}
		return nil, false, p.failure(ctx, *src, err)
	}
	drop := func() { c.Body.Close(); done() }
	p.note(src.Account, c.Rate)
	switch {
	case src.Size < 0 && c.Size >= 0:
		p.learned(src, c.Size)
		if p.cache.Keeps(src.Space, c.Size) {
			drop()
			return nil, false, space.ErrNotPassed
		}
		if length < 0 || length > c.Size-start {
			length = c.Size - start
		}
		if length <= 0 {
			drop()
			return nil, false, &space.AssetRangeError{ID: src.ID, Size: c.Size}
		}
	case src.Size < 0:
		drop()
		return nil, false, space.ErrNotPassed
	case c.Size >= 0 && c.Size != src.Size:
		drop()
		if src.Forget != nil {
			src.Forget()
			return nil, false, errOtherSize
		}
		return nil, false, p.failure(ctx, *src, connections.MismatchError(""))
	}
	if c.Skip > maxSkip {
		drop()
		return nil, true, nil
	}
	b := c.Body
	if length == src.Size {
		if b, err = connections.VerifyContents(b, src.ID, src.Size); err != nil {
			drop()
			return nil, false, space.ErrNotPassed
		}
	}
	return &space.AssetPart{Body: &closer{b, done}, ID: src.ID, Size: src.Size, Start: start, Length: length}, false, nil
}

type closer struct {
	io.ReadCloser
	done func()
}

func (c *closer) Close() error {
	err := c.ReadCloser.Close()
	c.done()
	return err
}

// body gives the errors of the interface for those of the host.
type body struct {
	io.ReadCloser
	p    *Passer
	ctx  context.Context
	src  Source
	done func()
	err  error
}

func (b *body) Read(q []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.ReadCloser.Read(q)
	if err != nil && err != io.EOF {
		if err = b.p.failure(b.ctx, b.src, err); errors.Is(err, space.ErrNotPassed) {
			err = &space.UnavailableError{Msg: "The attachment could not be read from where it is stored.", Err: err}
		}
		b.err = err
	}
	return n, err
}

func (b *body) Close() error {
	err := b.ReadCloser.Close()
	b.done()
	return err
}
