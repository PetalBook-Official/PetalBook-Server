package assetrepo

// What the remote is known to hold is kept past the clone (Record): the head last
// taken over or pushed and the files there. A head that is no ancestor of the next
// one, or a branch that is gone, is a history that was replaced: the files of it the
// new one lacks were not deleted by anybody's commit. The record is made to say so in
// the step that takes the new listing over.

import (
	"context"
	"sort"
)

// NoBranch is the head of a repository that has no branch.
const NoBranch = "-"

// Listed is a file of a listing: its path below the root, its content id and its
// size, -1 when not known.
type Listed struct {
	Rel, ID string
	Size    int64
}

// Record is where what the remote holds is kept.
type Record interface {
	// Head is what the record is of: a commit, NoBranch, "" when there is nothing
	// yet, or anything else that is no commit.
	Head(ctx context.Context) (string, error)
	// Take makes files, the listing of head, the record in place of that of from.
	// replaced: head is not on top of from. An error keeps the old listing.
	Take(ctx context.Context, from, head string, replaced bool, files []Listed) error
	// Known gives a record that has nothing yet what the clone has of head.
	Known(ctx context.Context, head string, files []Listed) error
	// Pushed applies a push of the server's own on top of from.
	Pushed(ctx context.Context, from, head string, added []Listed, removed []string) error
}

func headOr(tip string) string {
	if tip == "" {
		return NoBranch
	}
	return tip
}

// recorded reports whether the record says it is of tip.
func (r *Repo) recorded(ctx context.Context, tip string) (bool, error) {
	if r.o.Record == nil {
		return true, nil
	}
	head, err := r.o.Record.Head(ctx)
	return head == headOr(tip), err
}

// record makes the record that of table, the listing of tip.
func (r *Repo) record(ctx context.Context, tip string, table map[string]entry) error {
	if r.o.Record == nil {
		return nil
	}
	from, err := r.o.Record.Head(ctx)
	if err != nil || from == headOr(tip) {
		return err
	}
	replaced := from != "" && from != NoBranch
	if replaced && tip != "" {
		// An answer that cannot be had is that of another history.
		if ok, err := r.meta.IsAncestor(ctx, from, tip); err == nil && ok {
			replaced = false
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return r.o.Record.Take(ctx, from, headOr(tip), replaced, r.listed(table))
}

func (r *Repo) listed(table map[string]entry) []Listed {
	out := make([]Listed, 0, len(table))
	for rel, e := range table {
		out = append(out, Listed{rel, e.id, r.sizeOf(e)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// Recorded is the table as a record takes it, with the head it is of.
func (r *Repo) Recorded() (head string, files []Listed) {
	r.mu.RLock()
	table, tip := r.table, r.tip
	r.mu.RUnlock()
	return headOr(tip), r.listed(table)
}

// take makes table, the listing of tip, the repository's: the record is told first,
// and when that fails nothing changes.
func (r *Repo) take(ctx context.Context, tip string, table map[string]entry) error {
	if err := r.record(ctx, tip, table); err != nil {
		return err
	}
	r.mu.Lock()
	r.table, r.tip = table, tip
	r.mu.Unlock()
	return nil
}

// pushed records a commit of the server's own before the next fetch: what it added is
// there, and what it removed was removed by the server.
func (r *Repo) pushed(ctx context.Context, commit string, added map[string]string, removed []string) {
	if r.o.Record == nil {
		return
	}
	files := make([]Listed, 0, len(added))
	for rel, id := range added {
		files = append(files, Listed{rel, id, r.sizeOf(entry{id, -1})})
	}
	if err := r.o.Record.Pushed(context.WithoutCancel(ctx), headOr(r.Tip()), commit, files, removed); err != nil {
		r.log.Warn("could not record what went to an attachment repository", "error", err)
	}
}

// reopened compares what an earlier run fetched and did not get to record. A record
// with nothing gets what the clone has. A head the clone does not have was pushed and
// never fetched, and a tip behind the head says nothing: the next fetch compares.
func (r *Repo) reopened(ctx context.Context, tip string, table map[string]entry) error {
	if r.o.Record == nil {
		return nil
	}
	head, err := r.o.Record.Head(ctx)
	if err != nil || head == tip {
		return err
	}
	if head == "" {
		return r.o.Record.Known(ctx, tip, r.listed(table))
	}
	if have, err := r.meta.FindCommit(ctx, head); err != nil || have == "" {
		return nil
	}
	if behind, err := r.meta.IsAncestor(ctx, tip, head); err != nil || behind {
		return nil
	}
	return r.record(ctx, tip, table)
}
