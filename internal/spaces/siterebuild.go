package spaces

// Rebuilding spaces from the site's storage organisation (3.6, docs/api.md
// "The repository knows its space"). The repositories there carry their own
// identity (.petalbook/space.yml has the space's id and tenant, the description
// says them again), so that if the server's data is lost the spaces
// can be made again. The rebuild is a job of a site administrator: it lists the
// organisation's repositories that carry such a description and, for each one
// whose space id the server does not know, makes the space again from the
// repository (its pages and history; its attachment repository when there is
// one), in the tenant its space.yml names, or in the default tenant when that
// tenant is gone. Members, roles, favourites and settings are not in a
// repository: a rebuilt space has the administrator who ran the rebuild as its
// only owner, and the job lists every space it made. A space id the server
// knows (live, or in the recycle bin) is left alone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// RebuildKind is the kind of the job that rebuilds spaces from the site's
// storage organisation.
const RebuildKind = store.JobSiteRebuild

// RebuiltSpace is a space the rebuild made.
type RebuiltSpace struct {
	Space string `json:"space"`
	Name  string `json:"name"`
	// Tenant is where the space was made; Wanted is the tenant its repository
	// names when that is another (it is gone, or the administrator is not in it).
	Tenant           string `json:"tenant"`
	Wanted           string `json:"wanted,omitempty"`
	Repository       string `json:"repository"`
	AssetsRepository string `json:"assetsRepository,omitempty"`
}

// RebuildResult is the result of the job.
type RebuildResult struct {
	Made []RebuiltSpace `json:"made"`
	// Known is how many repositories were left alone because the server knows
	// their space.
	Known int `json:"known"`
}

type rebuildParams struct{}

// rebuildTimeout bounds the making of one space from its repository.
const rebuildTimeout = 10 * time.Minute

// personInTenant is store.PersonInTenant on the manager's store.
func (m *Manager) personInTenant(ctx context.Context, userID, tenantID string) (bool, error) {
	return store.PersonInTenant(ctx, m.opt.Store.Q(), userID, tenantID)
}

// StartSiteRebuild queues the rebuild, to be run as the administrator who asks
// (they become the owner of every space it makes). One at a time.
func (m *Manager) StartSiteRebuild(ctx context.Context, by, byName, capacity string) (*store.Job, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	if _, err := m.siteTarget(ctx); err != nil {
		return nil, err
	}
	params, _ := json.Marshal(rebuildParams{})
	j, err := m.runner().Enqueue(ctx, store.Job{ID: store.NewJobID(m.opt.Now()), TenantID: store.DefaultTenantID, Kind: RebuildKind, LockKey: "site-rebuild",
		MadeBy: by, MadeByName: byName, Capacity: capacity, SiteOnly: true, Params: params})
	if errors.Is(err, store.ErrJobLocked) {
		return nil, fmt.Errorf("%w: the site's storage organization is being rebuilt already", ErrMoveBusy)
	}
	return j, err
}

type rebuildKind struct{ m *Manager }

func (rebuildKind) Class() jobs.Class { return jobs.IO }

// Recover: a rebuild survives nothing; what it made is made, and a second run
// leaves those alone (their ids are known).
func (rebuildKind) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Interrupt }

func (k rebuildKind) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(k.m.closedCtx(), cancel)()
	res, err := k.m.rebuildFromSite(ctx, j.MadeBy, p)
	if res != nil {
		b, _ := json.Marshal(res)
		p.SetResult(b)
	}
	if err != nil && ctx.Err() == nil {
		k.m.log.Warn("rebuilding spaces from the site's storage organization failed", "error", err)
		return errors.New(errText(err))
	}
	return err
}

// repoIdentity is what a repository says of its space.
type repoIdentity struct {
	spaceID, tenantID, name string
	assets                  bool
}

var (
	descRe  = regexp.MustCompile(`^PetalBook (space|attachments of space) "(.*)" \(([A-Za-z0-9]+), tenant ([A-Za-z0-9]+)\)$`)
	descRe2 = regexp.MustCompile(`^PetalBook (space|attachments of space) (.*) \(([A-Za-z0-9]+), tenant ([A-Za-z0-9]+)\)$`)
)

