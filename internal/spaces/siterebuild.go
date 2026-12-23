package spaces

// Rebuilding spaces from the site's storage organisation (3.6, docs/api.md
// "The repository knows its space"). The repositories there carry their own
// identity (.petalbook/space.yml has the space's id and tenant, the description
// say them again), so that if the server's data is lost the spaces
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
	"sort"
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
	plan := sitePlan(*t)
	plan.UserID = adminID
	if err := m.takeOutbound(ctx, store.DefaultTenantID); err != nil {
		return res, err
	}
	listed, err := so.ListOrgRepos(ctx, plan)
	if err != nil {
		return res, err
	}
	type pair struct {
		content, assets *connections.ListedRepo
		id              repoIdentity
	}
	byID := map[string]*pair{}
	var order []string
	for i := range listed {
		r := &listed[i]
		id, ok := identityOfDescription(r.Description)
		if !ok {
			continue // a repository of another kind
		}
		if !id.assets {
			// The file says it again, and is what the server trusts first.
			b, err := so.ReadRepoFile(ctx, plan, &r.Repo, ".petalbook/space.yml")
			if err == nil && len(b) == 0 {
				// A repository a failed try left empty is no space.
				if ru, ok := so.(connections.RepoReuser); ok {
					if empty, eerr := ru.EmptyRepo(ctx, plan, &r.Repo, r.Private); eerr == nil && empty != nil {
						continue
					}
				}
			}
			if err == nil && len(b) > 0 {
				var y spaceYML
				if yaml.Unmarshal(b, &y) == nil {
					if y.ID != "" {
						id.spaceID = y.ID
					}
					if y.Tenant != "" {
						id.tenantID = y.Tenant
					}
					if strings.TrimSpace(y.Name) != "" {
						id.name = strings.TrimSpace(y.Name)
					}
				}
			}
		}
		if !page.ValidID(id.spaceID) {
			p.Fail(store.JobFailure{ID: r.FullName, Error: "its space id is not one this server makes", Code: "invalid"})
			continue
		}
		pr := byID[id.spaceID]
		if pr == nil {
			pr = &pair{}
			byID[id.spaceID] = pr
			order = append(order, id.spaceID)
		}
		if id.assets {
			pr.assets = r
		} else {
			pr.content, pr.id = r, id
		}
	}
	// An attachment repository a later try used again keeps the description of
	// the try that made it: it is found by its name, the space's with -assets.
	for _, sid := range order {
		pr := byID[sid]
		if pr.content != nil || pr.assets == nil {
			continue
		}
		for _, other := range byID {
			if other.content != nil && other.assets == nil && strings.EqualFold(other.content.FullName+"-assets", pr.assets.FullName) {
				other.assets = pr.assets
				break
			}
		}
	}
	sort.Strings(order)
	var todo []string
	for _, sid := range order {
		pr := byID[sid]
		if pr.content == nil {
			continue // an attachment repository whose space repository is not here
		}
		known, err := store.SpaceKnown(ctx, q, sid)
		if err != nil {
			return res, err
		}
		if known {
			res.Known++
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
		p.Item(pr.content.FullName)
		made, err := m.rebuildOne(ctx, t, admin, sid, pr.id, &pr.content.Repo, assetsOf(pr.assets))
		if err != nil {
			p.Fail(store.JobFailure{ID: pr.content.FullName, Error: errText(err)})
			continue
		}
		res.Made = append(res.Made, *made)
		p.Step(1, 0)
	}
	return res, nil
}

func assetsOf(r *connections.ListedRepo) *connections.Repo {
	if r == nil {
		return nil
	}
	return &r.Repo
}

// rebuildOne makes the space spaceID again from its repository, owned by the
// administrator. Nothing stays on the server unless every step worked.
func (m *Manager) rebuildOne(ctx context.Context, t *store.StorageTarget, admin *store.User, spaceID string, id repoIdentity, repo, arepo *connections.Repo) (*RebuiltSpace, error) {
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
	if err := m.connectRemote(ctx, spaceID, &row, true, func(ro space.RemoteOptions) error { return m.connectRetry(ctx, stg.sp, ro) }); err != nil {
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
		if err := store.InsertSpace(ctx, q, tenantID, spaceID, stg.Name(), "", inbox, now); err != nil {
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
