package spaces

// A space that follows a remote whose repository (.git) is gone from the
// server's copy, while the directory is not: the copy is made again from the
// remote (docs/design/storage-and-sync.md in PetalBook-Core, "4.5"). The work tree that is left is
// never trusted. It is moved aside whole, the space is cloned again exactly at
// the remote's tip, and what the old tree had that the tip does not is committed
// only into a kept ref (refs/petalbook/unpushed/<name>, see KeepTree), which is
// never pushed and never applied to the work tree. A file the old tree lacks is
// never a deletion, anywhere.
//
// The steps, and what a crash after each one leaves (the numbers are those of
// restore, evict.go; the hooks are EvictHook steps named refetch:*):
//
//	2. DATA/spaces/<id> is renamed to DATA/lost-git/<id>/<name>, the name a UTC
//	   time and a random part, which is also the name of the kept ref, so that doing
//	   it again makes the same ref. A crash leaves the directory gone: the start marks the
//	   space evicted and the aside tree waits (refetch:aside).
//	3. the space is recorded as evicted (refetch:marked).
//	4-5. the clone is made in restoring/, as for any restore.
//	6. each aside tree, oldest first, is kept in that clone (refetch:kept). A crash
//	   wipes restoring/; it is done again with the same ref names.
//	7. the journal of the state directory is cleared (refetch:journal): it records
//	   changes of the clone that is gone.
//	8. the clone is put on the disk, renamed into place, and the rename put on the
//	   disk: the commit point (refetch:placed).
//	9. the owners are told, the remote's state says what was kept, and the cache
//	   state is recorded (refetch:told). A crash after 8 leaves a space with its
//	   clone; the start finishes 9 and 10 from what it finds (recoverLostGit).
//	10. the aside tree is removed, once its ref resolves in the clone in place,
//	   or, when it kept nothing, once KeepTree found nothing in it to keep; and
//	   never while an entry of it could not be kept (KeepTree's Unkept): then
//	   it stays, as the only copy of those entries, and the owners are told so.
//
// An entry of the tree that cannot be read or placed does not stop the restore.
// The owners are told once per aside tree: the audit row of space_refetched
// names each tree (detail.asides), and nothing is told again about a tree it
// names. A tree that row says holds entries that could not be kept is handled,
// and the start does not look at it again.
//
// A space with no remote, and the single-user mode, are not touched by any of
// this: they have nothing to fetch from.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/store"
)

// errLostGit: a space that follows a remote has its directory and not its
// repository. It is a missing clone, to be made again from the remote.
var errLostGit = fmt.Errorf("%w: the repository inside is gone", errNoClone)

// asideNameRe is what a name under lost-git/<id> is (the name of a ref under
// refs/petalbook/unpushed/ too).
var asideNameRe = regexp.MustCompile(`^[0-9A-Za-z._-]{1,64}$`)

func (m *Manager) lostGitDir() string { return filepath.Join(m.opt.DataDir, "lost-git") }

// lostGit: root is a directory that has no .git. A link to a directory is not
// one: it is left to fail as it always did.
func lostGit(root string) bool {
	fi, err := os.Lstat(root)
	if err != nil || !fi.IsDir() {
		return false
	}
	_, err = os.Lstat(filepath.Join(root, ".git"))
	return errors.Is(err, os.ErrNotExist)
}

// hasGit: root has an entry named .git.
func hasGit(root string) bool {
	_, err := os.Lstat(filepath.Join(root, ".git"))
	return err == nil
}

