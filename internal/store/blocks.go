package store

import (
	"context"
	"slices"
	"strings"
	"time"
)

// Blocking (Core's docs/api.md, "Blocking, and invitations to a space";
// schema.sql: person_blocks). A row is one person's own and private: no function
// here answers an administrator, and none of its rows is audited or logged.

// MaxBlocks is how many people one person can block.
const MaxBlocks = 1000

// BlocksFullError: the person has blocked MaxBlocks people.
type BlocksFullError struct{ Limit int }

func (*BlocksFullError) Error() string { return "the person has blocked as many people as they may" }

// Block is a person somebody blocked, named as they are now.
type Block struct {
	PersonRef
	Created int64
}

const blockSelect = `SELECT u.id, u.username, u.name, b.created FROM person_blocks b JOIN users u ON u.id = b.blocked AND u.deleted_at IS NULL WHERE b.user_id = ?`

// ListBlocks are the people a person blocked, the last first. A deleted account is
// not among them.
func ListBlocks(ctx context.Context, q Q, userID string) ([]Block, error) {
	return blocks(ctx, q, blockSelect+` ORDER BY b.created DESC, b.blocked DESC LIMIT ?`, userID, MaxBlocks)
}

func blocks(ctx context.Context, q Q, query string, args ...any) ([]Block, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Block
	for rows.Next() {
		var b Block
		if err := rows.Scan(&b.ID, &b.Username, &b.Name, &b.Created); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Blocks says whether by blocked person.
func Blocks(ctx context.Context, q Q, by, person string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM person_blocks WHERE user_id = ? AND blocked = ?`, by, person).Scan(&n)
	return n > 0, err
}

// BlocksAmong says whom of the people me blocked (mine), and which of them blocked
// me (theirs). It always asks, also for no id, so that its caller takes as long for
// a name nobody has.
func BlocksAmong(ctx context.Context, q Q, me string, ids []string) (mine, theirs map[string]bool, err error) {
	mine, theirs = map[string]bool{}, map[string]bool{}
	if len(ids) == 0 {
		ids = []string{""}
	}
	for chunk := range slices.Chunk(ids, 200) {
		in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",") + ")"
		args := make([]any, 0, 2*len(chunk)+2)
		for range 2 {
			args = append(args, me)
			for _, id := range chunk {
				args = append(args, id)
			}
		}
		rows, err := q.Query(ctx, `SELECT 1, blocked FROM person_blocks WHERE user_id = ? AND blocked IN `+in+`
			UNION ALL SELECT 0, user_id FROM person_blocks WHERE blocked = ? AND user_id IN `+in, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var own int
			var id string
			if err := rows.Scan(&own, &id); err != nil {
				rows.Close()
				return nil, nil, err
			}
			if own == 1 {
				mine[id] = true
			} else {
				theirs[id] = true
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return mine, theirs, nil
}

// LockPeopleShared holds off a block that any of the people makes, until the
// transaction ends: BlockPerson takes the row of who blocks for itself. What
// decides whether one of them can be reached reads the blocks after it, in a
// statement of its own, and so either sees the block or is seen by it. In the order
// of the ids, after any lock of a space. SQLite has one writer and needs none.
func LockPeopleShared(ctx context.Context, q Q, ids []string) error {
	if !isPostgres(q) || len(ids) == 0 {
		return nil
	}
	ids = slices.Sorted(slices.Values(ids))
	for chunk := range slices.Chunk(ids, 200) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := strCol(ctx, q, `SELECT id FROM users WHERE id IN (`+placeholders(len(chunk))+`) ORDER BY id FOR SHARE`, args...); err != nil {
			return err
		}
	}
	return nil
}

// BlockPerson has a person block another, and ends the invitations to spaces the
// other sent them. A block that is there stays as it is. ErrNotFound when the other
// is no account or a deleted one; *BlocksFullError past MaxBlocks.
func BlockPerson(ctx context.Context, q Q, userID, blocked string, now time.Time) (Block, error) {
	var out Block
	err := atomically(ctx, q, func(q Q) error {
		if err := lockRow(ctx, q, "users", userID); err != nil {
			return err
		}
		there, err := Blocks(ctx, q, userID, blocked)
		if err != nil {
			return err
		}
		if !there {
			var n int
			if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM person_blocks b JOIN users u ON u.id = b.blocked AND u.deleted_at IS NULL WHERE b.user_id = ?`, userID).Scan(&n); err != nil {
				return err
			}
			res, err := q.Exec(ctx, `INSERT INTO person_blocks(user_id, blocked, created) SELECT ?, u.id, ? FROM users u WHERE u.id = ? AND u.deleted_at IS NULL AND u.id <> ?`,
				userID, ms(now), blocked, userID)
			if err := oneRow(res, err); err != nil {
				return err
			}
			if n >= MaxBlocks { // after the check of who it is: a full list says nothing of an id
				return &BlocksFullError{MaxBlocks}
			}
		}
		if _, err := q.Exec(ctx, `DELETE FROM space_invites WHERE invited_by = ? AND user_id = ?`, blocked, userID); err != nil {
			return err
		}
		l, err := blocks(ctx, q, blockSelect+` AND b.blocked = ?`, userID, blocked)
		if err == nil && len(l) == 0 {
			err = ErrNotFound
		}
		if err == nil {
			out = l[0]
		}
		return err
	})
	return out, err
}

