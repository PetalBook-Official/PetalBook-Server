package space

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func pinIDs(t *testing.T, s *Space, folder string) []string {
	t.Helper()
	ids, _ := s.FolderPins(folder)
	return ids
}

func commitCount(t *testing.T, s *Space) string {
	t.Helper()
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	return git(t, s.Root(), "rev-list", "--count", "HEAD")
}

// pinScene makes three pages in 文案 and one outside it.
func pinScene(t *testing.T, s *Space) (a, b, c, out *Page) {
	t.Helper()
	a = mustCreate(t, s, "文案", meta("title", "A"), "a\n")
	b = mustCreate(t, s, "文案", meta("title", "B"), "b\n")
	c = mustCreate(t, s, "文案", meta("title", "C"), "c\n")
	out = mustCreate(t, s, "别处", meta("title", "O"), "o\n")
	return
}

func TestPinUnpinAndOrderAreOneCommitEach(t *testing.T) {
	t.Parallel()
	s := open(t)
	a, b, c, _ := pinScene(t, s)
	n := commitCount(t, s)
	next := func(what string) {
		t.Helper()
		m := commitCount(t, s)
		if m == n {
			t.Fatalf("%s: nothing was committed", what)
		}
		if got := git(t, s.Root(), "diff", "--name-only", "HEAD~1", "HEAD"); strings.TrimSpace(got) != ".petalbook/space.yml" {
			t.Fatalf("%s: the commit holds %q", what, got)
		}
		n = m
	}
	if _, err := s.PinPage(Author{}, "文案", a.ID, ""); err != nil {
		t.Fatal(err)
	}
	next("pin a")
	if _, err := s.PinPage(Author{}, "文案", b.ID, ""); err != nil {
		t.Fatal(err)
	}
	next("pin b")
	// before puts the page ahead of one that is pinned.
	list, err := s.PinPage(Author{}, "文案", c.ID, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	next("pin c before b")
	if want := []string{a.ID, c.ID, b.ID}; !reflect.DeepEqual(list.Pins, want) {
		t.Fatalf("pins = %v, want %v", list.Pins, want)
	}
	if got := pinIDs(t, s, "文案"); !reflect.DeepEqual(got, list.Pins) {
		t.Fatalf("read back %v", got)
	}
	list, err = s.OrderPins(Author{}, "文案", list.Rev, []string{b.ID, a.ID, c.ID})
	if err != nil {
		t.Fatal(err)
	}
	next("order")
	if want := []string{b.ID, a.ID, c.ID}; !reflect.DeepEqual(list.Pins, want) {
		t.Fatalf("pins = %v", list.Pins)
	}
	list, err = s.UnpinPage(Author{}, "文案", a.ID)
	if err != nil {
		t.Fatal(err)
	}
	next("unpin")
	if want := []string{b.ID, c.ID}; !reflect.DeepEqual(list.Pins, want) {
		t.Fatalf("pins = %v", list.Pins)
	}
	// Block style, one id a line: an outside edit merges line by line.
	yml := readDisk(t, s, ".petalbook/space.yml")
	if !strings.Contains(yml, "pins:\n      - "+b.ID+"\n      - "+c.ID+"\n") {
		t.Fatalf("not written as a block list:\n%s", yml)
	}
}

func TestPinAndUnpinAreIdempotentAndWriteNothingTheSecondTime(t *testing.T) {
	t.Parallel()
	s := open(t)
	a, _, _, _ := pinScene(t, s)
	if _, err := s.PinPage(Author{}, "文案", a.ID, ""); err != nil {
		t.Fatal(err)
	}
	n := commitCount(t, s)
	if _, err := s.PinPage(Author{}, "文案", a.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UnpinPage(Author{}, "文案", "ZZZZZZZZZZ"); err != nil {
		t.Fatal(err)
	}
	if m := commitCount(t, s); m != n {
		t.Fatal("a repeat made a commit")
	}
	if _, err := s.UnpinPage(Author{}, "文案", a.ID); err != nil {
		t.Fatal(err)
	}
	if got := pinIDs(t, s, "文案"); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	if yml := readDisk(t, s, ".petalbook/space.yml"); strings.Contains(yml, "pins") || strings.Contains(yml, "文案") {
		t.Fatalf("the empty entry is left:\n%s", yml)
	}
}

func TestOnlyAPageOfTheFolderCanBePinned(t *testing.T) {
	t.Parallel()
	s := open(t)
	_, _, _, out := pinScene(t, s)
	var inv *InvalidError
	if _, err := s.PinPage(Author{}, "文案", out.ID, ""); !errors.As(err, &inv) {
		t.Fatalf("a page of another folder: %v", err)
	}
	if _, err := s.PinPage(Author{}, "文案", "not-an-id", ""); !errors.As(err, &inv) {
		t.Fatalf("a bad id: %v", err)
	}
	if _, err := s.PinPage(Author{}, "文案", "ZZZZZZZZZZ", ""); !errors.As(err, &inv) {
		t.Fatalf("no such page: %v", err)
	}
	if _, err := s.PinPage(Author{}, "没有", out.ID, ""); !errors.Is(err, ErrNoFolder) {
		t.Fatalf("no such folder: %v", err)
	}
	a := mustCreate(t, s, "文案", meta("title", "A2"), "a\n")
	if _, err := s.PinPage(Author{}, "文案", a.ID, out.ID); !errors.As(err, &inv) {
		t.Fatalf("before a page that is not pinned: %v", err)
	}
}

func TestAFolderHasAtMostMaxFolderPins(t *testing.T) {
	t.Parallel()
	s := open(t)
	var ids []string
	for i := 0; i < MaxFolderPins+1; i++ {
		ids = append(ids, mustCreate(t, s, "文案", meta("title", string(rune('a'+i))), "x\n").ID)
	}
	for _, id := range ids[:MaxFolderPins] {
		if _, err := s.PinPage(Author{}, "文案", id, ""); err != nil {
			t.Fatal(err)
		}
	}
	var lim *PinLimitError
	if _, err := s.PinPage(Author{}, "文案", ids[MaxFolderPins], ""); !errors.As(err, &lim) || lim.Max != MaxFolderPins {
		t.Fatalf("want the limit, got %v", err)
	}
	// A page that is pinned already is not one more.
	if _, err := s.PinPage(Author{}, "文案", ids[0], ""); err != nil {
		t.Fatal(err)
	}
}

func TestAStaleBaseRevOrANonPermutationIsRefused(t *testing.T) {
	t.Parallel()
	s := open(t)
	a, b, c, _ := pinScene(t, s)
	s.PinPage(Author{}, "文案", a.ID, "")
	list, err := s.PinPage(Author{}, "文案", b.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	stale := list.Rev
	if _, err := s.PinPage(Author{}, "文案", c.ID, ""); err != nil {
		t.Fatal(err)
	}
	var conf *PinsConflictError
	_, err = s.OrderPins(Author{}, "文案", stale, []string{b.ID, a.ID})
	if !errors.As(err, &conf) || len(conf.Current.Pins) != 3 {
		t.Fatalf("want the conflict with the current pins, got %v", err)
	}
	var inv *InvalidError
	if _, err := s.OrderPins(Author{}, "文案", conf.Current.Rev, []string{a.ID, b.ID}); !errors.As(err, &inv) {
		t.Fatalf("a list that misses a pin: %v", err)
	}
	if _, err := s.OrderPins(Author{}, "文案", conf.Current.Rev, []string{a.ID, b.ID, c.ID, c.ID}); !errors.As(err, &inv) {
		t.Fatalf("a list with a repeat: %v", err)
	}
}

func TestAFolderMoveCarriesItsPinsAndADeleteDropsThem(t *testing.T) {
	t.Parallel()
	s := open(t)
	a, b, _, _ := pinScene(t, s)
	s.PinPage(Author{}, "文案", b.ID, "")
	s.PinPage(Author{}, "文案", a.ID, "")
	if _, err := s.MoveFolder(Author{}, "文案", "归档/文案"); err != nil {
		t.Fatal(err)
	}
	if got, want := pinIDs(t, s, "归档/文案"), []string{b.ID, a.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the move: %v", got)
	}
	if got := pinIDs(t, s, "文案"); len(got) != 0 {
		t.Fatalf("the old folder still has %v", got)
	}
	if _, err := s.DeleteFolder(Author{}, "归档/文案", true); err != nil {
		t.Fatal(err)
	}
	if yml := readDisk(t, s, ".petalbook/space.yml"); strings.Contains(yml, "pins") {
		t.Fatalf("the pins outlived the folder:\n%s", yml)
	}
}

func TestAPageMovedOutIsNotPinnedAndTheNextWritePrunesIt(t *testing.T) {
	t.Parallel()
	s := open(t)
	a, b, _, _ := pinScene(t, s)
	s.PinPage(Author{}, "文案", a.ID, "")
	s.PinPage(Author{}, "文案", b.ID, "")
	if _, err := s.Move(Author{}, a.ID, "别处"); err != nil {
		t.Fatal(err)
	}
	if got := pinIDs(t, s, "文案"); !reflect.DeepEqual(got, []string{b.ID}) {
		t.Fatalf("a page of another folder still counts: %v", got)
	}
	if s.IsPinned("别处", a.ID) {
		t.Fatal("the flag follows the page's folder")
	}
	if !strings.Contains(readDisk(t, s, ".petalbook/space.yml"), a.ID) {
		t.Fatal("the pin is dropped before a write")
	}
	// Moved back, it is pinned again: nothing has pruned it.
	if _, err := s.Move(Author{}, a.ID, "文案"); err != nil {
		t.Fatal(err)
	}
	if got := pinIDs(t, s, "文案"); !reflect.DeepEqual(got, []string{a.ID, b.ID}) {
		t.Fatalf("restored: %v", got)
	}
	s.Move(Author{}, a.ID, "别处")
	c := mustCreate(t, s, "文案", meta("title", "C"), "c\n")
	if _, err := s.PinPage(Author{}, "文案", c.ID, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readDisk(t, s, ".petalbook/space.yml"), a.ID) {
		t.Fatal("the write kept a pin of a page that is elsewhere")
	}
}

func TestHandWrittenPinEntriesAreKeptOnWrite(t *testing.T) {
	t.Parallel()
	s := open(t)
	a, b, _, _ := pinScene(t, s)
	s.PinPage(Author{}, "文案", a.ID, "")
	yml := readDisk(t, s, ".petalbook/space.yml")
	hand := strings.Replace(yml, "      - "+a.ID+"\n",
		"      - not an id\n      - "+a.ID+"\n      - "+a.ID+"\n      - folder: 子\n", 1)
	if hand == yml {
		t.Fatalf("the file is not as expected:\n%s", yml)
	}
	setSpaceYML(t, s.Root(), hand)
	// Read: the odd entries are skipped and a repeat counts once.
	if got := pinIDs(t, s, "文案"); !reflect.DeepEqual(got, []string{a.ID}) {
		t.Fatalf("read %v", got)
	}
	if _, err := s.PinPage(Author{}, "文案", b.ID, ""); err != nil {
		t.Fatal(err)
	}
	got := readDisk(t, s, ".petalbook/space.yml")
	for _, want := range []string{"not an id", "folder: 子", b.ID} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q was lost:\n%s", want, got)
		}
	}
	if strings.Count(got, a.ID) != 1 {
		t.Fatalf("the repeat is kept:\n%s", got)
	}
	if got := pinIDs(t, s, "文案"); !reflect.DeepEqual(got, []string{a.ID, b.ID}) {
		t.Fatalf("read back %v", got)
	}
}

func TestPinsLeaveTheTypeAndStyleOfTheFolderAlone(t *testing.T) {
	t.Parallel()
	s := open(t)
	a, _, _, _ := pinScene(t, s)
	if _, err := s.SetFolderStyle(Author{}, "文案", "star", "red"); err != nil {
		t.Fatal(err)
	}
	s.PinPage(Author{}, "文案", a.ID, "")
	s.UnpinPage(Author{}, "文案", a.ID)
	if got := s.Styles(); len(got) != 1 || got[0].Icon != "star" {
		t.Fatalf("%+v", got)
	}
}

func TestAPinInARemoteSpaceIsOneCommitAndOnePush(t *testing.T) {
	t.Parallel()
	f := newRemoteSpace(t)
	a, _, _, _ := pinScene(t, f.s)
	if err := f.s.Flush(); err != nil {
		t.Fatal(err)
	}
	log := len(f.remoteLog())
	pushes := f.net.count("push")
	if _, err := f.s.PinPage(Author{}, "文案", a.ID, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(f.remoteLog()) - log; n != 1 {
		t.Fatalf("%d commits", n)
	}
	if n := f.net.count("push") - pushes; n != 1 {
		t.Fatalf("%d pushes", n)
	}
	consistent(t, f.s)
}

// Listing a folder's pins reads no page file and looks at no page that is not
// pinned: the ids come from the cached settings and the summaries from one
// index query by id.
func TestPinnedPagesAreListedWithoutReadingAnyFile(t *testing.T) {
	s := open(t)
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not stop root")
	}
	var pages []*Page
	for i := 0; i < 60; i++ {
		pages = append(pages, mustCreate(t, s, "文案", meta("title", fmt.Sprintf("P%02d", i)), "text\n"))
	}
	want := []string{pages[41].ID, pages[7].ID, pages[30].ID}
	for _, id := range want {
		if _, err := s.PinPage(Author{}, "文案", id, ""); err != nil {
			t.Fatal(err)
		}
	}
	s.PinnedPages("文案") // warms the cache of the settings
	for _, p := range pages {
		if err := os.Chmod(filepath.Join(s.Root(), filepath.FromSlash(p.Path)), 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, p := range pages {
			os.Chmod(filepath.Join(s.Root(), filepath.FromSlash(p.Path)), 0o644)
		}
	})
	got, _, err := s.PinnedPages("文案")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != want[0] || got[1].ID != want[1] || got[2].ID != want[2] {
		t.Fatalf("%+v", got)
	}
	if !s.PinResolver().Pinned("文案", want[1]) || s.PinResolver().Pinned("文案", pages[0].ID) {
		t.Fatal("the flag")
	}
}
