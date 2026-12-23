package spaces

// The part of connecting a space that runs without any lock: the upload of the
// history to a repository that does not have it, and the questions asked again
// once it has gone (remote.go, Connect).

import (
	"context"
	"errors"
	"fmt"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// ErrConnectConflict: what the connection was asked for changed while the
// history was uploaded (409 conflict). Nothing was connected.
var ErrConnectConflict = errors.New("the space was not connected")

func connectConflict(why string) error {
	return fmt.Errorf("%w: %s", ErrConnectConflict, why)
}

const wroteMeanwhile = "somebody else wrote to the repository while the history was uploaded; their commits are as they were"

// uploadHistory makes the clone whole and pushes its history to the repository
// of the attempt, and says which commit it pushed. The space works as usual
// meanwhile.
func (m *Manager) uploadHistory(ctx context.Context, h *Handle, a *connectAttempt, hosts string, req ConnectRequest, tenant string, to connectTarget) (string, error) {
	id := h.Info.ID
	if err := m.completeHistory(ctx, id, h.Space); err != nil {
		return "", err
	}
	if err := m.moveHook(ctx, id, "connect:completed"); err != nil {
		return "", err
	}
	// Completing may have taken long: rights are asked again before anything
	// leaves the server.
	now, err := m.askAgain(ctx, h, req, tenant, to)
	if err != nil {
		return "", err
	}
	if err := m.claimRepo(ctx, id, req, now); err != nil {
		return "", err
	}
	cred := m.credentialAt(id, &a.row, hosts)
	pushed, err := m.pushAhead(ctx, id, h.Space, &a.row, cred)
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

// askAgain repeats stillConnectable and connectTarget; the address has to lead
// where it led.
func (m *Manager) askAgain(ctx context.Context, h *Handle, req ConnectRequest, tenant string, to connectTarget) (connectTarget, error) {
	if err := m.stillConnectable(ctx, h, req, tenant); err != nil {
		return connectTarget{}, err
	}
	now, err := m.connectTarget(ctx, h.Info.ID, req)
	if err == nil && (now.remote.URL != to.remote.URL || now.repoID() != to.repoID()) {
		err = connectConflict("the repository at that address changed meanwhile")
	}
	return now, err
}

// stillOurs refuses a switch when what was pushed is no longer a part of the
// space's history: the new repository would hold what the space does not.
func (m *Manager) stillOurs(ctx context.Context, id, pushed string) error {
	if pushed == "" {
		return nil
	}
	root, _ := m.paths(id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	part, err := repo.IsAncestor(ctx, pushed, repo.Head(ctx))
	if err == nil && !part {
		err = connectConflict("its history changed while it was uploaded")
	}
	return err
}

// onlyOurs refuses a repository whose tip is not a part of what was pushed:
// somebody else wrote to it.
func (m *Manager) onlyOurs(ctx context.Context, id, tip, pushed string) error {
	if pushed == "" {
		return nil // nothing to push: the engine says so
	}
	if tip != "" {
		root, _ := m.paths(id)
		repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
		ours, err := repo.IsAncestor(ctx, tip, pushed)
		if err != nil {
			return err
		}
		if ours {
			return nil
		}
	}
	return connectConflict(wroteMeanwhile)
}

// asConnectFailure is a failed network command as the engine's Connect answers
// it.
func asConnectFailure(err error) error {
	var ne *gitstore.NetError
	if !errors.As(err, &ne) && errors.Is(err, context.DeadlineExceeded) {
		return &space.UnavailableError{Msg: "Connecting took too long and was stopped; try again.", Err: err} // between two commands of Git
	}
	if !errors.As(err, &ne) || ne.Kind == gitstore.KindOther && !errors.Is(err, context.Canceled) {
		return err
	}
	return &space.UnavailableError{Msg: gitstore.Scrub(ne.Msg), Err: err}
}

// manages reports whether the person manages the space as a member of it.
func (m *Manager) manages(ctx context.Context, userID, id string) (bool, error) {
	if userID == "" {
		return false, nil
	}
	perms, ok, err := m.permsOf(ctx, userID, id)
	return ok && perms.Has(perm.Manage), err
}

// stillConnectable asks again what was true when the connection was asked for:
// the space exists, is in use and in the same organization, and the person who
// asked (none for the server itself) still manages it.
func (m *Manager) stillConnectable(ctx context.Context, h *Handle, req ConnectRequest, tenant string) error {
	id, q := h.Info.ID, m.opt.Store.Q()
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id) // the space the caller has open, by id
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	m.mu.Lock()
	off := m.disabled[id]
	m.mu.Unlock()
	if off || row.Disabled || m.opt.Store.TenantDisabled(row.TenantID) {
		return ErrDisabled
	}
	if row.TenantID != tenant {
		return connectConflict("it was moved to another organization meanwhile")
	}
	st, err := store.GetSpaceStorage(ctx, q, id)
	if err != nil {
		return err
	}
	switch st.Cache {
	case store.CacheEvicting, store.CacheEvicted, store.CacheArchiving, store.CacheArchived:
		return connectConflict("it was archived meanwhile")
	}
	if req.UserID == "" {
		return nil
	}
	u, err := store.GetUser(ctx, q, store.AllTenants(), req.UserID) // the caller, by id
	if errors.Is(err, store.ErrNotFound) || (err == nil && u.Disabled) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	ok, err := m.manages(ctx, req.UserID, id)
	if err == nil && !ok {
		err = ErrForbidden
	}
	return err
}

// sameFollowed reports whether two rows say the same of what a space follows and
// with what; the state of the synchronization is not asked.
func sameFollowed(a, b *store.Remote) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.URL == b.URL && a.Branch == b.Branch && a.CredType == b.CredType && a.Username == b.Username &&
		a.TokenEnc == b.TokenEnc && a.PrivKeyEnc == b.PrivKeyEnc && a.PubKey == b.PubKey && a.Provider == b.Provider &&
		a.Via == b.Via && a.InstallationID == b.InstallationID && a.RepoID == b.RepoID && a.CredUserID == b.CredUserID && a.TargetID == b.TargetID
}
