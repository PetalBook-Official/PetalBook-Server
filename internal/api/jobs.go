package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Jobs (docs/api.md, "Jobs"): every background action is a row of jobs, and one
// shape answers for each kind. What a person may follow is what their keys let
// them do: bulk actions with tenant.bulk.run, exports with tenant.data.export,
// the actions of the recycle bin with tenant.recycle.read.

type jobResp struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	// Action is a bulk job's action.
	Action     string             `json:"action,omitempty"`
	State      string             `json:"state"`
	Total      int64              `json:"total"`
	Done       int64              `json:"done"`
	BytesTotal int64              `json:"bytesTotal"`
	BytesDone  int64              `json:"bytesDone"`
	Failed     []store.JobFailure `json:"failed"`
	Error      string             `json:"error"`
	Created    string             `json:"created"`
	Updated    string             `json:"updated"`
	// Expires is when an export's file goes (null for any other job).
	Expires *string        `json:"expires"`
	MadeBy  recycleUserRef `json:"madeBy"`
	// Result is what the rebuild from the site's storage organisation made: the
	// spaces it made again, so they can be handed over.
	Result json.RawMessage `json:"result,omitempty"`
	// Step is where a job that names its steps is, Started when its last run
	// began, NotBefore when a waiting job goes on.
	Step      string `json:"step,omitempty"`
	Started   string `json:"started,omitempty"`
	NotBefore string `json:"notBefore,omitempty"`
	// Code says why a connection or a move of a space failed, and Retryable
	// that a connection may be tried again.
	Code      string `json:"code,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
	// StartAgain: that connection may be tried again without the earlier versions.
	StartAgain bool `json:"startAgain,omitempty"`
	// Address and Branch are the repository a connection is for, told to those
	// who manage the space's remote.
	Address string `json:"address,omitempty"`
	Branch  string `json:"branch,omitempty"`
	// SubjectName and Tenant are in the list only: the name of the space a job
	// works on, and, across organisations, whose job it is.
	SubjectName string      `json:"subjectName,omitempty"`
	Tenant      *dashTenant `json:"tenant,omitempty"`
}

func jobOf(j *store.Job) jobResp {
	f := j.Failed
	if f == nil {
		f = []store.JobFailure{}
	}
	out := jobResp{ID: j.ID, Kind: j.Kind, Subject: j.Subject, State: j.State, Total: j.Total, Done: j.Done, BytesTotal: j.BytesTotal, BytesDone: j.BytesDone,
		Failed: f, Error: j.Error, Created: rfc3339(j.Created), Updated: rfc3339(j.Updated), MadeBy: recycleUserRef{j.MadeBy, j.MadeByName}}
	if j.Kind == bulkKindName {
		out.Action = bulkParamsOf(j).Action
	}
	if j.Kind == store.JobSiteRebuild && len(j.Result) > 0 {
		out.Result = j.Result
	}
	out.Step = j.Step
	if !j.Started.IsZero() {
		out.Started = rfc3339(j.Started)
	}
	if j.State == store.JobQueued && !j.NotBefore.IsZero() {
		out.NotBefore = rfc3339(j.NotBefore)
	}
	if j.State == store.JobFailed && len(f) > 0 {
		switch j.Kind {
		case store.JobRemoteConnect:
			out.Code = f[len(f)-1].Code
			out.Retryable, out.StartAgain = spaces.ConnectRetryable(out.Code), f[len(f)-1].StartAgain
		case store.JobStorageOwn:
			out.Code = f[len(f)-1].Code
			out.Retryable = spaces.ConnectRetryable(out.Code)
		case store.JobStorageMove, spaces.MoveKind:
			out.Code = f[len(f)-1].Code
		}
	}
	if !j.Expires.IsZero() {
		e := rfc3339(j.Expires)
		out.Expires = &e
	}
	return out
}

// jobOf is the answer's form of a job for the caller: an export's progress is a site
// administrator's to see (the site's capacity), anyone else is told its state only.
func (c *call) jobOf(j *store.Job) jobResp {
	out := jobOf(j)
	if j.Kind == store.JobExport && !c.siteAdminView() {
		// A finished export keeps its final size: that is its size, not progress.
		out.Total, out.Done, out.BytesTotal = 0, 0, 0
		if j.State != store.JobDone {
			out.BytesDone = 0
		}
		if j.State == store.JobQueued || j.State == store.JobRunning {
			// While it is made, when it started and last moved are the site's too.
			out.Updated, out.Started = out.Created, ""
		}
	}
	return out
}

// jobKeyOf is the key that lets a person follow the jobs of a kind. The jobs of
// a personal space's item (its move, restore and purge) are site_only: a
// tenant's administrator never reaches them (spaces/recycle.go).
func jobKeyOf(kind string) authz.Key {
	switch kind {
	case store.JobExport:
		return authz.TenantDataExport
	case store.JobRecycleMove, store.JobRecycleRestore, store.JobRecyclePurge:
		return authz.TenantRecycleRead
	case store.JobAuditPurge:
		return authz.SiteAuditPurge
	case store.JobSiteRebuild:
		return authz.SiteStorageManage
	case store.JobTenantMerge:
		return authz.SiteTenantsManage
	case store.JobRemoteConnect:
		return authz.TenantSpacesManage
	case store.JobStorageOwn:
		// Site only, so no organization's administrator reaches one.
		return authz.TenantSpacesManage
	}
	return authz.TenantBulkRun
}

// jobKinds are the kinds a person may follow, in a list.
var jobKinds = []string{bulkKindName, store.JobExport, store.JobRecycleMove, store.JobRecycleRestore, store.JobRecyclePurge, store.JobAuditPurge, store.JobStorageMove, store.JobSiteRebuild, store.JobTenantMove, store.JobTenantMerge, store.JobRemoteConnect, store.JobStorageOwn}

func (s *server) adminGetJob(c *call) {
	j, err := s.jobs.Get(c.r.Context(), c.reach(), c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) && (c.can(authz.SiteAuditPurge) || c.can(authz.SiteStorageManage)) {
		// A purge and a rebuild of the site's storage organisation are the
		// site's jobs (no tenant sees them): whoever holds the key that starts
		// one follows it, whatever their own tenant.
		if j, err = s.jobs.Get(c.r.Context(), store.AllTenants(), c.r.PathValue("id")); err == nil &&
			!(j.Kind == store.JobAuditPurge && c.can(authz.SiteAuditPurge)) && !(j.Kind == store.JobSiteRebuild && c.can(authz.SiteStorageManage)) {
			err = store.ErrNotFound
		}
	}
	if err == nil && (j.Kind == store.JobAppleRevoke || !c.can(jobKeyOf(j.Kind))) { // nobody follows that one
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such job.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Job jobResp `json:"job"`
	}{c.jobOf(j)})
}

// nameJobs adds to a page of jobs the names of the spaces they work on (one
// query; a personal space's only for whoever may read such names) and, across
// organisations, whose they are (from memory).
func (s *server) nameJobs(c *call, sc store.Scope, rows []*store.Job, items []jobResp) error {
	var ids []string
	for _, j := range rows {
		if j.Subject != "" && (j.Kind == store.JobStorageMove || j.Kind == store.JobRemoteConnect || j.Kind == store.JobStorageOwn) {
			ids = append(ids, j.Subject)
		}
	}
	names, err := store.SpaceNames(c.r.Context(), s.opt.Store.Q(), sc, ids, c.can(authz.SiteSpacesPersonalMeta))
	if err != nil {
		return err
	}
	for i, j := range rows {
		if j.Kind == store.JobStorageMove || j.Kind == store.JobRemoteConnect || j.Kind == store.JobStorageOwn {
			items[i].SubjectName = names[j.Subject]
		}
		if sc.All() {
			if ref, ok := s.opt.Store.TenantRefOf(j.TenantID); ok {
				items[i].Tenant = &dashTenant{j.TenantID, ref.Name}
			}
		}
	}
	return nil
}

// adminListJobs is a page of the jobs the caller may follow, newest first:
// ?kind= and ?state= narrow it (trouble: what failed, or has items that did), ?cursor= continues it, ?tenant= narrows a site
// administrator's list to one tenant. A job that runs on this server is read
// from memory (its progress as it is now), the others from their rows.
func (s *server) adminListJobs(c *call) {
	q := c.r.URL.Query()
	limit := defaultAdminLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxAdminLimit {
			writeError(c.w, http.StatusBadRequest, "invalid", "Limit is a number from 1 to "+strconv.Itoa(maxAdminLimit)+".")
			return
		}
		limit = n
	}
	var kinds []string
	if k := q.Get("kind"); k != "" {
		known := false
		for _, kk := range jobKinds {
			known = known || kk == k
		}
		if !known {
			writeError(c.w, http.StatusBadRequest, "invalid", "Kind is bulk, export, recycle.move, recycle.restore, recycle.purge, audit.purge, storage.move, storage.rebuild, tenant.move, tenant.merge, remote.connect or storage.own.")
			return
		}
		kinds = []string{k}
	} else {
		for _, k := range jobKinds {
			if c.can(jobKeyOf(k)) {
				kinds = append(kinds, k)
			}
		}
	}
	if len(kinds) == 1 && !c.can(jobKeyOf(kinds[0])) {
		kinds = nil
	}
	state := q.Get("state")
	switch state {
	case "", store.JobQueued, store.JobRunning, store.JobDone, store.JobFailed, store.JobInterrupted, store.JobCancelled, store.JobTrouble:
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "State is queued, running, done, failed, interrupted, cancelled or trouble.")
		return
	}
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	// The purges are the site's: a holder of site.audit.purge who is not a site
	// administrator reads them across tenants, when they ask for that kind or
	// it is all they may follow.
	if !sc.All() && len(kinds) > 0 && c.can(authz.SiteAuditPurge) && (q.Get("kind") == store.JobAuditPurge || (len(kinds) == 1 && kinds[0] == store.JobAuditPurge)) {
		sc = store.AllTenants()
	}
	var rows []*store.Job
	var next string
	if len(kinds) > 0 {
		var err error
		rows, next, err = store.ListJobs(c.r.Context(), s.opt.Store.Q(), sc, store.JobFilter{Kinds: kinds, State: state, After: q.Get("cursor"), Limit: limit})
		if errors.Is(err, store.ErrBadCursor) {
			writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
			return
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
	}
	items := make([]jobResp, len(rows))
	for i, j := range rows {
		if j.State == store.JobRunning {
			// Running here: the progress in memory is ahead of the row.
			if live, err := s.jobs.Get(c.r.Context(), sc, j.ID); err == nil {
				j = live
			}
		}
		items[i] = c.jobOf(j)
	}
	if err := s.nameJobs(c, sc, rows, items); err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []jobResp `json:"items"`
		Next  string    `json:"next"`
	}{items, next})
}

// jobLimit is a limit of the jobs runner as the settings have it now (the
// settings cache, no query once warm): the default when it cannot be read.
func (s *server) jobLimit(tenant, key string, def int) int {
	e, err := s.settings.Get(context.Background(), tenant, key)
	if err != nil {
		return def
	}
	if n, ok := e.Value.(int64); ok && n > 0 {
		return int(n)
	}
	return def
}
