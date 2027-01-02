package spaces

// Moving a space to another organisation (5.14 part 3, docs/api.md "Moving
// spaces and organisations"): the plan (what a move would do, with nothing
// done), and the move itself, whose database part is one transaction
// (store.MoveSpaceTenant) so a space is never in two tenants or in none. What
// follows it (publishing turned off, the webhook made again, a storage move)
// is done by the caller's job from the state the rows are in, and may be done
// again after a crash.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// ErrMoveSameTenant: the space is in the tenant already (409 conflict).
var ErrMoveSameTenant = errors.New("the space is in that organization already")

// TenantMovePlan is what moving a space to a tenant would do.
type TenantMovePlan struct {
	SpaceID, Name string
	From, To      string
	Preview       store.SpaceMovePreview
	// Bytes and Pages are what the space counts for the target's quotas.
	Bytes, Pages int64
	// Storage says whether the space's storage mode is not one the target allows
	// (or is at the source's own storage target), and where the move would put it
	// (To "" with Blocked: there is no place that works).
	Storage StorageNeed
	// Attachments is where the space keeps its attachments, and whether the target allows
	// that place.
	Attachments TenantAttachments
	// Quota is the refusal the move would meet (nil: it fits).
	Quota *QuotaError
	// Publishing is what the move turns off.
	PublishSite, PublishGithub bool
	PublishSlug                string
	// Access is the space's stored organisation access, which the move ends.
	Access settings.Access
}

// StorageNeed is whether a moved space's files must move to another storage place.
type StorageNeed struct {
	Needed  bool
	From    string
	To      string
	Blocked bool
	// OneWay is the refusal of a place that is no repository of its own, for a
	// space that has one and is asked for one; nil when the space may go there.
	OneWay *RequiredError
}

// TenantAttachments is what a move to another organisation finds of a space's attachments.
// They stay where they are, or go where a move of the files takes them.
type TenantAttachments struct {
	// Place is a value of the setting storage.assets: "space" (the space itself, or the
	// server's disk), "repository" or "bucket". It is where they are to be after the move.
	Place string
	// Files is how many they are, -1 when nobody has counted them.
	Files, Bytes int64
	// Blocked: there are some, and the target does not allow the place, or (Unreachable)
	// they are in a repository that is read through a connection the space leaves behind.
	Blocked, Unreachable bool
}

const (
	codeAttachmentsNotAllowed  = "attachments_not_allowed"
	codeAttachmentsUnreachable = "attachments_unreachable"
)

// Code is what the refusal is called.
func (e *AttachmentsNotAllowedError) Code() string {
	if e.Unreachable {
		return codeAttachmentsUnreachable
	}
	return codeAttachmentsNotAllowed
}

// AttachmentsNotAllowedError refuses a move to an organisation whose rule does not allow
// where a space's attachments are kept (409 attachments_not_allowed), or could not read them
// there (attachments_unreachable). Spaces is how many
// spaces have such, more than one for a merge.
type AttachmentsNotAllowedError struct {
	TenantAttachments
	Spaces int
}

func (e *AttachmentsNotAllowedError) Error() string {
	if e.Unreachable {
		return "The attachments are in a repository that the space can only read where it is now. Move the space or its attachments to the server first."
	}
	if e.Spaces > 1 {
		return fmt.Sprintf("The organization does not allow the place where %d of the spaces keep their attachments. Move those attachments first, or change the organization's setting.", e.Spaces)
	}
	where := map[string]string{"space": "with the space", "repository": "in a repository of their own", "bucket": "in the bucket"}[e.Place]
	return "The organization does not allow attachments " + where + ", where this space has them. Move them first, or change the organization's setting."
}

// Refusal is the refusal of the move for its attachments, nil when they may stay.
func (a TenantAttachments) Refusal() error {
	if !a.Blocked {
		return nil
	}
	return &AttachmentsNotAllowedError{TenantAttachments: a, Spaces: 1}
}

