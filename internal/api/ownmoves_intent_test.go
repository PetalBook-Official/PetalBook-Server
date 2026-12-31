package api_test

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// A repository that was made when its answer was lost, or before the server could write
// it down, is the move's own when it is asked for again: a second one is not made.

// endedLater waits as movesEnded, with the clock moved past the waits between tries; the
// server starts again for them to be looked at.
func endedLater(t *testing.T, a *acc, c *client) result {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		r := c.do("GET", movesPath, nil).want(t, 200, "")
		s, _ := r.body["summary"].(map[string]any)
		if s != nil && s["waiting"] == float64(0) && s["running"] == float64(0) {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("the moves do not end: %s", r.raw)
		}
		if s != nil && s["running"] == float64(0) {
			a.clock.Advance(3 * time.Minute)
			a.restart(t)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func namedMove(id, name, assetsName string) map[string]any {
	ask := map[string]any{"id": id}
	if name != "" {
		ask["name"], ask["assetsName"] = name, assetsName
	}
	return map[string]any{"spaces": []any{ask}, "what": both, "target": myGitHub}
}

// onlyTwo checks that the space moved into the two repositories and no other was made.
func onlyTwo(t *testing.T, a *acc, r result, id, name, assetsName string) {
	t.Helper()
	it := moveOf(t, r, id)
	repo, _ := it["repo"].(map[string]any)
	assets, _ := it["assetsRepo"].(map[string]any)
	if it["state"] != "done" || repo["fullName"] != "tang-gh/"+name || assets["fullName"] != "tang-gh/"+assetsName {
		t.Fatalf("%s", r.raw)
	}
	for _, more := range []string{name + "-2", assetsName + "-2"} {
		if a.fake.Exists("tang-gh/" + more) {
			t.Fatalf("%s was made", more)
		}
	}
}

func TestARepositoryWhoseAnswerWasLostIsNotMadeTwice(t *testing.T) {
	t.Parallel()
	for how, given := range map[string]bool{"automatic": false, "given": true} {
		t.Run(how, func(t *testing.T) {
			eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
				_, tang := ghSetup(t, a)
				rhine := newSpace(t, tang, "Rhine")
				attach(t, tang, rhine, "a.txt")
				name, assetsName := "petalbook-rhine", "petalbook-rhine-assets"
				if given {
					name, assetsName = "river", "river-files"
				}
				var mu sync.Mutex
				lost := map[string]bool{}
				a.fake.LoseCreate = func(_, n string) bool {
					mu.Lock()
					defer mu.Unlock()
					first := !lost[n]
					lost[n] = true
					return first
				}
				ask := namedMove(rhine, "", "")
				if given {
					ask = namedMove(rhine, name, assetsName)
				}
				tang.do("POST", movesPath, ask).want(t, 202, "")
				onlyTwo(t, a, endedLater(t, a, tang), rhine, name, assetsName)
			})
		})
	}
}

func TestAStopBeforeARepositoryIsWrittenDownMakesNoSecond(t *testing.T) {
	t.Parallel()
	for how, given := range map[string]bool{"automatic": false, "given": true} {
		t.Run(how, func(t *testing.T) {
			eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
				_, tang := ghSetup(t, a)
				rhine := newSpace(t, tang, "Rhine")
				attach(t, tang, rhine, "a.txt")
				name, assetsName := "petalbook-rhine", "petalbook-rhine-assets"
				ask := namedMove(rhine, "", "")
				if given {
					name, assetsName = "river", "river-files"
					ask = namedMove(rhine, name, assetsName)
				}
				g.hold("own:made")
				defer g.release()
				tang.do("POST", movesPath, ask).want(t, 202, "")
				<-g.at
				a.h.Close()
				g.release()
				a.restart(t)
				onlyTwo(t, a, endedLater(t, a, tang), rhine, name, assetsName)
			})
		})
	}
}

// Somebody's own empty repository, made before the server asked for one of that name, is
// left alone.
func TestAnEmptyRepositoryThatWasThereIsNotTaken(t *testing.T) {
	t.Parallel()
	eachAccountsOwn(t, gateOpts, func(t *testing.T, a *acc, g *moveGate) {
		_, tang := ghSetup(t, a)
		rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
		attach(t, tang, rhine, "a.txt")
		attach(t, tang, elbe, "a.txt")
		theirs := a.fake.AddRepo("tang-gh", "petalbook-rhine", true)
		river := a.fake.AddRepo("tang-gh", "river", true)
		a.clock.Advance(time.Hour)
		// The server stops after asking, and asks again.
		var mu sync.Mutex
		lost := map[string]bool{}
		a.fake.LoseCreate = func(_, n string) bool {
			mu.Lock()
			defer mu.Unlock()
			first := !lost[n]
			lost[n] = true
			return first
		}
		tang.do("POST", movesPath, namedMove(rhine, "", "")).want(t, 202, "")
		tang.do("POST", movesPath, namedMove(elbe, "river", "river-files")).want(t, 202, "")
		r := endedLater(t, a, tang)
		it := moveOf(t, r, rhine)
		if repo, _ := it["repo"].(map[string]any); it["state"] != "done" || repo["fullName"] != "tang-gh/petalbook-rhine-2" {
			t.Fatalf("%s", r.raw)
		}
		if it := moveOf(t, r, elbe); it["state"] != "failed" || !strings.Contains(r.raw, "name_taken") {
			t.Fatalf("%s", r.raw)
		}
		for _, full := range []string{theirs.Owner + "/" + theirs.Name, river.Owner + "/" + river.Name} {
			if got := gitOut(t, a.fake.BareDir(full), "for-each-ref"); got != "" {
				t.Fatalf("something was pushed to %s: %q", full, got)
			}
		}
	})
}
