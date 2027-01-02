package api

import (
	"context"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/ratelimit"
)

// Wrong passwords of a link: from one address at one link, from one address at any,
// and at one link from anywhere. Past the last an address still has a few tries of
// its own, so that nobody shuts a link for those who know its password.
const (
	linkTriesWindow = 15 * time.Minute
	linkTriesPair   = 10
	linkTriesAddr   = 30
	linkTriesLink   = 100
	linkTriesPast   = 3
)

// How long a try waits for those that run, how many wait at once, and when one that
// found no turn is to come again.
const (
	linkTryWait    = 15 * time.Second
	linkTryWaiting = 1000
	linkTryAgain   = 5 * time.Second
)

// linkTries counts the wrong passwords of links. A try that runs is not a wrong one,
// but it may become one: no more run at once than may still be wrong, and the others
// wait for their turn.
type linkTries struct {
	wrong *ratelimit.Lockout
	wait  time.Duration

	mu      sync.Mutex
	running map[string]int
	waiting int
	ended   chan struct{} // closed when a try ends, and made anew
}

func newLinkTries(now func() time.Time) *linkTries {
	return &linkTries{wrong: ratelimit.NewLockout(maxGateKeys, now).OnFull(ratelimit.Overflow), wait: linkTryWait,
		running: map[string]int{}, ended: make(chan struct{})}
}

type triedAt struct{ pair, addr, link string }

func triesOf(link, addr string) triedAt {
	return triedAt{"both " + link + " " + addr, "from " + addr, "link " + link}
}

// begin waits until a try may run. end is called with whether the password was wrong;
// a try that came to nothing was not. A *linkWaitError says when to come again.
func (l *linkTries) begin(ctx context.Context, link, addr string) (end func(wrong bool), err error) {
	k := triesOf(link, addr)
	l.mu.Lock()
	defer l.mu.Unlock()
	var late <-chan time.Time
	for {
		run, wait := l.mayRun(k)
		if wait > 0 {
			return nil, &linkWaitError{wait}
		}
		if run {
			break
		}
		if late == nil {
			if l.waiting >= linkTryWaiting {
				return nil, &linkWaitError{linkTryAgain}
			}
			l.waiting++
			defer func() { l.waiting-- }()
			t := time.NewTimer(l.wait)
			defer t.Stop()
			late = t.C
		}
		ended := l.ended
		l.mu.Unlock()
		select {
		case <-ended:
		case <-late:
			err = &linkWaitError{linkTryAgain}
		case <-ctx.Done():
			err = ctx.Err()
		}
		l.mu.Lock()
		if err != nil {
			return nil, err
		}
	}
	l.add(k, 1)
	return func(wrong bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.add(k, -1)
		if wrong {
			l.wrong.Fail(k.pair, linkTriesPair, linkTriesWindow, 0)
			l.wrong.Fail(k.addr, linkTriesAddr, linkTriesWindow, 0)
			l.wrong.Fail(k.link, linkTriesLink, linkTriesWindow, 0)
		}
		close(l.ended)
		l.ended = make(chan struct{})
	}, nil
}

// mayRun says whether a try may run now, or, with wait, that the address has had its
// wrong ones.
func (l *linkTries) mayRun(k triedAt) (run bool, wait time.Duration) {
	pair, addr, link := l.wrong.Count(k.pair, linkTriesWindow), l.wrong.Count(k.addr, linkTriesWindow), l.wrong.Count(k.link, linkTriesWindow)
	past := func(key string, max int) time.Duration {
		if wait, blocked := l.wrong.Blocked(key, max, linkTriesWindow); blocked {
			return max1s(wait)
		}
		return linkTryAgain
	}
	switch {
	case pair >= linkTriesPair:
		return false, past(k.pair, linkTriesPair)
	case addr >= linkTriesAddr:
		return false, past(k.addr, linkTriesAddr)
	case link >= linkTriesLink && pair >= linkTriesPast:
		return false, past(k.link, linkTriesLink)
	}
	most := linkTriesPair
	if link+l.running[k.link] >= linkTriesLink {
		most = linkTriesPast
	}
	return pair+l.running[k.pair] < most && addr+l.running[k.addr] < linkTriesAddr, 0
}

func max1s(d time.Duration) time.Duration { return max(d, time.Second) }

func (l *linkTries) add(k triedAt, n int) {
	for _, key := range []string{k.pair, k.addr, k.link} {
		if l.running[key] += n; l.running[key] <= 0 {
			delete(l.running, key)
		}
	}
}

// forget forgets the tries at a password that is another one now.
func (l *linkTries) forget(link string) {
	l.wrong.ResetWhere(func(key string) bool {
		return key == "link "+link || strings.HasPrefix(key, "both "+link+" ")
	})
}
