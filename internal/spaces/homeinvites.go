package spaces

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Invitations to a space of the personal home (Core's docs/api.md, "Blocking, and
// invitations to a space"). In an organisation a member with the right adds people
// at once; in the home, where nobody answers for the others, the person is asked.

// PersonKey is a whole username or address somebody typed; one of the two is set.
type PersonKey struct{ Username, Email string }

// Spend is asked, before anything is answered, for the keys of a request that name
// nobody the caller knows: found or not, and also a person who blocked the caller,
// so that neither the refusal nor what is left says which it was. A nil Spend asks
// nothing.
type Spend func(keys []PersonKey) error

func (f Spend) ask(keys ...PersonKey) error {
	if f == nil || len(keys) == 0 {
		return nil
	}
	return f(keys)
}

// InvitesFullError: the space has as many open invitations as it may.
type InvitesFullError struct{ Limit int }

func (*InvitesFullError) Error() string { return "the space has as many open invitations as it may" }

// invites says whether adding somebody else to the space invites them: a space of
// the personal home, and not through the administration.
func invites(h *Handle) bool {
	return !h.Info.ViaAdmin && !h.Info.Personal && h.Info.TenantID == store.DefaultTenantID
}

// free says whether a person found costs nothing: one the caller knows, and who did
// not block them. A member of the space is in its list.
func free(s store.Standing) bool { return s.Member || s.Known && !s.Theirs }

// byAddress is a standing found by an address: that it is the address of somebody who
// blocked the caller is not said, also when the caller blocked them.
func byAddress(s store.Standing) store.Standing {
	s.Mine = s.Mine && !s.Theirs
	return s
}

// standingAnswer is the one rule that makes an answer of how a person stands to who
// names them; nil: they can be invited. ErrUserNotFound is also the answer for a
// person who blocked the caller, and nothing of them may be told with it. Whom the
// caller blocked is ErrBlockedPerson whatever became of them (store.Standing.Gone) and
// whomever they blocked: it says what the caller's own list says.
func standingAnswer(s store.Standing, found bool) error {
	switch {
	case !found:
		return ErrUserNotFound
	case s.Member:
		return ErrIsMember
	case s.Invited:
		return ErrAlreadyInvited
	case s.Mine:
		return ErrBlockedPerson
	case s.Theirs:
		return ErrUserNotFound
	}
	return nil
}

// AddOrInvite adds the person with this username to the space, or invites them to
// one of the personal home: invited is set then, and mem nil. Oneself is added.
func (m *Manager) AddOrInvite(ctx context.Context, h *Handle, actor store.User, username, role string, spend Spend) (mem *store.Member, invited *store.PersonRef, err error) {
	name := asciiLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	if !invites(h) || name == actor.Username {
		mem, err = m.AddMember(ctx, h, actor.ID, username, role)
		return mem, nil, err
	}
	if err := m.needMembers(h); err != nil {
		return nil, nil, err
	}
	if err := checkRole(role); err != nil {
		return nil, nil, err
	}
	q := m.opt.Store.Q()
	// Before anybody is looked for, and again in the transaction: a role is refused alike whoever is named.
	if err := m.checkRoles(ctx, q, h, actor.ID, []string{role}, nil); err != nil {
		return nil, nil, err
	}
	p, found, err := store.StandingByUsername(ctx, q, h.Info.ID, actor.ID, name, false)
	if err != nil {
		return nil, nil, err
	}
	if !found || !free(p) {
		if err := spend.ask(PersonKey{Username: name}); err != nil {
			return nil, nil, err
		}
	}
	if err := standingAnswer(p, found); err != nil {
		return nil, nil, err
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := m.lockInvites(ctx, q, h, []string{p.ID}); err != nil {
			return err
		}
		if err := m.checkRoles(ctx, q, h, actor.ID, []string{role}, nil); err != nil {
			return err
		}
		n, err := store.CountSpaceInvites(ctx, q, h.Info.ID)
		if err != nil {
			return err
		}
		if n >= store.MaxSpaceInvites {
			return &InvitesFullError{store.MaxSpaceInvites}
		}
		ok, err := store.InviteToSpace(ctx, q, h.Info.ID, p.ID, role, actor.ID, m.opt.Now())
		if err != nil {
			return err
		}
		if ok && role == perm.Owner {
			return store.ViewerCannotOwn(ctx, q, h.Info.ID, p.ID)
		}
		if ok {
			return nil
		}
		return m.lateAnswer(ctx, q, h, actor.ID, p.ID)
	})
	if err != nil {
		return nil, nil, err
	}
	return nil, &p.PersonRef, nil
}

