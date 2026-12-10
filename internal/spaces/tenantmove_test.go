package spaces

import (
	"context"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A moved space's webhook was made for its old organisation's address: the job
// makes it again for the new one, deleting the old one at the forge, and leaves a
// hook that is right alone.
func TestRefreshPushMakesTheHookAgainForTheNewOrganisationsAddress(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newPushWorld(t, st, "hook")
		w.made()
		w.confirm()
		old := w.push("")
		// Right already: nothing is made.
		w.m.RefreshPush(ctx, w.in.ID)
		w.m.WaitHooks()
		if n, c := w.forge.count(); n != 1 || c != 1 {
			t.Fatalf("%d hooks after %d tries, for a hook that was right", n, c)
		}
		// The space's organisation has a host of its own now.
		w.m.opt.PushURLFor = func(context.Context, string) string { return "https://acme.example.test" }
		w.m.RefreshPush(ctx, w.in.ID)
		now := w.push("")
		n, c := w.forge.count()
		if now == nil || now.HookID == old.HookID || now.HookURL != "https://acme.example.test"+HookPathPrefix+now.HookID || n != 1 || c != 2 || len(w.forge.deletes) != 1 || w.forge.deletes[0] != old.ForgeHook {
			t.Fatalf("%d hooks, %d tries, deleted %v, %+v", n, c, w.forge.deletes, now)
		}
	})
}
