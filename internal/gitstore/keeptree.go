package gitstore

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// TempMark is in the name of a file the server writes next to another before
// it moves it into place (see space.tempMark): such a file is never content.
const TempMark = ".petalbook-w-"

// RescuedDir is the folder of a kept commit that holds a file the tip cannot
// have at its own path (the tip has a folder there, or a file where the kept
// file has a folder above it).
const RescuedDir = ".petalbook-rescued"

const keepTreeMessage = "Files found in the work tree of a space whose repository was lost"

const keepTreeIdentity = "PetalBook"

func isServerTemp(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Contains(name, TempMark)
}

// Kept is what KeepTree came to.
type Kept struct {
	// Ref is the kept ref, "" when nothing was left to keep.
	Ref string
	// Files is the number of files in it that are not as the parent has them.
	Files int
	// Unkept are the entries of the tree that could not be kept: they could not
	// be read (a permission, an entry that went while it was read), are of a
	// kind that holds no contents (a socket, a device, a named pipe), or have no
	// place in the kept commit. Sorted by path. The tree is the only copy of
	// them: it is not to be removed while this is not empty.
	Unkept []Unkept
}

// Unkept is one entry of a tree that could not be kept, and why.
type Unkept struct {
	Path string // slash path in the tree
	Why  string
}

// UnkeptPaths is the paths of us, at most n of them.
func UnkeptPaths(us []Unkept, n int) []string {
	out := make([]string, 0, min(n, len(us)))
	for _, u := range us[:min(n, len(us))] {
		out = append(out, u.Path)
	}
	return out
}

