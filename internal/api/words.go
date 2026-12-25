package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The administrators' words of the word filter (Core's docs/api.md, "The administrators' words"): the setting
// moderation.words, read and changed here only, a few words at a time.

const (
	maxWords     = 1000 // in one list, and in one change
	wordsBody    = 256 << 10
	maxSkipped   = 20
	auditedWords = 20
)

type wordsResp struct {
	Refuse []string `json:"refuse"`
	Flag   []string `json:"flag"`
	// Allow is the site's only.
	Allow   *[]string `json:"allow,omitempty"`
	Limit   int       `json:"limit"`
	Builtin int       `json:"builtin"`
	// Site is how many of the site's words apply to an organisation too; it is not told which.
	Site    *siteWordsResp `json:"site,omitempty"`
	Changed *wordsChanged  `json:"changed,omitempty"`
}

type siteWordsResp struct {
	Refuse int `json:"refuse"`
	Flag   int `json:"flag"`
}

type wordsChanged struct {
	Added        int           `json:"added"`
	Present      int           `json:"present"`
	Moved        int           `json:"moved"`
	Removed      int           `json:"removed"`
	Skipped      []skippedWord `json:"skipped"`
	SkippedCount int           `json:"skippedCount"`
}

type skippedWord struct {
	Word   string `json:"word"`
	Reason string `json:"reason"`
}

type wordsReq struct {
	List   string   `json:"list"`
	Add    []string `json:"add"`
	Remove []string `json:"remove"`
}

// wordsOf is the answer for the site (tenant "") or an organisation, with its own words w.
func wordsOf(tenant string, w, site settings.Words) wordsResp {
	list := func(l []string) []string { return append([]string{}, l...) }
	out := wordsResp{Refuse: list(w.Refuse), Flag: list(w.Flag), Limit: maxWords, Builtin: moderation.BuiltinCount()}
	if tenant == "" {
		allow := list(w.Allow)
		out.Allow = &allow
	} else {
		out.Site = &siteWordsResp{len(site.Refuse), len(site.Flag)}
	}
	return out
}

// siteWords admits an administrator of the site, in the site's scope, to the site's words.
func (s *server) siteWords(c *call, k authz.Key) bool {
	if c.scope.narrowed || !c.siteWide(k) {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only an administrator of the site may do that.")
		return false
	}
	return true
}

func (s *server) adminGetWords(c *call) {
	if s.siteWords(c, authz.TenantSettingsRead) {
		s.answerWords(c, "")
	}
}

func (s *server) adminGetTenantWords(c *call) {
	if t, ok := s.visibleTenant(c); ok {
		s.answerWords(c, t.ID)
	}
}

func (s *server) answerWords(c *call, tenant string) {
	site, own, err := s.settings.WordsOf(c.r.Context(), tenant)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if tenant == "" {
		own = site
	}
	writeJSON(c.w, http.StatusOK, wordsOf(tenant, own, site))
}

func (s *server) adminPatchWords(c *call) {
	if s.siteWords(c, authz.TenantSettingsWrite) {
		s.patchWords(c, "")
	}
}

func (s *server) adminPatchTenantWords(c *call) {
	if t, ok := s.visibleTenant(c); ok {
		s.patchWords(c, t.ID)
	}
}

var (
	errWordsFull = errors.New("api: a list of words is full")
	errWordsSame = errors.New("api: the words are what they were")
)

func (s *server) patchWords(c *call, tenant string) {
	if tenant != "" {
		if err := settings.FollowsSite(tenant); err != nil {
			s.failSetting(c, err)
			return
		}
	}
	var req wordsReq
	if !s.readJSONMax(c.w, c.r, &req, false, wordsBody) {
		return
	}
	switch {
	case req.List != "refuse" && req.List != "flag" && req.List != "allow":
		writeError(c.w, http.StatusBadRequest, "invalid", "The list is refuse, flag or allow.")
		return
	case req.List == "allow" && tenant != "":
		writeError(c.w, http.StatusBadRequest, "invalid", "Only the site has a list of allowed words.")
		return
	case len(req.Add) > maxWords || len(req.Remove) > maxWords:
		writeError(c.w, http.StatusBadRequest, "invalid", "At most 1,000 words are added or removed at once.")
		return
	}
	ctx := c.r.Context()
	var now settings.Words
	var done wordsChanged
	var named []string
	err := s.settings.ChangeWords(ctx, tenant, c.user().ID, func(cur settings.Words) (settings.Words, error) {
		now, done, named = changeWords(cur, req)
		switch {
		case max(len(now.Refuse), len(now.Flag), len(now.Allow)) > maxWords && done.Added+done.Moved > 0:
			return now, errWordsFull
		case done.Added+done.Moved+done.Removed == 0:
			return now, errWordsSame
		}
		return now, nil
	})
	switch {
	case errors.Is(err, errWordsFull):
		writeJSON(c.w, http.StatusConflict, struct {
			errorBody
			Limit int `json:"limit"`
		}{errorBody{Error: "words_full", Message: "A list holds at most 1,000 words. Remove some first."}, maxWords})
		return
	case err != nil && !errors.Is(err, errWordsSame):
		s.failSetting(c, err)
		return
	case err == nil:
		at := "-"
		if tenant != "" {
			at = tenant
		}
		s.audit(c, auth.AuditEvent{Kind: "moderation_words_changed", Actor: c.user().ID, Tenant: at,
			Detail: map[string]any{"list": req.List, "added": done.Added + done.Moved, "removed": done.Removed, "words": named[:min(len(named), auditedWords)]}})
	}
	var site settings.Words
	if tenant != "" {
		if site, _, err = s.settings.WordsOf(ctx, store.DefaultTenantID); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	out := wordsOf(tenant, now, site)
	out.Changed = &done
	writeJSON(c.w, http.StatusOK, out)
}

// changeWords is the words after a change, what it did, and the words it did something to.
func changeWords(cur settings.Words, req wordsReq) (settings.Words, wordsChanged, []string) {
	type entry struct{ typed, list string }
	have := map[string]entry{}
	for _, l := range []struct {
		name  string
		words []string
	}{{"refuse", cur.Refuse}, {"flag", cur.Flag}, {"allow", cur.Allow}} {
		for _, w := range l.words {
			have[moderation.Normal(w)] = entry{w, l.name}
		}
	}
	done := wordsChanged{Skipped: []skippedWord{}}
	added, removed := []string{}, []string{}
	for _, w := range req.Remove {
		if k := moderation.Normal(w); have[k].list == req.List {
			removed = append(removed, have[k].typed)
			delete(have, k)
			done.Removed++
		}
	}
	for _, w := range req.Add {
		typed, k, reason := moderation.Entry(w)
		if reason != "" {
			if done.SkippedCount++; len(done.Skipped) < maxSkipped {
				done.Skipped = append(done.Skipped, skippedWord{cutRunes(strings.TrimSpace(w), moderation.MaxEntry), reason})
			}
			continue
		}
		switch e, ok := have[k]; {
		case ok && e.list == req.List:
			done.Present++
			continue
		case ok:
			done.Moved++
		default:
			done.Added++
		}
		have[k] = entry{typed, req.List}
		added = append(added, typed)
	}
	keys := make([]string, 0, len(have))
	for k := range have {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out settings.Words
	for _, k := range keys {
		switch e := have[k]; e.list {
		case "refuse":
			out.Refuse = append(out.Refuse, e.typed)
		case "flag":
			out.Flag = append(out.Flag, e.typed)
		case "allow":
			out.Allow = append(out.Allow, e.typed)
		}
	}
	return out, done, append(added, removed...)
}
