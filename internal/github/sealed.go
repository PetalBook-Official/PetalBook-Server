package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
)

// Sealed copies of a person's connection, kept on GitHub Pages targets for a
// removal that has to be made after the account is gone (store.PagesCopy).
// They all hold the connection's one pair of tokens: connections.CopyPair
// renews it for all of them.
//
// A grant at GitHub is one for each App and GitHub account, and revoking it ends
// every token of that account for the App, whichever connection it came from. So
// it is revoked only when nothing here uses the account any more: no copy, and
// no person's connection.

// sealed is what a sealed copy holds.
type sealed struct {
	Access         string    `json:"a"`
	Refresh        string    `json:"r"`
	AccessExpires  time.Time `json:"ae"`
	RefreshExpires time.Time `json:"re"`
	Subject        string    `json:"s"`
	Connection     string    `json:"c"`
	// Provider is whose App the pair is of ("" is the first provider).
	Provider string `json:"p,omitempty"`
	// Dead: GitHub refused the pair. It gives no token and holds no grant.
	Dead bool `json:"d,omitempty"`
}

func (c sealed) pair() connections.Pair {
	return connections.Pair{Access: c.Access, Refresh: c.Refresh, AccessExpires: c.AccessExpires, RefreshExpires: c.RefreshExpires}
}

func (c sealed) with(p connections.Pair) sealed {
	c.Access, c.Refresh, c.AccessExpires, c.RefreshExpires = p.Access, p.Refresh, p.AccessExpires, p.RefreshExpires
	c.Dead = false
	return c
}

// holds says whether the copy holds this provider's grant for the account.
func (s *Service) holds(c sealed, subject string) bool {
	p := c.Provider
	if p == "" {
		p = ProviderID
	}
	return !c.Dead && p == s.id && c.Subject == subject
}

const sealPurpose = "pages-removal"

func (s *Service) seal(userID string, c sealed) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return s.opt.Secrets.Seal("pages:"+userID, sealPurpose, b)
}

func (s *Service) unseal(c store.PagesCopy) (sealed, error) {
	var out sealed
	raw, err := s.opt.Secrets.Open("pages:"+c.UserID, sealPurpose, c.Copy)
	if err == nil && json.Unmarshal(raw, &out) != nil {
		err = errors.New("a sealed copy cannot be read") // never what is in it
	}
	return out, err
}

