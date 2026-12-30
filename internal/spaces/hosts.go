package spaces

// Partial sync is automatic (milestone 3.6): whether a space is cloned
// partially is decided by its host, not by a setting. The first time the
// server connects to a remote on a host it asks the host whether it can filter
// a fetch, remembers the answer (remote_hosts, package remotehosts) and asks
// again every 30 days (RunHostChecks). A host that can is cloned partially,
// one that cannot in full; so is every space when Git is older than 2.44, and
// every pinned space. A filtered fetch the host refuses marks it "no" and the
// connection goes on in full.
//
// Unless storage.partial.unsupported allows it, no whole copy is taken of a new
// connection's repository because its host cannot filter: the host is asked
// before anything is cloned, and the connection is refused (requireFilter).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/remotehosts"
	"petalbook.app/server/internal/store"
)

// hostCheckEvery is how often RunHostChecks looks for a host that is due.
const hostCheckEvery = time.Hour

// hostRetry is how long a host whose check failed (it could not be reached, or
// no space on it can be used to ask) is left alone.
const hostRetry = 6 * time.Hour

func (m *Manager) hostBook() *remotehosts.Book { return remotehosts.Of(m.opt.Store) }

// gitCanFilter says whether the server's Git can make partial clones (2.44).
func (m *Manager) gitCanFilter() bool {
	m.initStorage(context.Background())
	return m.st.gitPartial
}

// partialCached is whether a remote's host is known to filter, from memory
// alone: what opening a space uses, which never waits for the network.
func (m *Manager) partialCached(rawURL string) bool {
	if m.single != nil || !m.gitCanFilter() {
		return false
	}
	key := remotehosts.Key(rawURL)
	return key != "" && m.hostBook().State(context.Background(), key) == remotehosts.Yes
}

// wantPartial decides, for a connection or a restore that is about to fetch,
// whether the clone is partial: the host is asked first when it has not been.
// Full when Git is older than 2.44, when the space is pinned, when the host
// cannot filter or could not be asked.
func (m *Manager) wantPartial(ctx context.Context, id string, r *store.Remote) bool {
	if m.single != nil || !m.gitCanFilter() {
		return false
	}
	key := remotehosts.Key(r.URL)
	if key == "" {
		return false
	}
	if st, err := store.GetSpaceStorage(ctx, m.opt.Store.Q(), id); err == nil && st.Pinned {
		return false
	}
	h, err := m.probeHost(ctx, id, r, key, false)
	return err == nil && h.Partial == remotehosts.Yes
}

// probeHost asks the host of a remote, with that remote's credential, unless it
// has been asked. force asks again whatever the book says.
func (m *Manager) probeHost(ctx context.Context, id string, r *store.Remote, key string, force bool) (remotehosts.Host, error) {
	return m.hostBook().Probe(ctx, key, m.opt.Now(), force, func(ctx context.Context) (string, error) {
		return m.askHost(ctx, r, m.credential(id, r))
	})
}

// staysOnHost is whether url is on the host of the repository the space is
// connected to now. storage.partial.unsupported refuses new connections; what
// is connected may have its credentials, branch or address changed there.
func staysOnHost(old *store.Remote, url string) bool {
	return old != nil && old.Connected() && remotehosts.Key(url) == remotehosts.Key(old.URL)
}

