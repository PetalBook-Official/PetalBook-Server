package spaces

// Connecting a space is a job: it goes on without the request and after a
// restart, and waits for a remote that cannot be reached for a while. A run
// takes it from where the remote's tip and the job's checkpoint say it was.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// The codes of a connection that failed.
const (
	codeRemoteUnavailable = "remote_unavailable"
	codeStalled           = "stalled"
	codeHistoryIncomplete = "history_incomplete"
	codeInternalFailure   = "internal"
	codeRemoteRefused     = "remote_refused"
	codeRemoteChanged     = "remote_changed"
	codeSpaceChanged      = "space_changed"
	codeRepoInUse         = "repo_in_use"
	codeNoRight           = "forbidden"
	codeSpaceGone         = "space_gone"
	codeNoRoom            = "insufficient_storage"
)

// ConnectRetryable reports whether a connection that failed with the code may
// be started again with what was given.
func ConnectRetryable(code string) bool {
	switch code {
	case codeRemoteUnavailable, codeStalled, codeHistoryIncomplete, codeInternalFailure, codeNoRoom:
		return true
	}
	return false
}

// ConnectError is why a connection failed: a fixed sentence with a code, which
// is what the job keeps. The error that caused it is under it.
type ConnectError struct {
	Code, Message string
	Err           error
}

func (e *ConnectError) Error() string { return e.Message }
func (e *ConnectError) Unwrap() error { return e.Err }

var (
	// ErrNoConnect: the space has no connection job (404 no_connect).
	ErrNoConnect = errors.New("the space has no connection job")
	// ErrCredentialNeeded: the token of the failed connection is kept no longer
	// (409 credential_needed).
	ErrCredentialNeeded = errors.New("enter the credential again")
)

// finalError is a failure that no later try may follow.
type finalError struct{ error }

func (e finalError) Unwrap() error { return e.error }

// connectParams is what a connection was asked for; the token is not in it.
type connectParams struct {
	URL      string `json:"url"`
	Branch   string `json:"branch"`
	CredType string `json:"credType"`
	Username string `json:"username,omitempty"`
	Provider string `json:"provider,omitempty"`
	Via      string `json:"via,omitempty"`
	Tenant   string `json:"tenant"`
	RepoID   int64  `json:"repoId,omitempty"`
	// Assets is the attachment repository the space gets with it.
	Assets *connectAssets `json:"assets,omitempty"`
	// Followed says what the space's remote row held when the connection was
	// asked for (followedHash).
	Followed   string `json:"followed"`
	StartAgain bool   `json:"startAgain,omitempty"`
	// Begun and BegunNext are the commits (connectCheckpoint) an earlier connection
	// to that repository began again with, before it failed.
	Begun     string `json:"begun,omitempty"`
	BegunNext string `json:"begunNext,omitempty"`
}

func (p connectParams) request(userID string) ConnectRequest {
	return ConnectRequest{URL: p.URL, Branch: p.Branch, CredType: p.CredType, Username: p.Username, Provider: p.Provider, Via: p.Via, UserID: userID, StartAgain: p.StartAgain}
}

// ConnectAddress is the address and branch a connection's job is for.
func ConnectAddress(j *store.Job) (address, branch string) {
	var p connectParams
	_ = json.Unmarshal(j.Params, &p)
	return p.URL, p.Branch
}

// connectCheckpoint is where a run was, kept as the job's result.
type connectCheckpoint struct {
	Pushing string `json:"pushing,omitempty"` // the commit sent last
	// What will have been sent once Pushing has landed.
	PushingPieces int64  `json:"pushingPieces,omitempty"`
	PushingSent   int64  `json:"pushingSent,omitempty"`
	Landed        string `json:"landed,omitempty"`  // the commit the repository was last seen to take
	Missing       int    `json:"missing,omitempty"` // old versions the clone lacked
	// What has been sent in all runs, and what that makes with what was left.
	Sent        int64 `json:"sent,omitempty"`
	Bytes       int64 `json:"bytes,omitempty"`
	Pieces      int64 `json:"pieces,omitempty"`
	PiecesTotal int64 `json:"piecesTotal,omitempty"`
	Switching   bool  `json:"switching,omitempty"`
	// Begun is the first commit of the new history of a space that begins again.
	Begun string `json:"begun,omitempty"`
	// BegunNext is the commit on top of it that was about to go.
	BegunNext string `json:"begunNext,omitempty"`
}

