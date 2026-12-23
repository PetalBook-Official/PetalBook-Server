package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/store"
)

// RequiredPermissions are what the App needs, and the level of each.
var RequiredPermissions = map[string]string{repoCreation: "write", "contents": "write", "metadata": "read"}

// repoCreation is GitHub's "Repository creation" permission. Apps made before
// it was offered hold administration instead, which also lets them create
// repositories (hasPermission).
const repoCreation = "repository_creation"

// AppView is the App's settings as an administrator sees them. No secret is in it.
type AppView struct {
	// ID, Label and BaseURL say which provider it is: its id (slug), what it is
	// called, and the web address of its GitHub. Scope is "site" or "organization"
	// (an organisation's own, whose id is OwnerTenant).
	ID, Label, BaseURL string
	Scope, OwnerTenant string
	Configured         bool
	AppID              string
	ClientID           string
	Slug, Name         string
	Owner              string
	HTMLURL            string
	InstallURL         string
	KeySet             bool
	Fingerprint        string
	SecretSet          bool
	// HookSet: the webhook secret is kept; WebhookURL is where GitHub sends the events.
	HookSet     bool
	WebhookURL  string
	CallbackURL string
	// SigninCallbackURL is where GitHub sends people who sign in with the App's client.
	SigninCallbackURL string
	Permissions       map[string]string
	Missing           []string
	UserAuthorizaton  bool
	Checked           time.Time
	Spaces            int
	Authorizations    int
	// Gaps lists the installations that lack a permission, from the last check.
	Gaps []Gap
	// AnyAccount: the App can be installed on any account (nil: not known). A
	// person can only install it on their own account when it can.
	AnyAccount *bool
	// Events are the webhook events the App subscribes to (GitHub's answer when
	// it was saved, and of the daily look). PushEvents says "push" is among them.
	Events     []string
	PushEvents bool
}

// Gap is an installation that lacks permissions the App needs.
type Gap struct {
	ID      int64
	Account string
	Missing []string
}

func missingPermissions(have map[string]string) []string {
	out := []string{}
	for _, k := range []string{repoCreation, "contents", "metadata"} {
		if !hasPermission(have, k, RequiredPermissions[k]) {
			out = append(out, k)
		}
	}
	return out
}

// View is what the administrator sees of the App.
func (s *Service) View(ctx context.Context) (*AppView, error) {
	st, err := s.state(ctx)
	if err != nil {
		return nil, err
	}
	v := &AppView{CallbackURL: s.CallbackURL(), SigninCallbackURL: s.SigninCallbackURL(), WebhookURL: s.WebhookURL(),
		ID: s.id, Label: s.name, BaseURL: s.c.Web(), Scope: "site"}
	if s.owner != store.ConnProviderSite {
		v.Scope, v.OwnerTenant = "organization", s.owner
	}
	if st == nil {
		return v, nil
	}
	q := s.opt.Store.Q()
	spaces, err := store.CountGitHubSpaces(ctx, q, s.id)
	if err != nil {
		return nil, err
	}
	auths, err := store.CountProviderLinks(ctx, q, s.id)
	if err != nil {
		return nil, err
	}
	r := st.rec
	v.Configured, v.AppID, v.ClientID, v.Slug, v.Name, v.Owner, v.HTMLURL = true, r.AppID, r.ClientID, r.Slug, r.Name, r.Owner, r.HTMLURL
	v.InstallURL = installURL(r.HTMLURL)
	v.KeySet, v.Fingerprint, v.SecretSet, v.HookSet = true, r.Fingerprint, st.secret != "", st.hook != ""
	v.Permissions, v.Missing = r.Permissions, missingPermissions(r.Permissions)
	v.UserAuthorizaton = st.userAuth(s.opt.PublicURL)
	v.Checked, v.Spaces, v.Authorizations = r.Checked, spaces, auths
	for _, g := range r.Gaps {
		v.Gaps = append(v.Gaps, Gap{ID: g.ID, Account: g.Account, Missing: g.Missing})
	}
	v.AnyAccount = r.AnyAccount
	v.Events, v.PushEvents = r.Events, slices.Contains(r.Events, "push")
	return v, nil
}

func installURL(htmlURL string) string {
	if htmlURL == "" {
		return ""
	}
	return strings.TrimRight(htmlURL, "/") + "/installations/new"
}

