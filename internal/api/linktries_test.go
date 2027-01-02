package api

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Tries that run hold the places that are left; the others wait, and are told a few seconds when that is too long.
func TestTriesAtALinkWaitForEachOther(t *testing.T) {
	t.Parallel()
	l := newLinkTries(time.Now)
	l.wait = 50 * time.Millisecond
	var ends []func(bool)
	for range linkTriesPair {
		end, err := l.begin(t.Context(), "L", "a")
		if err != nil {
			t.Fatal(err)
		}
		ends = append(ends, end)
	}
	var wait *linkWaitError
	if _, err := l.begin(t.Context(), "L", "a"); !errors.As(err, &wait) || wait.wait != linkTryAgain {
		t.Fatalf("%v", err)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.begin(gone, "L", "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if end, err := l.begin(t.Context(), "L", "b"); err != nil {
		t.Fatal(err)
	} else {
		end(false)
	}
	l.wait = time.Minute
	got := make(chan error, 1)
	go func() {
		end, err := l.begin(t.Context(), "L", "a")
		if err == nil {
			end(false)
		}
		got <- err
	}()
	ends[0](false)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	for _, end := range ends[1:] {
		end(true)
	}
	end, err := l.begin(t.Context(), "L", "a") // the one that is left
	if err != nil {
		t.Fatal(err)
	}
	// One that waits for it is refused for the window when it was wrong.
	go func() {
		_, err := l.begin(t.Context(), "L", "a")
		got <- err
	}()
	end(true)
	if err := <-got; !errors.As(err, &wait) || wait.wait < linkTriesWindow-time.Minute {
		t.Fatalf("%v", err)
	}
	if len(l.running) != 0 || l.waiting != 0 {
		t.Fatalf("%v, %d", l.running, l.waiting)
	}
}