// attachmentsIn is where the attachments of the space are once it is in an organisation
// with the policy, its files moved as need says. A space without a remote keeps them on
// the server with it, which no rule forbids: the setting is about spaces that have one.
// manages says whether a person manages the space then.
func (m *Manager) attachmentsIn(ctx context.Context, id, to string, need StorageNeed, pol AssetsPolicy, manages func(user string) (bool, error)) (TenantAttachments, error) {
	q := m.opt.Store.Q()
	a := TenantAttachments{Place: "space", Files: -1}
	place, err := m.placeOf(ctx, id)
	if err != nil {
		return a, err
	}
	remote := func(role string) (*store.Remote, error) {
		r, err := store.GetRemote(ctx, q, id, role)
		if errors.Is(err, store.ErrNotFound) || err == nil && !r.Connected() {
			return nil, nil
		} else if err != nil {
			return nil, errPlaceUnknown(err)
		}
		return r, nil
	}
	assets, err := remote(store.RoleAssets)
	if err != nil {
		return a, err
	}
	switch {
	case place != store.AttachmentsGit:
		if a.Files, a.Bytes, err = m.diskWeight(ctx, id); err != nil {
			return a, err
		}
		if place == store.AttachmentsBucket {
			a.Place = "bucket"
		} else if assets != nil && !assets.MovedBack() {
			a.Place = "repository" // they are on their way there
		} else if need.Needed && need.To != ModeServer && pol.Default == "repository" {
			a.Place = "repository" // the move of the files takes them there
		}
	case assets != nil && !assets.MovedBack():
		a.Place = "repository"
	}
	server := need.Needed && need.To == ModeServer
	if !need.Needed {
		content, err := remote(store.RoleContent)
		if err != nil {
			return a, err
		}
		server = content == nil
	}
	// A space on the server has no remote to read the bucket through.
	ok := slices.Contains(pol.Allowed, a.Place)
	if server {
		ok = a.Place != "bucket"
	}
	if place == store.AttachmentsGit && a.Place == "repository" {
		reads, err := m.readableIn(ctx, assets, to, manages)
		if err != nil {
			return a, err
		}
		a.Unreachable = !reads
	}
	if ok && !a.Unreachable {
		return a, nil
	}
	if place == store.AttachmentsGit {
		if a, err = m.weighAttachments(ctx, a, id); err != nil {
			return a, err
		}
	}
	a.Blocked = a.Files != 0
	a.Unreachable = a.Unreachable && a.Blocked
	return a, nil
}

