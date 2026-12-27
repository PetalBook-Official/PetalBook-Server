package connections

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"time"

	"petalbook.app/server/internal/store"
)

// A connection may be copied for a use that comes after it: the removal of
// files from GitHub Pages once the person is gone. Copies hold the pair the
// link held, and a refresh token is good for one renewal, so they are renewed
// as a link is: one renewal at a time in this process (renewing), one process
// at a time by a lease in the rows, and the new pair replaces every copy of the
// pair it was made from.

// Exported is what a link held when it was copied.
type Exported struct {
	Pair
	// Subject is the account at the host, Connection the connection the pair is
	// of: another for each time the person connects.
	Subject, Connection string
}

// ConnectionOf names the connection a link is of now (Exported.Connection).
func ConnectionOf(l *store.RepoLink) string {
	return l.ID + "." + strconv.FormatInt(l.Connected.UnixMilli(), 10)
}

// Export is the pair of tokens a person's link holds now, as stored (the access
// token may have ended), for a copy that outlives the link. The caller removes
// the link next: the link's renewal lease is taken and not given back, so that
// nothing spends the refresh token in between (it ends by itself). A renewal
// under way is waited for, as long as one may take: no transaction and no
// connection to the database is held meanwhile.
func (t *Tokens) Export(ctx context.Context, providerID, userID string) (*Exported, error) {
	for end := time.Now().Add(exportWait); ; {
		row, err := store.GetRepoLink(ctx, t.opt.Store.Q(), providerID, userID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNoAuthorization
		}
		if err != nil {
			return nil, err
		}
		if row.State != store.LinkOK || row.AccessEnc == "" {
			return nil, ErrAuthorizationExpired
		}
		bind := Key(providerID, userID)
		access, err := t.opt.Secrets.Open(bind, purposeAccess, row.AccessEnc)
		if err != nil {
			return nil, err
		}
		e := &Exported{Pair: Pair{Access: string(access), AccessExpires: row.AccessExpires, RefreshExpires: row.RefreshExpires},
			Subject: row.Subject, Connection: ConnectionOf(row)}
		if row.RefreshEnc == "" {
			return e, nil
		}
		r, err := t.opt.Secrets.Open(bind, purposeRefresh, row.RefreshEnc)
		if err != nil {
			return nil, err
		}
		e.Refresh = string(r)
		now := t.opt.Now()
		claimed, err := store.ClaimLinkRenewal(ctx, t.opt.Store.Q(), row.ID, row.Version, now, now.Add(renewLease))
		if err != nil {
			return nil, err
		}
		// A renewal is under way: what it stores is what is to be copied. A lease
		// that outlives the longest renewal is of a process that died.
		if claimed {
			t.noteExport(row.ID, now.Add(renewLease))
			return e, nil
		}
		if t.exportedUntil(row.ID, row.RenewingUntil) {
			return e, nil // the lease is what an earlier call for the same removal left
		}
		if time.Now().After(end) {
			t.log.Warn("a renewal of a connection that is copied did not end; the copy holds the pair from before it, which may be spent", "provider", providerID, "user", userID)
			return e, nil
		}
		select {
		case <-time.After(exportPoll):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

const (
	exportWait = renewTimeout + writeTimeout + time.Second
	exportPoll = 100 * time.Millisecond
)

// noteExport remembers the lease Export left on a link, by when it ends.
func (t *Tokens) noteExport(link string, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.opt.Now()
	maps.DeleteFunc(t.exported, func(_ string, u time.Time) bool { return !u.After(now) })
	t.exported[link] = until
}

func (t *Tokens) exportedUntil(link string, until time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	u, ok := t.exported[link]
	return ok && u.UnixMilli() == until.UnixMilli()
}

// ErrNoCopies: the copies went while their pair was renewed.
var ErrNoCopies = errors.New("no copy of the connection is left")

// Copies is where the copies of one pair are kept.
type Copies interface {
	// Read is the pair they hold now; ErrNoCopies when there are none,
	// ErrAuthorizationExpired with the pair when the host refused it before.
	Read(ctx context.Context) (Pair, error)
	// Claim takes the renewal lease of the copies as Read found them.
	Claim(ctx context.Context, now, until time.Time) (bool, error)
	// Release gives it back.
	Release(ctx context.Context, until time.Time) error
	// Replace puts the new pair in the place of the one read, in every copy of
	// the same connection, in one transaction; ErrNoCopies when none is left.
	Replace(ctx context.Context, renewed Pair) error
}

// CopyPair is the pair of the copies, renewed first when its access token has
// less than five minutes left. key names whose copies they are. A new pair that
// cannot be stored is kept in memory and stored at the next call, and is not
// handed out before: the error then says to try again. ErrNoCopies with a pair:
// it was renewed, and there is no copy to keep it in.
func (t *Tokens) CopyPair(ctx context.Context, providerID, key string, c Copies) (Pair, error) {
	k := "copies:" + Key(providerID, key)
	t.mu.Lock()
	for {
		r, ok := t.renewing[k]
		if !ok {
			break
		}
		t.mu.Unlock()
		select {
		case <-r.done:
		case <-ctx.Done():
			return Pair{}, ctx.Err()
		}
		t.mu.Lock()
	}
	r := &renewal{done: make(chan struct{})}
	t.renewing[k] = r
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.renewing, k)
		t.mu.Unlock()
		close(r.done)
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewTimeout)
	defer cancel()
	for pass := 0; pass < 3; pass++ {
		p, err := c.Read(ctx)
		if err != nil && !errors.Is(err, ErrAuthorizationExpired) {
			return Pair{}, err
		}
		if kept, ok := t.unsavedOf(p.Refresh); ok {
			return t.storeCopies(ctx, providerID, p.Refresh, kept, c)
		}
		if err != nil {
			return Pair{}, err
		}
		now := t.opt.Now()
		if p.AccessExpires.IsZero() || now.Add(renewBefore).Before(p.AccessExpires) {
			return p, nil
		}
		if p.Refresh == "" {
			if now.Before(p.AccessExpires) {
				return p, nil
			}
			return Pair{}, ErrAuthorizationExpired
		}
		prov, ok := t.opt.Registry.Get(providerID)
		rf, isRefresher := prov.(Refresher)
		if !ok || !isRefresher {
			return Pair{}, Errorf(providerID, http.StatusConflict, CodeNotConfigured, "This provider is not set up.")
		}
		if _, held := t.opt.Store.Held(); held {
			if now.Before(p.AccessExpires) {
				return p, nil
			}
			return Pair{}, errHeld(providerID)
		}
		until := now.Add(renewLease)
		claimed, err := c.Claim(ctx, now, until)
		if err != nil {
			return Pair{}, err
		}
		if !claimed {
			if t.claimLostHook != nil {
				t.claimLostHook()
			}
			continue // renewed or removed since it was read, or being renewed elsewhere
		}
		return t.renewCopies(ctx, providerID, rf, p, until, c)
	}
	e := Errorf(providerID, http.StatusServiceUnavailable, CodeUnavailable, "The authorisation is being renewed; try again.")
	e.RetryAfter = renewTimeout
	return Pair{}, e
}

// renewCopies asks the host for a new pair in the place of p, whose lease the
// caller holds.
func (t *Tokens) renewCopies(ctx context.Context, providerID string, rf Refresher, p Pair, until time.Time, c Copies) (Pair, error) {
	defer func() {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
		defer cancel()
		if err := c.Release(wctx, until); err != nil {
			t.log.Warn("could not give a renewal lease back; it ends by itself", "provider", providerID, "error", err)
		}
	}()
	renewed, err := rf.RefreshTokens(ctx, p.Refresh)
	if errors.Is(err, ErrRevoked) {
		return Pair{}, ErrAuthorizationExpired
	}
	if err != nil {
		return Pair{}, err
	}
	n := *renewed
	if n.Refresh == "" { // a host that does not rotate
		n.Refresh, n.RefreshExpires = p.Refresh, p.RefreshExpires
	}
	return t.storeCopies(ctx, providerID, p.Refresh, n, c)
}

// storeCopies puts a new pair in the place of the one made with spent, which is
// dead at the host.
func (t *Tokens) storeCopies(ctx context.Context, providerID, spent string, n Pair, c Copies) (Pair, error) {
	t.mu.Lock()
	t.unsaved[spent] = n
	t.mu.Unlock()
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	var err error
	for try := 0; try < 3; try++ {
		if try > 0 {
			time.Sleep(time.Duration(try) * 100 * time.Millisecond)
		}
		if err = c.Replace(wctx, n); err == nil || errors.Is(err, ErrNoCopies) {
			break
		}
	}
	if err != nil && !errors.Is(err, ErrNoCopies) {
		t.log.Error("could not store the renewed pair of a copied connection; it is kept and stored at the next try", "provider", providerID, "error", err)
		e := Errorf(providerID, http.StatusServiceUnavailable, CodeUnavailable, "The renewed authorisation could not be stored; it is tried again.")
		e.Err = err
		return Pair{}, e
	}
	t.mu.Lock()
	delete(t.unsaved, spent)
	t.mu.Unlock()
	return n, err
}

// unsavedOf is the pair that was made from a refresh token and not stored yet.
func (t *Tokens) unsavedOf(spent string) (Pair, bool) {
	if spent == "" {
		return Pair{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	p, ok := t.unsaved[spent]
	return p, ok
}

// TakeUnsaved is the pair that was made from a refresh token and could not be
// stored; it is not kept any longer. For ending the grant of a copy that went.
func (t *Tokens) TakeUnsaved(spent string) (Pair, bool) {
	p, ok := t.unsavedOf(spent)
	t.mu.Lock()
	delete(t.unsaved, spent)
	t.mu.Unlock()
	return p, ok
}
