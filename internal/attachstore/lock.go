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

// BetweenDeletes is how long to leave the lock for deletes alone between two batches,
// so that a backup that waits for it gets it.
const BetweenDeletes = 3 * lockEvery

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

// Who wants the lock takes the turn first, waits for the lock with it, and gives the
// turn back. So a delete that waits for a backup keeps the next backup from getting in
// before it, and backups one after another never hold deletes off for good.

// ShareDeletes holds off deletes, together with others who do: a backup takes
// it before the snapshot of the database and keeps it until the files are
// copied. It waits until ctx ends: ErrLocked. While a delete waits for a backup that
// runs, that is until this backup has ended.
func (s *Store) ShareDeletes(ctx context.Context) (*Lock, error) { return s.lock(ctx, false) }

// LockDeletes takes the lock for deletes alone, for one batch of deletes: it
// waits for who shares it, until ctx ends: ErrLocked.
func (s *Store) LockDeletes(ctx context.Context) (*Lock, error) { return s.lock(ctx, true) }

func (s *Store) lock(ctx context.Context, alone bool) (*Lock, error) {
	// Never made in a folder that is not the store's.
	if err := s.Check(); err != nil {
		return nil, err
	}
	turn, err := s.wait(ctx, turnFile, alone)
	if err != nil {
		return nil, err
	}
	defer turn.Release()
	return s.wait(ctx, lockFile, alone)
}

// makeLockFiles makes the files of the lock with the folder. Where that fails they are
// made when the lock is first taken.
func (s *Store) makeLockFiles() {
	for _, name := range []string{turnFile, lockFile} {
		if f, err := openLockFile(filepath.Join(s.dir, name)); err == nil {
			f.Close()
		}
	}
}

// wait takes the lock of one file.
func (s *Store) wait(ctx context.Context, name string, alone bool) (*Lock, error) {
	// Its own open file each time: the lock belongs to that, so two callers in
	// one process hold each other off as two processes do.
	f, err := openLockFile(filepath.Join(s.dir, name))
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