// readableIn reports whether the space can read its attachment repository once it is in the
// organisation: one it reads through the installation of the organisation it leaves, or as a
// person who does not manage it there, it cannot.
func (m *Manager) readableIn(ctx context.Context, assets *store.Remote, to string, manages func(user string) (bool, error)) (bool, error) {
	if assets.CredType != CredConnection {
		return true, nil
	}
	q := m.opt.Store.Q()
	if assets.TargetID != "" {
		if t, err := store.GetStorageTarget(ctx, q, assets.TargetID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, err
		} else if err == nil && t.Owner == store.SiteOwner {
			return true, nil // through the site's, wherever the space is
		}
	}
	if assets.Via != connections.ViaApp {
		if to != store.DefaultTenantID && m.githubProvider(assets.Provider) {
			return false, nil // an organisation's space is read through its own installation
		}
		return manages(assets.CredUserID)
	}
	in, err := store.GetGitHubInstallation(ctx, q, assets.Provider, assets.InstallationID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if to == store.DefaultTenantID {
		if assets.CredUserID == "" || in.OwnerUser != assets.CredUserID {
			return false, nil
		}
		return manages(assets.CredUserID)
	}
	return in.OwnerTenant == to, nil
}

// weighAttachments counts what a space has in its attachment repository, or measures what
// it has in itself: a.Files is 0 for none.
func (m *Manager) weighAttachments(ctx context.Context, a TenantAttachments, id string) (TenantAttachments, error) {
	if a.Place == "repository" {
		r, _, err := m.assetRepo(ctx, id)
		if err != nil || r == nil || !r.Known() {
			return a, nil // it has one, and what is in it cannot be told
		}
		a.Files, a.Bytes = 0, 0
		for rel := range r.Files() {
			a.Files++
			if info, ok := r.Lookup(rel); ok && info.Size > 0 {
				a.Bytes += info.Size
			}
		}
		return a, nil
	}
	size := func() (known bool, err error) {
		var n int
		err = m.opt.Store.Q().QueryRow(ctx, `SELECT asset_size, CASE WHEN size_bytes IS NULL THEN 0 ELSE 1 END FROM spaces WHERE id = ?`, id).Scan(&a.Bytes, &n)
		return n != 0, err
	}
	known, err := size()
	if err != nil {
		return a, err
	}
	if !known {
		if _, _, err := m.Resize(ctx, store.AllTenants(), id); err != nil {
			return a, err
		}
		if _, err := size(); err != nil {
			return a, err
		}
	}
	if a.Bytes == 0 {
		a.Files = 0
	}
	return a, nil
}

// MergeBlocker is a space that keeps an organization from a merge: its attachments
// are where the other does not allow them, or it would leave a repository of its own
// (OneWay).
type MergeBlocker struct {
	SpaceID, Name string
	TenantAttachments
	OneWay *RequiredError
}

// Refusal is why the space cannot come along.
func (b MergeBlocker) Refusal() error {
	if b.OneWay != nil {
		return b.OneWay
	}
	return b.TenantAttachments.Refusal()
}

// MergeBlockers are the spaces that keep a merge from being made: how many, and the
// first of them, at most as many as were asked for.
type MergeBlockers struct {
	First       []MergeBlocker
	Count       int
	oneWay      *RequiredError
	attachments *AttachmentsNotAllowedError
}

// Refusal is what a merge is refused with, nil when nothing blocks it.
func (b *MergeBlockers) Refusal() error {
	switch {
	case b.oneWay != nil:
		return b.oneWay
	case b.attachments != nil:
		return b.attachments
	}
	return nil
}

// oneWayTo refuses a space that would leave a repository of its own by going to the
// organization to, where need says what becomes of its place.
func (m *Manager) oneWayTo(ctx context.Context, id, to string, need StorageNeed) (*RequiredError, error) {
	if !need.Needed || need.To != ModeServer && need.To != ModeSite {
		return nil, nil
	}
	var one *RequiredError
	err := m.checkOneWay(ctx, id, to)
	if err == nil {
		// Attachments in the space's own files would go along with the notes, out
		// of a repository of their own.
		err = m.checkOwnFilesOneWay(ctx, id, to)
	}
	if err != nil && !errors.As(err, &one) {
		return nil, err
	}
	return one, nil
}

// FindMergeBlockers looks at every space of src for a merge into dst.
func (m *Manager) FindMergeBlockers(ctx context.Context, src, dst string, most int) (*MergeBlockers, error) {
	out := &MergeBlockers{}
	pol, err := m.assetsPolicyOf(ctx, dst)
	if err != nil {
		return nil, err
	}
	q := m.opt.Store.Q()
	for after := ""; ; {
		ids, err := store.TenantSpaceIDs(ctx, q, src, after, mergeLook)
		if err != nil {
			return nil, err
		}
		if err := m.readPlaces(ctx, ids); err != nil {
			return nil, err
		}
		for _, id := range ids {
			after = id
			mode, _, err := store.GetSpaceMode(ctx, q, id)
			if err != nil {
				return nil, err
			}
			need, err := m.storageNeed(ctx, mode, dst)
			if err != nil {
				return nil, err
			}
			a, err := m.attachmentsIn(ctx, id, dst, need, pol, func(user string) (bool, error) {
				return store.ManagesAfterMove(ctx, q, id, dst, user, "", true)
			})
			if err != nil {
				return nil, err
			}
			one, err := m.oneWayTo(ctx, id, dst, need)
			if err != nil {
				return nil, err
			}
			if !a.Blocked && one == nil {
				continue
			}
			out.Count++
			if len(out.First) < most {
				row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id) // of the organisation being merged, by id
				if err != nil {
					return nil, err
				}
				out.First = append(out.First, MergeBlocker{id, row.Name, a, one})
			}
			if one != nil && out.oneWay == nil {
				out.oneWay = one
			}
			if !a.Blocked {
				continue
			}
			sum := out.attachments
			if sum == nil {
				sum = &AttachmentsNotAllowedError{TenantAttachments: TenantAttachments{Place: a.Place, Blocked: true, Unreachable: a.Unreachable}}
				out.attachments = sum
			}
			sum.Spaces++
			sum.Bytes += a.Bytes
			if a.Files < 0 || sum.Files < 0 {
				sum.Files = -1
			} else {
				sum.Files += a.Files
			}
		}
		if len(ids) < mergeLook {
			return out, nil
		}
	}
}

// mergeLook is how many spaces of a merge are read at once.
const mergeLook = 200