// requireFilter is asked as a repository is about to be connected. Where the
// tenant allows whole copies it does nothing and says false. Otherwise it says
// true once the host is known to filter, asking it with cred when it has not
// said yes or no, and refuses with PartialUnsupportedError when it does not, or
// answers without saying. A host that cannot be asked fails as it is. old is
// the connection the space has, if any: changing it on its own host is not asked.
func (m *Manager) requireFilter(ctx context.Context, tenantID string, old, r *store.Remote, cred gitstore.Credential) (bool, error) {
	if m.single != nil || staysOnHost(old, r.URL) {
		return false, nil
	}
	if refuses, err := m.refusesPartial(ctx, tenantID); err != nil || !refuses {
		return false, err
	}
	key := remotehosts.Key(r.URL)
	if key == "" {
		return false, nil
	}
	if p, ok := m.opt.Connections.Get(r.Provider); ok && r.Provider != store.ProviderGit && p.Descriptor().Capabilities.PartialSync == remotehosts.Yes {
		return true, nil
	}
	book := m.hostBook()
	// An answer that said nothing is not held against the next connection.
	h, known := book.Get(ctx, key)
	h, err := book.Probe(ctx, key, m.opt.Now(), known && h.Partial == remotehosts.Unknown, func(ctx context.Context) (string, error) {
		return m.askHost(ctx, r, cred)
	})
	if err != nil {
		return false, err
	}
	if h.Partial != remotehosts.Yes {
		return false, &PartialUnsupportedError{Host: key, Provider: r.Provider}
	}
	return true, nil
}

// askHost asks a host whether it can filter a fetch with git itself: the
// advertisement of Git protocol v2 that "git ls-remote" reads lists the
// capabilities of "fetch", and "filter" is among them or it is not. It is one
// round trip with no objects, made in a scratch repository (the clone being made
// is not touched), with the credential of the remote the question is for.
func (m *Manager) askHost(ctx context.Context, r *store.Remote, cred gitstore.Credential) (string, error) {
	dir := filepath.Join(m.opt.DataDir, "probing")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(dir, "p")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	adv := &advRunner{inner: m.opt.RemoteRunner}
	repo := gitstore.New(gitstore.Options{Dir: tmp, Runner: adv, Cred: cred, NetTimeout: m.opt.NetTimeout, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	branch := r.Branch
	if branch == "" {
		branch = "main"
	}
	if err := repo.Init(ctx, branch); err != nil {
		return "", err
	}
	if err := repo.SetRemote(ctx, r.URL); err != nil {
		return "", err
	}
	if _, err := repo.HasBranch(ctx, branch); err != nil {
		return "", err
	}
	return adv.answer(), nil
}

// advRunner runs git and reads, from the packet trace of "ls-remote", what the
// host's side of the conversation said about filters. The trace goes to the
// standard error, which is dropped from what the caller sees.
type advRunner struct {
	inner gitstore.Runner
	mu    sync.Mutex
	trace string
}

func (a *advRunner) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	run := a.inner
	if run == nil {
		run = realRunner{}
	}
	sub, _ := gitstore.Subcommand(c.Args)
	if sub != "ls-remote" {
		return run.Run(ctx, c)
	}
	c.Env = append(slices.Clone(c.Env), "GIT_TRACE_PACKET=1")
	out, errOut, err := run.Run(ctx, c)
	a.mu.Lock()
	a.trace += errOut
	a.mu.Unlock()
	return out, stripTrace(errOut), err
}

type realRunner struct{}

func (realRunner) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	return gitstore.RunReal(ctx, c)
}

