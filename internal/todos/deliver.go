package todos

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"petalbook.app/core/client/todos/repeat"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// What a due row comes to.
type action int

const (
	actFire action = iota // a notice, and perhaps an email
	actDrop               // an account that is disabled or gone: nothing is sent and the firing is spent
	actLost               // a person who cannot read the space: nothing is sent, nothing is stored, the row is marked
	actMail               // a pending email: sent, or dropped when it can no longer be sent
	actWait               // a pending email that must wait for the mail queue: the row stays due
)

type plan struct {
	row    store.Todo
	act    action
	late   bool
	space  spaces.Info
	title  string // the to-do's own, or the page's
	gone   bool
	person store.TodoPerson
	// readable: the person can read the space of the row's page.
	readable bool
	// newPageTitle is the page's title as read now, when it differs from the one stored.
	newPageTitle *string
	// group is the email this row is listed in (nil: none).
	group *emailGroup
	// deferMail: the notice is written with the claim and the email is left pending (the mail queue is busy).
	deferMail bool
}

// emailGroup is the reminders of one person for one organisation that go in one email.
type emailGroup struct {
	user, tenant string
	plans        []*plan
	prepared     Prepared
}

// tenantOf is the organisation a reminder is about: the space's, and the site's own tenant for a to-do with no page.
func (p *plan) tenantOf() string {
	if p.row.HasPage() && p.space.TenantID != "" {
		return p.space.TenantID
	}
	return store.DefaultTenantID
}

// at is the time the reminder is for: the to-do's, or a later one of its rule while the to-do is overdue. The rule says
// it, as a hold that ends puts back what is due (store.ReleaseHold).
func (p *plan) at() time.Time {
	due := dueOf(p.row, p.act == actMail)
	if due.After(p.row.RemindAt) {
		if at, ok := repeat.Parse(p.row.RRule).Next(Zone(p.row.TZ), due.Add(-time.Millisecond)); ok {
			return at
		}
	}
	return p.row.RemindAt
}

// nextOf is when a row that repeats fires after now: the next time of its rule, whether or not it is finished by then.
func nextOf(r store.Todo, now time.Time) time.Time {
	at, _ := repeat.Parse(r.RRule).After(Zone(r.TZ), r.RemindAt, now)
	return at.UTC()
}

// Zone is the zone of a to-do, UTC for one that is not known.
func Zone(tz string) *time.Location {
	if l, err := time.LoadLocation(tz); err == nil {
		return l
	}
	return time.UTC
}

