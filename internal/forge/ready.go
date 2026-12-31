package forge

import (
	"context"

	"petalbook.app/server/internal/connections"
)

// Ready says what stands in the way of people connecting repositories of their
// own (connections.Readier).
func (p *Provider) Ready(context.Context) (connections.Readiness, error) {
	switch {
	case !p.configured():
		return connections.Readiness{State: connections.ReadyAttention, Reason: connections.ReasonCheck}, nil
	case p.partialSync() == "no":
		return connections.Readiness{State: connections.ReadyAttention, Reason: connections.ReasonNoFilter}, nil
	}
	return connections.Readiness{State: connections.ReadyYes}, nil
}
