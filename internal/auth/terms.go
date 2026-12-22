package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Agreeing again to changed terms (5.14, part 2; Core's docs/api.md "Agreeing
// again to changed terms"). A layer is the site or an organisation; its terms
// have a version (legal.version) and a person has agreed to a version of each
// layer that applies to them (the site's applies to everyone, an organisation's
// to its members). While the version in force is not the one they agreed to,
// their requests in that layer's context are refused 403 terms_required.
//
// Nothing here asks the database for a request: the versions in force are the
// settings' cache (updated when a setting changes), and what the person agreed to
// is read with the cached copy of their account (entry), which a new agreement
// drops.

// TermsLayer is a layer's terms as they are in force: its name ("site" or the
// organisation's id), the version and the two links.
type TermsLayer struct {
	Layer, Version, TermsURL, PrivacyURL string
}

func effText(eff map[string]*settings.Effective, key string) string {
	if e := eff[key]; e != nil {
		v, _ := e.Value.(string)
		return v
	}
	return ""
}

// siteTerms are the site's terms in force (Version "" when it has none). A
// settings cache that cannot be read is an error: the gate shuts rather than opens.
func (s *Service) siteTerms(ctx context.Context) (TermsLayer, error) {
	l := TermsLayer{Layer: store.SiteLayer}
	st := s.settings.Load()
	if st == nil {
		return l, nil
	}
	eff, err := st.For(ctx, "")
	if err != nil {
		return l, err
	}
	l.Version, l.TermsURL, l.PrivacyURL = effText(eff, settings.LegalVersion), effText(eff, settings.LegalTermsURL), effText(eff, settings.LegalPrivacyURL)
	return l, nil
}

// tenantTerms are an organisation's own terms in force: its version is the one it
// set itself (a version the site gave or locked is the site's layer, not a second
// one), and the links are those it has in effect (its own, or the site's).
// own says whether the organisation sets terms of its own at all: a version, or
// links of its own.
func (s *Service) tenantTerms(ctx context.Context, tenant string) (l TermsLayer, own bool, err error) {
	l.Layer = tenant
	st := s.settings.Load()
	if st == nil || tenant == "" || tenant == store.DefaultTenantID {
		return l, false, nil
	}
	eff, err := st.For(ctx, tenant)
	if err != nil {
		return l, false, err
	}
	if e := eff[settings.LegalVersion]; e != nil && e.Source == settings.Tenant {
		l.Version, _ = e.Value.(string)
	}
	l.TermsURL, l.PrivacyURL = effText(eff, settings.LegalTermsURL), effText(eff, settings.LegalPrivacyURL)
	own = l.Version != ""
	for _, k := range []string{settings.LegalTermsURL, settings.LegalPrivacyURL} {
		if e := eff[k]; e != nil && e.Source == settings.Tenant && effText(eff, k) != "" {
			own = true
		}
	}
	return l, own, nil
}

// layerTerms is siteTerms or tenantTerms by the layer's name.
func (s *Service) layerTerms(ctx context.Context, layer string) (TermsLayer, error) {
	if layer == store.SiteLayer {
		return s.siteTerms(ctx)
	}
	l, _, err := s.tenantTerms(ctx, layer)
	return l, err
}

// TermsDue is the layer whose terms the person must agree to before acting in
// the tenant ("" or the default tenant: their own home): the site's first, then
// the organisation's when they are a member of it. nil when none is due. It reads
// the cached copy of the person and the settings' cache: no query.
func (s *Service) TermsDue(ctx context.Context, userID, tenant string) (*TermsLayer, error) {
	site, err := s.siteTerms(ctx)
	if err != nil {
		return nil, err
	}
	var org TermsLayer
	hasOrg := false
	if tenant != "" && tenant != store.DefaultTenantID {
		if org, _, err = s.tenantTerms(ctx, tenant); err != nil {
			return nil, err
		}
		hasOrg = org.Version != ""
	}
	if site.Version == "" && !hasOrg {
		return nil, nil
	}
	c, err := s.entry(ctx, userID)
	if err != nil {
		return nil, err
	}
	if site.Version != "" && c.terms[store.SiteLayer] != site.Version {
		return &site, nil
	}
	if hasOrg {
		if _, member := c.access.Members[tenant]; member && c.terms[tenant] != org.Version {
			return &org, nil
		}
	}
	return nil, nil
}

// TermsInForce are the agreements a new account makes by registering (with
// acceptTerms): the versions in force of every layer that applies to a person of
// the tenant. The links are those the registration page showed.
func (s *Service) TermsInForce(ctx context.Context, tenant string) ([]store.TermsAcceptance, error) {
	now := s.now().UTC()
	var out []store.TermsAcceptance
	site, err := s.siteTerms(ctx)
	if err != nil {
		return nil, err
	}
	// Also with nothing set: the row then stands for the content rules, and asks for nothing later.
	out = append(out, store.TermsAcceptance{Layer: store.SiteLayer, Version: site.Version, TermsURL: site.TermsURL, PrivacyURL: site.PrivacyURL, At: now})
	org, own, err := s.tenantTerms(ctx, tenant)
	if err != nil {
		return nil, err
	}
	if own {
		out = append(out, store.TermsAcceptance{Layer: tenant, Version: org.Version, TermsURL: org.TermsURL, PrivacyURL: org.PrivacyURL, At: now})
	}
	return out, nil
}

// encodeTerms is what a registration or a request keeps of the agreements.
func encodeTerms(a []store.TermsAcceptance) string {
	if len(a) == 0 {
		return ""
	}
	type row struct {
		Layer      string `json:"layer"`
		Version    string `json:"version"`
		TermsURL   string `json:"termsUrl"`
		PrivacyURL string `json:"privacyUrl"`
		At         string `json:"at"`
	}
	rows := make([]row, len(a))
	for i, x := range a {
		rows[i] = row{x.Layer, x.Version, x.TermsURL, x.PrivacyURL, rfc3339(x.At)}
	}
	b, _ := json.Marshal(rows)
	return string(b)
}

// decodeTerms is encodeTerms read back; what cannot be read is none.
func decodeTerms(s string) []store.TermsAcceptance {
	if s == "" {
		return nil
	}
	var rows []struct {
		Layer      string `json:"layer"`
		Version    string `json:"version"`
		TermsURL   string `json:"termsUrl"`
		PrivacyURL string `json:"privacyUrl"`
		At         string `json:"at"`
	}
	if json.Unmarshal([]byte(s), &rows) != nil {
		return nil
	}
	out := make([]store.TermsAcceptance, 0, len(rows))
	for _, r := range rows {
		at, _ := time.Parse(time.RFC3339, r.At)
		out = append(out, store.TermsAcceptance{Layer: r.Layer, Version: r.Version, TermsURL: r.TermsURL, PrivacyURL: r.PrivacyURL, At: at})
	}
	return out
}

// AcceptTerms records that the signed-in person agrees to a layer's terms at
// the version in force: layer is "site" or the id of an organisation they are a
// member of, and the layer must have a version, which must be the one given
// (409 conflict otherwise: the terms changed under them). It replaces their row
// for the layer, drops their cached copy and writes terms_accepted.
func (s *Service) AcceptTerms(ctx context.Context, u store.User, layer, version, ip string) (store.TermsAcceptance, error) {
	tenant := store.DefaultTenantID
	if layer != store.SiteLayer {
		c, err := s.entry(ctx, u.ID)
		if err != nil {
			return store.TermsAcceptance{}, err
		}
		if _, member := c.access.Members[layer]; !member || layer == store.DefaultTenantID {
			return store.TermsAcceptance{}, errf(Invalid, "Layer is \"site\" or an organization you are a member of.")
		}
		tenant = layer
	}
	cur, err := s.layerTerms(ctx, layer)
	if err != nil {
		return store.TermsAcceptance{}, err
	}
	if cur.Version == "" || cur.Version != version {
		return store.TermsAcceptance{}, errf(Conflict, "The terms changed: read them again and agree to the version now in force.")
	}
	a := store.TermsAcceptance{UserID: u.ID, Layer: layer, Version: cur.Version, TermsURL: cur.TermsURL, PrivacyURL: cur.PrivacyURL, At: s.now().UTC()}
	if err := store.PutTermsAcceptance(ctx, s.st.Q(), a); err != nil {
		return a, err
	}
	s.dropUser(u.ID)
	s.Audit(AuditEvent{Kind: "terms_accepted", Tenant: tenant, Actor: u.ID, User: u.ID, Username: u.Username, IP: ip,
		Detail: map[string]any{"layer": layer, "version": cur.Version}})
	return a, nil
}

// TermsCounts is how many of the people a layer's terms apply to have agreed to
// its version in force, and how many have not.
type TermsCounts struct {
	Version           string
	Accepted, Pending int64
}

// TermsCountsOf counts for a layer: the agreements to the version in force by one
// indexed count, and the people it applies to (an organisation's from its usage
// row, the site's all the live accounts).
func (s *Service) TermsCountsOf(ctx context.Context, layer string) (TermsCounts, error) {
	cur, err := s.layerTerms(ctx, layer)
	if err != nil {
		return TermsCounts{}, err
	}
	out := TermsCounts{Version: cur.Version}
	if cur.Version == "" {
		return out, nil
	}
	if out.Accepted, err = store.CountTermsAccepted(ctx, s.st.Q(), layer, cur.Version); err != nil {
		return out, err
	}
	var total int64
	if layer == store.SiteLayer {
		n, err := store.CountUsers(ctx, s.st.Q(), store.AllTenants())
		if err != nil {
			return out, err
		}
		total = int64(n)
	} else {
		u, err := store.GetUsage(ctx, s.st.Q(), store.UsageTenant, layer)
		if err != nil {
			return out, err
		}
		total = u.People
	}
	out.Pending = max(total-out.Accepted, 0)
	return out, nil
}

// --- the notice -------------------------------------------------------------

const (
	termsNoticePage    = 50
	termsNoticeBackoff = 2 * time.Second
	// termsQueueRoom is how many messages may wait in the mail queue before the notice stops adding to it: it
	// leaves most of the queue (and of an organisation's share) to the mail people are waiting for.
	termsQueueRoom = 100
)

// termsNotices are the notices under way in this process, by layer.
type termsNotices struct {
	mu      sync.Mutex
	running map[string]bool
	wg      sync.WaitGroup
}

// NotifyTermsChanged tells everyone a layer's terms apply to, by mail, that they
// changed: one notice each, with no link, kept across a restart (a durable kind),
// by the layer's sender (the site's for the site). Nothing is sent while mail is
// off. It runs after the answer, one person at a time, and waits for the queue
// whenever a good share of it is taken, so it goes at the pace the site's mail
// goes at and leaves room for the rest; where it has got to is kept in
// terms_notices, so a restart goes on from there (ResumeTermsNotices). People the
// queue refuses for any other reason (a tenant's daily allowance) are skipped.
func (s *Service) NotifyTermsChanged(ctx context.Context, layer, version string) {
	if !s.MailEnabled() {
		return
	}
	if err := store.StartTermsNotice(ctx, s.st.Q(), layer, version, s.newID(), s.now().UTC()); err != nil {
		s.log.Warn("could not start the notice of changed terms", "layer", layer, "error", err)
		return
	}
	s.runTermsNotice(layer)
}

// ResumeTermsNotices goes on with the notices a restart interrupted. The serving
// process calls it once, with the notices of the mail outbox (RestoreMail).
func (s *Service) ResumeTermsNotices(ctx context.Context) {
	layers, err := store.TermsNoticeLayers(ctx, s.st.Q())
	if err != nil {
		s.log.Warn("could not read the notices of changed terms that were under way", "error", err)
		return
	}
	for _, l := range layers {
		s.runTermsNotice(l)
	}
}

func (s *Service) runTermsNotice(layer string) {
	n := &s.terms
	n.mu.Lock()
	if n.running[layer] {
		n.mu.Unlock() // it reads its place from the table at each person: a restarted notice is picked up
		return
	}
	if n.running == nil {
		n.running = map[string]bool{}
	}
	n.running[layer] = true
	n.wg.Add(1)
	n.mu.Unlock()
	go func() {
		defer func() {
			n.mu.Lock()
			delete(n.running, layer)
			n.mu.Unlock()
			n.wg.Done()
		}()
		for !s.closing.Load() {
			done, wait := s.termsNoticeStep(context.Background(), layer)
			if done {
				return
			}
			s.pause(wait)
		}
	}()
}

// pause waits d, or until the service is closing.
func (s *Service) pause(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end) && !s.closing.Load(); {
		time.Sleep(50 * time.Millisecond)
	}
}