// TenantRoom refuses (a QuotaError that is Incoming) what a move would add to a
// tenant over its totals: spaces, bytes or pages. Nothing is counted for a total
// that has no limit; a total of 0 lets nothing in. The usage row of the tenant is one read.
func (m *Manager) TenantRoom(ctx context.Context, tenant string, spaces, bytes, pages int64) *QuotaError {
	m.initStorage(ctx)
	u, err := store.GetUsage(ctx, m.opt.Store.Q(), store.UsageTenant, tenant)
	if err != nil {
		return nil
	}
	for _, c := range []struct {
		key, name   string
		used, delta int64
	}{{settings.QuotaSpaces, "spaces", u.Spaces, spaces}, {settings.QuotaBytes, "bytes", u.Bytes, bytes}, {settings.QuotaPages, "pages", u.Pages, pages}} {
		lim, ok := m.st.set.LimitOf(ctx, tenant, c.key)
		if ok && c.delta > 0 && c.used+c.delta > lim {
			return &QuotaError{Quota: c.name, Limit: lim, Used: c.used, Tenant: true, Incoming: true}
		}
	}
	return nil
}

// storageNeed decides whether a space in the storage mode `mode`, moved to the
// tenant, must move its files, and where to.
func (m *Manager) storageNeed(ctx context.Context, mode, to string) (StorageNeed, error) {
	need := StorageNeed{From: mode}
	rule, err := m.ModeRule(ctx, to)
	if err != nil {
		return need, err
	}
	// A space at the old organisation's own storage target is never at the new one's.
	if mode != ModeTenant && slices.Contains(rule.Allowed, mode) {
		return need, nil
	}
	need.Needed = true
	eff, err := m.EffectiveStorage(ctx, to)
	if err != nil {
		return need, err
	}
	for _, cand := range []string{eff.Mode, ModeServer} {
		if cand == ModeOwn || !slices.Contains(rule.Allowed, cand) {
			continue
		}
		if cand == eff.Mode && !eff.Usable {
			continue
		}
		if cand == ModeSite && slices.Contains(rule.Missing, ModeSite) || cand == ModeTenant && slices.Contains(rule.Missing, ModeTenant) {
			continue
		}
		need.To = cand
		return need, nil
	}
	need.Blocked = true
	return need, nil
}

