package spaces

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/connections/conntest"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// onlyCopies is a space with a gone attachment repository, whose files the server has
// in one place only: the bucket or the attachment disk.
type onlyCopies struct {
	*assetFixture
	fake  *s3fake.Server
	clock *gateClock
	fails *fetchFails
	want  map[string]string
	rels  []string
	keys  map[string]string // by rel: the object in the bucket, or the file on the disk
	other string
	mu    sync.Mutex
	hook  func(step string) error
}

func (o *onlyCopies) on(step string, do func() error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var once sync.Once
	o.hook = func(s string) (err error) {
		if s == step {
			once.Do(func() { err = do() })
		}
		return err
	}
}

func newOnlyCopies(t *testing.T, st *store.Store, place string) *onlyCopies {
	t.Helper()
	o := &onlyCopies{fails: &fetchFails{}, keys: map[string]string{}, clock: &gateClock{}}
	mods := []func(*Options){bucketOptions, func(opt *Options) {
		o.fails.Runner, opt.RemoteRunner, opt.ProbeAgain = opt.RemoteRunner, o.fails, 10*time.Millisecond
		opt.AssetsHook = func(s string) error {
			o.mu.Lock()
			h := o.hook
			o.mu.Unlock()
			if h == nil {
				return nil
			}
			return h(s)
		}
	}}
	a := newAssetFixture(t, st, mods...)
	o.assetFixture = a
	o.fake = s3fake.New()
	t.Cleanup(o.fake.Close)
	if _, err := a.m.SetBucket(ctx, fakeRequest(o.fake), ""); err != nil {
		t.Fatal(err)
	}
	a.connectAssets()
	o.want = a.uploadBeforeMove()
	for i := range 4 {
		data := fmt.Sprintf("MORE-%d", i)
		as, err := a.h.Space.PutAsset(space.Author{}, pageB, fmt.Sprintf("more%d.txt", i), []byte(data))
		if err != nil {
			t.Fatal(err)
		}
		o.want[as.Rel] = data
	}
	o.rels = slices.Sorted(maps.Keys(o.want))
	a.m.AssetCache().DropSpace(a.in.ID)
	if place == store.AttachmentsDisk {
		if _, err := a.m.makeAttachStore(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for i, rel := range o.rels {
		os.Remove(a.m.ownPath(a.in.ID, below(rel)))
		obj, data := fmt.Sprintf("%032x", i+1), o.want[rel]
		if place == store.AttachmentsBucket {
			client, err := a.m.bucketClient(ctx)
			if err != nil {
				t.Fatal(err)
			}
			o.keys[rel] = client.Key(a.in.ID, obj)
			o.fake.Set(o.keys[rel], []byte(data))
		} else {
			o.keys[rel] = filepath.Join(a.m.opt.DataDir, attachmentsDir, a.in.ID, obj)
			writeOwn(t, o.keys[rel], data)
		}
		// A removed file: its copy is the server's until its days are over.
		if _, err := st.Q().Exec(ctx, `INSERT INTO attachments (object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES (?, ?, ?, ?, 'removed', ?, ?, ?, ?, ?)`,
			obj, a.in.ID, below(rel), place, len(data), gitstore.BlobID([]byte(data)), strings.Repeat("0", 64), 1, time.Now().Add(1000*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	emptied(t, a.aRemote, "branch deleted")
	a.h.Release()
	a.rm.reopen(o.clock.options, append(mods, serving)...)
	h, err := a.m.Open(ctx, a.user, a.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.h.Release() })
	a.h = h
	o.fails.set(a.m.assetsDir(a.in.ID), -1, saysGone)
	o.other = filterBare(t)
	return o
}

// full has every copy the server writes meet a full disk.
func (o *onlyCopies) full() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hook = func(s string) error {
		if s == "write-copy" {
			return syscall.ENOSPC
		}
		return nil
	}
}

// run asks for the move with startAgain and passes the clock until it ends: what it
// said where it failed, "" where it is done.
func (o *onlyCopies) run() string {
	o.t.Helper()
	last := func() string {
		j, err := store.LastJobOf(ctx, o.m.opt.Store.Q(), MoveKind, o.in.ID)
		if errors.Is(err, store.ErrNotFound) {
			return ""
		} else if err != nil {
			o.t.Fatal(err)
		}
		return j.ID
	}
	before := last()
	if _, err := o.across(o.other, true); err != nil {
		o.t.Fatal(err)
	}
	if last() == before {
		o.t.Fatal("no new job")
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		v, err := o.m.AssetsRemote(ctx, o.h)
		if err != nil {
			o.t.Fatal(err)
		}
		switch {
		case v.Move == nil || v.Move.State == MoveDone:
			return ""
		case v.Move.State == MoveFailed:
			return v.Move.Error
		case time.Now().After(deadline):
			o.t.Fatalf("the move did not end: %+v", v.Move)
		}
		o.clock.pass()
		time.Sleep(20 * time.Millisecond)
	}
}

// done runs the move to its end with nothing lost.
func (o *onlyCopies) done(missing ...string) {
	o.t.Helper()
	if said := o.run(); said != "" {
		o.t.Fatal(said)
	}
	want := maps.Clone(o.want)
	for _, rel := range missing {
		delete(want, rel)
	}
	holds(o.t, o.other, want)
	if got := o.missingRels(); !slices.Equal(got, missing) {
		o.t.Fatalf("missing %v, want %v", got, missing)
	}
}

// failed runs the move and wants it given up for the place, with no file named.
func (o *onlyCopies) failed(place string) {
	o.t.Helper()
	said := o.run()
	if !strings.Contains(said, place) {
		o.t.Fatalf("said %q, want %q", said, place)
	}
	for _, rel := range o.rels {
		if strings.Contains(said, below(rel)) {
			o.t.Fatalf("a file is named: %q", said)
		}
	}
	j, err := store.LastJobOf(ctx, o.m.opt.Store.Q(), MoveKind, o.in.ID)
	if err != nil {
		o.t.Fatal(err)
	}
	for _, f := range j.Failed {
		if f.Path != "" {
			o.t.Fatalf("a path on the job: %+v", f)
		}
	}
}

func TestABucketThatCannotBeAskedLosesNothing(t *testing.T) {
	t.Parallel()
	get503 := &conntest.FileFaults{Status: 503}
	down := func(f *s3fake.Server) { f.SetDown(true) }
	gets := func(f *s3fake.Server) { f.FailGets(get503) }
	mend := func(f *s3fake.Server) { f.SetDown(false); f.FailGets(nil); f.SetGone(false); f.Refuse("") }
	for name, c := range map[string]struct {
		first, second bool
		how           func(*s3fake.Server)
	}{
		"down in the first":  {true, false, down},
		"down in the second": {false, true, down},
		"down in both":       {true, true, down},
		"GET fails first":    {true, false, gets},
		"GET fails second":   {false, true, gets},
		"GET fails in both":  {true, true, gets},
		"the bucket is gone": {true, true, func(f *s3fake.Server) { f.SetGone(true) }},
		"the keys refused":   {true, true, func(f *s3fake.Server) { f.Refuse("*") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				o := newOnlyCopies(t, st, store.AttachmentsBucket)
				breakIt := func() error { c.how(o.fake); return nil }
				for _, broken := range []bool{c.first, c.second} {
					if !broken {
						// A run that ends for another reason: the disk here is full.
						o.full()
						o.failed("the server's own disk")
						o.on("", nil)
						continue
					}
					o.on("started", breakIt)
					before := o.fake.Calls("GET")
					o.failed("the storage bucket")
					// A run asks for one file and stops: not each of the seven.
					if n := o.fake.Calls("GET") - before; n > 20 {
						t.Fatalf("%d GETs", n)
					}
					mend(o.fake)
				}
				o.done()
			})
		})
	}
}

func TestAnAttachmentDiskThatIsAwayLosesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOnlyCopies(t, st, store.AttachmentsDisk)
		dir := filepath.Join(o.m.opt.DataDir, attachmentsDir)
		unmount := func() error { return os.Rename(dir, dir+".away") }
		mount := func() {
			if err := os.Rename(dir+".away", dir); err != nil {
				t.Fatal(err)
			}
		}
		o.on("started", unmount)
		o.failed("the attachment disk")
		mount()
		// Another database's folder is there.
		id, err := os.ReadFile(filepath.Join(dir, "store-id"))
		if err != nil {
			t.Fatal(err)
		}
		o.on("started", func() error {
			if err := unmount(); err != nil {
				return err
			}
			writeOwn(t, filepath.Join(dir, "store-id"), strings.Repeat("a", len(id)))
			return nil
		})
		o.failed("the attachment disk")
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		mount()
		o.done()
	})
}

func TestAFullDiskDuringAMoveLosesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOnlyCopies(t, st, store.AttachmentsBucket)
		for range 2 {
			o.full()
			o.failed("the server's own disk")
		}
		o.on("", nil)
		o.done()
	})
}

// One file that the bucket answers for and that cannot be read is named, and the
// next startAgain goes on without it. Its copy stays while it is on the list.
func TestOneUnreadableCopyIsLeftOutAndNotSwept(t *testing.T) {
	t.Parallel()
	for _, how := range []string{store.AttachmentsBucket, store.AttachmentsDisk, "refused alone"} {
		place := how
		if how == "refused alone" {
			place = store.AttachmentsBucket
		}
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				o := newOnlyCopies(t, st, place)
				bad, good := o.rels[2], o.rels[0]
				other := []byte(strings.Repeat("?", len(o.want[bad])))
				switch {
				case how == "refused alone":
					o.fake.Refuse(o.keys[bad])
				case place == store.AttachmentsBucket:
					o.fake.Set(o.keys[bad], other)
				default:
					writeOwn(t, o.keys[bad], string(other))
				}
				there := func(rel string) bool {
					if place == store.AttachmentsBucket {
						return o.fake.Has(o.keys[rel])
					}
					_, err := os.Stat(o.keys[rel])
					return err == nil
				}
				if said := o.run(); !strings.Contains(said, below(bad)) {
					t.Fatal(said)
				}
				o.done(bad)
				sweep := func() {
					if _, err := st.Q().Exec(ctx, `UPDATE attachments SET due = 1 WHERE space_id = ? AND state <> 'live'`, o.in.ID); err != nil {
						t.Fatal(err)
					}
					o.m.SweepAttachments(ctx)
				}
				sweep()
				if !there(bad) || there(good) {
					t.Fatalf("after the sweep: the unreadable one %v, another %v", there(bad), there(good))
				}
				// The sweeper has nothing left that it may do.
				if at, ok, err := store.NextAttachmentDue(ctx, st.Q(), place); err != nil || ok {
					t.Fatalf("still due: %v %v", at, err)
				}
				// The row goes, and the copy with it.
				if err := store.DropMissingAttachments(ctx, st.Q(), o.in.ID, []string{below(bad)}); err != nil {
					t.Fatal(err)
				}
				sweep()
				if there(bad) {
					t.Fatal("the copy was not swept")
				}
			})
		})
	}
}

