package spaces

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Invitations to a space of the personal home (Core's docs/api.md, "Blocking, and
// invitations to a space"). In an organisation a member with the right adds people
// at once; in the home, where nobody answers for the others, the person is asked.

// Budget is what naming new people costs the caller (sharing.newPeoplePerHour in
// an hour, four times that in a day). A username costs when the caller does not
// know its person, found or not, and also a person who blocked the caller, so that
// neither the refusal nor what is left says which it was; an address that is
// invited always costs one. A nil Budget costs nothing.
type Budget interface {
	// Costs says whether naming this unknown username costs: it was not paid
	// for within the hour, and usernames cost here.
	Costs(name string) (bool, error)
	// Left is how many new people and addresses may still be named now.
	Left() (int, error)
	// Take pays for the usernames that cost and for that many addresses, all or
	// none (*RateLimitedError).
	Take(names []string, addresses int) error
}

func take(b Budget, names []string, addresses int) error {
	if b == nil || len(names) == 0 && addresses == 0 {
		return nil
	}
	return b.Take(names, addresses)
}

// InvitesFullError: the space has as many invitations as it may, and none that
// has ended to make room.
type InvitesFullError struct{ Limit int }

func (*InvitesFullError) Error() string { return "the space has as many invitations as it may" }

// ErrAddressCannotOwn: an address is not invited as owner, since a mistyped one
// must not get a space.
var ErrAddressCannotOwn = errors.New("an address is not invited as owner")

// Address is an email address somebody typed, as it is stored and its key.
type Address struct{ Email, Key string }

// invites says whether adding somebody else to the space invites them: a space of
// the personal home, and not through the administration.
func invites(h *Handle) bool {
	return !h.Info.ViaAdmin && !h.Info.Personal && h.Info.TenantID == store.DefaultTenantID
}

// free says whether a person found costs nothing: one the caller knows, and who did
// not block them. A member of the space is in its list.
func free(s store.Standing) bool { return s.Member || s.Known && !s.Theirs }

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
func (m *Manager) AddOrInvite(ctx context.Context, h *Handle, actor store.User, username, role string, budget Budget) (mem *store.Member, invited *store.PersonRef, err error) {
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
		if err := take(budget, []string{name}, 0); err != nil {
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
		if room, err := store.RoomForInvites(ctx, q, h.Info.ID, 1, m.opt.Now()); err != nil {
			return err
		} else if room == 0 {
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

// InviteAddress invites an address to a space of the personal home. Nothing here
// looks up who holds it, but whether the caller does: their own is added as their
// username is (mem), and tells them nothing new. What follows an invitation
// (invited) is for after the answer.
func (m *Manager) InviteAddress(ctx context.Context, h *Handle, actor store.User, a Address, role string, budget Budget) (mem *store.Member, invited *store.ShareInvite, err error) {
	if !invites(h) || m.single != nil {
		return nil, nil, fmt.Errorf("%w: only a space of the personal home invites an address", ErrInvalid)
	}
	if err := m.needMembers(h); err != nil {
		return nil, nil, err
	}
	if err := checkRole(role); err != nil {
		return nil, nil, err
	}
	if role == perm.Owner {
		return nil, nil, ErrAddressCannotOwn
	}
	q := m.opt.Store.Q()
	if err := m.checkRoles(ctx, q, h, actor.ID, []string{role}, nil); err != nil {
		return nil, nil, err
	}
	own, err := store.AddressHeld(ctx, q, actor.ID, []string{a.Key})
	if err != nil {
		return nil, nil, err
	}
	if own[a.Key] {
		mem, err = m.AddMember(ctx, h, actor.ID, actor.Username, role)
		return mem, nil, err
	}
	now := m.opt.Now()
	waiting, err := store.WaitingAddresses(ctx, q, h.Info.ID, []string{a.Key}, now)
	if err != nil {
		return nil, nil, err
	}
	if waiting[a.Key] {
		return nil, nil, ErrAlreadyInvited
	}
	n, _, err := store.SpaceInviteCounts(ctx, q, h.Info.ID, now)
	if err != nil {
		return nil, nil, err
	}
	if n >= store.MaxSpaceInvites {
		return nil, nil, &InvitesFullError{store.MaxSpaceInvites}
	}
	if err := take(budget, nil, 1); err != nil {
		return nil, nil, err
	}
	i := m.newAddressInvite(h, actor.ID, a, role)
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		made, full, err := m.writeAddressInvites(ctx, q, h, actor.ID, []store.ShareInvite{i})
		switch {
		case err != nil:
			return err
		case full > 0:
			return &InvitesFullError{store.MaxSpaceInvites}
		case !made[i.EmailKey]:
			return ErrAlreadyInvited
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return nil, &i, nil
}

func (m *Manager) newAddressInvite(h *Handle, actorID string, a Address, role string) store.ShareInvite {
	now := m.opt.Now()
	return store.ShareInvite{ID: page.NewID(now), SpaceID: h.Info.ID, Email: a.Email, EmailKey: a.Key, Edit: role == perm.Editor, By: actorID,
		Created: now.UnixMilli(), Expires: now.Add(store.InviteLifetime).UnixMilli()}
}

// writeAddressInvites writes at most 200 invitations of addresses in the
// transaction q. made are the keys written, and full how many at the end of l
// found no room.
func (m *Manager) writeAddressInvites(ctx context.Context, q store.Q, h *Handle, actorID string, l []store.ShareInvite) (made map[string]bool, full int, err error) {
	if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
		return nil, 0, err
	}
	m.at("space.invite.locked")
	if err := store.DropLapsedInvites(ctx, q, h.Info.ID); err != nil {
		return nil, 0, err
	}
	var roles []string
	for _, i := range l {
		role := perm.Viewer
		if i.Edit {
			role = perm.Editor
		}
		if !slices.Contains(roles, role) {
			roles = append(roles, role)
		}
	}
	if err := m.checkRoles(ctx, q, h, actorID, roles, nil); err != nil {
		return nil, 0, err
	}
	now := m.opt.Now()
	room, err := store.RoomForInvites(ctx, q, h.Info.ID, len(l), now)
	if err != nil {
		return nil, 0, err
	}
	made, err = store.InviteAddresses(ctx, q, l[:room], h.Info.ID, now)
	return made, len(l) - room, err
}

// lockInvites is what an invitation of a person holds: the space, then the people,
// so that a block one of them makes is before it or after it.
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

// inviteBatch is AddMembersBatch for a space of the personal home. A row with a
// username is answered by standingAnswer, as a single invitation is; a person who
// blocked the caller is "not_found" before duplicates are looked for and before
// anything of them is filled in. A row with an address is answered without looking
// up who holds it, but for the caller's own, which is as their username. The limits
// are counted row by row, in the order of the file. Its cost is a few statements
// for 200 rows and one for each invitation of a person.
func (m *Manager) inviteBatch(ctx context.Context, h *Handle, actorID string, rows []BatchRow, dry bool, budget Budget) ([]BatchResult, []store.ShareInvite, error) {
	q := m.opt.Store.Q()
	now := m.opt.Now()
	out := make([]BatchResult, len(rows))
	keys := make([]string, len(rows)) // what is looked up: the usernames
	address := make([]bool, len(rows))
	var typed []string // the addresses of the rows
	for i, r := range rows {
		k := strings.TrimSpace(r.Key)
		out[i] = BatchResult{Row: i + 1, Key: k, Role: r.Role, Status: BatchInvalid}
		if address[i] = strings.Contains(strings.TrimPrefix(k, "@"), "@"); !address[i] {
			keys[i] = k
		} else if r.Address.Key != "" {
			typed = append(typed, r.Address.Key)
		}
	}
	own, err := store.AddressHeld(ctx, q, actorID, typed)
	if err != nil {
		return nil, nil, err
	}
	var me *store.User // read when a row has an address of the caller's own
	for i, r := range rows {
		if !address[i] || !own[r.Address.Key] {
			continue
		}
		if me == nil {
			if me, err = store.GetUser(ctx, q, store.AllTenants(), actorID); err != nil {
				return nil, nil, err
			}
		}
		address[i], keys[i] = false, me.Username
	}
	res, asked, err := lookUp(ctx, q, store.DefaultTenantID, keys)
	if err != nil {
		return nil, nil, err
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
		return nil, nil, err
	}
	listed, err := store.WaitingAddresses(ctx, q, h.Info.ID, typed, now)
	if err != nil {
		return nil, nil, err
	}
	waiting, _, err := store.SpaceInviteCounts(ctx, q, h.Info.ID, now)
	if err != nil {
		return nil, nil, err
	}
	room, left := store.MaxSpaceInvites-waiting, len(rows)
	if budget != nil {
		if left, err = budget.Left(); err != nil {
			return nil, nil, err
		}
	}
	full := func(i int) {
		out[i].Status, out[i].Code, out[i].Detail = BatchFailed, "invites_full", "The space has as many invitations as it may."
	}
	limited := func(i int) {
		out[i].Status, out[i].Code, out[i].Detail = BatchFailed, "rate_limited", "The limit of new people for now is reached; import these rows again later."
	}
	verdicts := map[string]string{}
	verdict := func(role string) (string, error) {
		v, seen := verdicts[role]
		if !seen {
			var err error
			if v, err = m.roleVerdict(ctx, q, h, actorID, role); err != nil {
				return "", err
			}
			verdicts[role] = v
		}
		return v, nil
	}
	var pay []string // the usernames that cost
	counted := map[string]bool{}
	first := map[string]int{}      // the row of a person
	repeats := map[int]string{}    // a row that names one of an earlier row
	addressed := map[string]bool{} // the addresses of earlier rows
	var todo, mails []int
	mine := -1
	for i, r := range rows {
		if address[i] {
			a := r.Address
			if a.Key == "" {
				continue
			}
			again := addressed[a.Key]
			addressed[a.Key] = true
			v := ""
			if r.Role != perm.Owner {
				if v, err = verdict(r.Role); err != nil {
					return nil, nil, err
				}
			}
			switch {
			case v != "":
				out[i].Status = v
			case again:
				out[i].Status = BatchDuplicate
			case r.Role == perm.Owner:
				out[i].Status, out[i].Code, out[i].Detail = BatchForbidden, "address_cannot_own", "An address cannot be an owner; they can become one after they join."
			case listed[a.Key]:
				out[i].Status = BatchAlreadyInvited
			case room < 1:
				full(i)
			case left < 1:
				limited(i)
			default:
				room, left = room-1, left-1
				out[i].Status = BatchInvited
				mails = append(mails, i)
			}
			continue
		}
		out[i].Status = hideOutside(res[i].Status)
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
		if name := asked[i].Username; budget != nil && (!found || !free(p)) && !counted[name] {
			costs, err := budget.Costs(name)
			if err != nil {
				return nil, nil, err
			}
			if costs {
				if left < 1 {
					limited(i)
					continue
				}
				left, counted[name] = left-1, true
				pay = append(pay, name)
			}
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
			mine = i
		default:
			v, err := verdict(r.Role)
			switch {
			case err != nil:
				return nil, nil, err
			case v != "":
				out[i].Status = v
			case room < 1:
				full(i)
			default:
				room--
				out[i].Status = BatchInvited
				todo = append(todo, i)
			}
		}
	}
	// A dry run looks up the usernames as the batch does, and pays for them; it
	// spends nothing on addresses.
	addresses := len(mails)
	if dry {
		addresses = 0
	}
	if err := take(budget, pay, addresses); err != nil {
		return nil, nil, err
	}
	if mine >= 0 {
		if out[mine].Status, err = m.addOneself(ctx, h, actorID, out[mine], dry); err != nil {
			return nil, nil, err
		}
	}
	var invited []store.ShareInvite
	if !dry {
		for chunk := range slices.Chunk(todo, batchChunk) {
			if err := m.invitePeople(ctx, h, actorID, out, chunk); err != nil {
				return nil, nil, err
			}
		}
		for chunk := range slices.Chunk(mails, batchChunk) {
			l := make([]store.ShareInvite, len(chunk))
			for j, i := range chunk {
				l[j] = m.newAddressInvite(h, actorID, rows[i].Address, out[i].Role)
			}
			var made map[string]bool
			var over int
			err := m.opt.Store.Tx(ctx, func(q store.Q) (err error) {
				made, over, err = m.writeAddressInvites(ctx, q, h, actorID, l)
				return err
			})
			if err != nil {
				return nil, nil, err
			}
			for j, i := range chunk {
				switch {
				case j >= len(chunk)-over:
					full(i)
				case !made[l[j].EmailKey]:
					out[i].Status = BatchAlreadyInvited // by a request of the same moment
				default:
					invited = append(invited, l[j])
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
	return out, invited, nil
}

// invitePeople writes the invitations of the rows chunk of out, in one
// transaction.
func (m *Manager) invitePeople(ctx context.Context, h *Handle, actorID string, out []BatchResult, chunk []int) error {
	ids := make([]string, len(chunk))
	for j, i := range chunk {
		ids[j] = out[i].UserID
	}
	return m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := m.lockInvites(ctx, q, h, ids); err != nil {
			return err
		}
		room, err := store.RoomForInvites(ctx, q, h.Info.ID, len(chunk), m.opt.Now())
		if err != nil {
			return err
		}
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
			out[i].Status, out[i].Code, out[i].Detail = BatchInvited, "", ""
			if v != "" {
				out[i].Status = v
				continue
			}
			if room < 1 {
				out[i].Status, out[i].Code, out[i].Detail = BatchFailed, "invites_full", "The space has as many invitations as it may."
				continue
			}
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
			room--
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
			answer := standingAnswer(p, found)
			if answer == nil {
				answer = ErrUserNotFound
			}
			out[i].Status = batchStatus(answer)
		}
		return nil
	})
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

// OpenInvites are the invitations of a space of the personal home, of people and
// of addresses, for who manages its members; none for everybody else.
func (m *Manager) OpenInvites(ctx context.Context, h *Handle) ([]store.SpaceInvite, []store.ShareInvite, error) {
	if m.single != nil || h.Info.Personal || h.Info.TenantID != store.DefaultTenantID || !h.Info.Perms.Has(perm.Members) {
		return nil, nil, nil
	}
	people, err := store.ListInvitesOfSpace(ctx, m.opt.Store.Q(), h.Info.ID)
	if err != nil {
		return nil, nil, err
	}
	addresses, err := store.ListAddressInvites(ctx, m.opt.Store.Q(), h.Info.ID, m.opt.Now())
	return people, addresses, err
}

// WithdrawAddress takes back the invitation of an address; did is false when it
// was gone.
func (m *Manager) WithdrawAddress(ctx context.Context, h *Handle, actorID, id string) (i store.ShareInvite, did bool, err error) {
	if err := m.needMembers(h); err != nil {
		return i, false, err
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		did = false
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil { // an acceptance is before it or after it
			return err
		}
		var err error
		if i, err = store.GetPageInvite(ctx, q, h.Info.ID, "", id); errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		role := perm.Viewer
		if i.Edit {
			role = perm.Editor
		}
		if err := m.checkRoles(ctx, q, h, actorID, nil, []string{role}); err != nil {
			return err
		}
		did = true
		return store.DropPageInvite(ctx, q, h.Info.ID, "", id)
	})
	return i, did && err == nil, err
}

// ResendAddress counts another mail of the invitation of an address. ErrNotFound
// for one the space does not list, or that has ended.
func (m *Manager) ResendAddress(ctx context.Context, h *Handle, id string) (store.ShareInvite, error) {
	if err := m.needMembers(h); err != nil {
		return store.ShareInvite{}, err
	}
	q := m.opt.Store.Q()
	i, err := store.AddressInvite(ctx, q, h.Info.ID, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && i.Expires <= m.opt.Now().UnixMilli() {
		return i, ErrNotFound
	}
	if err != nil {
		return i, err
	}
	ok, err := store.SendPageInvite(ctx, q, id, m.opt.Now())
	if err != nil {
		return i, err
	}
	if !ok {
		return i, ErrResendLater
	}
	return store.AddressInvite(ctx, q, h.Info.ID, id)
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
			return store.SettleSpaceInvites(ctx, q, spaceID, userID, "")
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var err error
		if i, err = store.SpaceInviteFor(ctx, q, spaceID, userID, m.opt.Now()); err != nil {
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
		if err := store.AddMember(ctx, q, spaceID, userID, i.Role, m.opt.Now()); err != nil { // ends the invitations
			return err
		}
		if i.ID != "" { // the address one that was accepted goes, the others stay
			if err := store.SettleSpaceInvites(ctx, q, spaceID, userID, i.ID); err != nil {
				return err
			}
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

// BlockByName is BlockPerson for a whole username: it finds any account that is
// not disabled. ErrUserNotFound also for one who blocked the person. Whom they
// blocked already is answered as that, whatever became of the account.
func (m *Manager) BlockByName(ctx context.Context, userID, name string, budget Budget) (Blocked, error) {
	if m.single != nil {
		return Blocked{}, ErrNotFound
	}
	p, found, err := store.StandingByUsername(ctx, m.opt.Store.Q(), "", userID, name, true)
	if err != nil {
		return Blocked{}, err
	}
	if !found || !free(p) {
		if err := take(budget, []string{name}, 0); err != nil {
			return Blocked{}, err
		}
	}
	if !found || p.Theirs && !p.Mine {
		return Blocked{}, ErrUserNotFound
	}
	return m.BlockPerson(ctx, userID, p.ID)
}

// FindInHome is the search of the personal home for a whole username: the person,
// or nobody.
func (m *Manager) FindInHome(ctx context.Context, userID, name string, budget Budget) ([]store.PersonRef, error) {
	p, found, err := store.StandingByUsername(ctx, m.opt.Store.Q(), "", userID, name, false)
	if err != nil {
		return nil, err
	}
	if !found || !free(p) {
		if err := take(budget, []string{name}, 0); err != nil {
			return nil, err
		}
	}
	if !found || p.Theirs || p.Gone {
		return nil, nil
	}
	return []store.PersonRef{p.PersonRef}, nil
}
