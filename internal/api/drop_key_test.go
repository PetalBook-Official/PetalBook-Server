package api_test

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// The client's own name for what it sends to the drop area (Core's docs/api.md, "Drop area"): a repeat with the same
// key answers the item that is there and stores nothing twice.

func dropKeyed(c *client, key, text string) result {
	return c.do("POST", "/api/drop", map[string]any{"kind": "text", "text": text, "key": key})
}

func dropKeyedFile(c *client, key string, data []byte) result {
	return c.do("POST", "/api/drop/files?name=a.bin&key="+key, string(data), "Content-Type", "application/octet-stream")
}

func TestADropItemWithAKeyIsMadeOnceAlsoAfterARestart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		first := dropKeyed(c, "k-text", "one").want(t, 201, "").body
		file := dropKeyedFile(c, "k-file", []byte("bytes")).want(t, 201, "").body
		if first["key"] != "k-text" || file["key"] != "k-file" {
			t.Fatalf("%v %v", first, file)
		}
		if _, has := dropText(t, c, "no key")["key"]; has {
			t.Fatal("an item without a key has one")
		}
		for i := 0; i < 2; i++ {
			// Whatever the body: another text, a kind that is none, another file.
			if got := dropKeyed(c, "k-text", "two").want(t, 200, "").body; got["id"] != first["id"] || got["text"] != "one" {
				t.Fatalf("%v", got)
			}
			c.do("POST", "/api/drop", map[string]any{"kind": "other", "key": "k-text"}).want(t, 200, "")
			if got := dropKeyedFile(c, "k-file", []byte("other bytes")).want(t, 200, "").body; got["id"] != file["id"] || got["bytes"] != float64(5) {
				t.Fatalf("%v", got)
			}
			// A key is of the item, whichever way it is sent again.
			if got := dropKeyed(c, "k-file", "x").want(t, 200, "").body; got["id"] != file["id"] {
				t.Fatalf("%v", got)
			}
			if got := dropKeyedFile(c, "k-text", []byte("x")).want(t, 200, "").body; got["id"] != first["id"] {
				t.Fatalf("%v", got)
			}
			a.restart(t)
		}
		if n := len(dropIDs(dropList(t, c, ""))); n != 3 {
			t.Fatalf("%d items", n)
		}
		if f := dropFiles(t, a); len(f) != 1 || f[0] != file["id"] {
			t.Fatalf("files: %v", f)
		}
	})
}

func TestARepeatedDropKeyAsksNoRoomAndIsToldToNobody(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		c := a.addUser("tang", pw, "member")
		file := dropKeyedFile(c, "k", bytes.Repeat([]byte{'a'}, 100)).want(t, 201, "").body
		root.putSetting("drop.maxBytes", 100).want(t, 200, "")
		root.putSetting("drop.maxFileBytes", 50).want(t, 200, "")
		ch, stop := dropStream(t, a, c)
		defer stop()
		// The drop area is full and the file larger than a file may be now: the repeat is still the item.
		for _, n := range []int{100, 5000} {
			if got := dropKeyedFile(c, "k", bytes.Repeat([]byte{'a'}, n)).want(t, 200, "").body; got["id"] != file["id"] {
				t.Fatalf("%v", got)
			}
		}
		req := httptest.NewRequest("POST", "/api/drop/files?name=a.bin&key=k", io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{'a'}, 5000))))
		req.ContentLength = -1
		if rr := dropDo(a, c, req); rr.Code != 200 {
			t.Fatalf("%d %s", rr.Code, rr.Body.String())
		}
		dropKeyed(c, "k", "x").want(t, 200, "")
		dropKeyed(c, "new", "x").want(t, 413, "drop_quota_exceeded")
		select {
		case e := <-ch:
			t.Fatalf("a repeat told the stream: %+v", e)
		case <-time.After(100 * time.Millisecond):
		}
		// The count is taken once.
		u := dropList(t, c, "").body["usage"].(map[string]any)
		if u["items"] != float64(1) || u["bytes"] != float64(100) {
			t.Fatalf("%v", u)
		}
		if f := dropFiles(t, a); len(f) != 1 {
			t.Fatalf("files: %v", f)
		}
		// At the most items a person may hold.
		uid := mustUserID(t, a, "tang")
		root.putSetting("drop.maxBytes", 1<<30).want(t, 200, "")
		for i := 0; i < store.DropMaxItems-1; i++ {
			it := store.DropItem{ID: store.NewDropID(a.clock.Now().Add(time.Duration(i) * time.Millisecond)), UserID: uid, Kind: "text", Text: "x", Bytes: 1, Created: a.clock.Now()}
			if err := store.AddDropItem(context.Background(), a.st.Q(), it, 1<<30); err != nil {
				t.Fatal(err)
			}
		}
		dropKeyed(c, "new", "x").want(t, 409, "drop_full")
		dropKeyed(c, "k", "x").want(t, 200, "")
		dropKeyedFile(c, "k", []byte("x")).want(t, 200, "")
	})
}

func TestADropKeyIsThePersonsOwn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		tang := a.addUser("tang", pw, "member")
		mine := dropKeyed(root, "same", "kazuha's").want(t, 201, "").body
		theirs := dropKeyed(tang, "same", "tang's").want(t, 201, "").body
		if mine["id"] == theirs["id"] || theirs["text"] != "tang's" {
			t.Fatalf("%v %v", mine, theirs)
		}
		dropKeyed(root, "only-mine", "secret").want(t, 201, "")
		if got := dropIDs(dropList(t, tang, "?keys=same,only-mine")); len(got) != 1 || got[0] != theirs["id"] {
			t.Fatalf("%v", got)
		}
		if got := dropIDs(dropList(t, root, "?keys=same")); len(got) != 1 || got[0] != mine["id"] {
			t.Fatalf("%v", got)
		}
	})
}

