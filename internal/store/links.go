package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// A linked account is a person's account at a provider (linked_accounts): the
// sign-in links of consolidation 5a (signin = 1, no tokens). One person has at
// most one per provider, and one provider's subject belongs to one person.
// An account is found by the provider's own id and the subject, never by the
// issuer string an administrator typed: a second organisation can copy an
// issuer, and must not reach another's accounts.

// Link is a linked account as sign-in uses it.
type Link struct {
	ID, ProviderID, UserID, Subject string
	Login, Email                    string
	// EmailTrusted: the provider's address passed the trust rules at the last sign-in.
	EmailTrusted bool
	SignIn       bool
	// SigninSince is when the link became a way to sign in to the whole account; zero while it is none.
	SigninSince time.Time
	// Scoped: an organization's rule made it, and it signs in to that organization only
	// (MarkLinkScoped). Only ListLinks reads it.
	Scoped   bool
	Label    string
	Created  time.Time
	LastUsed time.Time
	// Tokens is what Sign in with Apple gave, sealed, to be revoked when the link goes; "" for
	// any other link: those that connect repositories hold theirs in RepoLink.
	Tokens string
}

// Errors of InsertLink: the subject is already some other person's link at the
// provider, or the person already has a link at the provider.
var (
	ErrLinkSubjectTaken  = errors.New("store: that account is linked to another person")
	ErrLinkProviderTaken = errors.New("store: the person already has an account linked at that provider")
)

const linkCols = `id, provider_id, user_id, subject, login, email, email_trusted, signin, label, created, last_used, signin_since`

// findLinkCols reads Tokens too: the link of one sign-in does.
const findLinkCols = linkCols + `, CASE WHEN access_enc = '' THEN refresh_enc ELSE '' END`