// deliver handles one transaction's worth of due rows (at most BatchTx, ending at a person's boundary), either rows due
// for their firing or (mail) rows whose email is pending. The reads come first and write nothing: the people and their
// spaces, the page titles, what the settings say, the emails made ready. Then one transaction claims each row (a
// compare-and-set: of two claimers or a claim and an edit, one wins), and writes, for each one it won, the notice and
// the outbox row of its email; committed, the firing has happened exactly once in the database. The notice never waits:
// when the mail queue is busy the claim leaves only the email pending (mail_at). If another writer won some row of an
// email's group the transaction is rolled back (errPartial) and the rows are read again, so that an email lists the
// rows its claim won. The emails are queued after the commit, and the person's hourly count is spent then. It returns
// the ids of the rows whose email is left pending.
func (s *Scheduler) deliver(ctx context.Context, rows []store.Todo, now time.Time, mail bool) (wait []string, err error) {
	q := s.cfg.Store.Q()
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.UserID)
	}
	people, err := store.TodoPeople(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	plans := make([]*plan, 0, len(rows))
	pages := map[string][]string{} // the page ids of each space of the rows that will fire
	for _, r := range rows {
		// Late is by the wall clock: now has no monotonic reading, and neither has the time read from the database.
		p := &plan{row: r, late: now.Sub(dueOf(r, mail)) > LateAfter}
		if mail {
			p.act = actMail
		}
		person, ok := people[r.UserID]
		p.person = person
		switch {
		case !ok || person.Disabled || person.Deleted:
			p.act = actDrop
			if mail {
				p.act = actMail // dropped: claimed, nothing sent
			}
		case r.HasPage():
			in, readable, err := s.cfg.Spaces.ReadableSpace(spaces.WithLink(ctx), r.UserID, r.SpaceID)
			if err != nil {
				return nil, err
			}
			if !readable {
				p.act = actLost
				if mail {
					p.act = actMail
					p.row.Channels &^= store.TodoChannelEmail // nothing to send: claimed
				}
				break
			}
			p.space, p.readable = in, true
			if !mail || !p.dead() {
				pages[r.SpaceID] = append(pages[r.SpaceID], r.PageID)
			}
		}
		plans = append(plans, p)
	}
	// The titles: a space that is open is asked for the page ids (one query for each); a closed one is not opened.
	titles := map[string]map[string]string{}
	open := map[string]bool{}
	for space, ids := range pages {
		t, isOpen, err := s.cfg.Spaces.PageTitles(space, ids)
		if err != nil {
			s.log.Warn("could not read the titles of pages for the to-dos; the stored ones are used", "space", space, "error", err)
			continue
		}
		titles[space], open[space] = t, isOpen
	}
	critical := s.cfg.Critical != nil && s.cfg.Critical()
	allowed := map[string]bool{} // todos.email by tenant, read once for the rows
	var groups []*emailGroup
	byGroup := map[string]*emailGroup{}
	for _, p := range plans {
		if p.act != actFire && p.act != actMail {
			continue
		}
		r := p.row
		p.title = r.Title
		if r.HasPage() && p.readable {
			if open[r.SpaceID] {
				if t, found := titles[r.SpaceID][r.PageID]; found {
					if t != r.PageTitle {
						t := t
						p.newPageTitle = &t
					}
					if p.title == "" {
						p.title = t
					}
				} else {
					p.gone = true
				}
			}
			if p.title == "" {
				p.title = r.PageTitle
			}
		}
		if p.dead() || p.late || !r.Email() || s.cfg.Mail == nil || !p.person.Verified || p.person.Email == "" || p.person.Leaving {
			continue
		}
		if critical {
			if p.act == actMail {
				p.act = actWait
			}
			continue
		}
		tenant := p.tenantOf()
		ok, known := allowed[tenant]
		if !known {
			ok, err = s.emailAllowed(ctx, tenant)
			if err != nil {
				return nil, err
			}
			allowed[tenant] = ok
		}
		if !ok {
			continue
		}
		if s.cfg.Mail.Busy(ctx, tenant) {
			if p.act == actMail {
				p.act = actWait
			} else {
				p.deferMail = true
			}
			continue
		}
		key := r.UserID + "\x00" + tenant
		g := byGroup[key]
		if g == nil {
			g = &emailGroup{user: r.UserID, tenant: tenant}
			byGroup[key] = g
			groups = append(groups, g)
		}
		g.plans = append(g.plans, p)
		p.group = g
	}
	// The emails: one for each person and organisation, up to MailPerHour an hour for a person; a reminder that gets
	// none is in-app only. The hour's count is spent after the commit (below), so a claim that is lost spends nothing.
	planned := map[string]int{}
	for _, g := range groups {
		if !s.mailRoom(g.user, planned[g.user]) {
			dropGroup(g)
			continue
		}
		g.prepared = s.prepare(ctx, g)
		if g.prepared == nil {
			dropGroup(g)
			continue
		}
		planned[g.user]++
	}
	abandon := func() {
		for _, g := range groups {
			if g.prepared != nil {
				g.prepared.Abandon()
			}
		}
	}
	var sent []*emailGroup
	err = s.cfg.Store.Tx(ctx, func(q store.Q) error {
		sent = sent[:0]
		lostClaim := map[*plan]bool{}
		for _, p := range plans {
			if p.act == actWait {
				continue
			}
			r := p.row
			if p.act == actMail {
				ok, err := store.ClaimTodoMail(ctx, q, r.ID, r.MailAt)
				if err != nil {
					return err
				}
				lostClaim[p] = !ok
				continue
			}
			c := store.TodoClaim{Fired: p.act == actFire, Late: p.late, Lost: p.act == actLost}
			if r.RRule != "" {
				c.Next = nextOf(r, now)
			}
			if p.deferMail {
				c.MailAt = r.NextFire
			}
			ok, err := store.ClaimTodo(ctx, q, r.ID, r.NextFire, now, c)
			if err != nil {
				return err
			}
			if !ok {
				lostClaim[p] = true
				continue
			}
			if p.act != actFire {
				continue
			}
			if err := s.notify(ctx, q, p, now); err != nil {
				return err
			}
			if p.newPageTitle != nil {
				if err := store.SetTodoPageTitle(ctx, q, r.ID, *p.newPageTitle); err != nil {
					return err
				}
			}
			if !r.LostAt.IsZero() {
				if err := store.ClearTodoLost(ctx, q, r.UserID, []string{r.ID}); err != nil {
					return err
				}
			}
		}
		for _, g := range groups {
			if g.prepared == nil {
				continue
			}
			for _, p := range g.plans {
				if lostClaim[p] {
					return errPartial
				}
			}
			if row := g.prepared.Row(); row != nil {
				if err := store.InsertMailOutbox(ctx, q, *row); err != nil {
					return err
				}
			}
			sent = append(sent, g)
		}
		return nil
	})
	if err != nil {
		abandon()
		return nil, err
	}
	queued := map[*emailGroup]bool{}
	for _, g := range sent {
		queued[g] = true
		s.mails.Take(g.user, 1, MailPerHour)
		if err := g.prepared.Send(); err != nil {
			// The queue refused it: the outbox row is deleted (a restart would queue it again) and the email left
			// pending, to be tried again.
			s.log.Warn("could not queue a reminder email; it is tried again", "error", err)
			wait = append(wait, s.reopen(ctx, g, now)...)
		}
	}
	for _, g := range groups {
		if g.prepared != nil && !queued[g] {
			g.prepared.Abandon()
		}
	}
	for _, p := range plans {
		if p.act == actWait || p.deferMail {
			wait = append(wait, p.row.ID)
		}
	}
	return wait, nil
}

