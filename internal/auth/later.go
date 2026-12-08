package auth

import (
	"context"
	"sync"
	"time"
)

// What runs after an answer runs one at a time, in the order it was asked
// for (two resets asked one after the other make their links in that order);
// at most laterMaxPending waits (beyond it the work is dropped and logged, as
// a full mail queue drops a message), each for at most laterTimeout.
const (
	laterMaxPending = 1024
	laterTimeout    = time.Minute
)

type laterJob struct {
	ctx  context.Context
	what string
	f    func(context.Context) error
}

// laterQueue is the work afterAnswer was given. Its goroutine runs while there
// is work and ends when there is none.
type laterQueue struct {
	mu      sync.Mutex
	jobs    []laterJob
	running bool
	wg      sync.WaitGroup
}

// afterAnswer runs f once the caller has answered the request, with the
// request's values but not its cancellation. It is for work whose duration
// would tell something the answer must not (whether an account exists). An
// error is logged with what. Run waits for it before it returns.
func (s *Service) afterAnswer(ctx context.Context, what string, f func(context.Context) error) {
	q := &s.later
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.jobs) >= laterMaxPending {
		s.log.Warn("dropped work after an answer: too much is waiting", "what", what)
		return
	}
	q.jobs = append(q.jobs, laterJob{context.WithoutCancel(ctx), what, f})
	q.wg.Add(1)
	if !q.running {
		q.running = true
		go s.runLater()
	}
}

func (s *Service) runLater() {
	q := &s.later
	for {
		q.mu.Lock()
		if len(q.jobs) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		j := q.jobs[0]
		q.jobs[0] = laterJob{}
		q.jobs = q.jobs[1:]
		q.mu.Unlock()
		ctx, cancel := context.WithTimeout(j.ctx, laterTimeout)
		if err := j.f(ctx); err != nil {
			s.log.Warn("work after an answer failed", "what", j.what, "error", err)
		}
		cancel()
		q.wg.Done()
	}
}

// WaitAfterAnswer waits for the work afterAnswer was given.
func (s *Service) WaitAfterAnswer() { s.later.wg.Wait() }
