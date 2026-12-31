// Package storagedue tells those concerned of the last days by which spaces have
// to be moved to repositories (docs/api.md, "Telling people"). Once an hour it
// reads the spaces that have a last day, and tells each owner, or each enabled
// administrator of an organization, of each stage once.
package storagedue

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Every is how often the server looks.
const Every = time.Hour

const (
	week, day = 7 * 24 * time.Hour, 24 * time.Hour
	// read is how many spaces are read at once, admins how many of an
	// organization's administrators are told.
	read, admins = 500, 200
)

// The stages of a last day, as storage_told keeps them.
const (
	start = 1 + iota
	weekLeft
	dayLeft
	overdue
)

var names = map[int]string{start: mail.StageStart, weekLeft: mail.StageWeek, dayLeft: mail.StageDay, overdue: mail.StageOverdue}

// urgency ranks the stages a message can have: the more pressing, the higher.
var urgency = map[string]int{mail.StageStart: 1, mail.StageExtended: 2, mail.StageWeek: 3, mail.StageDay: 4, mail.StageOverdue: 5}

const (
	notes  = "notes"
	assets = "assets"
)

// Teller tells of the last days.
type Teller struct {
	Store  *store.Store
	Spaces *spaces.Manager
	Auth   *auth.Service
	Log    *slog.Logger
	Now    func() time.Time
}

// recipient is a person, and the organization the spaces are of ("" for their own
// and those of the default organization).
type recipient struct{ user, tenant string }

// item is one last day to tell a person of.
type item struct {
	space, about string
	day          time.Time
	stage        int
	// quiet is what is recorded without a word: there is no start under new.
	quiet bool
}

