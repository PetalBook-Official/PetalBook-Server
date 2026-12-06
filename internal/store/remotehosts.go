package store

import (
	"context"
	"strings"
	"time"
)

// What is known of a remote host (milestone 3.6, "Partial sync is automatic"):
// whether it can filter a fetch. The rows are the server's, not a tenant's: a
// host is the same host for everyone.

// The answers a host's row can hold.
const (
	PartialYes     = "yes"
	PartialNo      = "no"
	PartialUnknown = "unknown"
)

// RemoteHost is one host and what was found of it.
type RemoteHost struct {
	Host    string
	Partial string
	Checked time.Time
}

// ListRemoteHosts is every host known, by name.
func ListRemoteHosts(ctx context.Context, q Q) ([]RemoteHost, error) {
	rows, err := q.Query(ctx, `SELECT host, partial, checked FROM remote_hosts ORDER BY host`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RemoteHost
	for rows.Next() {
		var h RemoteHost
		var ck int64
		if err := rows.Scan(&h.Host, &h.Partial, &ck); err != nil {
			return nil, err
		}
		if ck > 0 {
			h.Checked = fromMS(ck)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// PutRemoteHost records what a check of a host found, replacing what was there.
func PutRemoteHost(ctx context.Context, q Q, h RemoteHost) error {
	_, err := q.Exec(ctx, `INSERT INTO remote_hosts(host, partial, checked) VALUES (?, ?, ?)
		ON CONFLICT (host) DO UPDATE SET partial = excluded.partial, checked = excluded.checked`, h.Host, h.Partial, ms(h.Checked))
	return err
}

// RemoteOnHost is a space's remote that is on a host: what a check of the host
// is made with.
type RemoteOnHost struct {
	SpaceID, URL string
}

// RemotesLike lists up to limit working content remotes whose address contains
// the text (the caller compares the host exactly: LIKE only narrows the rows).
func RemotesLike(ctx context.Context, q Q, text string, limit int) ([]RemoteOnHost, error) {
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text)
	rows, err := q.Query(ctx, `SELECT space_id, url FROM remotes WHERE role = 'content' AND state = 'ok' AND url LIKE ? ESCAPE '\' ORDER BY updated DESC LIMIT ?`, "%"+esc+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RemoteOnHost
	for rows.Next() {
		var r RemoteOnHost
		if err := rows.Scan(&r.SpaceID, &r.URL); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
