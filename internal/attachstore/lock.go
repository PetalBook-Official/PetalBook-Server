package attachstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// lockEvery is how often a lock that is held is asked for again.
const lockEvery = 50 * time.Millisecond

var errBusy = errors.New("busy")

// Lock is the lock for deletes, held. It goes with the process, so a crash
// never leaves it held.
type Lock struct {
	once sync.Once
	f    *os.File
	err  error
}

// Release gives the lock back. Calling it again does nothing.
func (l *Lock) Release() error {
	l.once.Do(func() { l.err = unlockFile(l.f) })
	return l.err
}

// ShareDeletes holds off deletes, together with others who do: a backup takes
// it before the snapshot of the database and keeps it until the files are
// copied. It waits until ctx ends: ErrLocked.
func (s *Store) ShareDeletes(ctx context.Context) (*Lock, error) { return s.lock(ctx, false) }

// LockDeletes takes the lock for deletes alone, for one batch of deletes: it
// waits for who shares it, until ctx ends: ErrLocked.
func (s *Store) LockDeletes(ctx context.Context) (*Lock, error) { return s.lock(ctx, true) }

func (s *Store) lock(ctx context.Context, alone bool) (*Lock, error) {
	// Never made in a folder that is not the store's.
	if err := s.Check(); err != nil {
		return nil, err
	}
	// Its own open file each time: the lock belongs to that, so two callers in
	// one process hold each other off as two processes do.
	f, err := openLockFile(filepath.Join(s.dir, lockFile))
	if err != nil {
		return nil, classify(err)
	}
	for {
		err := lockNow(f, alone)
		if err == nil {
			return &Lock{f: f}, nil
		}
		if !errors.Is(err, errBusy) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("%w: %w", ErrLocked, ctx.Err())
		case <-time.After(lockEvery):
		}
	}
}
