package github

// An organisation's storage target (3.6): the GitHub organisation its spaces'
// repositories are made in, through the organisation's own installation of the
// site's App. This file verifies a target, keeps its state and follows what
// happens to its installation (docs/api.md, "The tenant's storage target").

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
)

// The reasons a target is refused when it is set (400 invalid).
const (
	// ReasonNotYours: the installation is not one this organisation connected.
	// Another organisation's, a person's and one that does not exist are the
	// same answer, so the route tells nothing about installations of others.
	ReasonNotYours        = "installation_not_yours"
	ReasonNotOrganization = "not_organization"
	// ReasonNotSite: the installation is not one the site may take (a tenant or a
	// person holds it, or it is not an installation of the site's App).
	ReasonNotSite = "not_site"
)

// WarnSelectedRepositories warns that the installation reaches only the
// repositories chosen for it: a repository made later is not in it unless
// GitHub adds it (the new space then waits for it).
const WarnSelectedRepositories = "repository_selection_selected"

// WarnNoAdministration warns that the site's installation may not delete
// repositories: what a purged space had is emptied, and an administrator deletes
// it on GitHub.
const WarnNoAdministration = "administration_missing"

// TargetChange is what happened to a tenant's target without a person's
// request: GitHub suspended, uninstalled or changed its installation, or the
// organisation installed the App again.
type TargetChange struct {
	Tenant       string
	Target       string
	Installation int64
	State        string
	Error        string
	// By says what caused it: "github" (an event), "disconnect" (the
	// installation was disconnected here) or "reinstall".
	By string
}

// SetOutboundGate sets how a check of a target is paid for: it is asked once
// for each check, with the tenant, and says whether the tenant's share of
// outgoing requests has one left.
func (s *Service) SetOutboundGate(f func(ctx context.Context, tenant string) bool) {
	s.h.mu.Lock()
	s.h.gate = f
	s.h.mu.Unlock()
}

// OnTargetChange registers what is told a target changed by itself.
func (s *Service) OnTargetChange(f func(ctx context.Context, c TargetChange)) {
	s.h.mu.Lock()
	s.h.onTarget = f
	s.h.mu.Unlock()
}

func (s *Service) targetChanged(ctx context.Context, t store.StorageTarget, by string) {
	s.h.mu.Lock()
	f := s.h.onTarget
	s.h.mu.Unlock()
	if f != nil {
		f(ctx, TargetChange{Tenant: t.Owner, Target: t.ID, Installation: t.InstallationID, State: t.State, Error: t.StateError, By: by})
	}
}

func (s *Service) takeOutbound(ctx context.Context, tenant string) bool {
	s.h.mu.Lock()
	f := s.h.gate
	s.h.mu.Unlock()
	return f == nil || f(ctx, tenant)
}

// TargetCheck is what verifying an installation for a target found.
type TargetCheck struct {
	Installation int64
	// Account and AccountID are the organisation, as GitHub says now.
	Account   string
	AccountID string
	// Error is "" when the installation can make repositories; else why not
	// (store.TargetSuspended and the others).
	Error    string
	Warnings []string
}

// State is the state the check gives a target.
func (c *TargetCheck) State() string {
	if c.Error != "" {
		return store.TargetBroken
	}
	return store.TargetOK
}

func (s *Service) reasonErr(reason, format string, a ...any) *connections.Error {
	e := s.errf(http.StatusBadRequest, CodeInvalid, format, a...)
	e.Reason = reason
	return e
}

// VerifyTarget checks that an installation can be a tenant's storage target,
// in this order: it is one of the tenant's own, on an organisation (else 400
// with a reason), and, asking GitHub, it is not suspended, it was granted
// "Repository creation" (or administration) and contents write, and a token that makes repositories can
// be had for it. A failure of the last two is a result (Error), not an error;
// an error is a refusal of the request, a share of outgoing requests that is
// spent (429) or GitHub that cannot be reached. Each check spends one request
// of the tenant's outbound share.
func (s *Service) VerifyTarget(ctx context.Context, tenant string, id int64) (*TargetCheck, error) {
	res, err := s.verifyTarget(ctx, tenant, id)
	s.mu.Lock()
	f := s.verifyHook
	s.mu.Unlock()
	if f != nil && err == nil {
		f()
	}
	return res, err
}

// SetVerifyHook sets a function called after each verification, before its
// result is used. For tests, which make something happen in that gap.
func (s *Service) SetVerifyHook(f func()) {
	s.mu.Lock()
	s.verifyHook = f
	s.mu.Unlock()
}