// asideTrees lists the trees set aside for a space, oldest first.
func (m *Manager) asideTrees(id string) []string {
	ents, err := os.ReadDir(filepath.Join(m.lostGitDir(), id))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range ents {
		if e.IsDir() && asideNameRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

// setAsideLostTree is steps 2 and 3: the directory of a space whose repository is
// gone is moved aside whole and the space is recorded as evicted. It does
// nothing for a space whose directory is gone or whole, but for a tree set aside
// before: no clone takes the place it had until its move is on the disk, or a
// power cut could leave neither.
func (m *Manager) setAsideLostTree(ctx context.Context, id, root string) error {
	dir := filepath.Join(m.lostGitDir(), id)
	durable := func() error {
		if err := errors.Join(m.syncDir(dir), m.syncDir(filepath.Dir(root))); err != nil {
			return fmt.Errorf("could not make the move of a directory set aside durable: %w", err)
		}
		return nil
	}
	if !lostGit(root) {
		if len(m.asideTrees(id)) > 0 {
			return durable()
		}
		return nil
	}
	var rnd [3]byte
	rand.Read(rnd[:])
	name := m.opt.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(rnd[:])
	if err := m.mkdirDurable(dir); err != nil {
		return err
	}
	if err := os.Rename(root, filepath.Join(dir, name)); err != nil {
		return err
	}
	synced := durable()
	m.log.Warn("the repository inside a space's directory is gone; the directory is set aside and the space is fetched again from its remote", "space", id, "aside", filepath.Join(dir, name))
	if err := m.evictHook("refetch:aside"); err != nil {
		return err
	}
	if err := m.setCacheState(context.WithoutCancel(ctx), id, store.CacheEvicted); err != nil {
		return err
	}
	if err := m.evictHook("refetch:marked"); err != nil {
		return err
	}
	return synced
}

// refetched is what keeping the aside trees of a restore came to.
type refetched struct {
	trees          []asideRef // every aside tree, with its ref when something was kept
	journalRecords int
}

// asideRef is what was kept of one aside tree: its ref ("" for none), the
// number of files in it, and the entries that could not be kept.
type asideRef struct {
	name, ref string
	files     int
	unkept    []gitstore.Unkept
}

// keepAsideTrees is step 6: what each aside tree has that the clone does not,
// into refs of the clone in tmp. An entry that cannot be kept does not stop it
// (KeepTree reports it); only a failure of the clone itself does.
func (m *Manager) keepAsideTrees(ctx context.Context, id string, repo *gitstore.Repo, tip, lastGood string) (refetched, error) {
	var res refetched
	for _, name := range m.asideTrees(id) {
		k, err := repo.KeepTree(ctx, filepath.Join(m.lostGitDir(), id, name), tip, lastGood, name)
		if err != nil {
			return res, err
		}
		res.trees = append(res.trees, asideRef{name, k.Ref, k.Files, k.Unkept})
	}
	return res, nil
}

// unkeptShown is how many of the paths that could not be kept the message and
// the audit row name.
const unkeptShown = 5

// toldAside is what the audit row of a re-fetch recorded of one aside tree.
type toldAside struct {
	Name, Ref string
	Unkept    int
}

// asideTold returns what was recorded when the owners were told about the aside
// tree name of space id, or nil when they were not: telling happens once per
// aside tree, and this audit row is what says it did.
func asideTold(ctx context.Context, q store.Q, id, name string) (*toldAside, error) {
	details, err := store.AuditDetailsHolding(ctx, q, notify.SpaceRefetched.Audit, `"`+name+`"`, 20)
	if err != nil {
		return nil, err
	}
	for _, d := range details {
		var row struct {
			Space  string
			Asides []toldAside
		}
		if json.Unmarshal([]byte(d), &row) != nil || row.Space != id {
			continue
		}
		for _, a := range row.Asides {
			if a.Name == name {
				return &a, nil
			}
		}
	}
	return nil, nil
}

// tellRefetched is step 9: one transaction with the audit row, the notice to the
// owners and, when something was kept or could not be, the remote's state, which
// stays until an owner asks for a sync (a rescued state is sticky) and keeps the
// space from being evicted while it is shown. Only the aside trees not told about
// already are told about, decided in the same transaction: when there is none,
// nothing is written.
func (m *Manager) tellRefetched(ctx context.Context, id string, res refetched) error {
	q := m.opt.Store.Q()
	mt, err := m.metaFor(ctx, id)
	if err != nil {
		return err
	}
	owners, err := store.ActiveOwners(ctx, q, id)
	if err != nil {
		return err
	}
	now := m.opt.Now()
	sticky := false
	err = store.Atomically(ctx, q, func(q store.Q) error {
		var refs, unkeptPaths, holding []string
		var asides []map[string]any
		files, unkept := 0, 0
		for _, t := range res.trees {
			told, err := asideTold(ctx, q, id, t.name)
			if err != nil {
				return err
			}
			if told != nil {
				continue
			}
			if t.ref != "" {
				refs = append(refs, t.ref)
			}
			if len(t.unkept) > 0 {
				holding = append(holding, "lost-git/"+id+"/"+t.name)
			}
			files += t.files
			unkept += len(t.unkept)
			if room := unkeptShown - len(unkeptPaths); room > 0 {
				unkeptPaths = append(unkeptPaths, gitstore.UnkeptPaths(t.unkept, room)...)
			}
			asides = append(asides, map[string]any{"name": t.name, "ref": t.ref, "files": t.files, "unkept": len(t.unkept)})
		}
		if len(asides) == 0 {
			return nil
		}
		ref := ""
		if len(refs) > 0 {
			ref = refs[len(refs)-1]
		}
		detail := map[string]any{"space": id, "ref": ref, "refs": refs, "files": files, "journalRecords": res.journalRecords,
			"asides": asides, "unkept": unkept, "unkeptPaths": unkeptPaths}
		if err := notify.WithAudit(ctx, q, notify.SpaceRefetched, notify.Entry{
			Tenant: mt.tenant, Detail: detail, To: owners, Ref: id, Now: now,
			Payload: map[string]any{"space": mt.name, "ref": ref, "files": files, "unkept": unkept, "journalRecords": res.journalRecords},
		}); err != nil {
			return err
		}
		if len(refs) == 0 && unkept == 0 {
			return nil
		}
		rem, err := store.GetRemote(ctx, q, id, store.RoleContent)
		if err != nil {
			return err
		}
		msg := "The server's copy of this space had lost its repository and was fetched again."
		if len(refs) > 0 {
			msg += fmt.Sprintf(" %d file(s) found in what was left of it are kept as %s in the server's clone; they were not pushed and are not in the space.", files, ref)
		}
		if unkept > 0 {
			more := ""
			if unkept > len(unkeptPaths) {
				more = ", …"
			}
			msg += fmt.Sprintf(" %d entr%s found in it could not be kept (%s%s); what was left stays set aside on the server, in %s, as their only copy.",
				unkept, map[bool]string{true: "y", false: "ies"}[unkept == 1], strings.Join(unkeptPaths, ", "), more, strings.Join(holding, ", "))
		}
		sticky = true
		return store.UpdateRemoteStatus(ctx, q, id, store.RoleContent, store.RemoteStatus{
			State: store.RemoteError, ErrorKind: space.KindRescued, LastError: msg, LastGood: rem.LastGood, RemoteTip: rem.RemoteTip,
		}, now)
	})
	if err != nil {
		return err
	}
	if sticky {
		m.setSync(id, store.RemoteError)
	}
	return nil
}

// removeAsideTrees is step 10: each aside tree of res is removed once nothing
// is left in it that only it holds. That is when its ref resolves in the
// repository at root, or, for a tree that kept nothing, when KeepTree found
// nothing in it to keep; and in either case only when no entry of it could
// not be kept: then it stays, as the only copy of those entries, by design.
func (m *Manager) removeAsideTrees(id, root string, res refetched) {
	repo := gitstore.New(gitstore.Options{Dir: root})
	for _, t := range res.trees {
		if len(t.unkept) > 0 {
			m.log.Warn("entries of a tree set aside could not be kept; the tree stays as their only copy", "space", id, "name", t.name,
				"entries", len(t.unkept), "first", gitstore.UnkeptPaths(t.unkept, unkeptShown), "why", t.unkept[0].Why)
			continue
		}
		if t.ref != "" && repo.CommitOf(context.Background(), t.ref) == "" {
			m.log.Error("a ref of the files kept from a lost work tree does not resolve; the tree stays aside", "space", id, "ref", t.ref)
			continue
		}
		if err := os.RemoveAll(filepath.Join(m.lostGitDir(), id, t.name)); err != nil {
			m.log.Warn("could not remove a tree set aside", "space", id, "name", t.name, "error", err)
		}
	}
	os.Remove(filepath.Join(m.lostGitDir(), id)) // only when empty
}

// recoverLostGit finishes, at the start of a server, what a stop after the
// commit point of a re-fetch left (steps 9 and 10), and what a failed removal
// left. For each tree set aside whose space has its repository again, KeepTree
// is run again against the repository in place (it is idempotent by name: a ref
// that exists is left as it is); the owners are told unless an audit row says
// they were told about that tree; and the tree is removed by the rules of
// removeAsideTrees. A tree that the owners were told holds entries that could
// not be kept is handled: it stays, and is not looked at again. One whose space
// has no directory waits for the restore that takes it up. Nothing here
// deletes a tree that something kept nowhere else is in.
func (m *Manager) recoverLostGit(ctx context.Context) error {
	if m.single != nil {
		return nil
	}
	ids, err := os.ReadDir(m.lostGitDir())
	if err != nil {
		return nil
	}
	q := m.opt.Store.Q()
	for _, e := range ids {
		id := e.Name()
		if !e.IsDir() || !page.ValidID(id) {
			continue
		}
		if _, err := m.metaFor(ctx, id); err != nil {
			m.log.Warn("a tree set aside belongs to a space that is not here; it stays", "space", id)
			continue
		}
		root, _ := m.paths(id)
		if !hasGit(root) {
			continue // the restore of the space takes it up
		}
		repo := gitstore.New(gitstore.Options{Dir: root})
		head := repo.Head(ctx)
		if head == "" {
			m.log.Warn("a tree is set aside and the repository in place has no commit; it stays", "space", id)
			continue
		}
		lastGood := ""
		if rem, err := store.GetRemote(ctx, q, id, store.RoleContent); err == nil {
			lastGood = rem.LastGood
		}
		disk, err := os.Open(root) // for flushRepo
		if err != nil {
			m.log.Error("could not open the directory of a space; the trees set aside stay", "space", id, "error", err)
			continue
		}
		var res refetched
		for _, name := range m.asideTrees(id) {
			told, err := asideTold(ctx, q, id, name)
			if err != nil {
				m.log.Error("could not read whether the owners were told about a tree set aside; it stays", "space", id, "name", name, "error", err)
				continue
			}
			if told != nil && told.Unkept > 0 {
				continue // handled: it stays as the only copy of what could not be kept
			}
			k, err := repo.KeepTree(ctx, filepath.Join(m.lostGitDir(), id, name), head, lastGood, name)
			if err != nil {
				m.log.Error("could not keep a tree set aside in the repository in place; it stays", "space", id, "name", name, "error", err)
				continue
			}
			res.trees = append(res.trees, asideRef{name, k.Ref, k.Files, k.Unkept})
		}
		if len(res.trees) == 0 {
			disk.Close()
			continue
		}
		// What is kept, now or by a run that was cut short, and the place of the
		// clone go on the disk before the trees are removed.
		err = m.flushRepo(ctx, repo, disk, root, ".git")
		disk.Close()
		if err := errors.Join(err, m.syncDir(filepath.Dir(root))); err != nil {
			m.log.Error("could not make what was kept of a tree set aside durable; it stays", "space", id, "error", err)
			continue
		}
		if err := m.tellRefetched(ctx, id, res); err != nil {
			m.log.Error("could not tell the owners that a space was fetched again; the trees set aside stay", "space", id, "error", err)
			continue
		}
		m.removeAsideTrees(id, root, res)
		m.log.Warn("a re-fetch that a stop cut short, or a tree set aside that was left, is finished", "space", id, "trees", len(res.trees))
	}
	return nil
}

// purgeLostGit removes what is set aside for a space that is purged for good.
func (m *Manager) purgeLostGit(id string) error {
	if m.single != nil || !page.ValidID(id) {
		return nil
	}
	return os.RemoveAll(filepath.Join(m.lostGitDir(), id))
}

// noBranchMsg is what a restore records when the remote has no branch the space
// follows.
func noBranchMsg(branch string) string { return "The remote has no branch " + branch + "." }

// noteNoBranch records that the remote has no branch the space follows. It is
// an error while it lasts; the restore that then succeeds takes it back
// (clearNoBranch).
func (m *Manager) noteNoBranch(id, branch string) {
	m.noteRemoteError(id, space.KindClone, noBranchMsg(branch))
}

// clearNoBranch takes back, after a restore that succeeded, exactly the error
// noteNoBranch recorded: the state, kind and message must all be its own, so a
// rescued state, or an error something else recorded, stays.
func (m *Manager) clearNoBranch(ctx context.Context, id, branch string) {
	cleared := false
	err := store.Atomically(ctx, m.opt.Store.Q(), func(q store.Q) error {
		cur, err := store.GetRemote(ctx, q, id, store.RoleContent)
		if err != nil {
			return err
		}
		if cur.State != store.RemoteError || cur.ErrorKind != space.KindClone || cur.LastError != noBranchMsg(branch) {
			return nil
		}
		cleared = true
		return store.UpdateRemoteStatus(ctx, q, id, store.RoleContent, store.RemoteStatus{
			State: store.RemoteOK, LastGood: cur.LastGood, RemoteTip: cur.RemoteTip,
		}, m.opt.Now())
	})
	if err != nil {
		m.log.Warn("could not take back the error of a missing branch after a restore", "space", id, "error", err)
		return
	}
	if cleared {
		m.setSync(id, store.RemoteOK)
	}
}