// SaveRequest is a change to the App's settings; a nil or empty field leaves
// what is stored (ClientID "" removes the client id and secret).
type SaveRequest struct {
	AppID        string
	PrivateKey   string
	ClientID     *string
	ClientSecret string
	// WebhookSecret is kept sealed when given (an App made from a manifest has one).
	WebhookSecret string
	// By is who makes the change (a user id), kept with the secrets.
	By string
}

func (s *Service) appInUse(spaces, auths int) *connections.Error {
	var parts []string
	if spaces > 0 {
		parts = append(parts, strconv.Itoa(spaces)+" space(s) sync through the App")
	}
	if auths > 0 {
		parts = append(parts, strconv.Itoa(auths)+" user(s) are connected")
	}
	return s.errf(http.StatusConflict, CodeInUse, "Another GitHub App cannot be set while %s: switch or disconnect those first.", strings.Join(parts, " and "))
}

// Save checks the App with GitHub and stores it. It saves nothing when a check
// fails.
func (s *Service) Save(ctx context.Context, req SaveRequest) (*AppView, error) {
	old, err := s.state(ctx)
	if err != nil {
		return nil, err
	}
	appID := strings.TrimSpace(req.AppID)
	keyPEM := strings.TrimSpace(req.PrivateKey)
	clientID, secretNew := "", strings.TrimSpace(req.ClientSecret)
	var secret string
	if old != nil {
		if appID == "" {
			appID = old.rec.AppID
		}
		clientID, secret = old.rec.ClientID, old.secret
	}
	if req.ClientID != nil {
		clientID = strings.TrimSpace(*req.ClientID)
	}
	if secretNew != "" {
		secret = secretNew
	}
	if old == nil && (appID == "" || keyPEM == "") {
		return nil, s.errf(http.StatusBadRequest, CodeInvalid, "The first save needs appId and privateKey.")
	}
	if appID == "" || strings.ContainsAny(appID, " \t\r\n/") {
		return nil, s.errf(http.StatusBadRequest, CodeInvalid, "appId is missing or malformed.")
	}
	if clientID == "" {
		secret = ""
	} else if secret == "" || (old != nil && clientID != old.rec.ClientID && secretNew == "") {
		return nil, s.errf(http.StatusBadRequest, CodeInvalid, "clientId and clientSecret go together.")
	}
	var pemBytes []byte
	if keyPEM != "" {
		pemBytes = []byte(keyPEM)
	} else if old != nil {
		pem, ok, err := s.vault.Open(ctx, s.opt.Store.Q(), s.scope(), s.secretName(secrets.GitHubAppKey))
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, s.errf(http.StatusBadRequest, CodeInvalid, "The App has no private key; give privateKey.")
		}
		pemBytes = []byte(pem)
	}
	key, err := githubapp.ParseKey(pemBytes)
	if err != nil {
		return nil, s.errf(http.StatusBadRequest, CodeKeyInvalid, "The private key must be an RSA key in PEM form (PKCS#1 or PKCS#8): %s.", err.Error())
	}
	if len(keyPEM) > 16<<10 || len(secret) > 1024 || len(clientID) > 256 {
		return nil, s.errf(http.StatusBadRequest, CodeInvalid, "A value is too long.")
	}
	// Another App strands everything made with this one. Another (or no)
	// client id only strands the users' connections: spaces syncing through an
	// installation need the key alone, and a space via a user needs a connection.
	appChanged := old != nil && appID != old.rec.AppID
	clientChanged := old != nil && old.rec.ClientID != "" && clientID != old.rec.ClientID
	if appChanged || clientChanged {
		q := s.opt.Store.Q()
		spaces := 0
		if appChanged {
			if spaces, err = store.CountGitHubSpaces(ctx, q, s.id); err != nil {
				return nil, err
			}
		}
		auths, err := store.CountProviderLinks(ctx, q, s.id)
		if err != nil {
			return nil, err
		}
		if spaces > 0 || auths > 0 {
			if !appChanged {
				return nil, s.errf(http.StatusConflict, CodeInUse, "The client id cannot be changed or removed while %d user(s) are connected: they disconnect first.", auths)
			}
			return nil, s.appInUse(spaces, auths)
		}
	}
	app, err := s.c.NewApp(appID, key)
	if err != nil {
		return nil, s.errf(http.StatusBadRequest, CodeInvalid, "%s.", err.Error())
	}
	info, err := app.AppInfo(ctx)
	if err != nil {
		if githubapp.IsStatus(err, http.StatusUnauthorized, http.StatusNotFound, http.StatusForbidden) && !limited(err) {
			return nil, s.errf(http.StatusBadRequest, CodeAppRejected, "GitHub does not accept this private key for App %s.", appID)
		}
		return nil, s.unreachable(err)
	}
	if strconv.FormatInt(info.ID, 10) != appID && info.ClientID != appID {
		return nil, s.errf(http.StatusBadRequest, CodeAppRejected, "The key belongs to App %d, not %s.", info.ID, appID)
	}
	if clientID != "" {
		if info.ClientID != clientID {
			return nil, s.errf(http.StatusBadRequest, CodeClientRejected, "%s is not the client id of this App.", clientID)
		}
		ok, err := s.c.CheckClient(ctx, clientID, secret)
		if err != nil {
			return nil, s.unreachable(err)
		}
		if !ok {
			return nil, s.errf(http.StatusBadRequest, CodeClientRejected, "GitHub does not accept this client id and secret.")
		}
	}
	rec := appRecord{AppID: appID, ClientID: clientID, Fingerprint: githubapp.Fingerprint(key), Slug: info.Slug, Name: info.Name,
		Owner: info.Owner.Login, HTMLURL: info.HTMLURL, Permissions: info.Permissions, Checked: s.opt.Now().UTC(), AnyAccount: info.Public,
		Events: info.Events}
	if old != nil && old.rec.AppID == appID && rec.AnyAccount == nil {
		rec.AnyAccount = old.rec.AnyAccount
	}
	raw, _ := json.Marshal(rec)
	// The row's App and its secrets are written together.
	err = s.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.PutGitHubApp(ctx, q, store.GitHubApp{ID: s.id, Owner: s.owner, Name: s.name, App: string(raw), ClientID: clientID, BaseURL: s.c.Web()}, s.opt.Now()); err != nil {
			return err
		}
		if err := s.vault.Set(ctx, q, s.scope(), s.secretName(secrets.GitHubAppKey), string(pemBytes), req.By); err != nil {
			return err
		}
		if secret == "" {
			if err := s.vault.Clear(ctx, q, s.scope(), s.secretName(secrets.GitHubClientSecret)); err != nil {
				return err
			}
		} else if err := s.vault.Set(ctx, q, s.scope(), s.secretName(secrets.GitHubClientSecret), secret, req.By); err != nil {
			return err
		}
		switch {
		case req.WebhookSecret != "":
			return s.vault.Set(ctx, q, s.scope(), s.secretName(secrets.GitHubWebhookSecret), req.WebhookSecret, req.By)
		case old == nil || old.rec.AppID != appID:
			return s.vault.Clear(ctx, q, s.scope(), s.secretName(secrets.GitHubWebhookSecret))
		}
		return nil
	})
	var he *store.GitHubHostError
	if errors.As(err, &he) {
		return nil, s.errf(http.StatusConflict, CodeHostMismatch,
			"The GitHub sign-in provider is set up for %s and %d account(s) are linked to it; this App is on %s. Delete that provider, or remove its linked accounts, before setting the App up here.",
			he.Have, he.Links, he.Want)
	}
	if err != nil {
		return nil, err
	}
	s.forget()
	s.tok.DropProvider(s.id)
	s.rowChanged(ctx)
	s.changed("")
	return s.View(ctx)
}

