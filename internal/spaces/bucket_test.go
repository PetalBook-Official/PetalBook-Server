package spaces

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments in an S3-compatible bucket (Core's docs/api.md, "Attachments in
// an S3-compatible bucket"), against a fake S3 server of the test's own (always
// run) and, when PETALBOOK_TEST_S3 names a MinIO, against that too
// (bucket_minio_test.go).

func bucketOptions(o *Options) {
	o.Bucket = assetbucket.Options{MaxAttempts: 2, Backoff: func(int) time.Duration { return time.Millisecond }, RequestTimeout: 5 * time.Second}
	o.BucketRetry = func(int) time.Duration { return time.Second }
}

type bucketFixture struct {
	*assetFixture
	fake *s3fake.Server
	req  BucketRequest
	keys map[string]string // the key of the object each file had last
}

func fakeRequest(fake *s3fake.Server) BucketRequest {
	return BucketRequest{Endpoint: fake.URL, Region: "eu-1", Bucket: s3fake.Bucket, Prefix: "pb/", PathStyle: true, AccessKey: s3fake.AccessKey, SecretKey: s3fake.SecretKey}
}

// newBucketFixture is a space with a remote, and the site's bucket set to a fake.
func newBucketFixture(t *testing.T, st *store.Store, mod ...func(*Options)) *bucketFixture {
	t.Helper()
	fake := s3fake.New()
	t.Cleanup(fake.Close)
	a := newAssetFixture(t, st, append([]func(*Options){bucketOptions}, mod...)...)
	f := &bucketFixture{assetFixture: a, fake: fake, req: fakeRequest(fake), keys: map[string]string{}}
	if _, err := a.m.SetBucket(ctx, f.req, ""); err != nil {
		t.Fatal(err)
	}
	return f
}

// UseBucket places a space that follows a remote, and has no attachments yet, in the
// bucket, as one made with it is.
func (m *Manager) UseBucket(ctx context.Context, h *Handle) error {
	if err := m.needBucket(ctx); err != nil {
		return err
	}
	if _, err := m.needSpaceRemote(ctx, h.Info.ID); err != nil {
		return err
	}
	b, err := m.bucketBackendOf(ctx, h.Info.ID)
	if err != nil {
		return err
	}
	if err := m.placeInBucket(ctx, h.Info.ID); err != nil {
		return err
	}
	b.give(h.Space)
	return nil
}

func (f *bucketFixture) keyOf(object string) string { return "pb/" + f.in.ID + "/" + object }

// key is the key of the file's object, or of the one it had last.
func (f *bucketFixture) key(rel string) string {
	f.t.Helper()
	for _, o := range f.objects() {
		f.keys["assets/"+o.Path] = f.keyOf(o.Object)
	}
	if f.keys[rel] == "" {
		f.t.Fatalf("%s never had an object", rel)
	}
	return f.keys[rel]
}

func (f *bucketFixture) objects() []store.Attachment {
	f.t.Helper()
	objs, err := store.LiveAttachments(ctx, f.st.Q(), f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, o := range objs {
		f.keys["assets/"+o.Path] = f.keyOf(o.Object)
	}
	return objs
}

// pass moves the clock on, with a server that ran all the time: it is no jump.
func (f *bucketFixture) pass(d time.Duration) {
	f.t.Helper()
	f.clk.Advance(d)
	if _, err := f.st.Q().Exec(ctx, `INSERT INTO attachment_sweep(id, seen_at) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET seen_at = excluded.seen_at, hold_until = 0`, f.clk.Now().UnixMilli()); err != nil {
		f.t.Fatal(err)
	}
}

// waitDeleted sweeps until every file that was given up is deleted, moving the
// clock past each wait.
func (f *bucketFixture) waitDeleted() {
	f.t.Helper()
	for i := 0; i < 20; i++ {
		f.m.SweepAttachments(ctx)
		if n, err := store.AttachmentDeletesOwed(ctx, f.st.Q(), store.AttachmentsBucket); err != nil || n == 0 {
			return
		}
		f.clk.Advance(2 * time.Second)
	}
	n, _ := store.AttachmentDeletesOwed(ctx, f.st.Q(), store.AttachmentsBucket)
	f.t.Fatalf("%d deletes are still owed", n)
}

func (f *bucketFixture) nothingLostInBucket(want map[string]string) {
	f.t.Helper()
	live := map[string]string{}
	for _, o := range f.objects() {
		live["assets/"+o.Path] = f.keyOf(o.Object)
	}
	for rel, data := range want {
		inSpace := hasFile(f.t, f.remote, rel)
		obj, inBucket := f.fake.Object(live[rel])
		if !inSpace && !inBucket {
			f.t.Fatalf("%s is in neither the space nor the bucket", rel)
		}
		if inBucket && string(obj) != data {
			f.t.Fatalf("%s has other contents in the bucket", rel)
		}
		if live[rel] != "" && !inBucket {
			f.t.Fatalf("%s has a row and no object", rel)
		}
	}
}

func TestBucketAdministrationNeverAnswersAKey(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		fake := s3fake.New()
		defer fake.Close()
		a := newAssetFixture(t, st, bucketOptions)
		defer a.h.Release()
		req := fakeRequest(fake)

		// A bucket that fails its check is not stored.
		bad := req
		bad.AccessKey, bad.SecretKey = "AKIAWRONGWRONGWRONG", "wrong-wrong-wrong-secret"
		_, err := a.m.SetBucket(ctx, bad, "")
		var ce *BucketCheckError
		if !errors.As(err, &ce) || ce.Reason == "" || strings.Contains(ce.Reason, bad.AccessKey) || strings.Contains(ce.Reason, bad.SecretKey) {
			t.Fatalf("wrong keys: %v", err)
		}
		if v, err := a.m.Bucket(ctx); err != nil || v != nil {
			t.Fatalf("a bucket that failed its check was stored: %+v %v", v, err)
		}
		if has, err := a.m.HasBucket(ctx); has || err != nil {
			t.Fatal("HasBucket after a refusal", err)
		}
		for _, in := range []BucketRequest{{Endpoint: "http://s3.example.com", Bucket: "bucket-x", AccessKey: "a", SecretKey: "b"},
			{Endpoint: fake.URL, Bucket: "X", AccessKey: "a", SecretKey: "b"},
			{Endpoint: fake.URL, Bucket: "bucket-x", Prefix: "no-slash", AccessKey: "a", SecretKey: "b"},
			{Endpoint: fake.URL, Bucket: "bucket-x", AccessKey: "a"},
			{Endpoint: fake.URL, Bucket: "bucket-x"}} {
			if _, err := a.m.SetBucket(ctx, in, ""); !errors.Is(err, ErrInvalid) {
				t.Fatalf("%+v: %v", in, err)
			}
		}

		v, err := a.m.SetBucket(ctx, req, "admin")
		if err != nil || v.State != "ok" || v.Bucket != s3fake.Bucket || v.Prefix != "pb/" || !v.PathStyle || v.CheckedAt.IsZero() {
			t.Fatalf("%+v %v", v, err)
		}
		if has, err := a.m.HasBucket(ctx); !has || err != nil {
			t.Fatal("no bucket after it was set", err)
		}
		// Kept sealed, and never in what is answered.
		row, err := store.GetSiteBucket(ctx, st.Q())
		if err != nil || row.AccessEnc == "" || strings.Contains(row.AccessEnc, req.AccessKey) || strings.Contains(row.SecretEnc, req.SecretKey) {
			t.Fatalf("%+v %v", row, err)
		}
		if shown := fmt.Sprintf("%+v", *v); strings.Contains(shown, req.AccessKey) || strings.Contains(shown, req.SecretKey) {
			t.Fatalf("the view has a key: %s", shown)
		}
		// Keys left out keep the keys; one without the other is refused.
		again := req
		again.AccessKey, again.SecretKey, again.Region = "", "", "eu-2"
		if v, err := a.m.SetBucket(ctx, again, "admin"); err != nil || v.Region != "eu-2" {
			t.Fatalf("%+v %v", v, err)
		}
		again.AccessKey = "only-one"
		if _, err := a.m.SetBucket(ctx, again, "admin"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v", err)
		}

		// The check: down, then up again.
		fake.SetDown(true)
		v, err = a.m.CheckBucket(ctx)
		if err != nil || v.State != "failing" || v.Reason == "" || strings.Contains(v.Reason, req.AccessKey) {
			t.Fatalf("%+v %v", v, err)
		}
		fake.SetDown(false)
		if v, err = a.m.CheckBucket(ctx); err != nil || v.State != "ok" || v.Reason != "" {
			t.Fatalf("%+v %v", v, err)
		}
		if len(fake.Keys()) != 0 {
			t.Fatalf("the probe left %v", fake.Keys())
		}

		// In use: a space keeps attachments there.
		if err := a.m.UseBucket(ctx, a.h); err != nil {
			t.Fatal(err)
		}
		if _, err := a.m.RemoveBucket(ctx); !errors.Is(err, ErrBucketInUse) {
			t.Fatalf("removed while in use: %v", err)
		}
		moved := req
		moved.Prefix = "other/"
		if _, err := a.m.SetBucket(ctx, moved, ""); !errors.Is(err, ErrBucketInUse) {
			t.Fatalf("moved while in use: %v", err)
		}
	})
}

