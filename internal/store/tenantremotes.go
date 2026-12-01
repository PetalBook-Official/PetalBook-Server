package store

import (
	"context"
	"time"
)

// LoseUserRemotesIn marks the remotes of an organisation's spaces that sync
// with a person's own connection (their token at a provider) as having lost
// access, as LoseUserRemotes does for a provider: the person left the
// organisation, so what they connected does not serve its spaces any more. It
// returns the ids of the spaces it reached, for the spaces manager to be told
// once the transaction has committed.
func LoseUserRemotesIn(ctx context.Context, q Q, tenant, userID string, now time.Time) ([]string, error) {
	const mine = `r.cred_user_id = ? AND r.cred_user_id <> '' AND r.url <> '' AND r.cred_type = 'connection' AND r.via = 'user'
		AND r.space_id IN (SELECT s.id FROM spaces s WHERE s.tenant_id = ?)`
	ids, err := strCol(ctx, q, `SELECT DISTINCT r.space_id FROM remotes r WHERE `+mine, userID, tenant)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	if _, err := q.Exec(ctx, `UPDATE remotes SET state = ?, error_kind = ?, last_error = ?, updated = ?
		WHERE cred_user_id = ? AND cred_user_id <> '' AND url <> '' AND cred_type = 'connection' AND via = 'user'
		AND space_id IN (SELECT s.id FROM spaces s WHERE s.tenant_id = ?)`,
		RemoteError, AccessLost, UserLinkLostMessage, ms(now), userID, tenant); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `UPDATE spaces SET remote_state = ? WHERE remote_state <> ? AND tenant_id = ? AND id IN
		(SELECT r.space_id FROM remotes r WHERE r.role = 'content' AND `+mine+`)`,
		RemoteError, RemoteError, tenant, userID, tenant); err != nil {
		return nil, err
	}
	return ids, nil
}