// identityOfDescription reads the description a repository of the site's
// organisation was made with.
func identityOfDescription(desc string) (repoIdentity, bool) {
	m := descRe.FindStringSubmatch(desc)
	if m == nil {
		m = descRe2.FindStringSubmatch(desc)
	}
	if m == nil {
		return repoIdentity{}, false
	}
	name := m[2]
	if uq, err := unquote(name); err == nil {
		name = uq
	}
	return repoIdentity{name: name, spaceID: m[3], tenantID: m[4], assets: m[1] != "space"}, true
}

// unquote undoes the Go quoting the description's name was written with.
func unquote(s string) (string, error) {
	var out string
	err := json.Unmarshal([]byte(`"`+s+`"`), &out)
	return out, err
}

// spaceFile is the file by which a repository knows its space.
const spaceFile = ".petalbook/space.yml"

// spaceYML is what the rebuild reads of .petalbook/space.yml.
type spaceYML struct {
	ID     string `yaml:"id"`
	Tenant string `yaml:"tenant"`
	Name   string `yaml:"name"`
}

func (m *Manager) rebuildFromSite(ctx context.Context, adminID string, p *jobs.Progress) (*RebuildResult, error) {
	res := &RebuildResult{Made: []RebuiltSpace{}}
	q := m.opt.Store.Q()
	t, err := m.siteTarget(ctx)
	if err != nil {
		return res, err
	}
	admin, err := store.GetUser(ctx, q, store.AllTenants(), adminID)
	if err != nil {
		return res, fmt.Errorf("the administrator who asked is not found: %w", err)
	}
	if admin.Disabled {
		return res, errors.New("the administrator who asked is disabled")
	}
	so, err := m.siteOrg(t.ProviderID)
	if err != nil {
		return res, err
	}
	if err := m.takeOutbound(ctx, store.DefaultTenantID); err != nil {
		return res, err
	}
	if err := m.followRename(ctx, so, t); err != nil {
		return res, err
	}
	plan := sitePlan(*t)
	plan.UserID = adminID
	listed, err := so.ListOrgRepos(ctx, plan)
	if err != nil {
		return res, err
	}
	type pair struct {
		content, assets []*connections.ListedRepo
		id              repoIdentity
	}
	fail := func(r *connections.ListedRepo, code, why string) {
		p.Fail(store.JobFailure{ID: r.FullName, Error: why, Code: code})
	}
	recorded := map[int64]bool{}
	byID := map[string]*pair{}
	var order []string
	for i := range listed {
		r := &listed[i]
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		id, ok := identityOfDescription(r.Description)
		if !ok || r.Fork {
			continue // a repository of another kind, or a copy that took the description
		}
		// One whose space was purged here, or that the server let go, is no
		// space to make again; nor is what a failed try left, which may be a copy.
		over, left, recs, err := onRecord(ctx, q, t.ProviderID, r.ID)
		if err != nil {
			return res, err
		}
		if over {
			continue
		}
		if left {
			if empty, err := holdsNothing(ctx, so, plan, r); err != nil {
				fail(r, "unreadable", errText(err))
			} else if !empty {
				fail(r, "leftover", "a creation or a move that did not finish left it here: no space is made of it")
			}
			continue
		}
		recorded[r.ID] = recs > 0
		if !id.assets {
			var empty bool
			if id, empty, err = m.identityInRepo(ctx, so, plan, r, id); err != nil {
				fail(r, "unreadable", errText(err))
				continue
			}
			if empty {
				continue // a failed try left it, or its space was deleted for good
			}
		}
		if !page.ValidID(id.spaceID) {
			fail(r, "invalid", "its space id is not one this server makes")
			continue
		}
		pr := byID[id.spaceID]
		if pr == nil {
			pr = &pair{}
			byID[id.spaceID] = pr
			order = append(order, id.spaceID)
		}
		if id.assets {
			pr.assets = append(pr.assets, r)
		} else {
			pr.content, pr.id = append(pr.content, r), id
		}
	}
	sort.Strings(order)
	var todo []string
	for _, sid := range order {
		pr := byID[sid]
		known, err := store.SpaceKnown(ctx, q, sid)
		if err != nil {
			return res, err
		}
		if known {
			if len(pr.content) > 0 {
				res.Known++
			}
			continue
		}
		if len(pr.content) > 1 || len(pr.assets) > 1 {
			// Which one is the space's nobody here can say: none is taken.
			for _, r := range slices.Concat(pr.content, pr.assets) {
				fail(r, "duplicate", "more than one repository says it is of the space "+sid+": "+repoNames(pr.content, pr.assets))
			}
			continue
		}
		if len(pr.content) == 0 {
			// Its name may be like a space's, and still it is another's.
			if gone, err := emptiedBefore(ctx, so, plan, pr.assets[0]); err == nil && gone {
				continue
			}
			fail(pr.assets[0], "no_space", "it holds the attachments of the space "+sid+", whose own repository is not here")
			continue
		}
		todo = append(todo, sid)
	}
	p.SetTotal(int64(len(todo)), 0)
	for _, sid := range todo {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		pr := byID[sid]
		p.Item(pr.content[0].FullName)
		made, err := m.rebuildOne(ctx, t, admin, sid, pr.id, &pr.content[0].Repo, assetsOf(pr.assets), recorded)
		if err != nil {
			p.Fail(store.JobFailure{ID: pr.content[0].FullName, Error: errText(err)})
			continue
		}
		res.Made = append(res.Made, *made)
		p.Step(1, 0)
	}
	return res, nil
}

