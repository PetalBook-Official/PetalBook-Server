package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/store"
)

// A provider asked in the sign-in of an app (Core's docs/design/milestones/native-sign-in.md).
// The provider's page is shown in a sheet of the phone's system, whose cookies are not the
// app's: no session is read there and none is made. The answer goes back to the app with a
// code, and what the answer is good for happens when the app gives the code
// (AppFlow.Answer): then the provider and the account are looked at as they are.

// AppFlow is where the answer of a provider goes that an app asked for.
type AppFlow interface {
	// Answer gives the address the sheet goes to: with a code that redeem is for, or with
	// why it failed (redeem nil). "" when nobody waits for it any more.
	Answer(redeem Redeem, failed string) string
}

// Redeem does what the provider's answer is good for. It gives the cookie's value of the
// session of the sign-in that is to be finished ("" for a verification and a link), or why
// it failed.
type Redeem func(ctx context.Context, ip string) (session, failed string)

// AppBegin is what an attempt of an app is begun with.
type AppBegin struct {
	Flow AppFlow
	// Platform is kept in the cookie, for an answer whose attempt is not known any more.
	Platform string
	// Same is the person who signs in again: the identity has to be theirs. "" for anybody.
	Same string
	// Device is the one that proves an organization's sign-in (the intent verify).
	Device string
	// Ask says that the person has to be asked before the provider answers, also one who is
	// signed in there: BeginResult.Asks says whether the provider does that.
	Ask bool

	redeemed bool
}

// ofApp marks the state that a provider is given for an attempt of an app, so that its answer
// says whose it is also when the attempt, or its cookie, is gone: a sign-in that is under way
// in the browser itself is another. The mark decides which page says that it is over, and
// nothing else.
func ofApp(platform string) string { return "." + platform }

// appOf is the platform of the app whose attempt had the state; "" for a browser's.
func appOf(state string) string {
	switch _, platform, _ := strings.Cut(state, "."); platform {
	case apphost.Desktop, apphost.IOS, apphost.Android:
		return platform
	}
	return ""
}

// lostOf is the platform of the app that an answer with the state is for, when it is for no
// attempt that is known; "" when it is the browser's. held is the platform of the cookie that
// an attempt of an app left here. An answer for a phone counts as that only where one did:
// its address opens the app, which may be waiting for another.
func lostOf(state, held string) string {
	if of := appOf(state); of == apphost.Desktop || held != "" {
		return of
	}
	return ""
}

// appCookie ties an attempt of an app to the sheet, whose cookies may be those of the
// person's browser: a sign-in that is under way there keeps its own.
const appCookie = "petalbook_oidc_app"

func (s *Service) attemptCookie(app *AppBegin, binding string) *http.Cookie {
	if app == nil {
		return s.ssoCookie(binding)
	}
	return s.FlowCookie(appCookie, app.Platform+"."+binding, pendingTTL)
}

func samlAppCookieName(slug string) string { return "__Secure-petalbook_samlapp_" + slug }

func (s *Service) samlAppCookie(slug, value string, maxAge int) *http.Cookie {
	ck := s.samlCookie(slug, value, maxAge)
	ck.Name = samlAppCookieName(slug)
	return ck
}

func (s *Service) samlAttemptCookie(app *AppBegin, slug, binding string, maxAge int) *http.Cookie {
	if app == nil {
		return s.samlCookie(slug, binding, maxAge)
	}
	return s.samlAppCookie(slug, app.Platform+"."+binding, maxAge)
}

// SSOAttempt is the attempt that a callback answers, by the cookies: the sheet of an app
// and the browser may each have one.
type SSOAttempt struct {
	Binding string
	// Clear is the cookie to remove when it is over.
	Clear *http.Cookie
	// Lost is the platform of the app when the answer can only be its, and the attempt is over.
	Lost string
}