// followedHash is what sameFollowed compares, as one value that outlives a
// restart; "" for no row.
func followedHash(r *store.Remote) string {
	if r == nil {
		return ""
	}
	b, _ := json.Marshal([]any{r.URL, r.Branch, r.CredType, r.Username, r.TokenEnc, r.PrivKeyEnc, r.PubKey, r.Provider,
		r.Via, r.InstallationID, r.RepoID, r.CredUserID, r.TargetID})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// StartConnect checks what can be answered at once and adds the job that
// connects the space. The channel gets the job's end.
func (m *Manager) StartConnect(ctx context.Context, h *Handle, req ConnectRequest) (*store.Job, <-chan jobs.Result, error) {
	if m.single != nil {
		return nil, nil, ErrNotFound
	}
	box, err := m.box()
	if err != nil {
		return nil, nil, err
	}
	id := h.Info.ID
	// Asked before anything is written: a new SSH key would go into the row.
	if err := m.refuseWhileMoving(id); err != nil {
		return nil, nil, err
	}
	p, err := m.prepareConnect(ctx, h, req, box)
	if err != nil {
		return nil, nil, err
	}
	params, err := json.Marshal(p.params)
	if err != nil {
		return nil, nil, err
	}
	now := m.opt.Now()
	attempt := store.RemoteAttempt{SpaceID: id, JobID: store.NewJobID(now), Created: now}
	if req.CredType == CredToken && req.Token != "" {
		attempt.TokenEnc = p.token
	}
	job, done, err := m.runner().EnqueueWait(ctx, store.Job{ID: attempt.JobID, TenantID: p.params.Tenant, Kind: store.JobRemoteConnect, Subject: id,
		LockKey: spaceLock(id), MadeBy: req.UserID, MadeByName: p.name, SiteOnly: p.personal, Params: params},
		func(q store.Q) error { return store.PutRemoteAttempt(ctx, q, attempt) })
	if errors.Is(err, store.ErrJobLocked) {
		err = fmt.Errorf("%w: another job is changing where the space's files are kept", ErrMoveBusy)
	}
	return job, done, err
}

// preparedConnect is a connection that has been checked and not yet made.
type preparedConnect struct {
	params   connectParams
	token    string // the sealed token the request gave
	name     string // of the person who asks
	personal bool
}

// prepareConnect refuses what can be refused at once, makes the repositories the
// request asks for, and says what the connection is to do.
func (m *Manager) prepareConnect(ctx context.Context, h *Handle, req ConnectRequest, box sealer) (*preparedConnect, error) {
	id, q := h.Info.ID, m.opt.Store.Q()
	sp, err := store.GetSpace(ctx, q, store.AllTenants(), id) // the space the caller has open, by id
	if err != nil {
		return nil, err
	}
	name := ""
	if req.UserID != "" {
		ok, err := m.manages(ctx, req.UserID, id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrForbidden // the right was lost since the space was opened
		}
		u, err := store.GetUser(ctx, q, store.AllTenants(), req.UserID) // the caller, by id
		if err != nil {
			return nil, err
		}
		name = u.Name
	}
	// Before a repository is made or anything is sent.
	if err := m.checkConnectLimit(ctx, h, sp, req); err != nil {
		return nil, err
	}
	if req.Create != nil {
		if err := m.makeOwnRepo(ctx, sp, &req); err != nil {
			return nil, err
		}
	}
	// A repository that was renamed is followed first: what it holds goes along.
	if h.Space != nil {
		m.readdress(ctx, id, h.Space)
	}
	to, err := m.connectTarget(ctx, id, req)
	if err != nil {
		return nil, err
	}
	ask, err := m.askAttachments(ctx, sp, req)
	if err != nil {
		return nil, err
	}
	// No wait for the lock of its remotes, which may be held for minutes: the job's
	// run asks all of this again under it.
	a, err := m.connectAttempt(ctx, id, req, to, box)
	if err != nil {
		return nil, err
	}
	if req.repoID != 0 && req.repoID != to.repoID() {
		return nil, connectConflict("the repository at that address changed meanwhile")
	}
	// The last thing that can be refused, and the only one that makes something.
	assets := req.assets
	if assets == nil {
		if assets, err = m.haveAttachments(ctx, sp, ask, req, a.row); err != nil {
			return nil, err
		}
	}
	cp := connectParams{Assets: assets, URL: to.remote.URL, Branch: to.branch, CredType: req.CredType, Username: req.Username,
		Provider: req.Provider, Via: req.Via, Tenant: sp.TenantID, RepoID: to.repoID(), Followed: followedHash(a.stored), StartAgain: req.StartAgain}
	if err := m.begunBefore(ctx, id, &cp); err != nil {
		return nil, err
	}
	return &preparedConnect{params: cp, token: a.row.TokenEnc, name: name, personal: sp.Personal}, nil
}

// checkConnectLimit is checkPushLimit for a connection of the space: its history goes to
// the repository, and with it the attachments that follow by themselves. A connection
// anew of the repository the space follows sends nothing it does not have.
func (m *Manager) checkConnectLimit(ctx context.Context, h *Handle, sp *store.SpaceInfo, req ConnectRequest) error {
	provider := ""
	if req.Create != nil {
		provider, req.CredType = req.Provider, CredConnection
	} else {
		if req.CredType == CredConnection {
			provider = req.Provider
		}
		row, err := store.GetRemote(ctx, m.opt.Store.Q(), sp.ID, store.RoleContent)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil && row.Connected() && store.NormRepoURL(row.URL) == store.NormRepoURL(req.URL) {
			return nil
		}
	}
	// What cannot be asked is refused further on, in its own words.
	ask, err := m.askAttachments(ctx, sp, req)
	kept := err == nil && (ask.want != nil || req.assets != nil)
	return m.checkPushLimit(ctx, h, provider, req.URL, kept)
}

// begunBefore takes over how far the space's last connection got with beginning
// again in the same repository: what is there is the space's own then.
func (m *Manager) begunBefore(ctx context.Context, id string, p *connectParams) error {
	if !p.StartAgain {
		return nil
	}
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobRemoteConnect, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var before connectParams
	var cp connectCheckpoint
	if err := json.Unmarshal(j.Params, &before); err != nil {
		return err
	}
	_ = json.Unmarshal(j.Result, &cp)
	if before.URL != p.URL || before.Branch != p.Branch || before.RepoID != p.RepoID {
		return nil
	}
	if p.Begun, p.BegunNext = cp.Begun, cp.BegunNext; p.Begun == "" {
		p.Begun, p.BegunNext = before.Begun, before.BegunNext
	}
	return nil
}

// ConnectOutcome is a connection's end as the one who waited for it is told:
// the error under the job's sentence.
func (m *Manager) ConnectOutcome(ctx context.Context, res jobs.Result) (*RemoteView, error) {
	if res.Job != nil && res.Job.State == store.JobCancelled {
		return nil, m.cancelledWhy(ctx, res.Job.Subject)
	}
	if res.Err != nil {
		var ce *ConnectError
		if errors.As(res.Err, &ce) && ce.Err != nil {
			return nil, ce.Err
		}
		return nil, res.Err
	}
	v, _ := res.Value.(*RemoteView)
	return v, nil
}

// cancelledWhy says why a space's connection was cancelled.
func (m *Manager) cancelledWhy(ctx context.Context, id string) error {
	row, err := store.GetAdminSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // the space the job was for, by id
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	off := m.disabled[id]
	m.mu.Unlock()
	if off || row.Disabled {
		return ErrDisabled
	}
	return connectConflict("the connection was cancelled")
}

// Manages reports whether the person manages the space as a member of it.
func (m *Manager) Manages(ctx context.Context, userID, id string) (bool, error) {
	return m.manages(ctx, userID, id)
}

// ConnectJob is the space's latest connection, as it is now.
func (m *Manager) ConnectJob(ctx context.Context, id string) (*store.Job, error) {
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobRemoteConnect, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNoConnect
	}
	if err != nil || j.State != store.JobRunning {
		return j, err
	}
	// The progress in memory is ahead of the row.
	return m.runner().Get(ctx, store.AllTenants(), j.ID)
}