// followRename gives the site's target the login its organisation has now: the
// repositories are listed by their owner. The account's id decides that it is
// the same organisation; another one is refused.
func (m *Manager) followRename(ctx context.Context, so connections.SiteOrg, t *store.StorageTarget) error {
	id, login, err := so.OrgAccount(ctx, sitePlan(*t))
	if err != nil {
		return err
	}
	if t.NamespaceID == "" && strings.EqualFold(login, t.Namespace) {
		return nil // a target from before the id was kept
	}
	if strconv.FormatInt(id, 10) != t.NamespaceID {
		return errors.New("the App's installation is on another GitHub account than the site's storage organization: check the organization first")
	}
	if login == "" || login == t.Namespace {
		return nil
	}
	if err := store.RenameTargetNamespace(ctx, m.opt.Store.Q(), t.ID, login); err != nil {
		return err
	}
	t.Namespace = login
	return nil
}

func assetsOf(l []*connections.ListedRepo) *connections.Repo {
	if len(l) == 0 {
		return nil
	}
	return &l[0].Repo
}

func repoNames(lists ...[]*connections.ListedRepo) string {
	var out []string
	for _, r := range slices.Concat(lists...) {
		out = append(out, r.FullName)
	}
	return strings.Join(out, ", ")
}

// onRecord is what the site's targets have on record of a repository, by its
// id: over says that its space is gone for good, or left it; left that a
// creation or a move that did not finish made it; n is how many records it has.
func onRecord(ctx context.Context, q store.Q, provider string, repoID int64) (over, left bool, n int, err error) {
	recs, err := store.SiteTargetRepos(ctx, q, provider, repoID)
	for _, r := range recs {
		switch r.State {
		case store.TargetRepoBehind, store.TargetRepoReleased, store.TargetRepoWaiting:
			over = true
		case store.TargetRepoMade, store.TargetRepoLeft:
			left = true
		}
	}
	return over, left, len(recs), err
}

// holdsNothing says whether a repository has no commit, or was emptied.
func holdsNothing(ctx context.Context, so connections.SiteOrg, plan *connections.Plan, r *connections.ListedRepo) (bool, error) {
	h, err := so.OrgRepoHead(ctx, plan, &r.Repo)
	if err != nil {
		return false, fmt.Errorf("the repository could not be read: %w", err)
	}
	return !h.Others && (h.None || h.Blank && strings.HasPrefix(h.Message, emptiedPrefix)), nil
}

// emptiedBefore says whether the server took a repository's content away: its
// space was deleted for good, which its description does not say.
func emptiedBefore(ctx context.Context, so connections.SiteOrg, plan *connections.Plan, r *connections.ListedRepo) (bool, error) {
	h, err := so.OrgRepoHead(ctx, plan, &r.Repo)
	return err == nil && h.Blank && strings.HasPrefix(h.Message, emptiedPrefix), err
}