func TestDismissingMissingFilesWithAPlaceAwayChangesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOnlyCopies(t, st, store.AttachmentsDisk)
		o.done()
		files := []store.MissingAttachment{
			{Path: "gone/a.txt", BlobID: gitstore.BlobID([]byte("no copy anywhere")), Bytes: 3},
			{Path: "gone/b.txt", BlobID: gitstore.BlobID([]byte(o.want[o.rels[1]])), Bytes: 3},
		}
		// The second has its one copy on the attachment disk.
		o.m.AssetCache().DropSpace(o.in.ID)
		os.Remove(o.m.ownPath(o.in.ID, files[1].Path))
		if err := store.AddMissingAttachments(ctx, st.Q(), o.in.ID, files); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(o.m.opt.DataDir, attachmentsDir)
		if err := os.Rename(dir, dir+".away"); err != nil {
			t.Fatal(err)
		}
		var away *space.UnavailableError
		if _, _, _, err := o.m.DismissMissing(ctx, o.h, nil, true); !errors.As(err, &away) {
			t.Fatal(err)
		}
		if got := o.missingRels(); len(got) != 2 {
			t.Fatalf("missing %v", got)
		}
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
		removed, kept, _, err := o.m.DismissMissing(ctx, o.h, nil, true)
		if err != nil || removed != 1 || kept != 1 {
			t.Fatal(removed, kept, err)
		}
	})
}

// The cache's copy of a file on the list stays through what empties the cache.
func TestACachedCopyOfAMissingFileStays(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want, _ := acrossFixture(t, st)
		defer a.h.Release()
		rels := slices.Sorted(maps.Keys(want))
		kept, gone := gitstore.BlobID([]byte(want[rels[0]])), gitstore.BlobID([]byte(want[rels[1]]))
		cache := a.m.AssetCache()
		for _, rel := range rels[:2] {
			if _, err := cache.Put(a.in.ID, gitstore.BlobID([]byte(want[rel])), strings.NewReader(want[rel])); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.AddMissingAttachments(ctx, st.Q(), a.in.ID, []store.MissingAttachment{{Path: below(rels[0]), BlobID: kept, Bytes: 3}}); err != nil {
			t.Fatal(err)
		}
		if err := cache.DropSpace(a.in.ID); err != nil {
			t.Fatal(err)
		}
		if !cache.Has(a.in.ID, kept) || cache.Has(a.in.ID, gone) {
			t.Fatalf("kept %v, the other %v", cache.Has(a.in.ID, kept), cache.Has(a.in.ID, gone))
		}
		if n := cache.SpaceBytes(a.in.ID); n != int64(len(want[rels[0]])) {
			t.Fatalf("counted %d", n)
		}
	})
}
