package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"petalbook.app/core/engine/gitstore"
)

// repoSource is where a repository's entries are read from: rel names are the
// entry names under the repository's prefix ("loose", "pack/pack-x.idx",
// "git/config").
type repoSource struct {
	names []string
	open  func(rel string) (io.ReadCloser, error)
}

var (
	looseName = regexp.MustCompile(`^[0-9a-f]{2}/([0-9a-f]{38}|[0-9a-f]{62})$`)
	packName  = regexp.MustCompile(`^pack/pack-[0-9a-f]{40,64}\.(idx|pack|rev|promisor|bitmap|mtimes)$`)
	oidText   = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	refText   = regexp.MustCompile(`^refs/[^\s\x00-\x1f~^:?*\[\\]+$`)
)

// damagedRepo is what restoreRepo answers for a repository that it made as far as it goes
// and that is not whole, as the backup's was not: the others are restored all the same.
type damagedRepo struct{ what string }

func (e *damagedRepo) Error() string { return "the repository is damaged: " + e.what }

// noRoom says whether git or SQLite failed because the disk is full: that is not damage,
// and ends the work.
func noRoom(err error) bool {
	text := err.Error()
	return errors.Is(err, syscall.ENOSPC) || strings.Contains(text, "No space left") || strings.Contains(text, "quota exceeded") || strings.Contains(text, "disk is full")
}