// identityInRepo is what a space's repository says of its space: what its
// .petalbook/space.yml has decides, and the description (said) counts only when
// the repository has commits and no such file. empty is a repository without a
// commit, or one the server emptied. A file that cannot be read, or that names no space, is an error: the
// description may be of another space, when a failed try's repository was used
// again.
func (m *Manager) identityInRepo(ctx context.Context, so connections.SiteOrg, plan *connections.Plan, r *connections.ListedRepo, said repoIdentity) (id repoIdentity, empty bool, err error) {
	b, err := so.ReadRepoFile(ctx, plan, &r.Repo, spaceFile)
	if err != nil {
		return said, false, fmt.Errorf("its %s could not be read: %w", spaceFile, err)
	}
	if b == nil {
		if ru, ok := so.(connections.RepoReuser); ok {
			e, err := ru.EmptyRepo(ctx, plan, &r.Repo, r.Private)
			if err != nil {
				return said, false, fmt.Errorf("the repository could not be read: %w", err)
			}
			if e != nil {
				return said, true, nil
			}
		}
		gone, err := emptiedBefore(ctx, so, plan, r)
		if err != nil {
			return said, false, fmt.Errorf("the repository could not be read: %w", err)
		}
		return said, gone, nil
	}
	var y spaceYML
	if err := yaml.Unmarshal(b, &y); err != nil || y.ID == "" {
		return said, false, errors.New("its " + spaceFile + " does not say which space it is of")
	}
	id = said
	id.spaceID = y.ID
	if y.Tenant != "" {
		id.tenantID = y.Tenant
	}
	if n := strings.TrimSpace(y.Name); n != "" {
		id.name = n
	}
	return id, false, nil
}

var errRebuildOverrun = errors.New("the space or its repositories changed on the server while they were read")

