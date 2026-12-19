package auth

import (
	"context"
	"strings"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// A restricted session is what an account a site administrator disabled gets
// when the site allows it (the setting accounts.disabledData, on by default)
// and the person proves who they are with the proof a sign-in always needs:
// a password and the steps the account has, a passkey, or a single sign-on.
// It reaches only what the API's allow-list names (internal/api/restricted.go:
// the session itself, the account data, signing out), lasts RestrictedLifetime
// and is never extended, proves the person to no organisation, and runs none of
// the steps a sign-in sets going (joining by domain, the welcome pages).
//
// It is stored as an ordinary session whose method has the prefix below, so
// that nothing has to be added to the sessions table.

// RestrictedLifetime is how long a restricted session lasts, idle or not.
const RestrictedLifetime = time.Hour

const restrictedPrefix = "restricted:"

func restrictedMethod(method string) bool { return strings.HasPrefix(method, restrictedPrefix) }

type restrictedKey struct{}

// withRestricted makes the sessions that start under ctx restricted ones.
func withRestricted(ctx context.Context) context.Context {
	return context.WithValue(ctx, restrictedKey{}, true)
}

func restrictedIn(ctx context.Context) bool {
	v, _ := ctx.Value(restrictedKey{}).(bool)
	return v
}

// restrictedProof is the proof of a restricted session: a password or a
// passkey, never a single sign-on, which an organisation could take as its own.
func restrictedProof(p store.Proof) store.Proof {
	if p.Method == store.ProofSSO || p.Method == store.ProofSocial {
		p.Method, p.Provider, p.ProviderID = store.ProofPassword, "", ""
	}
	return p
}

// disabledDataOn says whether a disabled account may sign in to its account
// data (accounts.disabledData, the site's, from the settings cache; on is the
// default, and what there is while no settings are loaded).
func (s *Service) disabledDataOn(ctx context.Context) bool {
	st := s.settings.Load()
	if st == nil {
		return true
	}
	e, err := st.Get(ctx, "", settings.AccountsDisabledData)
	if err != nil {
		return true
	}
	on, ok := e.Value.(bool)
	return !ok || on
}

// restrictedSignIn says whether a sign-in of u is a restricted one: the
// account is disabled and the site allows it.
func (s *Service) restrictedSignIn(ctx context.Context, u *store.User) bool {
	return u.Disabled && s.disabledDataOn(ctx)
}

// restrictedHeld says whether a sign-in of a disabled account would have to
// start held (a passkey to register, a new password to choose): a restricted
// session changes nothing, so there is none, and the sign-in is refused as a
// disabled account's is when the site does not allow it.
func (s *Service) restrictedHeld(ctx context.Context, st *secState, u *store.User) (bool, error) {
	if s.passkeyRequiredOf(ctx, st, *u) {
		n, err := store.CountPasskeysForRP(ctx, s.st.Q(), u.ID, s.pk.rpID)
		if err != nil || n == 0 {
			return true, err
		}
	}
	return store.PasswordMustChange(ctx, s.st.Q(), u.ID)
}

// signInDetail is the detail of the audit row of a sign-in: its method, and for
// a restricted one that it was the sign-in of a disabled account.
func signInDetail(method string, restricted bool) map[string]any {
	d := map[string]any{"method": method}
	if restricted {
		d["restricted"], d["disabled"] = true, true
	}
	return d
}

func ssoSignInDetail(kind, slug string, created, restricted bool) map[string]any {
	d := signInDetail(kind, restricted)
	d["provider"], d["created"] = slug, created
	return d
}
