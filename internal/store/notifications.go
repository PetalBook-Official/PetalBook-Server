package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"petalbook.app/core/client/push"
	"petalbook.app/core/client/userstate"
)

// The notification centre (docs/design/decisions-2026-11-24.md, 3.10). One row is one thing that
// happened to one person; it says what (Kind), about what (Ref) and the facts
// (Payload, JSON). The sentence is the web app's, written in the person's
// language, so no prose is stored.

// The kinds of notification, named in Core's client/userstate (what each means is
// written there). The registry below says who makes each: a kind is reserved
// here before any code makes one, so the web app and the filters know its name.
const (
	NotifyProblems               = userstate.NotifyProblems
	NotifyInvite                 = userstate.NotifyInvite
	NotifyMention                = userstate.NotifyMention
	NotifySync                   = userstate.NotifySync
	NotifyTodo                   = userstate.NotifyTodo
	NotifySpaceTakenOver         = userstate.NotifySpaceTakenOver
	NotifySpaceTransferred       = userstate.NotifySpaceTransferred
	NotifySpaceRefetched         = userstate.NotifySpaceRefetched
	NotifyAccountChanged         = userstate.NotifyAccountChanged
	NotifyPasswordSet            = userstate.NotifyPasswordSet
	NotifyEmailReleased          = userstate.NotifyEmailReleased
	NotifyViewedAs               = userstate.NotifyViewedAs
	NotifyLinkReauth             = userstate.NotifyLinkReauth
	NotifyDomainLapsed           = userstate.NotifyDomainLapsed
	NotifyJoinRequested          = userstate.NotifyJoinRequested
	NotifyJoinApproved           = userstate.NotifyJoinApproved
	NotifyEmergencySignin        = userstate.NotifyEmergencySignin
	NotifyEmergencyUnready       = userstate.NotifyEmergencyUnready
	NotifyEmergencyAction        = userstate.NotifyEmergencyAction
	NotifyQuotaNear              = userstate.NotifyQuotaNear
	NotifyQuotaOver              = userstate.NotifyQuotaOver
	NotifyAttachmentsAutoRemoved = userstate.NotifyAttachmentsAutoRemoved
	NotifyPublishingTakenDown    = userstate.NotifyPublishingTakenDown
	NotifyPublishingFailed       = userstate.NotifyPublishingFailed
	NotifyPublishingWithheld     = userstate.NotifyPublishingWithheld
	NotifyPagesLeftOnGitHub      = userstate.NotifyPagesLeftOnGitHub
	NotifySpaceMovedTenant       = userstate.NotifySpaceMovedTenant
	NotifyTenantMerged           = userstate.NotifyTenantMerged
	NotifyFeedbackReceived       = userstate.NotifyFeedbackReceived
	NotifyFeedbackReply          = userstate.NotifyFeedbackReply
	NotifyExportReady            = userstate.NotifyExportReady
	NotifyExportFailed           = userstate.NotifyExportFailed
	NotifyReportReceived         = userstate.NotifyReportReceived
	NotifyReportClosed           = userstate.NotifyReportClosed
	NotifyModerationNotice       = userstate.NotifyModerationNotice
	NotifyAnnouncement           = userstate.NotifyAnnouncement
	NotifyPageShared             = userstate.NotifyPageShared
	NotifyOfflineCopyRemoval     = userstate.NotifyOfflineCopyRemoval
	NotifyDeletionCanceled       = "account_deletion_canceled" // Core's userstate has it from the version this one is merged with
	NotifyAppDisconnected        = "app_disconnected"          // as above
	NotifyStorageMoved           = userstate.NotifyStorageMoved
	NotifyStorageDue             = userstate.NotifyStorageDue
)

// NotifyKind is one entry of the registry.
type NotifyKind struct {
	Kind string
	// Derived kinds have no rows.
	Derived bool
	// Producer is the part of the server that makes the kind ("" when none does).
	Producer string
}

