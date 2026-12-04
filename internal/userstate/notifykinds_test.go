package userstate_test

import (
	"encoding/json"
	"flag"
	"os"
	"testing"

	"petalbook.app/server/internal/userstate"
)

var updateKinds = flag.Bool("update-kinds", false, "rewrite web/src/i18n/notifyKinds.json from the registry")

// The web app lists the kinds from this file and has a test that each has its
// text in both languages (web/src/i18n/notify.test.ts).
const kindsFile = "../../web/src/i18n/notifyKinds.json"

// TestNotifyKindsListIsCurrent keeps web/src/i18n/notifyKinds.json equal to
// userstate.NotifyKindNames. When a kind is added, this fails until the list
// is regenerated (go test ./internal/userstate -run TestNotifyKindsListIsCurrent
// -update-kinds), and then the web test fails until the kind has its texts.
func TestNotifyKindsListIsCurrent(t *testing.T) {
	t.Parallel()
	want, err := json.MarshalIndent(userstate.NotifyKindNames, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if *updateKinds {
		if err := os.WriteFile(kindsFile, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(kindsFile)
	if err != nil || string(got) != string(want) {
		t.Fatalf("web/src/i18n/notifyKinds.json is not userstate.NotifyKindNames; run: go test ./internal/userstate -run TestNotifyKindsListIsCurrent -update-kinds (%v)", err)
	}
}