// RetryConnect starts the space's failed connection again with what was given,
// for the person who asked for it. startAgain is ConnectRequest.StartAgain.
func (m *Manager) RetryConnect(ctx context.Context, h *Handle, userID string, startAgain bool) (*store.Job, <-chan jobs.Result, error) {
	id := h.Info.ID
	j, err := m.ConnectJob(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if j.MadeBy != userID {
		return nil, nil, ErrForbidden
	}
	if j.State != store.JobFailed || len(j.Failed) == 0 || !ConnectRetryable(j.Failed[len(j.Failed)-1].Code) {
		return nil, nil, connectConflict("its last connection cannot be tried again")
	}
	var params connectParams
	if err := json.Unmarshal(j.Params, &params); err != nil {
		return nil, nil, err
	}
	req := params.request(userID)
	req.StartAgain = req.StartAgain || startAgain
	req.repoID = params.RepoID // not one made anew under the same name
	req.assets = params.Assets
	if on, err := m.onDisk(ctx, id); err != nil {
		return nil, nil, err
	} else if on && req.assets == nil {
		req.Attachments = &ConnectAttachments{Stay: true} // as that connection was asked for
	}
	if params.CredType == CredToken {
		a, err := store.GetRemoteAttempt(ctx, m.opt.Store.Q(), id)
		if errors.Is(err, store.ErrNotFound) || err == nil && (a.JobID != j.ID || m.opt.Now().Sub(a.Created) > store.RemoteAttemptKeep) {
			return nil, nil, ErrCredentialNeeded
		}
		if err != nil {
			return nil, nil, err
		}
		if req.Token, err = m.openToken(id, a.TokenEnc); err != nil {
			return nil, nil, err
		}
	}
	return m.StartConnect(ctx, h, req)
}

func (m *Manager) openToken(id, enc string) (string, error) {
	if enc == "" {
		return "", nil // the token the space had already
	}
	box, err := m.box()
	if err != nil {
		return "", err
	}
	b, err := box.Open(id, "token", enc)
	return string(b), err
}

// cancelConnect ends the space's connection, if one is queued or running (with
// runningOnly, only one that runs, and so holds the space): the space is going
// away from whoever asked for it.
func (m *Manager) cancelConnect(ctx context.Context, id string, runningOnly bool) {
	if m.single != nil {
		return
	}
	m.cancelOwnMove(ctx, id, runningOnly)
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobRemoteConnect, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (store.JobEnded(j.State) || runningOnly && j.State != store.JobRunning) {
		return
	}
	if err == nil {
		err = m.runner().Cancel(ctx, store.AllTenants(), j.ID)
	}
	if err != nil && !errors.Is(err, jobs.ErrEnded) && !errors.Is(err, store.ErrNotFound) {
		m.log.Warn("could not cancel the connection of a space", "space", id, "error", err)
	}
}

// connectKind runs the connections on the jobs runner.
type connectKind struct{ m *Manager }

func (connectKind) Class() jobs.Class { return jobs.Connect }

// Turn: each person's connections go in turn with those of the others.
func (connectKind) Turn(j *store.Job) string { return j.MadeBy }

func (connectKind) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Resume }

