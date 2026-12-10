package github

// Push notifications (5.6): the App's `push` events, the webhook a person's own
// token puts on a repository, and the daily look at which events GitHub sends
// the App.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
)

// PushEvent is a `push` event of the App as a delivery tells it: which
// repository, which ref, and the commit the ref points to now.
type PushEvent struct {
	RepoID int64
	Ref    string
	After  string
}

// PushOn says the App's pushes reach this server: an App with a webhook secret
// that GitHub says it subscribes to `push` for. Without it the spaces that
// follow through the App poll (reason app_push_off).
func (s *Service) PushOn(ctx context.Context) bool {
	st, err := s.state(ctx)
	if err != nil || st == nil || st.hook == "" {
		return false
	}
	return slices.Contains(st.rec.Events, "push")
}

type pushBody struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Repository struct {
		ID int64 `json:"id"`
	} `json:"repository"`
}

// ParsePush reads the part of a push delivery the server uses: nothing else of
// it is looked at. ok is false for a body that is not a push naming a ref.
func ParsePush(body []byte) (ref, after string, repoID int64, ok bool) {
	var b pushBody
	if json.Unmarshal(body, &b) != nil || b.Ref == "" {
		return "", "", 0, false
	}
	return b.Ref, b.After, b.Repository.ID, true
}

// --- the App's daily look at its events ------------------------------------------

// RunEvents reads the App's events from GitHub once a day (the first time a
// little after the start) until ctx ends; the saving of the App reads them too.
// It asks GitHub for the App only (GET /app), never for its installations.
func (s *Service) RunEvents(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 24 * time.Hour
	}
	t := time.NewTimer(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.RefreshEvents(ctx); err != nil {
			s.log.Info("could not read the GitHub App's events", "reason", reason(err))
		}
		t.Reset(every)
	}
}

// RefreshEvents reads the App's events from GitHub and stores them when they
// changed. No App: nothing to do.
func (s *Service) RefreshEvents(ctx context.Context) error {
	st, err := s.state(ctx)
	if err != nil || st == nil {
		return err
	}
	info, err := st.app.AppInfo(ctx)
	if err != nil {
		return s.listError(err)
	}
	if slices.Equal(info.Events, st.rec.Events) {
		return nil
	}
	raw, ok, err := store.GetGitHubApp(ctx, s.opt.Store.Q())
	if err != nil || !ok {
		return err
	}
	var rec appRecord
	if json.Unmarshal([]byte(raw), &rec) != nil || rec.AppID != st.rec.AppID || rec.Fingerprint != st.rec.Fingerprint {
		return nil // saved again or removed meanwhile
	}
	rec.Events = info.Events
	b, _ := json.Marshal(rec)
	if _, err := store.CompareAndSetGitHubApp(ctx, s.opt.Store.Q(), raw, string(b), s.opt.Now()); err != nil {
		return err
	}
	s.forget()
	s.rowChanged(ctx)
	s.changed("")
	return nil
}

// --- a person's own token: a webhook on the repository ----------------------------

var _ connections.Hooker = (*Service)(nil)

// HookKind is the signature a GitHub hook's deliveries carry.
func (s *Service) HookKind() string { return "github" }

func ownerNameOf(remoteURL string) (owner, name string, ok bool) {
	u := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(remoteURL, "https://"), "http://"), ".git")
	parts := strings.Split(u, "/")
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// hookAllowed: only a person's own token makes a hook. A space that syncs
// through the App is told by the App's webhook.
func hookAllowed(r *store.Remote) bool { return r.Via == ViaUser && r.CredUserID != "" }

// CreateHook puts a push webhook on the repository with the token of the user
// the remote names. A refusal for lack of right is ErrNoHookPermission.
func (s *Service) CreateHook(ctx context.Context, r *store.Remote, h connections.HookRequest) (string, error) {
	owner, name, ok := ownerNameOf(r.URL)
	if !ok || !hookAllowed(r) {
		return "", connections.ErrNoHookPermission
	}
	tok, err := s.GitToken(ctx, r, false)
	if err != nil {
		return "", err
	}
	id, err := s.c.CreateRepoHook(ctx, tok, owner, name, h.URL, h.Secret)
	if err != nil {
		if githubapp.IsStatus(err, http.StatusNotFound, http.StatusForbidden, http.StatusUnauthorized, http.StatusUnprocessableEntity) && !limited(err) {
			return "", connections.ErrNoHookPermission
		}
		return "", err
	}
	return itoa(id), nil
}

// DeleteHook deletes the hook, best effort.
func (s *Service) DeleteHook(ctx context.Context, r *store.Remote, id string) error {
	owner, name, ok := ownerNameOf(r.URL)
	n := atoi(id)
	if !ok || !hookAllowed(r) || n <= 0 {
		return errors.New("github: no hook to delete")
	}
	tok, err := s.GitToken(ctx, r, false)
	if err != nil {
		return err
	}
	return s.c.DeleteRepoHook(ctx, tok, owner, name, n)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func atoi(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
