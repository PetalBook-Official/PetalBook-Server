package push

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/announce"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
	"petalbook.app/server/internal/todos"
)

// everybody is signed in, and nothing is asked of them.
type everybody struct{}

func (everybody) Unattended(_ context.Context, user, _, session string) (*auth.Principal, clientinfo.Client, error) {
	return &auth.Principal{User: store.User{ID: user}, SessionID: session}, clientinfo.Client{}, nil
}
func (everybody) GateOf(context.Context, *auth.Principal, string) auth.Gate { return auth.Gate{} }
func (everybody) TermsDue(context.Context, string, string) (*auth.TermsLayer, error) {
	return nil, nil
}
func (everybody) DefaultLanguage(context.Context, string) string { return "en-US" }

type handClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *handClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *handClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}
func (*handClock) NewTimer(d time.Duration) todos.Timer { return todos.RealClock{}.NewTimer(d) }

// counting is a service that takes everything, and counts it by address.
type counting struct {
	mu  sync.Mutex
	got map[string]int
}

func (c *counting) RoundTrip(r *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, r.Body)
	c.mu.Lock()
	c.got[r.URL.String()]++
	c.mu.Unlock()
	return &http.Response{StatusCode: 201, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const announced = "an_1"

// crowded is a sender with short queues that nobody empties yet, and browsers to reach.
func crowded(t *testing.T, st *store.Store, people, room int) (*Service, *handClock, *counting) {
	t.Helper()
	ctx, q := context.Background(), st.Q()
	clock, service := &handClock{t: time.Now().Truncate(time.Second)}, &counting{got: map[string]int{}}
	now := clock.Now()
	s := New(Config{Store: st, Box: secret.NewBoxWithKey([32]byte{1}), People: everybody{}, Clock: clock, Subject: "mailto:a@example.test",
		Transport: service, Log: slog.New(slog.DiscardHandler)})
	for name := range s.queues {
		s.queues[name] = make(chan *job, room)
	}
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	must(t, err)
	for i := range people {
		id := fmt.Sprintf("u%03d", i)
		must(t, store.InsertUser(ctx, q, store.User{ID: id, Username: id, Name: id, Role: "member", Created: now.Add(-time.Hour)}))
		must(t, store.InsertSession(ctx, q, store.Session{ID: "s-" + id, UserID: id, Created: now, LastUsed: now}))
		must(t, s.Register(ctx, store.PushTarget{UserID: id, SessionID: "s-" + id, Kind: store.PushWeb, Address: "https://web.push.apple.com/" + id}, key.PublicKey().Bytes(), make([]byte, 16)))
	}
	a := store.Announcement{ID: announced, State: store.AnnouncementDraft, Kind: store.AnnouncementUrgent, Color: "red", Audience: "all", BarDays: 7, Lang: "en-US",
		Rev: 1, MadeBy: "u000", Created: now, Updated: now, Published: now, Conditions: "{}", Texts: map[string]store.AnnouncementText{"en-US": {Title: "T", Body: "B"}}}
	must(t, store.InsertAnnouncement(ctx, q, a))
	must(t, store.PublishAnnouncement(ctx, q, a))
	s.SetAnnouncements(func(context.Context) ([]*announce.Item, error) {
		return []*announce.Item{{ID: a.ID, Kind: a.Kind, Audience: a.Audience, Lang: a.Lang, Titles: map[string]string{"en-US": "T"}, Published: now, Conditions: &announce.Conditions{}}}, nil
	})
	return s, clock, service
}

func TestAnAnnouncementWaitsForAFullQueueAndMissesNobody(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const people = walkStep + 50
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, clock, service := crowded(t, st, people, 40)
		must(t, s.Announce(ctx, announced))
		must(t, s.Pass(ctx))
		_, first, err := store.PushingAnnouncement(ctx, st.Q())
		must(t, err)
		if first == "" {
			t.Fatal("the walk did not start")
		}
		// Nobody empties the queue: the walk stands still.
		for range 3 {
			clock.add(2 * time.Second)
			must(t, s.Pass(ctx))
		}
		if _, at, err := store.PushingAnnouncement(ctx, st.Q()); err != nil || at != first {
			t.Errorf("the walk went on to %q from %q: %v", at, first, err)
		}
		s.Start(ctx)
		s.Wait()
		for range 20 {
			clock.add(5 * time.Minute)
			must(t, s.Pass(ctx))
			s.Wait()
		}
		if len(service.got) != people {
			t.Errorf("%d of %d people were told", len(service.got), people)
		}
		for u, n := range service.got {
			if n != 1 {
				t.Errorf("%s was told %d times", u, n)
			}
		}
	})
}