func TestAnAttachmentGoesToTheBucketAndIsServedThroughTheCache(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		if got := f.assetsMode(); got != "space" {
			t.Fatalf("assets %q", got)
		}
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		if got := f.assetsMode(); got != "bucket" {
			t.Fatalf("assets %q", got)
		}
		spaceTip := runGit(t, f.remote, "rev-parse", "main")
		data := "PNGDATA-" + strings.Repeat("z", 4000)
		as, err := f.h.Space.PutAsset(space.Author{}, pageA, "street.png", []byte(data))
		if err != nil || !as.Created {
			t.Fatalf("%+v %v", as, err)
		}
		// One object, whole, at <prefix><space>/<object id>; a row for it; nothing in the space.
		if got, ok := f.fake.Object(f.key(as.Rel)); !ok || string(got) != data {
			t.Fatalf("the bucket has %v", f.fake.Keys())
		}
		if f.fake.Calls("PUT") != 2 { // the check's probe and the upload
			t.Fatalf("%d PUTs", f.fake.Calls("PUT"))
		}
		if objs := f.objects(); len(objs) != 1 || objs[0].Bytes != int64(len(data)) || objs[0].BlobID != gitstore.BlobID([]byte(data)) || objs[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(data))) {
			t.Fatalf("%+v", objs)
		}
		if runGit(t, f.remote, "rev-parse", "main") != spaceTip || exists(f.root(f.in.ID)+"/assets") {
			t.Fatal("an upload changed the space")
		}
		if sb, _ := store.GetSpaceBucket(ctx, st.Q(), f.in.ID); sb == nil || sb.Used != store.AssetsUsed {
			t.Fatalf("%+v", sb)
		}
		// Read through the cache: one GET, then none.
		gets := f.fake.Calls("GET")
		body, etag, err := readAsset(t, f.h.Space, as.Rel)
		if err != nil || body != data || etag != gitstore.BlobID([]byte(data)) {
			t.Fatalf("%v %q", err, etag)
		}
		if _, _, err := readAsset(t, f.h.Space, as.Rel); err != nil {
			t.Fatal(err)
		}
		if n := f.fake.Calls("GET") - gets; n != 1 {
			t.Fatalf("%d GETs for two reads", n)
		}
		// The same bytes again write nothing; other bytes at that name are refused.
		puts := f.fake.Calls("PUT")
		if again, err := f.h.Space.PutAsset(space.Author{}, pageA, "street.png", []byte(data)); err != nil || again.Created || f.fake.Calls("PUT") != puts {
			t.Fatalf("%+v %v", again, err)
		}
		// A path the table does not have is not asked of the bucket.
		gets = f.fake.Calls("GET")
		if _, _, err := readAsset(t, f.h.Space, "assets/"+pageA+"/nothing.png"); !errors.Is(err, space.ErrNotFound) || f.fake.Calls("GET") != gets {
			t.Fatalf("%v", err)
		}
		// Measured from the rows.
		n, _, err := f.m.Resize(ctx, store.AllTenants(), f.in.ID)
		if err != nil || n < int64(len(data)) {
			t.Fatalf("%d %v", n, err)
		}
		f.fake.SetDown(true) // measuring never asks the bucket
		before := f.fake.Calls("LIST")
		if n2, _, err := f.m.Resize(ctx, store.AllTenants(), f.in.ID); err != nil || n2 != n || f.fake.Calls("LIST") != before {
			t.Fatalf("%d %v", n2, err)
		}
	})
}

