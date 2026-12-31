package api

// A person's deletion of their own account (docs/api.md, "Deleting your own account"). The person asks for it,
// verified again (a fresh session), with their username typed as the confirmation; it is carried out 7 days later,
// or at once ("now"). Asking signs the account out on every device and revokes its API tokens and its grants, so
// that only a sign-in can use the account again, and a sign-in cancels the deletion (internal/auth: one write at
// each sign-in). The deletion is carried out by a job (at least once, restart-safe): the account is deleted as an
// administrator's deletion does it (users_delete.go: the same order, the same rules for spaces), and its recycle
// item is purged at once, so nothing of the person's own is kept; then the row goes, with the last mail, in one
// transaction. An hourly look finds what is due, a batch at a time, by the index of account_deletions.
//
// The same job carries out the deletion that Apple's notice schedules for a person whose only way in was Sign in with
// Apple (store.DeletionByApple, internal/auth/appleevents.go), 30 days later. They did not ask for it, so it is looked
// at again when its day comes, and neither the mails nor the audit log say that they did.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// accountDeletionEvery is how often the server looks for deletions that are due; accountDeletionBatch how many it
// carries out in one look (the next look takes the rest).
const (
	accountDeletionEvery = time.Hour
	accountDeletionBatch = 50
	// accountDeletionRetry is when a deletion a blocker stopped is tried again.
	accountDeletionRetry = 24 * time.Hour
)

// The job that carries out one deletion: its kind, and the lock key that keeps one at a time per person.
const accountDeleteKind = "account.delete"

func accountDeleteLock(userID string) string { return "account-delete:" + userID }

// selfBlocker is why a person may not delete their account now, and what they must do first.
type selfBlocker struct {
	// Reason is last_admin (the last enabled site administrator, or the last one with a password), last_org_admin
	// (the only active administrator of an organisation with other active members: Tenants), or needs_heir (the only
	// owner of shared spaces that no other member can take over: Spaces).
	Reason  string           `json:"reason"`
	Message string           `json:"message"`
	Tenants []deletionOrgRef `json:"tenants,omitempty"`
	Spaces  []planSpaceResp  `json:"spaces,omitempty"`
}

type deletionOrgRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// selfBlockers says what keeps the person from deleting their account: the same rules as an administrator's
// deletion (the last site administrator; a space that needs an heir is never handed to someone the person did not
// choose, so it blocks), and the organisations that would be left with nobody to manage them.
func (s *server) selfBlockers(ctx context.Context, u store.User, plan *store.UserPlan) ([]selfBlocker, error) {
	out := []selfBlocker{}
	if u.IsSiteAdmin() && !u.Disabled {
		var ae *auth.Error
		if err := auth.KeepSiteAdmin(ctx, s.opt.Store.Q(), &u); errors.As(err, &ae) && ae.Code == "last_admin" {
			out = append(out, selfBlocker{Reason: "last_admin", Message: ae.Msg + " Make another person a site administrator first."})
		} else if err != nil {
			return nil, err
		}
	}
	orgs, err := store.SoleAdminOrgs(ctx, s.opt.Store.Q(), u.ID)
	if err != nil {
		return nil, err
	}
	if len(orgs) > 0 {
		b := selfBlocker{Reason: "last_org_admin", Message: "You are the only administrator of an organization that has other members. Make another member an administrator first."}
		for _, o := range orgs {
			b.Tenants = append(b.Tenants, deletionOrgRef{o.ID, o.Slug, o.Name})
		}
		out = append(out, b)
	}
	if len(plan.NeedsHeir) > 0 {
		b := selfBlocker{Reason: "needs_heir", Message: "You are the only owner of shared spaces that no other member can take over. Make another member an owner, or remove the other members."}
		for _, sp := range plan.NeedsHeir {
			b.Spaces = append(b.Spaces, planSpaceOf(sp))
		}
		out = append(out, b)
	}
	return out, nil
}

