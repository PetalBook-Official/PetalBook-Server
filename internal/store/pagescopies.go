package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// errClaimLost rolls a claim back; it never leaves ClaimPagesCopies.
var errClaimLost = errors.New("a copy moved on or is being renewed")

// PagesCopy is the sealed copy of a person's connection that a GitHub Pages
// target holds (pages_targets.sealed: the person, a colon, the copy).
type PagesCopy struct {
	Repo, Branch string
	UserID, Copy string
	// Sealed is when it was made (OldPagesCopies alone reads it).
	Sealed time.Time
}

func (c PagesCopy) stored() string { return c.UserID + ":" + c.Copy }

// PagesCopies are all the copies there are, by target: few, as each waits for a
// removal and is wiped after thirty days.
func PagesCopies(ctx context.Context, q Q) ([]PagesCopy, error) {
	rows, err := q.Query(ctx, `SELECT repo, branch, sealed FROM pages_targets WHERE sealed <> '' ORDER BY repo, branch`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PagesCopy
	for rows.Next() {
		var c PagesCopy
		var s string
		if err := rows.Scan(&c.Repo, &c.Branch, &s); err != nil {
			return nil, err
		}
		c.UserID, c.Copy, _ = strings.Cut(s, ":")
		out = append(out, c)
	}
	return out, rows.Err()
}

// OldPagesCopies are the targets whose copy was made at or before the time.
func OldPagesCopies(ctx context.Context, q Q, before time.Time) ([]PagesCopy, error) {
	rows, err := q.Query(ctx, `SELECT repo, branch, sealed_at FROM pages_targets WHERE sealed <> '' AND sealed_at <= ? ORDER BY repo, branch`, ms(before))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PagesCopy
	for rows.Next() {
		var c PagesCopy
		var at int64
		if err := rows.Scan(&c.Repo, &c.Branch, &at); err != nil {
			return nil, err
		}
		c.Sealed = fromMS(at)
		out = append(out, c)
	}
	return out, rows.Err()
}

// SealPagesTarget keeps a copy on a target that is still there and holds none
// of another person.
func SealPagesTarget(ctx context.Context, q Q, c PagesCopy, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE pages_targets SET sealed = ?, sealed_at = ?, renewing_until = 0 WHERE repo = ? AND branch = ? AND (sealed = '' OR substr(sealed, 1, ?) = ?)`,
		c.stored(), ms(now), strings.ToLower(c.Repo), c.Branch, len(c.UserID)+1, c.UserID+":")
	return err
}

// ReplacePagesCopy puts a renewed copy in the place of c, only if c is still
// there. When it was made stays. It ends the lease of the renewal.
func ReplacePagesCopy(ctx context.Context, q Q, c PagesCopy, renewed string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE pages_targets SET sealed = ?, renewing_until = 0 WHERE repo = ? AND branch = ? AND sealed = ?`,
		c.UserID+":"+renewed, c.Repo, c.Branch, c.stored())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ClaimPagesCopies takes the lease of renewing the pair that these copies
// hold, until until: all of them or none, only if each is still what it was
// read as and nobody holds a lease on it (ClaimLinkRenewal is the same for a
// link). The copies are in the order of PagesCopies, so that two claims never
// wait for each other.
func ClaimPagesCopies(ctx context.Context, q Q, copies []PagesCopy, now, until time.Time) (bool, error) {
	lost := false
	err := atomically(ctx, q, func(q Q) error {
		lost = false
		for _, c := range copies {
			res, err := q.Exec(ctx, `UPDATE pages_targets SET renewing_until = ? WHERE repo = ? AND branch = ? AND sealed = ? AND renewing_until <= ?`,
				ms(until), c.Repo, c.Branch, c.stored(), ms(now))
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n != 1 {
				lost = true
				return errClaimLost
			}
		}
		return nil
	})
	if lost {
		return false, nil
	}
	return err == nil && len(copies) > 0, err
}

// ReleasePagesCopies gives the lease that ClaimPagesCopies took until until back.
func ReleasePagesCopies(ctx context.Context, q Q, copies []PagesCopy, until time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		for _, c := range copies {
			if _, err := q.Exec(ctx, `UPDATE pages_targets SET renewing_until = 0 WHERE repo = ? AND branch = ? AND renewing_until = ?`, c.Repo, c.Branch, ms(until)); err != nil {
				return err
			}
		}
		return nil
	})
}

// LockPagesCopies locks every target that holds a copy, in one order, and reads
// the copies as they are then. Only inside a transaction.
func LockPagesCopies(ctx context.Context, q Q) ([]PagesCopy, error) {
	all, err := PagesCopies(ctx, q)
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		if _, err := q.Exec(ctx, `UPDATE pages_targets SET repo = repo WHERE repo = ? AND branch = ?`, c.Repo, c.Branch); err != nil {
			return nil, err
		}
	}
	return PagesCopies(ctx, q)
}

// ClearPagesCopies takes every copy off its target: the App they are of is removed.
func ClearPagesCopies(ctx context.Context, q Q) error {
	if _, err := LockPagesCopies(ctx, q); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE pages_targets SET sealed = '', sealed_at = 0, renewing_until = 0 WHERE sealed <> ''`)
	return err
}

// EndPagesCopy takes the copy off a target (with forget, the target goes with
// all that was written there) and says which copy that was (nil: none) and
// which are left on other targets. All targets that hold one are locked first:
// of removals that end together, one is the last and sees that none is left.
func EndPagesCopy(ctx context.Context, q Q, repo, branch string, forget bool) (gone *PagesCopy, left []PagesCopy, err error) {
	repo = strings.ToLower(repo)
	err = atomically(ctx, q, func(q Q) error {
		gone, left = nil, nil
		all, err := LockPagesCopies(ctx, q)
		if err != nil {
			return err
		}
		for _, c := range all {
			if c.Repo == repo && c.Branch == branch {
				gone = &c
			} else {
				left = append(left, c)
			}
		}
		if forget {
			return DeletePagesTarget(ctx, q, repo, branch)
		}
		_, err = q.Exec(ctx, `UPDATE pages_targets SET sealed = '', sealed_at = 0, renewing_until = 0 WHERE repo = ? AND branch = ?`, repo, branch)
		return err
	})
	return gone, left, err
}

// LinkHolds says whether a person's link to the host's account holds tokens:
// a connection that is alive.
func LinkHolds(ctx context.Context, q Q, providerID, subject string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM linked_accounts WHERE provider_id = ? AND subject = ? AND access_enc <> ''`, providerID, subject).Scan(&n)
	return n > 0, err
}