func (k connectKind) Ended(ctx context.Context, j *store.Job) {
	k.over(ctx, j)
	if j.State == store.JobDone {
		k.m.startPendingMove(ctx, j.Subject, j.MadeBy, j.MadeByName)
	}
}

// EndedInQueue: a connection cancelled while it waited ends like one cancelled
// while it ran.
func (k connectKind) EndedInQueue(ctx context.Context, j *store.Job) { k.over(ctx, j) }

// over removes what a connection kept for its runs. The token of one that
// failed stays only while another try can use it.
func (k connectKind) over(ctx context.Context, j *store.Job) {
	var params connectParams
	_ = json.Unmarshal(j.Params, &params)
	k.m.settleHostKeys(ctx, j.Subject, params, j.State == store.JobDone)
	os.Remove(k.m.knownHosts(j.Subject) + ".new")
	if j.State == store.JobFailed && len(j.Failed) > 0 && ConnectRetryable(j.Failed[len(j.Failed)-1].Code) {
		return
	}
	if err := store.DeleteRemoteAttempt(ctx, k.m.opt.Store.Q(), j.Subject, j.ID); err != nil {
		k.m.log.Warn("could not forget the credential of a connection", "space", j.Subject, "error", err)
	}
}

// settleHostKeys deals with the host key a switch set aside (finishConnect): it
// is dropped once the space follows the new remote, and put back otherwise.
func (m *Manager) settleHostKeys(ctx context.Context, id string, params connectParams, done bool) {
	kh := m.knownHosts(id)
	if _, err := os.Stat(kh + ".old"); err != nil {
		return
	}
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if done || err == nil && row.Connected() && row.URL == params.URL && followedHash(row) != params.Followed {
		os.Remove(kh + ".old")
		return
	}
	if err := os.Rename(kh+".old", kh); err != nil {
		m.log.Warn("could not put back the host key of a space's remote", "space", id, "error", err)
	}
}

