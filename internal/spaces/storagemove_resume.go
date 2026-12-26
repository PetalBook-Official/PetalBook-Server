package spaces

// A storage move that is a job goes on after a restart and waits out a limit or
// a platform that is away. Its checkpoint names the repositories it made, so
// that they are used again and no others, and what it was pushing.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// moveRepoRef is a repository a move made.
type moveRepoRef struct {
	ID       int64  `json:"id"`
	FullName string `json:"fullName"`
	URL      string `json:"url"`
}

// moveCheckpoint is what a move has made and sent, kept as the job's result.
type moveCheckpoint struct {
	Target  string       `json:"target,omitempty"`
	Repo    *moveRepoRef `json:"repo,omitempty"`
	Assets  *moveRepoRef `json:"assets,omitempty"`
	Pushing string       `json:"pushing,omitempty"` // the commit sent last
	Landed  string       `json:"landed,omitempty"`  // the commit the repository was last seen to take
	// What has been sent in all runs, what that makes with what was left, and
	// what will have been sent once Pushing has landed.
	Sent        int64 `json:"sent,omitempty"`
	Bytes       int64 `json:"bytes,omitempty"`
	PushingSent int64 `json:"pushingSent,omitempty"`
}

// moveResume is what a move that is a job of its own takes from run to run; a
// move inside another job has none.
type moveResume struct {
	j          *store.Job
	from       string
	cp         moveCheckpoint
	advanced   bool
	sentBefore int64
}

// at says where the move is: done of its moveSteps, and the bytes of the upload.
func (r *moveRun) at(step string, done int64) {
	if r.p == nil {
		return
	}
	var sent, bytes int64
	if r.resume != nil {
		sent, bytes = r.resume.cp.Sent, r.resume.cp.Bytes
	}
	r.p.At(step, done, moveSteps, sent, bytes)
}

func (r *moveRun) advanced() {
	if r.resume != nil {
		r.resume.advanced = true
		r.p.Advanced()
	}
}

func (r *moveRun) checkpoint() error {
	if r.resume == nil {
		return nil
	}
	return r.p.Checkpoint(r.resume.cp)
}

// orLater is err, or the wait after which the job goes on from here. A limit
// says when it ends and waiting for it is not counted; a platform or a network
// that is away is tried until several tries in a row get nowhere.
func (r *moveRun) orLater(ctx context.Context, err error) error {
	var (
		later jobs.Later
		ce    *connections.Error
		rl    *RateLimitedError
		final finalError
	)
	if err == nil || r.resume == nil || ctx.Err() != nil || errors.As(err, &later) || errors.As(err, &final) {
		return err
	}
	now, j := r.p.Now(), r.resume.j
	switch {
	case errors.As(err, &rl) && !rl.Never:
		// As long as it says and no longer: moves that need one repository would
		// pass this one meanwhile.
		return jobs.Later{At: now.Add(max(rl.RetryAfter, time.Second)), Err: err}
	case errors.As(err, &ce) && ce.Code == connections.CodeRateLimited:
		return jobs.Later{At: now.Add(max(ce.RetryAfter, time.Minute)), Err: err}
	case netKind(err) != gitstore.KindOffline && !(ce != nil && ce.Code == connections.CodeUnavailable) && !errors.Is(err, context.DeadlineExceeded):
		return err
	case !r.resume.advanced && j.Stalled >= maxFruitless:
		return finalError{said(codeStalled, err, "The move made no progress in several tries, so it was given up. %s", MoveFailure(err).Message)}
	}
	wait := 30 * time.Second
	if !r.resume.advanced && j.Stalled > 1 {
		wait = 2 * time.Minute
	}
	return jobs.Later{At: now.Add(wait), Counted: true, Err: err}
}

// ends is orLater for what stops a run before it comes to its repositories:
// when the move ends for good, what an earlier run made is dealt with here.
func (r *moveRun) ends(ctx context.Context, err error) error {
	err = r.orLater(ctx, err)
	var later jobs.Later
	if r.resume != nil && ctx.Err() == nil && !errors.As(err, &later) {
		r.dropKept(ctx)
	}
	return err
}