func TestDropByKeysAnswersOnlyThose(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		one := dropKeyed(c, "one", "1").want(t, 201, "").body
		a.clock.Advance(time.Second)
		two := dropKeyed(c, "two", "2").want(t, 201, "").body
		dropKeyed(c, "three", "3").want(t, 201, "")
		dropText(t, c, "none")
		l := dropList(t, c, "?keys=one,two,nothing,one")
		if got := strings.Join(dropIDs(l), ","); got != two["id"].(string)+","+one["id"].(string) || l.body["next"] != nil || l.body["expiryDays"] != float64(7) {
			t.Fatalf("%s", l.raw)
		}
		if got := dropIDs(dropList(t, c, "?keys=nothing")); len(got) != 0 {
			t.Fatalf("%v", got)
		}
		many := strings.TrimSuffix(strings.Repeat("one,", 25), ",")
		dropList(t, c, "?keys="+many)
		long := strings.Repeat("k", 80)
		for _, bad := range []string{"?keys=", "?keys=one,", "?keys=ONE", "?keys=a%20b", "?keys=" + long + "k", "?keys=" + many + ",one", "?keys=one&keys=two", "?keys=one&cursor=0:x", "?keys=one&cursor="} {
			c.do("GET", "/api/drop"+bad, nil).want(t, 400, "invalid")
		}
		dropKeyed(c, long, "x").want(t, 201, "")
		dropKeyed(c, "a-0-z", "x").want(t, 201, "")
		for _, bad := range []string{"", long + "k", "UPPER", "a b", "a_b", "a,b", "é", "a\x00"} {
			dropKeyed(c, bad, "x").want(t, 400, "invalid")
		}
		for _, bad := range []string{"", long + "k", "A", "a_b", "%C3%A9", "a&key=b"} {
			dropKeyedFile(c, bad, []byte("x")).want(t, 400, "invalid")
		}
		if f := dropFiles(t, a); len(f) != 0 {
			t.Fatalf("files: %v", f)
		}
	})
}

func TestADropKeyIsFreeAgainWhenItsItemIsGone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		first := dropKeyedFile(c, "k", []byte("one")).want(t, 201, "").body
		c.do("DELETE", "/api/drop/"+first["id"].(string), nil).want(t, 204, "")
		second := dropKeyedFile(c, "k", []byte("two")).want(t, 201, "").body
		if second["id"] == first["id"] {
			t.Fatal("the deleted item came back")
		}
		// Expired and not swept yet: not found by its key, and made anew, its file gone.
		a.clock.Advance(8 * 24 * time.Hour)
		c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		if got := dropIDs(dropList(t, c, "?keys=k")); len(got) != 0 {
			t.Fatalf("%v", got)
		}
		third := dropKeyedFile(c, "k", []byte("three")).want(t, 201, "").body
		if third["id"] == second["id"] {
			t.Fatalf("%v", third)
		}
		if f := dropFiles(t, a); len(f) != 1 || f[0] != third["id"] {
			t.Fatalf("files: %v", f)
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM drop_items`); n != 1 {
			t.Fatalf("%d rows", n)
		}
	})
}

func TestADropKeySentTwiceAtOnceMakesOneItem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		for _, send := range []func() result{
			func() result { return dropKeyed(c, "text", "x") },
			func() result { return dropKeyedFile(c, "file", []byte("x")) },
		} {
			// Four, as many uploads as one person has running at once.
			codes := make([]int, 4)
			ids := make([]any, 4)
			var wg sync.WaitGroup
			for i := range codes {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r := send()
					codes[i], ids[i] = r.code, r.body["id"]
				}()
			}
			wg.Wait()
			made := 0
			for i, code := range codes {
				if code == 201 {
					made++
				} else if code != 200 {
					t.Fatalf("%v", codes)
				}
				if ids[i] != ids[0] {
					t.Fatalf("%v", ids)
				}
			}
			if made != 1 {
				t.Fatalf("%v", codes)
			}
		}
		if n := len(dropIDs(dropList(t, c, ""))); n != 2 {
			t.Fatalf("%d", n)
		}
		if f := dropFiles(t, a); len(f) != 1 {
			t.Fatalf("files: %v", f)
		}
	})
}

// The same file is sent again while the first request still brings its bytes: whichever is done first makes the item,
// the other answers it and keeps nothing. A full drop area does not turn the late one away.
func TestADropKeyOfAFileStillUploading(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		c.putSetting("drop.maxBytes", 10).want(t, 200, "")
		pr, pipe := io.Pipe()
		req := httptest.NewRequest("POST", "/api/drop/files?name=a.bin&key=k", pr)
		req.ContentLength = -1
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- dropDo(a, c, req) }()
		// Returns once the handler reads it: the key was looked up and nothing was there.
		if _, err := pipe.Write([]byte("01234")); err != nil {
			t.Fatal(err)
		}
		second := dropKeyedFile(c, "k", []byte("0123456789")).want(t, 201, "").body
		if _, err := pipe.Write([]byte("56789")); err != nil {
			t.Fatal(err)
		}
		pipe.Close()
		rr := <-done
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), second["id"].(string)) {
			t.Fatalf("%d %s", rr.Code, rr.Body.String())
		}
		if f := dropFiles(t, a); len(f) != 1 || f[0] != second["id"] {
			t.Fatalf("files: %v", f)
		}
	})
}
