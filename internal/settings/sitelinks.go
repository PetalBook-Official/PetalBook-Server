package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"

	"petalbook.app/server/internal/store"
)

// The site's links (Core's docs/api.md, "Links"): one list for the whole site, one row of site_records. It is not a
// layered setting, but it is cached with the site's settings and counted in settings_rev as they are.

const (
	linksRecord = "links"
	// MaxOwnLinks is how many links of their own the administrators may add.
	MaxOwnLinks   = 20
	maxLinkName   = 60
	maxLinkURL    = 500
	linkHelp      = "help"
	linkRules     = "rules"
	linkApps      = "apps"
	linkOwn       = "own"
	lookLabel     = "label"
	lookIcon      = "icon"
	placeMenu     = "menu"
	placeSidebar  = "sidebar"
	placeAbout    = "about"
	placeSignIn   = "signIn"
	placeShared   = "shared"
	mailtoAddress = "mailto:"
)

// linkPlaces is every place a link can be shown: how it may look there, and whether it is read by the person signed in
// (else by anybody, before signing in). A new place is a row here.
var linkPlaces = map[string]struct {
	looks    []string
	signedIn bool
}{
	placeMenu:    {[]string{lookLabel}, true},
	placeSidebar: {[]string{lookIcon}, true},
	placeAbout:   {[]string{lookLabel}, true},
	placeSignIn:  {[]string{lookLabel, lookIcon}, false},
	placeShared:  {[]string{lookLabel, lookIcon}, false},
}

// SitePlaces says where a link is shown: place to look. It is always written as an object.
type SitePlaces map[string]string

// LinkNames are a link's name in each language of the product. The Traditional
// Chinese one may be left out: its readers get the Simplified one then.
type LinkNames struct {
	ZhCN string `json:"zh-CN"`
	ZhTW string `json:"zh-TW,omitempty"`
	EnUS string `json:"en-US"`
}

// PublicLink is a link as the menus and pages read it.
type PublicLink struct {
	ID     string     `json:"id"`
	Kind   string     `json:"kind"`
	Names  LinkNames  `json:"names"`
	Icon   string     `json:"icon"`
	URL    string     `json:"url"`
	Places SitePlaces `json:"places"`
}

// SiteLink is a link as the administrators keep it.
type SiteLink struct {
	ID     string     `json:"id"`
	Kind   string     `json:"kind"`
	Names  LinkNames  `json:"names"`
	Icon   string     `json:"icon"`
	URL    string     `json:"url"`
	On     bool       `json:"on"`
	Places SitePlaces `json:"places"`
}

// Links is the whole list, in the order it is shown everywhere.
type Links struct {
	Rev   int64      `json:"rev"`
	Links []SiteLink `json:"links"`
}

// LinkError names the first thing wrong with a list that was to be written.
type LinkError struct{ Field string }

func (e *LinkError) Error() string { return e.Field + " is not valid." }

// ErrLinksChanged: the list was written since it was read.
var ErrLinksChanged = errors.New("settings: the links were changed")

var errLinksSame = errors.New("settings: the links are what they were")

func defaultLinks() Links {
	return Links{Rev: 1, Links: []SiteLink{
		{ID: linkHelp, Kind: linkHelp, On: true, Places: SitePlaces{placeMenu: lookLabel, placeSidebar: lookIcon, placeSignIn: lookIcon}},
		{ID: linkRules, Kind: linkRules, On: true, Places: SitePlaces{placeMenu: lookLabel, placeAbout: lookLabel}},
		appsLink(),
	}}
}

// appsLink is where the apps are downloaded, as it begins: without an address, so that nobody is shown it.
func appsLink() SiteLink {
	return SiteLink{ID: linkApps, Kind: linkApps, On: true, Places: SitePlaces{placeMenu: lookLabel, placeSignIn: lookIcon}}
}

// readLinks is the list as stored, and the stored text ("" for no row). Without a row, or with one that cannot be read
// (the next write replaces it), it is the built-in links. A list stored without the apps' link has it after the content
// rules.
func readLinks(ctx context.Context, q store.Q) (Links, string, error) {
	raw, ok, err := store.GetSiteRecord(ctx, q, linksRecord)
	if err != nil || !ok {
		return defaultLinks(), "", err
	}
	var doc Links
	if json.Unmarshal([]byte(raw), &doc) != nil || doc.Rev < 1 {
		return defaultLinks(), raw, nil
	}
	for i := range doc.Links {
		if doc.Links[i].Places == nil {
			doc.Links[i].Places = SitePlaces{}
		}
	}
	if !slices.ContainsFunc(doc.Links, func(l SiteLink) bool { return l.ID == linkApps }) {
		at := slices.IndexFunc(doc.Links, func(l SiteLink) bool { return l.ID == linkRules }) + 1
		doc.Links = slices.Insert(doc.Links, at, appsLink())
	}
	return doc, raw, nil
}

// Links is the list as it is now, read from the database (for its administrators).
func (s *Service) Links(ctx context.Context) (Links, error) {
	doc, _, err := readLinks(ctx, s.st.Q())
	return doc, err
}

// PublicLinks are the links of the menus of the app (signedIn) or of the pages before it, from the cache of the site's
// settings. Callers do not change them.
func (s *Service) PublicLinks(ctx context.Context, signedIn bool) ([]PublicLink, error) {
	p, err := s.snapshotOf(ctx, "")
	if err != nil {
		return nil, err
	}
	if signedIn {
		return p.appLinks, nil
	}
	return p.publicLinks, nil
}