// An upload cut off in the middle leaves no object visible as the attachment: no
// row, nothing the space can read, and the next upload goes through.
func TestAnUploadCutOffInTheMiddleLeavesNoAttachment(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		f.fake.CutPuts(2, 500)
		data := []byte(strings.Repeat("0123456789", 3000))
		_, err := f.h.Space.PutAsset(space.Author{}, pageA, "cut.bin", data)
		var ue *space.UnavailableError
		if !errors.As(err, &ue) {
			t.Fatalf("an upload cut off: %v", err)
		}
		if len(f.fake.Keys()) != 0 || len(f.objects()) != 0 {
			t.Fatalf("an object is visible: %v %+v", f.fake.Keys(), f.objects())
		}
		if _, _, err := readAsset(t, f.h.Space, "assets/"+pageA+"/"+"cut.bin"); err == nil {
			t.Fatal("the cut file reads")
		}
		if sb, _ := store.GetSpaceBucket(ctx, st.Q(), f.in.ID); sb == nil || sb.Used != store.AssetsUnused {
			t.Fatalf("the space is marked used: %+v", sb)
		}
		if as, err := f.h.Space.PutAsset(space.Author{}, pageA, "cut.bin", data); err != nil || !as.Created {
			t.Fatalf("%+v %v", as, err)
		}
		if len(f.objects()) != 1 {
			t.Fatalf("%+v", f.objects())
		}
	})
}

