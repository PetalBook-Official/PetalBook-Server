package api_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/push"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/todos"
)

// The services of the pushes are stand-ins here: nothing leaves the test.

type pushed struct {
	url    string
	header http.Header
	body   []byte
}

type pushServices struct {
	mu   sync.Mutex
	got  []pushed
	says func(url string) (int, string, http.Header)
}

func (f *pushServices) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	u := r.URL.String()
	status, answer, head := 200, "", http.Header{}
	f.mu.Lock()
	says := f.says
	if u != "https://oauth2.googleapis.com/token" {
		f.got = append(f.got, pushed{u, r.Header.Clone(), body})
	} else {
		status, answer = 200, `{"access_token":"google-token","token_type":"Bearer","expires_in":3600}`
		head.Set("Content-Type", "application/json")
		says = nil
	}
	f.mu.Unlock()
	if says != nil {
		if s, b, h := says(u); s != 0 {
			status, answer = s, b
			if h != nil {
				head = h
			}
		}
	}
	return &http.Response{StatusCode: status, Header: head, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

func (f *pushServices) take() []pushed {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.got
	f.got = nil
	return out
}

func (f *pushServices) answer(fn func(url string) (int, string, http.Header)) {
	f.mu.Lock()
	f.says = fn
	f.mu.Unlock()
}

type pushClock struct{ now func() time.Time }

func (c pushClock) Now() time.Time                       { return c.now() }
func (c pushClock) NewTimer(d time.Duration) todos.Timer { return todos.RealClock{}.NewTimer(d) }

// pushWorld is a server whose pushes go to stand-ins.
type pushWorld struct {
	*acc
	svc  *push.Service
	fake *pushServices
}

func eachPush(t *testing.T, fn func(t *testing.T, w *pushWorld)) {
	t.Helper()
	setup := func(*testing.T) (*pushWorld, accOpts) {
		w := &pushWorld{fake: &pushServices{}}
		box := secret.NewBoxWithKey([32]byte{7, 7, 7})
		return w, accOpts{
			oauth:  true,
			spaces: func(o *spaces.Options) { o.Secrets = box },
			api: func(o *api.Options) {
				w.svc = push.New(push.Config{Store: o.Store, Box: box, People: o.Auth, Spaces: o.Spaces, Clock: pushClock{o.Now}, Subject: o.PublicURL, Transport: w.fake})
				o.Push = w.svc
			},
		}
	}
	eachAccountsOwn(t, setup, func(t *testing.T, a *acc, w *pushWorld) {
		w.acc = a
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.svc.Start(ctx)
		fn(t, w)
	})
}

// run does what is due and returns what reached the services.
func (w *pushWorld) run(t *testing.T) []pushed {
	t.Helper()
	if err := w.svc.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.svc.Wait()
	return w.fake.take()
}

// later moves past the wait of a new notice, then runs.
func (w *pushWorld) later(t *testing.T) []pushed {
	t.Helper()
	w.clock.Advance(11 * time.Second)
	return w.run(t)
}

func (w *pushWorld) notify(t *testing.T, user, kind, ref string, payload map[string]any) {
	t.Helper()
	if err := store.NotifyUser(context.Background(), w.st.Q(), user, kind, ref, payload, w.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

// receiver is a device's keys.
type receiver struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newReceiver(t *testing.T) receiver {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := make([]byte, 16)
	_, _ = rand.Read(a)
	return receiver{k, a}
}

var b64 = base64.RawURLEncoding

func (r receiver) open(t *testing.T, sealed []byte) map[string]any {
	t.Helper()
	salt, from, text := sealed[:16], sealed[21:86], sealed[86:]
	sender, err := ecdh.P256().NewPublicKey(from)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := r.priv.ECDH(sender)
	ikm, _ := hkdf.Key(sha256.New, shared, r.auth, "WebPush: info\x00"+string(r.priv.PublicKey().Bytes())+string(from), 32)
	key, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	plain, err := aead.Open(nil, nonce, text, nil)
	if err != nil {
		t.Fatal(err)
	}
	plain = bytes.TrimRight(plain, "\x00")
	var out map[string]any
	if err := json.Unmarshal(plain[:len(plain)-1], &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func p8Of(t *testing.T, key any) string {
	t.Helper()
	b, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}))
}

// configure sets up Apple and Google with keys made here.
func configure(t *testing.T, root *client) (p8, account string) {
	t.Helper()
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	p8 = p8Of(t, ec)
	b, _ := json.Marshal(map[string]any{"type": "service_account", "project_id": "petal-test", "client_email": "push@petal-test.iam.gserviceaccount.com",
		"private_key": p8Of(t, rk), "private_key_id": "k1", "token_uri": "https://evil.example/token"})
	account = string(b)
	root.do("PUT", "/api/admin/push", obj{"apns": obj{"key": p8, "keyId": "ABCDE12345", "teamId": "TEAM123456", "topic": "app.petalbook.ios"}, "fcm": obj{"account": account}}).want(t, 200, "")
	return p8, account
}

const browserEndpoint = "https://updates.push.services.mozilla.com/wpush/v2/"

func subscribe(t *testing.T, c *client, name string) receiver {
	t.Helper()
	r := newReceiver(t)
	c.do("PUT", "/api/notifications/push", obj{"endpoint": browserEndpoint + name, "expirationTime": nil,
		"keys": obj{"p256dh": b64.EncodeToString(r.priv.PublicKey().Bytes()), "auth": b64.EncodeToString(r.auth)}}).want(t, 204, "")
	return r
}

// register gives the phone's address, and returns its keys.
func (w *pushWorld) register(t *testing.T, p *app, address string, more obj) receiver {
	t.Helper()
	r := newReceiver(t)
	body := obj{"kind": "apns", "address": address, "key": b64.EncodeToString(r.priv.PublicKey().Bytes()), "auth": b64.EncodeToString(r.auth)}
	for k, v := range more {
		body[k] = v
	}
	p.puts(t, "PUT", "/api/app/push", body, 204)
	return r
}

func (p *app) puts(t *testing.T, method, path string, body any, want int) string {
	t.Helper()
	b, _ := json.Marshal(body)
	r := p.send(method, path, "application/json", bytes.NewReader(b))
	if r.code != want {
		t.Fatalf("%s %s: %d %s, want %d", method, path, r.code, r.raw, want)
	}
	return string(r.raw)
}

func urls(l []pushed) (out []string) {
	for _, p := range l {
		out = append(out, p.url)
	}
	slices.Sort(out)
	return out
}

func bodyOf(t *testing.T, p pushed) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(p.body, &out); err != nil {
		t.Fatalf("%q: %v", p.body, err)
	}
	return out
}

const (
	apnsDevice = "https://api.push.apple.com/3/device/"
	fcmSend    = "https://fcm.googleapis.com/v1/projects/petal-test/messages:send"
)

func TestANoticeIsSentToTheDevicesAndSealed(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		p8, account := configure(t, root)
		phone := w.signInApp(t, "edith")
		pk := w.register(t, phone, "aaaa1111", nil)
		bk := subscribe(t, tm.editor, "edith")

		w.notify(t, tm.editorID, store.NotifyInvite, tm.sid, map[string]any{"by": "olive", "space": "Team", "role": "editor"})
		if got := w.run(t); len(got) != 0 {
			t.Fatalf("sent before its ten seconds: %v", urls(got))
		}
		got := w.later(t)
		if want := []string{apnsDevice + "aaaa1111", browserEndpoint + "edith"}; !slices.Equal(urls(got), want) {
			t.Fatalf("sent to %v, want %v", urls(got), want)
		}
		for _, m := range got {
			// Nothing names anybody or anything outside the sealed part.
			if bytes.Contains(m.body, []byte("Team")) || bytes.Contains(m.body, []byte("olive")) {
				t.Errorf("in clear: %s", m.body)
			}
			if strings.HasPrefix(m.url, apnsDevice) {
				b := bodyOf(t, m)
				aps := b["aps"].(map[string]any)
				if aps["category"] != "shares" || aps["mutable-content"] != 1.0 || aps["alert"].(map[string]any)["body"] != "New share or invitation" || m.header.Get("apns-topic") != "app.petalbook.ios" ||
					!strings.HasPrefix(m.header.Get("authorization"), "bearer ") || m.header.Get("apns-push-type") != "alert" || len(m.header.Get("apns-collapse-id")) != 16 {
					t.Errorf("to Apple: %s %v", m.body, m.header)
				}
				sealed, _ := b64.DecodeString(b["e"].(string))
				d := pk.open(t, sealed)
				if d["n"] != b["n"] || !strings.Contains(d["title"].(string), "Team") {
					t.Errorf("details: %v", d)
				}
			} else {
				d := bk.open(t, m.body)
				if d["g"] != "shares" || !strings.Contains(d["title"].(string), "Team") || d["c"] != m.header.Get("Topic") || m.header.Get("TTL") == "" ||
					m.header.Get("Content-Encoding") != "aes128gcm" || !strings.HasPrefix(m.header.Get("Authorization"), "vapid t=") {
					t.Errorf("to the browser: %v %v", d, m.header)
				}
			}
		}
		// The notice opens by its id, for its person alone.
		n := ""
		for _, m := range got {
			if strings.HasPrefix(m.url, apnsDevice) {
				n = bodyOf(t, m)["n"].(string)
			}
		}
		tm.editor.do("GET", "/api/notifications/"+n, nil).want(t, 200, "")
		tm.owner.do("GET", "/api/notifications/"+n, nil).want(t, 404, "not_found")
		if got := w.later(t); len(got) != 0 {
			t.Fatalf("sent again: %v", urls(got))
		}

		// No key comes back, is in the audit log, or is stored in clear.
		view := root.do("GET", "/api/admin/push", nil).want(t, 200, "")
		for _, place := range []string{view.raw, root.do("GET", "/api/admin/audit", nil).want(t, 200, "").raw} {
			if strings.Contains(place, "PRIVATE KEY") || strings.Contains(place, p8[40:80]) || strings.Contains(place, "aaaa1111") {
				t.Errorf("a key or an address: %s", place)
			}
		}
		if !strings.Contains(view.raw, `"keyId":"ABCDE12345"`) || !strings.Contains(view.raw, `"projectId":"petal-test"`) || !strings.Contains(view.raw, `"apns":1`) {
			t.Errorf("the view: %s", view.raw)
		}
		rows, err := w.st.Q().Query(context.Background(), `SELECT value FROM secrets`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var v string
			_ = rows.Scan(&v)
			if strings.Contains(v, "PRIVATE") || strings.Contains(v, account[1:30]) {
				t.Errorf("a secret in clear")
			}
		}
		root.do("PUT", "/api/admin/secrets/push.vapidKey", obj{"value": "x"}).want(t, 409, "conflict")
		root.do("PUT", "/api/admin/push", obj{"apns": obj{"keyId": "ABCDE12345", "teamId": "TEAM123456", "topic": "app.petalbook.ios"}}).want(t, 200, "")
		root.do("PUT", "/api/admin/push", obj{"fcm": obj{"account": "{}"}}).want(t, 400, "invalid")
		tm.editor.do("GET", "/api/admin/push", nil).want(t, 403, "")
		tm.editor.do("PUT", "/api/notifications/push", obj{"endpoint": "https://127.0.0.1/x", "keys": obj{}}).want(t, 400, "invalid")

		// Without Apple's key nothing is offered or sent there.
		root.do("PUT", "/api/admin/push", obj{"apns": nil, "fcm": nil}).want(t, 200, "")
		if r := tm.editor.do("GET", "/api/account/notifications", nil).want(t, 200, ""); !strings.Contains(r.raw, `"kinds":["webpush"]`) {
			t.Errorf("kinds: %s", r.raw)
		}
		phone.puts(t, "PUT", "/api/app/push", obj{"kind": "apns", "address": "bbbb", "key": b64.EncodeToString(pk.priv.PublicKey().Bytes()), "auth": b64.EncodeToString(pk.auth)}, 409)
		w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
		if got := urls(w.later(t)); !slices.Equal(got, []string{browserEndpoint + "edith"}) {
			t.Errorf("sent to %v", got)
		}
	})
}

