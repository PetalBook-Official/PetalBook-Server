package announce

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// The e-mail of announcements: one message at a time, beside the mail queue and
// never in it. Before a message is handed over, who it is for is written down;
// after a crash between that and the result they are recorded as unknown and
// not sent to again. So nobody gets one twice.

// Post is what the sending needs of the server around it.
type Post interface {
	// Ready says whether mail can be sent.
	Ready(ctx context.Context) bool
	// PerHour is the most messages in an hour.
	PerHour(ctx context.Context) int
	Mailing(ctx context.Context) Mailing
	// QueueDue says whether the mail queue has a message to send now.
	QueueDue() bool
	// Compose makes the message of a for one person.
	Compose(ctx context.Context, a store.Announcement, to store.AnnouncementRecipient) mail.Message
	// Send delivers it now; an error means nothing was tried.
	Send(ctx context.Context, m mail.Message) (mail.Outcome, error)
}

const (
	// mailStep is how many accounts one step looks at.
	mailStep = 50
	// busyTries and busyAfter are how often, and how soon at the earliest, a
	// mail that was refused for now is tried.
	busyTries = 3
	busyAfter = 30 * time.Minute
	// So many messages in a row that were refused, deferred or not answered make
	// a sending wait, and after a wait the next one makes it wait again, until
	// one is delivered: a provider that has had enough, or a sick server, often
	// answers that way to each recipient.
	failuresInARow = 20
	// While that lasts a person's tries are not used up, for so long at most.
	streakHeld  = 72 * time.Hour
	mailOffWait = 30 * time.Second
	idleWait    = time.Minute
	dbWait      = 5 * time.Second
)

// outages are the waits after the mail server could not be used, the last one
// repeated.
var outages = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// streakWaits are the waits between the messages of a sending that keeps
// failing, the last one repeated.
var streakWaits = []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour}

// Mailer sends. One goroutine calls Step (Run).
type Mailer struct {
	st   *store.Store
	post Post
	now  func() time.Time
	log  *slog.Logger
	wake chan struct{}

	// step is held while a step runs.
	step      sync.Mutex
	recovered bool
	// pending writes down the result of a delivery, when that failed.
	pending func(context.Context) error
	// next is when the pace lets the next message go.
	next time.Time
	// streak is how many messages in a row were not delivered, since when, and
	// holds how many waits that made. early are those of it whose try is given
	// back when it turns out to be one.
	streak, holds int
	since         time.Time
	early         []streaked

	mu sync.Mutex
	// waits until when the mail server is left alone, after failed attempts.
	until  time.Time
	failed int
}

type streaked struct{ id, user string }

// NewMailer makes one; nothing is read until its first step.
func NewMailer(st *store.Store, post Post, now func() time.Time, log *slog.Logger) *Mailer {
	return &Mailer{st: st, post: post, now: now, log: log, wake: make(chan struct{}, 1)}
}

// Wake says something changed: a sending began or was continued. An attempt at
// a mail server that could not be used is then made at once.
func (m *Mailer) Wake() {
	m.mu.Lock()
	m.until, m.failed = time.Time{}, 0
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// RetryAt is when the mail server is tried again, zero when it is not waited
// for.
func (m *Mailer) RetryAt() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.until
}

