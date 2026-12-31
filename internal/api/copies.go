package api

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// The copies of spaces that devices keep (Core's docs/api.md, "Offline copies: the
// routes of a device"): what may be copied, that a device keeps one, where the spaces
// are, and the attachments. What a device then takes in and sends is in device.go.
//
// A device asks for all of its copies at once and every minute. Nothing here opens a
// space but the attachments: what a person may do is in memory, and one query each
// reads the rows, the sizes and the remotes of all the spaces asked for.

func init() { routeTable = append(routeTable, copyRoutes...) }

var copyRoutes = []route{
	// What features.offline closes is a state of each space (copyStates): an app's sign-in reaches spaces of
	// several organizations, and with it off a device is still heard.
	{"GET", "/api/app/copies", signedIn.always().forDevices(), false, false, false, (*server).listCopies},
	{"GET", copyRoute, signedIn.always().forDevices(), false, false, false, (*server).copyInfo},
	{"PUT", copyRoute, signedIn.always().forDevices(), false, false, false, (*server).registerCopy},
	{"DELETE", copyRoute, signedIn.always().forDevices(), false, false, false, (*server).unregisterCopy},
	{"POST", "/api/app/copies/heads", signedIn.always().forDevices(), false, false, false, (*server).copyHeads},
	{"POST", "/api/app/copies/removed", signedIn.always().forDevices().alsoEnded(), false, false, false, (*server).copiesRemoved},
	{"POST", "/api/app/spaces/{space}/files", inSpace(perm.Read).on(settings.FeatureOffline).forDevices(), false, false, false, (*server).deviceFiles},
}

const copyRoute = "/api/app/copies/{space}"

const (
	maxHeads      = 100
	maxFiles      = 100
	maxFilesBytes = 32 << 20
	// maxCopies is how many copies a person may have registered, on all devices.
	maxCopies = 2000

	// Of a credential, in a minute.
	copyListsPerMinute = 6
	copyInfosPerMinute = 60
	// A phone registers every copy at each start.
	copyWritesPerMinute = 300
	// A device asks for all of its copies every minute, maxHeads at a time: as many as a
	// person may have have to fit, twice, as several devices may use one credential.
	copyHeadsPerMinute   = 2 * maxCopies / maxHeads
	copyRemovedPerMinute = 30
	copyFilesPerMinute   = 30 // and a space
	filesAtOnce          = 64 // on the server
)

// copyLimits is what these routes keep in memory.
type copyLimits struct {
	lists, infos, writes, heads, removed, files *ratelimit.Bucket
	// fetched has the credentials, installations and spaces whose fetch was noted in this hour.
	fetched *ratelimit.Bucket
	sending exportSlots
}

func newCopyLimits(now ratelimit.Clock) *copyLimits {
	of := func(perMinute int) *ratelimit.Bucket {
		return ratelimit.NewBucket(maxGateKeys, perMinute, perMinute, now)
	}
	return &copyLimits{lists: of(copyListsPerMinute), infos: of(copyInfosPerMinute), writes: of(copyWritesPerMinute), heads: of(copyHeadsPerMinute),
		removed: of(copyRemovedPerMinute), files: of(copyFilesPerMinute), fetched: of(1)}
}

// installHeader names the installation that asks, by the id it registers its copies
// with. Several may have one credential: with it an answer is about the copies of this
// one, whichever credential they were registered with. Of a space it is not registered for,
// it is judged by the credential like one that names none. It is taken as said, like the id
// of a registration: it opens nothing, a space is reached by what the credential may do, and
// an id that nobody knows gets round no removal.
const installHeader = "PetalBook-Install"

// namedInstall is the installation a request names, "" when it names none that could be
// registered.
func namedInstall(r *http.Request) string {
	if id := r.Header.Get(installHeader); installID.MatchString(id) {
		return id
	}
	return ""
}

func keeperOf(c *call) store.CopyKeeper {
	return store.CopyKeeper{Install: namedInstall(c.r), Kind: c.p.Grant.Kind, Credential: c.p.Grant.ID}
}

func credentialKey(p *auth.Principal) string { return p.Grant.Kind + ":" + p.Grant.ID }

