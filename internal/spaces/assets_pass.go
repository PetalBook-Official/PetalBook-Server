package spaces

// Passing attachments through (docs/api.md, "The attachment cache"): what the
// cache does not keep goes from the repository's host or the bucket to the
// reader without being stored. internal/assetpass does the passing; here is
// which files go that way, and whom to ask for them.

import (
	"context"
	"errors"
	"path"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/assetpass"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// passTimes are how long a host is waited for: until it answers, and while it
// sends.
func passTimes() connections.StreamTimes {
	return connections.StreamTimes{Headers: space.FetchWait, Idle: 30 * time.Second}
}

var (
	_ space.AssetPasser = backend{}
	_ space.AssetPasser = bucketBackend{}
)

// picture reports whether a file is one a page shows many of at once: they are
// fetched together, in one request.
func picture(rel string) bool {
	switch strings.ToLower(path.Ext(rel)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg", ".bmp", ".ico":
		return true
	}
	return false
}

// byFile reports whether a file is read from the disk, as Open does: it is
// there, or the cache keeps it, or it is a picture that is not known to be a
// large one, or the space still has it itself (ownCopy).
func (m *Manager) byFile(id, rel, blob string, size int64) bool {
	c := m.AssetCache()
	if c == nil || m.hasOwnCopy(id, rel) || c.Has(id, blob) {
		return true
	}
	if size < 0 {
		return picture(rel) || c.Keeps(id, 1<<62)
	}
	return c.Keeps(id, size) || picture(rel) && c.Small(size)
}

// --- an attachment repository -----------------------------------------------------------

// source is how the file is read from the repository's host; ErrNotPassed when
// it is read from the disk, or when the repository has no host the server can
// ask (a plain address, a deploy key).
func (b backend) source(ctx context.Context, rel string) (assetpass.Source, error) {
	r := b.repo()
	if r == nil {
		return assetpass.Source{}, space.ErrNotPassed // Open says why
	}
	blob, size, commit, ok := r.Ref(rel)
	if !ok || commit == "" || b.m.byFile(b.id, rel, blob, size) {
		return assetpass.Source{}, space.ErrNotPassed
	}
	row, err := store.GetRemote(ctx, b.m.opt.Store.Q(), b.id, store.RoleAssets)
	if err != nil || row.CredType != CredConnection || b.m.opt.Connections == nil {
		return assetpass.Source{}, space.ErrNotPassed
	}
	p, ok := b.m.opt.Connections.Get(row.Provider)
	if !ok || b.m.hostAllowed(p) != nil {
		return assetpass.Source{}, space.ErrNotPassed
	}
	reader, ok := p.(connections.ContentReader)
	if !ok {
		return assetpass.Source{}, space.ErrNotPassed
	}
	now := b.m.connectionRow(ctx, *row)
	ref := connections.FileRef{BlobID: blob, Path: rel, Commit: commit, Times: passTimes()}
	account := row.Provider + "/user/" + row.CredUserID
	if row.Via == "app" {
		account = row.Provider + "/app/" + strconv.FormatInt(now.InstallationID, 10)
	}
	return assetpass.Source{Space: b.id, ID: blob, Size: size, Account: account,
		Open: func(ctx context.Context, from, n int64) (*connections.Contents, error) {
			return reader.OpenContents(ctx, &now, ref, from, n)
		},
		Stat: func(ctx context.Context) (int64, connections.RateState, error) {
			return reader.ContentSize(ctx, &now, ref)
		},
		Learned:  func(n int64) { r.Learn(blob, n) },
		Forget:   func() { r.Forget(blob) },
		Mismatch: r.Mismatch,
	}, nil
}

func (b backend) OpenPart(ctx context.Context, rel string, want space.AssetRange) (*space.AssetPart, error) {
	src, err := b.source(ctx, rel)
	if err != nil {
		return nil, err
	}
	return b.m.as.passer.Open(ctx, src, want)
}

func (b backend) StatPart(ctx context.Context, rel string) (space.AssetInfo, error) {
	src, err := b.source(ctx, rel)
	if err != nil {
		return space.AssetInfo{}, err
	}
	return b.m.as.passer.Stat(ctx, src)
}

// --- the bucket -------------------------------------------------------------------------

func (b bucketBackend) source(ctx context.Context, rel string) (assetpass.Source, error) {
	o, ok := b.t.lookup(rel)
	if !ok || o.Bytes < 0 || b.m.byFile(b.id, rel, o.BlobID, o.Bytes) {
		return assetpass.Source{}, space.ErrNotPassed
	}
	client, err := b.m.bucketClient(ctx)
	if err != nil {
		return assetpass.Source{}, space.ErrNotPassed // Open says why
	}
	return assetpass.Source{Space: b.id, ID: o.BlobID, Size: o.Bytes,
		Open: func(ctx context.Context, from, n int64) (*connections.Contents, error) {
			octx, cancel := context.WithCancelCause(ctx)
			timer := time.AfterFunc(passTimes().Headers, func() { cancel(context.DeadlineExceeded) })
			body, err := client.GetRange(octx, client.Key(b.id, o.Object), o.Bytes, from, n, passTimes().Idle)
			if !timer.Stop() && err == nil {
				body.Close()
				err = context.DeadlineExceeded
			}
			if err != nil {
				cancel(nil)
				if ctx.Err() == nil {
					b.m.noteBucketState(false, err)
				}
				return nil, bucketFailure(err)
			}
			b.m.noteBucketState(true, nil)
			return &connections.Contents{Body: &endingBody{body, cancel}, Size: o.Bytes, Rate: connections.RateState{Limit: -1, Remaining: -1}}, nil
		},
	}, nil
}

// endingBody ends its request when it is closed.
type endingBody struct {
	body interface {
		Read([]byte) (int, error)
		Close() error
	}
	cancel context.CancelCauseFunc
}

func (e *endingBody) Read(p []byte) (int, error) { return e.body.Read(p) }

func (e *endingBody) Close() error {
	err := e.body.Close()
	e.cancel(nil)
	return err
}

// bucketFailure is a bucket's error with the code a host's would have.
func bucketFailure(err error) error {
	code := connections.CodeUnavailable
	switch assetbucket.KindOf(err) {
	case assetbucket.KindNotFound:
		code = connections.CodeNotFound
	case assetbucket.KindChecksum:
		return &connections.Error{Provider: "bucket", Code: code, Err: errors.Join(connections.ErrContentMismatch, err)}
	}
	return &connections.Error{Provider: "bucket", Code: code, Err: err}
}

func (b bucketBackend) OpenPart(ctx context.Context, rel string, want space.AssetRange) (*space.AssetPart, error) {
	src, err := b.source(ctx, rel)
	if err != nil {
		return nil, err
	}
	return b.m.as.passer.Open(ctx, src, want)
}

func (b bucketBackend) StatPart(ctx context.Context, rel string) (space.AssetInfo, error) {
	src, err := b.source(ctx, rel)
	if err != nil {
		return space.AssetInfo{}, err
	}
	return b.m.as.passer.Stat(ctx, src)
}

// --- a reader of public pages -------------------------------------------------------------

// PublicPasser is the passer of an attachment for a reader of a space's public
// pages, the path to ask it for and the content id, without the space being
// opened: by the rules of OpenPublicAsset, which answers when this is
// space.ErrNotPassed. The caller has decided that rel is one a public page
// refers to.
func (m *Manager) PublicPasser(ctx context.Context, id, rel string) (from space.AssetPasser, below, tag string, err error) {
	below, isAsset := strings.CutPrefix(rel, space.AssetsDir+"/")
	if m.single != nil || !isAsset {
		return nil, "", "", space.ErrNotPassed
	}
	var b interface {
		space.AssetBackend
		space.AssetPasser
	}
	if on, err := m.onDisk(ctx, id); err != nil {
		return nil, "", "", err
	} else if on {
		return nil, "", "", space.ErrNotPassed // it is here: OpenPublicAsset opens it
	}
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return nil, "", "", err
	} else if sb != nil {
		if b, err = m.bucketBackendOf(ctx, id); err != nil {
			return nil, "", "", err
		}
	} else {
		r, row, err := m.assetRepo(ctx, id)
		if err != nil {
			return nil, "", "", err
		}
		if r == nil || row.MovedBack() {
			return nil, "", "", space.ErrNotPassed
		}
		b = backend{m, id, r}
	}
	info, ok := b.Lookup(below)
	if !ok {
		return nil, "", "", space.ErrNotPassed
	}
	return b, below, info.ID, nil
}
