package spaces

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/store"
)

// Where the spaces are, for the devices that keep copies of them and ask every
// minute (Core's docs/api.md, "POST /api/app/copies/heads"). The answer is the
// commit that a device would get now, and "" when that is not known, which it takes
// for no change. No space is opened for it and no git process started:
//
//   - A space that follows a remote is shown at the last commit the remote is known
//     to have, which its repository keeps in a file. The branch can be ahead of it by a
//     commit that the remote may still refuse. Its row has it too, but later, and is
//     asked for a space whose files are not here.
//   - A space of the server's own is shown at its branch, read from the repository's
//     files. Nothing of it is kept in memory, so nothing can be out of date after a
//     restore, a rewind or a commit that nobody was told of.
//   - A space that is just being connected, moved or disconnected is not known: its
//     branch may hold what is taken back when that fails.

// unsettled counts the switches of remotes under way, and all there were.
type unsettled struct {
	mu   sync.Mutex
	now  map[string]int
	seen map[string]uint64
}

// unsettle says that a space changes what it follows, until done is called.
func (m *Manager) unsettle(id string) (done func()) {
	u := &m.unsettled
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.now == nil {
		u.now, u.seen = map[string]int{}, map[string]uint64{}
	}
	u.now[id]++
	u.seen[id]++
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.now[id]--; u.now[id] <= 0 {
			delete(u.now, id)
		}
	}
}

func (m *Manager) follows(id string) (which uint64, ok bool) {
	u := &m.unsettled
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.seen[id], u.now[id] == 0
}

// Tips says where the spaces are, as Changes would answer. One that is not in the
// answer is not known.
func (m *Manager) Tips(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if m.single != nil {
		for _, id := range ids {
			if id != SingleID {
				continue
			}
			if st, ok := m.single.Remote(); ok {
				out[id] = st.LastGood
			} else {
				out[id] = branchTip(m.single.Root())
			}
		}
		return known(out), nil
	}
	before := make(map[string]uint64, len(ids))
	for _, id := range ids {
		if n, ok := m.follows(id); ok {
			before[id] = n
		}
	}
	remote, err := store.RemoteTips(ctx, m.opt.Store.Q(), ids)
	if err != nil {
		return nil, err
	}
	for id, n := range before {
		r, follows := remote[id]
		tip := r.LastGood
		if !m.isEvicted(id) {
			root, _ := m.paths(id)
			if !follows {
				tip = branchTip(root)
			} else if accepted := remoteTip(root, r.Branch); accepted != "" {
				tip = accepted
			}
		}
		if now, ok := m.follows(id); ok && now == n {
			out[id] = tip
		}
	}
	return known(out), nil
}

// Branches names the branch of each space, for a device with Git: the remote's, or the
// one the repository is on. One without a repository here has none.
func (m *Manager) Branches(ctx context.Context, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if m.single != nil {
		for _, id := range ids {
			out[id] = branchOf(m.single.Root())
		}
		return out, nil
	}
	remote, err := store.RemoteTips(ctx, m.opt.Store.Q(), ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if r, ok := remote[id]; ok {
			out[id] = r.Branch
			continue
		}
		root, _ := m.paths(id)
		out[id] = branchOf(root)
	}
	return out, nil
}

func branchOf(root string) string {
	b, _ := strings.CutPrefix(branchRef(root), "refs/heads/")
	return b
}

func known(tips map[string]string) map[string]string {
	for id, tip := range tips {
		if !isCommit(tip) {
			delete(tips, id)
		}
	}
	return tips
}

func isCommit(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}

// branchRef is the ref HEAD names, "" for none.
func branchRef(root string) string {
	head, err := os.ReadFile(filepath.Join(root, ".git", "HEAD"))
	if err != nil {
		return ""
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: ")
	if !ok || !filepath.IsLocal(ref) {
		return ""
	}
	return ref
}

// remoteTip reads the last commit of a remote's branch that the repository accepted
// (gitstore's WriteLastGood), "" for none.
func remoteTip(root, branch string) string {
	b, _ := os.ReadFile(filepath.Join(root, ".git", "petalbook-last-good", url.PathEscape(branch)))
	return strings.TrimSpace(string(b))
}

// branchTip reads the commit of the branch HEAD names: its own file or, when git
// has packed it, a line of packed-refs, which git writes before it deletes the file.
func branchTip(root string) string {
	dir, ref := filepath.Join(root, ".git"), branchRef(root)
	if ref == "" {
		return ""
	}
	if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(ref))); err == nil {
		return strings.TrimSpace(string(b))
	}
	packed, err := os.ReadFile(filepath.Join(dir, "packed-refs"))
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(packed)) {
		if tip, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && name == ref {
			return tip
		}
	}
	return ""
}

// KeptInfos is what the person may do in each of the spaces, by id, with whether it is
// switched off and what its copy on the server is: from the lists in memory, nothing
// is opened. A space they do not reach is not in it; one that is there for others is
// in others.
func (m *Manager) KeptInfos(ctx context.Context, userID string, ids []string) (reached map[string]Info, others map[string]bool, err error) {
	reached, others = map[string]Info{}, map[string]bool{}
	if m.single != nil {
		l, err := m.list(ctx, userID)
		for _, in := range l {
			for _, id := range ids {
				if id == in.ID {
					in.Cache = "local"
					reached[id] = in
				}
			}
		}
		return reached, others, err
	}
	states := m.syncStates(ctx)
	if err := m.loadDisabled(ctx); err != nil {
		return nil, nil, err // or a space that is switched off would pass for one that is not
	}
	for _, id := range ids {
		in, ok, err := m.infoOf(ctx, userID, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		if err != nil || !ok {
			if !page.ValidID(id) {
				continue
			}
			_, err := m.metaFor(ctx, id)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, nil, err
			}
			others[id] = err == nil
			continue
		}
		in.Sync = "local"
		m.mu.Lock()
		if st, ok := states[id]; ok {
			in.Sync = st
		}
		in.Disabled = m.disabled[id]
		m.mu.Unlock()
		in.Cache = m.cacheOf(id, in.Sync != "local")
		reached[id] = in
	}
	return reached, others, nil
}

// NameOf is the name of a space, "" for one that is not there.
func (m *Manager) NameOf(ctx context.Context, id string) string {
	if m.single != nil {
		return m.single.Name()
	}
	mt, err := m.metaFor(ctx, id)
	if err != nil {
		return ""
	}
	return mt.name
}