func TestPushesStopWithTheSignInAndTheRight(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		configure(t, root)
		phone := w.signInApp(t, "edith")
		w.register(t, phone, "edith-phone", nil)
		subscribe(t, tm.editor, "edith")
		invite := func() {
			w.notify(t, tm.editorID, store.NotifySync, tm.sid, map[string]any{"space": "Team", "event": "failed"})
		}
		account := func() { w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{}) }
		sent := func(want ...string) {
			t.Helper()
			if got := urls(w.later(t)); !slices.Equal(got, want) {
				t.Errorf("sent to %v, want %v", got, want)
			}
		}
		both := []string{apnsDevice + "edith-phone", browserEndpoint + "edith"}

		// A group that is off (results, by default) sends nothing; turned on, it does.
		invite()
		sent()
		tm.editor.do("PATCH", "/api/account/notifications", obj{"groups": obj{"results": true}}).want(t, 200, "")
		tm.editor.do("PATCH", "/api/account/notifications", obj{"groups": obj{"nothing": true}}).want(t, 400, "invalid")
		tm.editor.do("PATCH", "/api/account/notifications", obj{"details": "no"}).want(t, 400, "invalid")
		invite()
		sent(both...)

		// Read before its time: not sent.
		account()
		tm.editor.do("POST", "/api/notifications/read-all", obj{}).want(t, 200, "")
		for _, m := range w.later(t) {
			if !strings.Contains(string(m.body), `"read":`) {
				t.Errorf("sent after it was read: %s", m.url)
			}
		}

		// A lost membership: nothing of the space, also what was waiting.
		invite()
		tm.owner.do("DELETE", "/api/spaces/"+tm.sid+"/members/"+tm.editorID, nil).want(t, 204, "")
		sent()

		// A sign-out of the browser, also with a notice waiting.
		account()
		tm.editor.do("POST", "/api/logout", nil).want(t, 204, "")
		sent(apnsDevice + "edith-phone")

		// The device is removed.
		account()
		again := w.newClient("")
		again.do("POST", "/api/login", good("edith")).want(t, 200, "")
		again.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		sent()

		// A disabled account.
		phone = w.signInApp(t, "edith")
		w.register(t, phone, "edith-phone", nil)
		account()
		root.do("PATCH", "/api/users/"+tm.editorID, obj{"disabled": true}).want(t, 200, "")
		sent()

		// Another person signs in on the same phone and takes the address over.
		root.do("PATCH", "/api/users/"+tm.editorID, obj{"disabled": false}).want(t, 200, "")
		phone = w.signInApp(t, "edith")
		w.register(t, phone, "shared-phone", nil)
		victor := w.signInApp(t, "victor")
		w.register(t, victor, "shared-phone", nil)
		account()
		// The sign-in of before the account was disabled is good again, and has its own address; the shared phone is
		// victor's now.
		sent(apnsDevice + "edith-phone")
	})
}

