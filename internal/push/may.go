package push

import (
	"context"
	"errors"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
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

// may decides, when a notice is about to leave, what the sign-in behind one address may be
// told of it. Nobody gets a notice about what they may no longer read.
func (s *Service) may(ctx context.Context, p *auth.Principal, n store.Notification, payload map[string]any) (say, error) {
	// A sign-in for one organization gets that organization's notices alone.
	if only := auth.ScopedTo(p); only != "" && n.Tenant != only {
		return sayNothing, nil
	}
	out := sayAll
	org := n.Tenant != "" && n.Tenant != store.DefaultTenantID
	if org {
		m, ok := p.Access.Members[n.Tenant]
		if !ok || m.State != authz.MemberActive {
			return sayNothing, nil
		}
		switch gate := s.cfg.People.GateOf(ctx, p, n.Tenant); {
		case gate.Code == "":
		case gate.Code == auth.GateDisabled || gate.Code == auth.GateApp || gate.Code == auth.GateScoped:
			return sayNothing, nil
		default:
			// The organization asks for more before it shows anything.
			out = sayGroup
		}
	}
	admin := adminKinds[n.Kind] || (n.Kind == store.NotifyQuotaNear || n.Kind == store.NotifyQuotaOver) && payload["scope"] == "tenant" || payload["admin"] == true
	if admin && !administers(p, n.Tenant) {
		return sayNothing, nil
	}
	ok, err := s.mayRead(ctx, p, n, payload)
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
func (s *Service) mayRead(ctx context.Context, p *auth.Principal, n store.Notification, payload map[string]any) (bool, error) {
	user := p.User.ID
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
		t, err := s.todo(ctx, user, payload)
		if t == nil || err != nil || !t.DoneAt.IsZero() || !t.LostAt.IsZero() {
			return false, err
		}
		if t.SpaceID == "" {
			return true, nil
		}
		return reads(t.SpaceID)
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
func (s *Service) phoneReminds(ctx context.Context, t store.PushTarget, r store.PushRow, payload map[string]any) (bool, error) {
	todo, err := s.todo(ctx, r.UserID, payload)
	if todo == nil || err != nil {
		return false, err
	}
	at := payloadTime(payload, "at")
	if at.IsZero() {
		at = r.Created
	}
	// Without an until the phone had room for all there is.
	return todo.Updated.Before(t.AsOf) && (t.Until.IsZero() || at.Before(t.Until)), nil
}
