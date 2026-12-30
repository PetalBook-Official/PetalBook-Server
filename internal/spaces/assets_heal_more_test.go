package spaces

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func isUnavailable(err error) bool {
	var ue *space.UnavailableError
	return errors.As(err, &ue)
}

func eachStore(t *testing.T, f func(*testing.T, *store.Store)) {
	t.Parallel()
	storetest.Each(t, f)
}

// With its packed refs emptied a clone is not damaged, but its table is not
// known: nothing is said to be missing until a refresh works.
func TestAnAttachmentIsNotSaidToBeMissingWhileTheTableIsNotKnown(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h, rel := restartWithAttachment(t, st, func(dir string) {
			runGit(t, dir, "pack-refs", "--all")
			empty(t, dir, "packed-refs")
		}, func(b *assetFixture) { b.r.setDown(true) })
		lookAgain(a, h)
		if _, _, err := readAsset(t, h.Space, rel); !isUnavailable(err) {
			t.Errorf("read: %v", err)
		}
		if _, _, _, err := a.m.OpenPublicAsset(ctx, a.in.ID, rel); !isUnavailable(err) {
			t.Errorf("public read: %v", err)
		}
		if u, ok := h.Space.Assets().(space.AssetUnknowner); !ok || !u.Unknown(strings.TrimPrefix(rel, "assets/")) {
			t.Error("would be flagged as missing")
		}
		a.r.setDown(false)
		lookAgain(a, h)
		if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" {
			t.Fatalf("%q %v", body, err)
		}
		if _, _, _, err := a.m.OpenPublicAsset(ctx, a.in.ID, "assets/"+pageA+"/none.png"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("a file there is not: %v", err)
		}
	})
}

// A rebuilt clone is refreshed before its misses are believed: what went to the
// remote while it was fetched is there.
func TestTheNewCloneIsRefreshedAfterTheSwap(t *testing.T) {
	for _, down := range []bool{false, true} {
		t.Run(map[bool]string{false: "with the remote", true: "without it"}[down], func(t *testing.T) {
			eachStore(t, func(t *testing.T, st *store.Store) {
				var aRemote string
				builds := 0
				a, h, _ := restartWithAttachment(t, st, func(dir string) { empty(t, dir, "HEAD") }, func(b *assetFixture) {
					aRemote = b.aRemote
					b.m.testHook = func(point string) {
						switch point {
						case "assets-heal":
							builds++
						case "assets-heal-swap":
							push(t, aRemote, pageA+"/late.png", "LATE")
							b.r.setDown(down)
						}
					}
				})
				lookAgain(a, h)
				late := "assets/" + pageA + "/late.png"
				if down {
					if _, _, err := readAsset(t, h.Space, late); !isUnavailable(err) {
						t.Fatalf("read before a refresh: %v", err)
					}
					a.r.setDown(false)
					lookAgain(a, h)
				}
				if body, _, err := readAsset(t, h.Space, late); err != nil || body != "LATE" || builds != 1 {
					t.Fatalf("%q %v, %d rebuilds", body, err, builds)
				}
			})
		})
	}
}

func TestARebuildLeavesACloneThatWasReplacedMeanwhile(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		var mark string
		a, h, _ := restartWithAttachment(t, st, func(dir string) {
			empty(t, dir, "refs/remotes/origin/main")
		}, func(b *assetFixture) {
			b.m.testHook = func(point string) {
				if point != "assets-heal-swap" {
					return
				}
				h, err := b.m.Open(ctx, b.user, b.in.ID)
				if err != nil {
					t.Error(err)
					return
				}
				defer h.Release()
				if _, err := b.m.ConnectAssets(ctx, h, fileTokenReq(b.aRemote)); err != nil {
					t.Error(err)
				}
				mark = markClone(t, b)
			}
		})
		lookAgain(a, h)
		if mark == "" || !exists(mark) {
			t.Fatal("the clone connected meanwhile was replaced")
		}
	})
}

