package spaces

import (
	"os"
	"testing"

	"petalbook.app/server/internal/store/storetest"
)

// The file a space's history is bundled into is made new for each call, so two
// exports at the same moment never write the same file.
func TestBundleTempFilesAreNeverShared(t *testing.T) {
	t.Parallel()
	m := testManager(t, storetest.Open(t, "sqlite"))
	if err := os.MkdirAll(m.exportsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for range 2000 {
		p, err := m.bundleTemp("EX")
		if err != nil {
			t.Fatal(err)
		}
		if seen[p] {
			t.Fatalf("%s was handed out twice", p)
		}
		seen[p] = true
	}
}
