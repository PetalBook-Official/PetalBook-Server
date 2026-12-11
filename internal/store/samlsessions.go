package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// SAMLSession is what a session made through a SAML provider keeps for single
// logout (see the schema).
type SAMLSession struct {
	SessionID, ProviderID                                            string
	NameID, NameFormat, NameQualifier, SPNameQualifier, SessionIndex string
}

// InsertSAMLSession records it.
func InsertSAMLSession(ctx context.Context, q Q, x SAMLSession) error {
	_, err := q.Exec(ctx, `INSERT INTO saml_sessions(session_id, provider_id, name_id, name_format, name_qualifier, sp_name_qualifier, session_index) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		x.SessionID, x.ProviderID, x.NameID, x.NameFormat, x.NameQualifier, x.SPNameQualifier, x.SessionIndex)
	return err
}

// SAMLSessionOf is the record of a session, nil when it was not made through SAML.
func SAMLSessionOf(ctx context.Context, q Q, sessionID string) (*SAMLSession, error) {
	var x SAMLSession
	err := q.QueryRow(ctx, `SELECT session_id, provider_id, name_id, name_format, name_qualifier, sp_name_qualifier, session_index FROM saml_sessions WHERE session_id = ?`, sessionID).
		Scan(&x.SessionID, &x.ProviderID, &x.NameID, &x.NameFormat, &x.NameQualifier, &x.SPNameQualifier, &x.SessionIndex)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &x, nil
}

// maxLogoutSessions bounds the sessions one logout request ends.
const maxLogoutSessions = 1000

// EndSAMLSessions ends the sessions of the provider with the NameID, the ones
// of the session indexes only when there are any, recording reason for each. It
// returns the people whose sessions ended (each once) and how many sessions
// there were.
func EndSAMLSessions(ctx context.Context, q Q, providerID, nameID string, indexes []string, reason string, at time.Time) ([]string, int, error) {
	query := `SELECT s.id, s.user_id FROM saml_sessions x JOIN sessions s ON s.id = x.session_id WHERE x.provider_id = ? AND x.name_id = ?`
	args := []any{providerID, nameID}
	if len(indexes) > 0 {
		query += ` AND x.session_index IN (?` + strings.Repeat(`, ?`, len(indexes)-1) + `)`
		for _, i := range indexes {
			args = append(args, i)
		}
	}
	rows, err := q.Query(ctx, query+` ORDER BY s.id LIMIT `+itoa(int64(maxLogoutSessions)), args...)
	if err != nil {
		return nil, 0, err
	}
	type pair struct{ id, user string }
	var found []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.id, &p.user); err != nil {
			rows.Close()
			return nil, 0, err
		}
		found = append(found, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, err
	}
	rows.Close()
	var users []string
	seen := map[string]bool{}
	for _, p := range found {
		if err := EndSession(ctx, q, p.id, p.user, reason, at); err != nil {
			return nil, 0, err
		}
		if !seen[p.user] {
			seen[p.user] = true
			users = append(users, p.user)
		}
	}
	return users, len(found), nil
}
