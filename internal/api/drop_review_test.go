package api_test

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
)

// The review of the drop area: what the stream says and when it ends, the guard of a full disk, the move to the inbox
// that two requests make at once or that fails half way, and the expiry read under the person's lock.

type sseEvent struct{ name, data string }

// dropStream opens the person's stream and reads its events on a channel that closes when the stream ends.
func dropStream(t *testing.T, a *acc, c *client) (<-chan sseEvent, func()) {
	t.Helper()
	srv := httptest.NewServer(a.h)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/drop/events", nil)
	req.Host = strings.TrimPrefix(strings.TrimPrefix(a.public, "https://"), "http://")
	for _, ck := range c.cookies {
		req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("the stream answered %d", resp.StatusCode)
	}
	out := make(chan sseEvent, 64)
	go func() {
		defer close(out)
		r := bufio.NewReader(resp.Body)
		var ev, data string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "event: "):
				ev = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			case line == "" && ev != "":
				out <- sseEvent{ev, data}
				ev, data = "", ""
			}
		}
	}()
	return out, func() { cancel(); resp.Body.Close(); srv.Close() }
}

// waitEvent reads until the stream says the event; it fails when the stream ends or says nothing in time.
func waitEvent(t *testing.T, ch <-chan sseEvent, name string) sseEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("the stream ended before %q", name)
			}
			if ev.name == name {
				return ev
			}
		case <-timeout:
			t.Fatalf("no %q event", name)
		}
	}
}

// waitEnd waits for the stream to end, and returns what it said on the way.
func waitEnd(t *testing.T, ch <-chan sseEvent, within time.Duration) []string {
	t.Helper()
	var said []string
	timeout := time.After(within)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return said
			}
			said = append(said, ev.name)
		case <-timeout:
			t.Fatalf("the stream did not end (it said %v)", said)
		}
	}
}

func inboxPages(t *testing.T, c *client, space string) int {
	t.Helper()
	return len(c.do("GET", "/api/spaces/"+space+"/pages", nil).want(t, 200, "").body["items"].([]any))
}

func TestDropUploadsAndMovesOfFilesAreRefusedInTheCriticalBandAndTextIsNot(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		root.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		space := root.personalSpace()
		file := dropFile(root, "photo.png", pngBytes).want(t, 201, "").body
		kept := dropKeyedFile(root, "kept", []byte("kept")).want(t, 201, "").body
		text := dropText(t, root, "a note")
		fill(t, a, space, pressureGiB*97/100)
		if !a.mgr.Critical() {
			t.Fatal("the server is not in the critical band")
		}
		pages := inboxPages(t, root, space)
		refused := func(r result) {
			t.Helper()
			if r.code != 503 || r.body["error"] != "temporarily_unavailable" || r.body["action"] != "upload_attachment" {
				t.Fatalf("%d %s", r.code, r.raw)
			}
		}
		refused(dropFile(root, "more.png", pngBytes))
		refused(dropKeyedFile(root, "new", pngBytes))
		// A file that is there already takes no room.
		if got := dropKeyedFile(root, "kept", []byte("kept")).want(t, 200, "").body; got["id"] != kept["id"] {
			t.Fatalf("%v", got)
		}
		refused(root.do("POST", "/api/drop/"+file["id"].(string)+"/inbox", nil))
		if inboxPages(t, root, space) != pages || len(dropIDs(dropList(t, root, ""))) != 3 || len(dropFiles(t, a)) != 2 {
			t.Fatal("a refusal changed something")
		}
		// Text and links are text saves: never refused, and a text moves to the inbox.
		dropText(t, root, "another note")
		root.do("POST", "/api/drop", map[string]any{"kind": "link", "url": "https://example.org/"}).want(t, 201, "")
		root.do("POST", "/api/drop/"+text["id"].(string)+"/inbox", nil).want(t, 200, "")
		// It lifts with the pressure.
		fill(t, a, space, pressureGiB*84/100)
		root.do("POST", "/api/drop/"+file["id"].(string)+"/inbox", nil).want(t, 200, "")
		dropFile(root, "more.png", pngBytes).want(t, 201, "")
	})
}

