// Package notify writes what an event says twice, in one transaction: a row of
// the audit log (for the administrators) and a notification to each person it
// concerns (for them). An event is defined once, here, so the audit row and the
// notification cannot name it differently or be written without each other.
package notify

import (
	"context"
	"encoding/json"
	"time"

	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/store"
)

// Event is one definition: the kind of the notification and of the audit row.
// They are the same word except where the log already used another.
type Event struct {
	Kind  string // the notification kind (store.NotifyKinds)
	Audit string // the audit kind
}

// The events that tell a person what someone else did.
var (
	SpaceTakenOver   = Event{store.NotifySpaceTakenOver, "space_taken_over"}
	SpaceTransferred = Event{store.NotifySpaceTransferred, "space_transferred"}
	// SpaceRefetched: a space that follows a remote lost its repository on the
	// server and was fetched again; its active owners are told.
	SpaceRefetched = Event{store.NotifySpaceRefetched, "space_refetched"}
	// AttachmentsAutoRemoved: the daily automatic cleanup of a space removed
	// files no page refers to; its active owners are told.
	AttachmentsAutoRemoved = Event{store.NotifyAttachmentsAutoRemoved, "attachments_removed"}
	// PublishingTakenDown: an administrator took a space's publishing down (5.11);
	// its owners are told. PublishingFailed is for GitHub Pages (part B).
	PublishingTakenDown = Event{store.NotifyPublishingTakenDown, "publishing_taken_down"}
	PublishingFailed    = Event{store.NotifyPublishingFailed, "publishing_failed"}
	// PublishingWithheld: public pages are no longer shown, since their latest version has a word the filter refuses.
	PublishingWithheld = Event{store.NotifyPublishingWithheld, "publishing_withheld"}
	// PagesLeftOnGitHub: files a deleted space pushed to GitHub Pages could not be removed for a week; the site's administrators are told.
	PagesLeftOnGitHub = Event{store.NotifyPagesLeftOnGitHub, "pages_left_on_github"}
	// SpaceMovedTenant: a space moved to another organisation (5.14 part 3): its owners
	// and the people who lost their place in it are told. TenantMerged: an organisation
	// was merged into another: its moved people and the target's administrators are told.
	SpaceMovedTenant = Event{store.NotifySpaceMovedTenant, "space_moved_tenant"}
	TenantMerged     = Event{store.NotifyTenantMerged, "tenant_merged"}
	// FeedbackReplied: an administrator closed a person's feedback with a reply (item 7); the sender is told.
	FeedbackReplied = Event{store.NotifyFeedbackReply, "feedback_closed"}
	// ExportReady and ExportFailed: an export of a space the person asked for, made in the background, ended; the person is told.
	ExportReady    = Event{store.NotifyExportReady, "export_ready"}
	ExportFailed   = Event{store.NotifyExportFailed, "export_failed"}
	AccountChanged = Event{store.NotifyAccountChanged, "user_changed"}
	PasswordSet    = Event{store.NotifyPasswordSet, "password_set_by_admin"}
	EmailReleased  = Event{store.NotifyEmailReleased, "email_released"}
	ViewedAs       = Event{store.NotifyViewedAs, "view_as_started"}
	// ViewAsRequested: a view as the person waits for their consent (admin.viewAs.notify "before").
	ViewAsRequested = Event{store.NotifyViewedAs, "view_as_requested"}
	DomainLapsed    = Event{store.NotifyDomainLapsed, "domain_lapsed"}
	// JoinRequested: someone whose address is on a verified domain asks to
	// join the tenant (3.6 d5); its administrators are told.
	JoinRequested = Event{store.NotifyJoinRequested, "join_requested"}
	// JoinApproved: an administrator approved a request; the account it made is told.
	JoinApproved = Event{store.NotifyJoinApproved, "join_approved"}
	// JoinedByDomain: a domain's automatic join put an account that exists in the tenant (3.7); the person is told.
	JoinedByDomain = Event{store.NotifyJoinApproved, "join_auto"}
	// EmergencySignin: an emergency account entered an organisation that
	// requires single sign-on (3.7); its other administrators are told.
	EmergencySignin = Event{store.NotifyEmergencySignin, "emergency_signin"}
	// EmergencyUnready: the only ready emergency account of an organisation that
	// requires single sign-on stopped being ready; its other administrators are told.
	EmergencyUnready = Event{store.NotifyEmergencyUnready, "emergency_unready"}
	// EmergencyAction: under an emergency proof, single sign-on was turned off or a
	// sign-in provider disabled or deleted; the other administrators are told.
	EmergencyAction = Event{store.NotifyEmergencyAction, "emergency_action"}
)