// A body the bucket stores with another digest than it was sent with is refused:
// no row, and the answer is a failure.
func TestAChecksumMismatchIsRefused(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		f.fake.WrongETag(true)
		_, err := f.h.Space.PutAsset(space.Author{}, pageA, "bad.png", []byte("PNG"))
		var ue *space.UnavailableError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "digest") {
			t.Fatalf("%v", err)
		}
		if len(f.objects()) != 0 {
			t.Fatalf("a refused upload has a row: %+v", f.objects())
		}
		f.fake.WrongETag(false)
		if _, err := f.h.Space.PutAsset(space.Author{}, pageA, "bad.png", []byte("PNG")); err != nil {
			t.Fatal(err)
		}
	})
}

// What the bucket gives back is checked against what was written: an object of
// another size, or other contents, is not cached and not served.
func TestWhatTheBucketGivesBackIsChecked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		as, err := f.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("AAAA"))
		if err != nil {
			t.Fatal(err)
		}
		f.m.AssetCache().DropSpace(f.in.ID)
		f.fake.Set(f.key(as.Rel), []byte("BBBB")) // the same size, other contents
		_, _, err = readAsset(t, f.h.Space, as.Rel)
		var ue *space.UnavailableError
		if !errors.As(err, &ue) {
			t.Fatalf("%v", err)
		}
		if f.m.AssetBytes(f.in.ID) != 0 {
			t.Fatal("contents that did not match were cached")
		}
		f.fake.Set(f.key(as.Rel), []byte("AAAA"))
		if body, _, err := readAsset(t, f.h.Space, as.Rel); err != nil || body != "AAAA" {
			t.Fatalf("%q %v", body, err)
		}
	})
}

// A bucket that does not answer gives 503 unavailable for the attachments not in
// the cache, and the pages of the space go on working.
func TestABucketOutageGivesUnavailableForUncachedAttachmentsOnly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		one, err := f.h.Space.PutAsset(space.Author{}, pageA, "cached.txt", []byte("ONE"))
		if err != nil {
			t.Fatal(err)
		}
		two, err := f.h.Space.PutAsset(space.Author{}, pageA, "cold.txt", []byte("TWO"))
		if err != nil {
			t.Fatal(err)
		}
		f.m.AssetCache().DropSpace(f.in.ID)
		if _, _, err := readAsset(t, f.h.Space, one.Rel); err != nil { // cached now
			t.Fatal(err)
		}
		f.fake.SetDown(true)
		if body, _, err := readAsset(t, f.h.Space, one.Rel); err != nil || body != "ONE" {
			t.Fatalf("a cached attachment: %q %v", body, err)
		}
		_, _, err = readAsset(t, f.h.Space, two.Rel)
		var ue *space.UnavailableError
		if !errors.As(err, &ue) {
			t.Fatalf("an attachment not in the cache: %v", err)
		}
		var nc *space.NotCachedError
		if errors.As(err, &nc) {
			t.Fatal("not_cached is the attachment repository's answer")
		}
		if p, err := f.h.Space.Get(pageA); err != nil || p.Body != "version 1\n" {
			t.Fatalf("pages must not be affected: %v %v", p, err)
		}
		if _, err := f.h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "While down"}}, Body: "text\n"}); err != nil {
			t.Fatalf("a page cannot be written while the bucket is down: %v", err)
		}
		// An upload now is refused as unavailable, and leaves nothing.
		if _, err := f.h.Space.PutAsset(space.Author{}, pageA, "late.txt", []byte("LATE")); !errors.As(err, &ue) {
			t.Fatalf("%v", err)
		}
		f.fake.SetDown(false)
		if body, _, err := readAsset(t, f.h.Space, two.Rel); err != nil || body != "TWO" {
			t.Fatalf("after it is back: %q %v", body, err)
		}
	})
}