// selfDeletionResp is the preview of GET /api/account/deletion: what deleting the account does, from the records
// alone, and what keeps it from being done now.
type selfDeletionResp struct {
	// GraceDays is how long a scheduled deletion waits (auth.AccountDeletionDays).
	GraceDays int `json:"graceDays"`
	// Delete are the spaces deleted with the account: the personal space, and those the person owns alone that
	// nobody else is in. Transfer the shared spaces they own alone, each handed to its earliest editor who may
	// have it. Leave the spaces they are a member of with other owners.
	Delete []struct {
		Space planSpaceResp `json:"space"`
		Bytes int64         `json:"bytes"`
	} `json:"delete"`
	Transfer []struct {
		Space planSpaceResp  `json:"space"`
		To    recycleUserRef `json:"to"`
	} `json:"transfer"`
	Leave []struct {
		Space planSpaceResp `json:"space"`
		Role  string        `json:"role"`
	} `json:"leave"`
	// Revoke counts what ends: API tokens, connected applications, passkeys, linked sign-ins, sessions, and the
	// providers the account is connected to for repositories.
	Revoke struct {
		Tokens      int                 `json:"tokens"`
		Grants      int                 `json:"grants"`
		Passkeys    int                 `json:"passkeys"`
		Identities  int                 `json:"identities"`
		Sessions    int                 `json:"sessions"`
		Connections []revokedConnection `json:"connections"`
	} `json:"revoke"`
	Groups   int           `json:"groups"`
	Bytes    int64         `json:"bytes"`
	Blockers []selfBlocker `json:"blockers"`
}

// selfDeletionPlan is the plan and the blockers of the person's deletion of their own account.
func (s *server) selfDeletionPlan(ctx context.Context, userID string) (*store.User, *store.UserPlan, []selfBlocker, error) {
	u, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), userID)
	if err != nil {
		return nil, nil, nil, err
	}
	plan, err := store.PlanUserDeletion(ctx, s.opt.Store.Q(), store.AllTenants(), userID, "", nil)
	if err != nil {
		return nil, nil, nil, err
	}
	blockers, err := s.selfBlockers(ctx, *u, plan)
	return u, plan, blockers, err
}