// NotifyKinds is every kind, in the order the web app lists its filters.
var NotifyKinds = []NotifyKind{
	{NotifyProblems, true, "the index of each space"},
	{NotifyInvite, false, "adding a member to a space"},
	{NotifyMention, false, ""},
	{NotifySync, false, "the state of a space's remote"},
	{NotifyTodo, false, "the to-do scheduler: a to-do's reminder firing"},
	{NotifySpaceTakenOver, false, "an administrator taking a space over"},
	{NotifySpaceTransferred, false, "an administrator transferring a space"},
	{NotifySpaceRefetched, false, "fetching a space again from its remote after its repository on the server was lost"},
	{NotifyAccountChanged, false, "someone else editing the person's account"},
	{NotifyPasswordSet, false, "an administrator setting a temporary password"},
	{NotifyEmailReleased, false, "another account proving an address the person held unverified"},
	{NotifyViewedAs, false, ""},
	{NotifyLinkReauth, false, "the renewal of a linked account's tokens failing for good"},
	{NotifyDomainLapsed, false, "the daily recheck of an organisation's verified email domains"},
	{NotifyJoinRequested, false, "a request to join an organisation by email domain"},
	{NotifyJoinApproved, false, "an administrator approving a request to join"},
	{NotifyEmergencySignin, false, "an emergency account entering an organisation"},
	{NotifyEmergencyUnready, false, "an organisation's only ready emergency account losing its passkey or being disabled"},
	{NotifyEmergencyAction, false, "emergency access turning single sign-on off or removing a sign-in provider"},
	{NotifyQuotaNear, false, "a person's or an organisation's usage first coming to 80 % of a limit"},
	{NotifyQuotaOver, false, "a person's or an organisation's usage first going over a limit"},
	{NotifyAttachmentsAutoRemoved, false, "the daily automatic cleanup of a space removing attachments no page refers to"},
	{NotifyPublishingTakenDown, false, "an administrator taking a space's publishing down"},
	{NotifyPublishingFailed, false, "pushing a space's public pages to GitHub Pages failing for a day"},
	{NotifyPublishingWithheld, false, "a public page no longer shown, as its latest version has a word the filter refuses"},
	{NotifyPagesLeftOnGitHub, false, "the files a deleted space published to GitHub Pages not being removable for a week"},
	{NotifySpaceMovedTenant, false, "an administrator moving a space to another organisation, or to or from the personal home"},
	{NotifyTenantMerged, false, "an organisation being merged into another"},
	{NotifyFeedbackReceived, false, "feedback sent to an organisation or to the site"},
	{NotifyFeedbackReply, false, "an administrator closing a person's feedback with a reply"},
	{NotifyExportReady, false, "an export of a space made in the background being ready"},
	{NotifyExportFailed, false, "an export of a space made in the background failing"},
	{NotifyReportReceived, false, "a report being opened, to the administrators who handle it"},
	{NotifyReportClosed, false, "a report being closed, to the people who sent it"},
	{NotifyModerationNotice, false, "an action taken on a report, or its withdrawal, to whom it concerns"},
	{NotifyAnnouncement, true, "the site's announcements, worked out for each person from the running ones"},
	{NotifyPageShared, false, "somebody sharing a page with the person by name, or with an address they hold"},
	{NotifyOfflineCopyRemoval, false, "an organisation's administrator asking for the removal of a device's copy of a space"},
	{NotifyDeletionCanceled, false, "a sign-in canceling the deletion that Apple's notice caused"},
	{NotifyAppDisconnected, false, "an administrator, or a manager of a space, disconnecting a person's apps or tokens"},
	{NotifyStorageDue, false, "a last day for moving spaces to repositories coming near"},
	{NotifyStorageMoved, false, "the moves of several spaces to one's own repositories ending"},
}

// KnownNotifyKind says whether the registry has the kind.
func KnownNotifyKind(kind string) bool {
	for _, k := range NotifyKinds {
		if k.Kind == kind {
			return true
		}
	}
	return false
}

// ErrNotifyKind: a notification of a kind the registry does not have, or a
// derived kind, which has no rows.
var ErrNotifyKind = errors.New("unknown notification kind")

var notifySeq atomic.Uint64

// Atomically runs fn in one transaction: a new one when q is the database
// itself, or q when it already is a transaction.
func Atomically(ctx context.Context, q Q, fn func(Q) error) error { return atomically(ctx, q, fn) }

// NewNotificationID is an id for a row made at t: the time as 12 hexadecimal
// digits of Unix milliseconds, then a sequence, so that ids sort by time.
func NewNotificationID(t time.Time) string {
	return fmt.Sprintf("%012x%06x", ms(t), notifySeq.Add(1)&0xffffff)
}

