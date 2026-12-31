package api_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/push"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// What waits to be sent: it leaves only when its person may still be told, whatever happened meanwhile, and nothing is
// lost or held up by what goes wrong for somebody else.

// hold keeps the workers of Mozilla's service busy with notices of the person; the func it returns lets them go.
func (w *pushWorld) hold(t *testing.T, username string) func() {
	t.Helper()
	const workers = 8
	free := make(chan struct{})
	var n atomic.Int32
	w.fake.answer(func(u string) (int, string, http.Header) {
		if strings.Contains(u, "/hold-") {
			n.Add(1)
			<-free
		}
		return 0, "", nil
	})
	for i := range workers {
		c := w.newClient("")
		c.do("POST", "/api/login", good(username)).want(t, 200, "")
		subscribe(t, c, fmt.Sprintf("hold-%d", i))
	}
	w.notify(t, mustUserID(t, w.acc, username), store.NotifyPasswordSet, "x", map[string]any{})
	w.pass(t)
	for end := time.Now().Add(20 * time.Second); n.Load() < workers; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d of the workers are busy", n.Load())
		}
	}
	return sync.OnceFunc(func() { close(free) })
}

// pass does what is due after the wait of a new notice, without waiting for the services.
func (w *pushWorld) pass(t *testing.T) {
	t.Helper()
	w.clock.Advance(11 * time.Second)
	if err := w.svc.Pass(ctxBG); err != nil {
		t.Fatal(err)
	}
}

// at are the messages to the browser subscribed under the name.
func at(l []pushed, name string) (out []pushed) {
	for _, m := range l {
		if m.url == browserEndpoint+name {
			out = append(out, m)
		}
	}
	return out
}