func TestMovingAttachmentsIntoTheBucketAndBackLosesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		want := f.uploadBeforeMove()
		// Not while the settings or the site say no.
		if _, _, err := f.m.StartMoveTo(ctx, f.h, "nowhere", "", ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v", err)
		}
		v, started, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", "")
		if err != nil || !started || v.Move == nil || v.Move.Direction != MoveIn || v.Move.Files != 3 {
			t.Fatalf("%+v %v %v", v, started, err)
		}
		if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err != nil && !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("%v", err)
		}
		mv := f.waitMove(MoveDone)
		if mv.Files != 3 || mv.FilesDone != 3 || mv.Bytes == 0 || mv.BytesDone != mv.Bytes {
			t.Fatalf("%+v", mv)
		}
		for rel, data := range want {
			if got, ok := f.fake.Object(f.key(rel)); !ok || string(got) != data {
				t.Fatalf("%s is not in the bucket", rel)
			}
			if body, etag, err := readAsset(t, f.h.Space, rel); err != nil || body != data || etag != gitstore.BlobID([]byte(data)) {
				t.Fatalf("%s: %v etag %q", rel, err, etag)
			}
		}
		if gi := runGit(t, f.remote, "cat-file", "-p", "main:.gitignore"); !strings.Contains(gi, "/assets/") {
			t.Fatalf(".gitignore: %q", gi)
		}
		if f.assetsMode() != "bucket" {
			t.Fatal("the space's attachments are not in the bucket")
		}
		// Not a repository too, and not another place without going back.
		if _, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(f.aRemote)); !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("%v", err)
		}
		late, err := f.h.Space.PutAsset(space.Author{}, pageB, "late.txt", []byte("LATE"))
		if err != nil {
			t.Fatal(err)
		}
		want[late.Rel] = "LATE"
		if _, ok := f.fake.Object(f.key(late.Rel)); !ok {
			t.Fatal("an upload after the move did not go to the bucket")
		}

		v, started, err = f.m.StartMoveBack(ctx, f.h, "", "")
		if err != nil || !started || v.Move == nil || v.Move.Direction != MoveBack || v.Move.Files != 4 {
			t.Fatalf("%+v %v %v", v, started, err)
		}
		mv = f.waitBack(MoveDone)
		if mv.Files != 4 || mv.FilesDone != 4 || mv.BytesDone != mv.Bytes {
			t.Fatalf("%+v", mv)
		}
		everyAttachmentIsInTheSpace(t, f.assetFixture, want)
		if f.h.Space.Assets() != nil || f.assetsMode() != "space" {
			t.Fatal("the space still uses the bucket")
		}
		// Only now are the objects deleted, and the rows gone.
		f.waitDeleted()
		if len(f.fake.Keys()) != 0 || len(f.objects()) != 0 {
			t.Fatalf("left in the bucket: %v %+v", f.fake.Keys(), f.objects())
		}
		if v, started, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil || started || v.Move == nil || v.Move.State != MoveDone {
			t.Fatalf("%+v %v %v", v, started, err)
		}
		// New uploads go into the space.
		if as, err := f.h.Space.PutAsset(space.Author{}, pageA, "after.txt", []byte("AFTER")); err != nil || !hasFile(t, f.remote, as.Rel) {
			t.Fatalf("%+v %v", as, err)
		}
		// And it can go in again.
		if _, started, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		f.waitMove(MoveDone)
	})
}

// A stop or a crash at any step leaves the move to go on at the next start and
// loses nothing: every attachment is in the space or in the bucket, whole.
func TestACrashAtEveryStepOfMovingIntoTheBucketLosesNone(t *testing.T) {
	steps := []string{"copied", "copied-all", "switching", "switch-verified", "switch-committed", "switch-reset", "switch-pushed"}
	t.Cleanup(assetrepoChunk(1500))
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var crash atomic.Pointer[string]
				none := ""
				crash.Store(&none)
				crashed := make(chan struct{}, 1)
				f := newBucketFixture(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						if s == *crash.Load() {
							select {
							case crashed <- struct{}{}:
							default:
							}
							return errors.New("crash at " + s)
						}
						return nil
					}
				})
				want := f.uploadBeforeMove()
				crash.Store(&step)
				if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err != nil {
					t.Fatal(err)
				}
				select {
				case <-crashed:
				case <-time.After(20 * time.Second):
					t.Fatalf("the move never reached %s", step)
				}
				f.nothingLostInBucket(want)
				sb, err := store.GetSpaceBucket(ctx, st.Q(), f.in.ID)
				if err != nil || sb.JobID == "" {
					t.Fatalf("%+v %v", sb, err)
				}
				f.h.Release()
				f.m.Close()
				if j, err := store.GetJob(ctx, st.Q(), store.AllTenants(), sb.JobID); err != nil || j.State != store.JobQueued {
					t.Fatalf("after a crash at %s and a stop: %+v %v", step, j, err)
				}
				crash.Store(&none)
				m2 := f.open(serving, bucketOptions)
				h, err := m2.Open(ctx, f.user, f.in.ID)
				if err != nil {
					t.Fatalf("the space does not open after a crash at %s: %v", step, err)
				}
				defer h.Release()
				f.m, f.h = m2, h
				f.waitMove(MoveDone)
				f.nothingLostInBucket(want)
				for rel, data := range want {
					if body, etag, err := readAsset(t, h.Space, rel); err != nil || body != data || etag == "" {
						t.Fatalf("after a crash at %s, %s: %v", step, rel, err)
					}
				}
				if _, err := h.Space.PutAsset(space.Author{}, pageB, "after.txt", []byte("AFTER")); err != nil {
					t.Fatalf("not writable after a crash at %s: %v", step, err)
				}
			})
		})
	}
}