// SetTargetRetry sets how long a check of a target that could not run (the
// tenant's outbound share was spent, GitHub could not be reached) waits before
// it is tried again; a minute by default.
func (s *Service) SetTargetRetry(d time.Duration) {
	s.mu.Lock()
	s.retryEvery = d
	s.mu.Unlock()
}

// maxTargetRetries bounds the later tries of one check that could not run.
const maxTargetRetries = 5

// retryCheck tries a check of a target again later: the one a spent share or
// an unreachable GitHub refused is not dropped. A target that works by then,
// or is gone, ends it.
func (s *Service) retryCheck(id, by string, attempt int) {
	if attempt >= maxTargetRetries {
		return
	}
	s.mu.Lock()
	d := s.retryEvery
	s.mu.Unlock()
	if d <= 0 {
		d = time.Minute
	}
	time.AfterFunc(d, func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		t, err := store.GetStorageTarget(ctx, s.opt.Store.Q(), id)
		if err != nil || t.State == store.TargetOK {
			return
		}
		got, res, err := s.CheckTarget(ctx, t)
		if err != nil {
			s.retryCheck(id, by, attempt+1)
			return
		}
		s.targetChanged(ctx, *got, by)
		if res.Error == "" {
			s.restoreSpaces(ctx, *got)
			s.changed("")
		}
	})
}

func (s *Service) verifyTarget(ctx context.Context, tenant string, id int64) (*TargetCheck, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	in, err := store.GetGitHubInstallation(ctx, s.opt.Store.Q(), s.id, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && in.OwnerTenant != tenant) {
		return nil, s.reasonErr(ReasonNotYours, "That installation is not one of this organization's.")
	}
	if err != nil {
		return nil, err
	}
	if in.AccountType != "Organization" {
		return nil, s.reasonErr(ReasonNotOrganization, "A storage target is a GitHub organization: %s is a person's account.", in.Account)
	}
	return s.verifyInstalled(ctx, st, tenant, id, in.Account, strconv.FormatInt(in.AccountID, 10))
}

// VerifySiteTarget checks an installation for the site's storage organisation:
// an installation of the site's App on a GitHub organisation that the site holds
// (connected to the default tenant) or that nobody holds yet (claimed is then
// true: the caller connects it to the site in the transaction that records the
// target). One a tenant or a person holds, or that is not the App's, is refused
// (400 invalid, reason not_site), one on a person's account too (not_organization).
func (s *Service) VerifySiteTarget(ctx context.Context, id int64) (res *TargetCheck, claimed bool, err error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, false, err
	}
	notSite := func() error {
		return s.reasonErr(ReasonNotSite, "That installation is not the site's: the site's storage organization is an installation of the site's App on a GitHub organization that no tenant or person has connected.")
	}
	in, err := store.GetGitHubInstallation(ctx, s.opt.Store.Q(), s.id, id)
	switch {
	case err == nil:
		if in.OwnerTenant != store.DefaultTenantID {
			return nil, false, notSite()
		}
		if in.AccountType != "Organization" {
			return nil, false, s.reasonErr(ReasonNotOrganization, "A storage target is a GitHub organization: %s is a person's account.", in.Account)
		}
		res, err = s.verifyInstalled(ctx, st, store.DefaultTenantID, id, in.Account, strconv.FormatInt(in.AccountID, 10))
		return res, false, err
	case !errors.Is(err, store.ErrNotFound):
		return nil, false, err
	}
	// Nobody holds it: GitHub says whether it is the App's and what it is on.
	if !s.takeOutbound(ctx, store.DefaultTenantID) {
		e := s.errf(http.StatusTooManyRequests, CodeRateLimited, "The requests this server may make out this minute are used: try again in a moment.")
		e.RetryAfter = time.Minute
		return nil, false, e
	}
	live, err := st.app.Installation(ctx, id)
	switch {
	case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
		return nil, false, notSite()
	case githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err):
		return nil, false, s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
	case err != nil:
		return nil, false, s.wrap(err)
	}
	if live.Account.Type != "Organization" {
		return nil, false, s.reasonErr(ReasonNotOrganization, "A storage target is a GitHub organization: %s is a person's account.", live.Account.Login)
	}
	res, err = s.verifyInstalled(ctx, st, store.DefaultTenantID, id, live.Account.Login, strconv.FormatInt(live.Account.ID, 10))
	return res, true, err
}