// KeepTree makes the files of the directory src that the commit parent does not
// have, or has in another form, reachable under refs/petalbook/unpushed/<name>.
// src is a work tree whose repository is gone: it is read, never written, and
// nothing in it is trusted to be right.
//
// The kept commit is parent plus those files, so it is never a deletion: a file
// that parent has and src lacks is in it as parent has it. A file of src is left
// out only when its contents and its kind (a file, an executable file, a
// symbolic link) are those of parent's, or of lastGood's, at the same path
// (lastGood is the last commit the server knew to be on the remote; it may be
// "", or a commit this clone does not have). Hidden files and files that a
// .gitignore would hide are kept like any other; the server's own temporary
// files and any .git inside src are not content and are left out. A file is
// kept with its executable bit; a symbolic link is kept as a link (its target,
// never what it points to). A file that would replace an entry of parent of
// another kind (a folder, a submodule, a file above it) is kept under RescuedDir.
//
// One entry that cannot be kept does not stop the others: it is reported in
// Unkept. Names are passed to Git in forms that hold any byte (NUL-separated
// trees, C-quoted paths), so a name with a newline, a quote or bytes that are
// not UTF-8 is kept like any other.
//
// The kept commit is never pushed and HEAD, the index and the work tree of r are
// not touched: it is built from objects (hash-object, mktree, commit-tree) and
// the contents of parent's files are neither read nor fetched, which is what
// lets it work in a partial clone. When nothing is left to keep Ref is "" and no
// ref is made. When the ref exists already it is left as it is (its Files are
// counted against its own parent) and only Unkept is worked out again, so doing
// it again after a crash changes nothing.
func (r *Repo) KeepTree(ctx context.Context, src, parent, lastGood, name string) (Kept, error) {
	if !filepath.IsAbs(src) || !commitRe.MatchString(parent) || (lastGood != "" && !commitRe.MatchString(lastGood)) {
		return Kept{}, errors.New("keeping a tree: a directory and commit ids are needed")
	}
	if _, err := keepRefArgs(name, parent); err != nil {
		return Kept{}, err
	}
	if fi, err := os.Lstat(src); err != nil || !fi.IsDir() {
		return Kept{}, fmt.Errorf("keeping a tree: %s is not a directory", src)
	}
	ref := keepRefPrefix + name
	have := r.CommitOf(ctx, ref)
	base, occupied, err := r.treeEntries(ctx, parent)
	if err != nil {
		return Kept{}, err
	}
	var good map[string]keptEntry
	if lastGood != "" && r.CommitOf(ctx, lastGood) != "" {
		if good, _, err = r.treeEntries(ctx, lastGood); err != nil {
			good = nil // its trees are not here: nothing is left out for its sake
		}
	}
	sum := newBlobHash(len(parent))

	ents, unkept := listWorkTree(src)
	var keep []keptEntry
	for _, e := range ents {
		abs := filepath.Join(src, filepath.FromSlash(e.path))
		id, err := hashEntry(abs, e, sum)
		if err != nil {
			unkept = append(unkept, Unkept{e.path, err.Error()})
			continue
		}
		e.id = id
		if b, ok := base[e.path]; ok && b.same(e) {
			continue
		}
		if g, ok := good[e.path]; ok && g.same(e) {
			continue
		}
		keep = append(keep, e)
	}
	// Where each is put: its own path unless that would replace what the parent
	// has (rescuedPath); a path taken twice, or one inside another kept file,
	// is not kept rather than replaced.
	dirs := map[string]bool{}
	for q := range occupied {
		for d := path.Dir(q); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	placed := make([]keptEntry, 0, len(keep))
	at := map[string]bool{}
	for _, e := range keep {
		p, err := rescuedPath(e.path, dirs, occupied)
		if err != nil {
			unkept = append(unkept, Unkept{e.path, err.Error()})
			continue
		}
		if at[p] {
			unkept = append(unkept, Unkept{e.path, fmt.Sprintf("another file is kept at %s", p)})
			continue
		}
		at[p] = true
		e.at = p
		placed = append(placed, e)
	}
	keep = placed[:0]
	for _, e := range placed {
		inside := ""
		for d := path.Dir(e.at); d != "."; d = path.Dir(d) {
			if at[d] {
				inside = d
			}
		}
		if inside != "" {
			unkept = append(unkept, Unkept{e.path, fmt.Sprintf("another file is kept at %s, a folder above it", inside)})
			continue
		}
		keep = append(keep, e)
	}
	sort.Slice(unkept, func(i, j int) bool { return unkept[i].Path < unkept[j].Path })

	if have != "" {
		k := Kept{Ref: ref, Unkept: unkept}
		if p := r.CommitOf(ctx, ref+"^"); p != "" {
			changed, err := r.DiffNames(ctx, p, have)
			if err != nil {
				return Kept{}, err
			}
			k.Files = len(changed)
		}
		return k, nil
	}
	if len(keep) == 0 {
		return Kept{Unkept: unkept}, nil
	}
	keep, failed := r.writeEntries(ctx, src, keep)
	if len(failed) > 0 {
		unkept = append(unkept, failed...)
		sort.Slice(unkept, func(i, j int) bool { return unkept[i].Path < unkept[j].Path })
	}
	if len(keep) == 0 {
		return Kept{Unkept: unkept}, nil
	}
	put, modes := map[string]string{}, map[string]string{}
	for _, e := range keep {
		put[e.at], modes[e.at] = e.id, e.mode
	}
	baseTree := r.TreeOf(ctx, parent)
	if baseTree == "" {
		return Kept{}, errors.New("the commit to keep the files on has no tree")
	}
	tree, empty, err := r.EditTree(ctx, baseTree, TreeEdit{Put: put, Modes: modes})
	if err != nil {
		return Kept{}, err
	}
	if empty || tree == baseTree {
		return Kept{Unkept: unkept}, nil
	}
	cargs, err := commitTreeArgs(tree, parent)
	if err != nil {
		return Kept{}, err
	}
	env := []string{
		"GIT_AUTHOR_NAME=" + keepTreeIdentity, "GIT_AUTHOR_EMAIL=petalbook@localhost",
		"GIT_COMMITTER_NAME=" + keepTreeIdentity, "GIT_COMMITTER_EMAIL=petalbook@localhost",
	}
	commit, err := r.gitIn(ctx, env, []byte(keepTreeMessage+"\n"), cargs...)
	if err != nil {
		return Kept{}, err
	}
	uargs, err := keepRefArgs(name, commit)
	if err != nil {
		return Kept{}, err
	}
	if _, err := r.git(ctx, uargs...); err != nil {
		return Kept{}, err
	}
	return Kept{Ref: ref, Files: len(keep), Unkept: unkept}, nil
}

// The modes of the entries a kept commit has.
const (
	modeFile = "100644"
	modeExec = "100755"
	modeLink = "120000"
)

// keptEntry is a file of a tree: its slash path, its mode and its blob id; at
// is where it goes in the kept commit.
type keptEntry struct {
	path, mode, id, at string
}

func (e keptEntry) same(o keptEntry) bool { return e.mode == o.mode && e.id == o.id }

// rescuedPath is where a file of the lost tree goes in the kept commit: its own
// path, unless the parent has there a folder or a submodule, or has an entry
// that is not a folder (a file, a link, a submodule) at one of the folders above
// it; then the same path under RescuedDir. If that is taken in the same way it
// cannot be kept: nothing the parent has is replaced but a file or a link by
// the file of the same path.
func rescuedPath(p string, dirs map[string]bool, occupied map[string]string) (string, error) {
	clash := func(q string) bool {
		if dirs[q] || occupied[q] == modeGitlink {
			return true
		}
		for d := path.Dir(q); d != "."; d = path.Dir(d) {
			if occupied[d] != "" {
				return true
			}
		}
		return false
	}
	if !clash(p) {
		return p, nil
	}
	if q := RescuedDir + "/" + p; !clash(q) {
		return q, nil
	}
	return "", fmt.Errorf("the commit has an entry of another kind at its path and at its place in %s", RescuedDir)
}

const modeGitlink = "160000"

// treeEntries maps the path of every file and link of a commit to its mode and
// blob id, from the trees alone; occupied maps the path of every entry that is
// not a folder (a submodule too) to its mode.
func (r *Repo) treeEntries(ctx context.Context, commit string) (map[string]keptEntry, map[string]string, error) {
	es, err := r.ListTree(ctx, commit)
	if err != nil {
		return nil, nil, err
	}
	m := make(map[string]keptEntry, len(es))
	occupied := make(map[string]string, len(es))
	for _, e := range es {
		occupied[e.Path] = e.Mode
		if e.Type == "blob" {
			m[e.Path] = keptEntry{path: e.Path, mode: e.Mode, id: e.ID}
		}
	}
	return m, occupied, nil
}

// newBlobHash is the hash of the repository's objects, told by the length of a
// commit id of it.
func newBlobHash(idLen int) func() hash.Hash {
	if idLen == 64 {
		return sha256.New
	}
	return sha1.New
}

// hashEntry is the blob id of an entry of the tree (a file's contents, a link's
// target), worked out here without storing anything, so that one that cannot
// be read is one entry that is not kept rather than a failed command.
func hashEntry(abs string, e keptEntry, sum func() hash.Hash) (string, error) {
	h := sum()
	if e.mode == modeLink {
		target, err := os.Readlink(abs)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "blob %d\x00%s", len(target), target)
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("it is no longer a file")
	}
	fmt.Fprintf(h, "blob %d\x00", fi.Size())
	n, err := io.Copy(h, f)
	if err != nil {
		return "", err
	}
	if n != fi.Size() {
		return "", errors.New("it changed while it was read")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// writeEntries stores the contents of the entries in the repository: the files
// in one hash-object, their paths C-quoted (which holds any byte but NUL), the
// links' targets one by one. When the one command fails (a file went or changed
// meanwhile) each file is stored on its own, so that only the ones that fail
// are not kept. The ids are those Git gives; failed is the entries not stored.
func (r *Repo) writeEntries(ctx context.Context, src string, es []keptEntry) (ok []keptEntry, failed []Unkept) {
	var files []int
	for i, e := range es {
		if e.mode == modeLink {
			target, err := os.Readlink(filepath.Join(src, filepath.FromSlash(e.path)))
			if err == nil {
				es[i].id, err = r.gitIn(ctx, nil, []byte(target), "hash-object", "-w", "--no-filters", "--stdin")
			}
			if err != nil {
				failed = append(failed, Unkept{e.path, err.Error()})
				es[i].id = ""
			}
			continue
		}
		files = append(files, i)
	}
	if len(files) > 0 {
		var in bytes.Buffer
		for _, i := range files {
			in.WriteString(cQuote(filepath.Join(src, filepath.FromSlash(es[i].path))))
			in.WriteByte('\n')
		}
		out, err := r.run(ctx, Cmd{Args: []string{"hash-object", "-w", "--no-filters", "--stdin-paths"}, Stdin: in.Bytes()})
		ids := strings.Fields(out)
		if err == nil && len(ids) == len(files) {
			for k, i := range files {
				es[i].id = ids[k]
			}
		} else {
			for _, i := range files {
				b, rerr := os.ReadFile(filepath.Join(src, filepath.FromSlash(es[i].path)))
				id := ""
				if rerr == nil {
					id, rerr = r.gitIn(ctx, nil, b, "hash-object", "-w", "--no-filters", "--stdin")
				}
				if rerr != nil {
					failed = append(failed, Unkept{es[i].path, rerr.Error()})
				}
				es[i].id = id
			}
		}
	}
	for _, e := range es {
		if e.id != "" {
			ok = append(ok, e)
		}
	}
	return ok, failed
}

// cQuote is a path as Git reads a C-quoted one ("..." with \ escapes and octal
// bytes); a path that needs none is as it is (it starts with "/", never "\"").
func cQuote(p string) string {
	if !strings.ContainsAny(p, "\n\"\\") {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\n':
			b.WriteString(`\n`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// listWorkTree lists the entries of a work tree that are content, as slash
// paths in order: regular files (with their executable bit) and symbolic
// links, which are not followed. It passes over every .git and the server's
// temporary files. What it cannot read, and entries of any other kind, are
// in unkept: a folder that cannot be listed is one entry, and the walk goes on.
func listWorkTree(src string) (ents []keptEntry, unkept []Unkept) {
	filepath.WalkDir(src, func(p string, d fs.DirEntry, werr error) error {
		rel := "."
		if p != src {
			r, err := filepath.Rel(src, p)
			if err != nil {
				unkept = append(unkept, Unkept{p, err.Error()})
				return nil
			}
			rel = filepath.ToSlash(r)
		}
		if werr != nil {
			unkept = append(unkept, Unkept{rel, werr.Error()})
			if d != nil && d.IsDir() && p != src {
				return filepath.SkipDir
			}
			return nil
		}
		if p == src {
			return nil
		}
		name := d.Name()
		if name == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || isServerTemp(name) {
			return nil
		}
		switch t := d.Type(); {
		case t.IsRegular():
			fi, err := d.Info()
			if err != nil {
				unkept = append(unkept, Unkept{rel, err.Error()})
				return nil
			}
			mode := modeFile
			if fi.Mode().Perm()&0o100 != 0 {
				mode = modeExec
			}
			ents = append(ents, keptEntry{path: rel, mode: mode})
		case t&fs.ModeSymlink != 0:
			ents = append(ents, keptEntry{path: rel, mode: modeLink})
		default:
			unkept = append(unkept, Unkept{rel, "it is not a file, a folder or a link (" + t.String() + ")"})
		}
		return nil
	})
	sort.Slice(ents, func(i, j int) bool { return ents[i].path < ents[j].path })
	return ents, unkept
}
