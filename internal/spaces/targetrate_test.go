package spaces

import (
	"testing"
	"time"
)

func TestTheHourlyCapOfAGitHubTargetHasABurstAndRefills(t *testing.T) {
	t.Parallel()
	var b createBucket
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	// 20 an hour, a burst of 20 at most: as many as the hour has.
	for i := range 20 {
		if _, ok := b.take("T1", 20, 1, 0, now); !ok {
			t.Fatalf("take %d of the burst was refused", i)
		}
	}
	wait, ok := b.take("T1", 20, 1, 0, now)
	if ok || wait < 2*time.Minute+50*time.Second || wait > 3*time.Minute+10*time.Second {
		t.Fatalf("the next: %v %v, want about 3 minutes", wait, ok)
	}
	// Another tenant has its own.
	if _, ok := b.take("T2", 20, 1, 0, now); !ok {
		t.Fatal("another tenant's bucket was empty")
	}
	// One token every three minutes.
	if _, ok := b.take("T1", 20, 1, 0, now.Add(3*time.Minute+time.Second)); !ok {
		t.Fatal("no token after three minutes")
	}
	// Nothing at 0 an hour; a burst no bigger than the hour's number; all or none.
	if wait, ok := b.take("T3", 0, 1, 0, now); ok || wait < time.Hour {
		t.Fatalf("0 an hour: %v %v", wait, ok)
	}
	if _, ok := b.take("T4", 2, 2, 0, now); !ok {
		t.Fatal("two of 2 an hour was refused")
	}
	if _, ok := b.take("T4", 2, 1, 0, now); ok {
		t.Fatal("a third in the burst of 2")
	}
	if _, ok := b.take("T5", 1, 2, 0, now); ok { // 2 asked, a burst of 1: never, and nothing is spent
		t.Fatal("a request bigger than the burst was allowed")
	}
	if _, ok := b.take("T5", 1, 1, 0, now); !ok {
		t.Fatal("the refused request spent the token")
	}
	if _, ok := b.take("T6", 100, 20, 0, now); !ok {
		t.Fatal("the whole burst at once")
	}
	if _, ok := b.take("T6", 100, 2, 0, now); ok {
		t.Fatal("taken from an empty bucket")
	}
}

// What the wait lets through is there to take, to the last fraction of one: a
// move that is claimed and refused has lost its turn.
func TestAWaitThatIsOverIsEnoughToTake(t *testing.T) {
	t.Parallel()
	for _, perHour := range []int{7, 60, 100, 333} {
		for _, step := range []time.Duration{time.Second, 7 * time.Second, 20 * time.Second} {
			var b createBucket
			now := time.Unix(1_800_000_000, 0)
			b.take("k", perHour, burstOf(perHour), 0, now)
			for i := range 2000 {
				wait := b.wait("k", "", false, perHour, now)
				if wait == 0 {
					if left, ok := b.take("k", perHour, 1, reserveOf(perHour), now); !ok {
						t.Fatalf("%d an hour, step %d of %v: let through, and refused for %v", perHour, i, step, left)
					}
				} else if b.wait("k", "", false, perHour, now.Add(wait)) != 0 {
					t.Fatalf("%d an hour, step %d of %v: not over after its own %v", perHour, i, step, wait)
				}
				now = now.Add(step)
			}
		}
	}
}

// What a move that was claimed will take is not offered to the next one, so
// that they get it in the order of their turns, not of their speed.
func TestWhatAClaimedMoveWillTakeIsNotOfferedTwice(t *testing.T) {
	t.Parallel()
	const perHour = 60
	var b createBucket
	now := time.Unix(1_800_000_000, 0)
	b.take("k", perHour, burstOf(perHour)-reserveOf(perHour)-2, 0, now) // two are left for moves
	free := func(id string) bool { return b.wait("k", id, false, perHour, now) == 0 }
	b.expect("k", "both", 2)
	if !free("both") || free("one") {
		t.Fatalf("free for the one that takes two %v, for another %v", free("both"), free("one"))
	}
	b.take("k", perHour, 1, reserveOf(perHour), now)
	b.took("k", "both", 1)
	if !free("both") || free("one") {
		t.Fatal("the second of two is offered to another")
	}
	// One that runs is not held back by one that was claimed after it.
	b.expect("k", "late", 2)
	if !free("both") {
		t.Fatal("a move that runs waits for a later one")
	}
	b.expect("k", "late", 0)
	b.expect("k", "both", 0) // it ended without it
	if !free("one") {
		t.Fatal("what a move did not take is not offered again")
	}
	if len(b.claimed) != 0 {
		t.Fatalf("kept for nobody: %v", b.claimed)
	}
}
