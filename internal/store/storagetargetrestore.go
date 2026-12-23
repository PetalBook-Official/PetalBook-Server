package store

import (
	"context"
	"strings"
	"time"
)

// RestoreInstallationAccessLost is the other half of MarkInstallationAccessLost:
// the owner's remotes that lost access through an installation get it back (the
// installation is no longer suspended). They are "ok" again, with no error; the
// next sync says if they are not. It reports the ids of the spaces restored.
// Spaces that are open are fetched again by the caller.
func RestoreInstallationAccessLost(ctx context.Context, q Q, provider string, id int64, o InstallOwner, now time.Time) ([]string, error) {
	if !o.Valid() {
		return nil, nil
	}
	var ids []string
	err := atomically(ctx, q, func(q Q) error {
		ids = nil
		oc, oa := ownersSpace(o)
		rows, err := q.Query(ctx, `SELECT DISTINCT r.space_id FROM remotes r JOIN spaces s ON s.id = r.space_id
			WHERE `+onInstallation+` AND r.state = ? AND r.error_kind = ? AND `+oc, append([]any{id, provider, RemoteError, AccessLost}, oa...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, sid)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for rest := ids; len(rest) > 0; {
			n := min(len(rest), 500)
			marks := strings.Repeat(",?", n-1)
			args := []any{RemoteOK, ms(now), id, provider, RemoteError, AccessLost}
			sargs := []any{RemoteOK, RemoteError}
			for _, sid := range rest[:n] {
				args = append(args, sid)
				sargs = append(sargs, sid)
			}
			if _, err := q.Exec(ctx, `UPDATE remotes SET state = ?, error_kind = '', last_error = '', updated = ?
				WHERE installation_id = ? AND provider = ? AND state = ? AND error_kind = ? AND space_id IN (?`+marks+`)`, args...); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `UPDATE spaces SET remote_state = ? WHERE remote_state = ? AND id IN (?`+marks+`)
				AND NOT EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = spaces.id AND r.role = 'content' AND r.state = 'error')`, sargs...); err != nil {
				return err
			}
			rest = rest[n:]
		}
		return nil
	})
	return ids, err
}

// RestoreTargetAccessLost does the same for every remote at one target of the
// site, whatever tenant its space is in: the target is reached again, by another
// installation maybe.
func RestoreTargetAccessLost(ctx context.Context, q Q, targetID string, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		// The spaces first: which they are is read from the remotes as they were.
		if _, err := q.Exec(ctx, `UPDATE spaces SET remote_state = ? WHERE remote_state = ?
			AND EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = spaces.id AND r.target_id = ? AND r.state = ? AND r.error_kind = ?)
			AND NOT EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = spaces.id AND r.role = 'content' AND r.state = ? AND NOT (r.target_id = ? AND r.error_kind = ?))`,
			RemoteOK, RemoteError, targetID, RemoteError, AccessLost, RemoteError, targetID, AccessLost); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `UPDATE remotes SET state = ?, error_kind = '', last_error = '', updated = ? WHERE target_id = ? AND state = ? AND error_kind = ?`,
			RemoteOK, ms(now), targetID, RemoteError, AccessLost)
		return err
	})
}

// rejoinTargets sets the remotes of a space that comes out of the recycle bin
// to the installation their storage target is reached by now: the App may have
// been installed again meanwhile, and what the bin keeps was not changed with
// the others. Where the target works, a loss of access noted before is over.
func rejoinTargets(ctx context.Context, q Q, spaceID string, now time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE remotes SET installation_id = (SELECT t.installation_id FROM storage_targets t WHERE t.id = remotes.target_id)
		WHERE space_id = ? AND target_id <> '' AND installation_id <> 0
		AND EXISTS (SELECT 1 FROM storage_targets t WHERE t.id = remotes.target_id AND t.installation_id <> 0)`, spaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE remotes SET state = ?, error_kind = '', last_error = '', updated = ?
		WHERE space_id = ? AND state = ? AND error_kind = ? AND EXISTS (SELECT 1 FROM storage_targets t WHERE t.id = remotes.target_id AND t.state = ?)`,
		RemoteOK, ms(now), spaceID, RemoteError, AccessLost, TargetOK)
	return err
}
