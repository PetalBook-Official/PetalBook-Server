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
// one already made when they asked. When the database cannot say, the reminder is sent. An invitation is not sent to an
// address that has refused such mail since it was queued. Nothing is sent to a hidden address of Apple's whose forwarding
// is off, of any kind: whoever asked for it is answered as for any other address, so the answer tells nothing.
func (s *Service) unwanted(kind, to string) func(context.Context) bool {
	of := s.unwantedOf(kind, to)
	if !isAppleRelay(to) {
		return of
	}
	return func(ctx context.Context) bool {
		off, err := store.AddressUndeliverable(ctx, s.st.Q(), to)
		if err != nil && ctx.Err() == nil {
			s.log.Warn("could not tell whether a hidden address is forwarded; the message is sent", "error", err)
		}
		return err == nil && off || of != nil && of(ctx)
	}
}

func (s *Service) unwantedOf(kind, to string) func(context.Context) bool {
	switch kind {
	case mail.KindSpaceInvite, mail.KindPageInvite, mail.KindInvite:
		return func(ctx context.Context) bool { return s.invitesRefused(ctx, to) }
	case mail.KindTodoReminder:
	default:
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
	if mailKinds[kind].durable && s.keepable(kind, m) {
		n.msg.ID = s.newRowID()
		n.row = &store.MailOutboxRow{ID: n.msg.ID, Kind: kind, Route: route, Owner: tenant, To: m.To, Subject: m.Subject, Text: m.Text, HTML: m.HTML, FromName: m.FromName, Queued: s.now()}
	}
	return n, nil
}

// todoLinkPath matches the paths of the links a reminder email carries: a page of a space, and the to-do list.
var todoLinkPath = regexp.MustCompile(`^/(todos|s/[A-Za-z0-9_-]+/p/[A-Za-z0-9_-]+)$`)

// keepableLink says whether an address in a message of the kind that is kept in the database carries nothing secret: the
// sign-in page, or a link of a reminder (see todoLinkPath), with no query and no fragment. An invitation to a space or a
// page has the list of spaces or the page with a mark, and the link that stops such mail to the address: its token is
// good for that alone, is in every such message, and does not end.
func keepableLink(kind string, u *url.URL) bool {
	if kind == mail.KindSpaceInvite || kind == mail.KindPageInvite {
		if u.Path == mailStopPath {
			return u.RawQuery == ""
		}
		return u.RawQuery == "invited=1" && u.Fragment == "" && (u.Path == "/spaces" || strings.HasPrefix(u.Path, "/s/") && todoLinkPath.MatchString(u.Path))
	}
	// The lists of the spaces a last day is about.
	if kind == mail.KindStorageDue {
		return u.RawQuery == "" && u.Fragment == "" && (u.Path == "/spaces" || u.Path == "/admin/storage")
	}
	// /admin/reports is where reports are read: it names none.
	return u.RawQuery == "" && u.Fragment == "" && (u.Path == "/login" || u.Path == "/admin/reports" || todoLinkPath.MatchString(u.Path))
}