func TestARefusalIsTriedAgainAndADeadAddressForgotten(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		configure(t, root)
		phone := w.signInApp(t, "edith")
		w.register(t, phone, "edith-phone", nil)
		subscribe(t, tm.editor, "edith")
		account := func() { w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{}) }

		// Apple is busy: it is tried again after a minute, at Apple alone.
		w.fake.answer(func(u string) (int, string, http.Header) {
			if strings.HasPrefix(u, apnsDevice) {
				return 503, `{"reason":"ServiceUnavailable"}`, nil
			}
			return 0, "", nil
		})
		account()
		if got := w.later(t); len(got) != 2 {
			t.Fatalf("sent %v", urls(got))
		}
		if got := w.run(t); len(got) != 0 {
			t.Fatalf("tried again at once: %v", urls(got))
		}
		w.fake.answer(nil)
		w.clock.Advance(time.Minute)
		if got := urls(w.run(t)); !slices.Equal(got, []string{apnsDevice + "edith-phone"}) {
			t.Fatalf("tried again at %v", got)
		}
		w.clock.Advance(time.Hour)
		if got := w.run(t); len(got) != 0 {
			t.Fatalf("sent once more: %v", urls(got))
		}

		// Apple says the address is gone: the row goes, the browser's stays.
		w.fake.answer(func(u string) (int, string, http.Header) {
			if strings.HasPrefix(u, apnsDevice) {
				return 410, `{"reason":"Unregistered"}`, nil
			}
			return 0, "", nil
		})
		account()
		w.later(t)
		w.fake.answer(nil)
		account()
		if got := urls(w.later(t)); !slices.Equal(got, []string{browserEndpoint + "edith"}) {
			t.Fatalf("after 410: %v", got)
		}

		// The administrator's test answers for each device, without an address.
		subscribe(t, root, "root")
		r := root.do("POST", "/api/admin/push/test", nil).want(t, 200, "")
		if !strings.Contains(r.raw, `"ok":true`) || strings.Contains(r.raw, "mozilla") {
			t.Errorf("test: %s", r.raw)
		}
	})
}