func limited(err error) bool {
	var se *githubapp.StatusError
	return errors.As(err, &se) && se.RateLimited
}

// unreachable answers for a check that could not be made.
func (s *Service) unreachable(err error) error {
	if strings.Contains(err.Error(), "is not a public address") {
		e := s.errf(http.StatusBadRequest, CodeInvalid, "The GitHub is not on a public address: the server never connects to one.")
		e.Reason = ReasonPublicHost
		return e
	}
	if e := s.wrap(err); e != nil {
		var he *connections.Error
		if errors.As(e, &he) {
			return he
		}
	}
	return s.errf(http.StatusServiceUnavailable, CodeUnavailable, "GitHub could not be asked right now; nothing was saved.")
}

// PrepareDelete is the first half of removing the GitHub provider: it refuses
// while spaces sync through the App, and takes what is needed to revoke the
// people's grants (their tokens, opened now: the rows are about to go). The
// caller deletes the row (Delete does; sign-in's own deletion does, which asks
// about the people who can sign in only with it) and then calls finish, which
// revokes the grants (best effort), drops the App's secrets and every cached
// token. finish is nil when there is no App.
func (s *Service) PrepareDelete(ctx context.Context) (finish func(context.Context), err error) {
	st, err := s.state(ctx)
	if err != nil {
		return nil, err
	}
	if st == nil && s.id == ProviderID {
		return nil, nil // the first provider, never set up: there is nothing to remove
	}
	q := s.opt.Store.Q()
	n, err := store.CountGitHubSpaces(ctx, q, s.id)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, s.errf(http.StatusConflict, CodeInUse, "%d space(s) sync through the App: switch or disconnect those first.", n)
	}
	if t, err := store.CountProviderStorageTargets(ctx, q, s.id); err != nil {
		return nil, err
	} else if t > 0 {
		return nil, s.errf(http.StatusConflict, CodeInUse, "%d storage target(s) are made through the App: remove those first.", t)
	}
	var grants []string
	had := map[string]bool{} // the accounts among them: a grant is one for each
	end := time.Now().Add(10 * time.Second)
	if st != nil {
		links, err := store.ListProviderRepoLinks(ctx, q, s.id)
		if err != nil {
			return nil, err
		}
		for i := range links {
			l := &links[i]
			if l.AccessEnc == "" {
				continue
			}
			access, err := s.tok.OpenAccess(l)
			if s.ended(l.AccessExpires) {
				// GitHub takes no token that has ended. The link gets the new pair, as
				// the caller may still refuse the removal.
				if time.Now().After(end) {
					continue
				}
				access, err = s.tok.Token(ctx, s.id, l.UserID)
			}
			if err != nil {
				s.log.Info("the grant of a connection could not be revoked", "reason", grantReason(err))
			} else if access != "" {
				grants = append(grants, access)
				had[l.Subject] = true
			}
		}
		if grants, err = s.grantsOfCopies(ctx, grants, had, end); err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context) {
		if st != nil && st.rec.ClientID != "" && st.secret != "" {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			for _, g := range grants {
				if err := s.c.RevokeGrant(rctx, st.rec.ClientID, st.secret, g); err != nil {
					s.log.Info("GitHub did not revoke a grant", "reason", reason(err))
				}
			}
			cancel()
		}
		err := s.opt.Store.Tx(ctx, func(q store.Q) error {
			for _, name := range []string{secrets.GitHubAppKey, secrets.GitHubClientSecret, secrets.GitHubWebhookSecret} {
				if err := s.vault.Clear(ctx, q, s.scope(), s.secretName(name)); err != nil {
					return err
				}
			}
			if s.id != ProviderID {
				return nil
			}
			return store.ClearPagesCopies(ctx, q) // they are of this App and good for nothing now
		})
		if err != nil {
			s.log.Error("could not remove the GitHub App's secrets", "error", err)
		}
		s.forget()
		s.tok.DropProvider(s.id)
		s.rowChanged(ctx)
		if s.onRemoved != nil && s.id != ProviderID {
			s.onRemoved(s.id)
		}
	}, nil
}

