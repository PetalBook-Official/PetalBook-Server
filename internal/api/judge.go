package api

import (
	"context"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
)

// judgeGrant asks the settings what a token or an authorization of a third-party app
// may do as it is presented (tokens.Service.Judge), and leaves p with no more
// than that. On /mcp (mcp) each space's own thirdParty.access counts too: a space that
// has it off is not named by the grant, one that has it read is only read. It
// is asked again once a body that was long on its way is here. An error is a
// refusal of the request. The credential as it is stored is not changed.
func (s *server) judgeGrant(ctx context.Context, p *auth.Principal, mcp bool) error {
	if s.single || p.Grant == nil || isApp(p) {
		return nil
	}
	g, err := s.tokens.Judge(ctx, p.Grant, mcp)
	if err != nil {
		return err
	}
	if mcp {
		var off, read []string
		for _, id := range g.Spaces {
			a, err := s.settings.SpaceAccess(ctx, g.Tenant, id)
			if err != nil {
				return err
			}
			switch a.Effective {
			case settings.MachineOff:
				off = append(off, id)
			case settings.MachineRead:
				read = append(read, id)
			}
		}
		if len(off) > 0 {
			g = g.Without(off)
		}
		if len(read) > 0 {
			g = g.ReadIn(read)
		}
	}
	p.Grant = g
	return nil
}