// mayAsk takes one request of the credential from a limit.
func (s *server) mayAsk(c *call, b *ratelimit.Bucket) bool {
	wait, ok := b.Take(credentialKey(c.p))
	if !ok {
		s.tooOften(c, wait)
	}
	return ok
}

// --- refusals of the credential --------------------------------------------------

// alsoEnded is the access of a route that a credential the server knows still reaches
// when it has ended or is refused. The handler gets the ids of its person and nothing
// else, and does nothing in their name.
func (a access) alsoEnded() access {
	a.ended = true
	return a
}

// knownCredential is who a credential belongs to that the server issued, whether it
// holds or not; nil for one it does not know.
func knownCredential(p *auth.Principal, err error) *auth.Principal {
	if err == nil {
		return p
	}
	var te *tokens.Error
	if errors.As(err, &te) && te.Of != nil {
		return te.Of
	}
	return nil
}

// endedBody is the refusal of a credential of a device: what becomes of the copies
// made with it, and the spaces whose copy is to be removed whatever that says.
type endedBody struct {
	errorBody
	Copies string   `json:"copies"`
	Remove []string `json:"remove,omitempty"`
}

// failCredential answers a request whose credential is refused. A device is told what
// becomes of its copies, if the server knows the credential: nothing is said about one
// it does not know, and nothing is deleted for it then.
func (s *server) failCredential(w http.ResponseWriter, r *http.Request, rt route, err error) {
	if s.deviceOfDisabled(w, r, rt, err) {
		return
	}
	var te *tokens.Error
	if !errors.As(err, &te) || te.Of == nil || !rt.access.device && rt.pattern != "/api/session" {
		s.fail(w, err)
		return
	}
	if wait, ok := s.copies.removed.Take(credentialKey(te.Of)); !ok {
		w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Asking too often; wait a moment.")
		return
	}
	remove, qerr := store.PendingOfflineRemovalsOf(r.Context(), s.opt.Store.Q(), te.Of.User.ID,
		store.CopyKeeper{Install: installOf(r, rt), Kind: te.Of.Grant.Kind, Credential: te.Of.Grant.ID})
	if qerr != nil {
		s.fail(w, qerr) // or the device would take it that nothing is to be removed
		return
	}
	if te.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	}
	writeJSON(w, te.Status, endedBody{tokenErrorBody(te), te.Copies, remove})
}

// installOf is the installation that a refused request names: a registration of a copy in
// its body, any request in its header; "" when it names none.
func installOf(r *http.Request, rt route) string {
	if rt.method == http.MethodPut && rt.pattern == copyRoute {
		var in installReq
		if json.NewDecoder(io.LimitReader(r.Body, authBodyLimit)).Decode(&in) == nil && installID.MatchString(in.Install) {
			return in.Install
		}
	}
	return namedInstall(r)
}

// --- what a credential may do with the spaces --------------------------------------

// The states of a copy, as heads says them.
const (
	copyOK        = "ok"
	copyReadOnly  = "readonly"
	copyOff       = "off"
	copyDisabled  = "disabled"
	copyRestoring = "restoring"
	copyUnshared  = "unshared"
	copyGone      = "gone"
	copyRemove    = "remove"

	lostSpace = "space" // the reason of unshared that is not the membership
)

type copyState struct {
	state, reason string
	info          spaces.Info // zero without access

	// The organization is closed to the credential now, and lists nothing to it: it is
	// disabled (shut), its rules keep the app's sign-in out (gate), or its terms changed
	// and the person has not agreed to them (terms).
	shut  bool
	gate  auth.Gate
	terms *auth.TermsLayer
}

func (st copyState) reached() bool { return st.info.ID != "" }

func (st copyState) closed() bool { return st.shut || !st.gate.Open() || st.terms != nil }