func TestASwapThatFailsOnceDoesNotLeaveTheSpaceOnAClosedRepository(t *testing.T) {
	for _, what := range []string{"HEAD", "refs/remotes/origin/main"} {
		t.Run(filepath.Base(what), func(t *testing.T) {
			eachStore(t, func(t *testing.T, st *store.Store) {
				var disk folders
				a, h, rel := restartWithAttachment(t, st, func(dir string) { empty(t, dir, what) }, func(b *assetFixture) {
					disk.on(&b.m.opt)
					b.m.testHook = func(point string) {
						if point == "assets-swap" {
							disk.fail(filepath.Dir(b.m.assetsDir(b.in.ID)))
							b.m.testHook = nil
						}
					}
				})
				lookAgain(a, h)
				disk.fail()
				a.clk.Advance(2 * time.Minute)
				lookAgain(a, h)
				if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" {
					t.Fatalf("%q %v", body, err)
				}
				if _, err := h.Space.PutAsset(space.Author{}, pageA, "next.png", []byte("NEXT")); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestARequestWithoutARepositoryStartsALook(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h, rel := restartWithAttachment(t, st, func(string) {}, nil)
		lookAgain(a, h)
		l := a.m.assetOpenLock(a.in.ID)
		l.Lock()
		a.m.forgetAssetRepo(a.in.ID)
		l.Unlock()
		b := backend{a.m, a.in.ID, nil}
		below := strings.TrimPrefix(rel, "assets/")
		if _, _, err := b.Open(ctx, below); !isUnavailable(err) {
			t.Fatalf("%v", err)
		}
		a.m.waitAssetHeal(a.in.ID)
		f, _, err := b.Open(ctx, below)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	})
}

func TestLooksAtHealthyClonesAreFewAndFurtherApart(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h, _ := restartWithAttachment(t, st, func(string) {}, nil)
		lookAgain(a, h)
		a.clk.Advance(2 * time.Hour)
		looks := 0
		a.m.testHook = func(point string) {
			if point == "assets-look" {
				looks++
			}
		}
		look := func() {
			a.m.healAssets(a.in.ID)
			a.m.waitAssetHeal(a.in.ID)
		}
		look()
		first := looks
		a.clk.Advance(90 * time.Second)
		look()
		second := looks
		// The wait has grown: the same pause is no longer enough.
		a.clk.Advance(90 * time.Second)
		look()
		if first != 1 || second != 2 || looks != 2 {
			t.Errorf("looks: %d, %d, %d", first, second, looks)
		}
		// An open that fails on a healthy clone asks once, not for each request.
		a.clk.Advance(2 * time.Hour)
		looks = 0
		for range 3 {
			a.m.assetOpenFailed(ctx, a.in.ID, errors.New("no memory"))
		}
		if looks != 1 {
			t.Errorf("%d looks for three failed opens", looks)
		}
		// Two at once on the server: a third waits.
		in, release := make(chan struct{}), make(chan struct{})
		for range 2 {
			go a.m.lookAt(ctx, func() string { in <- struct{}{}; <-release; return "" })
		}
		<-in
		<-in
		gone, cancel := context.WithCancel(ctx)
		cancel()
		ran := false
		a.m.lookAt(gone, func() string { ran = true; return "" })
		close(release)
		if ran {
			t.Error("a third look ran beside two")
		}
	})
}

// usedByOthers is an attachment repository that had a file when it was
// connected, to which nothing has gone through the server.
func damagedWithFiles(t *testing.T, st *store.Store) (*assetFixture, *Handle) {
	t.Helper()
	a := newAssetFixture(t, st)
	push(t, a.aRemote, pageA+"/theirs.png", "THEIRS")
	a.connectAssets()
	dir := a.m.assetsDir(a.in.ID)
	a.h.Release()
	a.m.Close()
	empty(t, dir, "HEAD")
	b := reopen(t, a)
	b.r.setDown(true)
	h, err := b.m.Open(ctx, b.user, b.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	b.m.waitAssetHeal(b.in.ID)
	return b, h
}

func TestADamagedCloneKeepsItsRepositoryConnected(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h := damagedWithFiles(t, st)
		if err := a.m.DisconnectAssets(ctx, h); !isUnavailable(err) {
			t.Errorf("disconnect: %v", err)
		}
		a.r.setDown(false)
		if _, err := a.m.ConnectAssets(ctx, h, fileTokenReq(filterBare(t))); !isUnavailable(err) {
			t.Errorf("replace: %v", err)
		}
		if _, err := a.m.ConnectAssets(ctx, h, fileTokenReq(a.aRemote)); err != nil {
			t.Errorf("the same address again: %v", err)
		}
		if body, _, err := readAsset(t, h.Space, "assets/"+pageA+"/theirs.png"); err != nil || body != "THEIRS" {
			t.Errorf("%q %v", body, err)
		}
	})
}

