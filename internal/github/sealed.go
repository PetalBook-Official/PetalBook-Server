package github

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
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
}

func (c sealed) pair() connections.Pair {
	return connections.Pair{Access: c.Access, Refresh: c.Refresh, AccessExpires: c.AccessExpires, RefreshExpires: c.RefreshExpires}
}

func (c sealed) with(p connections.Pair) sealed {
	c.Access, c.Refresh, c.AccessExpires, c.RefreshExpires = p.Access, p.Refresh, p.AccessExpires, p.RefreshExpires
	return c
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
// next.
func (s *Service) SealCredential(ctx context.Context, userID string, targets []store.PagesCopy) error {
	e, err := s.tok.Export(ctx, s.id, userID)
	if err != nil {
		return err
	}
	c := sealed{Subject: e.Subject, Connection: e.Connection}.with(e.Pair)
	return store.Atomically(ctx, s.opt.Store.Q(), func(q store.Q) error {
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

// SealedPushToken is the token that the sealed copy on a target gives for its
// repository, renewed when it has ended. Every error is a
// *gitstore.CredentialError; Offline when it is worth trying again.
func (s *Service) SealedPushToken(ctx context.Context, repo, branch string) (string, error) {
	c := &copies{s: s, repo: strings.ToLower(repo), branch: branch}
	t, err := store.GetPagesTarget(ctx, s.opt.Store.Q(), repo, branch)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", offlineErr(err)
	}
	c.userID, _, _ = strings.Cut(t.Sealed, ":")
	if c.userID == "" {
		return "", credErr(CodeConnectionMissing, "no sealed connection is kept for the repository", nil)
	}
	p, err := s.tok.CopyPair(ctx, s.id, c.userID, c)
	switch {
	case errors.Is(err, connections.ErrNoCopies):
		if p.Access != "" {
			// The last copy went while its pair was renewed: what ended it could
			// revoke nothing with the pair it had.
			if left, err := store.PagesCopies(ctx, s.opt.Store.Q()); err == nil {
				s.endGrant(ctx, c.own.with(p), left)
			}
		}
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

// endGrant revokes the grant of a copy that is gone (best effort), unless one
// of the copies left, or a person's connection, is of the same account.
func (s *Service) endGrant(ctx context.Context, c sealed, left []store.PagesCopy) {
	st, err := s.state(ctx)
	if err != nil || st == nil || st.rec.ClientID == "" || st.secret == "" || c.Subject == "" {
		return
	}
	for _, x := range left {
		if o, err := s.unseal(x); err != nil || o.Subject == c.Subject {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	connected := func() bool {
		held, err := store.LinkHolds(ctx, s.opt.Store.Q(), s.id, c.Subject)
		return err != nil || held
	}
	if connected() {
		return
	}
	if p, ok := s.tok.TakeUnsaved(c.Refresh); ok {
		c = c.with(p)
	}
	if !c.AccessExpires.IsZero() && !s.opt.Now().Before(c.AccessExpires) {
		p, err := s.RefreshTokens(ctx, c.Refresh)
		if err != nil {
			s.log.Info("the grant of a removed copy could not be revoked", "reason", "its tokens have ended")
			return
		}
		// The person may have connected again while GitHub was asked.
		if c = c.with(*p); connected() {
			return
		}
	}
	if err := s.c.RevokeGrant(ctx, st.rec.ClientID, st.secret, c.Access); err != nil {
		s.log.Info("GitHub did not revoke a grant", "reason", reason(err))
	}
}

// copied says whether a sealed copy uses the GitHub account (or may: a copy
// that cannot be read counts).
func (s *Service) copied(ctx context.Context, subject string) bool {
	all, err := store.PagesCopies(ctx, s.opt.Store.Q())
	if err != nil {
		return true
	}
	for _, x := range all {
		if o, err := s.unseal(x); err != nil || o.Subject == subject {
			return true
		}
	}
	return false
}