func (w *pushWorld) member(t *testing.T, tenant, user string) {
	t.Helper()
	if _, err := store.AddMembership(ctxBG, w.st.Q(), store.NewMembership{Tenant: tenant, User: user, Role: "member", Via: store.ViaAdmin, Now: w.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	w.auth.Forget(user)
}

// proof changes what the person's one session proved.
func (w *pushWorld) proof(t *testing.T, user string, change func(map[string]store.Proof)) {
	t.Helper()
	var id string
	if err := w.st.Q().QueryRow(ctxBG, `SELECT id FROM sessions WHERE user_id = ?`, user).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ChangeSessionProofs(ctxBG, w.st.Q(), id, change); err != nil {
		t.Fatal(err)
	}
	w.auth.Forget(user)
}

// closeGate has the person's session prove nothing to the organization any more.
func (w *pushWorld) closeGate(t *testing.T, user, tenant string) {
	t.Helper()
	at := w.clock.Now().UnixMilli()
	w.proof(t, user, func(p map[string]store.Proof) {
		p[tenant] = store.Proof{Method: store.ProofExpired, At: at, Seen: at, After: at}
	})
}

func (w *pushWorld) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := w.st.Q().Exec(ctxBG, sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestWhatWaitsIsDecidedAgainWhenItLeaves(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		root.putSetting("features.tenancy", true).want(t, 200, "")
		tm := newTeam(t, w.acc)
		acme, _ := auditTenant(t, w.acc, root, "acme")
		k := subscribe(t, tm.editor, "edith")
		invite := func() {
			w.notify(t, tm.editorID, store.NotifyInvite, tm.sid, map[string]any{"by": "olive", "byId": tm.ownerID, "space": "Team", "role": "editor"})
		}
		choose := func(v obj) { tm.editor.do("PATCH", "/api/account/notifications", v).want(t, 200, "") }
		for _, c := range []struct {
			name      string
			tell      func()
			meanwhile func()
			after     time.Duration
			undo      func()
			// what is said then: nothing, the sentence alone, or all
			want string
		}{
			{"nothing changed", invite, func() {}, time.Hour, func() {}, "all"},
			{"the group is off", invite, func() { choose(obj{"groups": obj{"shares": false}}) }, time.Minute, func() { choose(obj{"groups": obj{"shares": true}}) }, "nothing"},
			{"the details are off", invite, func() { choose(obj{"details": false}) }, time.Minute, func() { choose(obj{"details": true}) }, "sentence"},
			{"it is a day old", invite, func() {}, 25 * time.Hour, func() {}, "nothing"},
			{"the reminder is an hour late", func() {
				id := tm.editor.do("POST", "/api/todos", obj{"title": "Water", "remindAt": todoAt(w.acc, time.Minute), "tz": "UTC"}).want(t, 201, "").body["id"].(string)
				w.notify(t, tm.editorID, store.NotifyTodo, "", map[string]any{"todo": id, "title": "Water", "at": w.clock.Now().Format(time.RFC3339)})
			}, func() {}, 2 * time.Hour, func() {}, "nothing"},
			{"it was read", invite, func() { tm.editor.do("POST", "/api/notifications/read-all", obj{}).want(t, 200, "") }, time.Minute, func() {}, "nothing"},
			{"its sender is blocked", invite, func() {
				w.exec(t, `INSERT INTO person_blocks(user_id, blocked, created) VALUES (?, ?, 1)`, tm.editorID, tm.ownerID)
			}, time.Minute, func() { w.exec(t, `DELETE FROM person_blocks`) }, "nothing"},
			{"the organization asks for more", func() {
				if err := store.NotifyUserIn(ctxBG, w.st.Q(), acme, tm.editorID, store.NotifyAccountChanged, "x", map[string]any{"by": "adm-acme"}, w.clock.Now()); err != nil {
					t.Fatal(err)
				}
			}, func() { w.closeGate(t, tm.editorID, acme) }, time.Minute, func() {}, "sentence"},
			// Last: it ends the session.
			{"the session ended", invite, func() { tm.editor.do("POST", "/api/logout", nil).want(t, 204, "") }, time.Minute, func() {}, "nothing"},
		} {
			if c.name == "the organization asks for more" {
				w.member(t, acme, tm.editorID)
			}
			free := w.hold(t, "olive")
			w.fake.take()
			c.tell()
			w.pass(t)
			c.meanwhile()
			w.clock.Advance(c.after)
			free()
			w.svc.Wait()
			got := at(w.fake.take(), "edith")
			said := "nothing"
			if len(got) > 0 {
				said = "sentence"
				if d := k.open(t, got[0].body); d["title"] != nil {
					said = "all"
				}
			}
			if said != c.want || len(got) > 1 {
				t.Errorf("%s while it waited: %d sent, saying %s, want %s", c.name, len(got), said, c.want)
			}
			c.undo()
			w.exec(t, `DELETE FROM push_targets WHERE user_id = ?`, tm.ownerID)
			w.exec(t, `UPDATE notifications SET push_at = NULL`)
			w.exec(t, `DELETE FROM sessions WHERE user_id = ?`, tm.ownerID)
		}
	})
}

func TestAnAnnouncementThatWaitsIsDecidedAgainWhenItLeaves(t *testing.T) {
	t.Parallel()
	for name, meanwhile := range map[string]func(t *testing.T, w *pushWorld, tm team, acme string){
		"nothing changed": nil,
		"the account is disabled": func(t *testing.T, w *pushWorld, tm team, _ string) {
			w.exec(t, `UPDATE users SET disabled = 1 WHERE id = ?`, tm.editorID)
			w.auth.Forget(tm.editorID)
		},
		"the group is off": func(t *testing.T, w *pushWorld, tm team, _ string) {
			tm.editor.do("PATCH", "/api/account/notifications", obj{"groups": obj{"announcements": false}}).want(t, 200, "")
		},
		"the person left the organization it is for": func(t *testing.T, w *pushWorld, tm team, acme string) {
			w.exec(t, `DELETE FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, acme, tm.editorID)
			w.auth.Forget(tm.editorID)
		},
		"the session ended": func(t *testing.T, w *pushWorld, tm team, _ string) {
			tm.editor.do("POST", "/api/logout", nil).want(t, 204, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachPush(t, func(t *testing.T, w *pushWorld) {
				root := w.setup("root", pw)
				root.putSetting("features.tenancy", true).want(t, 200, "")
				tm := newTeam(t, w.acc)
				acme, _ := auditTenant(t, w.acc, root, "acme")
				w.member(t, acme, tm.editorID)
				subscribe(t, tm.editor, "edith")
				free := w.hold(t, "olive")
				defer free()
				id := announceDraft(t, root, "urgent", "Maintenance tonight")
				w.exec(t, `UPDATE announcements SET audience = 'tenants' WHERE id = ?`, id)
				w.exec(t, `INSERT INTO announcement_targets(announcement_id, kind, target_id) VALUES (?, 'tenant', ?)`, id, acme)
				sendAnnouncement(t, root, id)
				w.clock.Advance(time.Second)
				w.pass(t)
				want := 0
				if meanwhile == nil {
					want = 1
				} else {
					meanwhile(t, w, tm, acme)
				}
				w.clock.Advance(time.Hour)
				free()
				w.svc.Wait()
				if got := at(w.fake.take(), "edith"); len(got) != want {
					t.Errorf("%d sent, want %d", len(got), want)
				}
			})
		})
	}
}

func TestASlowServiceHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		w.setup("root", pw)
		tm := newTeam(t, w.acc)
		r := newReceiver(t)
		const apple = "https://web.push.apple.com/edith"
		tm.editor.do("PUT", "/api/notifications/push", obj{"endpoint": apple,
			"keys": obj{"p256dh": b64.EncodeToString(r.priv.PublicKey().Bytes()), "auth": b64.EncodeToString(r.auth)}}).want(t, 204, "")
		free := w.hold(t, "olive")
		defer free()
		w.fake.take()
		w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
		w.pass(t)
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if got := w.fake.take(); len(got) > 0 {
				if got[0].url != apple {
					t.Errorf("sent to %s", got[0].url)
				}
				return
			}
			if time.Now().After(end) {
				t.Fatal("Mozilla's service hangs, and nothing goes to Apple's browsers")
			}
		}
	})
}

func TestManyRemindersOfOnePersonGoOutInTurns(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		w.setup("root", pw)
		tm := newTeam(t, w.acc)
		bk := subscribe(t, tm.editor, "edith")
		subscribe(t, tm.viewer, "victor")
		const many = 50
		var ids []string
		for i := range many {
			ids = append(ids, tm.editor.do("POST", "/api/todos", obj{"title": fmt.Sprint("n", i), "remindAt": todoAt(w.acc, time.Minute), "tz": "UTC"}).want(t, 201, "").body["id"].(string))
		}
		w.clock.Advance(time.Minute)
		for i, id := range ids {
			w.notify(t, tm.editorID, store.NotifyTodo, "", map[string]any{"todo": id, "title": fmt.Sprint("n", i), "at": w.clock.Now().Format(time.RFC3339)})
		}
		w.notify(t, tm.viewerID, store.NotifyPasswordSet, "x", map[string]any{})
		got := w.later(t)
		if n := len(at(got, "edith")); n == 0 || n > 20 {
			t.Errorf("%d reminders of one person at once", n)
		}
		if len(at(got, "victor")) != 1 {
			t.Error("another person's notice waits for them")
		}
		said := map[any]int{}
		for range 5 {
			for _, m := range at(got, "edith") {
				said[bk.open(t, m.body)["title"]]++
			}
			w.clock.Advance(time.Minute)
			got = w.run(t)
		}
		if len(said) != many {
			t.Errorf("%d of %d arrived", len(said), many)
		}
		for title, n := range said {
			if n != 1 {
				t.Errorf("%v came %d times", title, n)
			}
		}
	})
}

func TestASessionOfOneOrganizationOpensOnlyItsNotices(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		root.putSetting("features.tenancy", true).want(t, 200, "")
		tm := newTeam(t, w.acc)
		acme, _ := auditTenant(t, w.acc, root, "acme")
		w.member(t, acme, tm.editorID)
		ids := map[string]string{store.DefaultTenantID: "0000000000000000a1", acme: "0000000000000000a2"}
		for tenant, id := range ids {
			if _, err := store.InsertNotification(ctxBG, w.st.Q(), store.Notification{ID: id, UserID: tm.editorID, Tenant: tenant, Kind: store.NotifyPasswordSet, Created: w.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			tm.editor.do("GET", "/api/notifications/"+id, nil).want(t, 200, "")
		}
		w.proof(t, tm.editorID, func(p map[string]store.Proof) {
			home := p[store.DefaultTenantID]
			home.Only = acme
			p[store.DefaultTenantID] = home
		})
		tm.editor.do("GET", "/api/notifications/"+ids[store.DefaultTenantID], nil).want(t, 404, "not_found")
		tm.editor.do("GET", "/api/notifications/"+ids[acme], nil).want(t, 200, "")
	})
}

// The row is the personal home's, the space an organization's: both are asked.
func TestANoticeAsksTheOrganizationItsSpaceIsInNow(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		root.putSetting("features.tenancy", true).want(t, 200, "")
		tm := newTeam(t, w.acc)
		acme, adm := auditTenant(t, w.acc, root, "acme")
		w.member(t, acme, tm.editorID)
		sid := adm.do("POST", "/api/spaces", obj{"name": "Plans"}).want(t, 201, "").body["id"].(string)
		adm.adds(t, sid, "edith", "editor")
		k := subscribe(t, tm.editor, "edith")
		tm.editor.do("PATCH", "/api/account/notifications", obj{"groups": obj{"results": true}}).want(t, 200, "")
		w.later(t)
		todo := tm.editor.do("POST", "/api/todos", obj{"title": "Water", "space": sid, "remindAt": todoAt(w.acc, 0), "tz": "UTC"}).want(t, 201, "").body["id"].(string)
		w.exec(t, `UPDATE todos SET space_id = ?, page_id = 'p' WHERE id = ?`, sid, todo)
		tell := func() {
			w.notify(t, tm.editorID, store.NotifyExportReady, "job", map[string]any{"space": sid, "name": "Plans"})
			w.notify(t, tm.editorID, store.NotifyTodo, "", map[string]any{"todo": todo, "title": "Water", "space": "Plans", "at": w.clock.Now().Format(time.RFC3339)})
		}
		titles := func() (all, named int) {
			for _, m := range w.later(t) {
				all++
				if k.open(t, m.body)["title"] != nil {
					named++
				}
			}
			return all, named
		}
		tell()
		if all, named := titles(); all != 2 || named != 2 {
			t.Fatalf("%d sent, %d with details", all, named)
		}
		w.closeGate(t, tm.editorID, acme)
		tell()
		if all, named := titles(); all != 2 || named != 0 {
			t.Errorf("the organization asks for more: %d sent, %d with details", all, named)
		}
		w.proof(t, tm.editorID, func(p map[string]store.Proof) {
			delete(p, acme)
			home := p[store.DefaultTenantID]
			home.Only = acme
			p[store.DefaultTenantID] = home
		})
		// A session of that organization alone gets no notice of the personal home, whatever its space.
		tell()
		if all, _ := titles(); all != 0 {
			t.Errorf("%d sent to a session of one organization", all)
		}
	})
}

// Their own to-do on a page of a space they have by its link is pushed as long as the link lets them in.
func TestAReminderInASpaceByItsLinkIsPushed(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		root.putSetting("features.tenancy", true).want(t, 200, "")
		tm := newTeam(t, w.acc)
		_, adm := auditTenant(t, w.acc, root, "acme")
		sid := adm.do("POST", "/api/spaces", obj{"name": "Plans"}).want(t, 201, "").body["id"].(string)
		page := adm.do("POST", "/api/spaces/"+sid+"/pages", obj{"folder": "", "meta": obj{"title": "Trip"}, "body": "x"}).want(t, 201, "").body["id"].(string)
		link, key := linkOf(t, adm.do("PUT", "/api/spaces/"+sid+"/sharing", byLinkPair("read")).want(t, 200, ""))
		tm.editor.openLink(link, key).want(t, 200, "")
		subscribe(t, tm.editor, "edith")
		w.later(t)
		todo := tm.editor.do("PUT", "/api/spaces/"+sid+"/pages/"+page+"/todo", obj{"remindAt": todoAt(w.acc, time.Minute), "tz": "UTC"}).want(t, 200, "").body["id"].(string)
		tell := func() int {
			w.notify(t, tm.editorID, store.NotifyTodo, "", map[string]any{"todo": todo, "title": "Trip", "space": "Plans", "at": w.clock.Now().Add(time.Hour).Format(time.RFC3339)})
			return len(w.later(t))
		}
		if n := tell(); n != 1 {
			t.Fatalf("%d sent", n)
		}
		adm.do("PUT", "/api/spaces/"+sid+"/sharing/blocked/"+tm.editorID, nil).want(t, 204, "")
		if n := tell(); n != 0 {
			t.Fatalf("%d sent to somebody who was blocked", n)
		}
	})
}

func TestWithoutTheTermsOnlyTheSentenceIsSaid(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		k := subscribe(t, tm.editor, "edith")
		tell := func() []pushed {
			w.notify(t, tm.editorID, store.NotifyInvite, tm.sid, map[string]any{"by": "olive", "space": "Team", "role": "editor"})
			publishAnnouncement(t, w.acc, root, "urgent", "Maintenance tonight")
			return w.later(t)
		}
		if got := tell(); len(got) != 2 || k.open(t, got[0].body)["title"] == nil || k.open(t, got[1].body)["title"] == nil {
			t.Fatalf("sent %v", urls(got))
		}
		root.putSetting("legal.termsUrl", "https://example.test/terms").want(t, 200, "")
		root.putSetting("legal.version", "2").want(t, 200, "")
		root.do("POST", "/api/account/terms", obj{"layer": "site", "version": "2"}).want(t, 200, "")
		tm.editor.do("GET", "/api/notifications", nil).want(t, 403, "terms_required")
		got := tell()
		if len(got) != 2 {
			t.Fatalf("sent %v", urls(got))
		}
		for _, m := range got {
			if d := k.open(t, m.body); d["title"] != nil || d["body"] != nil || d["s"] == "" {
				t.Errorf("before the person agreed: %v", d)
			}
		}
		tm.editor.do("POST", "/api/account/terms", obj{"layer": "site", "version": "2"}).want(t, 200, "")
		if got := tell(); len(got) != 2 || k.open(t, got[0].body)["title"] == nil || k.open(t, got[1].body)["title"] == nil {
			t.Errorf("after the person agreed: %v", urls(got))
		}
	})
}

func TestABlockMadeWhileANoticeWaitsStopsIt(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		w.setup("root", pw)
		tm := newTeam(t, w.acc)
		subscribe(t, tm.editor, "edith")
		if err := store.NotifyUserFrom(ctxBG, w.st.Q(), tm.ownerID, "", tm.editorID, store.NotifyInvite, tm.sid, map[string]any{"by": "olive", "byId": tm.ownerID, "space": "Team", "role": "editor"}, w.clock.Now()); err != nil {
			t.Fatal(err)
		}
		w.exec(t, `INSERT INTO person_blocks(user_id, blocked, created) VALUES (?, ?, 1)`, tm.editorID, tm.ownerID)
		if got := w.later(t); len(got) != 0 {
			t.Errorf("sent %v", urls(got))
		}
	})
}

func TestNoticesOfTheAccountAreOutsideTheLimitOfAnHour(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		w.setup("root", pw)
		tm := newTeam(t, w.acc)
		bk := subscribe(t, tm.editor, "edith")
		tm.editor.do("PATCH", "/api/account/notifications", obj{"groups": obj{"results": true}}).want(t, 200, "")
		sync := func(n int) {
			for range n {
				w.notify(t, tm.editorID, store.NotifySync, tm.sid, map[string]any{"space": "Team", "event": "failed"})
			}
		}
		groups := func() map[string]int {
			out := map[string]int{}
			for _, m := range w.later(t) {
				out[bk.open(t, m.body)["g"].(string)]++
			}
			return out
		}
		for range push.PerHour + 5 {
			w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
		}
		sync(push.PerHour)
		if g := groups(); g["account"] != push.PerHour+5 || g["results"] != push.PerHour {
			t.Errorf("not counted: %v", g)
		}
		sync(1)
		if g := groups(); g["results"] != 1 {
			t.Errorf("the one that says there is more: %v", g)
		}
		sync(1)
		w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
		if g := groups(); g["account"] != 1 || g["results"] != 0 {
			t.Errorf("held back: %v", g)
		}
	})
}

// flaky are the accounts and the spaces of a server whose database fails now and then.
type flaky struct {
	push.Spaces
	push.People
	spaces atomic.Int32
	mu     sync.Mutex
	person string
}

var errLocked = errors.New("database is locked")

func (f *flaky) ReadableSpace(ctx context.Context, user, space string) (spaces.Info, bool, error) {
	if f.spaces.Add(-1) >= 0 {
		return spaces.Info{}, false, errLocked
	}
	return f.Spaces.ReadableSpace(ctx, user, space)
}

func (f *flaky) failFor(person string) {
	f.mu.Lock()
	f.person = person
	f.mu.Unlock()
}

func (f *flaky) Unattended(ctx context.Context, user, device, session string) (*auth.Principal, clientinfo.Client, error) {
	f.mu.Lock()
	fails := f.person == user
	f.mu.Unlock()
	if fails {
		return nil, clientinfo.Client{}, errLocked
	}
	return f.People.Unattended(ctx, user, device, session)
}

func (w *pushWorld) unsteady(t *testing.T) *flaky {
	t.Helper()
	f := &flaky{Spaces: w.mgr, People: w.auth}
	w.svc = push.New(push.Config{Store: w.st, Box: secret.NewBoxWithKey([32]byte{7, 7, 7}), People: f, Spaces: f, Clock: pushClock{w.clock.Now}, Transport: w.fake})
	w.svc.SetAnnouncements(announce.NewLive(w.st, w.clock.Now, slog.New(slog.DiscardHandler)).Items)
	ctx, cancel := context.WithCancel(ctxBG)
	t.Cleanup(cancel)
	w.svc.Start(ctx)
	return f
}

// minutes lets time go by, and returns what was sent; what a pass says went wrong is not looked at.
func (w *pushWorld) minutes(n int) (out []pushed) {
	for range n {
		w.clock.Advance(time.Minute)
		_ = w.svc.Pass(ctxBG)
		w.svc.Wait()
		out = append(out, w.fake.take()...)
	}
	return out
}

func TestAShortErrorOfTheDatabaseLosesNoNotice(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		w.setup("root", pw)
		tm := newTeam(t, w.acc)
		f := w.unsteady(t)
		subscribe(t, tm.editor, "edith")
		tell := func() {
			w.notify(t, tm.editorID, store.NotifyInvite, tm.sid, map[string]any{"by": "olive", "space": "Team", "role": "editor"})
		}
		once := func(when string) {
			t.Helper()
			if got := w.minutes(5); len(got) != 1 {
				t.Errorf("%s: sent %d times", when, len(got))
			}
		}
		tell()
		f.spaces.Store(1)
		once("what it is about cannot be read")
		tell()
		w.exec(t, `ALTER TABLE push_targets RENAME TO away`)
		if got := w.minutes(1); len(got) != 0 {
			t.Fatalf("sent %v", urls(got))
		}
		w.exec(t, `ALTER TABLE away RENAME TO push_targets`)
		once("the addresses cannot be read")

		// Also of one that is tried again, as its service was busy.
		w.fake.answer(func(string) (int, string, http.Header) { return 503, "", nil })
		tell()
		w.minutes(1)
		w.fake.answer(nil)
		f.spaces.Store(1)
		once("an error at the second try")
	})
}

func TestAnErrorForOnePersonHoldsUpNobodyElse(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		configure(t, root)
		phone := w.signInApp(t, "olive")
		w.register(t, phone, "olive-phone", nil)
		f := w.unsteady(t)
		subscribe(t, tm.editor, "edith")
		subscribe(t, tm.viewer, "victor")
		w.notify(t, tm.ownerID, store.NotifyPasswordSet, "x", map[string]any{})
		w.minutes(1)

		// The editor cannot be read: the owner is still told what was read elsewhere, and everybody of the announcement.
		f.failFor(tm.editorID)
		w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
		tm.owner.do("POST", "/api/notifications/read-all", obj{}).want(t, 200, "")
		w.svc.Read(tm.ownerID)
		id := announceDraft(t, root, "urgent", "Maintenance tonight")
		sendAnnouncement(t, root, id)
		if err := w.svc.Announce(ctxBG, id); err != nil {
			t.Fatal(err)
		}
		got := w.minutes(3)
		read := 0
		for _, m := range got {
			if strings.Contains(string(m.body), `"read":`) {
				read++
			}
		}
		if read != 1 || len(at(got, "victor")) != 1 || len(at(got, "edith")) != 0 {
			t.Errorf("one person cannot be read: %d told of the reading, sent to %v", read, urls(got))
		}
		f.failFor("")
		if got := w.minutes(10); len(at(got, "edith")) != 2 || len(got) != 2 {
			t.Errorf("read again: sent to %v, want the notice and the announcement for the editor", urls(got))
		}

		// The owner cannot be read when the reading is told: it is told later.
		w.notify(t, tm.ownerID, store.NotifyPasswordSet, "x", map[string]any{})
		w.minutes(1)
		f.failFor(tm.ownerID)
		tm.owner.do("POST", "/api/notifications/read-all", obj{}).want(t, 200, "")
		w.svc.Read(tm.ownerID)
		w.minutes(1)
		f.failFor("")
		if got := w.minutes(3); len(got) != 1 || !strings.Contains(string(got[0].body), `"read":`) {
			t.Errorf("the reading: sent to %v", urls(got))
		}
	})
}

// As after the server's key changed: what was sealed with the other one is a service that is not set up.
func TestAKeyThatCannotBeOpenedTurnsOffItsServiceAlone(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		p8, _ := configure(t, root)
		subscribe(t, root, "root")
		spoil := func(name string) {
			t.Helper()
			sealed, err := secret.NewBoxWithKey([32]byte{9}).Seal("site", name, []byte("{}"))
			if err != nil {
				t.Fatal(err)
			}
			w.exec(t, `UPDATE secrets SET value = ? WHERE name = ?`, sealed, name)
			w.svc.Reload()
		}
		kinds := func() string {
			t.Helper()
			r := root.do("GET", "/api/account/notifications", nil).want(t, 200, "")
			return fmt.Sprint(r.body["kinds"])
		}
		apple := obj{"keyId": "ABCDE12345", "teamId": "TEAM123456", "topic": "app.petalbook.ios"}

		spoil("push.apnsKey")
		if got := kinds(); got != "[fcm webpush]" {
			t.Errorf("Apple's key cannot be opened: %s", got)
		}
		if r := root.do("GET", "/api/admin/push", nil).want(t, 200, ""); r.body["apns"] != nil || r.body["fcm"] == nil {
			t.Errorf("the administration: %s", r.raw)
		}
		root.do("PUT", "/api/admin/push", obj{"apns": apple}).want(t, 400, "invalid")
		apple["key"] = p8
		root.do("PUT", "/api/admin/push", obj{"apns": apple}).want(t, 200, "")
		if got := kinds(); got != "[apns fcm webpush]" {
			t.Errorf("after a new key: %s", got)
		}
		spoil("push.fcmAccount")
		if got := kinds(); got != "[apns webpush]" {
			t.Errorf("Google's key cannot be opened: %s", got)
		}
		root.do("PUT", "/api/admin/push", obj{"fcm": nil}).want(t, 200, "")

		key := func() any { return root.do("GET", "/api/notifications/push", nil).want(t, 200, "").body["key"] }
		was := key()
		spoil("push.vapidKey")
		now := key()
		if now == was || now == "" {
			t.Errorf("the pair for the browsers was not made anew")
		}
		w.svc.Reload()
		if key() != now {
			t.Error("the new pair was not kept")
		}
		w.notify(t, mustUserID(t, w.acc, "root"), store.NotifyPasswordSet, "x", map[string]any{})
		if got := w.later(t); len(got) != 1 || !strings.HasSuffix(got[0].header.Get("Authorization"), "k="+now.(string)) {
			t.Errorf("sent to %v", urls(got))
		}
	})
}