// PlanTenantMove works out what moving the space to the tenant would do, with
// nothing done: ErrNotFound, ErrPersonalSpace, ErrMoveSameTenant and, for an
// owner who is not a person of the target, store.ErrMoveOwnerNotMember.
func (m *Manager) PlanTenantMove(ctx context.Context, id, to, owner string) (*TenantMovePlan, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	q := m.opt.Store.Q()
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id) // the caller has judged who may move it
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if row.Personal {
		return nil, ErrPersonalSpace
	}
	if row.TenantID == to {
		return nil, ErrMoveSameTenant
	}
	if owner != "" {
		ok, err := store.IsTenantPerson(ctx, q, to, owner)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, store.ErrMoveOwnerNotMember
		}
	}
	pv, err := store.PreviewSpaceMove(ctx, q, id, to, owner, false)
	if err != nil {
		return nil, err
	}
	pl := &TenantMovePlan{SpaceID: id, Name: row.Name, From: row.TenantID, To: to, Preview: pv, Access: accessOf(row.Open)}
	if err := q.QueryRow(ctx, `SELECT usage_bytes, page_count FROM spaces WHERE id = ?`, id).Scan(&pl.Bytes, &pl.Pages); err != nil {
		return nil, err
	}
	mode, _, err := store.GetSpaceMode(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if pl.Storage, err = m.storageNeed(ctx, mode, to); err != nil {
		return nil, err
	}
	if pl.Storage.OneWay, err = m.oneWayTo(ctx, id, to, pl.Storage); err != nil {
		return nil, err
	}
	pol, err := m.assetsPolicyOf(ctx, to)
	if err != nil {
		return nil, err
	}
	if pl.Attachments, err = m.attachmentsIn(ctx, id, to, pl.Storage, pol, func(user string) (bool, error) {
		return store.ManagesAfterMove(ctx, q, id, to, user, owner, false)
	}); err != nil {
		return nil, err
	}
	pl.Quota = m.TenantRoom(ctx, to, 1, pl.Bytes, pl.Pages)
	if p, err := store.GetPublish(ctx, q, id); err == nil {
		pl.PublishSite, pl.PublishSlug, pl.PublishGithub = p.Site && p.Slug != "", p.Slug, p.Github.On()
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return pl, nil
}

// TenantMove is a move of a space to a tenant for MoveToTenant.
type TenantMove struct {
	SpaceID, From, To string
	Owner             string
	KeepGroups        bool
	// Job is the job that moves the space: the move records in its transaction
	// that the follow-up steps are still to do (store.AfterMoveDone ends that).
	Job string
	// InTx, when set, runs in the transaction of the move once the space has moved
	// (not for one that was in the target already): the audit row and the notices
	// that tell of it are written there, so they exist exactly when the move does.
	InTx func(ctx context.Context, q store.Q, moved *store.SpaceMoved) error
}

// MoveToTenant moves the space: it is closed (committing what it holds) and kept
// from opening for the moment, the rows are changed in one transaction, and the
// people it concerns have their lists read again. A space that is in the target
// already is left alone (Already), so a move taken up again after a crash
// finishes. store.ErrMoveStale when it is in neither tenant; ErrBusy when it
// could not be closed.
func (m *Manager) MoveToTenant(ctx context.Context, mv TenantMove) (*store.SpaceMoved, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	if err := m.loadDisabled(ctx); err != nil {
		return nil, err
	}
	m.adminMu.Lock()
	defer m.adminMu.Unlock()
	if err := m.moveHook(ctx, mv.SpaceID, "tenant:before"); err != nil {
		return nil, err
	}
	// A merge comes here without the space's job lock. A connection is for the
	// organisation the space was in when it was asked for: one that waits would
	// fail for the move. One that runs holds the space, which does not close.
	row, err := store.GetAdminSpace(ctx, m.opt.Store.Q(), store.AllTenants(), mv.SpaceID) // the space being moved, by id
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err == nil && row.TenantID == mv.From {
		j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobRemoteConnect, mv.SpaceID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && j.State == store.JobQueued {
			return nil, fmt.Errorf("%w: it is being connected to a repository; wait for that to end", ErrMoveBusy)
		}
		if err := m.refuseWhileOwnMove(ctx, mv.SpaceID); err != nil {
			return nil, err
		}
		if err := m.refuseWhileMoveWaits(ctx, mv.SpaceID, mv.Job); err != nil {
			return nil, err
		}
	}
	was := m.markDisabled(mv.SpaceID, true)
	defer m.markDisabled(mv.SpaceID, was)
	if err := m.evict(ctx, mv.SpaceID); err != nil {
		return nil, fmt.Errorf("the space could not be closed for the move: %w", err)
	}
	// Who added it loses it from their list: their lists are read again.
	adders, err := store.SpaceAdders(ctx, m.opt.Store.Q(), mv.SpaceID)
	if err != nil {
		return nil, err
	}
	left, err := m.emptyRepositoryLeft(ctx, mv)
	if err != nil {
		return nil, err
	}
	var moved store.SpaceMoved
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		var err error
		if left != "" {
			// The space is closed: nothing goes to the repository meanwhile.
			if err := store.EnterDisk(ctx, q, mv.SpaceID, left, nil, true, m.opt.Now()); err != nil {
				return err
			}
		}
		moved, err = store.MoveSpaceTenant(ctx, q, store.SpaceMove{Space: mv.SpaceID, From: mv.From, To: mv.To, Owner: mv.Owner, KeepGroups: mv.KeepGroups, Job: mv.Job, Now: m.opt.Now()})
		if err != nil || moved.Already || mv.InTx == nil {
			return err
		}
		return mv.InTx(ctx, q, &moved)
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		if left != "" {
			m.forgetPlace(mv.SpaceID) // it may have been made all the same
		}
		return nil, err
	}
	if left != "" {
		m.repositoryLeft(ctx, mv.SpaceID)
	}
	if !moved.Already {
		ids := append([]string{mv.Owner}, moved.Kept...)
		for _, r := range moved.Removed {
			ids = append(ids, r.ID)
		}
		m.MembershipChanged(append(ids, adders...)...)
		m.spaceChanged(mv.SpaceID)
	}
	m.refreshOpen(ctx, mv.SpaceID)
	if err := m.moveHook(ctx, mv.SpaceID, "tenant:switched"); err != nil {
		return &moved, err
	}
	return &moved, nil
}

