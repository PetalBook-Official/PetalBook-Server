package drafts

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

func gitLog(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "log", "--format=%an|%s").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// In single-user mode a draft is written as the space's own author, as before.
func TestSweeperInSingleModeUsesTheSpacesAuthor(t *testing.T) {
	eachState(t, func(t *testing.T, st DB) {
		f := newFixture(t, st, Config{})
		p := f.page("Solo", "one\n")
		f.sp.Flush()
		f.put(p, p.Rev, "two\n")
		f.clk.t = f.clk.t.Add(3 * time.Minute)
		if res := f.svc.Sweep(ctx); res.Applied != 1 {
			t.Fatalf("%+v", res)
		}
		f.sp.Flush()
		if log := gitLog(t, f.sp.Root()); !strings.HasPrefix(log, "PetalBook|Edit Solo\n") {
			t.Fatalf("%s", log)
		}
	})
}