// UnblockPerson ends a block; nothing when there is none.
func UnblockPerson(ctx context.Context, q Q, userID, blocked string) error {
	_, err := q.Exec(ctx, `DELETE FROM person_blocks WHERE user_id = ? AND blocked = ?`, userID, blocked)
	return err
}

// CommonSpace is a space of the personal home two people are direct members of.
type CommonSpace struct {
	ID, Name        string
	MyRole, TheirAs string
	Disabled        bool
	// OwnedWithoutMe and OwnedWithoutThem say whether an owner who can sign in stays
	// when the one or the other goes.
	OwnedWithoutMe, OwnedWithoutThem bool
}

// CommonSpaces are the spaces of the personal home both are direct members of, by
// name, at most limit.
func CommonSpaces(ctx context.Context, q Q, me, other string, limit int) ([]CommonSpace, error) {
	const stays = `CASE WHEN EXISTS (SELECT 1 FROM space_members x JOIN users u ON u.id = x.user_id AND u.deleted_at IS NULL
		WHERE x.space_id = s.id AND x.role = 'owner' AND x.user_id <> ? AND u.disabled = 0) THEN 1 ELSE 0 END`
	rows, err := q.Query(ctx, `SELECT s.id, s.name, m.role, o.role, s.disabled, `+stays+`, `+stays+`
		FROM space_members m JOIN space_members o ON o.space_id = m.space_id AND o.user_id = ? JOIN spaces s ON s.id = m.space_id
		WHERE m.user_id = ? AND s.tenant_id = '`+DefaultTenantID+`' AND s.personal_of IS NULL ORDER BY s.name_key, s.id LIMIT ?`, me, other, other, me, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommonSpace
	for rows.Next() {
		var c CommonSpace
		var off, a, b int64
		if err := rows.Scan(&c.ID, &c.Name, &c.MyRole, &c.TheirAs, &off, &a, &b); err != nil {
			return nil, err
		}
		c.Disabled = off != 0
		c.OwnedWithoutMe, c.OwnedWithoutThem = a != 0, b != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// SharedPageRef is a page somebody shared with a person by name, and where its
// space is.
type SharedPageRef struct {
	SpaceID, PageID, Title string
	Tenant                 string
	Personal               bool
}

// PagesSharedBy are the pages by shared with the person by name, the last first, at
// most limit; none that is gone or of a disabled space. Whether the settings let the
// person read one still is the caller's to ask.
func PagesSharedBy(ctx context.Context, q Q, userID, by string, limit int) ([]SharedPageRef, error) {
	rows, err := q.Query(ctx, `SELECT n.space_id, n.page_id, p.title, s.tenant_id, CASE WHEN s.personal_of IS NULL THEN 0 ELSE 1 END
		FROM page_shares n JOIN page_sharing p ON p.space_id = n.space_id AND p.page_id = n.page_id JOIN spaces s ON s.id = n.space_id AND s.disabled = 0
		WHERE n.user_id = ? AND n.shared_by = ? AND p.gone_at IS NULL ORDER BY n.created DESC, n.space_id DESC, n.page_id DESC LIMIT ?`, userID, by, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SharedPageRef
	for rows.Next() {
		var p SharedPageRef
		var own int64
		if err := rows.Scan(&p.SpaceID, &p.PageID, &p.Title, &p.Tenant, &own); err != nil {
			return nil, err
		}
		p.Personal = own != 0
		out = append(out, p)
	}
	return out, rows.Err()
}
