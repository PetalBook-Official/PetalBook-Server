// Package storagedue tells those concerned of the last days by which spaces have
// to be moved to repositories (docs/api.md, "Telling people"). Once an hour it
// reads the spaces that have a last day, and tells each owner, or each enabled
// administrator of an organization, of each stage once. What cannot be read or
// written for one space or one person is logged and left for the next hour.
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
	// read is how many spaces are read at once, people how many people, admins how
	// many of an organization's administrators are told.
	read, people, admins = 500, 200, 200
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
	// The spaces are read a page at a time; what is to be said is kept until all
	// were read, so that a person has one message for all of theirs.
	g := t.newGathering()
	for after := ""; ; {
		part, err := store.DueSpaces(ctx, t.Store.Q(), g.notes, g.assets, after, read)
		if err != nil {
			return err
		}
		t.gather(ctx, g, part)
		if len(part) < read {
			break
		}
		after = part[len(part)-1].ID
	}
	return t.send(ctx, g.out, false)
}

// Extended tells those concerned that the last days of the spaces were moved.
func (t *Teller) Extended(ctx context.Context, moved []store.DueSpace) error {
	if t.Spaces == nil || t.Auth == nil {
		return nil
	}
	g := t.newGathering()
	for part := range slices.Chunk(moved, read) {
		t.gather(ctx, g, part)
	}
	return t.send(ctx, g.out, true)
}

// gathering is what one run is to say, by recipient, and what it read once of
// the organizations.
type gathering struct {
	now           time.Time
	notes, assets store.RemotePolicy
	out           map[recipient][]item
	admins        map[string][]string
	disabled      map[string]bool
}

func (t *Teller) newGathering() *gathering {
	return &gathering{now: t.Now(), notes: t.Spaces.RemotePolicy(), assets: t.Spaces.AttachmentsPolicy(),
		out: map[recipient][]item{}, admins: map[string][]string{}, disabled: map[string]bool{}}
}

// gather adds the spaces of one page.
func (t *Teller) gather(ctx context.Context, g *gathering, due []store.DueSpace) {
	items := map[string][]item{}
	var personal []string
	var told []store.DueSpace
	for _, d := range due {
		// Nobody is told of the spaces of a disabled organization. Nothing is
		// recorded either: enabled again, the stage that holds then is told.
		off, known := g.disabled[d.TenantID]
		if !known {
			tn, err := store.GetTenant(ctx, t.Store.Q(), d.TenantID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				t.Log.Warn("could not read the organization of a space with a last day", "space", d.ID, "error", err)
				continue
			}
			off = err != nil || tn.Disabled
			g.disabled[d.TenantID] = off
		}
		if off {
			continue
		}
		for _, x := range []struct {
			about string
			last  time.Time
			p     store.RemotePolicy
		}{{notes, d.Notes, g.notes}, {assets, d.Assets, g.assets}} {
			// Under new a space counts once it has a page.
			if x.last.IsZero() || !x.p.All && d.Pages == 0 {
				continue
			}
			stage := stageOf(g.now, x.last, x.p.Grace, x.last.Equal(d.Until))
			items[d.ID] = append(items[d.ID], item{space: d.ID, about: x.about, day: x.last, stage: stage, quiet: !x.p.All && stage == start})
		}
		if len(items[d.ID]) == 0 {
			continue
		}
		told = append(told, d)
		if d.People() {
			personal = append(personal, d.ID)
		}
	}
	owners := t.owners(ctx, personal)
	for _, d := range told {
		users, tenant := owners[d.ID], ""
		if !d.People() {
			tenant = d.TenantID
			var known bool
			if users, known = g.admins[tenant]; !known {
				var err error
				if users, err = store.EnabledTenantAdminIDs(ctx, t.Store.Q(), store.InTenant(tenant), "", admins); err != nil {
					t.Log.Warn("could not read the administrators to tell of a last day", "space", d.ID, "error", err)
					continue
				}
				g.admins[tenant] = users
			}
		}
		for _, u := range users {
			r := recipient{u, tenant}
			g.out[r] = append(g.out[r], items[d.ID]...)
		}
	}
}

// owners reads the owners of the spaces at once; where that fails, one space at a
// time, so that only what cannot be read is left out.
func (t *Teller) owners(ctx context.Context, spaces []string) map[string][]string {
	out, err := store.ActiveOwnersOf(ctx, t.Store.Q(), spaces)
	if err == nil {
		return out
	}
	out = map[string][]string{}
	for _, id := range spaces {
		if out[id], err = store.ActiveOwners(ctx, t.Store.Q(), id); err != nil {
			t.Log.Warn("could not read the owners of a space with a last day", "space", id, "error", err)
		}
	}
	return out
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
	recipients := slices.SortedFunc(maps.Keys(byRecipient), func(a, b recipient) int {
		if c := strings.Compare(a.user, b.user); c != 0 {
			return c
		}
		return strings.Compare(a.tenant, b.tenant)
	})
	for part := range slices.Chunk(recipients, people) {
		if err := ctx.Err(); err != nil {
			return err
		}
		var ids []string
		for _, r := range part {
			ids = append(ids, r.user)
		}
		ids = slices.Compact(ids)
		known, err := t.readPeople(ctx, ids)
		if err != nil {
			// One of them at a time: only who cannot be read waits.
			for _, id := range ids {
				one, err := t.readPeople(ctx, []string{id})
				if err != nil {
					t.Log.Warn("could not read a person to tell of a last day", "user", id, "error", err)
					continue
				}
				known.add(one)
			}
		}
		for _, r := range part {
			if err := t.tellOne(ctx, r, byRecipient[r], known, extended); err != nil {
				t.Log.Warn("could not tell a person of a last day", "user", r.user, "error", err)
			}
		}
	}
	return nil
}

type key struct{ user, space, about string }

// readings are what is read of the people of a run before they are told.
type readings struct {
	people map[string]store.TodoPerson
	told   map[key]store.Told
}

func (r *readings) add(o readings) {
	maps.Copy(r.people, o.people)
	maps.Copy(r.told, o.told)
}

func (t *Teller) readPeople(ctx context.Context, ids []string) (readings, error) {
	out := readings{people: map[string]store.TodoPerson{}, told: map[key]store.Told{}}
	people, err := store.TodoPeople(ctx, t.Store.Q(), ids)
	if err != nil {
		return out, err
	}
	told, err := store.ToldOf(ctx, t.Store.Q(), ids)
	if err != nil {
		return out, err
	}
	out.people = people
	for _, x := range told {
		out.told[key{x.UserID, x.SpaceID, x.About}] = x
	}
	return out, nil
}

// tellOne sends one recipient their message, if there is something to say.
func (t *Teller) tellOne(ctx context.Context, r recipient, items []item, known readings, extended bool) error {
	person, ok := known.people[r.user]
	if !ok || person.Disabled || person.Deleted {
		return nil
	}
	// The nearest days of all their spaces, which each message names.
	nearest := map[string]time.Time{}
	for _, it := range items {
		if at, ok := nearest[it.about]; !ok || it.day.Before(at) {
			nearest[it.about] = it.day
		}
	}
	var m *message
	var rows, quiet []store.Told
	for _, it := range items {
		was, seen := known.told[key{r.user, it.space, it.about}]
		// Each stage once for a last day; a later day starts them again, and
		// an earlier one does not.
		later := !seen || it.day.After(was.Day)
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
	if m == nil {
		return nil
	}
	m.rows = rows
	return t.deliver(ctx, r, person, m)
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
