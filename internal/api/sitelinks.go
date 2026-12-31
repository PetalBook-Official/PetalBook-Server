package api

import (
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
)

// The site's links (Core's docs/api.md, "Links"): read and written whole, by the site's administrators.

const linksBody = 64 << 10

type linksResp struct {
	Rev   int64               `json:"rev"`
	Max   int                 `json:"max"`
	Links []settings.SiteLink `json:"links"`
}

func linksOf(l settings.Links) linksResp { return linksResp{l.Rev, settings.MaxOwnLinks, l.Links} }

func (s *server) adminGetLinks(c *call) {
	if !s.siteWords(c, authz.SiteSettingsManage) {
		return
	}
	l, err := s.settings.Links(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, linksOf(l))
}

func (s *server) adminPutLinks(c *call) {
	if !s.siteWords(c, authz.SiteSettingsManage) {
		return
	}
	var req struct {
		Rev   int64               `json:"rev"`
		Links []settings.SiteLink `json:"links"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, linksBody) {
		return
	}
	was, now, err := s.settings.ChangeLinks(c.r.Context(), req.Rev, req.Links)
	var bad *settings.LinkError
	switch {
	case errors.Is(err, settings.ErrLinksChanged):
		writeJSON(c.w, http.StatusConflict, struct {
			errorBody
			Current linksResp `json:"current"`
		}{errorBody{Error: "conflict", Message: "The links were changed meanwhile. Read them again."}, linksOf(was)})
		return
	case errors.As(err, &bad):
		writeJSON(c.w, http.StatusBadRequest, struct {
			errorBody
			Field string `json:"field"`
		}{errorBody{Error: "invalid", Message: bad.Error()}, bad.Field})
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	if now.Rev != was.Rev {
		s.audit(c, auth.AuditEvent{Kind: "links_changed", Actor: c.user().ID, Tenant: "-", Detail: linkChanges(was.Links, now.Links)})
	}
	writeJSON(c.w, http.StatusOK, linksOf(now))
}

// linkChanges is what the audit log says of a change: names and hosts, never a whole address, which may carry a key.
func linkChanges(was, now []settings.SiteLink) map[string]any {
	said := func(l settings.SiteLink) map[string]any {
		host := ""
		if a, ok := strings.CutPrefix(l.URL, "mailto:"); ok {
			host = a[strings.LastIndex(a, "@")+1:]
		} else if u, err := url.Parse(l.URL); err == nil {
			host = u.Host
		}
		name := l.Names.EnUS
		if name == "" {
			name = l.Names.ZhCN
		}
		if name == "" {
			name = l.Kind
		}
		return map[string]any{"name": name, "host": host}
	}
	find := func(in []settings.SiteLink, id string) int {
		return slices.IndexFunc(in, func(l settings.SiteLink) bool { return l.ID == id })
	}
	// The ids both lists have, in the order of the first: a move is a difference between the two orders.
	common := func(a, b []settings.SiteLink) (ids []string) {
		for _, l := range a {
			if find(b, l.ID) >= 0 {
				ids = append(ids, l.ID)
			}
		}
		return ids
	}
	var added, removed, changed []map[string]any
	for _, l := range now {
		i := find(was, l.ID)
		if i < 0 {
			added = append(added, said(l))
			continue
		}
		old := was[i]
		var fields []string
		for _, f := range []struct {
			name string
			diff bool
		}{
			{"names", old.Names != l.Names}, {"icon", old.Icon != l.Icon}, {"url", old.URL != l.URL},
			{"on", old.On != l.On}, {"places", !maps.Equal(old.Places, l.Places)},
		} {
			if f.diff {
				fields = append(fields, f.name)
			}
		}
		if len(fields) > 0 {
			m := said(l)
			m["fields"] = fields
			changed = append(changed, m)
		}
	}
	for _, l := range was {
		if find(now, l.ID) < 0 {
			removed = append(removed, said(l))
		}
	}
	out := map[string]any{}
	for k, v := range map[string][]map[string]any{"added": added, "removed": removed, "changed": changed} {
		if len(v) > 0 {
			out[k] = v
		}
	}
	if !slices.Equal(common(was, now), common(now, was)) {
		out["moved"] = true
	}
	return out
}
