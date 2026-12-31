package spaces

// A person's account data (Core's docs/api.md, "Download my account data"): a small zip of
// what the server holds about the person's account, made in the background as one of
// their exports, in their lane and under their limits. It holds no space content (each space
// is exported on its own) and no secret. Every read is of one person, by their id.

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"petalbook.app/core/client/todos/repeat"
	"petalbook.app/server/internal/notify"
	"strings"
	"time"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// AccountExportLimitError: the person has their account data queued, running or ready, or asked
// for it within 24 hours (429 account_export_limit).
type AccountExportLimitError struct {
	// Reason is "pending" (one is being made), "ready" (one is kept: delete it to ask again) or
	// "daily" (they asked within 24 hours).
	Reason     string
	RetryAfter time.Duration
}

func (e *AccountExportLimitError) Error() string {
	return "the person has account data being made or kept, or asked for it lately: " + e.Reason
}

// accountExportEvery is how often a person may ask for their account data.
const accountExportEvery = 24 * time.Hour

// The reasons an organisation is left out of account data.
const (
	AccountOrgSignIn   = "sign_in_required" // the session has not proved itself to it (its single sign-on, say)
	AccountOrgDisabled = "disabled"
)

// accountParams are what the job is told of the request: for each organisation the person is a
// member of, whether the session that asked had the right to enter it ("" in Gates), or why it
// had not. An organisation that is not named in it is not entered either.
type accountParams struct {
	Gates map[string]string `json:"gates"`
}

// StartAccountExport adds the export of the person's account data and returns it, queued. gates
// says for each organisation of the person (by id) whether the asking session may enter it
// ("" for yes, else AccountOrgSignIn or AccountOrgDisabled): what it may not enter is left out of
// the data, but for a line that it exists. The limits of the person's exports apply (their active
// and kept ones, their bytes, the server's room), and there is at most one account data queued,
// running or ready for them, and one made in 24 hours.
func (m *Manager) StartAccountExport(ctx context.Context, by, byName string, gates map[string]string) (*store.Job, error) {
	lim := m.exportLimits(ctx, store.DefaultTenantID)
	m.exp.startMu.Lock()
	defer m.exp.startMu.Unlock()
	q := m.opt.Store.Q()
	now := m.opt.Now()
	if err := m.checkAccountExportAsk(ctx, by, now); err != nil {
		return nil, err
	}
	used, err := store.ExportBytes(ctx, q)
	if err != nil {
		return nil, err
	}
	if used >= lim.Bytes {
		return nil, ErrExportsFull
	}
	if err := m.checkExportCaps(ctx, ExportRequest{TenantID: store.DefaultTenantID, By: by, Account: true}, used); err != nil {
		return nil, err
	}
	params, err := json.Marshal(accountParams{Gates: gates})
	if err != nil {
		return nil, err
	}
	return m.runner().Enqueue(ctx, store.Job{ID: store.NewJobID(now), TenantID: store.DefaultTenantID, Kind: store.JobExport, Subject: store.ExportSubjectAccount,
		MadeBy: by, MadeByName: byName, Capacity: store.MemberCapacity, Params: params, Total: 1})
}

// AccountExportNextAllowed is when the person may ask for their account data again because of
// the day's limit: the end of the 24 hours since the last that was made (zero when they may).
func (m *Manager) AccountExportNextAllowed(ctx context.Context, by string) (time.Time, error) {
	now := m.opt.Now()
	since := now.Add(-accountExportEvery)
	at, err := store.AccountExportMadeAt(ctx, m.opt.Store.Q(), by, since)
	if err != nil {
		return time.Time{}, err
	}
	// A job ends a moment before its log row is written: its own end counts from that moment.
	done, err := store.AccountExportDoneAt(ctx, m.opt.Store.Q(), by, since)
	if err != nil {
		return time.Time{}, err
	}
	if done.After(at) {
		at = done
	}
	if at.IsZero() {
		return time.Time{}, nil
	}
	return at.Add(accountExportEvery), nil
}