// verifyInstalled is verifyTarget for an installation whose claim has been
// settled: the live checks.
func (s *Service) verifyInstalled(ctx context.Context, st *appState, tenant string, id int64, account, accountID string) (*TargetCheck, error) {
	if !s.takeOutbound(ctx, tenant) {
		e := s.errf(http.StatusTooManyRequests, CodeRateLimited, "This organization has used the requests it may make out this minute: try again in a moment.")
		e.RetryAfter = time.Minute
		return nil, e
	}
	res := &TargetCheck{Installation: id, Account: account, AccountID: accountID}
	live, err := st.app.Installation(ctx, id)
	switch {
	case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
		res.Error = store.TargetNotInstalled
		return res, nil
	case githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err):
		return nil, s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
	case err != nil:
		return nil, s.wrap(err)
	}
	if live.Account.ID != 0 {
		res.AccountID = strconv.FormatInt(live.Account.ID, 10)
	}
	if live.Account.Login != "" {
		res.Account = live.Account.Login // the organisation may have been renamed
	}
	switch {
	case live.Suspended():
		res.Error = store.TargetSuspended
		return res, nil
	case live.Account.Type != "" && live.Account.Type != "Organization":
		res.Error = store.TargetNotOrganization
		return res, nil
	case !hasPermission(live.Permissions, repoCreation, "write"):
		res.Error = store.TargetMissingPrefix + repoCreation
		return res, nil
	case !hasPermission(live.Permissions, "contents", "write"):
		res.Error = store.TargetMissingPrefix + "contents"
		return res, nil
	}
	if live.RepositorySelection == "selected" {
		res.Warnings = append(res.Warnings, WarnSelectedRepositories)
	}
	if tenant == store.DefaultTenantID && !hasPermission(live.Permissions, "administration", "write") {
		res.Warnings = append(res.Warnings, WarnNoAdministration) // only the site's target is the default tenant's
	}
	// What makes a repository: one request's token that creates them.
	if _, err := creationToken(ctx, st, id, nil); err != nil {
		switch {
		case githubapp.IsPermissionRefusal(err):
			res.Error = store.TargetMissingPrefix + repoCreation
			return res, nil
		case githubapp.IsStatus(err, http.StatusNotFound) && !limited(err):
			res.Error = store.TargetNotInstalled
			return res, nil
		case githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err):
			return nil, s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
		case githubapp.IsStatus(err, http.StatusForbidden, http.StatusUnprocessableEntity) && !limited(err):
			res.Error = store.TargetSuspended
			return res, nil
		}
		return nil, s.wrap(err)
	}
	return res, nil
}

// CheckTarget verifies a stored target again and records the result: its state
// and the organisation's login (a renamed organisation keeps its account id).
// It answers the target as it is now. A request refused or a GitHub that
// cannot be reached leaves it as it was.
func (s *Service) CheckTarget(ctx context.Context, t store.StorageTarget) (*store.StorageTarget, *TargetCheck, error) {
	res, err := s.VerifyTarget(ctx, t.Owner, t.InstallationID)
	var ce *connections.Error
	if errors.As(err, &ce) && (ce.Reason == ReasonNotYours || ce.Reason == ReasonNotOrganization) {
		res, err = &TargetCheck{Installation: t.InstallationID, Account: t.Namespace, AccountID: t.NamespaceID, Error: store.TargetNotInstalled}, nil
		if ce.Reason == ReasonNotOrganization {
			res.Error = store.TargetNotOrganization
		}
	}
	if err != nil {
		return nil, nil, err
	}
	if res.Error == "" && t.NamespaceID != "" && res.AccountID != t.NamespaceID {
		res.Error = store.TargetNotInstalled // the installation is on another account than the target's
	}
	if res.Error != "" {
		res.Account, res.AccountID = t.Namespace, t.NamespaceID
	}
	now := s.opt.Now()
	if err := store.RecordStorageTargetCheck(ctx, s.opt.Store.Q(), t.ID, res.State(), res.Error, res.Account, now); err != nil {
		return nil, nil, err
	}
	got, err := store.GetStorageTarget(ctx, s.opt.Store.Q(), t.ID)
	if err != nil {
		return nil, nil, err
	}
	return &got, res, nil
}