// Run sends until ctx ends.
func (m *Mailer) Run(ctx context.Context) {
	for ctx.Err() == nil {
		wait := m.Step(ctx)
		if wait <= 0 {
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-m.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// Step does the next thing there is to do, at most one message, and says how
// long to wait before the next: 0 for at once.
func (m *Mailer) Step(ctx context.Context) time.Duration {
	m.step.Lock()
	defer m.step.Unlock()
	wait, err := m.do(ctx)
	if err != nil && ctx.Err() == nil {
		m.log.Warn("could not go on with the e-mail of an announcement", "error", err)
		return dbWait
	}
	return wait
}

func (m *Mailer) do(ctx context.Context) (time.Duration, error) {
	if m.pending != nil {
		if err := m.pending(ctx); err != nil {
			return 0, err
		}
		m.pending = nil
	}
	if !m.recovered {
		if err := m.recover(ctx); err != nil {
			return 0, err
		}
		m.recovered = true
	}
	rows, err := store.SendingAnnouncementMails(ctx, m.st.Q())
	if err != nil || len(rows) == 0 {
		return idleWait, err
	}
	now := m.now()
	if !m.post.Ready(ctx) {
		return mailOffWait, store.SetAnnouncementMailReason(ctx, m.st.Q(), rows[0].ID, store.MailWaitsOff, now)
	}
	if until := m.RetryAt(); now.Before(until) {
		reason := store.MailWaitsServer
		if m.streak >= failuresInARow {
			reason = store.MailWaitsRefusing
		}
		return until.Sub(now), store.SetAnnouncementMailReason(ctx, m.st.Q(), rows[0].ID, reason, now)
	}
	if now.Before(m.next) {
		return m.next.Sub(now), nil
	}
	if m.post.QueueDue() {
		return time.Second, nil
	}
	// The first with something to do now: one that only waits for another try
	// holds no other back.
	idle := idleWait
	for _, row := range rows {
		did, wait, err := m.one(ctx, row)
		if did || err != nil {
			return wait, err
		}
		idle = min(idle, wait)
	}
	return idle, nil
}

// recover records as unknown whoever was being handed over when the server
// stopped, and goes on waiting if it was.
func (m *Mailer) recover(ctx context.Context) error {
	sending, err := store.SendingAnnouncementMails(ctx, m.st.Q())
	if err != nil {
		return err
	}
	for _, row := range sending {
		if row.Reason == store.MailWaitsRefusing {
			m.streak, m.since = failuresInARow, m.now()
		}
	}
	rows, err := store.InflightAnnouncementMails(ctx, m.st.Q())
	if err != nil {
		return err
	}
	for _, row := range rows {
		m.log.Warn("the server stopped while an e-mail was being handed over; it is not sent again", "announcement", row.ID, "user", row.Inflight)
		if err := m.record(ctx, row.ID, row.Inflight, store.AnnouncementResult{Reason: store.FailureUnknown, Tries: 1}); err != nil {
			return err
		}
	}
	return nil
}

func (m *Mailer) record(ctx context.Context, id, user string, r store.AnnouncementResult) error {
	return m.st.Tx(ctx, func(q store.Q) error { return store.RecordAnnouncementMail(ctx, q, id, user, r, m.now()) })
}

// one takes the next step of a sending. did is false when it has nothing to do
// for now.
func (m *Mailer) one(ctx context.Context, row store.AnnouncementMail) (did bool, wait time.Duration, err error) {
	q, now := m.st.Q(), m.now()
	if row.Inflight != "" {
		// Nobody else hands over: it was left by a step that failed.
		return true, 0, m.record(ctx, row.ID, row.Inflight, store.AnnouncementResult{Reason: store.FailureUnknown, Tries: 1})
	}
	a, err := store.GetAnnouncement(ctx, q, row.ID)
	if err != nil {
		return false, 0, err
	}
	if a.State != store.AnnouncementLive {
		_, err := store.StopAnnouncementMail(ctx, q, a.ID, now)
		return true, 0, err
	}
	w, _ := ParseConditions([]byte(a.Conditions))
	mailing := m.post.Mailing(ctx)
	var since time.Time
	if w != nil && len(w.Platforms) > 0 {
		since = now.AddDate(0, 0, -store.AudienceDays)
	}

	ids, err := store.AudienceIDs(ctx, q, a, a.Published, row.Cursor, mailStep)
	if err != nil {
		return false, 0, err
	}
	if len(ids) > 0 {
		people, err := store.AnnouncementRecipients(ctx, q, ids, since)
		if err != nil {
			return false, 0, err
		}
		var skipped int64
		for _, r := range people {
			switch mailing.judge(a.Kind, w, r) {
			case outside:
			case mails:
				claimed, err := store.ClaimAnnouncementMail(ctx, q, a.ID, row.Cursor, r.ID, skipped, now)
				if err != nil || !claimed {
					return true, 0, err // stopped meanwhile
				}
				return true, m.deliver(ctx, a, r, 0, func(ctx context.Context) error {
					return store.ReleaseAnnouncementMail(ctx, m.st.Q(), a.ID, r.ID, row.Cursor, skipped, time.Time{}, m.now())
				}), nil
			default:
				skipped++
			}
		}
		_, err = store.SkipAnnouncementMail(ctx, q, a.ID, row.Cursor, ids[len(ids)-1], skipped, now)
		return true, 0, err
	}

	// Everybody was come to; what is left is what is tried again.
	user, tries, next, err := store.DueAnnouncementRetry(ctx, q, a.ID, now)
	switch {
	case err != nil:
		return false, 0, err
	case user == "" && next.IsZero():
		return true, 0, store.EndAnnouncementMail(ctx, q, a.ID, now)
	case user == "":
		return false, next.Sub(now), nil
	}
	people, err := store.AnnouncementRecipients(ctx, q, []string{user}, since)
	if err != nil {
		return false, 0, err
	}
	// Who has left since is not sent to.
	in, err := store.StillInAudience(ctx, q, a, a.Published, user)
	if err != nil {
		return false, 0, err
	}
	if !in || len(people) == 0 || mailing.judge(a.Kind, w, people[0]) != mails {
		return true, 0, store.DropAnnouncementRetry(ctx, q, a.ID, user)
	}
	claimed := false
	err = m.st.Tx(ctx, func(q store.Q) (err error) {
		claimed, err = store.ClaimAnnouncementRetry(ctx, q, a.ID, user, now)
		return err
	})
	if err != nil || !claimed {
		return true, 0, err
	}
	return true, m.deliver(ctx, a, people[0], tries, func(ctx context.Context) error {
		return store.ReleaseAnnouncementMail(ctx, m.st.Q(), a.ID, user, row.Cursor, 0, m.now(), m.now())
	}), nil
}

// deliver hands over the message of the one claimed and writes down how it
// ended; release takes the claim back. tries is how often it was tried before.
func (m *Mailer) deliver(ctx context.Context, a store.Announcement, to store.AnnouncementRecipient, tries int64, release func(context.Context) error) time.Duration {
	start := m.now()
	out, err := m.post.Send(ctx, m.post.Compose(ctx, a, to))
	// What happened is written also when the server is stopping.
	ctx = context.WithoutCancel(ctx)
	if err != nil {
		if !errors.Is(err, mail.ErrNotEnabled) {
			m.log.Warn("could not try to send an announcement", "announcement", a.ID, "error", err)
		}
		m.write(ctx, release)
		return mailOffWait
	}
	perHour := max(m.post.PerHour(ctx), 1)
	m.next = start.Add(time.Hour / time.Duration(perHour))
	result := store.AnnouncementResult{Detail: out.Detail, Tries: tries + 1}
	switch out.Result {
	case mail.BulkDelivered:
		result.Detail = ""
		m.streak, m.holds, m.early = 0, 0, nil
	case mail.BulkRefused:
		result.Reason = store.FailureRefused
	case mail.BulkBusy:
		result.Reason = store.FailureBusy
		if result.Tries < busyTries {
			result.Again = m.now().Add(busyAfter)
		}
	case mail.BulkUnknown:
		result.Reason = store.FailureUnknown
	case mail.BulkNotSent:
		// Not the person's: they are come to again.
		if ctx.Err() == nil {
			m.log.Warn("the e-mail of an announcement waits for the mail server", "announcement", a.ID, "reason", out.Detail)
		}
		m.write(ctx, release)
		m.hold()
		m.write(ctx, func(ctx context.Context) error {
			return store.SetAnnouncementMailReason(ctx, m.st.Q(), a.ID, store.MailWaitsServer, m.now())
		})
		return 0
	}
	var revive []streaked
	if result.Reason != "" {
		if m.streak == 0 {
			m.since = m.now()
		}
		m.streak++
		theirs := result.Reason != store.FailureUnknown
		switch {
		case m.streak < failuresInARow:
			if theirs {
				m.early = append(m.early, streaked{a.ID, to.ID})
			}
		case theirs && m.now().Sub(m.since) < streakHeld:
			result.Tries, result.Again = tries, m.now().Add(busyAfter)
			revive, m.early = m.early, nil
		}
	}
	reason := ""
	if m.streak >= failuresInARow {
		reason = store.MailWaitsRefusing
	}
	again := m.now().Add(busyAfter)
	m.write(ctx, func(ctx context.Context) error {
		if err := m.record(ctx, a.ID, to.ID, result); err != nil {
			return err
		}
		for _, s := range revive {
			if err := store.ReviveAnnouncementFailure(ctx, m.st.Q(), s.id, s.user, again); err != nil {
				return err
			}
		}
		return store.SetAnnouncementMailReason(ctx, m.st.Q(), a.ID, reason, m.now())
	})
	if out.Result == mail.BulkDelivered {
		m.mu.Lock()
		m.failed = 0
		m.mu.Unlock()
	}
	if reason != "" {
		m.mu.Lock()
		m.until = m.now().Add(streakWaits[min(m.holds, len(streakWaits)-1)])
		m.mu.Unlock()
		m.holds++
	}
	return 0
}

// hold leaves the mail server alone for a while.
func (m *Mailer) hold() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.until = m.now().Add(outages[min(m.failed, len(outages)-1)])
	m.failed++
}

// write runs a write that must not be lost: one that fails is tried again by
// the next step, before anything else.
func (m *Mailer) write(ctx context.Context, f func(context.Context) error) {
	before := m.pending
	all := f
	if before != nil {
		all = func(ctx context.Context) error {
			if err := before(ctx); err != nil {
				return err
			}
			return f(ctx)
		}
		m.pending = all
		return
	}
	if err := all(ctx); err != nil {
		m.log.Warn("could not write down how an e-mail of an announcement ended", "error", err)
		m.pending = all
	}
}
