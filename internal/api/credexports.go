package api

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"slices"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/spaces"
)

// An API token and an authorization of a third-party app reach a space only where their
// person may export it (exports.members): no copy of it leaves by them. The
// question is asked here alone, of every such credential as it is presented, and
// what follows sees a grant that does not name the space. The credential as it
// is stored is not changed.

// refuseUnexported refuses to make a credential that names a space of l (the
// person's) which they may not export, and says whether it did.
func (s *server) refuseUnexported(c *call, l []spaces.Info, ids []string) bool {
	for _, in := range l {
		if slices.Contains(ids, in.ID) && !s.canExport(c.r.Context(), in) {
			writeJSON(c.w, http.StatusForbidden, struct {
				errorBody
				Space string `json:"space"`
			}{errorBody{Error: "export_forbidden", Message: "You may not export the space " + clipID(in.ID) + ", so a token or an application cannot be given it."}, in.ID})
			return true
		}
	}
	return false
}

// askAgainAfterBody narrows again a token's write once its body is here: what
// it reaches was asked before it, and the body may have been long on its way. A JSON
// body is read here, up to the server's limit, and given on to the handler; a
// file is a stream and is judged as the request arrived, and a change of a device
// has been asked again already (changeArrives). It answers the refusal itself.
func (s *server) askAgainAfterBody(c *call, rt route) bool {
	r := c.r
	if s.single || c.p == nil || c.p.Grant == nil || isApp(c.p) || rt.access.body || !tokenChanges(r) || r.Body == nil || r.Body == http.NoBody {
		return true
	}
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, s.opt.MaxBody+1))
	// What was not read, and why, stays for the handler.
	rest := io.Reader(r.Body)
	if err != nil {
		rest = failedReader{err}
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), rest), r.Body}
	if err := s.narrowToExports(r.Context(), c.p); err != nil {
		s.fail(c.w, err)
		return false
	}
	// So is what the settings leave of it.
	if err := s.judgeGrant(r.Context(), c.p, false); err != nil {
		s.fail(c.w, err)
		return false
	}
	if !c.p.Grant.Write {
		writeError(c.w, http.StatusForbidden, "token_scope", "This token is read only.")
		return false
	}
	// A route that names no space in its address asks the grant in its handler.
	if c.sp != nil && !c.p.Grant.Names(c.sp.Info.ID) {
		writeError(c.w, http.StatusForbidden, "token_scope", "This token does not name this space.")
		return false
	}
	return true
}

type failedReader struct{ err error }

func (f failedReader) Read([]byte) (int, error) { return 0, f.err }

// narrowToExports leaves out of p's grant the spaces its person may not export.
// The answer comes from the settings and the memberships in memory. An error is
// a refusal of the request.
func (s *server) narrowToExports(ctx context.Context, p *auth.Principal) error {
	g := p.Grant
	if s.single || g == nil {
		return nil
	}
	// The grant is bound to one organisation and reaches no space of another.
	member, _, err := s.exportsOpen(ctx, g.Tenant, false)
	if err != nil {
		return err
	}
	if member {
		return nil
	}
	manager, _, err := s.exportsOpen(ctx, g.Tenant, true)
	if err != nil {
		return err
	}
	var out []string
	for _, id := range g.Spaces {
		if manager {
			in, ok, err := s.spaces.StandingIn(ctx, p.User.ID, id)
			if err != nil {
				return err
			}
			if ok && managesExports(in) {
				continue
			}
			if !ok {
				// A space the person does not have is answered as one they do not
				// have. One they are suspended from is judged by what they were there.
				shut, managed, err := s.spaces.ShutStanding(ctx, p.User.ID, id)
				if err != nil {
					return err
				}
				if !shut || managed {
					continue
				}
			}
		}
		out = append(out, id)
	}
	if len(out) > 0 {
		p.Grant = g.Without(out)
	}
	return nil
}
