package store

import (
	"context"
	"time"
)

// MailOutboxRow is a notice that waits in the mail queue and is kept in the
// database until it has been delivered or given up (mail_outbox; only
// notices without a link or token are kept, see internal/auth/mailcfg.go).
type MailOutboxRow struct {
	ID, Kind string
	// Route is whose sender sends it ("" for the site's, else a tenant's id);
	// Owner is the tenant whose allowance it is.
	Route, Owner string
	Security     bool
	To, Subject  string
	Text, HTML   string
	FromName     string
	Queued       time.Time
}

// InsertMailOutbox keeps a notice that was queued.
func InsertMailOutbox(ctx context.Context, q Q, r MailOutboxRow) error {
	_, err := q.Exec(ctx, `INSERT INTO mail_outbox(id, kind, route, owner, security, to_addr, subject, body_text, body_html, from_name, queued)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Kind, r.Route, r.Owner, b2i(r.Security), r.To, r.Subject, r.Text, r.HTML, r.FromName, ms(r.Queued))
	return err
}

// DeleteMailOutbox removes a notice that was delivered, given up or dropped; a
// notice that is not there is not an error.
func DeleteMailOutbox(ctx context.Context, q Q, id string) error {
	_, err := q.Exec(ctx, `DELETE FROM mail_outbox WHERE id = ?`, id)
	return err
}

// DeleteMailOutboxBefore removes the notices queued before t and says how many.
func DeleteMailOutboxBefore(ctx context.Context, q Q, t time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM mail_outbox WHERE queued < ?`, ms(t))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListMailOutbox returns what is kept, oldest first. The table holds what the
// queue accepted (at most its bounds), so it is read whole.
func ListMailOutbox(ctx context.Context, q Q) ([]MailOutboxRow, error) {
	rows, err := q.Query(ctx, `SELECT id, kind, route, owner, security, to_addr, subject, body_text, body_html, from_name, queued FROM mail_outbox ORDER BY queued, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MailOutboxRow
	for rows.Next() {
		var r MailOutboxRow
		var sec, queued int64
		if err := rows.Scan(&r.ID, &r.Kind, &r.Route, &r.Owner, &sec, &r.To, &r.Subject, &r.Text, &r.HTML, &r.FromName, &queued); err != nil {
			return nil, err
		}
		r.Security, r.Queued = sec != 0, fromMS(queued)
		out = append(out, r)
	}
	return out, rows.Err()
}
