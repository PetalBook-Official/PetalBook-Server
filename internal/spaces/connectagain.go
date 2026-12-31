package spaces

// Beginning again: a space whose old versions are gone with the repository it
// followed goes to another one with its current version, as the first commit of
// a new history. Only when the person asked for it.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
)

const beginMessage = "Start again from the current version"

var errHistoryThere = connectConflict("its history can be had, so it does not have to begin again; connect it without that")

// How far a run before got with beginning again.
const (
	notBegun   = iota
	begunThere // the repository has the first commit, the space its old history
	begunHere  // the space has changed to the new history too
)

// begun says which of them it is; tip is what the repository has.
func (r *connectRun) begun(ctx context.Context, tip string) (int, error) {
	if !r.params.StartAgain {
		return notBegun, nil
	}
	if r.cp.Begun == "" {
		if tip != "" {
			return 0, connectConflict("the repository is not empty, and a space begins again only in an empty one")
		}
		return notBegun, nil
	}
	if tip != "" && tip == r.cp.BegunNext { // its push arrived, its answer did not
		r.cp.Begun = tip
	}
	root, _ := r.m.paths(r.id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: r.m.opt.RemoteRunner, AllowUnsafe: r.m.opt.RemotePolicy.AllowUnsafe})
	// The clone does not know the commit before the switch: that is no error.
	if here, err := repo.IsAncestor(ctx, r.cp.Begun, repo.Head(ctx)); err == nil && here {
		return begunHere, nil
	}
	switch tip {
	case r.cp.Begun:
		return begunThere, nil
	case "": // it never arrived; the space may have changed since
		r.cp.Begun = ""
		return notBegun, nil
	}
	return 0, errWroteMeanwhile
}

// begin sends the current version to the repository of the attempt as the first
// commit of a new history. The space is only read, and works as usual.
func (r *connectRun) begin(ctx context.Context, h *Handle, a *connectAttempt, hosts string, req ConnectRequest, to connectTarget) error {
	m, id := r.m, r.id
	now, err := m.askAgain(ctx, h, req, r.params.Tenant, to)
	if err != nil {
		return err
	}
	if err := m.claimRepo(ctx, id, req, now); err != nil {
		return err
	}
	committer := m.serviceIdentity()
	author := committer
	if r.j.MadeBy != "" {
		u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), r.j.MadeBy) // who asked, by id
		if err != nil {
			return err
		}
		author = gitstore.Identity(IdentityOf(*u))
	}
	r.at("upload")
	if err := m.moveHook(ctx, id, "connect:beginning"); err != nil {
		return err
	}
	root, _ := m.paths(id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, Cred: m.credentialAt(id, &a.row, hosts), NetTimeout: m.uploadTimeout(), AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	dir := filepath.Join(m.opt.DataDir, "moves", id+"-begin")
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	_, err = repo.BeginAgain(ctx, dir, a.row.URL, a.row.Branch, beginMessage, author, committer, func(commit string) error {
		r.cp.Begun = commit
		return r.p.Checkpoint(r.cp)
	})
	var nw *gitstore.NotWholeError
	switch {
	case errors.As(err, &nw):
		return &HistoryIncompleteError{Missing: len(nw.Paths), Lacks: nw.Paths}
	case errors.Is(err, gitstore.ErrBranchThere):
		return errWroteMeanwhile
	case err != nil:
		return m.plainConnectError(id, asConnectFailure(err))
	}
	r.cp.Landed = r.cp.Begun
	r.Advanced()
	if err := r.p.Checkpoint(r.cp); err != nil {
		return err
	}
	return m.moveHook(ctx, id, "connect:pushed")
}

// auditBegun writes the row of a space that began again: its earlier versions
// are no longer in a repository it follows.
func (m *Manager) auditBegun(ctx context.Context, q store.Q, id, tenant, by string) error {
	detail, err := json.Marshal(map[string]any{"space": id, "startedAgain": true})
	if err != nil {
		return err
	}
	now := m.opt.Now()
	row := store.AuditRow{ID: store.NewAuditID(now), At: now.UTC(), Kind: "remote_connected", Actor: by, Detail: string(detail), TenantID: tenant}
	return store.InsertAudit(ctx, q, []store.AuditRow{row})
}
