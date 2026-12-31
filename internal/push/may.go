package push

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"

	corepush "petalbook.app/core/client/push"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// How much one address may be told of a notice.
type say int

const (
	sayNothing say = iota
	// sayGroup is the sentence of the group alone: there is something to see by signing in.
	sayGroup
	sayAll
)

// Kinds that tell a person who administers something; who no longer does is not told.
var adminKinds = map[string]bool{store.NotifyJoinRequested: true, store.NotifyDomainLapsed: true, store.NotifyEmergencySignin: true,
	store.NotifyEmergencyUnready: true, store.NotifyEmergencyAction: true, store.NotifyReportReceived: true, store.NotifyFeedbackReceived: true}

// Kinds whose words are of a space the person has to read still. The others that name a
// space tell of the loss of it, or of what was done to it over their head.
var spaceRead = map[string]bool{store.NotifySync: true, store.NotifySpaceRefetched: true, store.NotifyAttachmentsAutoRemoved: true,
	store.NotifyPublishingFailed: true, store.NotifyPublishingWithheld: true, store.NotifyPublishingTakenDown: true}

// spaceOf is the space a notice is about, "" for none.
func spaceOf(n store.Notification, payload map[string]any) string {
	switch n.Kind {
	case store.NotifyInvite, store.NotifySync, store.NotifySpaceRefetched, store.NotifyAttachmentsAutoRemoved, store.NotifyPublishingFailed,
		store.NotifyPublishingWithheld, store.NotifyPublishingTakenDown, store.NotifySpaceTakenOver, store.NotifySpaceTransferred, store.NotifySpaceMovedTenant, store.NotifyTodo:
		return n.Ref
	case store.NotifyPageShared, store.NotifyMention:
		space, _, _ := strings.Cut(n.Ref, "/")
		return space
	case store.NotifyExportReady, store.NotifyExportFailed:
		space, _ := payload["space"].(string)
		return space
	}
	return ""
}

// about is a row and what the database says now of what it names: the same for all
// addresses of its person, so it is read once for them.
type about struct {
	row     store.PushRow
	payload map[string]any
	// todo is the to-do of a reminder, nil when it is gone.
	todo *store.Todo
	// space is the space the notice names, "" for none, and tenant where that is now.
	space, tenant string
	// blocked says that the person blocked who the notice is from.
	blocked bool
}

func payloadOf(n store.Notification) map[string]any {
	var out map[string]any
	_ = json.Unmarshal([]byte(n.Payload), &out)
	return out
}

func (s *Service) about(ctx context.Context, r store.PushRow) (a *about, err error) {
	q := s.cfg.Store.Q()
	a = &about{row: r, payload: payloadOf(r.Notification)}
	a.space = spaceOf(r.Notification, a.payload)
	if r.Kind == store.NotifyTodo {
		if a.todo, err = s.todo(ctx, r.UserID, a.payload); err != nil {
			return nil, err
		}
		if a.todo != nil {
			a.space = a.todo.SpaceID
		}
	}
	if a.space != "" {
		if a.tenant, err = store.SpaceTenantAny(ctx, q, a.space); err != nil {
			return nil, err
		}
	}
	if group, _ := corepush.GroupOf(r.Kind); group == corepush.Shares {
		if by, _ := a.payload["byId"].(string); by != "" {
			if a.blocked, err = store.Blocks(ctx, q, r.UserID, by); err != nil {
				return nil, err
			}
		}
	}
	return a, nil
}