func TestTwoMovesOfOneItemToTheInboxMakeOnePage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		space := c.personalSpace()
		fl := dropFile(c, "photo.png", pngBytes).want(t, 201, "").body
		before := inboxPages(t, c, space)
		var first atomic.Bool
		reached := make(chan struct{})
		defer api.SetDropHook(mustUserID(t, a, "kazuha"), func(point string) error {
			// The first mover waits where it has made the page and not yet linked its file.
			if point == "body" && first.CompareAndSwap(false, true) {
				close(reached)
				time.Sleep(400 * time.Millisecond)
			}
			return nil
		})()
		var wg sync.WaitGroup
		var mu sync.Mutex
		var codes []int
		move := func() {
			defer wg.Done()
			r := c.do("POST", "/api/drop/"+fl["id"].(string)+"/inbox", nil)
			mu.Lock()
			codes = append(codes, r.code)
			mu.Unlock()
		}
		wg.Add(2)
		go move()
		<-reached
		go move()
		wg.Wait()
		sort.Ints(codes)
		if len(codes) != 2 || codes[0] != 200 || codes[1] != 404 {
			t.Fatalf("the two moves answered %v, want one 200 and one 404", codes)
		}
		if after := inboxPages(t, c, space); after != before+1 {
			t.Fatalf("%d pages were made", after-before)
		}
		if len(dropIDs(dropList(t, c, ""))) != 0 {
			t.Fatal("the item is still there")
		}
	})
}

func TestAMoveThatFailsAfterTheFileIsStoredLeavesNoPageAndItsRetryMakesOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		space := c.personalSpace()
		fl := dropFile(c, "photo.png", pngBytes).want(t, 201, "").body
		before := inboxPages(t, c, space)
		undo := api.SetDropHook(mustUserID(t, a, "kazuha"), func(point string) error {
			if point == "body" {
				return errors.New("the third commit failed")
			}
			return nil
		})
		c.do("POST", "/api/drop/"+fl["id"].(string)+"/inbox", nil).want(t, 500, "")
		if after := inboxPages(t, c, space); after != before {
			t.Fatalf("a page was left behind: %d -> %d", before, after)
		}
		if len(dropIDs(dropList(t, c, ""))) != 1 || len(dropFiles(t, a)) != 1 {
			t.Fatal("the item or its file went")
		}
		undo()
		c.do("POST", "/api/drop/"+fl["id"].(string)+"/inbox", nil).want(t, 200, "")
		if after := inboxPages(t, c, space); after != before+1 {
			t.Fatalf("the retry made %d pages", after-before)
		}
	})
}

func TestUnpinningReadsTheExpiryUnderTheLockOfTheChangeOfExpiry(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		it := dropText(t, c, "kept")
		id := it["id"].(string)
		c.do("PATCH", "/api/drop/"+id, map[string]any{"pinned": true}).want(t, 200, "")
		reached, release := make(chan struct{}), make(chan struct{})
		defer api.SetDropHook(mustUserID(t, a, "kazuha"), func(point string) error {
			// The unpin has read the choice (7 days) and is about to write.
			if point == "unpin" {
				close(reached)
				<-release
			}
			return nil
		})()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.do("PATCH", "/api/drop/"+id, map[string]any{"pinned": false}).want(t, 200, "")
		}()
		<-reached
		go func() {
			defer wg.Done()
			c.do("PUT", "/api/drop/expiry", map[string]any{"days": 1}).want(t, 200, "")
		}()
		time.Sleep(300 * time.Millisecond) // the change of the choice runs, or waits for the lock of the unpin
		close(release)
		wg.Wait()
		got := dropList(t, c, "").body["items"].([]any)[0].(map[string]any)["expires"].(string)
		want := a.clock.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		if got != want {
			t.Fatalf("the item expires %s; the choice is one day, so %s", got, want)
		}
	})
}

func TestAnUnpinnedItemKeepsItsFreshStartWhenTheExpiryIsShortened(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		day := 24 * time.Hour
		it := dropText(t, c, "kept")
		id := it["id"].(string)
		c.do("PATCH", "/api/drop/"+id, map[string]any{"pinned": true}).want(t, 200, "")
		a.clock.Advance(3 * day)
		c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		unpinned := a.clock.Now()
		c.do("PATCH", "/api/drop/"+id, map[string]any{"pinned": false}).want(t, 200, "")
		c.do("PUT", "/api/drop/expiry", map[string]any{"days": 1}).want(t, 200, "")
		// One day from the unpinning, not from the day it was made (which is past).
		l := dropList(t, c, "").body["items"].([]any)
		if len(l) != 1 || l[0].(map[string]any)["expires"] != unpinned.Add(day).UTC().Format(time.RFC3339) {
			t.Fatalf("%v", l)
		}
	})
}

