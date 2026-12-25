package api

import (
	"context"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Names and the word filter (Core's docs/api.md, "Names"): the refusals of people's and organizations' names are
// auth's; here are those of shared spaces, and the reports of the names with flagged words.

// nameRefused answers, and returns true, when a person's new name for a shared space may not be given: by its form, or by
// the words of the space's organization.
func (s *server) nameRefused(c *call, tenant, name, was string) bool {
	if s.single {
		return false
	}
	name, err := spaces.ValidName(name)
	if err == nil {
		if moderation.Normal(name) == moderation.Normal(was) {
			return false
		}
		var rules *moderation.Rules
		if rules, err = moderation.FilterOf(s.opt.Store).RulesOf(c.r.Context(), tenant); err == nil {
			err = rules.Name(auth.FieldName, name)
		}
	}
	if err != nil {
		s.fail(c.w, err)
	}
	return err != nil
}

// flagSpaceName reports, in the background, a shared space of the tenant whose new name has flagged words.
func (s *server) flagSpaceName(tenant string, in spaces.Info, was string) {
	if s.single || in.Personal || moderation.Normal(in.Name) == moderation.Normal(was) {
		return
	}
	s.flagNames(tenant, func(ctx context.Context, own bool) (*reported, func(), error) {
		sp, release, err := s.spaces.AcquireQuiet(ctx, in.ID)
		if err != nil {
			return nil, nil, err
		}
		t := &reported{siteOnly: !own}
		t.SpaceID, t.SpaceName, t.OrgID = in.ID, in.Name, orgOf(tenant)
		return t, release, s.spaceFacts(ctx, t, sp)
	}, in.Name)
}

// flagPersonNames reports, in the background, a person whose new name or username has flagged words: to the site, as
// they are the same in every organization.
func (s *server) flagPersonNames(u store.User, name, username string) {
	var texts []string
	if moderation.Normal(u.Name) != moderation.Normal(name) {
		texts = append(texts, u.Name)
	}
	if u.Username != username {
		texts = append(texts, u.Username)
	}
	s.flagNames("", func(context.Context, bool) (*reported, func(), error) {
		t := &reported{siteOnly: true}
		return t, func() {}, s.personFacts(t, &u)
	}, texts...)
}

// flagNames files the filter's report of what of makes when the names have flagged words. The names are written already:
// what goes wrong is logged, and nothing waits for it.
func (s *server) flagNames(tenant string, of func(ctx context.Context, own bool) (*reported, func(), error), names ...string) {
	if len(names) == 0 {
		return
	}
	s.names.Add(1)
	if !s.goBg(func(ctx context.Context) {
		defer s.names.Done()
		if err := s.reportNames(ctx, tenant, of, names); err != nil && ctx.Err() == nil {
			s.log.Error("could not report a name", "error", err)
		}
	}) {
		s.names.Done()
	}
}

func (s *server) reportNames(ctx context.Context, tenant string, of func(ctx context.Context, own bool) (*reported, func(), error), names []string) error {
	rules, err := moderation.FilterOf(s.opt.Store).RulesOf(ctx, tenant)
	if err != nil {
		return err
	}
	var texts []moderation.Text
	for _, n := range names {
		texts = append(texts, moderation.Text{Field: auth.FieldName, Value: n})
	}
	found := rules.Check(texts...)
	if len(found.Flagged) == 0 {
		return nil
	}
	t, release, err := of(ctx, found.OwnOnly)
	if err != nil {
		return err
	}
	defer release()
	t.Title, t.body = moderation.Clean(t.Title), moderation.Clean(t.body)
	return s.fileFlagged(ctx, t, moderation.WordsOf(found.Flagged), moderation.EntriesOf(found.Flagged))
}