// copyStates says of each space what a device may do with its copy: the one place
// that decides it. rows are the person's copies of the spaces (store.OfflineCopiesIn), k
// is which of them the device has.
func (s *server) copyStates(ctx context.Context, p *auth.Principal, k store.CopyKeeper, ids []string, rows []store.OfflineCopy) (map[string]copyState, error) {
	infos, others, err := s.spaces.KeptInfos(ctx, p.User.ID, ids)
	if err != nil {
		return nil, err
	}
	bySpace := map[string][]store.OfflineCopy{}
	for _, c := range rows {
		bySpace[c.SpaceID] = append(bySpace[c.SpaceID], c)
	}
	out := make(map[string]copyState, len(ids))
	for _, id := range ids {
		if _, done := out[id]; done {
			continue
		}
		st, err := s.copyState(ctx, p, k, id, infos[id], others[id], bySpace[id])
		if err != nil {
			return nil, err
		}
		out[id] = st
	}
	return out, nil
}

// copyState is copyStates of one space. in is zero for one the person does not reach,
// and there says that the space is there all the same.
func (s *server) copyState(ctx context.Context, p *auth.Principal, k store.CopyKeeper, id string, in spaces.Info, there bool, rows []store.OfflineCopy) (copyState, error) {
	if k.Removed(rows) {
		return copyState{state: copyRemove}, nil
	}
	if in.ID == "" || !p.Grant.Names(id) || !p.Grant.InTenant(in.TenantID) || !in.Perms.Has(perm.Read) {
		if p.Grant.Names(id) && in.ID == "" {
			t, shut, err := s.spaces.SuspendedFrom(ctx, p.User.ID, id)
			if err != nil {
				return copyState{}, err
			}
			if shut && p.Grant.InTenant(t) {
				return copyState{state: copyDisabled}, nil
			}
		}
		// That the space is there is said only to who has, or had, a copy of it.
		if len(rows) == 0 || in.ID == "" && !there {
			return copyState{state: copyGone}, nil
		}
		reason := lostSpace
		for _, c := range rows {
			if in.ID == "" && c.Lost == store.LostMembership {
				reason = store.LostMembership
			}
		}
		return copyState{state: copyUnshared, reason: reason}, nil
	}
	in.Perms &= p.Grant.Perms()
	st := copyState{info: in}
	// The organization comes before the space, as on every other route.
	if !s.single {
		if err := s.closeCopy(ctx, p, &st); err != nil {
			return st, err
		}
	}
	if st.closed() || in.Disabled {
		st.state = copyDisabled
		return st, nil
	}
	if !s.single && s.settings != nil {
		on, err := s.featureOn(ctx, in.TenantID, settings.FeatureOffline)
		if err != nil {
			return st, err
		}
		if !on {
			st.state = copyOff
			return st, nil
		}
	}
	switch {
	case in.Cache == "archived" || in.Cache == "restoring":
		st.state = copyRestoring
	case in.Perms.Has(perm.Write):
		st.state = copyOK
	default:
		st.state = copyReadOnly
	}
	return st, nil
}

// closeCopy says in st whether the organization of its space is closed to the credential,
// in the order in which a request about the space is refused.
func (s *server) closeCopy(ctx context.Context, p *auth.Principal, st *copyState) (err error) {
	t := st.info.TenantID
	if st.shut = s.opt.Store.TenantDisabled(t); st.shut || s.auth == nil {
		return nil
	}
	if isApp(p) {
		if st.gate = s.auth.GateOf(ctx, p, t); !st.gate.Open() {
			return nil
		}
	}
	st.terms, err = s.auth.TermsDue(ctx, p.User.ID, t)
	return err
}

// removalHolds answers a request about the content of a space whose copy an
// administrator asked to have removed, before anything else is said of the space.
func (s *server) removalHolds(c *call) bool {
	is, err := store.OfflineCopyRemoved(c.r.Context(), s.opt.Store.Q(), c.p.User.ID, c.r.PathValue("space"), keeperOf(c))
	switch {
	case err != nil:
		s.fail(c.w, err)
	case is:
		refuseRemoved(c.w)
	default:
		return false
	}
	return true
}

func refuseRemoved(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "copy_removed", "An administrator of the organization asked for this copy to be removed.")
}

// refuseCopy answers a request for a space that cannot be copied now; false when it can.
func (s *server) refuseCopy(c *call, st copyState) bool {
	switch st.state {
	case copyRemove:
		refuseRemoved(c.w)
	case copyGone, copyUnshared:
		s.fail(c.w, spaces.ErrNotFound)
	case copyDisabled:
		switch {
		case !st.gate.Open():
			refuseGate(c, st.gate)
		case st.terms != nil:
			writeTermsRequired(c.w, *st.terms)
		default:
			deviceShut(c.w)
		}
	case copyOff:
		s.refuse(c.w, featureOffError(settings.FeatureOffline, ""))
	default:
		return false
	}
	return true
}

