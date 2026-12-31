package spaces

// Where the server no longer knows what a repository held, the files the space's
// pages name are taken for it, and their copies are found by path.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path"
	"strings"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
)

// namedFiles are the files the space's pages name, by path below assets/: found has
// the content id of those the server has a copy of or that are in there, a listing of
// the repository they are to go to; none are the others.
func (c *copies) namedFiles(ctx context.Context, there map[string]string) (found map[string]string, none []string, err error) {
	named, err := c.sp.ReferencedAttachments(ctx)
	if err != nil {
		return nil, nil, err
	}
	history, err := c.history().LastBlobs(ctx, space.AssetsDir)
	if err != nil {
		return nil, nil, err
	}
	kept := map[string]string{}
	for blob, rows := range c.rows {
		for _, r := range rows {
			kept[r.Path] = blob
		}
	}
	cached := c.cachedByName()
	found = map[string]string{}
	for _, full := range named {
		rel := strings.TrimPrefix(full, space.AssetsDir+"/")
		ids := []string{ownBlob(c.m.ownPath(c.id, rel)), kept[rel], history[full], cached[nameSum(rel)]}
		if blob, ok := there[rel]; ok {
			found[rel] = blob
			continue
		}
		for _, blob := range ids {
			if blob != "" && c.has(ctx, rel, blob) {
				found[rel] = blob
				break
			}
		}
		if found[rel] == "" {
			none = append(none, rel)
		}
	}
	return found, none, nil
}

// ownBlob is the content id of the file at p, "" when there is none.
func ownBlob(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	id, err := gitstore.BlobIDFrom(f, fi.Size())
	if err != nil {
		return ""
	}
	return id
}

// cachedByName has the cached contents of the space by the digits space.AssetName
// puts into the name of a file with that content.
func (c *copies) cachedByName() map[string]string {
	out := map[string]string{}
	cache := c.m.AssetCache()
	if cache == nil {
		return out
	}
	for _, id := range cache.IDs(c.id) {
		f, _, err := cache.Open(c.id, id)
		if err != nil {
			continue
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err == nil {
			out[hex.EncodeToString(h.Sum(nil)[:4])] = id
		}
	}
	return out
}

// nameSum is those digits in the name of the file at rel, "" for a name without.
func nameSum(rel string) string {
	name := path.Base(rel)
	name = strings.TrimSuffix(name, path.Ext(name))
	i := strings.LastIndexByte(name, '-')
	if i < 0 || len(name)-i-1 != 8 {
		return ""
	}
	return name[i+1:]
}