// lockInvites is what an invitation holds: the space, then the people, so that a
// block one of them makes is before it or after it.
func (m *Manager) lockInvites(ctx context.Context, q store.Q, h *Handle, ids []string) error {
	if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
		return err
	}
	m.at("space.invite.locked")
	if err := store.LockPeopleShared(ctx, q, ids); err != nil {
		return err
	}
	// After the people, as a block takes its person and then their invitations.
	return store.DropLapsedInvites(ctx, q, h.Info.ID)
}

// lateAnswer says why an invitation was not written: what changed since the person
// was looked up.
func (m *Manager) lateAnswer(ctx context.Context, q store.Q, h *Handle, actorID, userID string) error {
	l, err := store.Standings(ctx, q, h.Info.ID, actorID, []string{userID})
	if err != nil {
		return err
	}
	p, found := l[userID]
	if err := standingAnswer(p, found); err != nil {
		return err
	}
	return ErrUserNotFound // the space is not of the home any more
}

// inviteBatch is AddMembersBatch for a space of the personal home: each row is
// answered by standingAnswer, as a single invitation is. A person who blocked the
// caller is "not_found" before duplicates are looked for and before anything of them
// is filled in. Its cost is two statements for 200 rows and one for each invitation.
func (m *Manager) inviteBatch(ctx context.Context, h *Handle, actorID string, rows []BatchRow, keys []string, dry bool, spend Spend) ([]BatchResult, error) {
	q := m.opt.Store.Q()
	res, asked, err := lookUp(ctx, q, store.DefaultTenantID, keys)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range res {
		if r.Hit != nil {
			ids = append(ids, r.Hit.ID)
		} else if r.named != "" { // for a block of the caller's
			ids = append(ids, r.named)
		}
	}
	people, err := store.Standings(ctx, q, h.Info.ID, actorID, ids)
	if err != nil {
		return nil, err
	}
	var strangers []PersonKey
	counted := map[PersonKey]bool{}
	out := make([]BatchResult, len(rows))
	first := map[string]int{}   // the row of a person
	repeats := map[int]string{} // a row that names one of an earlier row
	var todo []int
	own := -1
	for i, r := range rows {
		out[i] = BatchResult{Row: i + 1, Key: strings.TrimSpace(r.Key), Role: r.Role, Status: hideOutside(res[i].Status)}
		if res[i].Status == BatchInvalid {
			continue
		}
		var p store.Standing
		found := false
		if hit := res[i].Hit; hit != nil {
			p, found = people[hit.ID]
		} else if id := res[i].named; id != "" {
			p, found = people[id]
			found = found && p.Gone
		}
		if asked[i].Email != "" {
			p = byAddress(p)
		}
		if (!found || !free(p)) && !counted[asked[i]] {
			counted[asked[i]] = true
			strangers = append(strangers, asked[i])
		}
		answer := standingAnswer(p, found)
		if errors.Is(answer, ErrUserNotFound) {
			out[i].Status = BatchNotFound
			continue
		}
		if _, on := first[p.ID]; on {
			out[i].Status, repeats[i] = BatchDuplicate, p.ID
			continue
		}
		first[p.ID] = i
		out[i].UserID, out[i].Username, out[i].Name = p.ID, p.Username, p.Name
		switch {
		case checkRole(r.Role) != nil:
			out[i].Status = BatchInvalid
		case answer != nil:
			out[i].Status = batchStatus(answer)
		case p.ID == actorID:
			own = i
		default:
			todo = append(todo, i)
		}
	}
	if err := spend.ask(strangers...); err != nil {
		return nil, err
	}
	if own >= 0 {
		if out[own].Status, err = m.addOneself(ctx, h, actorID, out[own], dry); err != nil {
			return nil, err
		}
	}
	open := 0 // invitations a dry run would have made
	for chunk := range slices.Chunk(todo, batchChunk) {
		ids := make([]string, len(chunk))
		for j, i := range chunk {
			ids[j] = out[i].UserID
		}
		apply := func(q store.Q) error {
			if !dry {
				if err := m.lockInvites(ctx, q, h, ids); err != nil {
					return err
				}
			}
			n, err := store.CountSpaceInvites(ctx, q, h.Info.ID)
			if err != nil {
				return err
			}
			n += open
			verdict := map[string]string{}
			var late []int
			for _, i := range chunk {
				v, seen := verdict[out[i].Role]
				if !seen {
					if v, err = m.roleVerdict(ctx, q, h, actorID, out[i].Role); err != nil {
						return err
					}
					verdict[out[i].Role] = v
				}
				out[i].Detail = ""
				if v != "" {
					out[i].Status = v
					continue
				}
				if n >= store.MaxSpaceInvites {
					out[i].Status, out[i].Detail = BatchFailed, "The space has as many open invitations as it may."
					continue
				}
				if !dry {
					ok, err := store.InviteToSpace(ctx, q, h.Info.ID, out[i].UserID, out[i].Role, actorID, m.opt.Now())
					if err != nil {
						return err
					}
					if !ok {
						late = append(late, i)
						continue
					}
					if out[i].Role == perm.Owner {
						if err := store.ViewerCannotOwn(ctx, q, h.Info.ID, out[i].UserID); err != nil {
							return err // as for a batch that adds
						}
					}
				}
				n++
				out[i].Status = BatchInvited
			}
			if len(late) == 0 {
				return nil
			}
			now, err := store.Standings(ctx, q, h.Info.ID, actorID, ids)
			if err != nil {
				return err
			}
			for _, i := range late {
				p, found := now[out[i].UserID]
				if asked[i].Email != "" {
					p = byAddress(p)
				}
				answer := standingAnswer(p, found)
				if answer == nil {
					answer = ErrUserNotFound
				}
				out[i].Status = batchStatus(answer)
			}
			return nil
		}
		if dry {
			err = apply(q)
		} else {
			err = m.opt.Store.Tx(ctx, apply)
		}
		if err != nil {
			return nil, err
		}
		if dry {
			for _, i := range chunk {
				if out[i].Status == BatchInvited {
					open++
				}
			}
		}
	}
	for i, id := range repeats {
		if out[first[id]].Status == BatchNotFound { // a block made meanwhile
			out[i].Status = BatchNotFound
		}
	}
	for i := range out {
		if out[i].Status == BatchNotFound {
			out[i].UserID, out[i].Username, out[i].Name = "", "", ""
		}
	}
	return out, nil
}