// --- what may be copied ------------------------------------------------------------

type copyResp struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Branch       string     `json:"branch,omitempty"`
	Personal     bool       `json:"personal"`
	Organization string     `json:"organization,omitempty"`
	Role         string     `json:"role"`
	State        string     `json:"state"`
	Permissions  copyPerms  `json:"permissions"`
	Sizes        *copySizes `json:"sizes,omitempty"`
	Attachments  string     `json:"attachments"`
	MaxFileBytes int64      `json:"maxFileBytes,omitempty"`
	// AttachmentTypes is what may be attached, extensions or ["*"].
	AttachmentTypes []string `json:"attachmentTypes,omitempty"`
}

type copyPerms struct {
	Read  bool `json:"read"`
	Write bool `json:"write"`
}

type copySizes struct {
	Text        int64 `json:"text"`
	Attachments int64 `json:"attachments"`
	History     int64 `json:"history"`
}

// describeCopies are the spaces as a device has to know them before it keeps them.
func (s *server) describeCopies(ctx context.Context, sts []copyState) ([]copyResp, error) {
	ids := make([]string, len(sts))
	for i, st := range sts {
		ids[i] = st.info.ID
	}
	sizes, err := store.CopySizes(ctx, s.opt.Store.Q(), ids)
	if err != nil {
		return nil, err
	}
	branches, err := s.spaces.Branches(ctx, ids)
	if err != nil {
		return nil, err
	}
	assets, err := s.spaces.AssetsModes(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]copyResp, len(sts))
	for i, st := range sts {
		in := st.info
		r := copyResp{ID: in.ID, Name: in.Name, Branch: branches[in.ID], Personal: in.Personal, Role: in.Role, State: st.state,
			Permissions: copyPerms{in.Perms.Has(perm.Read), in.Perms.Has(perm.Write)}, Attachments: assets[in.ID]}
		if !in.Personal {
			r.Organization = in.TenantID
		}
		if s.settings != nil {
			r.MaxFileBytes = s.settings.FileLimit(ctx, in.TenantID)
		}
		r.AttachmentTypes = s.attachmentTypes(ctx, in.TenantID)
		if z, ok := sizes[in.ID]; ok {
			r.Sizes = &copySizes{z.Text, z.Attachments, z.History}
		}
		out[i] = r
	}
	return out, nil
}

func (s *server) listCopies(c *call) {
	if !s.mayAsk(c, s.copies.lists) {
		return
	}
	ctx := c.r.Context()
	l, err := s.spaces.List(ctx, c.p.User.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	sts := []copyState{}
	for _, in := range l {
		st, err := s.copyState(ctx, c.p, store.CopyKeeper{}, in.ID, in, true, nil)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if st.reached() && !st.closed() {
			sts = append(sts, st)
		}
	}
	out, err := s.describeCopies(ctx, sts)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Copies []copyResp `json:"copies"`
	}{out})
}

func (s *server) copyInfo(c *call) {
	if !s.mayAsk(c, s.copies.infos) {
		return
	}
	id, k := c.r.PathValue("space"), keeperOf(c)
	var rows []store.OfflineCopy
	var err error
	if k.Install != "" { // else it is not known whose copy it would be
		if rows, err = store.OfflineCopiesIn(c.r.Context(), s.opt.Store.Q(), c.p.User.ID, []string{id}); err != nil {
			s.fail(c.w, err)
			return
		}
		// Nor when it is not registered: it may be about to take its first copy.
		rows = slices.DeleteFunc(rows, func(r store.OfflineCopy) bool { return r.Install != k.Install })
	}
	sts, err := s.copyStates(c.r.Context(), c.p, k, []string{id}, rows)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	st := sts[id]
	if s.refuseCopy(c, st) {
		return
	}
	out, err := s.describeCopies(c.r.Context(), []copyState{st})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out[0])
}

// --- that a device keeps a copy ------------------------------------------------------

