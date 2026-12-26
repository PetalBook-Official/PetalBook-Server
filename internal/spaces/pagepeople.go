package spaces

import (
	"context"
	"errors"
	"slices"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The people a page is shared with by name, and the addresses invited to it
// (Core's docs/api.md, "People added by name"). What a name gives is decided in
// PageAccess.
//
// An address is somebody's only when it is the one the people of the
// organisation see of an active member. For every other one the same row is
// written, whoever holds it: nothing here looks for an account first, so neither
// the answer nor its time tells whether there is one.

// MaxPeopleAtOnce is how many people one request adds.
const MaxPeopleAtOnce = 20

var (
	// ErrPeopleLimit: the page has as many people as the settings allow.
	ErrPeopleLimit = errors.New("the page has as many people as it may")
	// ErrResendLater: the mail of an invitation went out a moment ago, or as often
	// as it may.
	ErrResendLater = errors.New("the invitation was sent a moment ago, or too often")
)

// NoSuchPersonError is an entry of a request that names nobody who can be added.
type NoSuchPersonError struct{ Index int }

func (*NoSuchPersonError) Error() string { return "no such person" }
func (*NoSuchPersonError) Unwrap() error { return ErrUserNotFound }

// BlockedPersonError is an entry of a request that names somebody whom the caller
// blocked.
type BlockedPersonError struct{ Index int }

func (*BlockedPersonError) Error() string { return "the caller blocked this person" }
func (*BlockedPersonError) Unwrap() error { return ErrBlockedPerson }

// forgetPerson drops what is kept of a page and of one person's pages.
func (m *Manager) forgetPerson(k pageKey, userID string) {
	m.pages.dropPage(k)
	m.pages.dropUser(userID)
}

// PagePerson is a person of a page, as those of its space see them.
type PagePerson struct {
	store.PageShare
	Email string
	// Opens and Edits are what their name gives now.
	Opens, Edits bool
	Outside      bool
}

// insider says whether a person stands in the space's organisation, and whether
// their place there is suspended.
func (m *Manager) insider(ctx context.Context, userID string, st store.PageStanding) (in, suspended, writes bool, err error) {
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return false, false, false, err
	}
	at, in := u.standing(st.TenantID)
	in = in && hasOrg(st)
	return in, slices.Contains(u.suspended, st.TenantID), !in || at.ceiling.Has(perm.Write), nil
}

// seesEmails says whether the viewer is told the shown addresses in a space: one
// of its organisation, while the settings show them.
func (m *Manager) seesEmails(ctx context.Context, h *Handle, viewer string, st store.PageStanding, rule settings.PageRule) (bool, error) {
	if !rule.ShowEmails || !hasOrg(st) {
		return false, nil
	}
	if h.Info.ViaAdmin {
		return true, nil
	}
	in, _, _, err := m.insider(ctx, viewer, st)
	return in, err
}

// PagePeople are the people of a page as the viewer sees them, and with invited
// the addresses that wait.
func (m *Manager) PagePeople(ctx context.Context, viewer string, h *Handle, pageID string, rule settings.PageRule, invited bool) ([]PagePerson, []store.ShareInvite, error) {
	q := m.opt.Store.Q()
	st, err := m.pageStanding(ctx, pageKey{h.Info.ID, pageID})
	if err != nil {
		return nil, nil, err
	}
	rows, err := store.ListPageShares(ctx, q, h.Info.ID, pageID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]PagePerson, len(rows))
	var inside []string
	for i, r := range rows {
		in, off, writes, err := m.insider(ctx, r.UserID, st)
		if err != nil {
			return nil, nil, err
		}
		if in {
			inside = append(inside, r.UserID)
		}
		opens := rule.Opens(in) && !off && !r.Disabled
		out[i] = PagePerson{PageShare: r, Outside: !in, Opens: opens, Edits: opens && writes && r.Edit && rule.Edits(in)}
	}
	emails, err := m.seesEmails(ctx, h, viewer, st, rule)
	if err != nil {
		return nil, nil, err
	}
	if emails && len(inside) > 0 {
		shown, err := store.ShownEmails(ctx, q, st.TenantID, inside)
		if err != nil {
			return nil, nil, err
		}
		for i := range out {
			out[i].Email = shown[out[i].UserID]
		}
	}
	if !invited {
		return out, nil, nil
	}
	inv, err := store.ListPageInvites(ctx, q, h.Info.ID, pageID)
	return out, inv, err
}

// FoundPerson is somebody a page can be shared with.
type FoundPerson struct {
	store.Colleague
	Outside bool
}

