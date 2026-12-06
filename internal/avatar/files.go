package avatar

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"petalbook.app/server/internal/images"
)

// The kinds of owner of a picture, and the directory of each under DATA/avatars.
const (
	Users   = "users"
	Tenants = "tenants"
)

// exts are the formats that are read back, in the order they are looked for.
var exts = []string{"png", "webp"}

// Files keeps the pictures: DATA/avatars/{users|tenants}/{id}.{png|webp}.
type Files struct{ Dir string }

// validID refuses an id that could leave the directory; ids are generated
// (letters and digits), so none that is refused is a real one.
func validID(id string) bool {
	return id != "" && len(id) <= 64 && !strings.ContainsAny(id, `/\.`+"\x00")
}

func (f Files) path(kind, id, ext string) string {
	return filepath.Join(f.Dir, "avatars", kind, id+"."+ext)
}

// Put keeps a picture in place of the one before, whole or not at all: it is
// written to a file of its own, flushed and renamed over.
func (f Files) Put(kind, id string, img images.Image) error {
	if !validID(id) || (kind != Users && kind != Tenants) {
		return errors.New("avatar: bad owner")
	}
	dir := filepath.Dir(f.path(kind, id, "png"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".new-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(img.Data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, f.path(kind, id, "png"))
	}
	if err != nil {
		os.Remove(name)
		return err
	}
	// A picture in another format of an earlier time is gone.
	for _, e := range exts {
		if e != "png" {
			os.Remove(f.path(kind, id, e))
		}
	}
	return nil
}

// Get reads the picture: its bytes and extension; fs.ErrNotExist when there is none.
func (f Files) Get(kind, id string) ([]byte, string, error) {
	if !validID(id) {
		return nil, "", fs.ErrNotExist
	}
	for _, e := range exts {
		b, err := os.ReadFile(f.path(kind, id, e))
		if err == nil {
			return b, e, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, "", err
		}
	}
	return nil, "", fs.ErrNotExist
}

// Remove deletes the picture, whichever format it is in; no picture is no error.
func (f Files) Remove(kind, id string) error {
	if !validID(id) {
		return nil
	}
	var first error
	for _, e := range exts {
		if err := os.Remove(f.path(kind, id, e)); err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
			first = err
		}
	}
	return first
}

// ContentType is the media type of a picture's extension.
func ContentType(ext string) string {
	if ext == "webp" {
		return "image/webp"
	}
	return "image/png"
}
