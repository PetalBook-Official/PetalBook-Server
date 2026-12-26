package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/store"
)

// What an OpenID Connect sign-in reads beyond the ID token (5.10): the claims
// the token lacks, from the provider's userinfo endpoint, and the groups of an
// Entra ID token that only points at them (overage), from Microsoft Graph.
// Both use the access token of the sign-in's own code exchange, which lives
// only in the callback.

const (
	// userinfoLimit bounds what a userinfo or Graph answer may be.
	userinfoLimit = 1 << 20
	// maxOverageGroups is the most groups read from Graph. A person in more is
	// refused (groups_too_many): a part of their groups would map some groups
	// and miss others, which can keep access they lost or take access they have.
	maxOverageGroups = 1000
	// maxGraphPages bounds the pages followed for those.
	maxGraphPages = 5
	// overageGraph is groups.overage when the groups of an overage are read
	// from Microsoft Graph.
	overageGraph = "graph"
)

// tokenCapture catches the access token the token endpoint answers with, for
// the library that exchanges the code does not hand it out.
type tokenCapture struct {
	mu              sync.Mutex
	access, refresh string
}

type captureKey struct{}

func withTokenCapture(ctx context.Context) (context.Context, *tokenCapture) {
	c := &tokenCapture{}
	return context.WithValue(ctx, captureKey{}, c), c
}

func (c *tokenCapture) token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.access
}

// refreshed is the refresh token, which only Sign in with Apple keeps.
func (c *tokenCapture) refreshed() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refresh
}

// keep reads the access token out of the answer of the token endpoint and
// puts the body back for the library.
func (c *tokenCapture) keep(resp *http.Response) {
	if resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, userinfoLimit+1))
	resp.Body.Close()
	if err != nil {
		resp.Body = io.NopCloser(bytes.NewReader(nil))
		return
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) > userinfoLimit {
		return
	}
	var t struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(body, &t) == nil && t.Access != "" && len(t.Access) <= 16<<10 {
		c.mu.Lock()
		c.access, c.refresh = t.Access, t.Refresh
		c.mu.Unlock()
	}
}

// userinfoEndpoint is the provider's userinfo address from its discovery
// document ("" when it has none, or it is not an https address).
func userinfoEndpoint(doc string) string {
	var d struct {
		Userinfo string `json:"userinfo_endpoint"`
	}
	if doc == "" || json.Unmarshal([]byte(doc), &d) != nil {
		return ""
	}
	u, err := url.Parse(d.Userinfo)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(d.Userinfo) > 2048 {
		return ""
	}
	return d.Userinfo
}

// oidcAPIClient is the client of the calls a sign-in makes with its access
// token: the provider's own (public addresses only for an organisation's
// provider), following no redirect.
func (s *Service) oidcAPIClient(owner string) *http.Client {
	c := *s.httpClientFor(owner)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if c.Timeout <= 0 || c.Timeout > 10*time.Second {
		c.Timeout = 10 * time.Second
	}
	return &c
}

var errOverTheLimit = errors.New("the answer is over the limit")

// readLimited reads an answer of at most userinfoLimit bytes.
func readLimited(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, userinfoLimit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > userinfoLimit {
		return nil, errOverTheLimit
	}
	return body, nil
}

// fetchUserinfo asks the userinfo endpoint for the person: GET with the access
// token, 200, a JSON object of at most 1 MiB.
func (s *Service) fetchUserinfo(ctx context.Context, rt *providerRT, endpoint, access string) (map[string]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "PetalBook")
	resp, err := s.oidcAPIClient(rt.row.Owner).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the userinfo address answered %d", resp.StatusCode)
	}
	body, err := readLimited(resp)
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return nil, errors.New("the userinfo answer is not a JSON object")
	}
	return doc, nil
}

// userinfoKeys are the claims a userinfo answer may add to a token's: what the
// sign-in reads, and the provider's groups claim.
func userinfoKeys(rt *providerRT) []string {
	keys := []string{"email", "email_verified", "name", "preferred_username"}
	if g, on := rt.groupsRead(); on {
		keys = append(keys, g.claimName(KindOIDC))
	}
	return keys
}

// wantsUserinfo says whether the token lacks something the provider's
// configuration needs: the address, a name, the verification of the address
// (Entra ID never sends it, and its addresses are never trusted for it), or the
// groups (an overage is the Graph's to read, not userinfo's).
func (s *Service) wantsUserinfo(rt *providerRT, c claimed, raw map[string]json.RawMessage) bool {
	if c.email == "" || c.name == "" {
		return true
	}
	if _, has := raw["email_verified"]; !has && !s.isEntra(rt) {
		return true
	}
	if _, on := rt.groupsRead(); on && !c.groups.present && !c.groups.overage {
		return true
	}
	return false
}