func TestTwentyInAnHourThenOneThatSaysMore(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		w.setup("root", pw)
		tm := newTeam(t, w.acc)
		bk := subscribe(t, tm.editor, "edith")
		tm.editor.do("PATCH", "/api/account/notifications", obj{"groups": obj{"results": true}}).want(t, 200, "")
		for range push.PerHour + 5 {
			w.notify(t, tm.editorID, store.NotifySync, tm.sid, map[string]any{"space": "Team", "event": "failed"})
		}
		got := w.later(t)
		more := 0
		for _, m := range got {
			if d := bk.open(t, m.body); d["n"] == "" {
				more++
				if d["s"] != "New notification" || d["title"] != nil {
					t.Errorf("more: %v", d)
				}
			}
		}
		if len(got) != push.PerHour+1 || more != 1 {
			t.Fatalf("%d sent, %d of them say more", len(got), more)
		}
		// A reminder is neither counted nor held back.
		id := tm.editor.do("POST", "/api/todos", obj{"title": "Water", "remindAt": todoAt(w.acc, time.Hour), "tz": "UTC"}).want(t, 201, "").body["id"].(string)
		w.notify(t, tm.editorID, store.NotifyTodo, "", map[string]any{"todo": id, "title": "Water", "at": w.clock.Now().Format(time.RFC3339)})
		if got := w.later(t); len(got) != 1 {
			t.Fatalf("the reminder: %d", len(got))
		}
	})
}

