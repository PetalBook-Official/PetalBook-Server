package spaces

// Pushing a space's history to another repository. A space that follows a
// remote is usually a partial clone, which cannot push what it does not have:
// before its history goes to a repository that does not hold it, the clone is
// made whole from the remote it follows now.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// HistoryIncompleteError: old versions of files are not on the server and
// cannot be fetched, so the space's history cannot be pushed elsewhere (409
// history_incomplete). It holds nothing that Git or a platform said.
type HistoryIncompleteError struct {
	Missing int      // old versions that are not on the server
	Pages   []string // up to historyPages of the files they belong to
	More    int      // how many further files
	// StartAgain: the repository the space follows is gone or refuses the
	// credential, so the space may begin again from its current version.
	StartAgain bool
	// Lacks are files of the current version whose contents are not on the server.
	Lacks []string
}

const historyPages = 5

func (e *HistoryIncompleteError) Error() string {
	if n := len(e.Lacks); n > 0 {
		msg := "The space cannot begin again: files of its current version are not on the server: " + strings.Join(e.Lacks[:min(n, historyPages)], ", ")
		if n > historyPages {
			msg += fmt.Sprintf(" and %d more", n-historyPages)
		}
		return msg + ". Nothing was changed."
	}
	what := fmt.Sprintf("%d old versions of files in this space are", e.Missing)
	if e.Missing == 1 {
		what = "One old version of a file in this space is"
	}
	msg := what + " not on the server and could not be fetched from the repository the space follows, so the space was not connected to the new one."
	if len(e.Pages) > 0 {
		msg += " Pages concerned: " + strings.Join(e.Pages, ", ")
		if e.More > 0 {
			msg += fmt.Sprintf(" and %d more", e.More)
		}
		msg += "."
	}
	return msg + " The current content is complete and nothing was changed. The old repository must be reachable to complete the history."
}