// may decides, when a notice is about to leave, what the sign-in behind one address may be
// told of it. Nobody gets a notice about what they may no longer read, or from somebody
// they blocked. The organization of the row is asked, and that of the space it names, which
// may have moved since.
func (s *Service) may(ctx context.Context, p *auth.Principal, a *about) (say, error) {
	n := a.row.Notification
	if a.blocked {
		return sayNothing, nil
	}
	out := sayAll
	tenants := []string{cmp.Or(n.Tenant, store.DefaultTenantID)}
	if a.tenant != "" && a.tenant != tenants[0] {
		tenants = append(tenants, a.tenant)
	}
	for i, tenant := range tenants {
		// A sign-in for one organization gets that organization's notices alone.
		if only := auth.ScopedTo(p); only != "" && tenant != only {
			return sayNothing, nil
		}
		if tenant != store.DefaultTenantID {
			// Who is not of the space's organization may be its guest, which reading decides.
			if m, ok := p.Access.Members[tenant]; i == 0 && (!ok || m.State != authz.MemberActive) {
				return sayNothing, nil
			}
			switch gate := s.cfg.People.GateOf(ctx, p, tenant); gate.Code {
			case "":
			case auth.GateDisabled, auth.GateApp, auth.GateScoped:
				return sayNothing, nil
			default:
				// The organization asks for more before it shows anything.
				out = sayGroup
			}
		}
		// So does who has not agreed to the terms in force there.
		due, err := s.cfg.People.TermsDue(ctx, p.User.ID, tenant)
		if err != nil {
			return sayNothing, err
		}
		if due != nil {
			out = sayGroup
		}
	}
	admin := adminKinds[n.Kind] || (n.Kind == store.NotifyQuotaNear || n.Kind == store.NotifyQuotaOver) && a.payload["scope"] == "tenant" || a.payload["admin"] == true
	if admin && !administers(p, n.Tenant) {
		return sayNothing, nil
	}
	ok, err := s.mayRead(ctx, p, a)
	if err != nil || !ok {
		return sayNothing, err
	}
	return out, nil
}

// administers says whether the person still administers the organization, or anything
// for a notice of the personal home.
func administers(p *auth.Principal, tenant string) bool {
	if p.User.IsSiteAdmin() {
		return true
	}
	if tenant != "" && tenant != store.DefaultTenantID {
		return p.Access.Members[tenant].Administers() || p.Access.BeyondMember(tenant)
	}
	for t, m := range p.Access.Members {
		if m.Administers() || p.Access.BeyondMember(t) {
			return true
		}
	}
	return false
}

// mayRead says whether the person still reads what the notice is about.
func (s *Service) mayRead(ctx context.Context, p *auth.Principal, a *about) (bool, error) {
	n, payload, user := a.row.Notification, a.payload, p.User.ID
	reads := func(space string) (bool, error) {
		if space == "" {
			return false, nil
		}
		_, ok, err := s.cfg.Spaces.ReadableSpace(ctx, user, space)
		return ok, err
	}
	switch {
	case n.Kind == store.NotifyInvite:
		if ok, err := reads(n.Ref); ok || err != nil || payload["invited"] != true {
			return ok, err
		}
		_, err := store.SpaceInviteFor(ctx, s.cfg.Store.Q(), n.Ref, user, s.clock.Now())
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	case n.Kind == store.NotifyPageShared || n.Kind == store.NotifyMention:
		space, page, _ := strings.Cut(n.Ref, "/")
		if page == "" {
			return reads(space)
		}
		return s.cfg.Spaces.PageReadableBy(ctx, user, space, page)
	case n.Kind == store.NotifyTodo:
		t := a.todo
		if t == nil || !t.DoneAt.IsZero() || !t.LostAt.IsZero() {
			return false, nil
		}
		// One that repeats goes on to its next time when it is finished, and any may be moved to a
		// later one: nothing is said any more of the time before.
		if at := payloadTime(payload, "at"); !at.IsZero() && t.RemindAt.After(at) {
			return false, nil
		}
		if t.SpaceID == "" {
			return true, nil
		}
		// Their own to-do, also in a space they have by its link.
		_, ok, err := s.cfg.Spaces.ReadableSpace(spaces.WithLink(ctx), user, t.SpaceID)
		return ok, err
	case n.Kind == store.NotifyExportReady || n.Kind == store.NotifyExportFailed:
		if space, _ := payload["space"].(string); space != "" && payload["admin"] != true {
			return reads(space)
		}
	case spaceRead[n.Kind]:
		return reads(n.Ref)
	}
	return true, nil
}

func (s *Service) todo(ctx context.Context, user string, payload map[string]any) (*store.Todo, error) {
	id, _ := payload["todo"].(string)
	if id == "" {
		return nil, nil
	}
	t, err := store.GetTodo(ctx, s.cfg.Store.Q(), user, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// phoneReminds says whether the phone has seen this to-do as it is and this firing, so
// that it reminds of it by itself: the to-do was not changed since asOf, and the firing
// is before until.
func phoneReminds(t store.PushTarget, a *about) bool {
	if a.todo == nil || t.AsOf.IsZero() {
		return false
	}
	at := payloadTime(a.payload, "at")
	if at.IsZero() {
		at = a.row.Created
	}
	// Without an until the phone had room for all there is.
	return a.todo.Updated.Before(t.AsOf) && (t.Until.IsZero() || at.Before(t.Until))
}
