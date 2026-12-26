package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Blocking people, and the invitations to spaces a person has (Core's docs/api.md,
// "Blocking, and invitations to a space"). A block is its person's own: nothing here
// is audited, and no line of the log names who blocked whom.

// maxOwnInvites is how many invitations the caller is shown.
const maxOwnInvites = 200

type personRef struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

func toPersonRef(p store.PersonRef) personRef { return personRef{p.ID, p.Username, p.Name} }

type blockResp struct {
	User    personRef `json:"user"`
	Created string    `json:"created"`
}

func toBlock(b store.Block) blockResp {
	return blockResp{toPersonRef(b.PersonRef), rfc3339(time.UnixMilli(b.Created))}
}

func (s *server) listBlocks(c *call) {
	l, err := store.ListBlocks(c.r.Context(), s.opt.Store.Q(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]blockResp, len(l))
	for i, b := range l {
		out[i] = toBlock(b)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Blocks []blockResp `json:"blocks"`
	}{out})
}

func (s *server) putBlock(c *call) {
	if !s.readJSONMax(c.w, c.r, &struct{}{}, true, authBodyLimit) {
		return
	}
	b, err := s.spaces.BlockPerson(c.r.Context(), c.user().ID, c.r.PathValue("user"))
	s.answerBlock(c, b, err)
}

