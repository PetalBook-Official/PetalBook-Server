package api

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/store"
)

// The reports the word filter makes of what it flags (Core's docs/api.md, "A report by the filter"): they are written
// and told as a person's are, and name nobody.

// reportFlagged reports a public page, or the public title and address of a space, with flagged words.
func (s *server) reportFlagged(ctx context.Context, f pubsite.Flag) error {
	t := &reported{siteOnly: !f.OwnOnly}
	t.SpaceID, t.OrgID, t.Title = f.SpaceID, orgOf(f.Tenant), moderation.Clean(f.Title)
	if f.Slug != "" {
		t.URL = "/p/" + url.PathEscape(f.Slug) + "/"
	}
	if f.PageID != "" {
		t.Kind, t.PageID, t.TargetKey = store.ReportPublicPage, f.PageID, store.ReportKey(store.ReportPublicPage, f.SpaceID, f.PageID)
		if t.URL != "" {
			t.URL += url.PathEscape(f.PageSlug)
		}
		t.format, t.rev, t.body = store.ReportMarkdown, f.Rev, moderation.Clean(f.Text)
		return s.fileFlagged(ctx, t, f.Words, f.Entries)
	}
	t.Kind, t.TargetKey = store.ReportPublisher, store.ReportKey(store.ReportPublisher, f.SpaceID)
	if t.Title == "" {
		t.Title = f.Slug
	}
	owners, err := s.ownerNames(ctx, f.SpaceID)
	if err != nil {
		return err
	}
	if err := t.facts(factsCopy{Name: t.Title, URL: t.URL, Owners: owners}, nil, ""); err != nil {
		return err
	}
	return s.fileFlagged(ctx, t, f.Words, f.Entries)
}

// fileFlagged writes the filter's entry about t, unless its entries with the same administrators that are in hand, or
// were closed without action, have every word.
func (s *server) fileFlagged(ctx context.Context, t *reported, words, entries []string) error {
	to, tenant, err := s.reportGoes(ctx, t, t.siteOnly)
	if err != nil {
		return err
	}
	_, _, err = s.fileReport(ctx, t, to, tenant, store.ReportSend{Text: strings.Join(words, "\n"), Category: store.ReportOther, Now: s.now().UTC(),
		Known: func(texts []string) bool {
			var have []string
			for _, text := range texts {
				for w := range strings.SplitSeq(text, "\n") {
					have = append(have, moderation.Normal(w))
				}
			}
			for _, e := range entries {
				if !slices.Contains(have, e) {
					return false
				}
			}
			return true
		}})
	return err
}