// dead says that a pending email has nothing left to be sent for: the row is done, or its email choice was taken back.
func (p *plan) dead() bool {
	return p.act == actMail && (!p.row.DoneAt.IsZero() || !p.row.Email())
}

// reopen takes back the outbox row of an email the queue refused and leaves its rows' emails pending from the time
// they were due. It returns the ids it left.
func (s *Scheduler) reopen(ctx context.Context, g *emailGroup, now time.Time) []string {
	var ids []string
	err := s.cfg.Store.Tx(ctx, func(q store.Q) error {
		if row := g.prepared.Row(); row != nil {
			if err := store.DeleteMailOutbox(ctx, q, row.ID); err != nil {
				return err
			}
		}
		for _, p := range g.plans {
			at := p.row.MailAt
			if p.act == actFire {
				at = p.row.NextFire
			}
			if err := store.ReopenTodoMail(ctx, q, []string{p.row.ID}, at); err != nil {
				return err
			}
			ids = append(ids, p.row.ID)
		}
		return nil
	})
	if err != nil {
		s.log.Error("could not take back a reminder email the queue refused; it stays in the outbox", "error", err)
		return nil
	}
	return ids
}

// mailRoom says whether the person may be sent another reminder email now, counting the planned ones of the batch. A
// table of the hourly counts that has no room for one more person allows the email (and says so once): the limit is a
// brake, not a reason to lose a reminder.
func (s *Scheduler) mailRoom(user string, planned int) bool {
	lim := MailPerHour - planned
	if lim <= 0 {
		return false
	}
	if _, ok := s.mails.Allows(ratelimit.Cost{Key: user, Limit: lim}); ok {
		return true
	}
	// Refused: the person is at their cap (a live entry that a huge limit does not refuse), or there is no room to
	// count them (refused either way).
	if _, ok := s.mails.Allows(ratelimit.Cost{Key: user, Limit: 1 << 30}); ok {
		return false
	}
	if s.fullLogged.CompareAndSwap(false, true) {
		s.log.Warn("the count of reminder emails an hour is full of people; emails are sent without it until a window ends")
	}
	return true
}