func (k connectKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	m := k.m
	r := &connectRun{m: m, j: j, p: p, id: j.Subject}
	if err := json.Unmarshal(j.Params, &r.params); err != nil {
		return err
	}
	_ = json.Unmarshal(j.Result, &r.cp)
	r.sentBefore, r.piecesBefore = r.cp.Sent, r.cp.Pieces
	if r.cp.Begun == "" && r.params.Begun != "" {
		r.cp.Begun, r.cp.BegunNext, r.taken = r.params.Begun, r.params.BegunNext, true
	}

	actx, cancel := context.WithTimeout(ctx, m.opt.ConnectDeadline)
	defer cancel()
	v, err := r.connect(actx)
	if err != nil {
		// Until a later run the space follows what it did, with its host key.
		m.settleHostKeys(context.WithoutCancel(ctx), r.id, r.params, false)
	}
	if err == nil {
		p.Return(v)
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	fail := connectFailure(err)
	m.log.Warn("connecting a space failed", "space", r.id, "attempt", j.Attempt, "code", fail.Code, "error", gitstore.Scrub(err.Error()))
	// The first run, with nothing sent yet, answers the person who waits.
	if (j.Attempt > 1 || r.cp.Landed != "" || r.cp.Begun != "") && transientConnect(actx, err) {
		if later, ok := tryAgain(p.Now(), j, r.advanced, err, fail); ok {
			return later
		}
		fail = &ConnectError{Code: codeStalled, Message: stalledMessage, Err: err}
	}
	var hie *HistoryIncompleteError
	p.Fail(store.JobFailure{ID: r.id, Error: fail.Message, Code: fail.Code, StartAgain: errors.As(err, &hie) && hie.StartAgain})
	return fail
}

const stalledMessage = "The connection made no progress in several tries, so it was given up."

// transientConnect reports whether another try may get past the error: the
// network, the deadline of the run, or something else that holds the space.
func transientConnect(ctx context.Context, err error) bool {
	var final finalError
	if errors.As(err, &final) {
		return false
	}
	return errors.Is(ctx.Err(), context.DeadlineExceeded) || networkAway(err) || errors.Is(err, ErrMoveBusy) || errors.Is(err, ErrBusy)
}

// connectFailure is what a job says of an error: nothing of what Git or a
// platform said, and no name of a page.
func connectFailure(err error) *ConnectError {
	var (
		done *ConnectError
		hie  *HistoryIncompleteError
		riu  *RepoInUseError
		ce   *connections.Error
		ue   *space.UnavailableError
		host *gitstore.HostError
		url  *gitstore.URLError
		req  *RequiredError
		part *PartialUnsupportedError
	)
	of := func(code, message string) *ConnectError { return &ConnectError{Code: code, Message: message, Err: err} }
	kind := netKind(err)
	switch {
	case errors.As(err, &done):
		return done
	case errors.As(err, &hie):
		return of(codeHistoryIncomplete, fmt.Sprintf("Old versions of files are not on the server and could not be fetched (%d missing), so the space was not connected.", hie.Missing))
	case errors.As(err, &riu):
		return of(codeRepoInUse, "Another space uses that repository.")
	case errors.Is(err, space.ErrDiverged):
		return of(codeBothHaveContent, "The space and the repository both have content of their own.")
	case errors.Is(err, errWroteMeanwhile):
		return of(codeRemoteChanged, "Somebody else wrote to the repository; their commits are as they were.")
	case errors.Is(err, ErrConnectConflict):
		return of(codeSpaceChanged, "The space or its remote changed while it was being connected.")
	case errors.Is(err, ErrForbidden):
		return of(codeNoRight, "The person who asked may no longer connect the space.")
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrDisabled), errors.Is(err, store.ErrNotFound):
		return of(codeSpaceGone, "The space was deleted or disabled.")
	case kind == gitstore.KindRejected, kind == gitstore.KindAuth, kind == gitstore.KindHostKey:
		return of(codeRemoteRefused, "The repository refused the credential or the push.")
	case errors.As(err, &ce) && ce.Code != connections.CodeUnavailable && ce.Code != connections.CodeRateLimited && ce.Code != connections.CodeInternal:
		return of(codeConnectionRefused, "The platform refused the connection.")
	case errors.As(err, &part):
		return of(codeConnectionNotAllowed, part.Error())
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrTargetBound), errors.As(err, &host), errors.As(err, &url), errors.As(err, &req):
		return of(codeConnectionNotAllowed, "A rule of the server refuses this connection.")
	case kind == gitstore.KindOffline, ce != nil, errors.As(err, &ue), errors.Is(err, context.DeadlineExceeded):
		return of(codeRemoteUnavailable, "The repository could not be reached.")
	}
	return of(codeInternalFailure, "The server could not connect the space.")
}

// connectRun is one run of a connection's job.
type connectRun struct {
	m        *Manager
	j        *store.Job
	p        *jobs.Progress
	id       string
	params   connectParams
	cp       connectCheckpoint
	advanced bool
	// taken: cp.Begun is an earlier connection's.
	taken bool
	// What the runs before this one had sent.
	sentBefore, piecesBefore int64
	// save and report stand for the job's own checkpoint and progress when the
	// connection is a part of another job.
	save   func(connectCheckpoint) error
	report func(step string, done, total, bytesDone, bytesTotal int64)
}

func (r *connectRun) checkpoint() error {
	if r.save != nil {
		return r.save(r.cp)
	}
	return r.p.Checkpoint(r.cp)
}

func (r *connectRun) at(step string) {
	if r.report != nil {
		r.report(step, r.cp.Pieces, r.cp.PiecesTotal, r.cp.Sent, r.cp.Bytes)
		return
	}
	r.p.At(step, r.cp.Pieces, r.cp.PiecesTotal, r.cp.Sent, r.cp.Bytes)
}

// pushing records the commit about to go, before it goes.
func (r *connectRun) pushing(commit string, pieces, bytes int64) error {
	r.cp.Pushing = commit
	r.cp.PushingPieces, r.cp.PushingSent = r.piecesBefore+pieces, r.sentBefore+bytes
	return r.checkpoint()
}

