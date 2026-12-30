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

// counting are the services: they take everything and count it by address, unless a host fails or hangs.
type counting struct {
	mu  sync.Mutex
	got map[string]int
	// fails are the hosts that answer 503, hangs those that answer only when their channel is closed.
	fails map[string]bool
	hangs map[string]chan struct{}
	// now is how many requests are on their way, most the highest that was.
	now, most int
}

func (c *counting) RoundTrip(r *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, r.Body)
	c.mu.Lock()
	hang := c.hangs[r.URL.Host]
	c.now++
	c.most = max(c.most, c.now)
	c.mu.Unlock()
	if hang != nil {
		<-hang
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now--
	status := 201
	if c.fails[r.URL.Host] {
		status = 503
	} else {
		c.got[r.URL.String()]++
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

// hang has the host answer nothing until the func it returns is called.
func (c *counting) hang(host string) func() {
	free := make(chan struct{})
	c.mu.Lock()
	c.hangs = map[string]chan struct{}{host: free}
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		c.hangs = nil
		c.mu.Unlock()
		close(free)
	})
}

func (c *counting) count(prefix string) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for u, k := range c.got {
		if strings.HasPrefix(u, prefix) {
			n += k
		}
	}
	return n
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

const (
	appleHost   = "https://web.push.apple.com/"
	googleHost  = "https://fcm.googleapis.com/fcm/send/"
	mozillaHost = "https://updates.push.services.mozilla.com/wpush/v2/"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const announced = "an_1"

// crowded is a sender with short queues that nobody empties yet, and browsers to reach.
func crowded(t *testing.T, st *store.Store, people, room int, hosts ...string) (*Service, *handClock, *counting) {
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
		must(t, s.Register(ctx, store.PushTarget{UserID: id, SessionID: "s-" + id, Kind: store.PushWeb, Address: append(hosts, appleHost)[i%max(len(hosts), 1)] + id}, key.PublicKey().Bytes(), make([]byte, 16)))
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

// notifyAll tells everybody of one notice; those whose number is not of the host are left out.
func notifyAll(t *testing.T, st *store.Store, people, hosts, host int, now time.Time) {
	t.Helper()
	for i := host; i < people; i += hosts {
		must(t, store.NotifyUser(context.Background(), st.Q(), fmt.Sprintf("u%03d", i), store.NotifyPasswordSet, "x", map[string]any{}, now))
	}
}

func TestAnAnnouncementReachesTheOthersWhileAServiceHangs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const people, each = 120, 40
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, clock, service := crowded(t, st, people, 40, mozillaHost, appleHost, googleHost)
		free := service.hang("updates.push.services.mozilla.com")
		defer free()
		s.Start(ctx)
		notifyAll(t, st, people, 3, 0, clock.Now())
		clock.add(store.PushWait)
		must(t, s.Pass(ctx))
		must(t, s.Announce(ctx, announced))
		must(t, s.Pass(ctx))
		until(t, "Mozilla's service hangs, and the announcement does not reach the others", func() bool {
			return service.count(appleHost) == each && service.count(googleHost) == each
		})
		// Nor does it fill what is left of the queue: a notice of one person has room.
		for range 3 {
			clock.add(2 * time.Second)
			must(t, s.Pass(ctx))
		}
		if n := service.count(mozillaHost); n != 0 {
			t.Errorf("%d reached a service that hangs", n)
		}
		free()
		for range 20 {
			s.Wait()
			clock.add(time.Minute)
			must(t, s.Pass(ctx))
		}
		s.Wait()
		for u, n := range service.got {
			want := 1
			if strings.HasPrefix(u, mozillaHost) {
				want = 2 // the notice and the announcement
			}
			if n != want {
				t.Errorf("%s was told %d times, want %d", u, n, want)
			}
		}
		if len(service.got) != people {
			t.Errorf("%d of %d people were told", len(service.got), people)
		}
	})
}

func TestWhatAnAnnouncementDoesNotReachInTimeIsCounted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		// More than one step of the walk, a third for each service; nobody empties a queue.
		const people = 3 * (walkStep/2 + 10)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, clock, service := crowded(t, st, people, 40, mozillaHost, appleHost, googleHost)
		must(t, s.Announce(ctx, announced))
		must(t, s.Pass(ctx))
		clock.add(MaxAge + time.Minute)
		s.Start(ctx)
		for range 10 {
			must(t, s.Pass(ctx))
			s.Wait()
			clock.add(time.Minute)
		}
		if len(service.got) != 0 || s.Missed() != people {
			t.Errorf("%d told a day late, %d of %d counted", len(service.got), s.Missed(), people)
		}
		if v, err := s.Settings(ctx); err != nil || v.Missed != people {
			t.Errorf("the administration is told of %d: %v", v.Missed, err)
		}
		s.mu.Lock()
		if len(s.behind) != 0 {
			t.Errorf("still kept: %v", s.behind)
		}
		s.mu.Unlock()
	})
}

func TestAServiceThatFailsForMinutesIsAskedByOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const people = 20
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, clock, service := crowded(t, st, people, 40)
		service.fails = map[string]bool{"web.push.apple.com": true}
		s.Start(ctx)
		notifyAll(t, st, people, people, 0, clock.Now())
		for range 12 {
			clock.add(time.Minute)
			must(t, s.Pass(ctx))
			s.Wait()
		}
		service.mu.Lock()
		service.fails, service.most = nil, 0
		service.mu.Unlock()
		free := service.hang("web.push.apple.com")
		defer free()
		notifyAll(t, st, people, 1, 0, clock.Now())
		clock.add(store.PushWait)
		must(t, s.Pass(ctx))
		time.Sleep(300 * time.Millisecond)
		service.mu.Lock()
		if service.most != 1 {
			t.Errorf("%d ask a service that has failed for minutes", service.most)
		}
		service.mu.Unlock()
		free()
		s.Wait()
		if n := service.count(appleHost); n < people {
			t.Errorf("%d of %d arrived when it answered again", n, people)
		}
		// It answers: all ask it again.
		free = service.hang("web.push.apple.com")
		defer free()
		notifyAll(t, st, people, 1, 0, clock.Now())
		clock.add(store.PushWait)
		must(t, s.Pass(ctx))
		until(t, "not all workers ask it again", func() bool {
			service.mu.Lock()
			defer service.mu.Unlock()
			return service.now == workers
		})
	})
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
		// Nobody empties the queue: it takes no more than has room beside the notices of single people.
		for range 3 {
			clock.add(2 * time.Second)
			must(t, s.Pass(ctx))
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