// SealCredential keeps a sealed copy of the person's connection on each of the
// targets, for the removal of their files. The person's connection is removed
// next. When it is asked for again before that, a copy renewed meanwhile holds
// the pair that lives, and the others get it.
func (s *Service) SealCredential(ctx context.Context, userID string, targets []store.PagesCopy) error {
	e, err := s.tok.Export(ctx, s.id, userID)
	if err != nil {
		return err
	}
	var over []sealed // copies of another account that these take the place of
	err = store.Atomically(ctx, s.opt.Store.Q(), func(q store.Q) error {
		over = nil
		c := sealed{Subject: e.Subject, Connection: e.Connection, Provider: s.id}.with(e.Pair)
		all, err := store.LockPagesCopies(ctx, q)
		if err != nil {
			return err
		}
		for _, x := range all {
			was, err := s.unseal(x)
			if err != nil || x.UserID != userID {
				continue
			}
			if was.Connection == c.Connection && !was.Dead && was.AccessExpires.After(c.AccessExpires) {
				c = c.with(was.pair())
			}
			if was.Subject != c.Subject && slices.ContainsFunc(targets, func(t store.PagesCopy) bool { return strings.EqualFold(t.Repo, x.Repo) && t.Branch == x.Branch }) {
				over = append(over, was)
			}
		}
		// Copies an earlier try left hold what the connection held then.
		if _, err := s.replaceCopies(ctx, q, userID, c); err != nil {
			return err
		}
		for _, t := range targets {
			copy, err := s.seal(userID, c)
			if err != nil {
				return err
			}
			if err := store.SealPagesTarget(ctx, q, store.PagesCopy{Repo: t.Repo, Branch: t.Branch, UserID: userID, Copy: copy}, s.opt.Now()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || len(over) == 0 {
		return err
	}
	left, err := store.PagesCopies(ctx, s.opt.Store.Q())
	if err != nil {
		s.log.Warn("could not end the grants of copies that were replaced", "error", err)
		return nil // the copies are made
	}
	for i, was := range over {
		if !slices.ContainsFunc(over[:i], func(o sealed) bool { return o.Subject == was.Subject }) {
			s.endGrant(ctx, was, left)
		}
	}
	return nil
}

// restate puts to in the place of was in the person's copies that still hold
// that very pair: a pair renewed meanwhile stays.
func (s *Service) restate(ctx context.Context, userID string, was, to sealed) error {
	return store.Atomically(ctx, s.opt.Store.Q(), func(q store.Q) error {
		all, err := store.LockPagesCopies(ctx, q)
		if err != nil {
			return err
		}
		for _, x := range all {
			o, err := s.unseal(x)
			if err != nil || x.UserID != userID || o.Connection != was.Connection || o.Access != was.Access || o.Refresh != was.Refresh {
				continue
			}
			c, err := s.seal(userID, to)
			if err != nil {
				return err
			}
			if _, err := store.ReplacePagesCopy(ctx, q, x, c); err != nil {
				return err
			}
		}
		return nil
	})
}

// replaceCopies puts c in the place of the person's copies of the same
// connection, and says how many there were.
func (s *Service) replaceCopies(ctx context.Context, q store.Q, userID string, c sealed) (int, error) {
	all, err := store.PagesCopies(ctx, q)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, old := range all {
		if old.UserID != userID {
			continue
		}
		if was, err := s.unseal(old); err != nil || was.Connection != c.Connection {
			continue
		}
		renewed, err := s.seal(userID, c)
		if err != nil {
			return n, err
		}
		ok, err := store.ReplacePagesCopy(ctx, q, old, renewed)
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// copies are the copies of the connection that a target holds a copy of
// (connections.Copies).
type copies struct {
	s            *Service
	repo, branch string
	userID       string
	own          sealed            // the target's, as last read
	same         []store.PagesCopy // those with the same pair, as last read
}

func (c *copies) Read(ctx context.Context) (connections.Pair, error) {
	all, err := store.PagesCopies(ctx, c.s.opt.Store.Q())
	if err != nil {
		return connections.Pair{}, err
	}
	found := false
	for _, x := range all {
		if x.Repo == c.repo && x.Branch == c.branch && x.UserID == c.userID {
			if c.own, err = c.s.unseal(x); err != nil {
				return connections.Pair{}, err
			}
			found = true
		}
	}
	if !found {
		return connections.Pair{}, connections.ErrNoCopies
	}
	c.same = nil
	for _, x := range all {
		if o, err := c.s.unseal(x); err == nil && x.UserID == c.userID && o.Connection == c.own.Connection {
			c.same = append(c.same, x)
		}
	}
	if c.own.Dead {
		return c.own.pair(), connections.ErrAuthorizationExpired
	}
	return c.own.pair(), nil
}

func (c *copies) Claim(ctx context.Context, now, until time.Time) (bool, error) {
	return store.ClaimPagesCopies(ctx, c.s.opt.Store.Q(), c.same, now, until)
}

func (c *copies) Release(ctx context.Context, until time.Time) error {
	return store.ReleasePagesCopies(ctx, c.s.opt.Store.Q(), c.same, until)
}

func (c *copies) Replace(ctx context.Context, p connections.Pair) error {
	return store.Atomically(ctx, c.s.opt.Store.Q(), func(q store.Q) error {
		n, err := c.s.replaceCopies(ctx, q, c.userID, c.own.with(p))
		if err == nil && n == 0 {
			err = connections.ErrNoCopies
		}
		return err
	})
}

// copiesAt are the copies of the connection whose copy the target holds; nil
// when it holds none.
func (s *Service) copiesAt(ctx context.Context, repo, branch string) (*copies, error) {
	t, err := store.GetPagesTarget(ctx, s.opt.Store.Q(), repo, branch)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	user, _, _ := strings.Cut(t.Sealed, ":")
	if user == "" {
		return nil, nil
	}
	return &copies{s: s, repo: strings.ToLower(repo), branch: branch, userID: user}, nil
}

// copyPair is the pair of the copies (connections.CopyPair). One that GitHub
// refuses is marked, so that it is not asked about again and keeps no grant.
func (s *Service) copyPair(ctx context.Context, c *copies) (connections.Pair, error) {
	p, err := s.tok.CopyPair(ctx, s.id, c.userID, c)
	if errors.Is(err, connections.ErrAuthorizationExpired) && !c.own.Dead {
		dead := c.own
		dead.Dead = true
		if err := s.restate(context.WithoutCancel(ctx), c.userID, c.own, dead); err != nil {
			s.log.Warn("could not mark a sealed copy that GitHub refuses", "user", c.userID, "error", err)
		}
	}
	if errors.Is(err, connections.ErrNoCopies) && p.Access != "" {
		// The last copy went while its pair was renewed: what ended it could
		// revoke nothing with the pair it had.
		if left, err := store.PagesCopies(ctx, s.opt.Store.Q()); err == nil {
			s.endGrant(ctx, c.own.with(p), left)
		}
	}
	return p, err
}

// SealedPushToken is the token that the sealed copy on a target gives for its
// repository, renewed when it has ended. Every error is a
// *gitstore.CredentialError; Offline when it is worth trying again.
func (s *Service) SealedPushToken(ctx context.Context, repo, branch string) (string, error) {
	c, err := s.copiesAt(ctx, repo, branch)
	if err != nil {
		return "", offlineErr(err)
	}
	if c == nil {
		return "", credErr(CodeConnectionMissing, "no sealed connection is kept for the repository", nil)
	}
	p, err := s.copyPair(ctx, c)
	switch {
	case errors.Is(err, connections.ErrNoCopies):
		return "", credErr(CodeConnectionMissing, "no sealed connection is kept for the repository", nil)
	case errors.Is(err, connections.ErrAuthorizationExpired):
		return "", credErr(CodeConnectionExpired, "the sealed connection has expired", nil)
	case err != nil:
		return "", offlineErr(err)
	}
	owner, name, _ := strings.Cut(repo, "/")
	return s.canPushWith(ctx, "", p.Access, owner, name)
}

// EndSealed takes the sealed copy off a target, and with forget the target too
// (its files are removed). With the last use of the GitHub account here the
// grant is revoked.
func (s *Service) EndSealed(ctx context.Context, repo, branch string, forget bool) error {
	gone, left, err := store.EndPagesCopy(ctx, s.opt.Store.Q(), repo, branch, forget)
	if err != nil || gone == nil {
		return err
	}
	c, err := s.unseal(*gone)
	if err != nil {
		s.log.Warn("a sealed copy that was removed could not be opened; its grant stays at GitHub", "user", gone.UserID)
		return nil
	}
	s.endGrant(ctx, c, left)
	return nil
}

// WipeSealed takes a sealed copy off a target whose time is over. Its access
// token has ended by then, so ending the grant takes a renewal first: where
// GitHub cannot be asked now, the copy stays for the next try, unless last says
// that it has waited long enough.
func (s *Service) WipeSealed(ctx context.Context, repo, branch string, last bool) error {
	if !last {
		done, err := s.endGrantFirst(ctx, repo, branch)
		if err != nil {
			s.log.Info("a sealed copy is kept a while longer: its grant could not be revoked", "repo", repo, "reason", grantReason(err))
			return nil
		}
		if done {
			_, _, err := store.EndPagesCopy(ctx, s.opt.Store.Q(), repo, branch, false)
			return err
		}
	}
	return s.EndSealed(ctx, repo, branch, false)
}

// endGrantFirst revokes the grant of the copy on a target while the copy is
// still there. done is false with no error when there is nothing to revoke for
// it, or something else here still uses the account.
func (s *Service) endGrantFirst(ctx context.Context, repo, branch string) (done bool, err error) {
	st, err := s.state(ctx)
	if err != nil {
		return false, err
	}
	if st == nil || st.rec.ClientID == "" || st.secret == "" {
		return false, nil
	}
	c, err := s.copiesAt(ctx, repo, branch)
	if err != nil || c == nil {
		return false, err
	}
	if _, err := c.Read(ctx); err != nil {
		return false, nil // dead, gone or not to be read
	}
	alone := func() bool {
		all, err := store.PagesCopies(ctx, s.opt.Store.Q())
		all = slices.DeleteFunc(all, func(x store.PagesCopy) bool { return x.Repo == c.repo && x.Branch == c.branch })
		return err == nil && !s.used(ctx, c.own.Subject, all)
	}
	if !alone() {
		return false, nil
	}
	p, err := s.copyPair(ctx, c) // a new pair is stored in the copy
	switch {
	case errors.Is(err, connections.ErrAuthorizationExpired), errors.Is(err, connections.ErrNoCopies):
		return false, nil
	case err != nil:
		return false, err
	}
	if !alone() { // the person may have connected again while GitHub was asked
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	err = s.c.RevokeGrant(ctx, st.rec.ClientID, st.secret, p.Access)
	if githubapp.IsStatus(err, http.StatusNotFound, http.StatusUnprocessableEntity) && !limited(err) {
		err = nil // there is no such grant any more
	}
	return err == nil, err
}

// used says whether anything here uses the grant for the account (or may: a
// copy that cannot be read counts): one of the copies, or a person's connection.
func (s *Service) used(ctx context.Context, subject string, all []store.PagesCopy) bool {
	for _, x := range all {
		if o, err := s.unseal(x); err != nil || s.holds(o, subject) {
			return true
		}
	}
	held, err := store.LinkHolds(ctx, s.opt.Store.Q(), s.id, subject)
	return err != nil || held
}

// endGrant revokes the grant of a copy that is gone (best effort), unless one
// of the copies left, or a person's connection, is of the same account.
func (s *Service) endGrant(ctx context.Context, c sealed, left []store.PagesCopy) {
	st, err := s.state(ctx)
	if err != nil || st == nil || st.rec.ClientID == "" || st.secret == "" || c.Subject == "" || !s.holds(c, c.Subject) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if s.used(ctx, c.Subject, left) {
		return
	}
	if p, ok := s.tok.TakeUnsaved(c.Refresh); ok {
		c = c.with(p)
	}
	if s.ended(c.AccessExpires) {
		p, err := s.RefreshTokens(ctx, c.Refresh)
		if err != nil {
			s.log.Info("the grant of a removed copy could not be revoked", "reason", grantReason(err))
			return
		}
		// The person may have connected again while GitHub was asked.
		if c = c.with(*p); s.used(ctx, c.Subject, nil) {
			return
		}
	}
	if err := s.c.RevokeGrant(ctx, st.rec.ClientID, st.secret, c.Access); err != nil {
		s.log.Info("GitHub did not revoke a grant", "reason", reason(err))
	}
}

// grantReason is why a grant could not be ended, for the log.
func grantReason(err error) string {
	var ce *connections.Error
	switch {
	case errors.Is(err, connections.ErrRevoked), errors.Is(err, connections.ErrAuthorizationExpired):
		return "its tokens have ended"
	case errors.As(err, &ce):
		return ce.Code
	}
	return reason(err)
}

// copied says whether a sealed copy holds this provider's grant for the account
// of a link that went (or may: one that cannot be read counts). GitHub is asked
// about each that does not hold what the link held, or newer: the person may have ended the
// App's access there, and a copy that is dead does not keep a grant they gave
// since.
func (s *Service) copied(ctx context.Context, l *store.RepoLink) bool {
	all, err := store.PagesCopies(ctx, s.opt.Store.Q())
	if err != nil {
		return true
	}
	asked := map[string]bool{}
	for _, x := range all {
		o, err := s.unseal(x)
		if err != nil {
			return true
		}
		if !s.holds(o, l.Subject) || asked[o.Connection] {
			continue
		}
		if o.Connection == connections.ConnectionOf(l) && !o.AccessExpires.Before(l.AccessExpires) {
			return true // it holds what the link held, or a newer pair
		}
		asked[o.Connection] = true
		if s.copyLives(ctx, &copies{s: s, repo: x.Repo, branch: x.Branch, userID: x.UserID}) {
			return true
		}
	}
	return false
}

// copyLives asks GitHub about the pair of a copy. Without a clear answer it lives.
func (s *Service) copyLives(ctx context.Context, c *copies) bool {
	over := func(err error) bool {
		return errors.Is(err, connections.ErrAuthorizationExpired) || errors.Is(err, connections.ErrNoCopies)
	}
	p, err := s.copyPair(ctx, c)
	if err != nil {
		return !over(err)
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := s.c.User(actx, p.Access); err == nil || !githubapp.IsStatus(err, http.StatusUnauthorized) || limited(err) {
		return true
	}
	// Refused before its time: what the refresh token gives decides.
	p.AccessExpires = s.opt.Now()
	if err := s.restate(actx, c.userID, c.own, c.own.with(p)); err != nil {
		return true
	}
	_, err = s.copyPair(ctx, c)
	return !over(err)
}