// FindForPage is whom the viewer can share a page of the handle's space with: the
// account with exactly this username, or colleagues by name, address or username.
// Somebody outside who blocked the viewer is nobody, unless they are on the page.
func (m *Manager) FindForPage(ctx context.Context, viewer string, h *Handle, pageID, query string, exact bool, limit int) ([]FoundPerson, error) {
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, h.Info.TenantID)
	if err != nil {
		return nil, err
	}
	q := m.opt.Store.Q()
	org := !h.Info.Personal && h.Info.TenantID != store.DefaultTenantID
	st := store.PageStanding{TenantID: h.Info.TenantID, Personal: h.Info.Personal}
	emails, err := m.seesEmails(ctx, h, viewer, st, rule)
	if err != nil {
		return nil, err
	}
	var out []FoundPerson
	if exact {
		p, err := store.PersonByUsername(ctx, q, query)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		_, theirs, err := store.BlocksAmong(ctx, q, viewer, []string{p.ID}) // asked for nobody too
		if err != nil || p.ID == "" {
			return nil, err
		}
		in, off, _, err := m.insider(ctx, p.ID, st)
		if err != nil || off || !rule.Opens(in) {
			return nil, err
		}
		if !in && theirs[p.ID] && !h.Info.ViaAdmin {
			on, _, err := store.GetPageShare(ctx, q, h.Info.ID, pageID, p.ID)
			if err != nil || !on {
				return nil, err
			}
		}
		f := FoundPerson{store.Colleague{PersonRef: p}, !in}
		if in && emails {
			shown, err := store.ShownEmails(ctx, q, h.Info.TenantID, []string{p.ID})
			if err != nil {
				return nil, err
			}
			f.Email = shown[p.ID]
		}
		return append(out, f), nil
	}
	if !org || !rule.Opens(true) {
		return nil, nil
	}
	l, err := store.FindColleagues(ctx, q, h.Info.TenantID, query, emails, limit)
	for _, c := range l {
		out = append(out, FoundPerson{Colleague: c})
	}
	return out, err
}

// PageAdd names one person to add: one of the three is set. Key is Email's.
type PageAdd struct{ ID, Username, Email, Key string }

// PageAdded is what an addition did. New are the people who were not on the page,
// and Changed those who got another access; Fresh are the invitations of addresses
// that did not wait already, and Reinvited those that give another access now.
type PageAdded struct {
	New, Changed     []PageAddedPerson
	Fresh, Reinvited []store.ShareInvite
}

// PageAddedPerson is one of them.
type PageAddedPerson struct {
	ID      string
	Outside bool
	WasEdit bool
}