// targetEvent takes the installation events that change what a target can do:
// suspend, unsuspend and new_permissions_accepted. The tenants' targets on the
// installation are what they concern; none is no matter.
func (s *Service) targetEvent(ctx context.Context, action string, id int64) error {
	q := s.opt.Store.Q()
	if err := s.siteTargetEvent(ctx, action, id); err != nil {
		return err
	}
	targets, err := store.StorageTargetsOnInstallation(ctx, q, s.id, id)
	if err != nil || len(targets) == 0 {
		return err
	}
	now := s.opt.Now()
	switch action {
	case "suspend":
		for _, t := range targets {
			changed, err := store.BreakStorageTargets(ctx, q, s.id, t.Owner, id, store.TargetSuspended, now)
			if err != nil {
				return err
			}
			// Its spaces lose GitHub access at once, and keep their notes; the
			// claim stays (the installation is suspended, not gone).
			ids, err := store.MarkInstallationAccessLost(ctx, q, s.id, id, store.InstallOwner{TenantID: t.Owner}, suspendedMessage, s.tok.Require(), now)
			if err != nil {
				return err
			}
			s.lost(ids)
			if len(changed) > 0 {
				t.State, t.StateError = store.TargetBroken, store.TargetSuspended
				s.targetChanged(ctx, t, "github")
			}
		}
	case "unsuspend", "new_permissions_accepted":
		fixed := false
		for _, t := range targets {
			if t.State == store.TargetOK {
				continue
			}
			got, res, err := s.CheckTarget(ctx, t)
			if err != nil {
				s.log.Warn("could not check a storage target after GitHub's event", "action", action, "reason", reason(err))
				s.retryCheck(t.ID, "github", 0)
				continue
			}
			if res.Error == "" {
				fixed = true
				s.restoreSpaces(ctx, *got)
			}
			s.targetChanged(ctx, *got, "github")
		}
		if fixed {
			s.changed("") // its spaces that lost access are fetched again at once
		}
	}
	return nil
}

// siteTargetEvent is targetEvent for the site's storage organisation: a
// suspension breaks the target (so mode "site" is missing until it works), and
// an unsuspension or accepted permissions check it again. The site's installation
// is connected to the default tenant, so the check is made as its owner.
func (s *Service) siteTargetEvent(ctx context.Context, action string, id int64) error {
	q := s.opt.Store.Q()
	targets, err := store.SiteTargetsOnInstallation(ctx, q, s.id, id)
	if err != nil || len(targets) == 0 {
		return err
	}
	now := s.opt.Now()
	for _, t := range targets {
		switch action {
		case "suspend":
			changed, err := store.BreakStorageTargets(ctx, q, s.id, store.SiteOwner, id, store.TargetSuspended, now)
			if err != nil {
				return err
			}
			if len(changed) > 0 {
				t.State, t.StateError = store.TargetBroken, store.TargetSuspended
				s.targetChanged(ctx, t, "github")
			}
		case "unsuspend", "new_permissions_accepted":
			// What waits for an administrator to delete it may be the server's now.
			if err := store.WakeWaitingRepos(ctx, q, t.ID, now); err != nil {
				return err
			}
			if t.State == store.TargetOK {
				continue
			}
			check := t
			check.Owner = store.DefaultTenantID
			got, _, err := s.CheckTarget(ctx, check)
			if err != nil {
				s.log.Warn("could not check the site's storage target after GitHub's event", "action", action, "reason", reason(err))
				continue
			}
			s.targetChanged(ctx, *got, "github")
		}
	}
	return nil
}

// rebindTargets takes the tenant's broken targets on the organisation over to
// an installation it has just connected again, and checks them.
func (s *Service) rebindTargets(ctx context.Context, tenant string, acct githubapp.Account, id int64) {
	q := s.opt.Store.Q()
	ids, err := store.RebindStorageTargets(ctx, q, s.id, tenant, strconv.FormatInt(acct.ID, 10), id, s.opt.Now())
	if err != nil {
		s.log.Error("could not take a storage target over to a new installation", "error", err)
		return
	}
	for _, tid := range ids {
		t, err := store.GetStorageTarget(ctx, q, tid)
		if err != nil {
			continue
		}
		if got, res, err := s.CheckTarget(ctx, t); err == nil {
			t = *got
			if res.Error == "" {
				s.restoreSpaces(ctx, t)
			}
		} else {
			s.log.Warn("could not check a storage target after its installation came back", "reason", reason(err))
			s.retryCheck(tid, "reinstall", 0)
		}
		s.targetChanged(ctx, t, "reinstall")
	}
}

// suspendedMessage is what a space on a suspended installation says.
const suspendedMessage = "this space lost GitHub access: the installation it syncs through is suspended on GitHub; it works again when the installation is unsuspended"

// restoreSpaces gives the spaces of a target that works again the access they
// lost when its installation was suspended or went away.
func (s *Service) restoreSpaces(ctx context.Context, t store.StorageTarget) {
	if _, err := store.RestoreInstallationAccessLost(ctx, s.opt.Store.Q(), s.id, t.InstallationID, store.InstallOwner{TenantID: t.Owner}, s.opt.Now()); err != nil {
		s.log.Error("could not give a storage target's spaces their access back", "error", err)
	}
}

func (s *Service) lost(ids []string) {
	s.h.mu.Lock()
	f := s.h.onLost
	s.h.mu.Unlock()
	if f != nil && len(ids) > 0 {
		f(ids)
	}
}