// Also a notice whose service has no room keeps its time, across a restart as well.
func TestANoticeThatFindsNoRoomWaits(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, clock, service := crowded(t, st, 5, 2)
		for i := range 5 {
			must(t, store.NotifyUser(ctx, st.Q(), fmt.Sprintf("u%03d", i), store.NotifyPasswordSet, "x", map[string]any{}, clock.Now()))
		}
		clock.add(store.PushWait)
		must(t, s.Pass(ctx))
		var waiting int
		must(t, st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM notifications WHERE push_at > 0`).Scan(&waiting))
		if waiting != 3 {
			t.Errorf("%d rows have a time, want the 3 without room", waiting)
		}
		s.Start(ctx)
		s.Wait()
		for range 5 {
			clock.add(time.Minute)
			must(t, s.Pass(ctx))
			s.Wait()
		}
		for u, n := range service.got {
			if n != 1 {
				t.Errorf("%s was told %d times", u, n)
			}
		}
		if len(service.got) != 5 {
			t.Errorf("%d of 5 were told", len(service.got))
		}
	})
}

func TestEachServiceHasItsOwnQueue(t *testing.T) {
	t.Parallel()
	names := map[string]bool{}
	for _, n := range queueNames() {
		names[n] = true
	}
	seen := map[string]bool{}
	for _, to := range []store.PushTarget{{Kind: store.PushAPNs}, {Kind: store.PushAPNsSandbox}, {Kind: store.PushFCM},
		{Kind: store.PushWeb, Address: "https://fcm.googleapis.com/fcm/send/a"}, {Kind: store.PushWeb, Address: "https://updates.push.services.mozilla.com/wpush/v2/a"},
		{Kind: store.PushWeb, Address: "https://web.push.apple.com/a"}, {Kind: store.PushWeb, Address: "https://wns2-par02p.notify.windows.com/w/?token=x"}} {
		q := queueOf(to)
		if !names[q] || seen[q] {
			t.Errorf("%s %s: the queue %q", to.Kind, to.Address, q)
		}
		seen[q] = true
	}
	// Any name below Microsoft's is the one queue: an address cannot make another.
	if queueOf(store.PushTarget{Kind: store.PushWeb, Address: "https://other.notify.windows.com/x"}) != webSuffix {
		t.Error("a name of its own")
	}
}

// google answers for a token, and remembers with which key each was asked for.
type google struct {
	mu   sync.Mutex
	kids []string
}

func (g *google) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	answer := "{}"
	if r.URL.Host == "oauth2.googleapis.com" {
		form, _ := url.ParseQuery(string(b))
		head, _, _ := strings.Cut(form.Get("assertion"), ".")
		raw, _ := base64.RawURLEncoding.DecodeString(head)
		var h struct{ Kid string }
		_ = json.Unmarshal(raw, &h)
		g.mu.Lock()
		g.kids = append(g.kids, h.Kid)
		g.mu.Unlock()
		answer = `{"access_token":"of-` + h.Kid + `","token_type":"Bearer","expires_in":3600}`
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(answer)), Request: r}, nil
}

// A request that was on its way when a key was replaced leaves nothing for the new one.
func TestAReplacedKeyIsNotUsedAgain(t *testing.T) {
	t.Parallel()
	ctx, g := context.Background(), &google{}
	var s sender
	s.init(g, time.Now, "mailto:a@example.test")
	account := func(kid string) *fcmKey {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		must(t, err)
		b, err := x509.MarshalPKCS8PrivateKey(k)
		must(t, err)
		text, _ := json.Marshal(map[string]string{"type": "service_account", "project_id": "p", "client_email": "push@p.example", "private_key_id": kid,
			"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}))})
		c := &fcmKey{Account: string(text)}
		must(t, c.check())
		return c
	}
	before, after := account("old"), account("new")
	s.forget()
	s.sendFCM(ctx, before, "a", message{})
	s.sendFCM(ctx, after, "a", message{})
	if fmt.Sprint(g.kids) != "[old new]" {
		t.Errorf("tokens were asked for with %v", g.kids)
	}

	pair := func() *vapidKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		must(t, err)
		pub, err := k.PublicKey.Bytes()
		must(t, err)
		return &vapidKey{k, base64.RawURLEncoding.EncodeToString(pub)}
	}
	first, err := s.webToken(pair(), "https://web.push.apple.com")
	must(t, err)
	second, err := s.webToken(pair(), "https://web.push.apple.com")
	must(t, err)
	if first == second {
		t.Error("the token of the pair before is used with the new one")
	}
}
