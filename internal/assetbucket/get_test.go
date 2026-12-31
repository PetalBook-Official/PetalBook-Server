package assetbucket_test

import (
	"errors"
	"io"
	"testing"
	"time"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/connections/conntest"
)

// A body that stops arriving, or breaks off, is the bucket being away: nothing waits for
// it for ever.
func TestABodyThatStallsOrBreaksIsTheBucketBeingAway(t *testing.T) {
	for name, fault := range map[string]conntest.FileFaults{
		"stalls": {Stall: true, StallAfter: 100},
		"breaks": {Cut: true, CutAfter: 100},
	} {
		t.Run(name, func(t *testing.T) {
			fake := s3fake.New()
			defer fake.Close()
			c, err := assetbucket.New(assetbucket.Config{Endpoint: fake.URL, Region: "eu-1", Bucket: s3fake.Bucket, PathStyle: true,
				AccessKey: s3fake.AccessKey, SecretKey: s3fake.SecretKey}, assetbucket.Options{MaxAttempts: 1, RequestTimeout: 300 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			fake.Set("a", make([]byte, 100000))
			fake.FailGets(&fault)
			body, err := c.Get(ctx, "a", 100000)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			done := make(chan error, 1)
			go func() {
				_, err := io.Copy(io.Discard, body)
				done <- err
			}()
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the read never ends")
			}
			var ce *connections.Error
			if !errors.As(err, &ce) || ce.Code != connections.CodeUnavailable {
				t.Fatalf("%v", err)
			}
		})
	}
}
