package spaces

import (
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The same moves and deletes against a real S3-compatible server (MinIO, which CI
// starts in the go (spaces) job): PETALBOOK_TEST_S3 is its address; the keys and
// the bucket are those of assetbucket's minio_test.go. Skipped without it.

func minioRequest(t *testing.T) BucketRequest {
	t.Helper()
	endpoint := os.Getenv("PETALBOOK_TEST_S3")
	if endpoint == "" {
		t.Skip("PETALBOOK_TEST_S3 is not set: no S3-compatible server to test against")
	}
	get := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	return BucketRequest{Endpoint: endpoint, Region: "us-east-1", Bucket: get("PETALBOOK_TEST_S3_BUCKET", "petalbook-test"), PathStyle: true,
		Prefix:    fmt.Sprintf("s-%d/", time.Now().UnixNano()),
		AccessKey: get("PETALBOOK_TEST_S3_ACCESS_KEY", "petalbook-test"), SecretKey: get("PETALBOOK_TEST_S3_SECRET_KEY", "petalbook-test-secret")}
}

func TestMinIOAttachmentsMoveInAndOutAndAreDeletedAtThePurge(t *testing.T) {
	t.Parallel()
	req := minioRequest(t)
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st, bucketOptions, serving)
		if _, err := a.m.SetBucket(ctx, req, ""); err != nil {
			t.Fatal(err)
		}
		client, err := a.m.bucketClient(ctx)
		if err != nil {
			t.Fatal(err)
		}
		has := func(rel string) bool {
			rc, err := client.Get(ctx, client.Key(a.in.ID, strings.TrimPrefix(rel, "assets/")), -1)
			if err != nil {
				return false
			}
			rc.Close()
			return true
		}
		want := a.uploadBeforeMove()
		if _, started, err := a.m.StartMoveTo(ctx, a.h, ToBucket, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		a.waitMove(MoveDone)
		for rel, data := range want {
			if !has(rel) {
				t.Fatalf("%s is not in the bucket", rel)
			}
			if body, etag, err := readAsset(t, a.h.Space, rel); err != nil || body != data || etag != gitstore.BlobID([]byte(data)) {
				t.Fatalf("%s: %v", rel, err)
			}
		}
		late, err := a.h.Space.PutAsset(space.Author{}, pageB, "late.txt", []byte("LATE"))
		if err != nil || !has(late.Rel) {
			t.Fatalf("%+v %v", late, err)
		}
		want[late.Rel] = "LATE"
		if _, started, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		a.waitBack(MoveDone)
		everyAttachmentIsInTheSpace(t, a, want)
		deadline := time.Now().Add(20 * time.Second)
		for {
			a.m.RunBucketDeletes(ctx)
			gone := true
			for rel := range want {
				gone = gone && !has(rel)
			}
			if gone {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the objects were not deleted after the move back")
			}
			time.Sleep(50 * time.Millisecond)
		}

		// In again, then the space is deleted and purged: everything under its folder goes.
		if _, started, err := a.m.StartMoveTo(ctx, a.h, ToBucket, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		a.waitMove(MoveDone)
		a.h.Release()
		item, err := a.m.RecycleSpace(ctx, store.AllTenants(), a.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for rel := range want {
			if !has(rel) {
				t.Fatalf("the recycle bin did not keep %s", rel)
			}
		}
		if _, err := a.m.PurgeItem(ctx, store.AllTenants(), item.ID); err != nil {
			t.Fatal(err)
		}
		a.m.WaitPurges(ctx)
		deadline = time.Now().Add(20 * time.Second)
		for {
			a.m.RunBucketDeletes(ctx)
			if n, _ := store.BucketDeletesOwed(ctx, st.Q()); n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the purge's deletes were not made")
			}
			time.Sleep(50 * time.Millisecond)
		}
		for rel := range want {
			if has(rel) {
				t.Fatalf("%s is in the bucket after the purge", rel)
			}
		}
	})
}

func minioClientConfig(t *testing.T) assetbucket.Config {
	t.Helper()
	r := minioRequest(t)
	return assetbucket.Config{Endpoint: r.Endpoint, Region: r.Region, Bucket: r.Bucket, PathStyle: true, Prefix: "c" + r.Prefix, AccessKey: r.AccessKey, SecretKey: r.SecretKey}
}

func minioTempFile(t *testing.T, data []byte) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "up")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestMinIOClientWritesReadsChecksAndDeletes(t *testing.T) {
	cfg := minioClientConfig(t)
	c, err := assetbucket.New(cfg, assetbucket.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Check(ctx); err != nil {
		t.Fatalf("the check: %v", err)
	}
	data := []byte(strings.Repeat("0123456789abcdef", 1<<16)) // 1 MiB, streamed from a file
	f := minioTempFile(t, data)
	src, err := assetbucket.FileSource(f, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	key := c.Key("sp1", "p1/a.bin")
	if err := c.Put(ctx, key, src); err != nil {
		t.Fatal(err)
	}
	rc, err := c.Get(ctx, key, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != string(data) {
		t.Fatal("what was read is not what was written")
	}
	if _, err := c.Get(ctx, key, 5); assetbucket.KindOf(err) != assetbucket.KindChecksum {
		t.Fatalf("a read of an object of another size: %v", err)
	}
	// A body that does not match its digest is refused by the server.
	bad := assetbucket.MemorySource([]byte("hello"))
	bad.MD5 = md5.Sum([]byte("other"))
	if err := c.Put(ctx, c.Key("sp1", "p1/bad"), bad); assetbucket.KindOf(err) != assetbucket.KindChecksum {
		t.Fatalf("a body with the wrong digest: %v", err)
	}
	if _, err := c.Get(ctx, c.Key("sp1", "p1/bad"), 5); assetbucket.KindOf(err) != assetbucket.KindNotFound {
		t.Fatalf("a refused upload left an object: %v", err)
	}
	if err := c.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, key); err != nil {
		t.Fatalf("a delete of what is not there: %v", err)
	}
	// Wrong keys are refused, with no key in the text.
	cfg.SecretKey = "not-the-secret-at-all"
	w, _ := assetbucket.New(cfg, assetbucket.Options{MaxAttempts: 1})
	if err := w.Check(ctx); assetbucket.KindOf(err) != assetbucket.KindRefused || strings.Contains(err.Error(), cfg.SecretKey) {
		t.Fatalf("wrong keys: %v", err)
	}
}

// A purge lists a space's folder a page of 1000 at a time and deletes every
// object under it and no other.
func TestMinIOClientDeletesAPrefixPageByPage(t *testing.T) {
	cfg := minioClientConfig(t)
	c, err := assetbucket.New(cfg, assetbucket.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const n = 1105
	for i := 0; i < n; i++ {
		if err := c.Put(ctx, c.Key("spA", fmt.Sprintf("p/%04d", i)), assetbucket.MemorySource([]byte("x"))); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Put(ctx, c.Key("spB", "p/keep"), assetbucket.MemorySource([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(ctx, c.Key("spAA", "p/keep"), assetbucket.MemorySource([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	done, deleted, err := c.DeletePrefix(ctx, c.SpacePrefix("spA"), 5000, nil)
	if err != nil || !done || deleted != n {
		t.Fatalf("done %v deleted %d err %v", done, deleted, err)
	}
	for _, k := range []string{c.Key("spB", "p/keep"), c.Key("spAA", "p/keep")} {
		if _, err := c.Get(ctx, k, 1); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		c.Delete(ctx, k)
	}
}