// grantsOfCopies adds to grants an access token of each account that only a
// sealed copy holds a grant of. One whose token has ended is renewed first, but
// none after end: this is best effort.
func (s *Service) grantsOfCopies(ctx context.Context, grants []string, had map[string]bool, end time.Time) ([]string, error) {
	all, err := store.PagesCopies(ctx, s.opt.Store.Q())
	if err != nil {
		return nil, err
	}
	for _, x := range all {
		o, err := s.unseal(x)
		if err != nil || !s.holds(o, o.Subject) || had[o.Subject] || time.Now().After(end) {
			continue
		}
		p, err := s.copyPair(ctx, &copies{s: s, repo: x.Repo, branch: x.Branch, userID: x.UserID})
		if err != nil {
			s.log.Info("the grant of a sealed copy could not be revoked", "reason", grantReason(err))
			continue
		}
		had[o.Subject] = true
		grants = append(grants, p.Access)
	}
	return grants, nil
}

// Delete removes the GitHub provider: the App's settings, everyone's links (the
// sign-ins too; GitHub is asked to revoke each grant) and the shared marks.
func (s *Service) Delete(ctx context.Context) error {
	finish, err := s.PrepareDelete(ctx)
	if err != nil || finish == nil {
		return err
	}
	if err := store.DeleteGitHubProvider(ctx, s.opt.Store.Q(), s.id); err != nil {
		return err
	}
	finish(ctx)
	return nil
}

// --- the lists' cursors -------------------------------------------------------------

