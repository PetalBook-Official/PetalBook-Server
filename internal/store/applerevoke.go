package store

import (
	"context"
	"encoding/json"
	"time"
)

// JobAppleRevoke is the kind of the jobs that give Apple the tokens of a link back that is
// gone (internal/auth/applerevoke.go runs them). Nobody follows them: they are the server's own.
const JobAppleRevoke = "apple.revoke"

// AppleRevocation is the params of such a job.
type AppleRevocation struct {
	Provider string `json:"provider"`
	Subject  string `json:"subject"`
	// Tokens is what the link held, sealed as it was (Link.Tokens).
	Tokens string `json:"tokens"`
}

// revokeAppleTokens puts the job for the tokens of the person's link to Apple, in the
// transaction that removes the link: the link's id, or "" for any. The tokens go with the link,
// so they are kept in the job until Apple has them. The caller wakes the runner.
func revokeAppleTokens(ctx context.Context, q Q, userID, linkID string, now time.Time) error {
	rows, err := q.Query(ctx, `SELECT l.id, l.provider_id, l.subject, l.refresh_enc FROM linked_accounts l JOIN providers p ON p.id = l.provider_id
		WHERE l.user_id = ? AND l.refresh_enc <> '' AND l.access_enc = '' AND p.template = 'apple'`, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var all []AppleRevocation
	for rows.Next() {
		var id string
		var a AppleRevocation
		if err := rows.Scan(&id, &a.Provider, &a.Subject, &a.Tokens); err != nil {
			return err
		}
		if linkID == "" || id == linkID {
			all = append(all, a)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, a := range all {
		params, err := json.Marshal(a)
		if err != nil {
			return err
		}
		if err := InsertJob(ctx, q, Job{ID: NewJobID(now), TenantID: DefaultTenantID, Kind: JobAppleRevoke, SiteOnly: true, Params: params, Created: now}); err != nil {
			return err
		}
	}
	return nil
}
