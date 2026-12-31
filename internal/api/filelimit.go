package api

import (
	"context"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/quota"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The size of one file (files.maxBytes, docs/api.md "The size of one file").
// It is read from the settings cache, one map lookup, never per layer.

// fileLimitFor is the largest file a write by the person in the tenant may
// create or replace: their own limit where they have one, else the tenant's
// files.maxBytes. u is nil for nobody (a visitor): the tenant's.
func (s *server) fileLimitFor(ctx context.Context, tenant string, u *store.User) int64 {
	if s.single || s.settings == nil {
		return s.opt.MaxUpload
	}
	if u != nil && u.Quota != "" && s.quota != nil {
		if own := quota.ParseOwn(u.Quota); own.FileBytes != nil {
			if l, err := s.quota.Limits(ctx, tenant, own); err == nil && l.FileBytes != nil {
				return *l.FileBytes
			}
		}
	}
	if n := s.settings.FileLimit(ctx, tenant); n > 0 {
		return n
	}
	return s.opt.MaxUpload
}

// pageFileLimit is the largest file somebody who has one page of the tenant may
// write into it. For a person from outside it is the tenant's, whose space takes
// the file; a limit of their own counts only where it is lower, so that nobody
// brings a larger one along.
func (s *server) pageFileLimit(ctx context.Context, g spaces.PageGrounds, u *store.User) int64 {
	limit := s.fileLimitFor(ctx, g.Tenant, u)
	if g.Outside {
		limit = min(limit, s.fileLimitFor(ctx, g.Tenant, nil))
	}
	return limit
}

// bindDraftFileLimit gives the draft service the limit of a person, for the
// drafts its sweeper commits with no request to carry it: their own,
// or their personal home's.
func (s *server) bindDraftFileLimit() {
	if s.opt.Drafts == nil {
		return
	}
	s.opt.Drafts.SetFileLimit(func(ctx context.Context, userID string) int64 {
		// A draft belongs to the person, not to an organisation: the personal
		// home's limit applies (the user cache the sessions share is asked: no
		// query for a draft that is written again and again).
		if !s.single && s.auth != nil {
			if u, err := s.auth.CachedUser(ctx, userID); err == nil {
				return s.fileLimitFor(ctx, store.DefaultTenantID, u)
			}
		}
		return s.fileLimitFor(ctx, "", nil)
	})
}

// fileLimit is fileLimitFor the caller, in the tenant they act in.
func (s *server) fileLimit(c *call) int64 {
	var u *store.User
	if c.p != nil {
		u = &c.p.User
	}
	limit := s.fileLimitFor(c.r.Context(), c.tenant(), u)
	if c.sp != nil && (c.sp.Info.LinkOnly || c.sp.Info.LinkWrite) {
		limit = min(limit, s.fileLimitFor(c.r.Context(), c.sp.Info.TenantID, nil)) // as in pageFileLimit
	}
	return limit
}

// checkSize refuses a file of size bytes over the caller's limit, answering
// 413 file_too_large, and reports whether the file may go on.
func (s *server) checkSize(c *call, name string, size int64) bool {
	if limit := s.fileLimit(c); limit > 0 && size > limit {
		tooLarge(c.w, limit, size, name)
		return false
	}
	return true
}

// withFileLimit puts the caller's limit in the request's context, for the code
// that writes on the caller's behalf without being handed an author (drafts).
func (s *server) withFileLimit(c *call) {
	if c.p == nil {
		return
	}
	c.r = c.r.WithContext(space.ContextWithMaxFile(c.r.Context(), s.fileLimit(c)))
}
