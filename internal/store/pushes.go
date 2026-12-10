package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Why a space has no hook (RemotePush.Reason).
const PushNoPermission = "no_permission"

// RemotePush is what a space knows of being told about pushes (5.6, table
// remote_pushes). The secret is still sealed here.
type RemotePush struct {
	SpaceID      string
	HookID       string // "" when no hook is kept
	Kind         string // "github", "gitlab" or "gitea"
	ForgeHook    string // the hook's id at the forge
	SecretEnc    string
	Reason       string
	Created      time.Time
	LastDelivery time.Time
	PushedAt     time.Time
	ServerPushed time.Time
}

const pushCols = `space_id, hook_id, kind, forge_hook, secret_enc, reason, created, last_delivery, pushed_at, server_pushed`

func scanPush(row interface{ Scan(...any) error }) (*RemotePush, error) {
	var p RemotePush
	var created, last, pushed, server int64
	if err := row.Scan(&p.SpaceID, &p.HookID, &p.Kind, &p.ForgeHook, &p.SecretEnc, &p.Reason, &created, &last, &pushed, &server); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	p.Created, p.LastDelivery, p.PushedAt, p.ServerPushed = pushTime(created), pushTime(last), pushTime(pushed), pushTime(server)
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

// GetRemotePushByHook returns the row a delivery's hook names, or ErrNotFound:
// one read of a unique index.
func GetRemotePushByHook(ctx context.Context, q Q, hookID string) (*RemotePush, error) {
	if hookID == "" {
		return nil, ErrNotFound
	}
	return scanPush(q.QueryRow(ctx, `SELECT `+pushCols+` FROM remote_pushes WHERE hook_id = ?`, hookID))
}

// PutRemotePush writes the hook (or the reason there is none) of a space, and
// keeps the delivery times it had.
func PutRemotePush(ctx context.Context, q Q, p RemotePush) error {
	_, err := q.Exec(ctx, `INSERT INTO remote_pushes(`+pushCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (space_id) DO UPDATE SET hook_id = excluded.hook_id, kind = excluded.kind, forge_hook = excluded.forge_hook,
		secret_enc = excluded.secret_enc, reason = excluded.reason, created = excluded.created,
		last_delivery = 0, server_pushed = remote_pushes.server_pushed`,
		p.SpaceID, p.HookID, p.Kind, p.ForgeHook, p.SecretEnc, p.Reason, syncMS(p.Created), syncMS(p.LastDelivery), syncMS(p.PushedAt), syncMS(p.ServerPushed))
	return err
}

// DeleteRemotePush forgets what a space knew of pushes (its remote was replaced
// or removed).
func DeleteRemotePush(ctx context.Context, q Q, spaceID string) error {
	_, err := q.Exec(ctx, `DELETE FROM remote_pushes WHERE space_id = ?`, spaceID)
	return err
}

// NoteDelivery records a good delivery of a space: its time, and with pushed
// the push too (the space was not open to pull at once). One upsert.
func NoteDelivery(ctx context.Context, q Q, spaceID string, at time.Time, pushed bool) error {
	p := int64(0)
	if pushed {
		p = ms(at)
	}
	_, err := q.Exec(ctx, `INSERT INTO remote_pushes(space_id, last_delivery, pushed_at) VALUES (?,?,?)
		ON CONFLICT (space_id) DO UPDATE SET last_delivery = excluded.last_delivery,
		pushed_at = CASE WHEN excluded.pushed_at = 0 THEN remote_pushes.pushed_at ELSE excluded.pushed_at END`, spaceID, ms(at), p)
	return err
}

// NoteServerPush records that the server itself pushed to the space.
func NoteServerPush(ctx context.Context, q Q, spaceID string, at time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO remote_pushes(space_id, server_pushed) VALUES (?,?)
		ON CONFLICT (space_id) DO UPDATE SET server_pushed = excluded.server_pushed`, spaceID, ms(at))
	return err
}

// AppFollowers lists the spaces that follow the branch of a repository
// through a GitHub installation (via "app"): the one indexed lookup a push
// event of the App costs (remotes_repo, then the few rows it names).
func AppFollowers(ctx context.Context, q Q, repoID int64, branch string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT space_id FROM remotes WHERE repo_id = ? AND role = 'content' AND provider = 'github' AND via = 'app' AND branch = ? AND url <> ''`, repoID, branch)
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