func (s *Service) SSOAttemptOf(r *http.Request, state string) SSOAttempt {
	platform := ""
	if ck, err := r.Cookie(s.FlowCookieName(appCookie)); err == nil {
		var binding string
		if platform, binding, _ = strings.Cut(ck.Value, "."); s.pending.has(binding, state) {
			return SSOAttempt{Binding: binding, Clear: s.ClearFlowCookie(appCookie)}
		}
	}
	if of := lostOf(state, platform); of != "" {
		return SSOAttempt{Clear: s.ClearFlowCookie(appCookie), Lost: of}
	}
	if ck, err := r.Cookie(s.SSOCookieName()); err == nil || platform == "" {
		a := SSOAttempt{Clear: s.ClearSSOCookie()}
		if err == nil {
			a.Binding = ck.Value
		}
		return a
	}
	return SSOAttempt{Clear: s.ClearFlowCookie(appCookie), Lost: platform}
}

func (p *pendingStore) has(id, state string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.items[id]
	return e != nil && p.now().Before(e.expires) && ctEqual(e.stateValue, state)
}

var microsoftAuthorize = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9.-]*/oauth2/v2\.0/authorize$`)

// asking is the authorization address of a provider that asks the person which account to
// use, also when there is a session with it, and true. For any other address, unchanged,
// it is false. It goes by the address itself and not by how the provider was set up:
//   - Google, OpenID Connect: "prompts the user to select a user account".
//   - Microsoft, v2.0, /{tenant}/oauth2/v2.0/authorize: "interrupts single sign-on". Not
//     together with login_hint. Azure AD B2C has a policy in its path, and does as that says.
//   - GitHub: "Forces the account picker to appear". Only on github.com.
//   - Apple has no such parameter, and always asks.
//
// Google's login_hint suppresses the account chooser, so an address has none here.
// prompt=login (askAgain) asks for more, and stays.
func asking(authURL string) (string, bool) {
	u, err := url.Parse(authURL)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return authURL, false
	}
	switch host, path := strings.ToLower(u.Host), u.EscapedPath(); {
	case host == "appleid.apple.com" && path == "/auth/authorize":
		return authURL, true
	case host == "accounts.google.com" && path == "/o/oauth2/v2/auth",
		host == "login.microsoftonline.com" && microsoftAuthorize.MatchString(path),
		host == "github.com" && path == "/login/oauth/authorize":
	default:
		return authURL, false
	}
	q := u.Query()
	if v := q["prompt"]; len(v) != 1 || v[0] != "login" {
		q.Set("prompt", "select_account")
	}
	q.Del("login_hint")
	u.RawQuery = q.Encode()
	return u.String(), true
}

// answered is the outcome of an attempt: that of an app goes back to the app.
func (s *Service) answered(out Outcome, e *pendingEntry) Outcome {
	if e == nil || e.app == nil || out.Code == "" {
		return out
	}
	return Outcome{Redirect: e.app.Flow.Answer(nil, out.Code), Clear: out.Clear}
}

func (s *Service) redeemer(rt *providerRT, e pendingEntry, c claimed) Redeem {
	return func(ctx context.Context, ip string) (string, string) {
		cur := s.provs.getID(rt.row.ID)
		if cur == nil || !cur.row.Updated.Equal(rt.row.Updated) || !s.signInOn(ctx, cur) {
			return "", "provider_unavailable"
		}
		app := *e.app
		app.redeemed = true
		e.app = &app
		out := s.finishSSO(ctx, cur, &e, c, "", ip, nil)
		return out.Session, out.Code
	}
}

// sameAgain refuses an identity that is not that of the person who signs in again in an app.
func (s *Service) sameAgain(ctx context.Context, rt *providerRT, e *pendingEntry, c claimed) error {
	if e.app == nil || e.app.Same == "" {
		return nil
	}
	l, err := store.FindLink(ctx, s.st.Q(), rt.row.ID, c.subject)
	if errors.Is(err, store.ErrNotFound) || err == nil && l.UserID != e.app.Same {
		return ssoErr("different_account")
	}
	return err
}

// ProviderKind is the kind of the provider with the slug, and the address its answers come
// to, which is that of its organization where that has one of its own. ok false when there is none.
func (s *Service) ProviderKind(slug string) (kind, base string, ok bool) {
	rt := s.provs.get(slug)
	if rt == nil {
		return "", "", false
	}
	return rt.row.Kind, s.providerBase(rt.row), true
}

// MemberOf says whether the person is an active member of the organization.
func (s *Service) MemberOf(ctx context.Context, userID, tenant string) bool {
	_, access, err := s.cachedEntry(ctx, userID)
	return err == nil && access.Active(tenant)
}