// dropKept deletes the repositories the move made and no space took, while they
// are empty, and lists the others to the organisation. The target is the one
// they were made at, whatever the organisation uses by now.
func (r *moveRun) dropKept(ctx context.Context) {
	m, cp, j := r.m, r.resume.cp, r.resume.j
	if cp.Repo == nil && cp.Assets == nil {
		return
	}
	q := m.opt.Store.Q()
	fail := func(err error) {
		m.log.Warn("could not deal with the repositories of a move that ended", "space", j.Subject, "error", err)
	}
	t, err := store.GetStorageTarget(ctx, q, cp.Target)
	if err != nil {
		fail(err)
		return
	}
	gh, err := m.provider(t.ProviderID)
	if err == nil {
		err = m.hostAllowed(gh)
	}
	var tgt *atTarget
	if err == nil {
		tgt, err = m.moveTarget(ctx, &t, j.TenantID, j.Subject, r.req.By)
	}
	if err != nil {
		fail(err)
		return
	}
	for _, ref := range []*moveRepoRef{cp.Repo, cp.Assets} {
		if ref == nil {
			continue
		}
		// Only what is still on the list as made for this space.
		rec, err := store.GetTargetRepo(ctx, q, t.ID, ref.ID)
		if err != nil || rec.SpaceID != j.Subject || rec.State != store.TargetRepoMade {
			continue
		}
		owner, name, _ := strings.Cut(ref.FullName, "/")
		m.dropMadeRepo(ctx, gh, tgt, j.TenantID, &connections.Repo{ID: ref.ID, Owner: owner, Name: name, FullName: ref.FullName})
	}
}

// movedBefore reports that the switch of an earlier run was recorded, and does
// what was left to do after it.
func (r *moveRun) movedBefore(ctx context.Context) (bool, error) {
	m, id, rs := r.m, r.req.SpaceID, r.resume
	if rs == nil {
		return false, nil
	}
	q := m.opt.Store.Q()
	row, err := store.GetRemote(ctx, q, id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) {
		row = nil
	} else if err != nil {
		return false, err
	}
	switch {
	case r.req.To == ModeServer:
		mode, _, err := store.GetSpaceMode(ctx, q, id)
		if err != nil || rs.from == ModeServer || mode != ModeServer || row != nil && row.Connected() {
			return false, err
		}
		os.Remove(m.knownHosts(id))
		l := m.assetOpenLock(id)
		l.Lock()
		if _, err := store.GetRemote(ctx, q, id, store.RoleAssets); errors.Is(err, store.ErrNotFound) {
			m.forgetAssetRepo(id)
			os.RemoveAll(m.assetsDir(id))
		}
		l.Unlock()
	case row == nil || rs.cp.Repo == nil || row.TargetID != rs.cp.Target || row.RepoID != rs.cp.Repo.ID:
		return false, nil
	}
	m.auditMove(ctx, &MovePlan{SpaceID: id, From: rs.from, To: r.req.To, TenantID: rs.j.TenantID}, r.req, r.job)
	return true, nil
}

// keptRepo is the repository an earlier run made, once it is known to be that
// one still and nobody else's: another under its name stops the move.
func (r *moveRun) keptRepo(ctx context.Context, gh connections.Provider, tgt *atTarget, role string, ref *moveRepoRef) (*connections.Repo, error) {
	m := r.m
	finder, ok := gh.(connections.RepoFinder)
	if !ok {
		return nil, moveConflict("the repository %s made for it cannot be checked", ref.FullName)
	}
	if err := m.targetGate(ctx, tgt, r.pl.TenantID); err != nil {
		return nil, err
	}
	repo, err := finder.FindRepo(ctx, tgt.plan, ref.FullName)
	if err != nil {
		return nil, targetFailure(err)
	}
	if repo.ID != ref.ID {
		return nil, moveConflict("the repository %s is not the one that was made for it", ref.FullName)
	}
	if err := m.claim(ctx, r.pl.SpaceID, role, tgt.t.ProviderID, repo.ID, ref.URL); err != nil {
		return nil, err
	}
	// Held while the move runs, however long: no sweep lists it as left.
	if !m.holdRepo(tgt, repo.ID) {
		return nil, fmt.Errorf("%w: the repository %s is being looked at", ErrMoveBusy, ref.FullName)
	}
	return repo, nil
}

// pullOld takes in what reached the remote the space follows, so that the
// switch away from it leaves nothing behind there. A remote that is away is
// waited for; one that refuses (access lost, a repository gone) does not keep the
// space on it, as moving is the way off such a remote and what it holds stays.
func (m *Manager) pullOld(ctx context.Context, id string, sp *space.Space) error {
	if _, ok := sp.Remote(); !ok {
		return nil
	}
	err := sp.Pull(ctx, true)
	if err == nil {
		return nil
	}
	var ce *connections.Error
	if ctx.Err() != nil || netKind(err) == gitstore.KindOffline || errors.As(err, &ce) && ce.Code == connections.CodeRateLimited {
		return fmt.Errorf("what the old remote holds could not be fetched: %w", err)
	}
	m.log.Warn("the old remote of a space being moved could not be read", "space", id, "error", err)
	return nil
}

// beforeSwitch records the head the new repository is about to be given, so
// that a later run knows its own pages there.
func (r *moveRun) beforeSwitch(ctx context.Context, commit string) error {
	if r.resume == nil || commit == "" {
		return nil
	}
	r.resume.cp.Pushing, r.resume.cp.PushingSent = commit, r.resume.cp.Sent
	return r.checkpoint()
}

