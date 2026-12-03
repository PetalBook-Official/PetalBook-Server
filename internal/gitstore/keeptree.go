package gitstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

// KeepTree makes the files of the directory src that the commit parent does not
// have, or has in another form, reachable under refs/petalbook/unpushed/<name>,
// and returns the ref and the number of files in it. src is a work tree whose
// repository is gone: it is read, never written, and nothing in it is trusted
// to be right.
//
// The kept commit is parent plus those files, so it is never a deletion: a file
// that parent has and src lacks is in it as parent has it. A file of src is left
// out only when its contents are those of parent's, or of lastGood's, at the
// same path (lastGood is the last commit the server knew to be on the remote; it
// may be "", or a commit this clone does not have). Hidden files and files that
// a .gitignore would hide are kept like any other; the server's own temporary
// files and any .git inside src are not content and are left out. Symbolic links
// are kept as files holding their target; other kinds of file are not kept.
//
// The kept commit is never pushed and HEAD, the index and the work tree of r are
// not touched: it is built from objects (hash-object, mktree, commit-tree) and
// the contents of parent's files are neither read nor fetched, which is what
// lets it work in a partial clone. When nothing is left to keep it returns "" and
// 0 and makes no ref. When the ref exists already it is left as it is and its
// file count is returned, so doing it again after a crash changes nothing.
func (r *Repo) KeepTree(ctx context.Context, src, parent, lastGood, name string) (ref string, files int, err error) {
	if !filepath.IsAbs(src) || !commitRe.MatchString(parent) || (lastGood != "" && !commitRe.MatchString(lastGood)) {
		return "", 0, errors.New("keeping a tree: a directory and commit ids are needed")
	}
	if _, err := keepRefArgs(name, parent); err != nil {
		return "", 0, err
	}
	ref = keepRefPrefix + name
	if have := r.CommitOf(ctx, ref); have != "" {
		changed, err := r.DiffNames(ctx, parent, have)
		if err != nil {
			return "", 0, err
		}
		return ref, len(changed), nil
	}
	base, err := r.treeIDs(ctx, parent)
	if err != nil {
		return "", 0, err
	}
	var good map[string]string
	if lastGood != "" && r.CommitOf(ctx, lastGood) != "" {
		if good, err = r.treeIDs(ctx, lastGood); err != nil {
			good = nil // its trees are not here: nothing is left out for its sake
		}
	}

	regular, links, err := listWorkTree(src)
	if err != nil {
		return "", 0, err
	}
	ids, err := r.blobIDs(ctx, src, regular)
	if err != nil {
		return "", 0, err
	}
	var keep []string // paths of regular files
	for i, p := range regular {
		if base[p] == ids[i] || (good != nil && good[p] == ids[i]) {
			continue
		}
		keep = append(keep, p)
	}
	put := map[string]string{}
	// What a path of the lost tree is called in the kept commit, so that nothing
	// the parent has is replaced (see rescuedPath).
	var dirs, filesAt map[string]bool
	where := func(p string) (string, error) {
		if dirs == nil {
			dirs, filesAt = map[string]bool{}, map[string]bool{}
			for q := range base {
				filesAt[q] = true
				for d := path.Dir(q); d != "."; d = path.Dir(d) {
					dirs[d] = true
				}
			}
		}
		return rescuedPath(p, dirs, filesAt)
	}
	if len(keep) > 0 {
		abs := make([]string, len(keep))
		for i, p := range keep {
			abs[i] = filepath.Join(src, filepath.FromSlash(p))
		}
		written, err := r.HashFiles(ctx, abs)
		if err != nil {
			return "", 0, err
		}
		for i, p := range keep {
			at, err := where(p)
			if err != nil {
				return "", 0, err
			}
			if _, dup := put[at]; dup {
				return "", 0, fmt.Errorf("two files of the lost tree would be kept at %q", at)
			}
			put[at] = written[i]
		}
	}
	for _, l := range links {
		target, err := os.Readlink(filepath.Join(src, filepath.FromSlash(l)))
		if err != nil {
			return "", 0, err
		}
		id, err := r.gitIn(ctx, nil, []byte(target), "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", 0, err
		}
		if base[l] == id || (good != nil && good[l] == id) {
			continue
		}
		at, err := where(l)
		if err != nil {
			return "", 0, err
		}
		if _, dup := put[at]; dup {
			return "", 0, fmt.Errorf("two files of the lost tree would be kept at %q", at)
		}
		put[at] = id
	}
	if len(put) == 0 {
		return "", 0, nil
	}
	baseTree := r.TreeOf(ctx, parent)
	if baseTree == "" {
		return "", 0, errors.New("the commit to keep the files on has no tree")
	}
	tree, empty, err := r.EditTree(ctx, baseTree, TreeEdit{Put: put})
	if err != nil {
		return "", 0, err
	}
	if empty || tree == baseTree {
		return "", 0, nil
	}
	cargs, err := commitTreeArgs(tree, parent)
	if err != nil {
		return "", 0, err
	}
	env := []string{
		"GIT_AUTHOR_NAME=" + keepTreeIdentity, "GIT_AUTHOR_EMAIL=petalbook@localhost",
		"GIT_COMMITTER_NAME=" + keepTreeIdentity, "GIT_COMMITTER_EMAIL=petalbook@localhost",
	}
	commit, err := r.gitIn(ctx, env, []byte(keepTreeMessage+"\n"), cargs...)
	if err != nil {
		return "", 0, err
	}
	uargs, err := keepRefArgs(name, commit)
	if err != nil {
		return "", 0, err
	}
	if _, err := r.git(ctx, uargs...); err != nil {
		return "", 0, err
	}
	return ref, len(put), nil
}