// publicLinks is the list cut to what one reader has: the content rules, the help center while it has an address, the
// apps' link while it has an address and one of the reader's places, and the own links that are on and have one.
func publicLinks(doc Links, signedIn bool) []PublicLink {
	out := []PublicLink{}
	for _, l := range doc.Links {
		places := SitePlaces{}
		for place, look := range l.Places {
			if p, ok := linkPlaces[place]; ok && p.signedIn == signedIn {
				places[place] = look
			}
		}
		if l.Kind == linkHelp && l.URL == "" || l.Kind == linkApps && (l.URL == "" || len(places) == 0) ||
			l.Kind == linkOwn && (!l.On || len(places) == 0) {
			continue
		}
		out = append(out, PublicLink{l.ID, l.Kind, l.Names, l.Icon, l.URL, places})
	}
	return out
}

// ChangeLinks writes the whole list next in place of the one of revision rev: ErrLinksChanged when that is not the
// current one, a *LinkError for a list that is not one. It answers the list before and after; a list that is the same
// writes nothing and keeps its revision.
func (s *Service) ChangeLinks(ctx context.Context, rev int64, next []SiteLink) (was, now Links, err error) {
	var counted int64
	err = s.st.Tx(ctx, func(q store.Q) error {
		// The revision first: its row is held until the end, so that the next change reads what this one wrote.
		var err error
		if counted, err = store.BumpSettingsRev(ctx, q); err != nil {
			return err
		}
		var raw string
		if was, raw, err = readLinks(ctx, q); err != nil {
			return err
		}
		if rev != was.Rev {
			return ErrLinksChanged
		}
		checked, err := s.checkLinks(was.Links, next)
		if err != nil {
			return err
		}
		if reflect.DeepEqual(was.Links, checked) {
			return errLinksSame
		}
		now = Links{Rev: was.Rev + 1, Links: checked}
		b, err := json.Marshal(now)
		if err != nil {
			return err
		}
		var ok bool
		if raw == "" {
			ok, err = store.InsertSiteRecord(ctx, q, linksRecord, string(b), s.now())
		} else {
			ok, err = store.CompareAndSetSiteRecord(ctx, q, linksRecord, raw, string(b), s.now())
		}
		if err == nil && !ok {
			return ErrLinksChanged
		}
		return err
	})
	switch {
	case errors.Is(err, errLinksSame):
		return was, was, nil
	case err != nil:
		return was, Links{}, err
	}
	s.seenRev.CompareAndSwap(counted-1, counted) // our own count, as in write
	s.Invalidate()
	return was, now, nil
}

// checkLinks is next as it is to be stored, or what is first wrong with it. cur is the list it replaces.
func (s *Service) checkLinks(cur, next []SiteLink) ([]SiteLink, error) {
	whole := &LinkError{"links"}
	kinds := map[string]string{}
	for _, l := range cur {
		kinds[l.ID] = l.Kind
	}
	seen := map[string]bool{}
	own := 0
	for _, l := range next {
		if l.ID == "" {
			if l.Kind != linkOwn {
				return nil, whole
			}
		} else if kinds[l.ID] != l.Kind || seen[l.ID] {
			return nil, whole
		}
		seen[l.ID] = true
		if l.Kind == linkOwn {
			own++
		}
	}
	if !seen[linkHelp] || !seen[linkRules] || !seen[linkApps] || own > MaxOwnLinks {
		return nil, whole
	}
	out := slices.Clone(next)
	for i := range out {
		if field := checkLink(&out[i]); field != "" {
			return nil, &LinkError{fmt.Sprintf("links[%d].%s", i, field)}
		}
		if out[i].ID == "" {
			out[i].ID = page.NewID(s.now())
		}
	}
	return out, nil
}

// checkLink normalises one link, and names the field that is wrong ("" for none).
func checkLink(l *SiteLink) string {
	for _, n := range []struct {
		tag  string
		name *string
	}{{"zh-CN", &l.Names.ZhCN}, {"zh-TW", &l.Names.ZhTW}, {"en-US", &l.Names.EnUS}} {
		*n.name = strings.TrimSpace(*n.name)
		if utf8.RuneCountInString(*n.name) > maxLinkName || strings.ContainsFunc(*n.name, unicode.IsControl) {
			return "names." + n.tag
		}
	}
	if space.CheckIcon(l.Icon) != nil {
		return "icon"
	}
	// The content rules' address is a page, as /rules forwards to it, and so is the apps'. A built-in one may have none.
	if (l.URL != "" || l.Kind == linkOwn) && !linkAddress(l.URL, l.Kind == linkHelp || l.Kind == linkOwn) {
		return "url"
	}
	places := SitePlaces{}
	for place, look := range l.Places {
		p, ok := linkPlaces[place]
		if !ok || !slices.Contains(p.looks, look) {
			return "places"
		}
		places[place] = look
	}
	l.Places = places
	if l.Kind != linkOwn {
		l.On = true
		return ""
	}
	if l.Names == (LinkNames{}) {
		return "names"
	}
	if len(places) == 0 {
		return "places"
	}
	return ""
}

// linkAddress says whether u is an https page, or (with mail) mailto: and one bare e-mail address.
func linkAddress(u string, mail bool) bool {
	odd := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == '\\' || r == '\ufeff' }
	if utf8.RuneCountInString(u) > maxLinkURL || strings.ContainsFunc(u, odd) {
		return false
	}
	if a, ok := strings.CutPrefix(u, mailtoAddress); ok {
		// Nothing a mail program would read as more than the one address (a query, a list, an escape).
		if !mail || strings.Count(a, "@") != 1 || strings.ContainsAny(a, `:/?#&%<>"',;`) {
			return false
		}
		_, err := checkContact(a)
		return err == nil
	}
	if len(u) < len("https://") || !strings.EqualFold(u[:len("https://")], "https://") {
		return false
	}
	p, err := url.Parse(u)
	return err == nil && p.Hostname() != "" && p.User == nil
}
