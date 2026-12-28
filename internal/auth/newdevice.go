package auth

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// The mail about a sign-in on a device that the account has not used (Core's
// docs/design/milestones/native-sign-in.md, "The mail about a new device").
//
// An app names the device it was, and app_devices knows it. A browser is known by a mark: a
// cookie with, for each of the last accounts that were signed in in it, the session it had
// and when it was last seen, signed by the server. The mark decides about this mail and
// nothing else: it signs nobody in, and who has a stolen one is only not reported.
//
// A mark is good for as long as the record of why a session ended is kept, counted from when
// it was last written, and is not written again once its session has ended. So a browser that
// was signed out from elsewhere is found in session_ends or has a mark that is too old.
//
// Signing out writes the mark once more. A mark whose session is gone is good only when no session of the account was
// ended from elsewhere after it, or somebody could keep a copy from a sign-in that they ended themselves.

const (
	knownFor = SessionEndKeep
	// knownRenew is how old a mark may be before a visit writes it again.
	knownRenew = time.Hour
	// knownAccounts is how many accounts one browser has marks of.
	knownAccounts = 5
	knownPurpose  = "browsers that signed in"
	// newDeviceMailsPerDay is how many of these messages one account gets in 24 hours.
	newDeviceMailsPerDay = 10
)

type signInRequestKey struct{}

// WithSignInRequest says which request the sign-ins under ctx are made with.
func WithSignInRequest(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, signInRequestKey{}, r)
}

func (s *Service) knownCookieName() string { return s.cookieName("petalbook_known") }

// knownMark is what a browser has of one account.
type knownMark struct {
	session string
	at      time.Time
	raw     string
}

// markMAC binds a mark to its account, which the cookie does not name.
func (s *Service) markMAC(userID, session, at string) (string, error) {
	b, err := s.purposeMAC(knownPurpose, userID+"\x00"+session+"\x00"+at)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:16]), nil
}

// knownMarks takes the marks of a request apart: the one of the account (nil for none that is
// good), and the others as they are.
func (s *Service) knownMarks(cookies []*http.Cookie, userID string, now time.Time) (own *knownMark, others []string, err error) {
	for _, ck := range cookies {
		if len(ck.Value) > 1024 {
			continue
		}
		for _, raw := range strings.Split(ck.Value, "~") {
			p := strings.Split(raw, ".")
			if len(p) != 3 {
				continue
			}
			ms, err := strconv.ParseInt(p[1], 10, 64)
			if err != nil {
				continue
			}
			mac, err := s.markMAC(userID, p[0], p[1])
			if err != nil {
				return nil, nil, err
			}
			if !hmac.Equal([]byte(mac), []byte(p[2])) {
				others = append(others, raw)
				continue
			}
			if at := time.UnixMilli(ms); now.Sub(at) < knownFor && (own == nil || at.After(own.at)) {
				own = &knownMark{session: p[0], at: at, raw: raw}
			}
		}
	}
	return own, others, nil
}

// KnownCookie is the cookie that has the browser of r known to the account as one it used, nil
// when there is nothing to write: the session is none of a browser's or not usable yet, or the
// mark is a fresh one. always writes it although it is fresh.
func (s *Service) KnownCookie(ctx context.Context, r *http.Request, sessionID string, always bool) *http.Cookie {
	row, _, err := store.LookupSession(ctx, s.st.Q(), sessionID)
	if err != nil || row.Held || row.Client != "web" {
		return nil
	}
	return s.knownCookie(r, row.UserID, sessionID, always)
}

// KnownCookieOf is KnownCookie for the principal of a request, which asks the database nothing.
func (s *Service) KnownCookieOf(r *http.Request, p *Principal, always bool) *http.Cookie {
	if p == nil || p.SessionID == "" || p.Grant != nil || p.Held || p.SignIn || p.Device != "" {
		return nil
	}
	return s.knownCookie(r, p.User.ID, p.SessionID, always)
}

func (s *Service) knownCookie(r *http.Request, userID, sessionID string, always bool) *http.Cookie {
	now := s.now()
	own, others, err := s.knownMarks(r.CookiesNamed(s.knownCookieName()), userID, now)
	if err != nil {
		s.log.Warn("could not read the marks of a browser", "error", err)
		return nil
	}
	if !always && own != nil && own.session == sessionID && now.Sub(own.at) < knownRenew {
		return nil
	}
	at := strconv.FormatInt(now.UnixMilli(), 10)
	mac, err := s.markMAC(userID, sessionID, at)
	if err != nil {
		s.log.Warn("could not mark a browser", "error", err)
		return nil
	}
	marks := append([]string{sessionID + "." + at + "." + mac}, others...)
	ck := s.newCookie(s.knownCookieName(), strings.Join(marks[:min(len(marks), knownAccounts)], "~"), int(knownFor/time.Second))
	if s.secure {
		// The answer of a SAML provider is posted from its own site. The mark allows nothing, so any site may have it sent.
		ck.SameSite = http.SameSiteNoneMode
	}
	return ck
}

