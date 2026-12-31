package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// Apple asks that the tokens it gave are revoked when an account is deleted. So the refresh
// token of a sign-in is kept, sealed, on the link (linked_accounts.refresh_enc), and a job
// gives it back once the link is gone. Nothing else is done with it.

// appleGrant is the refresh token of a sign-in, and the client it was given to: the Services ID
// on the web, the bundle id for the system's sheet. Only that client can revoke it.
type appleGrant struct{ client, refresh string }

// appleTokenMax bounds a token that is kept, appleClientsMax how many of them a link holds: the
// two clients', and one from before an administrator changed the Services ID.
const appleTokenMax, appleClientsMax = 4 << 10, 3

func appleTokens(providerID string) string { return "apple-refresh:" + providerID }

// withAppleGrant is what a link holds (sealed, "" for nothing) with the sign-in's token in it,
// in the place of the one that the same client had. That one is not revoked: it could end the
// person's consent. A failure keeps what there was, and never fails the sign-in.
func (s *Service) withAppleGrant(rt *providerRT, held string, g appleGrant) string {
	if g.refresh == "" || len(g.refresh) > appleTokenMax || rt.row.Template != TemplateApple {
		return held
	}
	all, err := s.openAppleTokens(rt.row.ID, held)
	if err != nil {
		s.log.Warn("the tokens kept for Sign in with Apple cannot be read; they are replaced", "provider", rt.row.Slug)
	}
	next := map[string]string{g.client: g.refresh}
	for client, token := range all {
		if client != g.client && len(next) < appleClientsMax {
			next[client] = token
		}
	}
	b, err := json.Marshal(next)
	if err == nil {
		var sealed string
		if sealed, err = s.seal(appleTokens(rt.row.ID), string(b)); err == nil {
			return sealed
		}
	}
	s.log.Warn("the token of a sign-in with Apple could not be kept", "provider", rt.row.Slug)
	return held
}

// openAppleTokens are the refresh tokens in what a link holds, by client.
func (s *Service) openAppleTokens(providerID, sealed string) (map[string]string, error) {
	if sealed == "" {
		return nil, nil
	}
	plain, err := s.open(appleTokens(providerID), sealed)
	if err != nil {
		return nil, err
	}
	var out map[string]string
	return out, json.Unmarshal([]byte(plain), &out)
}

// UseJobs gives the service the runner of the server's jobs, and it the kind that is its own.
func (s *Service) UseJobs(r *jobs.Runner) {
	r.Register(store.JobAppleRevoke, appleRevokeJob{s})
	s.jobs.Store(r)
}

// wakeJobs makes the runner look at what a transaction has put in the queue.
func (s *Service) wakeJobs() {
	if r := s.jobs.Load(); r != nil {
		r.Wake()
	}
}

// appleRevokeJob runs the jobs of store.JobAppleRevoke.
type appleRevokeJob struct{ s *Service }

// Two at a time, apart from the settings' limits: they wait for Apple, not for this server.
var appleRevokeClass = jobs.Class{Name: store.JobAppleRevoke, Own: 2}

// appleRevokeFor is how long Apple is asked again.
const appleRevokeFor = 7 * 24 * time.Hour

func appleRevokeWait(attempt int) time.Duration {
	waits := []time.Duration{time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour}
	if attempt > len(waits) {
		return 24 * time.Hour
	}
	return waits[max(attempt, 1)-1]
}

func (appleRevokeJob) Class() jobs.Class { return appleRevokeClass }

func (appleRevokeJob) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Resume }

// Ended removes the row, and the tokens with it.
func (k appleRevokeJob) Ended(ctx context.Context, j *store.Job) {
	if err := store.DeleteJob(ctx, k.s.st.Q(), j.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		k.s.log.Warn("a job that revoked Apple's tokens could not be removed", "job", j.ID, "error", err)
	}
}

func (k appleRevokeJob) Run(ctx context.Context, j *store.Job, p *jobs.Progress) error {
	var a store.AppleRevocation
	if err := json.Unmarshal(j.Params, &a); err != nil {
		return err
	}
	err := k.s.revokeAppleTokens(ctx, a)
	var over *appleGiveUp
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &over) || p.Now().Sub(j.Created) >= appleRevokeFor:
		k.s.log.Warn("tokens of Sign in with Apple were not revoked; the person can remove the app in the settings of their Apple Account", "provider", a.Provider, "reason", err.Error())
		return nil
	}
	return jobs.Later{At: p.Now().Add(appleRevokeWait(j.Attempt)), Err: err}
}

// appleGiveUp is a revocation that asking again cannot help.
type appleGiveUp struct{ why string }

func (e *appleGiveUp) Error() string { return e.why }

func (s *Service) revokeAppleTokens(ctx context.Context, a store.AppleRevocation) error {
	// Linked again meanwhile: the person's consent is the new link's too.
	if _, err := store.FindLink(ctx, s.st.Q(), a.Provider, a.Subject); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	rt := s.provs.getID(a.Provider)
	switch {
	case rt == nil:
		return &appleGiveUp{"the provider is gone"}
	case rt.secretErr != nil:
		return errors.New("the provider's key cannot be read")
	case rt.apple == nil:
		return &appleGiveUp{"the provider has no key"}
	}
	all, err := s.openAppleTokens(a.Provider, a.Tokens)
	if err != nil {
		return &appleGiveUp{"the tokens cannot be read"}
	}
	var failed error
	for client, token := range all {
		if err := s.revokeAppleToken(ctx, rt, client, token); err != nil {
			failed = err // the others are not kept waiting for it
		}
	}
	return failed
}

func (s *Service) revokeAppleToken(ctx context.Context, rt *providerRT, client, token string) error {
	by := rt.apple
	switch {
	case client == rt.apple.clientID:
	case rt.appleApp != nil && client == rt.appleApp.clientID:
		by = rt.appleApp
	default: // a client the server no longer uses: the key signs for all of the team's
		by = &appleSecret{key: rt.apple.key, teamID: rt.apple.teamID, keyID: rt.apple.keyID, clientID: client}
	}
	status, body, err := s.applePost(ctx, rt, by, rt.cfg.Issuer+"/auth/revoke", url.Values{"token": {token}, "token_type_hint": {"refresh_token"}})
	if err != nil {
		return err
	}
	code := appleError(body)
	if status == http.StatusOK || status == http.StatusBadRequest && code == "invalid_grant" { // it is dead already
		return nil
	}
	return fmt.Errorf("Apple answered %d %s", status, code)
}
