package spaces

// What the server knows the attachment repository of a space to hold (assetrepo.Record),
// kept in the database: a replaced history is compared with it, and what it took is on
// the space's list of missing files.

import (
	"context"
	"errors"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/store"
)

// assetsRecordTime is how long one change of the record may take: a listing of a
// hundred thousand files, to a database across a network.
const assetsRecordTime = 10 * time.Minute

type assetsRecord struct {
	m  *Manager
	id string
}

func (a assetsRecord) Head(ctx context.Context) (string, error) {
	return store.AssetsListingHead(ctx, a.m.opt.Store.Q(), a.id)
}

func (a assetsRecord) Take(ctx context.Context, from, head string, replaced bool, files []assetrepo.Listed) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), assetsRecordTime)
	defer cancel()
	row, err := store.GetRemote(ctx, a.m.opt.Store.Q(), a.id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	apart, err := a.m.keptApart(ctx, a.id)
	if err != nil {
		return err
	}
	inUse := !apart && !row.MovedBack()
	// Files have gone to it and nothing says which: the record waits for the pages
	// to (nameBaseline).
	if from == "" && inUse && row.HasAssets() {
		return nil
	}
	return store.TakeAssetsListing(ctx, a.m.opt.Store.Q(), a.id, from, head, listedRows(files), replaced && inUse)
}

func (a assetsRecord) Pushed(ctx context.Context, from, head string, added []assetrepo.Listed, removed []string) error {
	ctx, cancel := context.WithTimeout(ctx, assetsRecordTime)
	defer cancel()
	return store.PushAssetsListing(ctx, a.m.opt.Store.Q(), a.id, from, head, listedRows(added), removed)
}

func listedRows(files []assetrepo.Listed) []store.MissingAttachment {
	out := make([]store.MissingAttachment, len(files))
	for i, f := range files {
		out[i] = store.MissingAttachment{Path: f.Rel, BlobID: f.ID, Bytes: f.Size}
	}
	return out
}

// taken is a listing a repository tried out would have the record take.
type taken struct {
	from, head string
	replaced   bool
	files      []store.MissingAttachment
}

// trialRecord reads the record and keeps what would change it, for the caller to
// decide on.
type trialRecord struct {
	assetsRecord
	taken *taken
}

func (t *trialRecord) Take(_ context.Context, from, head string, replaced bool, files []assetrepo.Listed) error {
	t.taken = &taken{from, head, replaced, listedRows(files)}
	return nil
}

func (t *trialRecord) Pushed(context.Context, string, string, []assetrepo.Listed, []string) error {
	return nil
}

// lost are the files of the record that the listing tried out takes from the space.
func (t *trialRecord) lost(ctx context.Context) ([]store.MissingAttachment, error) {
	if t.taken == nil || !t.taken.replaced {
		return nil, nil
	}
	was, err := store.AssetsListing(ctx, t.m.opt.Store.Q(), t.id)
	if err != nil {
		return nil, err
	}
	for _, f := range t.taken.files {
		delete(was, f.Path)
	}
	out := make([]store.MissingAttachment, 0, len(was))
	for _, f := range was {
		f.Untold = true
		out = append(out, f)
	}
	return out, nil
}

// nameBaseline gives a space whose attachment repository has its attachments, and of
// which no listing is recorded, the files its pages name as the listing: until the
// repository is read, they are what it is taken to hold.
func (m *Manager) nameBaseline(ctx context.Context, id string, sp *space.Space) error {
	q := m.opt.Store.Q()
	row, err := store.GetRemote(ctx, q, id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if !row.HasAssets() {
		return nil
	}
	if apart, err := m.keptApart(ctx, id); err != nil || apart {
		return err
	}
	if head, err := store.AssetsListingHead(ctx, q, id); err != nil || head != "" {
		return err
	}
	c, err := m.copiesOf(ctx, id, sp)
	if err != nil {
		return err
	}
	found, none, err := c.namedFiles(ctx, nil)
	if err != nil {
		return err
	}
	var files []store.MissingAttachment
	for rel, blob := range found {
		files = append(files, store.MissingAttachment{Path: rel, BlobID: blob, Bytes: -1})
	}
	for _, rel := range none {
		files = append(files, store.MissingAttachment{Path: rel, Bytes: -1})
	}
	err = store.TakeAssetsListing(ctx, q, id, "", store.ListingNamed, files, false)
	if errors.Is(err, store.ErrListingMoved) {
		return nil
	}
	return err
}