// stripTrace removes the lines of the packet trace from what git said.
func stripTrace(s string) string {
	if !strings.Contains(s, "packet:") {
		return s
	}
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.Contains(l, "packet:") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

var (
	// "fetch=shallow wait-for-done filter": the capabilities of protocol v2's fetch.
	fetchCaps = regexp.MustCompile(`(?m)[<>] fetch=([^\n]*)$`)
	// the first line of a protocol v0 advertisement: an object name, the ref, a
	// NUL and the capabilities.
	v0Caps = regexp.MustCompile(`(?m)[<>] [0-9a-f]{40,64} [^\n]*?(?:\\0|\x00)([^\n]*)$`)
)

// answer is what the trace says: "yes" when the host's fetch lists "filter",
// "no" when it lists its capabilities without it, "unknown" when the trace
// holds neither (a runner that is not git, a transport that traces nothing).
func (a *advRunner) answer() string {
	a.mu.Lock()
	t := a.trace
	a.mu.Unlock()
	if m := fetchCaps.FindStringSubmatch(t); m != nil {
		if slices.Contains(strings.Fields(m[1]), "filter") {
			return remotehosts.Yes
		}
		return remotehosts.No
	}
	if m := v0Caps.FindStringSubmatch(t); m != nil {
		if slices.Contains(strings.Fields(m[1]), "filter") {
			return remotehosts.Yes
		}
		return remotehosts.No
	}
	return remotehosts.Unknown
}

// RemoteHosts is every host the server has asked whether it can filter a fetch,
// from memory.
func (m *Manager) RemoteHosts(ctx context.Context) []remotehosts.Host {
	if m.single != nil {
		return nil
	}
	return m.hostBook().All(ctx)
}

// AllowedHost is one host of storage.hosts, as GET /api/account/links says it.
type AllowedHost struct {
	Host string `json:"host"`
	// PartialSync is "no" for a host found unable to filter, else empty.
	PartialSync string `json:"partialSync,omitempty"`
}

// AllowedHosts is where a remote may be, in the order of the setting, with what
// is remembered of each: from memory, no host is asked. Only hosts the setting
// names are listed, so under "*" no host that others use is told.
func (m *Manager) AllowedHosts(ctx context.Context) []AllowedHost {
	hosts := m.hostPolicy().Hosts
	out := make([]AllowedHost, 0, len(hosts))
	for _, h := range hosts {
		a := AllowedHost{Host: h}
		if m.single == nil && h != "*" && m.hostBook().State(ctx, remotehosts.ProviderKey("https", h)) == remotehosts.No {
			a.PartialSync = remotehosts.No
		}
		out = append(out, a)
	}
	return out
}

// --- a filter the host refuses -------------------------------------------------------

// filterWatch sits between the server and git and sees whether a filtered fetch
// was refused: git says it ignored the filter ("filtering not recognized by
// server"), or fails and names the filter. The host is marked "no" and what
// asked is told, so the connection can go on in full.
type filterWatch struct {
	m       *Manager
	key     string
	inner   gitstore.Runner
	refused atomic.Bool
}

func (m *Manager) watchFilter(rawURL string, inner gitstore.Runner) *filterWatch {
	return &filterWatch{m: m, key: remotehosts.Key(rawURL), inner: inner}
}

func (w *filterWatch) Run(ctx context.Context, c gitstore.Cmd) (string, string, error) {
	run := w.inner
	if run == nil {
		run = realRunner{}
	}
	out, errOut, err := run.Run(ctx, c)
	if sub, _ := gitstore.Subcommand(c.Args); sub == "fetch" && slices.Contains(c.Args, "--filter=blob:none") && refusedFilter(errOut, err) {
		w.refused.Store(true)
		w.m.hostRefused(w.key)
	}
	return out, errOut, err
}

// refusedFilter says whether what git printed, or its failure, is a host saying
// it does not filter.
func refusedFilter(stderr string, err error) bool {
	low := strings.ToLower(stderr)
	if strings.Contains(low, "filtering not recognized by server") {
		return true
	}
	if err == nil {
		return false
	}
	low += " " + strings.ToLower(err.Error())
	if !strings.Contains(low, "filter") {
		return false
	}
	for _, s := range []string{"not support", "unsupported", "not allowed", "not recognized", "disallowed", "not enabled", "invalid filter"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	return false
}

// hostRefused marks a host that refused a filter as unable to filter; the check
// of every 30 days asks it again.
func (m *Manager) hostRefused(key string) {
	if key == "" || m.single != nil {
		return
	}
	book := m.hostBook()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.closedCtx()), 10*time.Second)
	defer cancel()
	if h, ok := book.Get(ctx, key); ok && h.Partial == remotehosts.No {
		return
	}
	if err := book.Put(ctx, key, remotehosts.No, m.opt.Now()); err != nil {
		m.log.Warn("could not record that a host does not filter", "host", key, "error", err)
	}
}