// NotifyKeep is how long a notification is kept at most, and NotifyKeepRead
// how long once it was read; NotifyMaxPerUser is the most rows one person has.
const (
	NotifyKeep       = 180 * 24 * time.Hour
	NotifyKeepRead   = 30 * 24 * time.Hour
	NotifyMaxPerUser = 500
	// NotifyMaxInvites is how many notices of the kind invite one person has from one other.
	NotifyMaxInvites = 20
)

// InsertNotification adds a row for a person (tenantID is the person's). The
// kind must be in the registry and not a derived one.
func InsertNotification(ctx context.Context, q Q, n Notification) (string, error) {
	return insertNotification(ctx, q, n, "")
}

// insertNotification writes nothing for a person who blocked by ("" for nobody): the
// statement itself asks.
func insertNotification(ctx context.Context, q Q, n Notification, by string) (string, error) {
	if !KnownNotifyKind(n.Kind) {
		return "", ErrNotifyKind
	}
	for _, k := range NotifyKinds {
		if k.Kind == n.Kind && k.Derived {
			return "", ErrNotifyKind
		}
	}
	if n.UserID == "" || n.Tenant == "" {
		return "", errors.New("a notification needs a person and a tenant")
	}
	if n.Created.IsZero() {
		n.Created = time.Now()
	}
	if n.Payload == "" {
		n.Payload = "{}"
	}
	if n.ID == "" {
		n.ID = NewNotificationID(n.Created)
	}
	// A row of a kind that can be pushed, of a person who can be reached, waits for internal/push.
	due := n.Created.Add(PushWait)
	at, args := "NULL", []any{n.ID, n.UserID, n.Tenant, n.Kind, n.Ref, n.Payload, ms(n.Created)}
	_, pushed := push.GroupOf(n.Kind)
	if pushed {
		at = "CASE WHEN EXISTS (SELECT 1 FROM push_targets t WHERE t.user_id = ?) THEN CAST(? AS BIGINT) END"
		args = append(args, n.UserID, ms(due))
	}
	res, err := q.Exec(ctx, `INSERT INTO notifications(id, user_id, tenant_id, kind, ref, payload, created, push_at) SELECT ?, ?, ?, ?, ?, ?, ?, `+at+`
		WHERE NOT EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = ? AND b.blocked = ?)`, append(args, n.UserID, by)...)
	if err != nil {
		return "", err
	}
	if k, err := res.RowsAffected(); err != nil || k == 0 {
		return "", err
	}
	if pushed {
		pushDue(q, due)
	}
	// The cap per person is kept here, where a person's rows grow: one step
	// down notifications_user finds the oldest row past it (rows are few to
	// a person, inserts few to a day), so no clean-up has to group the table.
	var cut string
	err = q.QueryRow(ctx, `SELECT id FROM notifications WHERE user_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?`, n.UserID, NotifyMaxPerUser).Scan(&cut)
	if errors.Is(err, sql.ErrNoRows) {
		return n.ID, nil
	}
	if err != nil {
		return n.ID, err
	}
	_, err = q.Exec(ctx, `DELETE FROM notifications WHERE user_id = ? AND id <= ?`, n.UserID, cut)
	return n.ID, err
}

// spaceNotifications are the kinds whose ref is a space: what they say is the
// space's (its name, who acted in it), so the row is the space's tenant's.
var spaceNotifications = map[string]bool{NotifyInvite: true, NotifySync: true, NotifySpaceTakenOver: true, NotifySpaceTransferred: true, NotifySpaceRefetched: true, NotifyAttachmentsAutoRemoved: true, NotifyPublishingTakenDown: true, NotifyPublishingFailed: true, NotifyPublishingWithheld: true,
	// Its ref is a space, or a person: no space's row is found then, and it is listed in the personal home.
	NotifyModerationNotice: true,
}

// NotifyUser adds a row for a person. A row about a space (spaceNotifications)
// is written under the space's tenant, so it is listed where the space is and
// nowhere else: not in another organisation, and not for a session that has
// not proved itself to that one (3.7). Every other row is the person's own,
// under their personal home, and listed wherever they are (the producers know
// who, not which tenant). A person who is gone or deleted gets nothing and no
// error. payload is marshalled as JSON.
//
// What a person did as a person (an invitation to a space, a page shared) goes
// through NotifyUserFrom.
func NotifyUser(ctx context.Context, q Q, userID, kind, ref string, payload any, now time.Time) error {
	return NotifyUserFrom(ctx, q, "", "", userID, kind, ref, payload, now)
}

