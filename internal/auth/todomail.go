package auth

import (
	"context"
	"net/url"
	"regexp"
	"strings"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// The to-do reminders' email (docs/design/milestones/todo-reminders.md, section 4) goes through the same routing,
// allowance and durable outbox as every ordinary notice, in two steps so that the scheduler can write the outbox row in
// the transaction that claims the firing: PrepareMail decides the route and makes the row, and Send queues the
// message once that transaction has committed (a crash between the two leaves the row, which is queued at the next
// start). The email carries no token: its links are the plain address of a page or of the to-do list.

// PreparedMail is a message prepared for the queue.
type PreparedMail struct {
	s        *Service
	route    string
	owner    string
	msg      mail.Message
	row      *store.MailOutboxRow
	release  func()
	released bool
}

// Row is the row to write to the outbox in the transaction of the firing; nil when the message is not kept in the table
// (it is sent from memory only).
func (n *PreparedMail) Row() *store.MailOutboxRow { return n.row }

// Send queues the message. Call it after the transaction that wrote Row committed.
func (n *PreparedMail) Send() error {
	err := n.s.mail.EnqueueDurable(n.route, n.owner, false, n.msg, nil)
	if err != nil {
		n.Abandon()
	}
	return err
}

// Abandon gives back what the notice took of the organisation's day, when it is not sent after all.
func (n *PreparedMail) Abandon() {
	if !n.released && n.release != nil {
		n.released = true
		n.release()
	}
}

// MailBusy says whether ordinary mail of the tenant should wait now (see mail.Service.Busy). The default tenant is the
// site's own sender.
func (s *Service) MailBusy(ctx context.Context, tenant string) bool {
	tenant = mailTenant(tenant)
	route, ok := s.mailRoute(ctx, tenant)
	if !ok {
		return false
	}
	return s.mail.Busy(route, tenant)
}

// unwanted is what the queue asks before each attempt to send a message of the kind to the address (mail.Message.Unwanted),
// nil for a kind that is always sent. A reminder is not sent to a person whose account's deletion waits: its link leads
// to a sign-in, and signing in cancels the deletion. The scheduler makes no email for such a person; this is for the
// one already made when they asked. When the database cannot say, the reminder is sent.
func (s *Service) unwanted(kind, to string) func(context.Context) bool {
	if kind != mail.KindTodoReminder {
		return nil
	}
	return func(ctx context.Context) bool {
		leaving, err := store.AddressLeaving(ctx, s.st.Q(), to)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("could not tell whether the deletion of a reminder's account waits; the reminder is sent", "error", err)
		}
		return err == nil && leaving
	}
}

func mailTenant(tenant string) string {
	if tenant == store.DefaultTenantID {
		return ""
	}
	return tenant
}

// PrepareMail renders a message of an ordinary durable kind for the tenant ("" or the default tenant: the site's own
// sender) and chooses its sender, as every notice is: the tenant's own sender when it has one in force, else the site's
// when mail.useSite allows it, else mail.ErrNotEnabled; held to the tenant's mail allowance (an error that says when to
// try again) and counted. Nothing is queued until Send.
func (s *Service) PrepareMail(ctx context.Context, tenant, kind, lang, to string, v mail.Vars) (*PreparedMail, error) {
	tenant = mailTenant(tenant)
	route, ok := s.mailRoute(ctx, tenant)
	if !ok {
		if tenant != "" {
			s.noSender(tenant)
		}
		return nil, mail.ErrNotEnabled
	}
	release, err := s.reserveMail(tenant, kind, route == "")
	if err != nil {
		return nil, err
	}
	v.Site = s.siteName()
	m := mail.Render(kind, lang, v)
	m.To = to
	if route == "" && m.FromName == "" {
		m.FromName = s.siteFromName(tenant)
	}
	m.Unwanted, m.Urgency = s.unwanted(kind, to), urgencyOf(kind)
	n := &PreparedMail{s: s, route: route, owner: tenant, msg: m, release: release}
	if mailKinds[kind].durable && s.keepable(m) {
		n.msg.ID = s.newRowID()
		n.row = &store.MailOutboxRow{ID: n.msg.ID, Kind: kind, Route: route, Owner: tenant, To: m.To, Subject: m.Subject, Text: m.Text, HTML: m.HTML, FromName: m.FromName, Queued: s.now()}
	}
	return n, nil
}

// todoLinkPath matches the paths of the links a reminder email carries: a page of a space, and the to-do list.
var todoLinkPath = regexp.MustCompile(`^/(todos|s/[A-Za-z0-9_-]+/p/[A-Za-z0-9_-]+)$`)

// isPageInvite says whether an address is a page's with the mark of an invitation, which is no secret.
func isPageInvite(u *url.URL) bool {
	return u.RawQuery == "invited=1" && todoLinkPath.MatchString(u.Path) && strings.HasPrefix(u.Path, "/s/")
}

// keepableLink says whether a path of an address in a message that is kept in the database is one that carries nothing
// secret: the sign-in page, or a link of a reminder (see todoLinkPath). The caller has already checked that it has no
// query and no fragment.
func keepableLink(u *url.URL) bool {
	// /admin/reports is where reports are read: it names none.
	return u.Path == "/login" || u.Path == "/admin/reports" || todoLinkPath.MatchString(u.Path)
}