// AddPagePeople shares a page of the handle's space with people by name, and
// invites addresses: all of them or none. spend is asked for the number of new
// ones before anything is written. The refusals, in order: ErrTakeover,
// *NoSuchPersonError or ErrSharingRestricted for an entry, *BlockedPersonError,
// ErrPeopleLimit, spend's. Somebody outside the organisation who blocked the actor and
// is not on the page is nobody, before anything else is said of them.
func (m *Manager) AddPagePeople(ctx context.Context, actorID string, h *Handle, pageID, title string, adds []PageAdd, edit bool, spend func(rule settings.PageRule, n int) error) (PageAdded, error) {
	var out PageAdded
	if m.single != nil {
		return out, ErrNotFound
	}
	if h.Info.ViaAdmin {
		return out, ErrTakeover
	}
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, h.Info.TenantID)
	if err != nil {
		return out, err
	}
	k := pageKey{h.Info.ID, pageID}
	q := m.opt.Store.Q()
	st, err := store.GetPageStanding(ctx, q, k.space, k.page)
	if err != nil {
		return out, err
	}
	rows, err := store.ListPageShares(ctx, q, k.space, k.page)
	if err != nil {
		return out, err
	}
	had := map[string]bool{} // people and addresses that are there, and their access
	for _, r := range rows {
		had[r.UserID] = r.Edit
	}
	type person struct {
		id      string
		outside bool
		index   int
	}
	var people []person
	var mails []PageAdd
	var fail, blocked error
	found := make([]store.PersonRef, len(adds))
	gone := make([]bool, len(adds)) // disabled, and found because the actor blocked them
	ids := make([]string, len(adds))
	for i, a := range adds {
		p := &found[i]
		switch {
		case a.ID != "" || a.Username != "":
			*p, gone[i], err = store.PersonToShare(ctx, q, actorID, a.ID, a.Username)
		case hasOrg(st) && rule.ShowEmails:
			var c store.Colleague
			c, err = store.ColleagueByEmail(ctx, q, st.TenantID, a.Key)
			*p = c.PersonRef
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return out, err
		}
		ids[i] = p.ID
	}
	mine, theirs, err := store.BlocksAmong(ctx, q, actorID, ids)
	if err != nil {
		return out, err
	}
	for i, a := range adds {
		p := found[i]
		if p.ID == "" && a.ID == "" && a.Username == "" { // an address that is nobody's here
			if !rule.Opens(false) || edit && !rule.Edits(false) {
				return out, ErrSharingRestricted
			}
			if !slices.ContainsFunc(mails, func(b PageAdd) bool { return b.Key == a.Key }) {
				mails = append(mails, a)
			}
			continue
		}
		in, off := false, false
		if p.ID != "" {
			if in, off, _, err = m.insider(ctx, p.ID, st); err != nil {
				return out, err
			}
		}
		_, on := had[p.ID]
		off = off || gone[i]
		if off && mine[p.ID] && !on {
			// Whom the actor blocked is told as that, as somebody outside who blocked them
			// too is: never what became of the account.
			in, off = false, false
		}
		stranger := p.ID != "" && !in && !on
		if p.ID == "" || off || stranger && theirs[p.ID] && !mine[p.ID] {
			if fail == nil {
				fail = &NoSuchPersonError{i}
			}
			continue
		}
		if !rule.Opens(in) || edit && !rule.Edits(in) {
			return out, ErrSharingRestricted
		}
		if stranger && mine[p.ID] {
			if blocked == nil {
				blocked = &BlockedPersonError{i}
			}
			continue
		}
		if !slices.ContainsFunc(people, func(b person) bool { return b.id == p.ID }) {
			people = append(people, person{p.ID, !in, i})
		}
	}
	if fail != nil || blocked != nil {
		if fail == nil {
			fail = blocked
		}
		return out, fail
	}
	var strangers []person
	var strangerIDs []string
	for _, p := range people {
		if _, on := had[p.id]; p.outside && !on {
			strangers, strangerIDs = append(strangers, p), append(strangerIDs, p.id)
		}
	}
	inv, err := store.ListPageInvites(ctx, q, k.space, k.page)
	if err != nil {
		return out, err
	}
	now := m.opt.Now()
	for _, i := range inv {
		if i.Expires > now.UnixMilli() {
			had[i.EmailKey] = i.Edit
		}
	}
	n := 0
	for _, p := range people {
		if _, ok := had[p.id]; !ok {
			n++
		}
	}
	for _, a := range mails {
		if _, ok := had[a.Key]; !ok {
			n++
		}
	}
	if n > 0 {
		if len(had)+n > rule.PeoplePerPage {
			return out, ErrPeopleLimit
		}
		if err := spend(rule, n); err != nil {
			return out, err
		}
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		out = PageAdded{}
		if err := store.LockSpace(ctx, q, k.space); err != nil {
			return err
		}
		now, err := store.GetPageStanding(ctx, q, k.space, k.page)
		if err != nil {
			return err
		}
		if now.TenantID != st.TenantID {
			return ErrNotFound // moved since
		}
		// A block made meanwhile is there now, or waits for this.
		if len(strangers) > 0 {
			if err := store.LockPeopleShared(ctx, q, strangerIDs); err != nil {
				return err
			}
			mine, theirs, err := store.BlocksAmong(ctx, q, actorID, strangerIDs)
			if err != nil {
				return err
			}
			for _, p := range strangers {
				switch {
				case mine[p.id]:
					return &BlockedPersonError{p.index}
				case theirs[p.id]:
					return &NoSuchPersonError{p.index}
				}
			}
		}
		if len(people) > 0 {
			if err := store.KeepPage(ctx, q, k.space, k.page, title, m.opt.Now()); err != nil {
				return err
			}
		}
		for _, p := range people {
			named, was, err := store.GetPageShare(ctx, q, k.space, k.page, p.id)
			if err != nil {
				return err
			}
			if named && was == edit {
				continue
			}
			if err := store.PutPageShare(ctx, q, k.space, k.page, p.id, edit, actorID, m.opt.Now()); err != nil {
				return err
			}
			a := PageAddedPerson{p.id, p.outside, was}
			if named {
				out.Changed = append(out.Changed, a)
			} else {
				out.New = append(out.New, a)
			}
		}
		for _, a := range mails {
			row, fresh, changed, err := store.PutPageInvite(ctx, q, store.ShareInvite{ID: page.NewID(m.opt.Now()), SpaceID: k.space, PageID: k.page, Email: a.Email, EmailKey: a.Key, Edit: edit, By: actorID}, m.opt.Now())
			if err != nil {
				return err
			}
			if fresh {
				out.Fresh = append(out.Fresh, row)
			} else if changed {
				out.Reinvited = append(out.Reinvited, row)
			}
		}
		if len(out.New)+len(out.Fresh) == 0 {
			return nil
		}
		n, err := store.CountPagePeople(ctx, q, k.space, k.page, m.opt.Now())
		if err == nil && n > rule.PeoplePerPage {
			err = ErrPeopleLimit
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		err = ErrNotFound
	}
	if err != nil {
		return PageAdded{}, err
	}
	m.pages.dropPage(k)
	for _, p := range people {
		m.pages.dropUser(p.id)
	}
	return out, nil
}

