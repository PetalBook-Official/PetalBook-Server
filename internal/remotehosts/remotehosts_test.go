package remotehosts_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/remotehosts"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

var ctx = context.Background()

func TestAHostIsNamedByItsHostAndItsPortWhenItIsNotTheSchemes(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://github.com/o/r.git":            "github.com",
		"https://GitHub.com:443/o/r.git":        "github.com",
		"https://github.com./o/r":               "github.com",
		"https://git.example.org:8443/o/r.git":  "git.example.org:8443",
		"http://127.0.0.1:3000/o/r.git":         "127.0.0.1:3000",
		"http://127.0.0.1:80/o/r.git":           "127.0.0.1",
		"ssh://git@git.example.org:2222/o/r":    "git.example.org:2222",
		"ssh://git@git.example.org/o/r":         "git.example.org",
		"git@github.com:o/r.git":                "github.com",
		"https://[::1]:8443/o/r":                "[::1]:8443",
		"https://bücher.example/o/r":            "xn--bcher-kva.example",
		"file:///srv/remotes/a.git":             "file:///srv/remotes/a.git",
		"/srv/remotes/a.git":                    "file:///srv/remotes/a.git",
		"":                                      "",
		"nothing":                               "",
		"https://":                              "",
		"https://user:pw@github.com/o/r.git":    "github.com",
		"https://github.com:8443/o/r.git?x=1#y": "github.com:8443",
	} {
		if got := remotehosts.Key(in); got != want {
			t.Errorf("Key(%q) = %q, want %q", in, got, want)
		}
	}
	if got := remotehosts.ProviderKey("http", "127.0.0.1:3000"); got != "127.0.0.1:3000" {
		t.Errorf("%q", got)
	}
	if got := remotehosts.ProviderKey("", "gitlab.com"); got != "gitlab.com" {
		t.Errorf("%q", got)
	}
}

func TestAHostIsAskedOnceWhateverAsksAtTheSameTime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		book := remotehosts.Of(st)
		now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		var asked atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				h, err := book.Probe(ctx, "git.example.org", now, false, func(context.Context) (string, error) {
					asked.Add(1)
					time.Sleep(20 * time.Millisecond)
					return remotehosts.Yes, nil
				})
				if err != nil || h.Partial != remotehosts.Yes {
					t.Errorf("%+v %v", h, err)
				}
			}()
		}
		wg.Wait()
		if asked.Load() != 1 {
			t.Fatalf("the host was asked %d times", asked.Load())
		}
		// The answer is in the database, and a fresh book (a server that restarted) reads it.
		rows, err := store.ListRemoteHosts(ctx, st.Q())
		if err != nil || len(rows) != 1 || rows[0].Host != "git.example.org" || rows[0].Partial != "yes" || !rows[0].Checked.Equal(now) {
			t.Fatalf("%+v %v", rows, err)
		}
	})
}

func TestAHostThatCouldNotBeAskedLeavesNothingAndAnUnknownIsAskedAgainTheNextDay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		book := remotehosts.Of(st)
		now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		if _, err := book.Probe(ctx, "h", now, false, func(context.Context) (string, error) { return "", errors.New("offline") }); err == nil {
			t.Fatal("the failure was swallowed")
		}
		if _, ok := book.Get(ctx, "h"); ok {
			t.Fatal("a host that was not reached has an answer")
		}
		n := 0
		ask := func(answer string) func(context.Context) (string, error) {
			return func(context.Context) (string, error) { n++; return answer, nil }
		}
		book.Probe(ctx, "h", now, false, ask(remotehosts.Unknown))
		book.Probe(ctx, "h", now.Add(time.Hour), false, ask(remotehosts.Yes))
		if n != 1 {
			t.Fatalf("an unknown was asked again within a day (%d)", n)
		}
		h, _ := book.Probe(ctx, "h", now.Add(25*time.Hour), false, ask(remotehosts.Yes))
		if n != 2 || h.Partial != remotehosts.Yes {
			t.Fatalf("%d %+v", n, h)
		}
		// A yes is believed for a month; the monthly check forces it.
		book.Probe(ctx, "h", now.Add(40*24*time.Hour), false, ask(remotehosts.No))
		if n != 2 {
			t.Fatal("a yes was asked again by a connection")
		}
		if due, ok := book.Due(ctx, now.Add(40*24*time.Hour)); !ok || due.Host != "h" {
			t.Fatalf("%+v %v", due, ok)
		}
		if _, ok := book.Due(ctx, now.Add(26*time.Hour+29*24*time.Hour)); ok {
			t.Fatal("due before a month")
		}
		h, _ = book.Probe(ctx, "h", now.Add(40*24*time.Hour), true, ask(remotehosts.No))
		if n != 3 || h.Partial != remotehosts.No {
			t.Fatalf("%d %+v", n, h)
		}
	})
}