func TestAPhoneIsNotToldOfTheReminderItHasAndTakesReadNoticesAway(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		configure(t, root)
		phone := w.signInApp(t, "edith")
		id := tm.editor.do("POST", "/api/todos", obj{"title": "Water", "remindAt": todoAt(w.acc, time.Hour), "tz": "UTC"}).want(t, 201, "").body["id"].(string)
		w.clock.Advance(time.Minute)
		asOf := w.clock.Now().UTC().Format("2006-01-02T15:04:05.000Z")
		fire := func() {
			w.notify(t, tm.editorID, store.NotifyTodo, "", map[string]any{"todo": id, "title": "Water", "at": w.clock.Now().Format(time.RFC3339)})
		}

		// It has seen the to-do and has room for all: it reminds by itself.
		w.register(t, phone, "edith-phone", obj{"asOf": asOf})
		fire()
		if got := w.later(t); len(got) != 0 {
			t.Fatalf("told twice: %v", urls(got))
		}
		// It had room up to a time that the firing has reached.
		k := w.register(t, phone, "edith-phone", obj{"asOf": asOf, "until": w.clock.Now().UTC().Format(time.RFC3339)})
		fire()
		got := w.later(t)
		if len(got) != 1 {
			t.Fatalf("beyond until: %d", len(got))
		}
		sealed, _ := b64.DecodeString(bodyOf(t, got[0])["e"].(string))
		if d := k.open(t, sealed); d["title"] != "Water" {
			t.Errorf("details: %v", d)
		}
		// The to-do changed after what the phone saw.
		w.register(t, phone, "edith-phone", obj{"asOf": asOf})
		tm.editor.do("PATCH", "/api/todos/"+id, obj{"title": "Water the plants"}).want(t, 200, "")
		fire()
		if got := w.later(t); len(got) != 1 {
			t.Fatalf("after a change: %d", len(got))
		}

		// What is read elsewhere is taken away, at most twice an hour.
		for i := range 3 {
			w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
			w.later(t)
			tm.editor.do("POST", "/api/notifications/read-all", obj{}).want(t, 200, "")
			got := w.run(t)
			if i < 2 {
				if len(got) != 1 || got[0].header.Get("apns-push-type") != "background" || got[0].header.Get("apns-priority") != "5" || bodyOf(t, got[0])["read"] == nil {
					t.Fatalf("reading %d: %v", i, urls(got))
				}
			} else if len(got) != 0 {
				t.Fatalf("a third time in an hour")
			}
		}
	})
}