// browserKnown says whether the account was used in the browser that has the mark, and nobody
// has taken that back since: ended its session from elsewhere, or set a new password.
func (s *Service) browserKnown(ctx context.Context, userID string, m *knownMark) (bool, error) {
	if m == nil {
		return false, nil
	}
	_, ended, err := store.LookupSession(ctx, s.st.Q(), m.session)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	live := err == nil
	switch ended {
	case "", store.EndExpired:
	default:
		if by, err := store.SessionEndedByProvider(ctx, s.st.Q(), m.session); err != nil || !by {
			return false, err
		}
	}
	if !live {
		return s.nothingTakenBack(ctx, userID, m.at)
	}
	return s.passwordOlder(ctx, userID, m.at)
}

// nothingTakenBack says whether, since a device was last signed in, nobody signed one of the account's out from elsewhere
// or set a new password.
func (s *Service) nothingTakenBack(ctx context.Context, userID string, at time.Time) (bool, error) {
	if since, err := store.SignedOutElsewhere(ctx, s.st.Q(), userID, at); err != nil || since {
		return false, err
	}
	return s.passwordOlder(ctx, userID, at)
}

// passwordOlder says whether the account's password, if it has one, was set by then.
func (s *Service) passwordOlder(ctx context.Context, userID string, at time.Time) (bool, error) {
	set, _, err := store.PasswordInfo(ctx, s.st.Q(), userID)
	if errors.Is(err, store.ErrNotFound) {
		return true, nil
	}
	return err == nil && !set.After(at), err
}

// firstSignIn says whether nobody has used the account yet.
func (s *Service) firstSignIn(ctx context.Context, userID string) bool {
	at, err := store.UserLastActive(ctx, s.st.Q(), userID)
	return err == nil && at.IsZero()
}

type noteLaterKey struct{}

// noteLater keeps what noteBrowser has to do under the context until the function is called: for a sign-in that can still
// fail once its session is made.
func noteLater(ctx context.Context) (context.Context, func()) {
	var kept func()
	return context.WithValue(ctx, noteLaterKey{}, &kept), func() {
		if kept != nil {
			kept()
		}
	}
}

// noteBrowser mails the person about a sign-in that has become usable, when the browser is one
// they have not used. first: it is the first of the account.
func (s *Service) noteBrowser(ctx context.Context, userID string, first bool) {
	if first || !s.MailEnabled() {
		return
	}
	if kept, _ := ctx.Value(noteLaterKey{}).(*func()); kept != nil {
		*kept = func() { s.noteBrowser(context.WithValue(ctx, noteLaterKey{}, nil), userID, first) }
		return
	}
	now := s.now()
	v := mail.Device{At: now}
	info := ClientInfoFrom(ctx)
	var mark *knownMark
	if r, _ := ctx.Value(signInRequestKey{}).(*http.Request); r != nil {
		var err error
		if mark, _, err = s.knownMarks(r.CookiesNamed(s.knownCookieName()), userID, now); err != nil {
			s.log.Warn("could not read the marks of a browser", "error", err)
		}
		// The answer of a provider is opened by the browser itself, without the header of the page.
		said := clientinfo.OfBrowser(r.UserAgent())
		if info.OS == "" {
			info.OS = said.OS
		}
		if !info.App() {
			info.Browser = said.Browser
		}
		v.IP = s.ClientAddr(r)
	}
	v.App, v.OS, v.Browser = "web", info.OS, info.Browser
	if info.App() {
		v.App = info.Platform // an app that signs in as a browser does
	}
	lang := requestLanguage(ctx)
	s.afterAnswer(ctx, "the mail about a new device", func(ctx context.Context) error {
		known, err := s.browserKnown(ctx, userID, mark)
		if err != nil || known {
			return err
		}
		return s.mailNewDevice(ctx, userID, lang, v)
	})
}

// NoteApp is noteBrowser for the sign-in that an app has finished: d as it was stored, p the
// session it was made in.
func (s *Service) NoteApp(ctx context.Context, p *Principal, d store.AppDevice, ip string) {
	if p.Proofs[store.DefaultTenantID].First || !s.MailEnabled() {
		return
	}
	v := mail.Device{At: s.now(), App: d.Platform, OS: d.OS, Name: d.Name, IP: ip}
	lang := requestLanguage(ctx)
	s.afterAnswer(ctx, "the mail about a new device", func(ctx context.Context) error {
		if !d.LeftAt.IsZero() {
			if known, err := s.nothingTakenBack(ctx, d.UserID, d.LeftAt); err != nil || known {
				return err
			}
		}
		return s.mailNewDevice(ctx, d.UserID, lang, v)
	})
}

func (s *Service) mailNewDevice(ctx context.Context, userID, lang string, v mail.Device) error {
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !u.EmailVerified || !s.mailable(ctx, u.Email) {
		return nil
	}
	if _, ok := s.newDevices.TakeAll(ratelimit.Cost{Key: u.ID, Limit: newDeviceMailsPerDay}); !ok {
		return nil
	}
	lang = s.mailLang(ctx, store.DefaultTenantID, u, lang)
	if f := s.placeOf.Load(); f != nil && v.IP != "" {
		v.Place = (*f)(ctx, v.IP, lang)
	}
	return s.sendMail(store.DefaultTenantID, mail.KindNewDevice, lang, u.Email, mail.Vars{Name: u.Name, Username: u.Username, Device: &v})
}

// UsePlaces installs what says where an address is, from what the server has on its own disk.
func (s *Service) UsePlaces(f func(ctx context.Context, ip, lang string) mail.Place) {
	s.placeOf.Store(&f)
}