var installID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

type installReq struct {
	Install    string `json:"install"`
	DeviceName string `json:"deviceName"`
}

// readInstall reads the body that says which device it is.
func (s *server) readInstall(c *call) (in installReq, ok bool) {
	if !s.readJSONMax(c.w, c.r, &in, false, authBodyLimit) {
		return in, false
	}
	if !installID.MatchString(in.Install) {
		writeError(c.w, http.StatusBadRequest, "invalid", "The id of the installation cannot be read.")
		return in, false
	}
	in.DeviceName = deviceName(in.DeviceName)
	return in, true
}

// deviceName is a name a device gives itself, fit to be shown: one line of at most 80
// characters.
func deviceName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, name))
	if utf8.RuneCountInString(name) > 80 {
		name = strings.TrimSpace(string([]rune(name)[:80]))
	}
	return name
}

func (s *server) registerCopy(c *call) {
	in, ok := s.readInstall(c)
	if !ok || !s.mayAsk(c, s.copies.writes) {
		return
	}
	ctx, id, q := c.r.Context(), c.r.PathValue("space"), s.opt.Store.Q()
	rows, err := store.OfflineCopiesIn(ctx, q, c.p.User.ID, []string{id})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// A removal is said first, whatever became of the space and of the access since. It is this installation's,
	// whichever credential it had then.
	var mine []store.OfflineCopy
	for _, r := range rows {
		if r.Install == in.Install {
			mine = append(mine, r)
		}
	}
	if len(mine) == 1 && !mine[0].RemovalAsked.IsZero() {
		refuseRemoved(c.w)
		return
	}
	sts, err := s.copyStates(ctx, c.p, store.CopyKeeper{}, []string{id}, nil)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	st := sts[id]
	if s.refuseCopy(c, st) {
		return
	}
	if len(mine) == 0 {
		n, err := store.CountOfflineCopies(ctx, q, c.p.User.ID)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if n >= maxCopies {
			writeError(c.w, http.StatusConflict, "device_limit", "Too many offline copies are registered: remove some on the devices that keep them.")
			return
		}
	}
	row := store.OfflineCopy{UserID: c.p.User.ID, SpaceID: id, Install: in.Install, TenantID: st.info.TenantID, Personal: st.info.Personal || s.single,
		Kind: c.p.Grant.Kind, Credential: c.p.Grant.ID, DeviceName: in.DeviceName}
	added, err := store.PutOfflineCopy(ctx, q, row, s.now())
	if errors.Is(err, store.ErrCopyRemoved) {
		refuseRemoved(c.w)
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if added {
		s.auditCopy(c, "offline_copy_added", c.p.User.ID, row, "person")
	}
	writeJSON(c.w, http.StatusOK, struct{}{})
}

// auditCopy is a row about a copy, in the log of the space's organization.
func (s *server) auditCopy(c *call, kind, actor string, row store.OfflineCopy, via string) {
	d := map[string]any{"space": row.SpaceID, "device": row.DeviceName}
	if via != "" {
		d["via"] = via
	}
	s.audit(c, auth.AuditEvent{Kind: kind, Actor: actor, User: row.UserID, Tenant: row.TenantID, Detail: d})
}

func (s *server) unregisterCopy(c *call) {
	in, ok := s.readInstall(c)
	if !ok || !s.mayAsk(c, s.copies.writes) {
		return
	}
	row, err := store.DropOfflineCopy(c.r.Context(), s.opt.Store.Q(), c.p.User.ID, c.r.PathValue("space"), in.Install, s.now())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if row != nil {
		via := "person"
		if !row.RemovalAsked.IsZero() {
			via = "admin"
		}
		s.auditCopy(c, "offline_copy_removed", c.p.User.ID, *row, via)
	}
	writeJSON(c.w, http.StatusOK, struct{}{})
}

// copiesRemoved is POST /api/app/copies/removed: a device deleted copies it was asked
// to remove. A credential that has ended may say so too: it confirms what was asked of
// its person and that installation, and nothing else.
func (s *server) copiesRemoved(c *call) {
	if !s.mayAsk(c, s.copies.removed) {
		return
	}
	var in struct {
		Install string   `json:"install"`
		Spaces  []string `json:"spaces"`
		All     bool     `json:"all"`
	}
	if !s.readJSONMax(c.w, c.r, &in, false, 64<<10) {
		return
	}
	if !installID.MatchString(in.Install) || len(in.Spaces) > maxHeads || in.All == (len(in.Spaces) > 0) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name the installation, and the spaces (at most 100) or all of them.")
		return
	}
	rows, err := store.ConfirmOfflineRemovals(c.r.Context(), s.opt.Store.Q(), c.p.User.ID, in.Install, in.Spaces, in.All, s.now())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	for _, r := range rows {
		if r.RemovalBy != "" { // the purge of an account asks for it too, and leaves nobody to name
			s.auditCopy(c, "offline_copy_removed", c.p.User.ID, r, "admin")
		}
	}
	writeJSON(c.w, http.StatusOK, struct{}{})
}