// Advanced and At are what a push in pieces reports to (pushReport).
func (r *connectRun) Advanced() {
	r.advanced = true
	r.p.Advanced()
}

func (r *connectRun) At(step string, done, total, bytesDone, bytesTotal int64) {
	r.cp.Landed = r.cp.Pushing
	// What is left is cut anew by each run: a total never falls for it.
	r.cp.Pieces, r.cp.PiecesTotal = r.piecesBefore+done, max(r.cp.PiecesTotal, r.piecesBefore+total)
	r.cp.Sent, r.cp.Bytes = r.sentBefore+bytesDone, max(r.cp.Bytes, r.sentBefore+bytesTotal)
	if err := r.checkpoint(); err != nil {
		r.m.log.Warn("could not record how far a connection is", "space", r.id, "error", err)
	}
	r.at(step)
}

// progressed looks for what an earlier run did beyond what it recorded: a
// commit the repository took, or old versions fetched.
func (r *connectRun) progressed(ctx context.Context, sp *space.Space, tip string) error {
	root, _ := r.m.paths(r.id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: r.m.opt.RemoteRunner, AllowUnsafe: r.m.opt.RemotePolicy.AllowUnsafe})
	if tip != "" && tip != r.cp.Landed && r.cp.Pushing != "" {
		ours, err := repo.IsAncestor(ctx, tip, r.cp.Pushing)
		if err == nil && ours && r.cp.Landed != "" {
			ours, err = repo.IsAncestor(ctx, r.cp.Landed, tip)
		}
		// A tip the clone does not know is somebody else's: the push says so.
		if err == nil && ours {
			r.cp.Landed = tip
			// Its report was lost: what was recorded before the push counts.
			if tip == r.cp.Pushing && r.cp.PushingPieces > r.cp.Pieces {
				r.cp.Pieces, r.cp.Sent = r.cp.PushingPieces, r.cp.PushingSent
				r.cp.PiecesTotal, r.cp.Bytes = max(r.cp.PiecesTotal, r.cp.Pieces), max(r.cp.Bytes, r.cp.Sent)
				r.piecesBefore, r.sentBefore = r.cp.Pieces, r.cp.Sent
			}
			r.Advanced()
		}
	}
	if r.cp.Missing > 0 {
		n := 0
		if sp.Partial() {
			missing, err := repo.MissingAll(ctx)
			if err != nil {
				return err
			}
			n = len(missing)
		}
		if n < r.cp.Missing {
			r.cp.Missing = n
			r.Advanced()
		}
	}
	return r.checkpoint()
}