// cursor is opaque to clients: a page number of GitHub's list.
type cursor struct {
	Kind string `json:"k"`           // "p": a page of GitHub's list
	Page int    `json:"p,omitempty"` // "p"
}

func encodeCursor(c cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Service) decodeCursor(in string) (cursor, error) {
	if in == "" {
		return cursor{}, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(in)
	var c cursor
	if err != nil || json.Unmarshal(b, &c) != nil || c.Page < 0 {
		return cursor{}, s.errf(http.StatusBadRequest, CodeInvalid, "The cursor is not one this server made.")
	}
	return c, nil
}

func (s *Service) listError(err error) error {
	if githubapp.IsStatus(err, http.StatusUnauthorized) && !limited(err) {
		return s.errf(http.StatusConflict, CodeNotConfigured, "GitHub no longer accepts the App's key; an administrator must fix the App.")
	}
	return s.unreachable(err)
}

// --- re-checking the App ------------------------------------------------------------

const (
	// maxCheckPages bounds the installations a re-check reads (30 a page).
	maxCheckPages = 5
	// maxGaps bounds the installations listed as lacking a permission.
	maxGaps = 20
	// autoRecheckEvery is the least time between the checks a refused token
	// causes, so a run of refusals asks GitHub once.
	autoRecheckEvery = time.Minute
)

// Recheck reads the App and its installations from GitHub again and stores
// what the permissions are now, so the administrator sees today's answer, not
// the one from the day the App was saved.
func (s *Service) Recheck(ctx context.Context) (*AppView, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.refresh(ctx, st); err != nil {
		return nil, err
	}
	return s.View(ctx)
}

// autoRecheck is Recheck for a token that was refused over a permission: it
// runs at most once a minute and never fails the caller.
func (s *Service) autoRecheck(ctx context.Context, st *appState) {
	now := s.opt.Now()
	s.mu.Lock()
	if !s.autoAt.IsZero() && now.Sub(s.autoAt) < autoRecheckEvery {
		s.mu.Unlock()
		return
	}
	s.autoAt = now
	s.mu.Unlock()
	if err := s.refresh(ctx, st); err != nil {
		s.log.Info("could not re-check the GitHub App after a permission refusal", "reason", reason(err))
	}
}

var testHookBeforeRefreshWrite func()

func (s *Service) refresh(ctx context.Context, st *appState) error {
	info, err := st.app.AppInfo(ctx)
	if err != nil {
		return s.listError(err)
	}
	var gaps []gapRec
	another := false // an installation on an account that is not the App owner's
	page := 0
	for n := 0; n < maxCheckPages; n++ {
		list, next, err := st.app.Installations(ctx, page)
		if err != nil {
			return s.listError(err)
		}
		for _, in := range list {
			if !strings.EqualFold(in.Account.Login, info.Owner.Login) {
				another = true
			}
			if m := missingPermissions(in.Permissions); len(m) > 0 && !in.Suspended() && len(gaps) < maxGaps {
				gaps = append(gaps, gapRec{ID: in.ID, Account: in.Account.Login, Missing: m})
			}
		}
		if next == 0 {
			break
		}
		page = next
	}
	// Write onto what is stored now, and only if it is still this App.
	raw, ok, err := store.GetGitHubApp(ctx, s.opt.Store.Q(), s.id)
	if err != nil {
		return err
	}
	var rec appRecord
	if !ok || json.Unmarshal([]byte(raw), &rec) != nil || rec.AppID != st.rec.AppID || rec.Fingerprint != st.rec.Fingerprint {
		return nil // saved again or removed meanwhile: that is newer than this
	}
	rec.Slug, rec.Name, rec.Owner, rec.HTMLURL = info.Slug, info.Name, info.Owner.Login, info.HTMLURL
	rec.Permissions, rec.Checked, rec.Gaps, rec.Events = info.Permissions, s.opt.Now().UTC(), gaps, info.Events
	switch {
	case info.Public != nil:
		rec.AnyAccount = info.Public
	case another:
		yes := true
		rec.AnyAccount = &yes
	}
	b, _ := json.Marshal(rec)
	if testHookBeforeRefreshWrite != nil {
		testHookBeforeRefreshWrite()
	}
	// Written only if the setting is still the one read above: an App saved in
	// the meantime is newer than this check and stays.
	if _, err := store.CompareAndSetGitHubApp(ctx, s.opt.Store.Q(), s.id, raw, string(b), s.opt.Now()); err != nil {
		return err
	}
	s.forget()
	s.rowChanged(ctx)
	return nil
}