// ownLater says, where the new repository is refused for what it holds, that
// this may be the space's own: written there after a switch that did not last.
func (r *moveRun) ownLater(ctx context.Context, row *store.Remote, err error) error {
	if r.resume == nil || r.resume.cp.Repo == nil || r.resume.cp.Pushing == "" || !errors.Is(err, ErrConnectConflict) {
		return err
	}
	m, id := r.m, r.pl.SpaceID
	tip, terr := m.remoteTip(ctx, id, row, m.credential(id, row))
	if terr != nil || tip == "" {
		return err
	}
	root, _ := m.paths(id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	if ours, aerr := repo.IsAncestor(ctx, r.resume.cp.Pushing, tip); tip != r.resume.cp.Pushing && (aerr != nil || !ours) {
		return err
	}
	return said(codeRemoteChanged, err, "The repository %s holds commits the space does not have, which may be the space's own later edits: look there before deleting it.", r.resume.cp.Repo.FullName)
}

// prePush pushes the space's head to the new repository from a scratch
// repository that borrows the space's objects (gitstore Scratch: alternates), with
// the new remote's credential and the runner of every other remote, so the
// space is not touched and is not held while the history goes. The head is the
// one after what is pending is committed. A large history goes in pieces
// (pushPieces).
func (r *moveRun) prePush(ctx context.Context, sp *space.Space, row *store.Remote) error {
	m, id := r.m, r.pl.SpaceID
	var report *pushReport
	if rs := r.resume; rs != nil {
		cred := m.credential(id, row)
		// The answer to the last push of a run before may be lost.
		if rs.cp.Pushing != "" && rs.cp.Pushing != rs.cp.Landed {
			tip, err := m.remoteTip(ctx, id, row, cred)
			if err != nil {
				return m.plainConnectError(id, asConnectFailure(err))
			}
			if tip == rs.cp.Pushing {
				rs.cp.Landed, rs.cp.Sent = tip, max(rs.cp.Sent, rs.cp.PushingSent)
				rs.cp.Bytes = max(rs.cp.Bytes, rs.cp.Sent)
				r.advanced()
			}
		}
		rs.sentBefore = rs.cp.Sent
		report = &pushReport{Progress: (*movePush)(r), Pushing: func(commit string, _, bytes int64) error {
			rs.cp.Pushing, rs.cp.PushingSent = commit, rs.sentBefore+bytes
			return r.checkpoint()
		}}
	}
	_, err := m.pushPieces(ctx, id, sp, row, m.credential(id, row), report)
	return err
}

// movePush is what the move's push in pieces reports to.
type movePush moveRun

func (p *movePush) Advanced() { (*moveRun)(p).advanced() }

func (p *movePush) At(step string, _, _, bytesDone, bytesTotal int64) {
	r := (*moveRun)(p)
	rs := r.resume
	rs.cp.Landed = rs.cp.Pushing
	rs.cp.Sent, rs.cp.Bytes = rs.sentBefore+bytesDone, max(rs.cp.Bytes, rs.sentBefore+bytesTotal)
	if err := r.checkpoint(); err != nil {
		r.m.log.Warn("could not record how far a move is", "space", r.pl.SpaceID, "error", err)
	}
	r.at(step, 2)
}

// ownHistory refuses a repository that holds anything the space's history does
// not: the engine would take it in with the switch.
func (r *moveRun) ownHistory(ctx context.Context, row *store.Remote) error {
	m, id := r.m, r.pl.SpaceID
	tip, err := m.remoteTip(ctx, id, row, m.credential(id, row))
	if err != nil {
		return m.plainConnectError(id, asConnectFailure(err))
	}
	if tip == "" {
		return nil
	}
	root, _ := m.paths(id)
	head := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe}).Head(ctx)
	if head == "" {
		return errWroteMeanwhile
	}
	return m.onlyOurs(ctx, id, tip, head)
}

// refuseWhileMoveWaits refuses while the space has a move job, other than
// except, that has not ended: one that waits or has not been taken up again
// after a restart runs nowhere, and its repositories are still its own.
func (m *Manager) refuseWhileMoveWaits(ctx context.Context, id, except string) error {
	j, err := store.LastJobOf(ctx, m.opt.Store.Q(), StorageMoveKind, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil
	case err != nil:
		return err
	case !store.JobEnded(j.State) && j.ID != except:
		return fmt.Errorf("%w: it is being moved to another storage place; wait for the move to end", ErrMoveBusy)
	}
	return nil
}

// sameRepo reports whether the move made the repository asked about.
func (cp moveCheckpoint) sameRepo(provider string, repoID int64, url string) bool {
	for _, ref := range []*moveRepoRef{cp.Repo, cp.Assets} {
		if ref == nil {
			continue
		}
		if store.NormRepoURL(ref.URL) == store.NormRepoURL(url) || repoID != 0 && ref.ID == repoID && strings.HasPrefix(provider, store.ProviderGitHub) {
			return true
		}
	}
	return false
}
