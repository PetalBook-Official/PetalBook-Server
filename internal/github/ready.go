package github

import (
	"context"

	"petalbook.app/server/internal/connections"
)

// Ready says what stands in the way of people connecting repositories of their
// own, the most needed first (connections.Readier).
func (s *Service) Ready(ctx context.Context) (connections.Readiness, error) {
	st, err := s.state(ctx)
	if err != nil {
		return connections.Readiness{}, err
	}
	if st == nil {
		return connections.Readiness{State: connections.ReadyOff}, nil
	}
	r := connections.Readiness{State: connections.ReadyAttention}
	switch missing := missingPermissions(st.rec.Permissions); {
	case len(missing) > 0:
		r.Reason, r.Missing = connections.ReasonPermission, missing
	case !st.userAuth(s.opt.PublicURL):
		r.Reason = connections.ReasonCheck // nobody can sign in to connect
	case st.rec.AnyAccount != nil && !*st.rec.AnyAccount:
		r.Reason = connections.ReasonNotPublic
	case st.hook == "":
		r.Reason = connections.ReasonNoHook
	default:
		r.State = connections.ReadyYes
	}
	return r, nil
}