// Run looks once an hour until ctx ends.
func (t *Teller) Run(ctx context.Context) {
	tick := time.NewTicker(Every)
	defer tick.Stop()
	for {
		if err := t.Tell(ctx); err != nil && ctx.Err() == nil {
			t.Log.Warn("could not tell of the last days for repositories", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// stageOf is the stage a last day is at. A stage that was past when the days
// began is left out: the days of a level shorter than it. A prolonged day has
// all of them.
func stageOf(now, last time.Time, days time.Duration, prolonged bool) int {
	switch {
	case now.After(last):
		return overdue
	case !now.Before(last.Add(-day)) && (prolonged || days > day):
		return dayLeft
	case !now.Before(last.Add(-week)) && (prolonged || days > week):
		return weekLeft
	}
	return start
}

// Tell tells everybody of the stages that have come.
func (t *Teller) Tell(ctx context.Context) error {
	if t.Spaces == nil || t.Auth == nil {
		return nil
	}
	var all []store.DueSpace
	for after := ""; ; {
		part, err := store.DueSpaces(ctx, t.Store.Q(), t.Spaces.RemotePolicy(), t.Spaces.AttachmentsPolicy(), after, read)
		if err != nil {
			return err
		}
		all = append(all, part...)
		if len(part) < read {
			break
		}
		after = part[len(part)-1].ID
	}
	byRecipient, err := t.gather(ctx, all, t.Now())
	if err != nil {
		return err
	}
	return t.send(ctx, byRecipient, false)
}

// Extended tells those concerned that the last days of the spaces were moved.
func (t *Teller) Extended(ctx context.Context, moved []store.DueSpace) error {
	if t.Spaces == nil || t.Auth == nil {
		return nil
	}
	byRecipient, err := t.gather(ctx, moved, t.Now())
	if err != nil {
		return err
	}
	return t.send(ctx, byRecipient, true)
}

func (t *Teller) gather(ctx context.Context, due []store.DueSpace, now time.Time) (map[recipient][]item, error) {
	out := map[recipient][]item{}
	n, a := t.Spaces.RemotePolicy(), t.Spaces.AttachmentsPolicy()
	orgs := map[string][]string{}
	disabled := map[string]bool{}
	for _, d := range due {
		// Nobody is told of the spaces of a disabled organization. Nothing is
		// recorded either: enabled again, the stage that holds then is told.
		off, known := disabled[d.TenantID]
		if !known {
			tn, err := store.GetTenant(ctx, t.Store.Q(), d.TenantID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			off = err != nil || tn.Disabled
			disabled[d.TenantID] = off
		}
		if off {
			continue
		}
		var items []item
		for _, x := range []struct {
			about string
			last  time.Time
			p     store.RemotePolicy
		}{{notes, d.Notes, n}, {assets, d.Assets, a}} {
			// Under new a space counts once it has a page.
			if x.last.IsZero() || !x.p.All && d.Pages == 0 {
				continue
			}
			stage := stageOf(now, x.last, x.p.Grace, x.last.Equal(d.Until))
			items = append(items, item{space: d.ID, about: x.about, day: x.last, stage: stage, quiet: !x.p.All && stage == start})
		}
		if len(items) == 0 {
			continue
		}
		var users []string
		var tenant string
		var err error
		if d.People() {
			if users, err = store.ActiveOwners(ctx, t.Store.Q(), d.ID); err != nil {
				return nil, err
			}
		} else {
			tenant = d.TenantID
			var known bool
			if users, known = orgs[tenant]; !known {
				if users, err = store.EnabledTenantAdminIDs(ctx, t.Store.Q(), store.InTenant(tenant), "", admins); err != nil {
					return nil, err
				}
				orgs[tenant] = users
			}
		}
		for _, u := range users {
			r := recipient{u, tenant}
			out[r] = append(out[r], items...)
		}
	}
	return out, nil
}

// message is one notification: a stage of the days of one recipient, and all
// that is recorded as told with it.
type message struct {
	stage    string
	rows     []store.Told
	spaces   map[string]bool
	about    map[string]bool
	notesAt  time.Time
	assetsAt time.Time
}

// send tells each recipient what they were not told, in one message: that of the
// most urgent stage reached, about what is at that stage. The others count as
// told.
func (t *Teller) send(ctx context.Context, byRecipient map[recipient][]item, extended bool) error {
	var ids []string
	for r := range byRecipient {
		ids = append(ids, r.user)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	people, err := store.TodoPeople(ctx, t.Store.Q(), ids)
	if err != nil {
		return err
	}
	told, err := store.ToldOf(ctx, t.Store.Q(), ids)
	if err != nil {
		return err
	}
	type key struct{ user, space, about string }
	before := map[key]store.Told{}
	for _, x := range told {
		before[key{x.UserID, x.SpaceID, x.About}] = x
	}
	recipients := slices.SortedFunc(maps.Keys(byRecipient), func(a, b recipient) int {
		if c := strings.Compare(a.user, b.user); c != 0 {
			return c
		}
		return strings.Compare(a.tenant, b.tenant)
	})
	for _, r := range recipients {
		person, ok := people[r.user]
		if !ok || person.Disabled || person.Deleted {
			continue
		}
		// The nearest days of all their spaces, which each message names.
		nearest := map[string]time.Time{}
		for _, it := range byRecipient[r] {
			if at, ok := nearest[it.about]; !ok || it.day.Before(at) {
				nearest[it.about] = it.day
			}
		}
		var m *message
		var rows, quiet []store.Told
		for _, it := range byRecipient[r] {
			was, known := before[key{r.user, it.space, it.about}]
			// Each stage once for a last day; a later day starts them again, and
			// an earlier one does not.
			later := !known || it.day.After(was.Day)
			if !extended && !later && it.stage <= was.Stage {
				continue
			}
			row := store.Told{UserID: r.user, SpaceID: it.space, About: it.about, Day: it.day, Stage: it.stage}
			if !later {
				row.Day, row.Stage = was.Day, max(was.Stage, it.stage)
			}
			name := names[it.stage]
			if extended {
				name = mail.StageExtended
			} else if it.quiet {
				quiet = append(quiet, row)
				continue
			}
			rows = append(rows, row)
			if m == nil || urgency[name] > urgency[m.stage] {
				m = &message{stage: name, spaces: map[string]bool{}, about: map[string]bool{}, notesAt: nearest[notes], assetsAt: nearest[assets]}
			}
			if name == m.stage {
				m.spaces[it.space], m.about[it.about] = true, true
			}
		}
		if err := t.record(ctx, quiet); err != nil {
			return err
		}
		if m != nil {
			m.rows = rows
			if err := t.deliver(ctx, r, person, m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *Teller) record(ctx context.Context, rows []store.Told) error {
	if len(rows) == 0 {
		return nil
	}
	return t.Store.Tx(ctx, func(q store.Q) error {
		for _, row := range rows {
			if err := store.PutTold(ctx, q, row); err != nil {
				return err
			}
		}
		return nil
	})
}

// deliver writes the notification, its email and what was told in one transaction.
func (t *Teller) deliver(ctx context.Context, r recipient, person store.TodoPerson, m *message) error {
	var org string
	if r.tenant != "" {
		tn, err := store.GetTenant(ctx, t.Store.Q(), r.tenant)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		org = tn.Name
	}
	about := []string{}
	for _, a := range []string{notes, assets} {
		if m.about[a] {
			about = append(about, a)
		}
	}
	payload := map[string]any{"stage": m.stage, "spaces": len(m.spaces), "about": about}
	if !m.notesAt.IsZero() {
		payload["until"] = m.notesAt.UTC().Format(time.RFC3339)
	}
	if !m.assetsAt.IsZero() {
		payload["assetsUntil"] = m.assetsAt.UTC().Format(time.RFC3339)
	}
	if org != "" {
		payload["tenant"] = org
	}
	var prepared *auth.PreparedMail
	if person.Email != "" && person.Verified {
		lang := person.Lang
		if lang == "" {
			lang = t.Auth.DefaultLanguage(ctx, r.tenant)
		}
		path := "/spaces"
		if r.tenant != "" {
			path = "/admin/storage"
		}
		var err error
		prepared, err = t.Auth.PrepareMail(ctx, r.tenant, mail.KindStorageDue, lang, person.Email, mail.Vars{Org: org, Link: t.Auth.BaseFor(r.tenant) + path,
			Storage: &mail.StorageDueMail{Stage: m.stage, Spaces: len(m.spaces), Notes: m.notesAt, Assets: m.assetsAt}})
		if err != nil {
			// Mail that is off or over its allowance leaves the notification.
			if !errors.Is(err, mail.ErrNotEnabled) {
				t.Log.Warn("no email of a last day for repositories", "error", err)
			}
			prepared = nil
		}
	}
	now := t.Now()
	err := t.Store.Tx(ctx, func(q store.Q) error {
		for _, row := range m.rows {
			if err := store.PutTold(ctx, q, row); err != nil {
				return err
			}
		}
		if prepared != nil {
			if row := prepared.Row(); row != nil {
				if err := store.InsertMailOutbox(ctx, q, *row); err != nil {
					return err
				}
			}
		}
		if r.tenant != "" {
			return store.NotifyUserIn(ctx, q, r.tenant, r.user, store.NotifyStorageDue, r.tenant, payload, now)
		}
		return store.NotifyUser(ctx, q, r.user, store.NotifyStorageDue, "", payload, now)
	})
	if err != nil {
		if prepared != nil {
			prepared.Abandon()
		}
		return err
	}
	if prepared != nil {
		if err := prepared.Send(); err != nil {
			t.Log.Warn("could not queue the email of a last day for repositories", "error", err)
		}
	}
	return nil
}