func exportAttachments(t *testing.T, a *assetFixture) (notes string, files int) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	notes = strings.Join(linesOf(a.m.zipAssets(ctx, zw, nil, a.in.ID, "space", nil, nil)), "\n")
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return notes, len(r.File)
}

func TestAnExportNeverLeavesAttachmentsOutInSilence(t *testing.T) {
	for _, what := range []string{"refs/remotes/origin/main", "packed-refs"} {
		t.Run(filepath.Base(what), func(t *testing.T) {
			eachStore(t, func(t *testing.T, st *store.Store) {
				a, h, _ := restartWithAttachment(t, st, func(dir string) {
					if what == "packed-refs" {
						runGit(t, dir, "pack-refs", "--all")
					}
					empty(t, dir, what)
				}, func(b *assetFixture) { b.r.setDown(true) })
				lookAgain(a, h)
				if notes, n := exportAttachments(t, a); n != 0 || !strings.Contains(notes, "may be missing") {
					t.Fatalf("%d files, notes %q", n, notes)
				}
				a.r.setDown(false)
				a.clk.Advance(2 * time.Hour)
				lookAgain(a, h)
				if notes, n := exportAttachments(t, a); n != 1 || notes != "" {
					t.Fatalf("%d files, notes %q", n, notes)
				}
			})
		})
	}
}

// A move that the same power cut interrupted makes the clone again itself.
func TestAMoveMakesADamagedCloneAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		crash := "copied-all"
		crashed := make(chan struct{}, 1)
		a := newAssetFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				if s == crash {
					crashed <- struct{}{}
					return errors.New("crash at " + s)
				}
				return nil
			}
		})
		want := a.uploadBeforeMove()
		a.connectAssets()
		if _, _, err := a.m.StartMove(ctx, a.h, "", ""); err != nil {
			t.Fatal(err)
		}
		select {
		case <-crashed:
		case <-time.After(20 * time.Second):
			t.Fatal("the move never got there")
		}
		dir := a.m.assetsDir(a.in.ID)
		a.h.Release()
		a.m.Close()
		crash = ""
		empty(t, dir, "HEAD")
		a.m = a.open(serving)
		h, err := a.m.Open(ctx, a.user, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		a.h = h
		a.waitMove(MoveDone)
		nothingLost(t, a, want)
		// And back, with the clone damaged again after the hour.
		a.clk.Advance(2 * time.Hour)
		if _, _, err := a.m.StartMoveBack(ctx, h, "", ""); err != nil {
			t.Fatal(err)
		}
		a.waitMove(MoveDone)
		if _, err := os.Stat(filepath.Join(a.root(a.in.ID), "assets")); err != nil {
			t.Fatal(err)
		}
	})
}

// A repository that never had a file and was deleted on its host has nothing to
// keep.
func TestAnEmptyRepositoryDeletedOnItsHostCanBeDisconnected(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		a.h.Release()
		a.m.Close()
		os.RemoveAll(a.aRemote)
		b := reopen(t, a)
		b.r.setDown(true)
		h, err := b.m.Open(ctx, b.user, b.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.Release)
		// What the row says is enough: the host need not be reached.
		if err := b.m.DisconnectAssets(ctx, h); err != nil {
			t.Errorf("deleted: %v", err)
		}
	})
}
