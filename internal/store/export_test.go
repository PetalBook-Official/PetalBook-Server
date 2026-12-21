package store

import (
	"context"
	"database/sql"
	"sync"

	"petalbook.app/core/client/userstate"
)

// SetDraftRaceHook makes every PutDraft call fn between reading the current
// draft and writing the new one; nil removes it.
func SetDraftRaceHook(fn func()) { userstate.SetDraftRaceHook(fn) }

// SetEmailInsertRaceHook makes every SetPrimaryEmail call fn with its
// transaction between its check of who holds the address and its insert; nil
// removes it.
func SetEmailInsertRaceHook(fn func(Q)) { testHookBeforeEmailInsert = fn }

// ReloadCustomRoles reads again whether any custom role exists, as Open does.
func (s *Store) ReloadCustomRoles() error { return s.loadCustomRoles(context.Background()) }

// SetPrimaryRaceHook makes every MakePrimaryEmail call fn with its
// transaction after it demoted the old primary and before it promotes the
// address; nil removes it.
func SetPrimaryRaceHook(fn func(Q)) { testHookBeforePrimarySet = fn }

// recorder is a runner that keeps the text of every statement it runs.
type recorder struct {
	runner
	mu  *sync.Mutex
	log *[]string
}

func (r recorder) note(q string) {
	r.mu.Lock()
	*r.log = append(*r.log, q)
	r.mu.Unlock()
}

func (r recorder) ExecContext(ctx context.Context, q string, a ...any) (sql.Result, error) {
	r.note(q)
	return r.runner.ExecContext(ctx, q, a...)
}

func (r recorder) QueryContext(ctx context.Context, q string, a ...any) (*sql.Rows, error) {
	r.note(q)
	return r.runner.QueryContext(ctx, q, a...)
}

func (r recorder) QueryRowContext(ctx context.Context, q string, a ...any) *sql.Row {
	r.note(q)
	return r.runner.QueryRowContext(ctx, q, a...)
}

// RecordingQ is a Q of the store that keeps the text of every statement it runs: the statements so far are
// what the returned function gives.
func (s *Store) RecordingQ() (Q, func() []string) {
	var mu sync.Mutex
	var log []string
	b := s.Q().(bound)
	b.r = recorder{b.r, &mu, &log}
	if b.reads != nil {
		b.reads = recorder{b.reads, &mu, &log}
	}
	return b, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), log...)
	}
}

// ForgetNoted forgets what NoteActive and NoteWrite remember, as a restart does.
func (s *Store) ForgetNoted() {
	s.people.mu.Lock()
	s.people.active, s.people.counted, s.people.wrote = nil, nil, nil
	s.people.mu.Unlock()
}

// RoleNameClash is roleNameClash: what a unique violation of a role's write is reported as.
var RoleNameClash = roleNameClash