// --- where the spaces are --------------------------------------------------------------

type headResp struct {
	ID     string  `json:"id"`
	Tip    *string `json:"tip"`
	Role   string  `json:"role"`
	State  string  `json:"state"`
	Reason string  `json:"reason,omitempty"`
	// Rules is another word whenever maxFileBytes or attachmentTypes of the space is; with ok only.
	Rules string `json:"rules,omitempty"`
}

func (s *server) copyHeads(c *call) {
	var in struct {
		Spaces []struct {
			ID     string `json:"id"`
			Unsent int64  `json:"unsent"`
		} `json:"spaces"`
	}
	if !s.readJSONMax(c.w, c.r, &in, false, 64<<10) {
		return
	}
	if len(in.Spaces) > maxHeads {
		writeError(c.w, http.StatusBadRequest, "invalid", "Ask for at most 100 spaces at once.")
		return
	}
	if !s.mayAsk(c, s.copies.heads) {
		return
	}
	ctx, q, now := c.r.Context(), s.opt.Store.Q(), s.now()
	ids := make([]string, len(in.Spaces))
	for i, a := range in.Spaces {
		ids[i] = a.ID
	}
	rows, err := store.OfflineCopiesIn(ctx, q, c.p.User.ID, ids)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	k := keeperOf(c)
	sts, err := s.copyStates(ctx, c.p, k, ids, rows)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var read []string
	for id, st := range sts {
		if st.state == copyOK || st.state == copyReadOnly {
			read = append(read, id)
		}
	}
	tips, err := s.spaces.Tips(ctx, read)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]headResp, len(ids))
	var reports []store.OfflineReport
	for i, a := range in.Spaces {
		st := sts[a.ID]
		out[i] = headResp{ID: a.ID, Role: st.info.Role, State: st.state, Reason: st.reason}
		if st.state == copyOK {
			out[i].Rules = s.copyRules(ctx, st.info.TenantID)
		}
		if tip, ok := tips[a.ID]; ok {
			out[i].Tip = &tip
		}
		if r, ok := reportOf(k, rows, a.ID, max(a.Unsent, 0), st.reached(), now); ok {
			reports = append(reports, r)
		}
	}
	if err := store.ReportOffline(ctx, q, c.p.User.ID, reports, now); err != nil {
		s.log.Warn("could not note what a device reported of its copies", "error", err) // it says so again
	}
	writeJSON(c.w, http.StatusOK, struct {
		Spaces []headResp `json:"spaces"`
	}{out})
}

// reportOf is what is to be written of what a device said of its copy of a space;
// false when nothing is new. When several devices use one credential and it does not say
// which it is, it is not known whose copy is meant, and nothing is.
func reportOf(k store.CopyKeeper, rows []store.OfflineCopy, space string, unsent int64, reached bool, now time.Time) (store.OfflineReport, bool) {
	var mine *store.OfflineCopy
	for i, r := range rows {
		if r.SpaceID == space && k.Has(r) {
			if mine != nil {
				return store.OfflineReport{}, false
			}
			mine = &rows[i]
		}
	}
	if mine == nil || mine.Unsent == unsent && now.Sub(mine.Seen) < store.OfflineSeenEvery && (mine.Lost == "" || !reached) {
		return store.OfflineReport{}, false
	}
	return store.OfflineReport{SpaceID: space, Install: mine.Install, Unsent: unsent, Reached: reached}, true
}

