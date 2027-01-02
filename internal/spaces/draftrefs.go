package spaces

import (
	"context"
	"errors"

	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// Files that saved drafts name (Core's docs/api.md, "Attachments no page
// refers to"). A draft may name a file it uploaded before the page is saved,
// and no page refers to that file yet, so the listing and the removal of
// attachments no page refers to must see the drafts. In accounts mode they are
// in the state database; the server gives the manager a function that reads
// them (SetDraftRefs), and every space the manager hands out has it as its
// source (space.SetAssetRefSource), so that no path to the listing or the
// removal can forget the drafts.

// DraftRefs says which files under assets/ the saved drafts of a space, every
// person's, name. It is called with the space's lock held, so it reads the
// state database only.
type DraftRefs func(ctx context.Context, spaceID string) ([]string, error)

// errNoDraftSource is what a listing or a removal gets while the manager has
// no way of reading the drafts: not knowing is not the same as there being none,
// so nothing is listed and nothing is removed.
var errNoDraftSource = errors.New("the drafts cannot be read: no attachment is removed")

// SetDraftRefs gives the manager the function that reads the drafts' files.
func (m *Manager) SetDraftRefs(f DraftRefs) {
	if f == nil {
		m.draftRefs.Store(nil)
		return
	}
	m.draftRefs.Store(&f)
}

// bindDraftRefs gives a space the source of the files its drafts name. It is
// read when it is asked for, so a space opened before SetDraftRefs has it too.
func (m *Manager) bindDraftRefs(id string, sp *space.Space) {
	sp.SetAssetRefSource(func(ctx context.Context) ([]string, error) {
		p := m.draftRefs.Load()
		if p == nil {
			return nil, errNoDraftSource
		}
		out, err := (*p)(ctx, id)
		if err != nil || m.single != nil {
			return out, err
		}
		// What somebody without an account typed, and what is held of it, names files too.
		texts, err := store.GuestTextsOfSpace(ctx, m.opt.Store.Q(), id)
		if err != nil {
			return nil, err
		}
		for _, body := range texts {
			out = append(out, index.AssetRefs(body, "", "")...)
		}
		return out, nil
	})
}
