package auth

import (
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/mail"
)

// Only the kinds whose message carries no token, code or one-time link are kept in
// the database. A kind that is not marked is memory-only, and a new kind has to
// be added here on purpose.
func TestOnlyLinkFreeKindsAreDurable(t *testing.T) {
	t.Parallel()
	want := []string{mail.KindJoinApproved, mail.KindJoinDenied, mail.KindEmergencySignin, mail.KindEmergencyUnready, mail.KindEmergencyAction,
		mail.KindAccountNotice, mail.KindStorageAlert, mail.KindStorageWaitsAlert, mail.KindQuotaNear, mail.KindQuotaOver, mail.KindEmailChanged, mail.KindEmailAdded, mail.KindEmailRemoved, mail.KindEmailPrimary, mail.KindTermsChanged,
		mail.KindAccountDeletionScheduled, mail.KindAccountDeletionCancelled, mail.KindAccountDeletionBlocked, mail.KindAccountDeleted}
	var got []string
	for _, k := range mail.Kinds {
		if mailKinds[k].durable {
			got = append(got, k)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("durable kinds %v, want %v", got, want)
	}
	// What each of them says has no token, code or links list, whatever it is given; a plain link is
	// only the one the join answer has (the callers give it the sign-in page).
	const secret, linkSecret = "SECRET-TOKEN-0123456789", "LINK-TOKEN-0123456789"
	for _, k := range got {
		for _, lang := range mail.Langs {
			m := mail.Render(k, lang, mail.Vars{Site: "notes.example.test", Org: "Acme", Username: "u", Name: "N", Email: "a@example.test", What: "x",
				Code: secret, Links: []mail.Link{{Username: "u", URL: "https://x.test/#" + secret}}, Link: "https://x.test/login#" + linkSecret})
			if strings.Contains(m.Text+m.HTML, secret) {
				t.Errorf("%s (%s) carries a code or a list of links", k, lang)
			}
			if k != mail.KindJoinApproved && strings.Contains(m.Text+m.HTML, linkSecret) {
				t.Errorf("%s (%s) carries a link", k, lang)
			}
		}
	}
	// And the ones that carry a token are not.
	for _, k := range []string{mail.KindVerify, mail.KindEmailClaim, mail.KindEmailClaimPrimary, mail.KindReset, mail.KindRegister, mail.KindRegisterDup, mail.KindInvite, mail.KindWelcome, mail.KindReverifyCode, mail.KindTest} {
		if mailKinds[k].durable {
			t.Errorf("%s is kept in the database", k)
		}
	}
}