// connectRemote makes a connection with the options of the remote, asking its
// host first when it has not been asked, and, when the host refuses the filter,
// once more in full. A repository this server has just made is empty: asking its
// host would only add requests to a connection that has nothing to fetch (ask
// is false), and the host is asked at the next connection that does. With
// filtered set (requireFilter) a refused filter is not answered with a whole
// copy but with PartialUnsupportedError.
func (m *Manager) connectRemote(ctx context.Context, id string, r *store.Remote, ask, filtered bool, do func(space.RemoteOptions) error) error {
	ro := m.remoteOptions(id, r)
	if ask {
		ro.Partial = m.wantPartial(ctx, id, r)
	}
	w, _ := ro.Runner.(*filterWatch)
	err := do(*ro)
	if err != nil && ro.Partial && w != nil && w.refused.Load() {
		if filtered {
			return &PartialUnsupportedError{Host: remotehosts.Key(r.URL), Provider: r.Provider}
		}
		ro.Partial = false
		return do(*ro)
	}
	return err
}

// --- the check of every 30 days --------------------------------------------------------

// RunHostChecks asks the hosts whose answer is a month old again, one host at a
// time, until ctx ends. A host is asked with the credential of a space that
// follows a remote on it.
func (m *Manager) RunHostChecks(ctx context.Context) {
	if m.single != nil {
		return
	}
	t := time.NewTicker(hostCheckEvery)
	defer t.Stop()
	work := periodic.Of(m.opt.Store)
	work.Add(periodic.RemoteHosts, hostCheckEvery, 0)
	for {
		// A host that cannot be asked is no failure of the work: it is asked again later.
		_ = work.Run(ctx, periodic.RemoteHosts, func() error { m.CheckHosts(ctx); return nil })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// CheckHosts asks every host that is due, one after the other, and reports how
// many were asked. A host that cannot be asked is left for hostRetry.
func (m *Manager) CheckHosts(ctx context.Context) int {
	if m.single != nil || !m.gitCanFilter() {
		return 0
	}
	n := 0
	for ctx.Err() == nil {
		h, ok := m.dueHost(ctx)
		if !ok {
			return n
		}
		if m.checkHost(ctx, h) {
			n++
		}
	}
	return n
}

// dueHost is the host that has waited longest for its check and is not being left alone.
func (m *Manager) dueHost(ctx context.Context) (remotehosts.Host, bool) {
	now := m.opt.Now()
	var best remotehosts.Host
	found := false
	m.hc.mu.Lock()
	defer m.hc.mu.Unlock()
	for _, h := range m.hostBook().All(ctx) {
		if !remotehosts.Stale(h, now) {
			continue
		}
		if at, ok := m.hc.failed[h.Host]; ok && now.Sub(at) < hostRetry {
			continue
		}
		if found && !h.Checked.Before(best.Checked) {
			continue
		}
		best, found = h, true
	}
	return best, found
}

// hostChecks remembers which hosts could not be asked lately.
type hostChecks struct {
	mu     sync.Mutex
	failed map[string]time.Time
}

func (m *Manager) checkHost(ctx context.Context, h remotehosts.Host) bool {
	rows, err := store.RemotesLike(ctx, m.opt.Store.Q(), strings.TrimPrefix(h.Host, "file://"), 20)
	if err == nil {
		for _, r := range rows {
			if remotehosts.Key(r.URL) != h.Host {
				continue
			}
			row, gerr := store.GetRemote(ctx, m.opt.Store.Q(), r.SpaceID, store.RoleContent)
			if gerr != nil || !row.Connected() {
				continue
			}
			if _, perr := m.probeHost(ctx, r.SpaceID, row, h.Host, true); perr == nil {
				return true
			} else if errors.Is(perr, context.Canceled) {
				return false
			}
		}
	}
	m.hc.mu.Lock()
	if m.hc.failed == nil {
		m.hc.failed = map[string]time.Time{}
	}
	m.hc.failed[h.Host] = m.opt.Now()
	m.hc.mu.Unlock()
	return false
}