func scanLink(sc interface{ Scan(...any) error }, more ...any) (*Link, error) {
	var l Link
	var tr, si, cr, lu, since int64
	if err := sc.Scan(append([]any{&l.ID, &l.ProviderID, &l.UserID, &l.Subject, &l.Login, &l.Email, &tr, &si, &l.Label, &cr, &lu, &since}, more...)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	l.EmailTrusted, l.SignIn, l.Created, l.SigninSince = tr != 0, si != 0, fromMS(cr), msOrZero(since)
	if lu != 0 {
		l.LastUsed = fromMS(lu)
	}
	return &l, nil
}

// InsertLink adds a link. A subject that is already some person's at the
// provider is ErrLinkSubjectTaken, a second link of the same person at the
// provider ErrLinkProviderTaken: the unique indexes decide, so two sign-ins at
// once cannot both win. A link that signs in does from Created on.
func InsertLink(ctx context.Context, q Q, l Link) error {
	var since time.Time
	if l.SignIn {
		since = l.Created
	}
	_, err := q.Exec(ctx, `INSERT INTO linked_accounts(`+linkCols+`, updated, refresh_enc) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, l.ProviderID, l.UserID, l.Subject, l.Login, l.Email, b2i(l.EmailTrusted), b2i(l.SignIn), l.Label, ms(l.Created), zeroMS(l.LastUsed), zeroMS(since), ms(l.Created), l.Tokens)
	if on, ok := UniqueOn(err); ok {
		switch {
		case strings.Contains(on, "subject"):
			return ErrLinkSubjectTaken
		case strings.Contains(on, "user_id"):
			return ErrLinkProviderTaken
		}
	}
	return err
}

// FindLink looks a link up by provider id and subject: the one query of a
// sign-in.
func FindLink(ctx context.Context, q Q, providerID, subject string) (*Link, error) {
	var tokens string
	l, err := scanLink(q.QueryRow(ctx, `SELECT `+findLinkCols+` FROM linked_accounts WHERE provider_id = ? AND subject = ?`, providerID, subject), &tokens)
	if err == nil {
		l.Tokens = tokens
	}
	return l, err
}

// FindUserLink looks a person's link at a provider up.
func FindUserLink(ctx context.Context, q Q, providerID, userID string) (*Link, error) {
	return scanLink(q.QueryRow(ctx, `SELECT `+linkCols+` FROM linked_accounts WHERE provider_id = ? AND user_id = ?`, providerID, userID))
}

// ListLinks returns a person's sign-in links, oldest first.
func ListLinks(ctx context.Context, q Q, userID string) ([]Link, error) {
	rows, err := q.Query(ctx, `SELECT `+linkCols+`, scoped FROM linked_accounts WHERE user_id = ? AND signin = 1 ORDER BY created, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var scoped int64
		l, err := scanLink(rows, &scoped)
		if err != nil {
			return nil, err
		}
		l.Scoped = scoped != 0
		out = append(out, *l)
	}
	return out, rows.Err()
}

// DropLinkTokens forgets what a link to Apple holds (Link.Tokens): Apple has ended it.
func DropLinkTokens(ctx context.Context, q Q, id string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE linked_accounts SET refresh_enc = '', updated = ? WHERE id = ? AND access_enc = '' AND refresh_enc <> ''`, ms(now), id)
	return err
}

// DeleteLink removes one of the person's links; ErrNotFound when it is not
// theirs or does not exist. Its tokens, if it held any, go with it, and the
// remotes that synced with them lose access (LoseUserRemotes); it returns the
// spaces they are in, for the caller to tell the spaces manager. Apple's are
// revoked by a job, for which the caller wakes the runner.
func DeleteLink(ctx context.Context, q Q, id, userID, require string, now time.Time) ([]string, error) {
	var ids []string
	err := atomically(ctx, q, func(q Q) error {
		had, err := holdsTokensOf(ctx, q, `id = ? AND user_id = ? AND signin = 1`, id, userID)
		if err != nil {
			return err
		}
		if err := revokeAppleTokens(ctx, q, userID, id, now); err != nil {
			return err
		}
		res, err := q.Exec(ctx, `DELETE FROM linked_accounts WHERE id = ? AND user_id = ? AND signin = 1`, id, userID)
		if err := oneRow(res, err); err != nil {
			return err
		}
		for _, p := range had {
			if ids, err = LoseUserRemotes(ctx, q, p, userID, require, now); err != nil {
				return err
			}
		}
		return settleConnected(ctx, q, userID)
	})
	return ids, err
}

// TouchLink records a sign-in through a link: the time, and the address the
// provider gave (and whether it passed the trust rules). It is one UPDATE per
// sign-in, so the account's list of sign-in methods says when each was last
// used. tokens replace Link.Tokens, "" leaves what is there: only a link to
// Apple has any.
func TouchLink(ctx context.Context, q Q, l *Link, email string, trusted bool, label, tokens string, now time.Time) error {
	set, args := "", []any{email, b2i(trusted), label, ms(now), ms(now)}
	if tokens != "" {
		set, args = `, refresh_enc = ?`, append(args, tokens)
	}
	_, err := q.Exec(ctx, `UPDATE linked_accounts SET email = ?, email_trusted = ?, label = ?, last_used = ?, updated = ?`+set+` WHERE id = ?`, append(args, l.ID)...)
	return err
}

// UserLink is a link with what its repositories part says: a link is a sign-in,
// a repository connection, or both (the GitHub row's).
type UserLink struct {
	Link
	// Repos: the link holds tokens, or held them and lost them (State "expired").
	Repos bool
	// State is "ok", or "expired": the person authorises again.
	State          string
	RefreshExpires time.Time
	Admin          bool
}

const userLinkCols = linkCols + `, CASE WHEN access_enc <> '' OR state <> 'ok' THEN 1 ELSE 0 END, state, refresh_expires, is_admin`

func scanUserLink(sc interface{ Scan(...any) error }) (*UserLink, error) {
	var l UserLink
	var tr, si, cr, lu, since, repos, re, admin int64
	if err := sc.Scan(&l.ID, &l.ProviderID, &l.UserID, &l.Subject, &l.Login, &l.Email, &tr, &si, &l.Label, &cr, &lu, &since, &repos, &l.State, &re, &admin); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	l.EmailTrusted, l.SignIn, l.Created, l.SigninSince, l.Repos, l.Admin = tr != 0, si != 0, fromMS(cr), msOrZero(since), repos != 0, admin != 0
	if lu != 0 {
		l.LastUsed = fromMS(lu)
	}
	if re > 0 {
		l.RefreshExpires = fromMS(re)
	}
	return &l, nil
}

// ListUserLinks returns every link a person has, whatever it is for, oldest first.
func ListUserLinks(ctx context.Context, q Q, userID string) ([]UserLink, error) {
	rows, err := q.Query(ctx, `SELECT `+userLinkCols+` FROM linked_accounts WHERE user_id = ? ORDER BY created, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserLink
	for rows.Next() {
		l, err := scanUserLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// GetUserLink returns one of the person's links by its id, or ErrNotFound.
func GetUserLink(ctx context.Context, q Q, id, userID string) (*UserLink, error) {
	return scanUserLink(q.QueryRow(ctx, `SELECT `+userLinkCols+` FROM linked_accounts WHERE id = ? AND user_id = ?`, id, userID))
}

// EnableLinkSignin lets a link that was made to connect repositories sign the
// person in too, from now on, with the address the provider gave when they proved
// the account. ErrNotFound when it is not the person's.
func EnableLinkSignin(ctx context.Context, q Q, id, userID, email string, trusted bool, label string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE linked_accounts SET signin = 1, signin_since = ?, email = ?, email_trusted = ?, label = ?, last_used = ?, updated = ? WHERE id = ? AND user_id = ?`,
		ms(now), email, b2i(trusted), label, ms(now), ms(now), id, userID)
	return oneRow(res, err)
}

// CountLinks is how many accounts are linked at a provider, whatever the link
// is for.
func CountLinks(ctx context.Context, q Q, providerID string) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM linked_accounts WHERE provider_id = ?`, providerID).Scan(&n)
	return
}