// The events that are an audit row only (no one is told).
var (
	// DomainMissing: the daily recheck no longer finds a verified domain's record.
	DomainMissing = Event{"", "domain_missing"}
	// TenantHostRemoved: the daily recheck no longer found a verified host's
	// record for a week (5.14): the host stops being served.
	TenantHostRemoved = Event{"", "tenant_host_removed"}
	// The other ends of a request to join (3.6 d5): an account made by
	// joining automatically, a denial (the person, who has no account, is
	// mailed), the person withdrawing, and the domain going (removed, lapsed,
	// moved, or its join turned off).
	JoinAuto      = Event{"", "join_auto"}
	JoinDenied    = Event{"", "join_denied"}
	JoinWithdrawn = Event{"", "join_withdrawn"}
	JoinCancelled = Event{"", "join_cancelled"}
	// The safeguards of views and exports (5.14): a request that waits for a second administrator, the answer to it,
	// and the person declining a view (the other end of ViewAsRequested).
	ApprovalRequested = Event{"", "approval_requested"}
	ApprovalDecided   = Event{"", "approval_decided"}
	ViewDeclined      = Event{"", "view_as_declined"}
	// Feedback (item 7): a person sent some (the readers are told by store.NotifyFeedbackReaders, which counts), and
	// an administrator closed some without a reply.
	FeedbackSent   = Event{"", "feedback_sent"}
	FeedbackClosed = Event{"", "feedback_closed"}
	// What an administrator does with a crash report.
	CrashReportSolved   = Event{"", "crash_report_solved"}
	CrashReportReopened = Event{"", "crash_report_reopened"}
	CrashReportDeleted  = Event{"", "crash_report_deleted"}
	// Reports: the audit rows only (the notifications are the store's and the handlers', each with its own ref).
	ReportReceived   = Event{"", "report_received"}
	ReportClosed     = Event{"", "report_closed"}
	ReportHeld       = Event{"", "report_held"}
	ReportOverturned = Event{"", "report_overturned"}
)

// Entry is what happened.
type Entry struct {
	// The audit row: who acted, whom it is about, from where, which tenant ("" as
	// for store.AuditRow) and the detail.
	Actor, User, Username, IP, Tenant string
	Detail                            map[string]any
	// The notification: each person told (none is allowed: then only the audit
	// row is written), what it is about, and the facts (marshalled as JSON).
	To      []string
	Ref     string
	Payload any
	Now     time.Time
}

// orgEvents are the events told to an organisation's administrators about the
// organisation itself: their rows are the organisation's (Entry.Tenant).
var orgEvents = map[string]bool{store.NotifyDomainLapsed: true, store.NotifyJoinRequested: true, store.NotifyEmergencySignin: true,
	store.NotifyEmergencyUnready: true, store.NotifyEmergencyAction: true}

// WithAudit writes the audit row of ev and a notification to each of e.To. It
// runs in one transaction: q's when it is one, else a new one. A person who is
// gone gets nothing (store.NotifyUser).
func WithAudit(ctx context.Context, q store.Q, ev Event, e Entry) error {
	detail := "{}"
	if len(e.Detail) > 0 {
		b, err := json.Marshal(e.Detail)
		if err != nil {
			return err
		}
		detail = string(b)
	}
	return store.Atomically(ctx, q, func(q store.Q) error {
		row := store.AuditRow{ID: store.NewAuditID(e.Now), At: e.Now.UTC(), Kind: ev.Audit, Actor: e.Actor, UserID: e.User, Username: e.Username, IP: e.IP, Detail: detail, TenantID: e.Tenant,
			Capacity: auditlog.CapacityOf(ctx)}
		if err := store.InsertAudit(ctx, q, []store.AuditRow{row}); err != nil {
			return err
		}
		for _, to := range e.To {
			var err error
			if orgEvents[ev.Kind] {
				// Said to an organisation's administrators about it: listed in that organisation.
				err = store.NotifyUserIn(ctx, q, e.Tenant, to, ev.Kind, e.Ref, e.Payload, e.Now)
			} else {
				err = store.NotifyUser(ctx, q, to, ev.Kind, e.Ref, e.Payload, e.Now)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}