func batchStatus(answer error) string {
	switch {
	case errors.Is(answer, ErrIsMember):
		return BatchAlready
	case errors.Is(answer, ErrAlreadyInvited):
		return BatchAlreadyInvited
	case errors.Is(answer, ErrBlockedPerson):
		return BatchBlocked
	}
	return BatchNotFound
}

// roleVerdict is what a row is told of a role that cannot be given, "" for one that can.
func (m *Manager) roleVerdict(ctx context.Context, q store.Q, h *Handle, actorID, role string) (string, error) {
	switch err := m.checkRoles(ctx, q, h, actorID, []string{role}, nil); {
	case err == nil:
		return "", nil
	case errors.Is(err, ErrInvalid):
		return BatchInvalid, nil
	case errors.Is(err, store.ErrOutranked), errors.Is(err, ErrTakeover):
		// (A role that manages the space, asked by an administrator outside it: that row is
		// refused, as a row naming the owner role is, and the others go on.)
		return BatchForbidden, nil
	default:
		return "", err
	}
}

// addOneself is the caller's own row, who reaches the space through a group: no
// invitation, they are added.
func (m *Manager) addOneself(ctx context.Context, h *Handle, actorID string, row BatchResult, dry bool) (string, error) {
	v, err := m.roleVerdict(ctx, m.opt.Store.Q(), h, actorID, row.Role)
	if err != nil || v != "" {
		return v, err
	}
	if !dry {
		if _, err := m.AddMember(ctx, h, actorID, row.Username, row.Role); errors.Is(err, ErrAlreadyMember) {
			return BatchAlready, nil
		} else if err != nil {
			return "", err
		}
	}
	return BatchOK, nil
}