// dropGroup takes a group's reminders out of the email: they are notices only.
func dropGroup(g *emailGroup) {
	for _, p := range g.plans {
		p.group = nil
	}
	g.plans = nil
}

// emailAllowed is todos.email in effect for an organisation (the site's value for the default tenant, which is the
// personal homes and the to-dos with no page).
func (s *Scheduler) emailAllowed(ctx context.Context, tenant string) (bool, error) {
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	return s.set.Feature(ctx, tenant, settings.TodosEmail)
}

// EmailAllowed is todos.email in effect for the tenant ("" or the default tenant: the site's).
func EmailAllowed(ctx context.Context, set *settings.Service, tenant string) bool {
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	on, err := set.Feature(ctx, tenant, settings.TodosEmail)
	return on && err == nil
}

// EmailOffBy says who turned todos.email off for the tenant: "site" when the site's own value is off (or locked off),
// "organization" when the site allows it and the organization's layer turns it off, "" when email is allowed.
func EmailOffBy(ctx context.Context, set *settings.Service, tenant string) string {
	if EmailAllowed(ctx, set, tenant) {
		return ""
	}
	if tenant == "" || tenant == store.DefaultTenantID || !EmailAllowed(ctx, set, "") {
		return "site"
	}
	return "organization"
}

// prepare makes the email of a group ready: up to MaxListed reminders, in the language of the person, the times in the
// zones they were chosen in. nil when it cannot be made or sent (no mail for the organisation, over its allowance): the
// reminders are then notices only.
func (s *Scheduler) prepare(ctx context.Context, g *emailGroup) Prepared {
	m := s.cfg.Mail
	base := m.Base(g.tenant)
	list := base + "/todos"
	t := &mail.TodoMail{List: list}
	for i, p := range g.plans {
		if i >= MaxListed {
			t.More++
			continue
		}
		it := mail.TodoItem{Title: p.title, At: p.at(), Link: list, PageGone: p.gone}
		loc := Zone(p.row.TZ)
		it.At, it.Zone = it.At.In(loc), loc.String()
		if p.row.HasPage() {
			it.Space = p.space.Name
			if !p.gone {
				it.Link = base + "/s/" + p.row.SpaceID + "/p/" + p.row.PageID
			}
		}
		t.Items = append(t.Items, it)
	}
	first := g.plans[0]
	lang := first.person.Lang
	if lang == "" {
		lang = m.Language(ctx, g.tenant)
	}
	pm, err := m.Prepare(ctx, g.tenant, lang, first.person.Email, mail.Vars{Todo: t})
	if err != nil {
		if !errors.Is(err, mail.ErrNotEnabled) {
			s.log.Info("a reminder email was not made", "error", err)
		}
		return nil
	}
	return pm
}

// notify writes the notice of a firing, in the claiming transaction.
func (s *Scheduler) notify(ctx context.Context, q store.Q, p *plan, now time.Time) error {
	r := p.row
	payload := map[string]any{"todo": r.ID, "title": p.title, "space": "", "page": "", "at": p.at().UTC().Format(time.RFC3339)}
	if r.HasPage() {
		payload["space"], payload["page"] = p.space.Name, r.PageID
	}
	if p.late {
		payload["late"] = true
	}
	if p.gone {
		payload["pageGone"] = true
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = store.InsertNotification(ctx, q, store.Notification{UserID: r.UserID, Tenant: p.tenantOf(), Kind: store.NotifyTodo, Ref: r.SpaceID, Payload: string(raw), Created: now})
	return err
}