// rebuildOne makes the space spaceID again from its repository, owned by the
// administrator. Nothing stays on the server unless every step worked. recorded
// says which of the repositories were on record when they were listed.
func (m *Manager) rebuildOne(ctx context.Context, t *store.StorageTarget, admin *store.User, spaceID string, id repoIdentity, repo, arepo *connections.Repo, recorded map[int64]bool) (*RebuiltSpace, error) {
	q := m.opt.Store.Q()
	gh, err := m.provider(t.ProviderID)
	if err != nil {
		return nil, err
	}
	if err := m.hostAllowed(gh); err != nil {
		return nil, err
	}
	name, err := ValidName(id.name)
	if err != nil {
		name = repo.Name
		if name, err = ValidName(name); err != nil {
			return nil, err
		}
	}
	// Which tenant: the one the repository names, when it exists and the
	// administrator is in it (they are the space's owner, and an owner is a
	// person of the space's tenant); else the default tenant.
	tenantID := store.DefaultTenantID
	wanted := ""
	if id.tenantID != "" && id.tenantID != store.DefaultTenantID {
		if _, err := store.GetTenant(ctx, q, id.tenantID); err == nil {
			in, perr := m.personInTenant(ctx, admin.ID, id.tenantID)
			if perr != nil {
				return nil, perr
			}
			if in {
				tenantID = id.tenantID
			}
		}
		if tenantID != id.tenantID {
			wanted = id.tenantID
		}
	}
	for _, r := range []*connections.Repo{repo, arepo} {
		if r == nil {
			continue
		}
		inUse, err := store.RepoInUse(ctx, q, t.ProviderID, r.ID, gh.RepoURL(r.Owner, r.Name), spaceID, "")
		if err != nil {
			return nil, err
		}
		if inUse {
			return nil, errors.New("the repository " + r.FullName + " is the remote of a space already")
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rebuildTimeout)
	defer cancel()
	plan := sitePlan(*t)
	plan.UserID = admin.ID
	cred, err := gh.ChooseCredential(ctx, plan, repo)
	if err != nil {
		return nil, err
	}
	var acred *connections.Cred
	if arepo != nil {
		if acred, err = gh.ChooseCredential(ctx, plan, arepo); err != nil {
			return nil, err
		}
	}
	stg, err := m.stageAs(spaceID, name, IdentityOf(*admin), nil)
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			stg.Abort()
		}
	}()
	m.mu.Lock()
	m.staging[spaceID] = true
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.staging, spaceID); m.mu.Unlock() }()
	row := store.Remote{SpaceID: spaceID, URL: gh.RepoURL(repo.Owner, repo.Name), Branch: "main", CredType: CredConnection, Provider: t.ProviderID, State: store.RemoteOK,
		Via: cred.Via, InstallationID: cred.InstallationID, RepoID: cred.RepoID, CredUserID: cred.UserID, TargetID: t.ID, Updated: m.opt.Now()}
	if err := m.connectRemote(ctx, spaceID, &row, true, false, func(ro space.RemoteOptions) error { return m.connectRetry(ctx, stg.sp, ro) }); err != nil {
		return nil, fmt.Errorf("the repository could not be read: %w", err)
	}
	var arow *store.Remote
	if arepo != nil {
		arow = &store.Remote{SpaceID: spaceID, Role: store.RoleAssets, URL: gh.RepoURL(arepo.Owner, arepo.Name), Branch: "main", CredType: CredConnection, Provider: t.ProviderID,
			State: store.RemoteOK, Via: acred.Via, InstallationID: acred.InstallationID, RepoID: acred.RepoID, CredUserID: acred.UserID, TargetID: t.ID, Used: store.AssetsUsed, Updated: m.opt.Now()}
		if err := m.probeAssetsRepo(ctx, spaceID, arow); err != nil {
			os.RemoveAll(m.assetsDir(spaceID))
			return nil, fmt.Errorf("the attachment repository could not be read: %w", err)
		}
	}
	st, _ := stg.sp.Remote()
	row.State, row.LastGood, row.LastSync = st.State, st.LastGood, st.LastSync
	inbox, err := stg.settleInbox(store.DefaultInbox)
	if err != nil {
		return nil, err
	}
	now := m.opt.Now()
	m.createMu.Lock()
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockProvider(ctx, q, t.ProviderID); err != nil {
			return err
		}
		// Reading took its time, and this look is the one that counts. The space
		// first: a purge writes down what becomes of the repositories before the
		// space is gone from the recycle bin.
		if known, err := store.SpaceKnown(ctx, q, spaceID); err != nil {
			return err
		} else if known {
			return errRebuildOverrun
		}
		for _, r := range []*connections.Repo{repo, arepo} {
			if r == nil {
				continue
			}
			over, left, n, err := onRecord(ctx, q, t.ProviderID, r.ID)
			if err != nil {
				return err
			}
			if over || left || recorded[r.ID] && n == 0 {
				return errRebuildOverrun
			}
		}
		if err := store.InsertSpace(ctx, q, tenantID, spaceID, stg.Name(), "", inbox, store.AttachmentsGit, now); err != nil {
			return err
		}
		// It is not a new space, and whoever it belongs to is not known yet: an
		// administrator takes the exemption away.
		if err := store.SetSpaceExempt(ctx, q, spaceID, true); err != nil {
			return err
		}
		if err := store.AddMember(ctx, q, spaceID, admin.ID, perm.Owner, now); err != nil {
			return err
		}
		if arow != nil {
			if err := store.PutRemote(ctx, q, *arow); err != nil {
				return err
			}
		}
		for _, r := range []struct {
			repo *connections.Repo
			role string
		}{{repo, store.RoleContent}, {arepo, store.RoleAssets}} {
			if r.repo == nil {
				continue
			}
			rec := store.TargetRepo{TargetID: t.ID, RepoID: r.repo.ID, FullName: r.repo.FullName, Role: r.role, SpaceID: spaceID, State: store.TargetRepoUsed, Created: now}
			if err := store.PutTargetRepo(ctx, q, rec); err != nil {
				return err
			}
		}
		if err := store.PutRemote(ctx, q, row); err != nil {
			return err
		}
		return store.QueueSizeNow(ctx, q, spaceID)
	})
	m.createMu.Unlock()
	if err != nil {
		os.RemoveAll(m.assetsDir(spaceID))
		return nil, fmt.Errorf("the space could not be recorded: %w", err)
	}
	committed = true
	m.markDisabled(spaceID, false) // a flag of an earlier life of this id (it was deleted here) is not this space's
	stg.Commit(admin.ID)
	m.usageAdded(ctx, store.Touched{UserID: admin.ID, TenantID: tenantID})
	m.setSync(spaceID, row.State)
	m.markCache(spaceID, stg.sp)
	if arow != nil {
		m.noteConnected(spaceID, true)
		if r, _, err := m.assetRepo(ctx, spaceID); err == nil && r != nil {
			stg.sp.SetAssets(backend{m, spaceID, r})
		}
	}
	m.schedulePull(spaceID)
	out := &RebuiltSpace{Space: spaceID, Name: stg.Name(), Tenant: tenantID, Wanted: wanted, Repository: repo.FullName}
	if arepo != nil {
		out.AssetsRepository = arepo.FullName
	}
	return out, nil
}