// NoteAccountExportMade makes sure the log says that a done export of account data was made, as the ended hook
// does, for one that is deleted before the hook wrote its row: deleting it must not free the day.
func (m *Manager) NoteAccountExportMade(ctx context.Context, j *store.Job) {
	if j.Subject != store.ExportSubjectAccount || j.State != store.JobDone {
		return
	}
	q := m.opt.Store.Q()
	if at, err := store.AccountExportMadeAt(ctx, q, j.MadeBy, j.Updated); err != nil || !at.IsZero() {
		return
	}
	detail := map[string]any{"export": j.ID, "space": "", "format": "account", "kind": "account", "bytes": j.BytesDone}
	if err := notify.WithAudit(context.WithoutCancel(ctx), q, notify.ExportReady, notify.Entry{
		Actor: j.MadeBy, User: j.MadeBy, Username: j.MadeByName, Tenant: j.TenantID, Ref: j.ID, Now: j.Updated, Detail: detail,
	}); err != nil {
		m.log.Warn("could not record that account data was made", "export", j.ID, "error", err)
	}
}

func (m *Manager) checkAccountExportAsk(ctx context.Context, by string, now time.Time) error {
	q := m.opt.Store.Q()
	left := func(t time.Time) time.Duration { return max(t.Sub(now), time.Second) }
	kept, err := store.AccountExportKept(ctx, q, by, now)
	if err != nil {
		return err
	}
	// One that waits or runs holds the place.
	if kept != nil && !store.JobEnded(kept.State) {
		return &AccountExportLimitError{Reason: "pending", RetryAfter: time.Minute}
	}
	// One was made within the day (and may be deleted since: the row of the log that says it was made stays).
	// A failed or cancelled one made no row, so it frees the limit at once.
	next, err := m.AccountExportNextAllowed(ctx, by)
	if err != nil {
		return err
	}
	if !next.IsZero() {
		return &AccountExportLimitError{Reason: "daily", RetryAfter: left(next)}
	}
	// One that is ready, past the day: delete it to ask again.
	if kept != nil {
		wait := 24 * time.Hour
		if !kept.Expires.IsZero() {
			wait = left(kept.Expires)
		}
		return &AccountExportLimitError{Reason: "ready", RetryAfter: wait}
	}
	return nil
}

// runAccountExport makes the account data, on a thread of its own at the lowest priority.
func (m *Manager) runAccountExport(ctx context.Context, j *store.Job, p *jobs.Progress) (err error) {
	lowprio.Run(func() { err = m.accountExport(ctx, j, p) })
	keepFailure(ctx, p, err)
	if err != nil && !errors.Is(err, context.Canceled) {
		m.log.Warn("an export of account data failed", "export", j.ID, "error", err)
		return errors.New(exportMessage(err))
	}
	return err
}

type acctFile struct {
	name string
	v    any
}

func (m *Manager) accountExport(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	if err := m.holdExport(ctx); err != nil {
		return err
	}
	c := m.exportCaps(ctx, j.TenantID)
	lim := m.exportLimits(ctx, j.TenantID)
	used, err := store.ExportBytes(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	// The server's room and exports.maxBytes hold it; exports.bytesPerPerson does not.
	room := min(lim.Bytes, c.serverRoom(used)) - used
	if room <= 0 {
		return ErrExportsFull
	}
	data, err := m.accountData(ctx, j.MadeBy, gatesOf(j))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.exportsDir(), 0o755); err != nil {
		return err
	}
	final := filepath.Join(m.exportsDir(), j.ID+".zip")
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	pace := m.exportPacer(c.Duty)
	cw := &countWriter{w: &lowprio.Writer{W: f, Ctx: ctx, Pacer: pace, Progress: func(n int64) { p.Step(0, n) }}, room: room}
	p.SetTotal(int64(len(data)+1), 0)
	err = writeAccountZip(ctx, zip.NewWriter(cw), data, pace, p, m.opt.Now())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		os.Remove(tmp)
		if cw.over {
			err = ErrExportsFull
		}
		return err
	}
	p.Step(0, 0)
	b, _ := json.Marshal(store.ExportResult{Path: path.Join("exports", j.ID+".zip")})
	p.SetResult(b)
	return nil
}