// emptyRepositoryLeft is the address of the attachment repository of a space that has no
// attachments, when the space cannot read it once it has moved; "" for any other. Such a
// repository is let go with the move, and later attachments are kept on the server's disk:
// connected still, it would refuse them, and the way of the space's files to the server.
func (m *Manager) emptyRepositoryLeft(ctx context.Context, mv TenantMove) (string, error) {
	q := m.opt.Store.Q()
	place, err := m.placeOf(ctx, mv.SpaceID)
	if err != nil || place != store.AttachmentsGit {
		return "", err
	}
	row, err := store.GetRemote(ctx, q, mv.SpaceID, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || err == nil && (!row.Connected() || !row.Moved()) {
		return "", nil // the space's own files may have some
	} else if err != nil {
		return "", errPlaceUnknown(err)
	}
	reads, err := m.readableIn(ctx, row, mv.To, func(user string) (bool, error) {
		return store.ManagesAfterMove(ctx, q, mv.SpaceID, mv.To, user, mv.Owner, mv.KeepGroups)
	})
	if err != nil || reads {
		return "", err
	}
	a, err := m.weighAttachments(ctx, TenantAttachments{Place: "repository", Files: -1}, mv.SpaceID)
	if err != nil || a.Files != 0 {
		return "", err
	}
	// Known to be empty from an earlier look: somebody may have pushed to it since. The space
	// keeps one that cannot be looked at.
	r, _, err := m.assetRepo(ctx, mv.SpaceID)
	if err != nil || r == nil {
		return "", err
	}
	rctx, cancel := context.WithTimeout(ctx, lastLook)
	defer cancel()
	if _, _, err := r.Refresh(rctx, true); err != nil {
		m.log.Warn("could not look at the attachment repository of a space that moves to another organization: it keeps it", "space", mv.SpaceID, "error", gitstore.Scrub(err.Error()))
		return "", ctx.Err()
	}
	if r.Count() > 0 {
		return "", nil
	}
	return row.URL, nil
}

// lastLook is how long a move waits for the look at a repository before it is let go.
const lastLook = 30 * time.Second

// repositoryLeft is what follows the transaction that let the empty repository go.
func (m *Manager) repositoryLeft(ctx context.Context, id string) {
	m.notePlace(id, store.AttachmentsDisk)
	if err := m.dropAssets(context.WithoutCancel(ctx), id); err != nil {
		m.log.Warn("could not take away an attachment repository", "space", id, "error", err)
	}
}

// StoragePlanAfter is what a space already in its tenant needs of a storage move
// (the same decision as the plan's, from the rows now); To is "" when none.
func (m *Manager) StoragePlanAfter(ctx context.Context, id string) (StorageNeed, error) {
	q := m.opt.Store.Q()
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id)
	if err != nil {
		return StorageNeed{}, err
	}
	mode, target, err := store.GetSpaceMode(ctx, q, id)
	if err != nil {
		return StorageNeed{}, err
	}
	need, err := m.storageNeed(ctx, mode, row.TenantID)
	if err != nil || !need.Needed {
		return need, err
	}
	// A "tenant" space already at the target's own storage target (a storage move done
	// before a crash) needs nothing more.
	if mode == ModeTenant {
		if t, err := store.InUseStorageTarget(ctx, q, row.TenantID); err == nil && t.ID == target {
			need.Needed = false
		}
	}
	return need, nil
}

// RefreshPush makes the webhook of the space's remote again when the address it
// was made for is not the one its organisation has now (the moved space's
// hook_url is on the old organisation's host). A space with no remote, or one
// whose hook is right, is left alone.
func (m *Manager) RefreshPush(ctx context.Context, id string) {
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil || !r.Connected() {
		return
	}
	m.ensureHook(ctx, r, false)
}

// SpaceLock is the lock key of the jobs that change where a space is or where
// its files are: one at a time for a space.
func SpaceLock(id string) string { return spaceLock(id) }

// MoveStep runs the crash hook of the moves between organisations at a named step
// (tests): an error from it ends the caller as a crash would.
func (m *Manager) MoveStep(ctx context.Context, id, step string) error {
	return m.moveHook(ctx, id, step)
}