// noteFetched writes down that a device took in what is in a space, once a minute
// at most (the bucket) and once an hour in the row.
func (s *server) noteFetched(c *call) {
	id, k := c.sp.Info.ID, keeperOf(c)
	if _, ok := s.copies.fetched.TakeOf(credentialKey(c.p)+" "+k.Install+" "+id, 1, 1, time.Hour); !ok {
		return
	}
	if err := store.OfflineFetched(c.r.Context(), s.opt.Store.Q(), c.p.User.ID, id, k, s.now()); err != nil {
		s.log.Warn("could not note that a device fetched a space", "space", id, "error", err)
	}
}

// --- attachments ------------------------------------------------------------------------

// deviceFiles is POST /api/app/spaces/{space}/files: attachments by their paths below
// assets/, as a tar. What is not there, or is not the path of an attachment, is left
// out; so is everything from the first that does not fit on, which the device asks for
// again.
func (s *server) deviceFiles(c *call) {
	var in struct {
		Paths []string `json:"paths"`
	}
	if !s.readJSONMax(c.w, c.r, &in, false, 1<<20) {
		return
	}
	if len(in.Paths) == 0 || len(in.Paths) > maxFiles {
		writeError(c.w, http.StatusBadRequest, "invalid", "Ask for 1 to 100 attachments at once.")
		return
	}
	if wait, ok := s.copies.files.Take(credentialKey(c.p) + " " + c.sp.Info.ID); !ok {
		s.tooOften(c, wait)
		return
	}
	release, ok := s.copies.sending.take(c.p.User.ID, deviceAtOnce, filesAtOnce)
	if !ok {
		s.tooOften(c, 5*time.Second)
		return
	}
	defer release()
	rc := http.NewResponseController(c.w)
	to := newGuardedResponse(c.w)
	to.idle, to.min = changesIdle, changesMinRate
	out, sent, room := tar.NewWriter(to), false, int64(maxFilesBytes)
	start := func() {
		if !sent {
			sent = true
			c.w.Header().Set("Content-Type", "application/x-tar")
			c.w.Header().Set("Cache-Control", "no-store")
			to.start = time.Now()
		}
	}
	seen := map[string]bool{}
	var lost error // one whose file is missing keeps none of the others from the device
	for _, p := range in.Paths {
		at := space.AssetsDir + "/" + p
		if seen[p] || !space.ValidAssetPath(at) {
			continue
		}
		seen[p] = true
		// One that is kept elsewhere is fetched first.
		_ = rc.SetWriteDeadline(time.Now().Add(applyTime))
		began := time.Now()
		f, fi, _, err := c.sp.Space.OpenFileTag(c.r.Context(), at)
		to.start = to.start.Add(time.Since(began)) // no fault of the reader's
		if errors.Is(err, space.ErrNotFound) {
			continue
		}
		if errors.Is(err, spaces.ErrAttachmentLost) {
			lost = err
			continue
		}
		if err != nil {
			if !sent {
				s.deviceFail(c, err)
				return
			}
			break // what is here is sent, and the rest asked for again
		}
		size := fi.Size()
		if sent && size > room {
			f.Close()
			break
		}
		start()
		err = out.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Size: size, Mode: 0o644, ModTime: fi.ModTime().Truncate(time.Second)})
		if err == nil {
			_, err = io.CopyN(out, f, size)
		}
		f.Close()
		if err != nil {
			s.cutOff(c, err)
		}
		if room -= size; room <= 0 {
			break
		}
	}
	if !sent && lost != nil {
		s.deviceFail(c, lost) // not "there is none"
		return
	}
	start()
	if err := out.Close(); err != nil {
		s.cutOff(c, err)
	}
	s.noteFetched(c)
}

// cutOff ends an answer that has begun: the device sees that it is not whole.
func (s *server) cutOff(c *call, err error) {
	if c.r.Context().Err() == nil && !errors.Is(err, errReaderTooSlow) {
		s.log.Warn("an answer to a device was cut off", "space", c.sp.Info.ID, "error", err)
	}
	panic(http.ErrAbortHandler)
}