func writeAccountZip(ctx context.Context, zw *zip.Writer, files []acctFile, pace *lowprio.Pacer, p *jobs.Progress, now time.Time) error {
	put := func(name string, b []byte) error {
		if err := pace.Wait(ctx); err != nil {
			return err
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: now})
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	}
	for _, f := range files {
		b, err := json.MarshalIndent(f.v, "", "  ")
		if err != nil {
			return err
		}
		if err := put(f.name, append(b, '\n')); err != nil {
			return err
		}
		p.Step(1, 0)
	}
	if err := put("README.txt", []byte(accountReadme)); err != nil {
		return err
	}
	p.Step(1, 0)
	return zw.Close()
}

func rfc(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// acctGates is the organisations the asking session could enter (by id), and why it could not enter the others.
type acctGates map[string]string

func gatesOf(j *store.Job) acctGates {
	var p accountParams
	_ = json.Unmarshal(j.Params, &p)
	return acctGates(p.Gates)
}

// open reports whether the organisation's data may be in the zip: the personal home's always; any other
// only if the session entered it. One the request did not name is not entered.
func (g acctGates) open(tenant string) bool {
	if tenant == "" || tenant == store.DefaultTenantID {
		return true
	}
	why, named := g[tenant]
	return named && why == ""
}

// why is the reason an organisation is left out.
func (g acctGates) why(tenant string) string {
	if why := g[tenant]; why != "" {
		return why
	}
	return AccountOrgSignIn
}

// accountData reads the person's account data: the JSON files of the zip, in order. A person
// that is gone makes the export fail.
func (m *Manager) accountData(ctx context.Context, userID string, gates acctGates) ([]acctFile, error) {
	q := m.opt.Store.Q()
	now := m.opt.Now()
	u, err := store.GetUser(ctx, q, store.AllTenants(), userID)
	if err != nil {
		return nil, err
	}
	emails, err := store.UserEmails(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	links, err := store.AccountLinks(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	keys, err := store.AccountPasskeys(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	toks, err := store.AccountTokens(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	devices, err := store.AppDevicesOf(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	copies, err := store.OfflineCopiesOf(ctx, q, userID)
	if err != nil {
		return nil, err
	}

	type emailOut struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
		Added    string `json:"added"`
	}
	eo := []emailOut{}
	for _, e := range emails {
		eo = append(eo, emailOut{e.Email, e.Primary, e.Verified, rfc(e.Created)})
	}
	type linkOut struct {
		Provider     string `json:"provider"`
		ProviderKind string `json:"providerKind"`
		Subject      string `json:"subject"`
		Login        string `json:"login,omitempty"`
		SignIn       bool   `json:"usedToSignIn"`
		Linked       string `json:"linked"`
		LastUsed     string `json:"lastUsed"`
	}
	lo := []linkOut{}
	for _, l := range links {
		lo = append(lo, linkOut{l.Provider, l.Kind, l.Subject, l.Login, l.SignIn, rfc(l.Created), rfc(l.LastUsed)})
	}
	type keyOut struct {
		Name     string `json:"name"`
		Synced   bool   `json:"synced"`
		Created  string `json:"created"`
		LastUsed string `json:"lastUsed"`
	}
	ko := []keyOut{}
	for _, k := range keys {
		ko = append(ko, keyOut{k.Name, k.Synced, rfc(k.Created), rfc(k.LastUsed)})
	}
	type tokOut struct {
		Name         string   `json:"name"`
		Access       string   `json:"access"`
		Organization string   `json:"organization"`
		Spaces       []string `json:"spaces"`
		Created      string   `json:"created"`
		Expires      string   `json:"expires"`
		LastUsed     string   `json:"lastUsed"`
		Revoked      bool     `json:"revoked"`
	}
	tn := m.tenantNamer(ctx)
	to := []tokOut{}
	for _, t := range toks {
		sp := t.Spaces
		if !gates.open(t.Tenant) {
			sp = []string{} // the spaces of an organisation left out are not named
		}
		to = append(to, tokOut{t.Name, t.Access, tn.slug(t.Tenant), sp, rfc(t.Created), rfc(t.Expires), rfc(t.LastUsed), t.Revoked})
	}
	type devOut struct {
		Name       string `json:"name"`
		Platform   string `json:"platform"`
		System     string `json:"system"`
		AppVersion string `json:"appVersion,omitempty"`
		Added      string `json:"added"`
		SignedIn   string `json:"signedIn"`
		LastUsed   string `json:"lastUsed"`
		Ended      string `json:"ended,omitempty"`
	}
	do := []devOut{}
	for _, d := range devices {
		do = append(do, devOut{d.Name, d.Platform, d.OS, d.AppVersion, rfc(d.Created), rfc(d.SignedIn), rfc(d.LastSeen), rfc(d.Ended)})
	}
	type copyOut struct {
		Space        string `json:"space"`
		Organization string `json:"organization"`
		Device       string `json:"device"`
		Added        string `json:"added"`
		LastSeen     string `json:"lastSeen"`
	}
	co := []copyOut{}
	for _, c := range copies {
		if gates.open(c.TenantID) {
			co = append(co, copyOut{c.SpaceID, tn.slug(c.TenantID), c.DeviceName, rfc(c.Created), rfc(c.Seen)})
		}
	}
	account := map[string]any{
		"exported": rfc(now),
		"created":  rfc(u.Created),
		"profile": map[string]any{
			"id": u.ID, "username": u.Username, "name": u.Name, "email": u.Email, "emailVerified": u.EmailVerified,
			"language": u.Lang, "hasPicture": u.HasAvatar(), "passkeyRequired": u.PasskeyRequired, "siteAdministrator": u.SiteAdmin, "disabled": u.Disabled,
		},
		"emails":         eo,
		"preferences":    map[string]any{"language": u.Lang},
		"linkedAccounts": lo,
		"passkeys":       ko,
		"apiTokens":      to,
		"devices":        do,
		"offlineCopies":  co,
	}

	memberships, err := m.accountMemberships(ctx, u, tn, gates)
	if err != nil {
		return nil, err
	}
	notes, err := m.accountNotifications(ctx, userID, gates)
	if err != nil {
		return nil, err
	}
	signins, err := m.accountSignIns(ctx, userID, now, gates)
	if err != nil {
		return nil, err
	}
	todoDoc, err := m.accountTodos(ctx, userID, gates)
	if err != nil {
		return nil, err
	}
	blocked, err := store.ListBlocks(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	type blockOut struct {
		Username string `json:"username"`
		Name     string `json:"name"`
		Created  string `json:"created"`
	}
	bo := []blockOut{}
	for _, b := range blocked {
		bo = append(bo, blockOut{b.Username, b.Name, rfc(time.UnixMilli(b.Created))})
	}
	return []acctFile{{"account.json", account}, {"memberships.json", memberships}, {"notifications.json", notes}, {"sign-ins.json", signins}, {"todos.json", todoDoc},
		{"blocks.json", map[string]any{"blocks": bo}}}, nil
}

// tenantNames looks organisations up by id, once each.
type tenantNames struct {
	ctx context.Context
	m   *Manager
	by  map[string]*store.Tenant
}

func (m *Manager) tenantNamer(ctx context.Context) *tenantNames {
	return &tenantNames{ctx: ctx, m: m, by: map[string]*store.Tenant{}}
}

func (t *tenantNames) get(id string) *store.Tenant {
	if v, ok := t.by[id]; ok {
		return v
	}
	v, err := store.GetTenant(t.ctx, t.m.opt.Store.Q(), id)
	if err != nil {
		v = nil
	}
	t.by[id] = v
	return v
}

func (t *tenantNames) slug(id string) string {
	if id == "" || id == store.DefaultTenantID {
		return ""
	}
	if v := t.get(id); v != nil {
		return v.Slug
	}
	return ""
}

// SpaceExportLink is the app address where a space is exported: the export section of its
// settings, opened on that space (the app shows the settings of the space named by ?space=). It is
// an address of the app: put it after the address the person uses for PetalBook.
func SpaceExportLink(spaceID string) string {
	return "/settings/import?space=" + url.QueryEscape(spaceID) + "#space-export-title"
}

func (m *Manager) accountMemberships(ctx context.Context, u *store.User, tn *tenantNames, gates acctGates) (any, error) {
	q := m.opt.Store.Q()
	ms, err := store.ListMemberships(ctx, q, u.ID)
	if err != nil {
		return nil, err
	}
	groups, err := store.UserGroups(ctx, q, u.ID)
	if err != nil {
		return nil, err
	}
	type groupOut struct {
		Name   string `json:"name"`
		Source string `json:"source"`
		Admin  bool   `json:"administrator"`
	}
	type orgOut struct {
		Slug     string     `json:"slug"`
		Included bool       `json:"included"`
		Name     string     `json:"name"`
		Role     string     `json:"role"`
		State    string     `json:"state"`
		Via      string     `json:"joinedBy"`
		Joined   string     `json:"joined"`
		Groups   []groupOut `json:"groups"`
	}
	// An organisation the session could not enter is only named: its slug, and why it is left out.
	type leftOut struct {
		Slug     string `json:"slug"`
		Included bool   `json:"included"`
		Reason   string `json:"reason"`
	}
	orgs := []any{}
	at := map[string]*orgOut{}
	for _, mb := range ms {
		if mb.TenantID == store.DefaultTenantID {
			continue
		}
		t := tn.get(mb.TenantID)
		if t == nil {
			continue
		}
		if !gates.open(mb.TenantID) {
			orgs = append(orgs, leftOut{t.Slug, false, gates.why(mb.TenantID)})
			continue
		}
		o := &orgOut{Slug: t.Slug, Included: true, Name: t.Name, Role: mb.Role, State: mb.State, Via: mb.Via, Joined: rfc(mb.Joined), Groups: []groupOut{}}
		orgs, at[mb.TenantID] = append(orgs, o), o
	}
	home := []groupOut{}
	for _, g := range groups {
		out := groupOut{g.Name, g.Source, g.Admin}
		if g.Tenant == store.DefaultTenantID {
			home = append(home, out)
		} else if o := at[g.Tenant]; o != nil {
			o.Groups = append(o.Groups, out)
		}
	}
	list, err := m.list(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	type spaceOut struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Organization string `json:"organization"`
		Personal     bool   `json:"personal"`
		Role         string `json:"role"`
		ViaGroups    bool   `json:"viaGroups"`
		Owner        bool   `json:"owner"`
		ExportLink   string `json:"exportLink,omitempty"`
	}
	sp := []spaceOut{}
	for _, in := range list {
		if in.Added || !gates.open(in.TenantID) {
			continue // a space they added is its organisation's, not their account's
		}
		role := in.Role
		if in.RoleName != "" {
			role = in.RoleName
		}
		o := spaceOut{ID: in.ID, Name: in.Name, Organization: tn.slug(in.TenantID), Personal: in.Personal, Role: role, ViaGroups: in.ViaGroups, Owner: in.Role == perm.Owner}
		if o.Owner {
			o.ExportLink = SpaceExportLink(in.ID)
		}
		sp = append(sp, o)
	}
	open, err := store.ListInvitesOfPerson(ctx, q, u.ID, store.MaxSpaceInvites, m.opt.Now())
	if err != nil {
		return nil, err
	}
	type inviteOut struct {
		Space   string `json:"space"`
		Name    string `json:"name"`
		Role    string `json:"role"`
		By      string `json:"by"`
		Created string `json:"created"`
		Email   string `json:"email,omitempty"`
	}
	inv := []inviteOut{}
	var sets map[string]store.SpaceRoleDef
	for _, i := range open {
		role := i.Role
		if !perm.ValidRole(role) {
			if sets == nil {
				if sets, err = store.SpaceRoleSets(ctx, q, store.DefaultTenantID); err != nil {
					return nil, err
				}
			}
			if n := RoleNameOf(sets, role); n != "" {
				role = n
			}
		}
		inv = append(inv, inviteOut{i.SpaceID, i.SpaceName, role, i.By.Username, rfc(time.UnixMilli(i.Created)), i.Email})
	}
	return map[string]any{
		"personalHome":  map[string]any{"role": u.Role, "groups": home},
		"organizations": orgs,
		"spaces":        sp,
		"invitations":   inv,
		"note":          "Space contents are not in this archive: export each space from its settings (exportLink, for the spaces you own).",
	}, nil
}

func (m *Manager) accountNotifications(ctx context.Context, userID string, gates acctGates) (any, error) {
	rows, err := store.AccountNotifications(ctx, m.opt.Store.Q(), userID, store.AccountDataMaxNotifications)
	if err != nil {
		return nil, err
	}
	type noteOut struct {
		ID      string          `json:"id"`
		Time    string          `json:"time"`
		Kind    string          `json:"kind"`
		Ref     string          `json:"ref,omitempty"`
		Payload json.RawMessage `json:"payload"`
		Read    bool            `json:"read"`
		ReadAt  string          `json:"readAt,omitempty"`
	}
	out := []noteOut{}
	for _, n := range rows {
		if !gates.open(n.Tenant) {
			continue // what an organisation said to the person is its own, and names its people
		}
		pl := json.RawMessage(n.Payload)
		if !json.Valid(pl) {
			pl = json.RawMessage(`{}`)
		}
		out = append(out, noteOut{n.ID, rfc(n.Created), n.Kind, n.Ref, pl, !n.ReadAt.IsZero(), rfc(n.ReadAt)})
	}
	return map[string]any{"notifications": out, "truncated": len(rows) >= store.AccountDataMaxNotifications}, nil
}

// accountTodos is the person's own to-dos. A to-do on a page whose space they can no longer read, or whose organization the
// session has not entered, is listed as lost with no space, page or page title: what they could read before is not
// kept in the archive of what they can reach now.
func (m *Manager) accountTodos(ctx context.Context, userID string, gates acctGates) (any, error) {
	q := m.opt.Store.Q()
	var rows []store.Todo
	for _, done := range []bool{false, true} {
		l, err := store.ListTodos(ctx, q, userID, done, "", store.TodoMaxOpen+store.TodoMaxDone, "")
		if err != nil {
			return nil, err
		}
		rows = append(rows, l...)
	}
	type spaceOut struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	type todoOut struct {
		ID        string       `json:"id"`
		Title     string       `json:"title"`
		Space     *spaceOut    `json:"space"`
		Page      *string      `json:"page"`
		PageTitle *string      `json:"pageTitle"`
		Access    string       `json:"access"`
		RemindAt  string       `json:"remindAt,omitempty"`
		TZ        string       `json:"tz,omitempty"`
		Repeat    *repeat.Rule `json:"repeat,omitempty"`
		Email     bool         `json:"email"`
		Done      string       `json:"done,omitempty"`
		FiredAt   string       `json:"firedAt,omitempty"`
		Late      bool         `json:"late"`
		Created   string       `json:"created"`
		Updated   string       `json:"updated"`
	}
	out := []todoOut{}
	for _, r := range rows {
		o := todoOut{ID: r.ID, Title: r.Title, Access: "ok", RemindAt: rfc(r.RemindAt), TZ: r.TZ, Repeat: repeat.Parse(r.RRule), Email: r.Email(), Done: rfc(r.DoneAt), FiredAt: rfc(r.FiredAt), Late: r.Late, Created: rfc(r.Created), Updated: rfc(r.Updated)}
		if r.HasPage() {
			in, ok, err := m.ReadableSpace(ctx, userID, r.SpaceID)
			switch {
			case err != nil || !ok || in.orgOnly || !gates.open(in.TenantID):
				o.Access = "lost"
			default:
				title := r.PageTitle
				page := r.PageID
				o.Space, o.Page, o.PageTitle = &spaceOut{in.ID, in.Name}, &page, &title
			}
		}
		out = append(out, o)
	}
	return map[string]any{"todos": out}, nil
}

// signinDetailKeys are the keys of an audit row's detail that the sign-in records keep: how
// and where through, and why it failed; nothing else a row may hold.
var signinDetailKeys = []string{"method", "provider", "reason", "created", "reverify", "ua", "userAgent", "client", "clientVersion"}

func (m *Manager) accountSignIns(ctx context.Context, userID string, now time.Time, gates acctGates) (any, error) {
	q := m.opt.Store.Q()
	since := now.AddDate(0, 0, -store.AccountDataAuditDays)
	rows, err := store.AccountAuditRows(ctx, q, userID, since, store.AccountDataMaxAudit)
	if err != nil {
		return nil, err
	}
	type eventOut struct {
		Time      string         `json:"time"`
		Event     string         `json:"event"`
		Category  string         `json:"category"`
		Method    string         `json:"method,omitempty"`
		Outcome   string         `json:"outcome"`
		By        string         `json:"by"`
		IP        string         `json:"ip,omitempty"`
		UserAgent string         `json:"userAgent,omitempty"`
		Detail    map[string]any `json:"detail,omitempty"`
	}
	events := []eventOut{}
	who := &actorKinds{m: m, ctx: ctx, by: map[string]*store.User{}, member: map[string]string{}}
	for _, r := range rows {
		if r.TenantID != "-" && !gates.open(r.TenantID) {
			continue // a row of an organisation that is left out
		}
		var d map[string]any
		_ = json.Unmarshal([]byte(r.Detail), &d)
		kept := map[string]any{}
		for _, k := range signinDetailKeys {
			if v, ok := d[k]; ok {
				kept[k] = v
			}
		}
		e := eventOut{Time: rfc(r.At), Event: r.Kind, Category: r.Category, Outcome: "ok", By: "you"}
		if s, ok := kept["method"].(string); ok {
			e.Method = s
		}
		for _, k := range []string{"ua", "userAgent"} {
			if s, ok := kept[k].(string); ok {
				e.UserAgent = s
				delete(kept, k)
			}
		}
		switch r.Kind {
		case "login_failed":
			e.Outcome = "failed"
		case "rate_limited", "lockout":
			e.Outcome = "blocked"
		}
		// The address and the browser are kept for what the person did themself. A row no one signed in
		// for (a request about the account made by whoever typed its name) is not theirs to hold the
		// address of; one an administrator or another account made says so, and has no address either.
		switch {
		case r.Actor == userID:
			e.IP = r.IP
		case r.Actor == "":
			e.By, e.UserAgent = "no one signed in", ""
		case who.admin(r.Actor, r.TenantID):
			e.By, e.UserAgent = "someone else (an administrator)", ""
		default:
			e.By, e.UserAgent = "another account", ""
		}
		// The client, like the browser's name, is kept only for what the person did themself.
		if r.Actor != userID {
			delete(kept, "client")
			delete(kept, "clientVersion")
		}
		if len(kept) > 0 {
			e.Detail = kept
		}
		events = append(events, e)
	}
	var idleBefore, createdBefore time.Time
	m.exp.mu.Lock()
	life := m.exp.sessionLife
	m.exp.mu.Unlock()
	if life != nil {
		idle, max := life(ctx, userID)
		if idle > 0 {
			idleBefore = now.Add(-idle)
		}
		if max > 0 {
			createdBefore = now.Add(-max)
		}
	}
	ss, err := store.AccountSessions(ctx, q, userID, idleBefore, createdBefore)
	if err != nil {
		return nil, err
	}
	type sessOut struct {
		Started   string `json:"started"`
		LastUsed  string `json:"lastUsed"`
		Method    string `json:"method"`
		Client    string `json:"client"`
		UserAgent string `json:"userAgent"`
		// ClientInfo is what the client said it is.
		ClientInfo *clientinfo.Client `json:"clientInfo,omitempty"`
	}
	open := []sessOut{}
	for _, s := range ss {
		o := sessOut{Started: rfc(s.Created), LastUsed: rfc(s.LastUsed), Method: s.Method, Client: s.Client, UserAgent: s.UserAgent}
		if s.Info.Known() {
			o.ClientInfo = &s.Info
		}
		open = append(open, o)
	}
	return map[string]any{
		"since":        rfc(since),
		"until":        rfc(now),
		"events":       events,
		"truncated":    len(rows) >= store.AccountDataMaxAudit,
		"openSessions": open,
		"note":         "Only your own sign-in and security records are here: those you made, and those about your account. The server keeps no approximate location; the address is as it was stored.",
	}, nil
}

// actorKinds tells whether the person that made a row was an administrator, once for each.
type actorKinds struct {
	m      *Manager
	ctx    context.Context
	by     map[string]*store.User
	member map[string]string // actor+"/"+tenant: their role there
}

func (a *actorKinds) admin(actor, tenant string) bool {
	u, ok := a.by[actor]
	if !ok {
		var err error
		if u, err = store.GetUser(a.ctx, a.m.opt.Store.Q(), store.AllTenants(), actor); err != nil {
			u = nil
		}
		a.by[actor] = u
	}
	if u == nil {
		return false
	}
	if u.IsAdmin() {
		return true
	}
	key := actor + "/" + tenant
	role, ok := a.member[key]
	if !ok {
		if ms, err := store.ListMemberships(a.ctx, a.m.opt.Store.Q(), actor); err == nil {
			for _, mb := range ms {
				if mb.TenantID == tenant {
					role = mb.Role
				}
			}
		}
		a.member[key] = role
	}
	return store.IsAdminRole(role)
}

var accountReadme = strings.Join([]string{
	"Your PetalBook account data / 你的 PetalBook 账号数据",
	"",
	"English",
	"-------",
	"This archive holds what the server keeps about your account. It never holds a password, a token value, a passkey's key or a session id.",
	"  account.json        Your profile, email addresses (with whether each is verified), language, the sign-in providers linked to your account",
	"                      (provider, your account's name there and its subject id at that provider, which is how the provider names you; never a token),",
	"                      the names and dates of your passkeys, and the names, access and dates of your API tokens.",
	"  memberships.json    The organizations you belong to with your role and groups, and the spaces you can reach with your role in each.",
	"                      Spaces you own are marked, with the address in the app where each can be exported: put it after the address you use",
	"                      for PetalBook (for example https://notes.example.com + /settings/import?space=ID#space-export-title).",
	"                      An organization that your session had not signed in to when you asked (one that requires its single sign-on, or that is disabled)",
	"                      is only named, with \"included\": false and the reason. Its data, groups, spaces and notifications are not here: sign in to that",
	"                      organization and ask for your account data again to include it. The open invitations to spaces you have are listed too.",
	"  notifications.json  Your notifications.",
	"  todos.json          Your to-dos with their reminders. A to-do on a page you can no longer read is listed as lost, without the space or page.",
	"  blocks.json         The people you blocked, with the date. Nothing here says whether anyone blocked you.",
	"  sign-ins.json       Your own sign-in and security records of the last 90 days: time, method, address, browser and outcome,",
	"                      and your sessions that are open now. No one else's records are included.",
	"Space contents are not in this archive. Export each space on its own: open its settings, General, Export space.",
	"Times are UTC, in RFC 3339.",
	"",
	"中文",
	"----",
	"此压缩包包含服务器保存的与你的账号有关的数据，不包含密码、令牌的值、通行密钥的密钥或会话编号。",
	"  account.json        你的个人资料、邮箱地址（及是否已验证）、语言、已关联的登录方式",
	"                      （提供方、你在该提供方的账号名称，以及提供方识别你所用的编号 subject id；绝不含令牌）、",
	"                      通行密钥的名称和日期，以及 API 令牌的名称、权限和日期。",
	"  memberships.json    你所属的组织及你的角色和所在的群组，以及你能访问的空间及你在其中的角色。",
	"                      你拥有的空间会被标出，并附有在应用中导出该空间的地址：把它接在你访问 PetalBook 所用的网址之后",
	"                      （例如 https://notes.example.com + /settings/import?space=ID#space-export-title）。",
	"                      申请时你这次登录还没有进入过的组织（要求用其单点登录的组织，或已停用的组织）只列出网址标识（slug），并标明 \"included\": false 及原因；",
	"                      其数据、群组、空间和通知都不在其中：请先登录该组织，再重新申请账号数据，即可包含它。你收到的尚未处理的空间邀请也会列出。",
	"  notifications.json  你的通知。",
	"  todos.json          你的待办及其提醒。位于你已无权阅读的页面上的待办标为 lost，不含空间和页面。",
	"  blocks.json         你屏蔽的人及屏蔽日期。此处不会说明是否有人屏蔽了你。",
	"  sign-ins.json       你本人最近 90 天的登录和安全记录：时间、方式、地址、浏览器和结果，以及你当前仍有效的会话。不含他人的记录。",
	"空间的内容不在此压缩包中，请逐个导出：打开该空间的设置，进入“常规”，使用“导出空间”。",
	"时间均为 UTC，格式为 RFC 3339。",
	"",
}, "\n")