// restoreRepo makes the repository of info in dir (the work tree), from src: the
// objects, the refs and HEAD, the work tree at HEAD, and, unless noFsck, a
// connectivity check. Git is told to run nothing a copied config names. When the
// objects are not all there, the error is a *damagedRepo and what is there is in place.
func restoreRepo(ctx context.Context, dir string, info *RepoInfo, src repoSource, noFsck bool) error {
	has := map[string]bool{}
	for _, n := range src.names {
		has[n] = true
	}
	for _, o := range info.Refs {
		if !refText.MatchString(o[0]) || !oidText.MatchString(o[1]) {
			return fmt.Errorf("%s: a damaged ref %q", info.Prefix, o[0])
		}
	}
	if info.HeadRef != "" && !refText.MatchString(info.HeadRef) {
		return fmt.Errorf("%s: a damaged HEAD %q", info.Prefix, info.HeadRef)
	}
	if info.HeadOID != "" && !oidText.MatchString(info.HeadOID) {
		return fmt.Errorf("%s: a damaged HEAD", info.Prefix)
	}
	// HEAD on a branch is the branch's commit: the reset to HEAD below must not
	// move the branch the restore makes.
	if info.HeadRef != "" && info.HeadOID != "" {
		var branch string
		for _, o := range info.Refs {
			if o[0] == info.HeadRef {
				branch = o[1]
			}
		}
		if branch != info.HeadOID {
			return fmt.Errorf("%s: a damaged HEAD: it is at %s, but %s is at %q", info.Prefix, info.HeadOID, info.HeadRef, branch)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var cfg []byte
	if has["git/config"] {
		var err error
		if cfg, err = readAll(src, "git/config"); err != nil {
			return err
		}
	}
	// Every git command of a restore is run by Core's gitstore: it makes the
	// repository, reads the copied config and keeps only the keys it allows, and
	// runs no program that config names.
	repo := gitstore.New(gitstore.Options{Dir: dir})
	var err error
	if bytes.Contains(bytes.ToLower(cfg), []byte("objectformat = sha256")) || len(info.HeadOID) == 64 {
		err = repo.InitSHA256(ctx, "main")
	} else {
		err = repo.Init(ctx, "main")
	}
	if err != nil {
		return err
	}
	dmg := &damage{}
	// soft notes a failure that is the repository's own, and passes on one that is not.
	soft := func(what string, err error) error {
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if noRoom(err) {
			return fmt.Errorf("%s: %w", info.Prefix, err)
		}
		dmg.add("%s (%s)", what, reason(err))
		return nil
	}
	gitDir := filepath.Join(dir, ".git")
	if cfg != nil {
		if err := soft("its configuration was not restored", repo.RestoreConfig(ctx, cfg)); err != nil {
			return err
		}
	}
	for _, f := range []struct{ rel, to string }{{"git/info/exclude", "info/exclude"}, {"git/shallow", "shallow"}} {
		if !has[f.rel] {
			continue
		}
		data, err := readAll(src, f.rel)
		if err != nil {
			return err
		}
		to := filepath.Join(gitDir, filepath.FromSlash(f.to))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, data, 0o644); err != nil {
			return err
		}
	}
	objects := filepath.Join(gitDir, "objects")
	if has["loose"] {
		rc, err := src.open("loose")
		if err != nil {
			return err
		}
		err = unpackLoose(rc, objects)
		rc.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", info.Prefix, err)
		}
	}
	for _, n := range src.names {
		if !strings.HasPrefix(n, "pack/") {
			continue
		}
		if !packName.MatchString(n) {
			return fmt.Errorf("%s: an entry %q is not a pack file", info.Prefix, n)
		}
		rc, err := src.open(n)
		if err != nil {
			return err
		}
		err = writeFileFrom(filepath.Join(objects, filepath.FromSlash(n)), rc, 0o444)
		rc.Close()
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Every ref's object is in a backup that create made: one without it was changed since.
	if err := checkTips(objects, info); err != nil {
		return err
	}
	if err := repo.RestoreRefs(ctx, gitstore.RefSnapshot{Refs: info.Refs, HeadRef: info.HeadRef, HeadOID: info.HeadOID}); err != nil {
		// Git makes them all or none: one by one, those it takes.
		if err := soft("not every branch was restored", err); err != nil {
			return err
		}
		for _, r := range info.Refs {
			if err := repo.RestoreRefs(ctx, gitstore.RefSnapshot{Refs: [][2]string{r}}); err != nil {
				if err := soft(r[0]+" at "+r[1]+" was not restored", err); err != nil {
					return err
				}
			}
		}
		if err := soft("HEAD was not restored", repo.RestoreRefs(ctx, gitstore.RefSnapshot{HeadRef: info.HeadRef})); err != nil {
			return err
		}
	}
	if info.HeadOID != "" {
		if err := repo.ResetHard(ctx, info.HeadOID); err != nil {
			if err := soft("not every file could be checked out", err); err != nil {
				return err
			}
			// The files that could be are there, and git gave up on its index: with one of
			// HEAD, only the lost files differ from it.
			if _, err := repo.MendIndex(ctx); err != nil {
				if err := soft("its index was not made", err); err != nil {
					return err
				}
			}
		}
	}
	if !noFsck {
		if err := soft("it does not pass git fsck", repo.CheckConnectivity(ctx)); err != nil {
			return err
		}
	}
	if len(dmg.what) > 0 {
		return &damagedRepo{dmg.String()}
	}
	return nil
}

// checkTips checks that the objects the refs of info name were unpacked into objects.
func checkTips(objects string, info *RepoInfo) error {
	want, found := map[string]bool{}, map[string]bool{}
	for _, r := range info.Refs {
		want[r[1]] = true
	}
	if info.HeadOID != "" {
		want[info.HeadOID] = true
	}
	for oid := range want {
		if fileExists(filepath.Join(objects, oid[:2], oid[2:])) {
			found[oid] = true
		}
	}
	idx, _ := filepath.Glob(filepath.Join(objects, "pack", "pack-*.idx"))
	for _, p := range idx {
		if len(found) == len(want) {
			break
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		err = idxHas(f, want, found)
		f.Close()
		if err != nil {
			return err
		}
	}
	for oid := range want {
		if !found[oid] {
			return invalid("%s: the object %s that a ref names is not in the backup", info.Prefix, oid)
		}
	}
	return nil
}

func readAll(src repoSource, rel string) ([]byte, error) {
	rc, err := src.open(rel)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 1<<20+1))
	if err == nil && len(data) > 1<<20 {
		err = fmt.Errorf("%s is larger than 1 MiB", rel)
	}
	return data, err
}

// unpackLoose reads the loose entry and writes each object as a loose file.
func unpackLoose(r io.Reader, objects string) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		n, err := binary.ReadUvarint(br)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if n > 100 {
			return errors.New("the loose objects are damaged")
		}
		nb := make([]byte, n)
		if _, err := io.ReadFull(br, nb); err != nil {
			return unexpected(err)
		}
		name := string(nb)
		if !looseName.MatchString(name) {
			return fmt.Errorf("the loose objects name %q", name)
		}
		size, err := binary.ReadUvarint(br)
		if err != nil {
			return unexpected(err)
		}
		path := filepath.Join(objects, filepath.FromSlash(name))
		lr := &io.LimitedReader{R: br, N: int64(size)}
		if err := writeFileFrom(path, lr, 0o444); err != nil {
			return err
		}
		if lr.N != 0 {
			return io.ErrUnexpectedEOF
		}
	}
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// writeFileFrom writes r to path (made with its directory), failing when it
// exists already.
func writeFileFrom(path string, r io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	buf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(f, r, buf); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