// NotifyUserFrom is NotifyUser for what the person by did: someone who blocked them
// gets nothing, and nobody is told. tenant is where the row is listed, "" for the
// place NotifyUser gives it. An administrator who acts through the administration
// is no person here: that is NotifyUser.
func NotifyUserFrom(ctx context.Context, q Q, by, tenant, userID, kind, ref string, payload any, now time.Time) error {
	if tenant != "" {
		return notifyUserIn(ctx, q, by, tenant, userID, kind, ref, payload, now)
	}
	tenant = DefaultTenantID
	if spaceNotifications[kind] {
		// A space that is gone leaves the row with the person.
		err := q.QueryRow(ctx, `SELECT tenant_id FROM spaces WHERE id = ?`, ref).Scan(&tenant)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if tenant == "" {
			tenant = DefaultTenantID
		}
	}
	return notifyUserIn(ctx, q, by, tenant, userID, kind, ref, payload, now)
}

// NotifyUserIn is NotifyUser with the tenant the row is listed in given: an
// organisation's, for what is said to its administrators about it.
func NotifyUserIn(ctx context.Context, q Q, tenant, userID, kind, ref string, payload any, now time.Time) error {
	return notifyUserIn(ctx, q, "", tenant, userID, kind, ref, payload, now)
}

func notifyUserIn(ctx context.Context, q Q, by, tenant, userID, kind, ref string, payload any, now time.Time) error {
	if tenant == "" {
		tenant = DefaultTenantID
	}
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	id, err := insertNotification(ctx, q, Notification{UserID: userID, Tenant: tenant, Kind: kind, Ref: ref, Payload: string(raw), Created: now}, by)
	if err != nil || id == "" || kind != NotifyInvite {
		return err
	}
	return thinInvites(ctx, q, userID, id, ref, by)
}

// thinInvites keeps the notices of the kind invite few, so that inviting somebody
// again and again pushes out nothing else they were told: the one just written (id)
// stands for every earlier one of its space (ref), and of one sender (by, the byId of
// the payload) the last NotifyMaxInvites stay. It reads one person's rows, at most
// NotifyMaxPerUser, down notifications_user.
func thinInvites(ctx context.Context, q Q, userID, id, ref, by string) error {
	if _, err := q.Exec(ctx, `DELETE FROM notifications WHERE user_id = ? AND id < ? AND kind = '`+NotifyInvite+`' AND ref = ?`, userID, id, ref); err != nil || by == "" {
		return err
	}
	// (A quote inside a text of the payload is escaped, so a name cannot look like the key.)
	sent := `%"byId":"` + by + `"%`
	var cut string
	err := q.QueryRow(ctx, `SELECT id FROM notifications WHERE user_id = ? AND kind = '`+NotifyInvite+`' AND payload LIKE ? ORDER BY id DESC LIMIT 1 OFFSET ?`, userID, sent, NotifyMaxInvites).Scan(&cut)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `DELETE FROM notifications WHERE user_id = ? AND id <= ? AND kind = '`+NotifyInvite+`' AND payload LIKE ?`, userID, cut, sent)
	return err
}

// TrimNotifications is the daily clean-up, across tenants (a background job):
// rows older than NotifyKeep go, and read rows older than NotifyKeepRead go,
// in batches of AuditTrimBatch, the oldest first, as the audit log is trimmed,
// so neither holds the database for long. (The cap of NotifyMaxPerUser rows a
// person is kept when a row is added: see InsertNotification.) The ids are
// times (see NewNotificationID), so "older than" is a range of the primary key.
func TrimNotifications(ctx context.Context, q Q, now time.Time) (int64, error) {
	total, err := trimNotificationsWhere(ctx, q, `id < ?`, AuditIDBefore(now.Add(-NotifyKeep)))
	if err != nil {
		return total, err
	}
	n, err := trimNotificationsWhere(ctx, q, `read_at IS NOT NULL AND read_at < ?`, ms(now.Add(-NotifyKeepRead)))
	return total + n, err
}

func trimNotificationsWhere(ctx context.Context, q Q, cond string, bound any) (int64, error) {
	var total int64
	for {
		res, err := q.Exec(ctx, `DELETE FROM notifications WHERE id IN (SELECT id FROM notifications WHERE `+cond+` ORDER BY id LIMIT ?)`, bound, AuditTrimBatch)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < AuditTrimBatch || ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}