// completeHistory makes a partial clone whole from the remote the space follows;
// old is the row of that remote, nil when it is not known.
func (m *Manager) completeHistory(ctx context.Context, id string, sp *space.Space, old *store.Remote) error {
	if !sp.Partial() {
		return nil
	}
	err := sp.MakeFull(ctx)
	if err == nil {
		m.markCache(id, sp)
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	said := err.Error()
	var ge *gitstore.GitError
	if errors.As(err, &ge) {
		said += ": " + ge.Stderr
	}
	m.log.Warn("the history of a space could not be completed", "space", id, "error", gitstore.Scrub(said))
	low := strings.ToLower(said)
	gone := strings.Contains(low, "does not appear to be a git repository") || strings.Contains(low, "repository not found")
	if gitstore.KindOf(err) == gitstore.KindOffline && !gone {
		const msg = "could not reach the repository the space follows, so its history could not be completed; nothing was changed"
		return &space.UnavailableError{Msg: msg, Err: &gitstore.NetError{Kind: gitstore.KindOffline, Msg: msg, Err: err}}
	}
	he, herr := m.missingHistory(ctx, id)
	if herr != nil {
		return fmt.Errorf("could not tell which old versions are missing: %w", herr)
	}
	he.StartAgain = gone || refusedByRemote(err)
	if !he.StartAgain && old != nil && old.Connected() {
		// One that answers and has not even the branch was made anew.
		tip, terr := m.remoteTip(ctx, id, old, m.credential(id, old))
		he.StartAgain = terr == nil && tip == ""
	}
	if he.StartAgain && old != nil && m.mayBeElsewhere(ctx, id, old) {
		he.StartAgain = false
	}
	return he
}

// refusedByRemote reports that the remote, or the platform that gives the
// credential for it, said no: not that nobody could be asked, and not that this
// server cannot read what it stored.
func refusedByRemote(err error) bool {
	if gitstore.KindOf(err) != gitstore.KindAuth {
		return false
	}
	var ce *gitstore.CredentialError
	if errors.As(err, &ce) {
		return !ce.Offline
	}
	var ge *gitstore.GitError
	return errors.As(err, &ge)
}

// missingHistory says which old versions the clone of the space lacks. It reads
// commits and trees only.
func (m *Manager) missingHistory(ctx context.Context, id string) (*HistoryIncompleteError, error) {
	root, _ := m.paths(id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	head := repo.Head(ctx)
	ids, err := repo.MissingEverything(ctx, head)
	if err == nil && len(ids) == 0 {
		ids, err = repo.MissingAll(ctx) // of a commit that is kept aside
	}
	if err != nil {
		return nil, err
	}
	missing := make(map[string]bool, len(ids))
	for _, x := range ids {
		missing[x] = true
	}
	out, _, err := m.gitRunner().Run(ctx, gitstore.Cmd{Dir: root, Args: []string{"log", "--raw", "--no-abbrev", "--no-renames", "-z", "--format=", head, "--"}})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	tok := strings.Split(out, "\x00")
	for i := 0; i+1 < len(tok); i++ {
		f := strings.Fields(strings.TrimLeft(tok[i], "\n"))
		if len(f) != 5 || !strings.HasPrefix(f[0], ":") {
			continue
		}
		i++ // the path
		if missing[f[2]] || missing[f[3]] {
			seen[tok[i]] = true
		}
	}
	var files, pages []string
	for p := range seen {
		files = append(files, p)
		if strings.HasSuffix(p, ".md") {
			pages = append(pages, p)
		}
	}
	if len(pages) == 0 {
		pages = files
	}
	sort.Strings(pages)
	he := &HistoryIncompleteError{Missing: len(ids), Pages: slices.Clip(pages)}
	if len(pages) > historyPages {
		he.Pages, he.More = pages[:historyPages], len(pages)-historyPages
	}
	return he, nil
}

// runnerFunc is a function as a gitstore.Runner.
type runnerFunc func(context.Context, gitstore.Cmd) (string, string, error)

func (f runnerFunc) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	return f(ctx, c)
}

// gitRunner is what runs the commands of remotes.
func (m *Manager) gitRunner() gitstore.Runner {
	if m.opt.RemoteRunner != nil {
		return m.opt.RemoteRunner
	}
	return runnerFunc(gitstore.RunReal)
}

// remoteTip is the commit of the row's branch on the repository, "" when it has
// no such branch. It asks without touching the space's clone.
func (m *Manager) remoteTip(ctx context.Context, id string, row *store.Remote, cred gitstore.Credential) (string, error) {
	root, _ := m.paths(id)
	tip := ""
	next := m.gitRunner()
	run := runnerFunc(func(ctx context.Context, c gitstore.Cmd) (string, string, error) {
		out, errOut, err := next.Run(ctx, c)
		if sub, _ := gitstore.Subcommand(c.Args); sub == "ls-remote" && err == nil {
			if f := strings.Fields(out); len(f) > 0 {
				tip = f[0]
			}
		}
		return out, errOut, err
	})
	src := gitstore.New(gitstore.Options{Dir: root, Runner: run, Cred: cred, NetTimeout: m.opt.NetTimeout, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	dir := filepath.Join(m.opt.DataDir, "moves", id+"-probe")
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	s, err := src.Scratch(ctx, dir)
	if err != nil {
		return "", err
	}
	if err := s.SetRemote(ctx, row.URL); err != nil {
		return "", err
	}
	has, err := s.HasBranch(ctx, row.Branch)
	if err != nil || !has {
		return "", err
	}
	return tip, nil
}

// wantsHistory reports that connecting to the repository of row would push
// history to it that it does not have: it is empty, or its tip is a part of the
// space's own history (as after an upload that was cut off) that does not hold
// what the remote followed now does. old is the row of that remote, or nil.
func (m *Manager) wantsHistory(ctx context.Context, id string, sp *space.Space, row, old *store.Remote, tip string) (bool, error) {
	if tip == "" {
		return true, nil
	}
	followed := old != nil && old.Connected()
	if followed && store.NormRepoURL(old.URL) == store.NormRepoURL(row.URL) {
		return false, nil // the same repository, with other credentials perhaps
	}
	root, _ := m.paths(id)
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	head := repo.Head(ctx)
	if head == "" {
		return false, nil // the space has no history yet
	}
	part, err := repo.IsAncestor(ctx, tip, head)
	if err != nil || !part {
		return false, err
	}
	if !followed {
		return true, nil
	}
	lastGood := old.LastGood
	if st, ok := sp.Remote(); ok && st.LastGood != "" {
		lastGood = st.LastGood // the stored one lags behind
	}
	if lastGood != "" {
		whole, err := repo.IsAncestor(ctx, lastGood, tip)
		return !whole, err
	}
	return true, nil
}

// plainConnectError puts a plain sentence in place of what Git and the platform
// said of a failed exchange with a remote; that is logged instead. The kind of
// the error stays.
func (m *Manager) plainConnectError(id string, err error) error {
	var ne *gitstore.NetError
	if !errors.As(err, &ne) {
		return err
	}
	msg := ne.Msg
	switch ne.Kind {
	case gitstore.KindRejected:
		msg = "the remote did not accept the push; a rule of the repository may forbid it, for example a protected branch, or somebody else wrote to it meanwhile"
	case gitstore.KindOffline:
		if strings.Contains(msg, " (") {
			msg = "could not reach the remote"
		}
	case gitstore.KindOther:
		msg = "Git could not complete the exchange with the remote"
	}
	if msg == ne.Msg {
		return err
	}
	said := ne.Msg
	var ge *gitstore.GitError
	if errors.As(err, &ge) {
		said += ": " + ge.Stderr
	}
	m.log.Warn("connecting a space to a remote failed", "space", id, "error", gitstore.Scrub(said))
	clean := &gitstore.NetError{Kind: ne.Kind, Msg: msg, Err: ne.Err}
	var ue *space.UnavailableError
	if errors.As(err, &ue) {
		return &space.UnavailableError{Msg: msg, Err: clean}
	}
	return clean
}
