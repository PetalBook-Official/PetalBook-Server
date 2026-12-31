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
		mail.KindAccountDeletionScheduled, mail.KindAccountDeletionCanceled, mail.KindAccountDeletionBlocked, mail.KindAccountDeleted}
	// The reminder of a to-do carries the plain address of a page or of the to-do list: no token, a link only of
	// the kind keepableLink admits (TestOnlyPlainLinksAreKept).
	want = append(want, mail.KindTodoReminder)
	// The mail of reports carries no token or code: the address of the list of reports, and what was decided.
	want = append(want, mail.KindReportReceived, mail.KindModerationNotice)
	// The address of the spaces or a shared page, with a mark and no secret, and the link that stops such mail (TestOnlyPlainLinksAreKept).
	want = append(want, mail.KindSpaceInvite, mail.KindPageInvite)
	// A last day for repositories: the plain address of a list.
	want = append(want, mail.KindStorageDue)
	// When and where a sign-in was, and no link.
	want = append(want, mail.KindNewDevice)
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
			if k != mail.KindJoinApproved && k != mail.KindTodoReminder && k != mail.KindSpaceInvite && k != mail.KindPageInvite && k != mail.KindStorageDue && strings.Contains(m.Text+m.HTML, linkSecret) {
				t.Errorf("%s (%s) carries a link", k, lang)
			}
		}
	}
	// And the ones that carry a token are not.
	for _, k := range []string{mail.KindVerify, mail.KindEmailClaim, mail.KindEmailClaimPrimary, mail.KindReset, mail.KindRegister, mail.KindRegisterDup, mail.KindInvite, mail.KindWelcome, mail.KindReverifyCode, mail.KindInviteCode, mail.KindTest} {
		if mailKinds[k].durable {
			t.Errorf("%s is kept in the database", k)
		}
	}
}

// A message that is kept in the database may carry the sign-in page and the plain address of a page or of the to-do
// list, and nothing else: no query, no fragment (where a token would be), no other path.
func TestOnlyPlainLinksAreKept(t *testing.T) {
	t.Parallel()
	s := &Service{cfg: Config{PublicURL: "https://pb.example.test"}}
	for link, want := range map[string]bool{
		"https://pb.example.test/login":                     true,
		"https://pb.example.test/todos":                     true,
		"https://pb.example.test/s/6FAVM4ZE32/p/01FXPLAN04": true,
		"https://pb.example.test/todos#tok":                 false,
		"https://pb.example.test/todos?x=1":                 false,
		"https://pb.example.test/s/S1/p/P1?invited=1":       false,
		"https://pb.example.test/mail/stop#tok":             false,
		"https://pb.example.test/s/S1/p/P1?invited=1&t=x":   false,
		"https://pb.example.test/todos?invited=1":           false,
		"https://pb.example.test/s/S1/p/P1#tok":             false,
		"https://pb.example.test/s/S1/p/P1/extra":           false,
		"https://pb.example.test/verify-email":              false,
		"https://other.example.test/todos":                  false,
	} {
		if got := s.keepable(mail.KindTodoReminder, mail.Message{Text: "Open: " + link + "\n", HTML: `<a href="` + link + `">x</a>`}); got != want {
			t.Errorf("%s: kept %v, want %v", link, got, want)
		}
	}
	// An invitation has links of its own, and only those.
	for link, want := range map[string]bool{
		"https://pb.example.test/spaces?invited=1":        true,
		"https://pb.example.test/s/S1/p/P1?invited=1":     true,
		"https://pb.example.test/mail/stop#tok":           true,
		"https://pb.example.test/mail/stop?t=x#tok":       false,
		"https://pb.example.test/spaces?invited=1&t=x":    false,
		"https://pb.example.test/spaces?invited=1#tok":    false,
		"https://pb.example.test/s/S1/p/P1?invited=1&t=x": false,
		"https://pb.example.test/todos?invited=1":         false,
		"https://pb.example.test/invite#tok":              false,
		"https://pb.example.test/login":                   false,
		"https://other.example.test/mail/stop#tok":        false,
	} {
		for _, kind := range []string{mail.KindSpaceInvite, mail.KindPageInvite} {
			if got := s.keepable(kind, mail.Message{Text: "Open: " + link + "\n", HTML: `<a href="` + link + `">x</a>`}); got != want {
				t.Errorf("%s %s: kept %v, want %v", kind, link, got, want)
			}
		}
	}
}

// What a person waits for has a lane of the queue to itself: a new kind of security mail is never ordinary, and what
// goes in the first lane is listed here on purpose.
func TestTheUrgencyOfEachKind(t *testing.T) {
	t.Parallel()
	want := map[string]mail.Urgency{mail.KindInvite: mail.UrgencySoon, mail.KindSpaceInvite: mail.UrgencySoon, mail.KindPageInvite: mail.UrgencySoon}
	for _, k := range []string{mail.KindSignInCode, mail.KindSignUpCode, mail.KindInviteCode, mail.KindReverifyCode, mail.KindVerify, mail.KindEmailClaim, mail.KindEmailClaimPrimary, mail.KindEmailHeld,
		mail.KindReset, mail.KindResetSSO, mail.KindRegister, mail.KindRegisterDup, mail.KindRegisterOrg, mail.KindRegisterOrgRefused, mail.KindRegisterJoin,
		mail.KindRegisterJoinRequest, mail.KindAccountNotice, mail.KindEmailChanged, mail.KindEmailAdded, mail.KindEmailRemoved, mail.KindEmailPrimary,
		mail.KindEmergencySignin, mail.KindEmergencyUnready, mail.KindEmergencyAction,
		mail.KindAccountDeletionScheduled, mail.KindAccountDeletionCanceled, mail.KindAccountDeletionBlocked, mail.KindAccountDeleted} {
		want[k] = mail.UrgencyNow
	}
	for _, k := range append(slices.Clone(mail.Kinds), "a-kind-nobody-classified") {
		w, ok := want[k]
		if !ok && securityMail(k) {
			w = mail.UrgencySoon
		}
		if got := urgencyOf(k); got != w {
			t.Errorf("%s: urgency %d, want %d", k, got, w)
		}
	}
}

// The email of a last day for repositories is kept with the plain address of a
// list, of the person's spaces or of the organization's, and with no other.
func TestAKeptLastDayCarriesOnlyTheAddressOfAList(t *testing.T) {
	t.Parallel()
	s := &Service{cfg: Config{PublicURL: "https://pb.example.test"}}
	for link, want := range map[string]bool{
		"https://pb.example.test/spaces":            true,
		"https://pb.example.test/admin/storage":     true,
		"https://pb.example.test/spaces?invited=1":  false,
		"https://pb.example.test/admin/storage#abc": false,
		"https://pb.example.test/reset":             false,
		"https://other.example.test/spaces":         false,
	} {
		if got := s.keepable(mail.KindStorageDue, mail.Message{Text: "See " + link + " now."}); got != want {
			t.Errorf("%s: kept %v, want %v", link, got, want)
		}
	}
}