// OpenInvites are the open invitations of a space of the personal home, for who
// manages its members; none for everybody else.
func (m *Manager) OpenInvites(ctx context.Context, h *Handle) ([]store.SpaceInvite, error) {
	if m.single != nil || h.Info.Personal || h.Info.TenantID != store.DefaultTenantID || !h.Info.Perms.Has(perm.Members) {
		return nil, nil
	}
	return store.ListInvitesOfSpace(ctx, m.opt.Store.Q(), h.Info.ID)
}

// AcceptSpaceInvite makes the invited person a member. made is false for one who is a
// member already. ErrNotFound for every invitation their list does not show.
func (m *Manager) AcceptSpaceInvite(ctx context.Context, userID, spaceID string) (i store.SpaceInvite, made bool, err error) {
	if m.single != nil {
		return i, false, ErrNotFound
	}
	var before, after store.Touched
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		made = false
		if err := store.LockSpace(ctx, q, spaceID); err != nil {
			return err
		}
		if err := store.LockPeople(ctx, q, []string{userID}); err != nil { // a block of who invited is before it or after it
			return err
		}
		if _, err := store.MemberRole(ctx, q, spaceID, userID); err == nil {
			_, err := store.DropSpaceInvite(ctx, q, spaceID, userID)
			return err
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var err error
		if i, err = store.SpaceInviteFor(ctx, q, spaceID, userID); err != nil {
			return err
		}
		if _, err := store.SpaceRolePerms(ctx, q, spaceID, i.Role); errors.Is(err, store.ErrInvalidRole) {
			i.Role = perm.Viewer // a space role deleted since
		} else if err != nil {
			return err
		}
		if before, err = store.SpaceCountedFor(ctx, q, spaceID); err != nil {
			return err
		}
		if err := store.AddMember(ctx, q, spaceID, userID, i.Role, m.opt.Now()); err != nil { // ends the invitation
			return err
		}
		made = true
		after, err = store.SpaceCountedFor(ctx, q, spaceID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		err = ErrNotFound
	}
	if err != nil || !made {
		return i, false, err
	}
	m.MembershipChanged(userID)
	m.usageMoved(ctx, before, after)
	return i, true, nil
}

// --- blocking ----------------------------------------------------------------------

var errBlockSelf = fmt.Errorf("%w: nobody blocks themselves", ErrInvalid)

// maxStillShared is how many spaces, and how many pages, a block names.
const maxStillShared = 200

// StillShared is a space of the personal home a person and somebody they blocked are
// both in, and what the person can do about it.
type StillShared struct {
	ID, Name            string
	CanLeave, CanRemove bool
}

// Blocked is what blocking somebody answers.
type Blocked struct {
	Block  store.Block
	Spaces []StillShared
	Pages  []store.SharedPageRef
}

// BlockPerson has a person block another. ErrInvalid for themselves,
// ErrUserNotFound for no account, *store.BlocksFullError.
func (m *Manager) BlockPerson(ctx context.Context, userID, other string) (Blocked, error) {
	var out Blocked
	if m.single != nil {
		return out, ErrNotFound
	}
	if userID == other {
		return out, errBlockSelf
	}
	st := m.opt.Store
	var err error
	if out.Block, err = store.BlockPerson(ctx, st.Q(), userID, other, m.opt.Now()); errors.Is(err, store.ErrNotFound) {
		return out, ErrUserNotFound
	} else if err != nil {
		return out, err
	}
	if out.Spaces, err = m.stillShared(ctx, userID, other); err != nil {
		return out, err
	}
	out.Pages, err = m.pagesStillRead(ctx, userID, other)
	return out, err
}

func (m *Manager) stillShared(ctx context.Context, userID, other string) ([]StillShared, error) {
	l, err := store.CommonSpaces(ctx, m.opt.Store.Q(), userID, other, maxStillShared)
	if err != nil || len(l) == 0 {
		return nil, err
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	sets, err := m.RoleSets(ctx, store.DefaultTenantID)
	if err != nil {
		return nil, err
	}
	out := make([]StillShared, len(l))
	for i, c := range l {
		mine, _, _, err := m.effective(ctx, u, c.ID)
		if err != nil {
			return nil, err
		}
		out[i] = StillShared{ID: c.ID, Name: c.Name,
			CanLeave: c.MyRole != perm.Owner || c.OwnedWithoutMe,
			CanRemove: !c.Disabled && mine.Has(perm.Members) && PermsOfRole(sets, c.TheirAs)&^mine == 0 &&
				(c.TheirAs != perm.Owner || c.OwnedWithoutThem)}
	}
	return out, nil
}

// pagesStillRead are the pages other shared with the person by name that this lets
// them read now, as PageAccess says it (Named).
func (m *Manager) pagesStillRead(ctx context.Context, userID, other string) ([]store.SharedPageRef, error) {
	l, err := store.PagesSharedBy(ctx, m.opt.Store.Q(), userID, other, maxStillShared)
	if err != nil {
		return nil, err
	}
	type place struct {
		tenant   string
		personal bool
	}
	opens := map[place]bool{} // one answer for each organisation, not for each page
	var out []store.SharedPageRef
	for _, p := range l {
		at := place{p.Tenant, p.Personal}
		if _, asked := opens[at]; !asked {
			if opens[at], err = m.namesOpen(ctx, userID, store.PageStanding{TenantID: p.Tenant, Personal: p.Personal}); err != nil {
				return nil, err
			}
		}
		if opens[at] {
			out = append(out, p)
		}
	}
	return out, nil
}

// namesOpen says whether being on a page by name lets the person read it, for the
// pages of an organisation.
func (m *Manager) namesOpen(ctx context.Context, userID string, st store.PageStanding) (bool, error) {
	if m.opt.Store.TenantDisabled(st.TenantID) {
		return false, nil
	}
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, st.TenantID)
	if err != nil {
		return false, err
	}
	in, off, _, err := m.insider(ctx, userID, st)
	return err == nil && !off && rule.Opens(in), err
}

// BlockByKey is BlockPerson for a whole username or address: a username finds any
// account that is not disabled, an address a person of the personal home.
// ErrUserNotFound also for one who blocked the person. Whom they blocked already is
// answered as that by username, whatever became of the account, and not by address.
func (m *Manager) BlockByKey(ctx context.Context, userID string, key PersonKey, spend Spend) (Blocked, error) {
	if m.single != nil {
		return Blocked{}, ErrNotFound
	}
	q := m.opt.Store.Q()
	var p store.Standing
	var found bool
	var err error
	if key.Email != "" {
		p, found, err = store.StandingByEmail(ctx, q, "", userID, key.Email)
		p = byAddress(p)
	} else {
		p, found, err = store.StandingByUsername(ctx, q, "", userID, key.Username, true)
	}
	if err != nil {
		return Blocked{}, err
	}
	if !found || !free(p) {
		if err := spend.ask(key); err != nil {
			return Blocked{}, err
		}
	}
	if !found || p.Theirs && !p.Mine {
		return Blocked{}, ErrUserNotFound
	}
	return m.BlockPerson(ctx, userID, p.ID)
}

// FindInHome is the search of the personal home for a whole username or address:
// the person, or nobody.
func (m *Manager) FindInHome(ctx context.Context, userID string, key PersonKey, spend Spend) ([]store.PersonRef, error) {
	q := m.opt.Store.Q()
	var p store.Standing
	var found bool
	var err error
	if key.Email != "" {
		p, found, err = store.StandingByEmail(ctx, q, "", userID, key.Email)
	} else {
		p, found, err = store.StandingByUsername(ctx, q, "", userID, key.Username, false)
	}
	if err != nil {
		return nil, err
	}
	if !found || !free(p) {
		if err := spend.ask(key); err != nil {
			return nil, err
		}
	}
	if !found || p.Theirs || p.Gone {
		return nil, nil
	}
	return []store.PersonRef{p.PersonRef}, nil
}