// waitTermsNotices waits, at most d, for the notices under way to stop (they stop
// once the service is closing).
func (s *Service) waitTermsNotices(d time.Duration) {
	done := make(chan struct{})
	go func() { s.terms.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// termsNoticeStep queues the notice for the next page of people of a layer, or
// ends it: done when there is nothing more to do (it ended, or mail is off), else
// how long to wait before the next step. Each person's message and the notice's
// place move on in one transaction (the row of the outbox and the cursor), and
// only while the notice is still the start that was read: a notice that was
// started again (another version) is read afresh, and one whose version is no
// longer the layer's ends.
func (s *Service) termsNoticeStep(ctx context.Context, layer string) (done bool, wait time.Duration) {
	n, ok, err := store.GetTermsNotice(ctx, s.st.Q(), layer)
	if err != nil {
		s.log.Warn("could not read the notice of changed terms", "layer", layer, "error", err)
		return false, termsNoticeBackoff
	}
	if !ok || !s.MailEnabled() {
		return true, 0
	}
	// A layer whose version is not the one the notice is about (it changed again, or was cleared, or the
	// organisation is gone) has nothing to tell: the notice of the new version, if one was asked for, is its own.
	if cur, err := s.layerTerms(ctx, layer); err == nil && cur.Version != n.Version {
		_ = store.EndTermsNotice(ctx, s.st.Q(), layer, n.Gen)
		return true, 0
	}
	rows, err := store.TermsAudience(ctx, s.st.Q(), layer, n.Cursor, termsNoticePage)
	if err != nil {
		s.log.Warn("could not list the people to tell of changed terms", "layer", layer, "error", err)
		return false, termsNoticeBackoff
	}
	sender, org := "", ""
	if layer != store.SiteLayer {
		sender, org = layer, s.tenantName(layer)
	}
	// The language of each is their own, else the default language in effect for the layer.
	def := s.DefaultLanguage(ctx, "")
	if layer != store.SiteLayer {
		def = s.DefaultLanguage(ctx, layer)
	}
	for _, r := range rows {
		if s.closing.Load() {
			return true, 0
		}
		if s.mail.Stats().Waiting >= termsQueueRoom {
			return false, termsNoticeBackoff
		}
		if now, ok, err := store.GetTermsNotice(ctx, s.st.Q(), layer); err != nil || !ok || now.Gen != n.Gen {
			return false, 0 // started again, or ended: read it afresh
		}
		advanced, superseded := false, false
		advance := func(q store.Q) error {
			ok, err := store.AdvanceTermsNotice(ctx, q, layer, n.Gen, r.ID)
			if err == nil && !ok {
				superseded = true
				return errNoticeSuperseded
			}
			advanced = err == nil
			return err
		}
		if s.mailable(ctx, r.Email) {
			err := s.sendMailWith(sender, mail.KindTermsChanged, cmp.Or(r.Lang, def), r.Email, mail.Vars{Name: r.Name, Username: r.Username, Org: org}, advance)
			var ae *Error
			switch {
			case superseded:
				return false, 0
			case err == nil:
			case errors.As(err, &ae) && ae.Code == "unavailable":
				return false, termsNoticeBackoff // the queue is full: the same person again in a moment
			case errors.As(err, &ae) && ae.Code == "mail_not_configured":
				return true, 0
			default:
				s.log.Warn("could not queue a notice of changed terms", "layer", layer, "error", err)
			}
		}
		if !advanced {
			if ok, err := store.AdvanceTermsNotice(ctx, s.st.Q(), layer, n.Gen, r.ID); err != nil {
				s.log.Warn("could not record how far the notice of changed terms has got", "layer", layer, "error", err)
				return false, termsNoticeBackoff
			} else if !ok {
				return false, 0
			}
		}
	}
	if len(rows) < termsNoticePage {
		if err := store.EndTermsNotice(ctx, s.st.Q(), layer, n.Gen); err != nil {
			s.log.Warn("could not end the notice of changed terms", "layer", layer, "error", err)
		}
		return true, 0
	}
	return false, 0
}

var errNoticeSuperseded = errors.New("the notice was started again")