// getAccountDeletion is GET /api/account/deletion.
func (s *server) getAccountDeletion(c *call) {
	_, plan, blockers, err := s.selfDeletionPlan(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := selfDeletionResp{GraceDays: auth.AccountDeletionDays, Groups: plan.Groups, Blockers: blockers}
	out.Delete = make([]struct {
		Space planSpaceResp `json:"space"`
		Bytes int64         `json:"bytes"`
	}, 0, len(plan.Recycle))
	for _, r := range plan.Recycle {
		out.Delete = append(out.Delete, struct {
			Space planSpaceResp `json:"space"`
			Bytes int64         `json:"bytes"`
		}{planSpaceOf(r), r.Bytes})
		out.Bytes += r.Bytes
	}
	out.Transfer = make([]struct {
		Space planSpaceResp  `json:"space"`
		To    recycleUserRef `json:"to"`
	}, 0, len(plan.Transfer))
	for _, t := range plan.Transfer {
		out.Transfer = append(out.Transfer, struct {
			Space planSpaceResp  `json:"space"`
			To    recycleUserRef `json:"to"`
		}{planSpaceOf(t.Space), recycleUserRef{t.To, t.ToUsername}})
	}
	out.Leave = make([]struct {
		Space planSpaceResp `json:"space"`
		Role  string        `json:"role"`
	}, 0, len(plan.Leave))
	for _, l := range plan.Leave {
		out.Leave = append(out.Leave, struct {
			Space planSpaceResp `json:"space"`
			Role  string        `json:"role"`
		}{planSpaceOf(l), l.Role})
	}
	out.Revoke.Tokens, out.Revoke.Grants, out.Revoke.Passkeys, out.Revoke.Identities, out.Revoke.Sessions =
		plan.Tokens, plan.Grants, plan.Passkeys, plan.Identity, plan.Sessions
	out.Revoke.Connections = s.revokedConnections(plan)
	writeJSON(c.w, http.StatusOK, out)
}

// postAccountDeletion is POST /api/account/deletion: {"mode": "scheduled"|"now", "confirm": "<username>"}. A
// high-risk route: the session is fresh (signed in or verified again within the window).
func (s *server) postAccountDeletion(c *call) {
	var req struct {
		Mode    string `json:"mode"`
		Confirm string `json:"confirm"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Mode != "scheduled" && req.Mode != "now" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Mode is scheduled or now.")
		return
	}
	ctx := c.r.Context()
	u, _, blockers, err := s.selfDeletionPlan(ctx, c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if req.Confirm != u.Username {
		writeError(c.w, http.StatusBadRequest, "confirm_mismatch", "Type your username to confirm the deletion.")
		return
	}
	if len(blockers) > 0 {
		writeJSON(c.w, http.StatusConflict, struct {
			Error    string        `json:"error"`
			Message  string        `json:"message"`
			Blockers []selfBlocker `json:"blockers"`
			Request  string        `json:"request,omitempty"`
		}{"deletion_blocked", "The account cannot be deleted yet: " + blockers[0].Message, blockers, localapi.RequestNumber(c.w)})
		return
	}
	now := s.now()
	due := now.Add(auth.AccountDeletionDays * 24 * time.Hour)
	if req.Mode == "now" {
		due = now
	}
	if err := store.ScheduleAccountDeletion(ctx, s.opt.Store.Q(), u.ID, now, due); err != nil {
		if errors.Is(err, store.ErrDeletionStarted) {
			writeError(c.w, http.StatusConflict, "conflict", "The deletion of the account is already being carried out.")
			return
		}
		s.fail(c.w, err)
		return
	}
	// Only a sign-in uses the account from here: every session ends (this one too), and so do its tokens and grants.
	s.revokeTokensAndGrants(ctx, u.ID, "the person asked for their account to be deleted")
	err = s.endApps(c, u.ID, "self")
	if err == nil {
		err = s.auth.SignOutEverywhere(ctx, u.ID, "")
	}
	if err != nil {
		// A session may still be open, and using it would not cancel the deletion: the request is withdrawn.
		if _, _, cerr := store.CancelAccountDeletion(context.WithoutCancel(ctx), s.opt.Store.Q(), u.ID); cerr != nil {
			s.log.Warn("could not withdraw a deletion of an account whose sessions did not end", "user", u.ID, "error", cerr)
		}
		s.fail(c.w, err)
		return
	}
	http.SetCookie(c.w, s.auth.ClearSessionCookie())
	s.audit(c, auth.AuditEvent{Kind: "account_deletion_scheduled", Actor: u.ID, User: u.ID, Username: u.Username, Tenant: store.DefaultTenantID,
		Detail: map[string]any{"mode": req.Mode, "due": rfc3339(due)}})
	answer := struct {
		Deletion struct {
			Mode string `json:"mode"`
			Due  string `json:"due"`
		} `json:"deletion"`
	}{}
	answer.Deletion.Mode, answer.Deletion.Due = req.Mode, rfc3339(due)
	if req.Mode == "now" {
		// Carried out at once, by the job; the hourly look takes it up should the job not be queued now.
		if err := s.queueAccountDeletion(ctx, u.ID, nil); err != nil {
			s.log.Warn("could not queue the deletion of an account; the hourly look carries it out", "user", u.ID, "error", err)
		}
		writeJSON(c.w, http.StatusAccepted, answer)
		return
	}
	if m, ok := s.auth.DeletionMailOf(ctx, *u, ""); ok {
		m.Kind, m.At, m.Days = mail.KindAccountDeletionScheduled, due, auth.AccountDeletionDays
		_ = s.auth.MailDeletion(ctx, m, nil)
	}
	writeJSON(c.w, http.StatusOK, answer)
}

// queueAccountDeletion queues the job that carries out the person's deletion, unless one is queued or running
// (its lock key); done, when not nil, gets its result.
func (s *server) queueAccountDeletion(ctx context.Context, userID string, done *(<-chan jobs.Result)) error {
	j := store.Job{ID: store.NewJobID(s.now()), TenantID: store.DefaultTenantID, Kind: accountDeleteKind, Subject: userID, LockKey: accountDeleteLock(userID)}
	_, ch, err := s.jobs.EnqueueWait(ctx, j, nil)
	if errors.Is(err, store.ErrJobLocked) {
		return nil
	}
	if err == nil && done != nil {
		*done = ch
	}
	return err
}

// accountDeletionRound carries out the deletions that are due, a batch at a time and one after the other (each a
// job it waits for), and says how many it ran. A job that fails leaves its row: the next round tries it
// again, and the last such failure is returned once all have run.
func (s *server) accountDeletionRound(ctx context.Context) (int, error) {
	if err := s.auth.HoldAppleDeletions(ctx); err != nil {
		return 0, err
	}
	ids, err := store.DueAccountDeletions(ctx, s.opt.Store.Q(), s.now(), accountDeletionBatch)
	if err != nil {
		return 0, err
	}
	n := 0
	var failed error // the last job's that did not finish
	for _, id := range ids {
		var done <-chan jobs.Result
		if err := s.queueAccountDeletion(ctx, id, &done); err != nil {
			return n, err
		}
		if done == nil {
			continue // its job is queued or running already
		}
		select {
		case r := <-done:
			if r.Err != nil {
				s.log.Warn("the deletion of an account did not finish; the next round tries it again", "user", id, "error", r.Err)
				failed = r.Err
			}
		case <-ctx.Done():
			return n, ctx.Err()
		}
		n++
	}
	return n, failed
}

// runAccountDeletions looks for deletions that are due at its start and then every accountDeletionEvery, until
// the handler closes.
//
// On a restored site they wait: the account may have been kept, by a sign-in, since
// the backup was made.
func (s *server) runAccountDeletions(ctx context.Context) {
	if !s.opt.Store.WaitReleased(ctx) {
		return
	}
	t := time.NewTicker(accountDeletionEvery)
	defer t.Stop()
	work := periodic.Of(s.opt.Store)
	work.Add(periodic.AccountDeletions, accountDeletionEvery, 0)
	for {
		if err := work.Run(ctx, periodic.AccountDeletions, func() error { _, err := s.accountDeletionRound(ctx); return err }); err != nil && ctx.Err() == nil {
			s.log.Warn("could not carry out the deletions of accounts that are due", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// accountDeleteJob runs the jobs of accountDeleteKind.
type accountDeleteJob struct{ s *server }

// accountDeleteClass: one deletion at a time on the server, apart from the settings' limits (it is rare, and
// waits for the purge of its recycle item, a job of the recycle class, which has no limit).
var accountDeleteClass = jobs.Class{Name: accountDeleteKind, Own: 1}

func (accountDeleteJob) Class() jobs.Class { return accountDeleteClass }

// Recover resumes: every step goes on from what the records say was done.
func (accountDeleteJob) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Resume }

func (k accountDeleteJob) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	p.Item("*")
	if err := k.s.carryOutAccountDeletion(ctx, j.Subject); err != nil {
		// Behind the other deletions that are due, and the person's again while the account is not disabled yet.
		return k.s.releaseAccountDeletion(ctx, j.Subject, err)
	}
	return nil
}

// carryOutAccountDeletion carries out the person's deletion if it is due. Each step is safe to run again: a run cut
// short, or one asked for twice, goes on from where the records say it was.
func (s *server) carryOutAccountDeletion(ctx context.Context, userID string) error {
	q := s.opt.Store.Q()
	d, err := store.GetAccountDeletion(ctx, q, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // canceled, or done
	}
	if err != nil {
		return err
	}
	now := s.now()
	if d.Due.After(now) {
		return nil
	}
	u, err := store.GetUser(ctx, q, store.AllTenants(), userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	// What the last mail needs, copied before the account's address goes; an attempt cut short kept its own. Who had
	// Apple only has no address that can be told.
	var mailOf store.AccountDeletion
	if u != nil && d.Cause == "" {
		if m, ok := s.auth.DeletionMailOf(ctx, *u, ""); ok {
			mailOf = store.AccountDeletion{MailTo: m.To, MailName: m.Name, MailUser: m.Username, MailLang: m.Lang}
		}
	}
	if ok, err := store.StartAccountDeletion(ctx, q, userID, now, mailOf); err != nil || !ok {
		return err // canceled by a sign-in meanwhile
	}
	if d, err = store.GetAccountDeletion(ctx, q, userID); err != nil {
		return err
	}
	last := auth.DeletionMail{To: d.MailTo, Name: d.MailName, Username: d.MailUser, Lang: d.MailLang, At: d.Due}
	item := ""
	if u != nil && d.Cause == store.DeletionByApple {
		// Once parts of the account may be gone it only goes on.
		p, _, err := store.PendingUserDeletion(ctx, q, userID)
		if err != nil {
			return s.releaseAccountDeletion(ctx, userID, err)
		}
		began := u.Disabled && p.Cause == d.Cause
		if u.Disabled && !began {
			// By an administrator: the person cannot cancel. Their days start again when they are enabled.
			return store.RestartAppleDeletion(ctx, q, userID, now)
		}
		if d.Blocked == store.DeletionOnHold && !began {
			// On hold until now: whether the sign-in works again is for the round to say (HoldAppleDeletions).
			return store.HoldAppleDeletion(ctx, q, userID, now)
		}
		if !began || !p.Sure {
			if err := s.appleStands(ctx, *d, began); err != nil {
				return s.appleDeletionStopped(ctx, userID, err)
			}
		}
	}
	if u != nil {
		plan, err := store.PlanUserDeletion(ctx, q, store.AllTenants(), userID, "", nil)
		if err != nil {
			return s.releaseAccountDeletion(ctx, userID, err)
		}
		blockers, err := s.selfBlockers(ctx, *u, plan)
		if err != nil {
			return s.releaseAccountDeletion(ctx, userID, err)
		}
		if len(blockers) > 0 {
			return s.blockAccountDeletion(ctx, *u, blockers[0].Reason, last)
		}
		if fn := s.accountDeletionHook.Load(); fn != nil && *fn != nil {
			(*fn)()
		}
		in := deleteUserIn{Self: true, Actor: *u, Reason: "deleted by the person"}
		if d.Cause != "" {
			in = deleteUserIn{Self: true, Cause: d.Cause, Reason: "Sign in with Apple was ended, the only way in",
				Still: func(ctx context.Context) error { return s.appleStands(ctx, *d, true) }}
		}
		res, err := s.deleteUser(ctx, in, userID)
		if err != nil {
			// A blocker that appeared after the check (another server, or a change meanwhile) is told as one.
			var heir *heirRequiredError
			var ae *auth.Error
			var stopped *appleStoppedError
			switch {
			case errors.As(err, &stopped):
				return s.appleDeletionStopped(ctx, userID, err)
			case errors.As(err, &heir):
				return s.blockAccountDeletion(ctx, *u, "needs_heir", last)
			case errors.As(err, &ae) && ae.Code == "last_admin":
				return s.blockAccountDeletion(ctx, *u, "last_admin", last)
			}
			return s.releaseAccountDeletion(ctx, userID, err)
		}
		item = res.Item.ID
	} else {
		// Deleted already: by an attempt cut short after its last step, or by an administrator meanwhile. The
		// person asked for their data to go, or ended their only way in: the item that holds them is purged.
		st, err := store.GetUserState(ctx, q, store.AllTenants(), userID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		item = st.Item // "" once purged
	}
	if item != "" {
		if _, err := s.spaces.PurgeItem(ctx, store.AllTenants(), item); errors.Is(err, spaces.ErrBusyItem) {
			// Its purge was cut short (a run of this job, or the recycle bin's own): it is finished now, as the
			// recycle bin's hourly look would; one that is still running is left to the next round.
			if err := s.spaces.FinishRecycle(ctx); err != nil {
				return err
			}
			if st, err := store.GetUserState(ctx, q, store.AllTenants(), userID); err != nil || st.Item != "" {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	last.Kind = mail.KindAccountDeleted
	return s.auth.MailDeletion(ctx, last, func(q store.Q) error { return store.FinishAccountDeletion(ctx, q, userID) })
}

// appleStoppedError: a deletion that Apple's notice caused is not carried out now.
type appleStoppedError struct{ verdict auth.AppleVerdict }

func (*appleStoppedError) Error() string {
	return "the deletion after the end of Sign in with Apple does not go on"
}

// appleStands says whether the deletion that Apple's notice caused goes on (an appleStoppedError when not); disabled:
// the attempt has disabled the account.
func (s *server) appleStands(ctx context.Context, d store.AccountDeletion, disabled bool) error {
	var at time.Time
	if disabled {
		at = d.Started
	}
	v, err := s.auth.AppleDeletionNow(ctx, d.UserID, d.Asked, at)
	if err == nil && v != auth.AppleStands {
		err = &appleStoppedError{v}
	}
	return err
}

// appleDeletionStopped ends an attempt that appleStands stopped: what it did is undone (it disabled the account at
// most), and the deletion is dropped or waits.
func (s *server) appleDeletionStopped(ctx context.Context, userID string, cause error) error {
	var stopped *appleStoppedError
	if !errors.As(cause, &stopped) {
		return s.releaseAccountDeletion(ctx, userID, cause)
	}
	ctx = context.WithoutCancel(ctx)
	q := s.opt.Store.Q()
	p, _, err := store.PendingUserDeletion(ctx, q, userID)
	if err != nil {
		return err
	}
	if p.Cause == store.DeletionByApple {
		off := false
		if _, err := s.auth.UpdateUser(ctx, store.User{}, authz.SubjectOf(true, nil), "", userID, auth.UserPatch{Disabled: &off}); err != nil {
			return err
		}
	}
	if stopped.verdict == auth.AppleOnHold {
		return store.HoldAppleDeletion(ctx, q, userID, s.now())
	}
	return s.auth.DropAppleDeletion(ctx, userID)
}

// blockAccountDeletion records that a due deletion was refused: it is tried again a day later, and the person
// is told once for each new reason (a sign-in, which they need to resolve it, cancels the deletion).
// releaseAccountDeletion answers an attempt that failed: it is tried again an hour later, behind the other deletions
// that are due. While the account is not yet disabled (the deletion's first step did not happen) it is the person's
// again: a sign-in cancels it, as before the attempt.
func (s *server) releaseAccountDeletion(ctx context.Context, userID string, cause error) error {
	ctx = context.WithoutCancel(ctx)
	q := s.opt.Store.Q()
	release := false
	if u, err := store.GetUser(ctx, q, store.AllTenants(), userID); err == nil && !u.Disabled {
		release = true
	}
	if err := store.PostponeAccountDeletion(ctx, q, userID, s.now().Add(accountDeletionEvery), release); err != nil {
		s.log.Warn("could not postpone a deletion of an account that failed", "user", userID, "error", err)
	}
	return cause
}

func (s *server) blockAccountDeletion(ctx context.Context, u store.User, reason string, m auth.DeletionMail) error {
	isNew, err := store.BlockAccountDeletion(ctx, s.opt.Store.Q(), u.ID, reason, s.now().Add(accountDeletionRetry))
	if err != nil || !isNew {
		return err
	}
	s.auth.AuditIn(ctx, auth.AuditEvent{Kind: "account_deletion_blocked", User: u.ID, Username: u.Username, Tenant: store.DefaultTenantID,
		Detail: map[string]any{"reason": reason}})
	m.Kind, m.What = mail.KindAccountDeletionBlocked, reason
	return s.auth.MailDeletion(ctx, m, nil)
}

// accountDeletionMarks are the due times and causes of the deletions of the people of a page of the administration's
// list, for a site administrator (an organisation's administrators manage memberships, not accounts).
func (s *server) accountDeletionMarks(ctx context.Context, rows []store.UserRow, wide bool) map[string]store.DeletionMark {
	if !wide || len(rows) == 0 {
		return nil
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	m, err := store.AccountDeletionsDue(ctx, s.opt.Store.Q(), ids)
	if err != nil {
		s.log.Warn("could not read the scheduled deletions of accounts", "error", err)
		return nil
	}
	return m
}