// connect does what is left of the connection and switches the space.
func (r *connectRun) connect(ctx context.Context) (*RemoteView, error) {
	m, id := r.m, r.id
	box, err := m.box()
	if err != nil {
		return nil, err
	}
	req := r.params.request(r.j.MadeBy)
	a, err := store.GetRemoteAttempt(ctx, m.opt.Store.Q(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err == nil && a.JobID == r.j.ID {
		if req.Token, err = m.openToken(id, a.TokenEnc); err != nil {
			return nil, err
		}
	}
	if view, err := r.switched(ctx); view != nil || err != nil {
		return view, err
	}
	r.at("check")
	if err := m.moveHook(ctx, id, "connect:check"); err != nil {
		return nil, err
	}
	h := &Handle{Info: Info{ID: id}}
	// Asked before the space is opened: opening would restore one that was
	// archived meanwhile.
	if err := m.stillConnectable(ctx, h, req, r.params.Tenant); err != nil {
		return nil, err
	}
	sp, release, err := m.Acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	h.Space = sp
	if err := m.beginConnect(id); err != nil {
		return nil, err
	}
	defer m.endConnect(id)
	to, err := m.connectTarget(ctx, id, req)
	if err != nil {
		return nil, err
	}
	if to.remote.URL != r.params.URL || to.repoID() != r.params.RepoID {
		return nil, connectConflict("the repository at that address changed meanwhile")
	}
	// The address, once taken for a push, is this space's until the run has
	// ended: two spaces that upload to one repository would both push into it.
	defer m.releaseRepos(id)
	attempt, err := r.attempt(ctx, req, to, box)
	if err != nil {
		return nil, err
	}

	// What the repository holds is asked without any lock. A host key that is
	// not the one of the remote followed now is kept apart until the switch.
	kh := m.knownHosts(id)
	hosts := kh
	if attempt.old == nil || attempt.old.URL != attempt.row.URL {
		hosts = kh + ".new"
		if r.j.Attempt == 1 {
			os.Remove(hosts)
		}
	}
	tip, err := m.remoteTip(ctx, id, &attempt.row, m.credentialAt(id, &attempt.row, hosts))
	if err != nil {
		return nil, m.plainConnectError(id, asConnectFailure(err))
	}
	// Before anything is pushed there or fetched from there.
	if _, err := m.requireFilter(ctx, r.params.Tenant, attempt.old, &attempt.row, m.credentialAt(id, &attempt.row, hosts)); err != nil {
		return nil, m.plainConnectError(id, asConnectFailure(err))
	}
	if err := r.progressed(ctx, sp, tip); err != nil {
		return nil, err
	}
	// Runs that ended without saying why, as a server that stops does.
	if !r.advanced && r.j.Stalled > maxFruitless {
		return nil, &ConnectError{Code: codeStalled, Message: stalledMessage, Err: connectConflict("it made no progress")}
	}
	begun, err := r.begun(ctx, tip)
	if err != nil {
		return nil, err
	}
	if begun == begunThere && r.taken {
		// Some time has passed: the old repository may answer again.
		var he *HistoryIncompleteError
		if err := m.completeHistory(ctx, id, sp, attempt.old); err == nil {
			return nil, errHistoryThere
		} else if !errors.As(err, &he) || !he.StartAgain {
			return nil, err
		}
	}
	wants, err := m.wantsHistory(ctx, id, sp, &attempt.row, attempt.old, tip)
	if err != nil {
		return nil, err
	}
	if begun == begunHere || begun == notBegun && !wants && r.cp.Pushing == "" {
		lk := m.remoteLock(id)
		if err := lk.LockContext(ctx); err != nil {
			return nil, err
		}
		defer lk.Unlock()
		// The question to the repository and the wait for the lock take time.
		if err := m.stillConnectable(ctx, h, req, r.params.Tenant); err != nil {
			return nil, err
		}
		again, err := m.connectAttempt(ctx, id, req, to, box)
		if err != nil {
			return nil, err
		}
		return r.finish(ctx, h, again, "")
	}

	// The history goes now, while the space works as usual and other spaces can
	// be connected; the switch below has only what was written since to push.
	pushed := ""
	if begun != begunThere {
		if pushed, err = r.upload(ctx, h, attempt, hosts, req, to); err != nil {
			return nil, err
		}
	}
	r.at("confirm")
	if err := m.moveHook(ctx, id, "connect:confirm"); err != nil {
		return nil, err
	}
	// Everything is asked again, as it is now.
	now, err := m.askAgain(ctx, h, req, r.params.Tenant, to)
	if err != nil {
		return nil, err
	}
	lk := m.remoteLock(id)
	if err := lk.LockContext(ctx); err != nil {
		return nil, err
	}
	defer lk.Unlock()
	if err := m.stillConnectable(ctx, h, req, r.params.Tenant); err != nil {
		return nil, err
	}
	again, err := m.connectAttempt(ctx, id, req, now, box)
	if err != nil {
		return nil, err
	}
	if followedHash(again.stored) != r.params.Followed {
		return nil, connectConflict("its remote was changed meanwhile")
	}
	if tip, err = m.remoteTip(ctx, id, &again.row, m.credentialAt(id, &again.row, hosts)); err != nil {
		return nil, m.plainConnectError(id, asConnectFailure(err))
	}
	if r.cp.Begun != "" {
		if tip != r.cp.Begun {
			return nil, errWroteMeanwhile
		}
		again.toBegin = true
		return r.finish(ctx, h, again, "")
	}
	if err := m.stillOurs(ctx, id, pushed); err != nil {
		return nil, err
	}
	// A run before that was cut in its switch sent the head of then, which may be
	// newer than what this one took for settled.
	if pushed != "" {
		if err := m.onlyOurs(ctx, id, tip, m.headOf(ctx, id)); err != nil {
			return nil, err
		}
	}
	return r.finish(ctx, h, again, hosts)
}

// attempt is the row about to be stored, refused when the remote is not the one
// the connection was asked with.
func (r *connectRun) attempt(ctx context.Context, req ConnectRequest, to connectTarget, box sealer) (*connectAttempt, error) {
	a, err := r.m.lockedAttempt(ctx, r.id, req, to, box)
	if err == nil && followedHash(a.stored) != r.params.Followed {
		return nil, connectConflict("its remote was changed meanwhile")
	}
	return a, err
}

// switched answers for a run whose switch was made before the server stopped:
// the row names the new remote already.
func (r *connectRun) switched(ctx context.Context) (*RemoteView, error) {
	if !r.cp.Switching {
		return nil, nil
	}
	row, err := store.GetRemote(ctx, r.m.opt.Store.Q(), r.id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil || !row.Connected() || row.URL != r.params.URL || followedHash(row) == r.params.Followed {
		return nil, err
	}
	sp, release, err := r.m.Acquire(ctx, r.id)
	if err != nil {
		return nil, err
	}
	defer release()
	r.m.setSync(r.id, row.State)
	r.m.dropFacts(r.id)
	r.m.ensureHook(ctx, row, true)
	r.m.keepOutOnDisk(ctx, r.id, sp)
	return r.m.viewOf(&Handle{Info: Info{ID: r.id}, Space: sp}, row), nil
}

// upload makes the clone whole and pushes its history to the repository of the
// attempt, and says which commit it pushed. The space works as usual meanwhile.
func (r *connectRun) upload(ctx context.Context, h *Handle, a *connectAttempt, hosts string, req ConnectRequest, to connectTarget) (string, error) {
	m, id := r.m, r.id
	r.at("history")
	if h.Space.Partial() {
		root, _ := m.paths(id)
		repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
		missing, err := repo.MissingAll(ctx)
		if err != nil {
			return "", err
		}
		r.cp.Missing = len(missing)
		if err := r.checkpoint(); err != nil {
			return "", err
		}
	}
	err := m.completeHistory(ctx, id, h.Space, a.old)
	var he *HistoryIncompleteError
	if r.params.StartAgain {
		switch {
		case err == nil:
			return "", errHistoryThere
		case errors.As(err, &he) && he.StartAgain:
			return "", r.begin(ctx, h, a, hosts, req, to)
		}
	}
	if err != nil {
		return "", err
	}
	if r.cp.Missing > 0 {
		r.cp.Missing = 0
		r.Advanced()
		if err := r.checkpoint(); err != nil {
			return "", err
		}
	}
	if err := m.moveHook(ctx, id, "connect:completed"); err != nil {
		return "", err
	}
	// Completing may have taken long: rights are asked again before anything
	// leaves the server.
	now, err := m.askAgain(ctx, h, req, r.params.Tenant, to)
	if err != nil {
		return "", err
	}
	if err := m.claimRepo(ctx, id, req, now); err != nil {
		return "", err
	}
	r.at("upload")
	cred := m.credentialAt(id, &a.row, hosts)
	pushed, err := m.pushPieces(ctx, id, h.Space, &a.row, cred, &pushReport{
		Still:    func(ctx context.Context) error { return m.stillConnectable(ctx, h, req, r.params.Tenant) },
		Progress: r,
		Pushing:  r.pushing,
	})
	if err != nil {
		if gitstore.KindOf(err) == gitstore.KindRejected {
			if tip, terr := m.remoteTip(ctx, id, &a.row, cred); terr == nil && tip != "" {
				if oerr := m.onlyOurs(ctx, id, tip, pushed); oerr != nil {
					return "", oerr
				}
			}
		}
		return "", m.plainConnectError(id, asConnectFailure(err))
	}
	return pushed, m.moveHook(ctx, id, "connect:pushed")
}

func (r *connectRun) finish(ctx context.Context, h *Handle, a *connectAttempt, uploaded string) (*RemoteView, error) {
	// Taken here too where nothing was uploaded: the switch of another space
	// runs beside this one, and neither has its row yet.
	if err := r.m.claimRow(ctx, a.row); err != nil {
		return nil, err
	}
	if a.assets = r.params.Assets.row(a.row, r.m.opt.Now()); a.assets != nil {
		if err := r.m.claimAssetsRepo(ctx, r.id, a.assets.Provider, a.assets.RepoID, a.assets.URL); err != nil {
			return nil, err
		}
	}
	if err := r.takeOld(ctx, h, a); err != nil {
		return nil, err
	}
	r.at("switch")
	a.onAgain = func(commit string) error {
		r.cp.BegunNext = commit
		return r.checkpoint()
	}
	a.begun, a.by = r.cp.Begun, r.j.MadeBy
	r.cp.Switching = true
	if err := r.checkpoint(); err != nil {
		return nil, err
	}
	return r.m.finishConnect(ctx, h, a, uploaded)
}

// takeOld takes in what reached the repository the space still follows, so that
// nothing stays behind there. One in the site's organization must answer, as it is
// deleted later (one that refuses is kept, see tookAll); any other that does not
// stays as it is, and does not hold the space.
func (r *connectRun) takeOld(ctx context.Context, h *Handle, a *connectAttempt) error {
	if a.old == nil || !a.old.Connected() || r.cp.Begun != "" || store.NormRepoURL(a.old.URL) == store.NormRepoURL(a.row.URL) {
		return nil
	}
	before := r.m.headOf(ctx, r.id)
	err := r.m.pullOld(ctx, r.id, h.Space)
	if err == nil && h.Space.Partial() && r.m.headOf(ctx, r.id) != before {
		// Old versions among what came are not here yet, and go along.
		return r.m.completeHistory(ctx, r.id, h.Space, a.old)
	}
	if err == nil || a.leavesSite || ctx.Err() != nil {
		return err
	}
	r.m.log.Warn("the repository a space leaves could not be read", "space", r.id, "error", err)
	return nil
}