func TestACrashAtEveryStepOfMovingBackFromTheBucketLosesNone(t *testing.T) {
	steps := []string{"back-copied", "back-copied-all", "back-switching", "back-switch-held", "back-switch-committed", "back-switch-pushed"}
	t.Cleanup(assetrepoChunk(1500))
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var crash atomic.Pointer[string]
				none := ""
				crash.Store(&none)
				crashed := make(chan struct{}, 1)
				f := newBucketFixture(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						if s == *crash.Load() {
							select {
							case crashed <- struct{}{}:
							default:
							}
							return errors.New("crash at " + s)
						}
						return nil
					}
				})
				want := f.uploadBeforeMove()
				if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err != nil {
					t.Fatal(err)
				}
				f.waitMove(MoveDone)
				crash.Store(&step)
				if _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil {
					t.Fatal(err)
				}
				select {
				case <-crashed:
				case <-time.After(20 * time.Second):
					t.Fatalf("the move back never reached %s", step)
				}
				// The bucket still has everything: nothing is deleted before the switch landed.
				for rel, data := range want {
					if got, ok := f.fake.Object(f.key(rel)); !ok || string(got) != data {
						t.Fatalf("%s: the bucket lost it at %s", rel, step)
					}
				}
				sb, err := store.GetSpaceBucket(ctx, st.Q(), f.in.ID)
				if err != nil || sb.JobID == "" {
					t.Fatalf("%+v %v", sb, err)
				}
				f.h.Release()
				f.m.Close()
				crash.Store(&none)
				m2 := f.open(serving, bucketOptions)
				h, err := m2.Open(ctx, f.user, f.in.ID)
				if err != nil {
					t.Fatalf("the space does not open after a crash at %s: %v", step, err)
				}
				defer h.Release()
				f.m, f.h = m2, h
				f.waitBack(MoveDone)
				everyAttachmentIsInTheSpace(t, f.assetFixture, want)
				f.waitDeleted()
				if len(f.fake.Keys()) != 0 {
					t.Fatalf("left in the bucket: %v", f.fake.Keys())
				}
			})
		})
	}
}

// The attachment cleanup does not delete the objects at once: they are marked
// removed, listed for 30 days and put back by a restore; then the objects are
// deleted, with retries, and a restore is not_found.
func TestCleanupKeepsTheObjectsFor30DaysThenDeletesThemWithRetries(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		f.m.SetDraftRefs(noDrafts)
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		kept, err := f.h.Space.PutAsset(space.Author{}, pageA, "kept.png", []byte("KEPT"))
		if err != nil {
			t.Fatal(err)
		}
		gone1, _ := f.h.Space.PutAsset(space.Author{}, pageA, "one.png", []byte("ONE-ONE"))
		gone2, _ := f.h.Space.PutAsset(space.Author{}, pageB, "two.pdf", []byte("TWO"))
		if _, err := f.h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Uses"}}, Body: "![k](" + kept.Rel + ")\n"}); err != nil {
			t.Fatal(err)
		}
		f.pass(30 * 24 * time.Hour)
		before, _, err := f.m.Resize(ctx, store.AllTenants(), f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.objects() // their keys are known from here on
		res, err := f.h.Space.RemoveUnreferencedAttachments(ctx, space.Author{Name: "Bo", Email: "bo@example.test"}, space.CleanupInput{All: true})
		if err != nil || len(res.Removed) != 2 || res.Commit != "" { // no commit is made
			t.Fatalf("%+v %v", res, err)
		}
		// Gone for readers, the list and the measurement at once; the objects are still in the bucket.
		if _, _, err := readAsset(t, f.h.Space, gone1.Rel); !errors.Is(err, space.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if after, _, err := f.m.Resize(ctx, store.AllTenants(), f.in.ID); err != nil || after != before-int64(len("ONE-ONE")+len("TWO")) {
			t.Fatalf("measured %d after, %d before: removed attachments still count (%v)", after, before, err)
		}
		if !f.fake.Has(f.key(gone1.Rel)) || !f.fake.Has(f.key(gone2.Rel)) || f.fake.Calls("DELETE") != 1 { // the check's probe only
			t.Fatalf("the objects were deleted at once: %v", f.fake.Keys())
		}
		if n, _ := store.AttachmentDeletesOwed(ctx, st.Q(), store.AttachmentsBucket); n != 0 {
			t.Fatalf("%d deletes queued at the cleanup", n)
		}
		items, err := f.h.Space.RemovedAttachments(ctx)
		if err != nil || len(items) != 2 || items[0].RemovedBy != "Bo" || items[0].Bytes == 0 || items[0].Commit != "" || items[0].Removal == "" {
			t.Fatalf("%+v %v", items, err)
		}
		// Restore puts one back: it reads again, and counts again.
		if got, err := f.h.Space.RestoreAttachments(ctx, space.Author{Name: "Bo"}, []string{gone1.Rel}); err != nil || len(got) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		if body, _, err := readAsset(t, f.h.Space, gone1.Rel); err != nil || body != "ONE-ONE" {
			t.Fatalf("%q %v", body, err)
		}
		if _, err := f.h.Space.RestoreAttachments(ctx, space.Author{Name: "Bo"}, []string{gone1.Rel}); !errors.Is(err, space.ErrExists) {
			t.Fatalf("a path that has a file again: %v", err)
		}
		if items, _ := f.h.Space.RemovedAttachments(ctx); len(items) != 1 {
			t.Fatalf("%+v", items)
		}
		// After the 30 days the object is deleted, with retries, and a restore is not_found.
		f.pass(31 * 24 * time.Hour)
		f.fake.FailDeletes(100)
		f.m.SweepAttachments(ctx)
		if n, _ := store.AttachmentDeletesOwed(ctx, st.Q(), store.AttachmentsBucket); n != 1 || !f.fake.Has(f.key(gone2.Rel)) {
			t.Fatalf("%d owed, %v", n, f.fake.Keys())
		}
		f.fake.FailDeletes(0)
		f.waitDeleted()
		if f.fake.Has(f.key(gone2.Rel)) || !f.fake.Has(f.key(gone1.Rel)) || !f.fake.Has(f.key(kept.Rel)) {
			t.Fatalf("the bucket has %v", f.fake.Keys())
		}
		if _, err := f.h.Space.RestoreAttachments(ctx, space.Author{Name: "Bo"}, []string{gone2.Rel}); !errors.Is(err, space.ErrNotFound) {
			t.Fatalf("a restore after the days: %v", err)
		}
	})
}