func TestTheStreamHearsOfAChangeOfExpiryTheSweepAndTheClearingThatMakesRoom(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		c := a.addUser("tang", pw, "member")
		other := a.addUser("lin", pw, "member")
		root.putSetting("drop.maxBytes", 10).want(t, 200, "")
		mine, stop := dropStream(t, a, c)
		defer stop()
		theirs, stopTheirs := dropStream(t, a, other)
		defer stopTheirs()
		c.do("PUT", "/api/drop/expiry", map[string]any{"days": 30}).want(t, 200, "")
		waitEvent(t, mine, "resync")
		// The sweep tells the people whose items it deleted.
		dropText(t, c, "one")
		waitEvent(t, mine, "added")
		a.clock.Advance(31 * 24 * time.Hour)
		if err := a.mgr.SweepDrop(context.Background()); err != nil {
			t.Fatal(err)
		}
		waitEvent(t, mine, "resync")
		// A person who made room by clearing their expired items hears of it.
		c.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": pw}).want(t, 200, "")
		dropText(t, c, "123456")
		waitEvent(t, mine, "added")
		a.clock.Advance(31 * 24 * time.Hour)
		c.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": pw}).want(t, 200, "")
		dropText(t, c, "654321")
		waitEvent(t, mine, "resync")
		// Nobody else's stream heard any of it.
		select {
		case ev := <-theirs:
			t.Fatalf("another person's stream heard %v", ev)
		case <-time.After(100 * time.Millisecond):
		}
	})
}

func TestAStreamEndsWhenItsSessionIsRevokedOrItsPersonIsDisabled(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.DropRecheck = 50 * time.Millisecond }}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		c := a.addUser("tang", pw, "member")
		d := a.addUser("lin", pw, "member")
		revoked, stop := dropStream(t, a, c)
		defer stop()
		disabled, stopDisabled := dropStream(t, a, d)
		defer stopDisabled()
		still, stopStill := dropStream(t, a, root)
		defer stopStill()
		c.do("POST", "/api/logout", nil).want(t, 204, "")
		root.do("PATCH", "/api/users/"+mustUserID(t, a, "lin"), map[string]any{"disabled": true}).want(t, 200, "")
		waitEnd(t, revoked, 5*time.Second)
		waitEnd(t, disabled, 5*time.Second)
		// A person who is signed in keeps theirs.
		dropText(t, root, "still here")
		waitEvent(t, still, "added")
	})
}

func TestAStreamThatTheServerEvictsIsToldSoBeforeItEnds(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		var streams []<-chan sseEvent
		for i := 0; i < 8; i++ {
			s, stop := dropStream(t, a, c)
			defer stop()
			streams = append(streams, s)
		}
		// The ninth pushes the oldest out: it says "evicted", then ends; the others go on.
		_, stop := dropStream(t, a, c)
		defer stop()
		waitEvent(t, streams[0], "evicted")
		waitEnd(t, streams[0], 5*time.Second)
		dropText(t, c, "x")
		waitEvent(t, streams[1], "added")
	})
}

func TestAddingReadsTheExpiryUnderTheLockOfTheChangeOfExpiry(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		c.do("PUT", "/api/drop/expiry", map[string]any{"days": 7}).want(t, 200, "")
		reached, release := make(chan struct{}), make(chan struct{})
		defer api.SetDropHook(mustUserID(t, a, "kazuha"), func(point string) error {
			// The addition has read the choice (7 days) and is about to write.
			if point == "add" {
				close(reached)
				<-release
			}
			return nil
		})()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.do("POST", "/api/drop", map[string]any{"kind": "text", "text": "new"}).want(t, 201, "")
		}()
		<-reached
		go func() {
			defer wg.Done()
			c.do("PUT", "/api/drop/expiry", map[string]any{"days": 1}).want(t, 200, "")
		}()
		time.Sleep(300 * time.Millisecond) // the change of the choice runs, or waits for the lock of the addition
		close(release)
		wg.Wait()
		got := dropList(t, c, "").body["items"].([]any)[0].(map[string]any)["expires"].(string)
		want := a.clock.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
		if got != want {
			t.Fatalf("the item expires %s; the choice is one day, so %s", got, want)
		}
	})
}
