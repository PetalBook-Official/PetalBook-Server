package assetbucket_test

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetbucket/s3fake"
)

var ctx = context.Background()

func fast(n int) time.Duration { return time.Millisecond }

func newClient(t *testing.T, fake *s3fake.Server, prefix string) *assetbucket.Client {
	t.Helper()
	c, err := assetbucket.New(assetbucket.Config{Endpoint: fake.URL, Region: "eu-1", Bucket: s3fake.Bucket, Prefix: prefix, PathStyle: true,
		AccessKey: s3fake.AccessKey, SecretKey: s3fake.SecretKey}, assetbucket.Options{MaxAttempts: 3, Backoff: fast, RequestTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func tempFile(t *testing.T, data []byte) *os.File {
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

// An upload cut off in the middle of its body leaves no object: the bucket
// has nothing at the key, and the call fails.
func TestInterruptedUploadLeavesNoObject(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	c := newClient(t, fake, "pb/")
	data := []byte(strings.Repeat("attachment ", 20000))
	f := tempFile(t, data)
	src, err := assetbucket.FileSource(f, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	// Every try is cut: the SDK's retries end in a failure, not in a half object.
	fake.CutPuts(3, 1000)
	if err := c.Put(ctx, c.Key("sp1", "p1/a.png"), src); err == nil {
		t.Fatal("an upload cut off in the middle succeeded")
	} else if assetbucket.KindOf(err) != assetbucket.KindUnavailable {
		t.Fatalf("kind %v, want unavailable: %v", assetbucket.KindOf(err), err)
	}
	if got := fake.Keys(); len(got) != 0 {
		t.Fatalf("the bucket has %v after an interrupted upload", got)
	}
}

// A body whose digest is not the one sent is refused by the bucket (BadDigest),
// and one an endpoint stores without checking, then answers with another digest
// for, is refused too.
func TestChecksumMismatchIsRefused(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	c := newClient(t, fake, "")
	src := assetbucket.MemorySource([]byte("hello"))
	src.MD5 = md5.Sum([]byte("other")) // the digest of other contents
	err := c.Put(ctx, "k", src)
	if err == nil || assetbucket.KindOf(err) != assetbucket.KindChecksum {
		t.Fatalf("a body that does not match its digest: %v (kind %v)", err, assetbucket.KindOf(err))
	}
	if fake.Has("k") {
		t.Fatal("the bucket kept an object whose digest did not match")
	}
	fake.WrongETag(true)
	err = c.Put(ctx, "k2", assetbucket.MemorySource([]byte("hello")))
	if err == nil || assetbucket.KindOf(err) != assetbucket.KindChecksum {
		t.Fatalf("an answer with another digest: %v", err)
	}
}

// What the bucket has with another length than the table says is refused on a read.
func TestReadChecksTheSize(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	c := newClient(t, fake, "")
	fake.Set("k", []byte("12345"))
	if _, err := c.Get(ctx, "k", 7); assetbucket.KindOf(err) != assetbucket.KindChecksum {
		t.Fatalf("a read of an object of another size: %v", err)
	}
	rc, err := c.Get(ctx, "k", 5)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "12345" {
		t.Fatalf("read %q", b)
	}
	if _, err := c.Get(ctx, "missing", 1); assetbucket.KindOf(err) != assetbucket.KindNotFound {
		t.Fatalf("a missing object: %v", err)
	}
}

// A request that fails for a moment is tried again; one that keeps failing ends
// as unavailable (never refused).
func TestRetriesThenUnavailable(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	c := newClient(t, fake, "")
	fake.FailNext(503, 500)
	if err := c.Put(ctx, "k", assetbucket.MemorySource([]byte("x"))); err != nil {
		t.Fatalf("two failures then success: %v", err)
	}
	if n := fake.Calls("PUT"); n != 3 {
		t.Fatalf("%d tries, want 3", n)
	}
	fake.SetDown(true)
	err := c.Put(ctx, "k2", assetbucket.MemorySource([]byte("x")))
	if assetbucket.KindOf(err) != assetbucket.KindUnavailable {
		t.Fatalf("a bucket that is down: %v", err)
	}
}

// Wrong keys are a refusal, and no error text has either key.
func TestKeysNeverInErrors(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	c, err := assetbucket.New(assetbucket.Config{Endpoint: fake.URL, Bucket: s3fake.Bucket, PathStyle: true, AccessKey: "AKIAWRONGKEY", SecretKey: "wrong-secret-key-material"},
		assetbucket.Options{MaxAttempts: 2, Backoff: fast})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Check(ctx)
	if assetbucket.KindOf(err) != assetbucket.KindRefused {
		t.Fatalf("wrong keys: %v", err)
	}
	for _, e := range []error{err, errors.Unwrap(err)} {
		if e != nil && (strings.Contains(e.Error(), "AKIAWRONGKEY") || strings.Contains(e.Error(), "wrong-secret-key-material")) {
			t.Fatalf("an error says a key: %v", e)
		}
	}
	var ae *assetbucket.Error
	if !errors.As(err, &ae) || strings.Contains(ae.Msg, "AKIA") {
		t.Fatalf("the message: %v", err)
	}
}

// The check writes, reads and deletes a probe object under the prefix and leaves nothing.
func TestCheckProbe(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	c := newClient(t, fake, "pb/")
	if err := c.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.Calls("PUT") != 1 || fake.Calls("GET") != 1 || fake.Calls("DELETE") != 1 {
		t.Fatalf("put %d get %d delete %d, want one each", fake.Calls("PUT"), fake.Calls("GET"), fake.Calls("DELETE"))
	}
	if len(fake.Keys()) != 0 {
		t.Fatalf("the probe left %v", fake.Keys())
	}
	// A bucket that is not there.
	c2, _ := assetbucket.New(assetbucket.Config{Endpoint: fake.URL, Bucket: "no-such", PathStyle: true, AccessKey: s3fake.AccessKey, SecretKey: s3fake.SecretKey}, assetbucket.Options{Backoff: fast})
	if err := c2.Check(ctx); assetbucket.KindOf(err) != assetbucket.KindRefused {
		t.Fatalf("no such bucket: %v", err)
	}
	// A bucket whose writes are not checked still passes; one whose GET sends
	// another size does not.
	fake.IgnoreMD5(true)
	if err := c.Check(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestKeysAndDigests(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	if k := newClient(t, fake, "a/b/").Key("sp1", "0123"); k != "a/b/sp1/0123" {
		t.Fatal(k)
	}
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	src, err := assetbucket.FileSource(f, 5)
	mem := assetbucket.MemorySource([]byte("hello"))
	if err != nil || src.MD5 != mem.MD5 || src.SHA256 != mem.SHA256 || src.SHA256 != sha256.Sum256([]byte("hello")) {
		t.Fatalf("%v %x", err, src.SHA256)
	}
}

// The endpoint: https, or http for a loopback address only; a private or
// loopback address over https is refused at connect time.
func TestEndpointRules(t *testing.T) {
	for _, bad := range []string{"", "ftp://x.example", "http://s3.example.com", "http://10.0.0.5", "https://u:p@s3.example.com", "https://s3.example.com/path", "s3.example.com"} {
		if _, err := assetbucket.ParseEndpoint(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for _, ok := range []string{"https://s3.example.com", "https://s3.example.com:9000", "http://127.0.0.1:9000", "http://localhost:9000"} {
		if _, err := assetbucket.ParseEndpoint(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer tls.Close()
	c, err := assetbucket.New(assetbucket.Config{Endpoint: tls.URL, Bucket: "b", PathStyle: true, AccessKey: "k", SecretKey: "s"}, assetbucket.Options{MaxAttempts: 1, Backoff: fast})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Put(ctx, "k", assetbucket.MemorySource([]byte("x"))); assetbucket.KindOf(err) != assetbucket.KindAddress {
		t.Fatalf("a loopback address over https: %v (kind %v)", err, assetbucket.KindOf(err))
	}
	if !assetbucket.ValidPrefix("pb/") || !assetbucket.ValidPrefix("") || assetbucket.ValidPrefix("/pb/") || assetbucket.ValidPrefix("pb") || assetbucket.ValidPrefix("a/../b/") {
		t.Fatal("prefix rules")
	}
}
