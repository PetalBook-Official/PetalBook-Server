package spaces

import (
	"context"
	"errors"
	"slices"
	"strings"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// A whole space by its link (Core's docs/api.md, "A whole space by its link").
//
// Who has an account and opened the link has what the link gives, unless they
// belong to the space's organisation: its people have the general access without
// the link, and one who is suspended there has nothing. The link a person opened
// is kept with them (userCells.opened), and the link the space has now in the map
// of open spaces, so a new link, its end, a limit of the settings or a takedown
// acts at the next request and drops nobody's list.
//
// What the link gives is no part of what a person has in a space (effective): the
// callers that let such a person in say so with WithLink, and everything else goes
// on as if the space were not there for them.

type openLink struct {
	id   string // "" for none
	rev  string // its PassRev
	ends int64  // ms; 0 for never
	down bool   // an administrator took the space's publishing down
}

type linkKey struct{}

// WithLink says that what is asked under ctx counts what a space gives who opened
// its link.
func WithLink(ctx context.Context) context.Context {
	return context.WithValue(ctx, linkKey{}, true)
}

// linkedIn is linked under WithLink, and nothing otherwise.
func (m *Manager) linkedIn(ctx context.Context, u *userCells, spaceID string) (perm.Set, error) {
	if on, _ := ctx.Value(linkKey{}).(bool); !on {
		return 0, nil
	}
	return m.linked(ctx, u, spaceID)
}

// linked is what the link of a space gives a person who opened it, 0 for nothing.
// Warm it makes no query.
func (m *Manager) linked(ctx context.Context, u *userCells, spaceID string) (perm.Set, error) {
	i, ok := slices.BinarySearchFunc(u.opened, spaceID, func(o store.SpaceOpening, id string) int { return strings.Compare(o.SpaceID, id) })
	if !ok {
		return 0, nil
	}
	e, ok, err := m.openEntry(ctx, spaceID)
	if err != nil || !ok || e.link == nil || e.link.id != u.opened[i].LinkID || e.link.rev != u.opened[i].PassRev {
		return 0, err
	}
	if _, in := u.standing(e.tenant); in || slices.Contains(u.suspended, e.tenant) {
		return 0, nil
	}
	a, err := m.byLink(ctx, spaceID, e)
	return accessPerms(a), err
}

// byLink is what the link of a space gives now: nothing when it ended, while the
// space or its organisation is disabled, and where the settings leave it out.
func (m *Manager) byLink(ctx context.Context, spaceID string, e openSpace) (settings.Access, error) {
	if e.link == nil || e.link.id == "" || e.link.ends != 0 && m.opt.Now().UnixMilli() >= e.link.ends || m.opt.Store.TenantDisabled(e.tenant) {
		return settings.AccessNone, nil
	}
	if err := m.loadDisabled(ctx); err != nil {
		return settings.AccessNone, err
	}
	m.mu.Lock()
	off := m.disabled[spaceID]
	m.mu.Unlock()
	if off {
		return settings.AccessNone, nil
	}
	rule, err := m.sharingRule(ctx, e.tenant)
	if err != nil {
		return settings.AccessNone, err
	}
	return rule.ByLink(e.now(rule)), nil
}

// reaches says whether a space is there for the person: as a member, or open to
// them by its organisation or its link.
func (m *Manager) reaches(ctx context.Context, u *userCells, spaceID string) (member, open bool, err error) {
	_, member, open, err = m.effective(ctx, u, spaceID)
	if err != nil || member || open {
		return member, open, err
	}
	linked, err := m.linked(ctx, u, spaceID)
	return false, linked != 0, err
}

// openSpaceLink is OpenLink for the link of a whole space, whose key is right.
func (m *Manager) openSpaceLink(ctx context.Context, who Reader, l store.ShareLink, try LinkTry) (OpenedLink, error) {
	e, ok, err := m.openEntry(ctx, l.SpaceID)
	if err != nil {
		return OpenedLink{}, err
	}
	if !ok || e.link == nil || e.link.id != l.ID {
		return OpenedLink{}, ErrNotFound
	}
	a, err := m.byLink(ctx, l.SpaceID, e)
	if err != nil {
		return OpenedLink{}, err
	}
	if a == settings.AccessNone {
		return OpenedLink{}, ErrNotFound
	}
	userID, _ := who(e.tenant)
	if userID == "" {
		return OpenedLink{}, ErrSignInRequired
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return OpenedLink{}, err
	}
	if slices.Contains(u.suspended, e.tenant) {
		return OpenedLink{}, ErrNotFound
	}
	has, _, _, err := m.effective(ctx, u, l.SpaceID)
	if err != nil {
		return OpenedLink{}, err
	}
	gives := accessPerms(a)
	out := OpenedLink{SpaceID: l.SpaceID, LinkID: l.ID, Tenant: e.tenant, Edit: has.Has(perm.Write), Password: l.PassHash != ""}
	_, in := u.standing(e.tenant)
	more := !in && has|gives != has
	if more && out.Password && !openedAs(u, l) {
		// A blocked person is told nothing of the password.
		_, blocked, err := store.GetOpener(ctx, m.opt.Store.Q(), l.SpaceID, "", userID)
		switch {
		case err != nil:
			return OpenedLink{}, err
		case blocked && !has.Has(perm.Read):
			return OpenedLink{}, ErrNotFound
		case blocked:
			more = false
		case has.Has(perm.Read) && !try.Typed:
			more, out.More = false, true
		default:
			if err := try.password(ctx, l); err != nil {
				return OpenedLink{}, err
			}
		}
	}
	if more {
		noted := false
		err := m.opt.Store.Tx(ctx, func(q store.Q) error {
			var err error
			noted, err = store.NoteSpaceOpener(ctx, q, l.SpaceID, userID, l.ID, l.PassRev, m.opt.Now())
			return err
		})
		m.dropUser(userID)
		switch {
		case err != nil:
			return OpenedLink{}, err
		case !noted && !has.Has(perm.Read):
			return OpenedLink{}, ErrNotFound // blocked
		case noted:
			out.Edit = (has | gives).Has(perm.Write)
		}
	}
	m.linkUsed(ctx, l)
	return out, nil
}

// openedAs says whether the person opened the link as it is now.
func openedAs(u *userCells, l store.ShareLink) bool {
	return slices.Contains(u.opened, store.SpaceOpening{SpaceID: l.SpaceID, LinkID: l.ID, PassRev: l.PassRev})
}

// LeaveSpaceLink ends what the link of a space gave the person, and takes the
// space from their list when nothing else opens it to them. ErrNotFound when they
// had not opened it, and for one who is blocked.
func (m *Manager) LeaveSpaceLink(ctx context.Context, userID, spaceID string) error {
	if m.single != nil {
		return ErrNotFound
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return err
	}
	_, member, open, err := m.effective(ctx, u, spaceID)
	if err != nil {
		return err
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.DropOpener(ctx, q, spaceID, "", userID); err != nil || member || open {
			return err
		}
		return store.RemoveSpaceFromList(ctx, q, userID, spaceID)
	})
	m.dropUser(userID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	return err
}