// SetPagePerson changes what a person of a page may do; an administrator who is
// not a member only to less. ErrUserNotFound for one who is not on the page.
func (m *Manager) SetPagePerson(ctx context.Context, h *Handle, pageID, userID string, edit bool) (changed PageAddedPerson, did bool, err error) {
	k := pageKey{h.Info.ID, pageID}
	st, err := m.pageStanding(ctx, k)
	if err != nil {
		return changed, false, err
	}
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, st.TenantID)
	if err != nil {
		return changed, false, err
	}
	in, _, _, err := m.insider(ctx, userID, st)
	if err != nil {
		return changed, false, err
	}
	changed = PageAddedPerson{ID: userID, Outside: !in, WasEdit: !edit}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		did = false
		if err := store.LockSpace(ctx, q, k.space); err != nil {
			return err
		}
		named, was, err := store.GetPageShare(ctx, q, k.space, k.page, userID)
		switch {
		case err != nil:
			return err
		case !named:
			return ErrUserNotFound
		case was == edit:
			return nil
		case edit && h.Info.ViaAdmin:
			return ErrTakeover
		case edit && !rule.Edits(in):
			return ErrSharingRestricted
		}
		did = true
		return store.SetPageShareRole(ctx, q, k.space, k.page, userID, edit)
	})
	m.forgetPerson(k, userID)
	if errors.Is(err, store.ErrNotFound) {
		err = ErrUserNotFound // taken off meanwhile
	}
	return changed, did && err == nil, err
}

// DropPagePerson takes a person off a page; did is false when they were not on it.
func (m *Manager) DropPagePerson(ctx context.Context, h *Handle, pageID, userID string) (gone PageAddedPerson, did bool, err error) {
	k := pageKey{h.Info.ID, pageID}
	st, err := m.pageStanding(ctx, k)
	if err != nil {
		return gone, false, err
	}
	named, was, err := store.GetPageShare(ctx, m.opt.Store.Q(), k.space, k.page, userID)
	if err != nil || !named {
		return gone, false, err
	}
	in, _, _, err := m.insider(ctx, userID, st)
	if err != nil {
		return gone, false, err
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		return store.DropPageShare(ctx, q, k.space, k.page, userID)
	})
	m.forgetPerson(k, userID)
	if errors.Is(err, store.ErrNotFound) {
		return gone, false, nil
	}
	return PageAddedPerson{userID, !in, was}, err == nil, err
}

// SetPageInvite changes what an invitation will give; ErrNotFound when it is
// gone or has ended.
func (m *Manager) SetPageInvite(ctx context.Context, h *Handle, pageID, id string, edit bool) (did bool, err error) {
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, h.Info.TenantID)
	if err != nil {
		return false, err
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		did = false
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil { // an acceptance is before it or after it
			return err
		}
		i, err := store.GetPageInvite(ctx, q, h.Info.ID, pageID, id)
		switch {
		case err != nil:
			return err
		case i.Edit == edit:
			return nil
		case edit && h.Info.ViaAdmin:
			return ErrTakeover
		case edit && !rule.Edits(false):
			return ErrSharingRestricted
		}
		did = true
		return store.SetPageInviteRole(ctx, q, id, edit)
	})
	if errors.Is(err, store.ErrNotFound) {
		err = ErrNotFound
	}
	return did && err == nil, err
}

// DropPageInvite takes an invitation back; did is false when it was gone.
func (m *Manager) DropPageInvite(ctx context.Context, h *Handle, pageID, id string) (i store.ShareInvite, did bool, err error) {
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil { // an acceptance is before it or after it
			return err
		}
		var err error
		if i, err = store.GetPageInvite(ctx, q, h.Info.ID, pageID, id); err != nil {
			return err
		}
		return store.DropPageInvite(ctx, q, h.Info.ID, pageID, id)
	})
	m.pages.dropPage(pageKey{h.Info.ID, pageID})
	if errors.Is(err, store.ErrNotFound) {
		return i, false, nil
	}
	return i, err == nil, err
}

