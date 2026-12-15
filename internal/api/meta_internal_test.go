package api

import "testing"

// An answer the server cannot read is not passed on as it is: it could carry the version.
func TestMetaWithoutVersionFailsClosed(t *testing.T) {
	if _, err := metaWithoutVersion([]byte("not json")); err == nil {
		t.Fatal("an unreadable answer was accepted")
	}
	got, err := metaWithoutVersion([]byte(`{"version":"abc","maxUpload":1,"spaces":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"maxUpload":1,"spaces":[]}` {
		t.Fatalf("got %s", got)
	}
}
