//go:build linux || darwin || freebsd

package attachstore

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const lockHelper = "ATTACHSTORE_LOCK_HELPER"

// TestLockHelper is the other process of TestTwoProcessesAtTheLock: it takes
// the lock it is told to, says so, and holds it until it is killed.
func TestLockHelper(t *testing.T) {
	dir := os.Getenv(lockHelper)
	if dir == "" {
		t.Skip("only run by TestTwoProcessesAtTheLock")
	}
	s, err := Open(dir, Options{New: true})
	if err != nil {
		t.Fatal(err)
	}
	take := s.LockDeletes
	if os.Getenv(lockHelper+"_SHARED") != "" {
		take = s.ShareDeletes
	}
	if _, err := take(context.Background()); err != nil {
		t.Fatal(err)
	}
	os.Stdout.WriteString("held\n")
	time.Sleep(time.Minute)
}

// hold starts a process that holds the lock, and ends it on the returned call.
func hold(t *testing.T, s *Store, shared string) (kill func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelper$")
	cmd.Env = append(os.Environ(), lockHelper+"="+s.dir, lockHelper+"_SHARED="+shared)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill = func() { cmd.Process.Kill(); cmd.Wait() }
	t.Cleanup(kill)
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "held\n" {
		t.Fatalf("the helper said %q: %v", line, err)
	}
	return kill
}

func TestTwoProcessesAtTheLock(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	take := func(f func(context.Context) (*Lock, error)) error {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		l, err := f(ctx)
		if err == nil {
			err = l.Release()
		}
		return err
	}

	// A backup holds it: another may, a delete waits.
	kill := hold(t, s, "1")
	if err := take(s.ShareDeletes); err != nil {
		t.Fatal(err)
	}
	err := take(s.LockDeletes)
	is(t, err, ErrLocked, context.DeadlineExceeded)
	// The process ends without giving it back.
	kill()
	if err := take(s.LockDeletes); err != nil {
		t.Fatal(err)
	}

	// A delete holds it: a backup waits, and goes on when it is given back.
	kill = hold(t, s, "")
	is(t, take(s.ShareDeletes), ErrLocked)
	is(t, take(s.LockDeletes), ErrLocked)
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		l, err := s.ShareDeletes(ctx)
		if err == nil {
			err = l.Release()
		}
		done <- err
	}()
	kill()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestTheLockInOneProcess(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	ctx := context.Background()
	l, err := s.LockDeletes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = s.ShareDeletes(short)
	is(t, err, ErrLocked)
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("released twice: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(s.dir, "deletes.lock")); err != nil || fi.Mode() != 0o600 {
		t.Fatal(fi.Mode(), err)
	}
}

// Backups that overlap, one after another, do not hold a delete off: it is next once
// the one that runs has ended.
func TestADeleteComesBetweenBackups(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	first, err := s.ShareDeletes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var had atomic.Bool
	done := make(chan error, 1)
	go func() {
		l, err := s.LockDeletes(ctx)
		if err == nil {
			had.Store(true)
			err = l.Release()
		}
		done <- err
	}()
	// Once the delete waits nobody else gets in.
	for {
		short, cancel := context.WithTimeout(ctx, 2*lockEvery)
		l, err := s.ShareDeletes(short)
		cancel()
		if err != nil {
			is(t, err, ErrLocked)
			break
		}
		l.Release()
	}
	if had.Load() {
		t.Fatal("a delete ran during a backup")
	}
	next := make(chan bool, 1)
	go func() {
		l, err := s.ShareDeletes(ctx)
		if err == nil {
			l.Release()
		}
		next <- had.Load()
	}()
	time.Sleep(2 * lockEvery)
	first.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !<-next {
		t.Fatal("the next backup came before the delete that waited")
	}
	if err := s.List(ctx, func(e Entry) error { t.Errorf("listed: %+v", e); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestAFifoIsNotWaitedFor(t *testing.T) {
	t.Parallel()
	s := newStore(t, nil)
	put(t, s, spaceA, data("x"))
	name := NewObjectID()
	if err := syscall.Mkfifo(filepath.Join(s.dir, spaceA, name), 0o600); err != nil {
		t.Skip(err)
	}
	_, _, err := s.Open(spaceA, name)
	is(t, err, ErrNotRegular)
	up := upload(t, s, "")
	up.Path = filepath.Join(s.dir, spaceA, name)
	_, err = s.Put(context.Background(), spaceB, []File{up})
	if !errors.Is(err, ErrNotRegular) {
		t.Fatal(err)
	}
}