func TestAnUrgentAnnouncementReachesThoseItIsFor(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		ek := subscribe(t, tm.editor, "edith")
		subscribe(t, tm.viewer, "victor")
		tm.viewer.do("PATCH", "/api/account/notifications", obj{"groups": obj{"announcements": false}}).want(t, 200, "")
		publishAnnouncement(t, w.acc, root, "general", "Not urgent")
		if got := w.later(t); len(got) != 0 {
			t.Fatalf("a general one was pushed: %v", urls(got))
		}
		publishAnnouncement(t, w.acc, root, "urgent", "Maintenance tonight")
		got := w.run(t)
		if len(got) != 1 || got[0].url != browserEndpoint+"edith" {
			t.Fatalf("sent to %v", urls(got))
		}
		d := ek.open(t, got[0].body)
		if d["g"] != "announcements" || d["title"] != "Maintenance tonight" || !strings.HasPrefix(d["n"].(string), "announcement:") {
			t.Errorf("%v", d)
		}
		tm.editor.do("GET", "/api/notifications/"+d["n"].(string), nil).want(t, 200, "")
		w.clock.Advance(2 * time.Second)
		if got := w.run(t); len(got) != 0 {
			t.Fatalf("again: %v", urls(got))
		}
	})
}

func TestANoticeOfAnOrganizationOpensOnlyForASessionThatReachesIt(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		root := w.setup("root", pw)
		tm := newTeam(t, w.acc)
		root.putSetting("features.tenancy", true).want(t, 200, "")
		acme, _ := auditTenant(t, w.acc, root, "acme")
		bk := subscribe(t, tm.editor, "edith")
		id := "0000000000000000aa"
		ctx := context.Background()
		if _, err := store.InsertNotification(ctx, w.st.Q(), store.Notification{ID: id, UserID: tm.editorID, Tenant: acme, Kind: store.NotifyPasswordSet, Created: w.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		// Not a member: neither opened nor pushed.
		tm.editor.do("GET", "/api/notifications/"+id, nil).want(t, 404, "not_found")
		if got := w.later(t); len(got) != 0 {
			t.Fatalf("sent to %v", urls(got))
		}
		if _, err := store.AddMembership(ctx, w.st.Q(), store.NewMembership{Tenant: acme, User: tm.editorID, Role: "member", Via: store.ViaAdmin, Now: w.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		w.auth.Forget(tm.editorID)
		tm.editor.do("GET", "/api/notifications/"+id, nil).want(t, 200, "")
		w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
		got := w.later(t)
		if len(got) != 1 || bk.open(t, got[0].body)["g"] != "account" {
			t.Fatalf("sent to %v", urls(got))
		}
	})
}

// Run does by itself what the tests above do by hand.
func TestTheSenderWakesForANewNotice(t *testing.T) {
	t.Parallel()
	eachPush(t, func(t *testing.T, w *pushWorld) {
		w.setup("root", pw)
		tm := newTeam(t, w.acc)
		subscribe(t, tm.editor, "edith")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); w.svc.Run(ctx) }()
		defer func() { cancel(); <-done }()
		w.notify(t, tm.editorID, store.NotifyPasswordSet, "x", map[string]any{})
		w.clock.Advance(11 * time.Second)
		// A time before what it sleeps to: the clock here is moved by hand, so the timer does not tell it.
		w.svc.Wake(w.clock.Now().Add(-time.Hour))
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if got := w.fake.take(); len(got) == 1 {
				return
			}
			if time.Now().After(end) {
				t.Fatal("nothing was sent")
			}
		}
	})
}