// rescuedPath is where a file of the lost tree goes in the kept commit: its own
// path, unless the parent has a folder at that path, or a file at one of the
// folders above it; then the same path under RescuedDir. If that is taken in
// the same way it is an error rather than a replacement.
func rescuedPath(p string, dirs, filesAt map[string]bool) (string, error) {
	clash := func(q string) bool {
		if dirs[q] {
			return true
		}
		for d := path.Dir(q); d != "."; d = path.Dir(d) {
			if filesAt[d] {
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
	return "", fmt.Errorf("%q cannot be kept: the commit has an entry of another kind at its path and at its place in %s", p, RescuedDir)
}

// treeIDs maps the path of every file of a commit to its blob id, from the trees
// alone.
func (r *Repo) treeIDs(ctx context.Context, commit string) (map[string]string, error) {
	es, err := r.ListTree(ctx, commit)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string, len(es))
	for _, e := range es {
		if e.Type == "blob" {
			m[e.Path] = e.ID
		}
	}
	return m, nil
}

// blobIDs is the id Git gives the contents of each of the files of dir (slash
// paths), without storing anything.
func (r *Repo) blobIDs(ctx context.Context, dir string, rels []string) ([]string, error) {
	if len(rels) == 0 {
		return nil, nil
	}
	var in bytes.Buffer
	for _, p := range rels {
		if strings.ContainsAny(p, "\n\x00") {
			return nil, fmt.Errorf("cannot hash %q", p)
		}
		in.WriteString(filepath.Join(dir, filepath.FromSlash(p)))
		in.WriteByte('\n')
	}
	out, err := r.run(ctx, Cmd{Args: []string{"hash-object", "--no-filters", "--stdin-paths"}, Stdin: in.Bytes()})
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(out)
	if len(ids) != len(rels) {
		return nil, fmt.Errorf("hash-object answered %d ids for %d files", len(ids), len(rels))
	}
	return ids, nil
}

// listWorkTree lists the content files of a work tree, as slash paths in order:
// regular files, and symbolic links. It does not follow links, and passes over
// every .git, the server's temporary files and anything else that is not a file.
func listWorkTree(src string) (regular, links []string, err error) {
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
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
		if d.IsDir() {
			return nil
		}
		if isServerTemp(name) {
			return nil
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.Type().IsRegular():
			regular = append(regular, rel)
		case d.Type()&fs.ModeSymlink != 0:
			links = append(links, rel)
		}
		return nil
	})
	sort.Strings(regular)
	sort.Strings(links)
	return regular, links, err
}
