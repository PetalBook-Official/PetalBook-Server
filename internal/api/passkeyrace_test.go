package api_test

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"

	"petalbook.app/server/internal/store"
)

// Two passkeys registered at the same time on an account with none are judged
// one after the other: the count and the insert of a registration are one
// decision under the account's row lock, so the second sees the first and is
// marked unpresented (added beside another by a session that presented none),
// not taken for the account's first. The first is held open here, as a
// registration in its transaction.
func TestTwoPasskeysRegisteredAtOnceAreJudgedOneAfterTheOther(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.Postgres {
			t.Skip("SQLite has one writer: its transactions take turns anyway")
		}
		f := newProofFx(t, a, idp)
		ctx := context.Background()
		c := f.signIn(t, "duo")
		second := newVKey(f.duoID)
		// The ceremony is begun before the first holds the account; its answer comes while it does.
		b := c.do("POST", "/api/account/passkeys/begin", map[string]any{"name": "second"}).want(t, 200, "")
		opts, err := virtualwebauthn.ParseAttestationOptions(optionsJSON(t, b))
		if err != nil {
			t.Fatal(err)
		}
		answer := virtualwebauthn.CreateAttestationResponse(second.rp, second.auth, second.cred, *opts)
		second.auth.AddCredential(second.cred)
		done := make(chan result, 1)
		err = a.st.Tx(ctx, func(q store.Q) error {
			if _, err := q.Exec(ctx, `SELECT 1 FROM users WHERE id = ? FOR NO KEY UPDATE`, f.duoID); err != nil {
				return err
			}
			if err := store.InsertPasskey(ctx, q, store.PasskeyRow{ID: "PKRACE0001", UserID: f.duoID, CredentialID: "cred-race-1", Credential: "{}",
				Name: "first", RPID: "localhost", Created: a.clock.Now()}); err != nil {
				return err
			}
			go func() {
				done <- c.do("POST", "/api/account/passkeys/finish?ceremony="+url.QueryEscape(b.body["ceremony"].(string)), answer)
			}()
			select {
			case r := <-done:
				done <- r
				t.Errorf("the second registration did not wait for the first: %d %s", r.code, r.raw)
			case <-time.After(300 * time.Millisecond):
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		(<-done).want(t, 201, "")
		var unpresented int
		if err := a.st.Q().QueryRow(ctx, `SELECT unpresented FROM passkeys WHERE user_id = ? AND name = ?`, f.duoID, "second").Scan(&unpresented); err != nil || unpresented != 1 {
			t.Fatalf("the second passkey's mark: %d (%v)", unpresented, err)
		}
	})
}
