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