// A purge deletes everything the space kept in the bucket, the recycle bin
// keeps it until then, and a restore brings the space back with its attachments.
func TestRecycleKeepsTheObjectsUntilThePurgeDeletesThem(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st, serving)
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		as, err := f.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("AAA"))
		if err != nil {
			t.Fatal(err)
		}
		// An attachment a cleanup marked removed, and an object a failed upload left: the purge deletes both.
		marked, err := f.h.Space.PutAsset(space.Author{}, pageA, "marked.txt", []byte("MMM"))
		if err != nil {
			t.Fatal(err)
		}
		kept := []string{f.key(as.Rel), f.key(marked.Rel)}
		bk, _ := f.m.bucketBackendOf(ctx, f.in.ID)
		if _, err := bk.Remove(ctx, []string{strings.TrimPrefix(marked.Rel, "assets/")}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{}); err != nil {
			t.Fatal(err)
		}
		f.fake.WrongETag(true) // stored, and not taken for good
		if _, err := f.h.Space.PutAsset(space.Author{}, pageA, "bad.txt", []byte("BAD")); !isUnavailable(err) {
			t.Fatalf("%v", err)
		}
		f.fake.WrongETag(false)
		f.fake.Set("pb/other-space/keep", []byte("x"))
		f.h.Release()
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !f.fake.Has(kept[0]) || !f.fake.Has(kept[1]) || len(f.fake.Keys()) != 4 {
			t.Fatalf("the recycle bin did not keep the objects: %v", f.fake.Keys())
		}
		if f.assetsMode() == "bucket" {
			t.Fatal("a deleted space is placed in the bucket")
		}
		// Still in use: the bucket cannot be removed while a space in the bin keeps objects.
		if _, err := f.m.RemoveBucket(ctx); !errors.Is(err, ErrBucketInUse) {
			t.Fatalf("%v", err)
		}
		f.fake.FailDeletes(3) // the first tries of the purge's deletes fail
		if _, err := f.m.PurgeItem(ctx, store.AllTenants(), item.ID); err != nil {
			t.Fatal(err)
		}
		f.m.WaitPurges(ctx)
		if owed, _ := store.AttachmentDeletesOwed(ctx, st.Q(), store.AttachmentsBucket); owed == 0 && len(f.fake.Keys()) > 1 {
			t.Fatal("the deletes are neither owed nor done")
		}
		f.pass(25 * time.Hour) // the bucket might still have been at the failed upload
		f.waitDeleted()
		if f.fake.Calls("LIST") != 0 {
			t.Fatal("the purge listed the bucket")
		}
		if got := strings.Join(f.fake.Keys(), ","); got != "pb/other-space/keep" {
			t.Fatalf("the bucket has %s after the purge", got)
		}
		if n, _ := store.SpaceAttachmentBytes(ctx, st.Q(), f.in.ID); n != 0 {
			t.Fatalf("%d bytes recorded for a purged space", n)
		}
	})
}

