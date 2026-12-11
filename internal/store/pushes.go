package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Why a space has no hook or no coverage (RemotePush.Reason).
const (
	PushNoPermission    = "no_permission"
	PushAppNotInstalled = "app_not_installed"
)

// RemotePush kinds: a hook of the space's own at a forge, or the GitHub App's push events.
const (
	PushKindApp = "app"
)

// RemotePush is what a space knows of being told about pushes (5.6, table
// remote_pushes). The secret is still sealed here.
type RemotePush struct {
	SpaceID      string
	Kind         string // "gitlab", "gitea" or PushKindApp
	HookID       string // "" when no hook is kept
	HookURL      string
	ForgeHook    string // the hook's id at the forge
	SecretEnc    string
	Reason       string
	Created      time.Time
	LastDelivery time.Time
	PushedAt     time.Time
	// Silent: a poll found commits no delivery had announced.
	Silent bool
}

const pushCols = `space_id, kind, hook_id, hook_url, forge_hook, secret_enc, reason, created, last_delivery, pushed_at, silent`

func scanPush(row interface{ Scan(...any) error }) (*RemotePush, error) {
	var p RemotePush
	var created, last, pushed, silent int64
	if err := row.Scan(&p.SpaceID, &p.Kind, &p.HookID, &p.HookURL, &p.ForgeHook, &p.SecretEnc, &p.Reason, &created, &last, &pushed, &silent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	p.Created, p.LastDelivery, p.PushedAt, p.Silent = pushTime(created), pushTime(last), pushTime(pushed), silent != 0
	return &p, nil
}

func pushTime(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return fromMS(v)
}

// GetRemotePush returns what a space knows of pushes, or ErrNotFound: one read
// of the primary key.
func GetRemotePush(ctx context.Context, q Q, spaceID string) (*RemotePush, error) {
	return scanPush(q.QueryRow(ctx, `SELECT `+pushCols+` FROM remote_pushes WHERE space_id = ?`, spaceID))
}

// The statements of a delivery, as constants so that a test can ask the
// database for their plans. Each repeats what its partial index covers
// (hook_id <> ”, repo_id <> 0): SQLite uses the index only then.
const (
	PushByHookSQL   = `SELECT ` + pushCols + ` FROM remote_pushes WHERE hook_id = ? AND hook_id <> ''`
	AppFollowersSQL = `SELECT space_id FROM remotes WHERE repo_id = ? AND repo_id <> 0 AND role = 'content' AND provider = ? AND branch = ? AND url <> ''`
)

// GetRemotePushByHook returns the row a delivery's hook names, or ErrNotFound:
// one read of a unique index.
func GetRemotePushByHook(ctx context.Context, q Q, hookID string) (*RemotePush, error) {
	if hookID == "" {
		return nil, ErrNotFound
	}
	return scanPush(q.QueryRow(ctx, PushByHookSQL, hookID))
}

// PutRemotePush writes the hook (or the reason there is none, or the coverage by
// the App) of a space. The delivery times start again: a new hook has had none.
func PutRemotePush(ctx context.Context, q Q, p RemotePush) error {
	_, err := q.Exec(ctx, `INSERT INTO remote_pushes(`+pushCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (space_id) DO UPDATE SET kind = excluded.kind, hook_id = excluded.hook_id, hook_url = excluded.hook_url,
		forge_hook = excluded.forge_hook, secret_enc = excluded.secret_enc, reason = excluded.reason, created = excluded.created,
		last_delivery = 0, silent = 0`,
		p.SpaceID, p.Kind, p.HookID, p.HookURL, p.ForgeHook, p.SecretEnc, p.Reason, pushMS(p.Created), pushMS(p.LastDelivery), pushMS(p.PushedAt), 0)
	return err
}

func pushMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// DeleteRemotePush forgets what a space knew of pushes (its remote was replaced
// or removed).
func DeleteRemotePush(ctx context.Context, q Q, spaceID string) error {
	_, err := q.Exec(ctx, `DELETE FROM remote_pushes WHERE space_id = ?`, spaceID)
	return err
}

// NoteDelivery records a good delivery of a space: its time (the space is told
// of pushes again if it was silent), and with pushed the push too (the space
// was not open to pull at once). One upsert.
func NoteDelivery(ctx context.Context, q Q, spaceID string, at time.Time, pushed bool) error {
	p := int64(0)
	if pushed {
		p = ms(at)
	}
	_, err := q.Exec(ctx, `INSERT INTO remote_pushes(space_id, last_delivery, pushed_at) VALUES (?,?,?)
		ON CONFLICT (space_id) DO UPDATE SET last_delivery = excluded.last_delivery, silent = 0,
		pushed_at = CASE WHEN excluded.pushed_at = 0 THEN remote_pushes.pushed_at ELSE excluded.pushed_at END`, spaceID, ms(at), p)
	return err
}

// NoteMissed records that a poll found commits no delivery had announced, for a
// space that had been told of pushes: it is not trusted until the next good
// delivery. It reports whether the space was trusted.
func NoteMissed(ctx context.Context, q Q, spaceID string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE remote_pushes SET silent = 1 WHERE space_id = ? AND last_delivery <> 0 AND silent = 0`, spaceID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// AppFollowers lists the spaces that follow the branch of a GitHub repository
// (through an installation, or by a person's connection to a repository the
// App is installed on): the one indexed lookup a push event of the App costs
// (remotes_repo, then the few rows it names).
func AppFollowers(ctx context.Context, q Q, provider string, repoID int64, branch string) ([]string, error) {
	rows, err := q.Query(ctx, AppFollowersSQL, repoID, provider, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
