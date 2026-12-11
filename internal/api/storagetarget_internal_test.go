package api

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Two PUTs at once that both find no target in use make two: the unique index
// refuses the second, which is a conflict to retry, not a server error.
func TestARefusedSecondTargetInUseIsAConflict(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
		if err := st.CreateTenant(t.Context(), store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.PutGitHubApp(t.Context(), st.Q(), store.GitHubApp{ID: "github", App: `{"appId":"1","fingerprint":"f"}`, ClientID: "Iv1.x", BaseURL: "https://github.com"}, now); err != nil {
			t.Fatal(err)
		}
		put := func(id string) error {
			return store.PutStorageTarget(t.Context(), st.Q(), store.StorageTarget{ID: id, Owner: "T1", ProviderID: "github", InstallationID: 5, Namespace: "a", State: store.TargetOK, InUse: true, Created: now, Updated: now})
		}
		if err := put("A"); err != nil {
			t.Fatal(err)
		}
		err := put("B")
		if err == nil {
			t.Fatal("two targets in use")
		}
		w := httptest.NewRecorder()
		(&server{}).failTargetWrite(w, err)
		if w.Code != 409 || !strings.Contains(w.Body.String(), `"conflict"`) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	})
}

// A write that names a provider deleted meanwhile is a conflict to look at
// again, not a server error.
func TestAProviderThatIsGoneIsAConflict(t *testing.T) {
	t.Parallel()
	s := &server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for name, fail := range map[string]func(w http.ResponseWriter, err error){
		"target write": s.failTargetWrite,
		"fail":         s.fail,
	} {
		w := httptest.NewRecorder()
		fail(w, fmt.Errorf("storing: %w", store.ErrProviderGone))
		if w.Code != 409 || !strings.Contains(w.Body.String(), `"conflict"`) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
}