// blockByText blocks the person with a whole username. Not by address: the answer
// would say whose it is.
func (s *server) blockByText(c *call) {
	var req struct {
		User string `json:"user"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if !strings.HasPrefix(strings.TrimSpace(req.User), "@") {
		writeError(c.w, http.StatusBadRequest, "invalid", "User is a whole username that starts with @.")
		return
	}
	name, kind := s.personKey(c, req.User)
	if kind == keyNobody {
		s.fail(c.w, spaces.ErrUserNotFound)
		return
	}
	b, err := s.spaces.BlockByName(c.r.Context(), c.user().ID, name, s.budget(c, true))
	s.answerBlock(c, b, err)
}

func (s *server) answerBlock(c *call, b spaces.Blocked, err error) {
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type shared struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		CanLeave  bool   `json:"canLeave"`
		CanRemove bool   `json:"canRemove"`
	}
	type sharedPage struct {
		Space string `json:"space"`
		Page  string `json:"page"`
		Title string `json:"title"`
	}
	in, pages := make([]shared, len(b.Spaces)), make([]sharedPage, len(b.Pages))
	for i, x := range b.Spaces {
		in[i] = shared{x.ID, x.Name, x.CanLeave, x.CanRemove}
	}
	for i, x := range b.Pages {
		pages[i] = sharedPage{x.SpaceID, x.PageID, x.Title}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Block  blockResp    `json:"block"`
		Shared []shared     `json:"shared"`
		Pages  []sharedPage `json:"pages"`
	}{toBlock(b.Block), in, pages})
}

func (s *server) deleteBlock(c *call) {
	if err := store.UnblockPerson(c.r.Context(), s.opt.Store.Q(), c.user().ID, c.r.PathValue("user")); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// --- invitations of the caller -----------------------------------------------------

func (s *server) mySpaceInvites(c *call) {
	l, err := store.ListInvitesOfPerson(c.r.Context(), s.opt.Store.Q(), c.user().ID, maxOwnInvites, s.now())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type spaceRef struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	type item struct {
		Space   spaceRef  `json:"space"`
		Role    string    `json:"role"`
		By      personRef `json:"by"`
		Created string    `json:"created"`
		Email   string    `json:"email,omitempty"` // the address of theirs that was invited
	}
	out := make([]item, len(l))
	for i, x := range l {
		out[i] = item{spaceRef{x.SpaceID, x.SpaceName}, x.Role, toPersonRef(x.By), rfc3339(time.UnixMilli(x.Created)), x.Email}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Invites []item `json:"invites"`
	}{out})
}

func (s *server) acceptSpaceInvite(c *call) {
	if !s.readJSONMax(c.w, c.r, &struct{}{}, true, authBodyLimit) {
		return
	}
	i, made, err := s.spaces.AcceptSpaceInvite(c.r.Context(), c.user().ID, c.r.PathValue("space"))
	if errors.Is(err, spaces.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "There is no such invitation.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if made {
		d := map[string]any{"space": i.SpaceID, "role": i.Role, "via": viaInvite, "by": i.By.ID}
		s.nameRoles(c.r.Context(), d, i.Role)
		s.auditGroup(c, store.DefaultTenantID, "space_member_added", c.user().ID, d)
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) declineSpaceInvite(c *call) {
	err := s.opt.Store.Tx(c.r.Context(), func(q store.Q) error {
		return store.SettleSpaceInvites(c.r.Context(), q, c.r.PathValue("space"), c.user().ID, "")
	})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// inviteNote is the payload of the notification "invite".
type inviteNote struct {
	Space   string `json:"space"`
	Role    string `json:"role"`
	By      string `json:"by"`
	ByID    string `json:"byId"`
	Invited bool   `json:"invited,omitempty"`
}

// tellAdded tells a person that they were added to the space, or invited to it.
// Somebody who blocked the caller gets nothing; an administrator who acts through the
// administration is not stopped. A failure is only logged: it is done.
func (s *server) tellAdded(c *call, user, role string, invited bool) {
	note := inviteNote{c.sp.Info.Name, s.roleLabel(c.r.Context(), role), c.user().Name, c.user().ID, invited}
	by := c.user().ID
	if c.sp.Info.ViaAdmin {
		by = ""
	}
	if err := store.NotifyUserFrom(c.r.Context(), s.opt.Store.Q(), by, "", user, store.NotifyInvite, c.sp.Info.ID, note, s.now()); err != nil {
		s.log.Warn("could not write a notification", "error", err)
	}
}

// --- whole usernames, and what naming new people costs --------------------------------

type keyKind int

const (
	keyNone   keyKind = iota // neither: words
	keyNobody                // @ and what no username can be
	keyWhole
)

// personKey reads a whole username ("@bob"). A whole address is nobody: who holds
// one is not looked up.
func (s *server) personKey(c *call, in string) (string, keyKind) {
	in = strings.TrimSpace(in)
	if strings.HasPrefix(in, "@") {
		name, err := auth.NormalizeUsername(in)
		if err != nil {
			return "", keyNobody
		}
		return name, keyWhole
	}
	if strings.Contains(in, "@") {
		if _, _, ok := s.auth.Address(c.r.Context(), in); ok {
			return "", keyNobody
		}
	}
	return "", keyNone
}

const (
	maxAskedKeys    = 1000    // of one person
	maxAskedOverall = 200_000 // of everybody
)

// askedKeys remembers which usernames each person paid for in the last hour: asking
// again is free, whatever the answer was. One that is not remembered (after a
// restart, or past the bounds) costs once more.
type askedKeys struct {
	mu  sync.Mutex
	n   int
	m   map[string]map[string]time.Time
	now func() time.Time
}

func newAskedKeys(now func() time.Time) *askedKeys {
	return &askedKeys{m: map[string]map[string]time.Time{}, now: now}
}

// paid says whether the person paid for the name within the hour.
func (a *askedKeys) paid(user, name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.m[user][name]
	return ok && !at.Before(a.now().Add(-time.Hour))
}

// take asks spend for the number of the names the person did not pay for, and
// extra, and remembers the names when it agrees.
func (a *askedKeys) take(user string, names []string, extra int, spend func(n int) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.now().Add(-time.Hour)
	own := a.m[user]
	var fresh []string
	for _, k := range names {
		if at, ok := own[k]; !ok || at.Before(old) {
			fresh = append(fresh, k)
		}
	}
	if len(fresh)+extra == 0 {
		return nil
	}
	if err := spend(len(fresh) + extra); err != nil {
		return err
	}
	a.keep(user, fresh, old)
	return nil
}

func (a *askedKeys) keep(user string, keys []string, old time.Time) {
	forget := func(user string) {
		own := a.m[user]
		for k, at := range own {
			if at.Before(old) {
				delete(own, k)
				a.n--
			}
		}
		if len(own) == 0 {
			delete(a.m, user)
		}
	}
	if len(a.m[user])+len(keys) > maxAskedKeys {
		forget(user)
	}
	if a.n+len(keys) > maxAskedOverall {
		for u := range a.m {
			forget(u)
		}
	}
	for _, k := range keys {
		if a.n >= maxAskedOverall || len(a.m[user]) >= maxAskedKeys {
			return
		}
		if a.m[user] == nil {
			a.m[user] = map[string]time.Time{}
		}
		if _, there := a.m[user][k]; !there {
			a.n++
		}
		a.m[user][k] = a.now()
	}
}

// knownOnly says whether a search of the personal home by words goes through the
// people the caller knows only (people.homeSearch).
func (s *server) knownOnly(ctx context.Context) (bool, error) {
	e, err := s.settings.Get(ctx, store.DefaultTenantID, settings.PeopleHomeSearch)
	if err != nil {
		return true, err
	}
	return e.Value != settings.PeopleAll, nil
}

// peopleBudget is spaces.Budget of the caller: the budget a page's people are
// counted in, at the site's value. While everybody can be listed a username costs
// nothing, but where it reaches the accounts of organisations too (anywhere).
type peopleBudget struct {
	s        *server
	c        *call
	anywhere bool
}

func (s *server) budget(c *call, anywhere bool) peopleBudget { return peopleBudget{s, c, anywhere} }

func (b peopleBudget) limit() (int, error) {
	rule, err := b.s.settings.PageRule(b.c.r.Context(), store.DefaultTenantID)
	return rule.NewPeoplePerHour, err
}

func (b peopleBudget) namesCost() (bool, error) {
	if b.anywhere {
		return true, nil
	}
	return b.s.knownOnly(b.c.r.Context())
}

func (b peopleBudget) Costs(name string) (bool, error) {
	if _, err := auth.NormalizeUsername(name); err != nil {
		return false, nil // nobody can have it
	}
	costs, err := b.namesCost()
	return costs && !b.s.sharedPages.asked.paid(b.c.user().ID, name), err
}

func (b peopleBudget) Left() (int, error) {
	limit, err := b.limit()
	if err != nil {
		return 0, err
	}
	return b.s.sharedPages.leftNew(b.c.user().ID, limit), nil
}

func (b peopleBudget) Take(names []string, addresses int) error {
	var cost []string
	for _, n := range names {
		costs, err := b.Costs(n)
		if err != nil {
			return err
		}
		if costs {
			cost = append(cost, n)
		}
	}
	if len(cost)+addresses == 0 {
		return nil
	}
	limit, err := b.limit()
	if err != nil {
		return err
	}
	return b.s.sharedPages.asked.take(b.c.user().ID, cost, addresses, func(n int) error {
		if wait, ok := b.s.sharedPages.takeNew(b.c.user().ID, n, limit); !ok {
			return &spaces.RateLimitedError{RetryAfter: wait, Msg: "You have named many new people; try again later."}
		}
		return nil
	})
}

// searchHome is the people search of the personal home by a person.
func (s *server) searchHome(c *call, q string, limit int) ([]store.PersonRef, error) {
	ctx, me := c.r.Context(), c.user().ID
	name, kind := s.personKey(c, q)
	switch kind {
	case keyNobody:
		return nil, nil
	case keyWhole:
		return s.spaces.FindInHome(ctx, me, name, s.budget(c, false))
	}
	known, err := s.knownOnly(ctx)
	if err != nil {
		return nil, err
	}
	return store.SearchPeople(ctx, s.opt.Store.Q(), store.InTenant(store.DefaultTenantID), store.PeopleSearch{Viewer: me, Known: known}, q, limit)
}

// writeLimit is an error that names a limit.
func writeLimit(w http.ResponseWriter, status int, code, message string, limit int) {
	writeJSON(w, status, struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Limit   int    `json:"limit"`
	}{code, message, limit})
}
