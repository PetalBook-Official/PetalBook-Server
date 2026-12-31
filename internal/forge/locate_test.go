package forge_test

import (
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/forge"
)

func TestARepositoryIsFoundByItsID(t *testing.T) {
	each(t, func(t *testing.T, h *harness) {
		p := h.add("main").(*forge.Provider)
		h.user("U1", "tang")
		h.f.AddUser("tang-h")
		h.connect(p, "U1", "tang-h")
		h.space("S1", "main", "U1", map[string]string{"U1": "owner"})
		repo := h.f.AddRepo("tang-h", "notes", true)
		r := h.followRepo("S1", "U1", repo)
		h.f.RenameRepo("tang-h/notes", "tang-h/diary")
		got, err := p.LocateRepo(ctx, r)
		if err != nil || got.FullName != "tang-h/diary" || got.ID != repo.ID || !got.Private {
			t.Fatalf("%+v %v", got, err)
		}
		var _ connections.RepoLocator = p
		// One the person cannot see any more is not found.
		h.f.AddUser("other-h")
		h.f.RenameRepo("tang-h/diary", "other-h/diary")
		if got, err := p.LocateRepo(ctx, r); err == nil {
			t.Fatalf("%+v", got)
		}
	})
}