func TestARestoredSpaceHasItsAttachmentsInTheBucketAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st, serving)
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		as, err := f.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("AAA"))
		if err != nil {
			t.Fatal(err)
		}
		f.h.Release()
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, f.user.ID); err != nil {
			t.Fatal(err)
		}
		f.m.WaitPurges(ctx)
		if f.assetsMode() != "bucket" {
			t.Fatal("not in the bucket after a restore")
		}
		h, err := f.m.Open(ctx, f.user, f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if body, _, err := readAsset(t, h.Space, as.Rel); err != nil || body != "AAA" {
			t.Fatalf("%q %v", body, err)
		}
	})
}

// The deletes owed outlive a restart.
func TestDeletesOwedSurviveARestart(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		rel := f.put("a.png", "AAA")
		key := f.key(rel)
		f.fake.FailDeletes(1 << 20)
		f.drop(rel)
		f.m.SweepAttachments(ctx)
		f.h.Release()
		f.m.Close()
		if !f.fake.Has(key) || f.owed() != 1 {
			t.Fatalf("%d owed", f.owed())
		}
		f.fake.FailDeletes(0)
		f.clk.Advance(time.Hour)
		f.open(serving, bucketOptions) // the sweeper of the new manager takes it up
		deadline := time.Now().Add(10 * time.Second)
		for f.fake.Has(key) || f.owed() != 0 {
			if time.Now().After(deadline) {
				t.Fatal("the delete was not made after a restart")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// Moving to the bucket needs a bucket, and what the settings leave the owner.
func TestMovingToTheBucketFollowsTheSiteAndTheSettings(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st, bucketOptions)
		defer a.h.Release()
		if _, _, err := a.m.StartMoveTo(ctx, a.h, ToBucket, "", ""); err == nil || !strings.Contains(err.Error(), "no bucket") {
			t.Fatalf("a site without a bucket: %v", err)
		}
		if err := a.m.UseBucket(ctx, a.h); err == nil {
			t.Fatal("a space is placed in a bucket there is not")
		}
		fake := s3fake.New()
		defer fake.Close()
		if _, err := a.m.SetBucket(ctx, fakeRequest(fake), ""); err != nil {
			t.Fatal(err)
		}
		a.m.SetAssetsPolicy(func(_ context.Context, tenant string) (AssetsPolicy, error) {
			return AssetsPolicy{Default: "repository", Allowed: []string{"space", "repository"}}, nil
		})
		if _, _, err := a.m.StartMoveTo(ctx, a.h, ToBucket, "", ""); err == nil || !strings.Contains(err.Error(), "do not allow") {
			t.Fatalf("a space that may not choose the bucket: %v", err)
		}
		// With a repository connected, it is moved back first.
		a.m.SetAssetsPolicy(func(_ context.Context, tenant string) (AssetsPolicy, error) {
			return AssetsPolicy{Default: "bucket", Allowed: []string{"space", "repository", "bucket"}}, nil
		})
		a.connectAssets()
		if _, _, err := a.m.StartMoveTo(ctx, a.h, ToBucket, "", ""); !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("%v", err)
		}
	})
}

func TestABucketSpaceIsExportedWithItsAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		as, err := f.h.Space.PutAsset(space.Author{}, pageA, "a.txt", []byte("AAA"))
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		if warn := f.m.zipBucketAssets(ctx, zw, nil, f.in.ID, "space", nil, nil); len(warn) != 0 {
			t.Fatalf("%v", warn)
		}
		zw.Close()
		zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for _, zf := range zr.File {
			rc, _ := zf.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			files[zf.Name] = string(b)
		}
		if got := files["space/"+as.Rel]; got != "AAA" {
			t.Fatalf("%v", files)
		}
	})
}

// everyAttachmentIsInTheSpace checks that each is in the space's repository,
// in its work tree, and read from assets/ (no tag: not from the repository).
func everyAttachmentIsInTheSpace(t *testing.T, a *assetFixture, want map[string]string) {
	t.Helper()
	for rel, data := range want {
		if !hasFile(t, a.remote, rel) {
			t.Fatalf("%s is not in the space's repository", rel)
		}
		if id := runGit(t, a.remote, "rev-parse", "main:"+rel); id != gitstore.BlobID([]byte(data)) {
			t.Fatalf("%s has other contents in the space's repository", rel)
		}
		body, etag, err := readAsset(t, a.h.Space, rel)
		if err != nil || body != data || etag != "" {
			t.Fatalf("%s: %v etag %q", rel, err, etag)
		}
	}
}