// ResendPageInvite counts another mail of an invitation, which the caller sends.
func (m *Manager) ResendPageInvite(ctx context.Context, h *Handle, pageID, id string) (store.ShareInvite, error) {
	if h.Info.ViaAdmin {
		return store.ShareInvite{}, ErrTakeover
	}
	q := m.opt.Store.Q()
	i, err := store.GetPageInvite(ctx, q, h.Info.ID, pageID, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && i.Expires <= m.opt.Now().UnixMilli() {
		return i, ErrNotFound
	}
	if err != nil {
		return i, err
	}
	ok, err := store.SendPageInvite(ctx, q, id, m.opt.Now())
	if err == nil && !ok {
		err = ErrResendLater
	}
	return i, err
}

// InviteToPage is the invitation that waits for the person at a page they cannot
// open; ErrNotFound for none, and for one that would open nothing now.
func (m *Manager) InviteToPage(ctx context.Context, userID, spaceID, pageID string) (store.ShareInvite, error) {
	i, _, err := m.inviteFor(ctx, userID, pageKey{spaceID, pageID})
	return i, err
}

func (m *Manager) inviteFor(ctx context.Context, userID string, k pageKey) (store.ShareInvite, settings.PageRule, error) {
	var none store.ShareInvite
	if m.single != nil {
		return none, settings.PageRule{}, ErrNotFound
	}
	st, err := m.pageStanding(ctx, k)
	if err == nil && !st.Invited {
		err = ErrNotFound
	}
	if err != nil {
		return none, settings.PageRule{}, err
	}
	_, rule, err := m.stepNow(ctx, k, st)
	if err != nil {
		return none, rule, err
	}
	in, off, _, err := m.insider(ctx, userID, st)
	if err != nil {
		return none, rule, err
	}
	if off || !rule.Opens(in) {
		return none, rule, ErrNotFound
	}
	i, err := store.InviteFor(ctx, m.opt.Store.Q(), k.space, k.page, userID, m.opt.Now())
	if errors.Is(err, store.ErrNotFound) {
		err = ErrNotFound
	}
	return i, rule, err
}

// AcceptPageInvite shares the page by name with a person who holds the invited
// address, and ends the invitation. ErrNotFound when it opens nothing: it is not
// theirs, the settings do not allow it any more, the page is gone, or it has as
// many people as it may.
func (m *Manager) AcceptPageInvite(ctx context.Context, userID, spaceID, pageID string) (store.ShareInvite, error) {
	k := pageKey{spaceID, pageID}
	i, rule, err := m.inviteFor(ctx, userID, k)
	if err != nil {
		return i, err
	}
	_, p, release, err := m.SharedPage(ctx, PageGrounds{}, spaceID, pageID)
	if err != nil {
		return i, err
	}
	release()
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, spaceID); err != nil {
			return err
		}
		if err := store.LockPeople(ctx, q, []string{userID}); err != nil { // a block of who invited is before it or after it
			return err
		}
		// Asked again in the transaction: it may have been taken back.
		now, err := store.InviteFor(ctx, q, spaceID, pageID, userID, m.opt.Now())
		if err != nil {
			return err
		}
		m.at("invite.read")
		i = now
		if err := store.TakeInvite(ctx, q, spaceID, pageID, userID, i.ID); err != nil {
			return err
		}
		if err := store.KeepPage(ctx, q, spaceID, pageID, p.Meta.Title(), m.opt.Now()); err != nil {
			return err
		}
		if err := store.PutPageShare(ctx, q, spaceID, pageID, userID, i.Edit, i.By, m.opt.Now()); err != nil {
			return err
		}
		n, err := store.CountPagePeople(ctx, q, spaceID, pageID, m.opt.Now())
		if err == nil && n > rule.PeoplePerPage {
			err = ErrNotFound
		}
		return err
	})
	m.forgetPerson(k, userID)
	if errors.Is(err, store.ErrNotFound) {
		err = ErrNotFound
	}
	return i, err
}

// DeclinePageInvite hides the invitation from the person.
func (m *Manager) DeclinePageInvite(ctx context.Context, userID, spaceID, pageID string) error {
	if m.single != nil {
		return ErrNotFound
	}
	return store.DeclineInvites(ctx, m.opt.Store.Q(), spaceID, pageID, userID)
}