// oidcEnrich reads what the ID token lacks. It returns the sso_error code that
// ends the sign-in, or "" to go on. A userinfo that cannot be read leaves the
// sign-in with the token alone (a missing groups claim is then the provider's
// groups.missing); a userinfo of another subject ends it.
func (s *Service) oidcEnrich(ctx context.Context, rt *providerRT, c *claimed, sub string, raw map[string]json.RawMessage, access string) string {
	if access == "" {
		return ""
	}
	if ep := userinfoEndpoint(rt.row.Cache); ep != "" && rt.row.Template == "" && s.wantsUserinfo(rt, *c, raw) {
		doc, err := s.fetchUserinfo(ctx, rt, ep, access)
		switch {
		case err != nil:
			s.log.Warn("the userinfo of a sign-in could not be read", "provider", rt.row.Slug, "reason", userinfoReason(err))
		default:
			var got string
			if json.Unmarshal(doc["sub"], &got) != nil || got != sub {
				s.log.Warn("sign-in refused: the userinfo is of another subject than the ID token", "provider", rt.row.Slug)
				return "idp_error"
			}
			merged := make(map[string]json.RawMessage, len(raw)+4)
			for k, v := range raw {
				merged[k] = v
			}
			// email_verified speaks for the address it comes with: the userinfo's
			// counts only for the address the sign-in uses, never for another one
			// the token named. A token with no address uses the userinfo's.
			sameEmail := false
			var uiEmail, usedEmail string
			if json.Unmarshal(doc["email"], &uiEmail) == nil {
				if v, ok := merged["email"]; !ok || string(v) == "null" {
					usedEmail = uiEmail
				} else if json.Unmarshal(v, &usedEmail) != nil {
					usedEmail = ""
				}
				a, okA := store.EmailKey(strings.TrimSpace(uiEmail))
				b, okB := store.EmailKey(strings.TrimSpace(usedEmail))
				sameEmail = okA && okB && a == b
			}
			for _, k := range userinfoKeys(rt) {
				if k == "email_verified" && !sameEmail {
					continue
				}
				if v, ok := doc[k]; ok && string(v) != "null" {
					if cur, have := merged[k]; !have || string(cur) == "null" {
						merged[k] = v
					}
				}
			}
			if nc, err := identityFromClaims(rt, sub, merged); err == nil {
				*c = nc
			}
		}
	}
	if g, on := rt.groupsRead(); on && g.Overage == overageGraph && c.groups.overage {
		ids, code := s.graphGroups(ctx, rt, access)
		if code != "" {
			return code
		}
		gc := groupClaim{read: true, present: true}
		for _, id := range ids {
			gc.add(id)
		}
		c.groups = gc
	}
	return ""
}

// --- Microsoft Graph ------------------------------------------------------------------

// graphHosts are the hosts of Entra ID's sign-in, and Microsoft Graph's address
// in the same cloud.
var graphHosts = map[string]string{
	"login.microsoftonline.com":        "https://graph.microsoft.com",
	"login.microsoftonline.us":         "https://graph.microsoft.us",
	"login.partner.microsoftonline.cn": "https://microsoftgraph.chinacloudapi.cn",
}

// graphBase is Graph's address for the host of an issuer ("" when it is not
// an Entra ID host).
func (s *Service) graphBase(host string) string {
	if s.cfg.GraphBase != nil {
		return s.cfg.GraphBase(host)
	}
	return graphHosts[strings.ToLower(host)]
}

// isEntra says whether the provider's issuer is an Entra ID one.
func (s *Service) isEntra(rt *providerRT) bool { return s.isEntraIssuer(rt.cfg.Issuer) }

func (s *Service) isEntraIssuer(issuer string) bool { return s.entraGraph(issuer) != "" }

func (s *Service) entraGraph(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return ""
	}
	return s.graphBase(u.Host)
}

// graphGroups reads the ids of the groups the person is a member of, security
// groups only, from Microsoft Graph in the issuer's cloud: only that host, never
// an address the token names. More than maxOverageGroups, or an answer that
// cannot be read, ends the sign-in: a part of the groups is never mapped.
func (s *Service) graphGroups(ctx context.Context, rt *providerRT, access string) ([]string, string) {
	base := s.entraGraph(rt.cfg.Issuer)
	if base == "" {
		s.log.Warn("sign-in refused: the groups are too many, and the provider is not an Entra ID one", "provider", rt.row.Slug)
		return nil, "groups_unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := s.oidcAPIClient(rt.row.Owner)
	first := base + "/v1.0/me/getMemberObjects"
	next := first
	var ids []string
	seen := map[string]bool{}
	for page := 0; next != ""; page++ {
		if page >= maxGraphPages {
			s.log.Warn("sign-in refused: too many pages of groups", "provider", rt.row.Slug)
			return nil, "groups_too_many"
		}
		var out struct {
			Value []string `json:"value"`
			Next  string   `json:"@odata.nextLink"`
		}
		if err := graphPost(ctx, client, next, access, &out); err != nil {
			s.log.Warn("sign-in refused: the groups could not be read from Microsoft Graph", "provider", rt.row.Slug, "reason", userinfoReason(err))
			return nil, "groups_unavailable"
		}
		for _, id := range out.Value {
			if id == "" || len(id) > maxClaimBytes || !utf8.ValidString(id) || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		if len(ids) > maxOverageGroups {
			s.log.Warn("sign-in refused: the person is in more groups than are read", "provider", rt.row.Slug, "limit", maxOverageGroups)
			return nil, "groups_too_many"
		}
		next = ""
		if out.Next != "" {
			// The next page is on Graph's host and the same path, or it is not followed.
			u, err := url.Parse(out.Next)
			f, _ := url.Parse(first)
			if err != nil || f == nil || u.Scheme != f.Scheme || u.Host != f.Host || u.Path != f.Path || u.User != nil {
				s.log.Warn("sign-in refused: Microsoft Graph named a next page elsewhere", "provider", rt.row.Slug)
				return nil, "groups_unavailable"
			}
			next = out.Next
		}
	}
	return ids, ""
}

func graphPost(ctx context.Context, client *http.Client, address, access string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(`{"securityEnabledOnly":true}`))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "PetalBook")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Microsoft Graph answered %d", resp.StatusCode)
	}
	body, err := readLimited(resp)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errors.New("the answer of Microsoft Graph is not usable")
	}
	return nil
}
