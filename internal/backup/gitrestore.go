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

// restoreRepo makes the repository of info in dir (the work tree), from src: the
// objects, the refs and HEAD, the work tree at HEAD, and, unless noFsck, a
// connectivity check. Git is told to run nothing a copied config names.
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
	if bytes.Contains(bytes.ToLower(cfg), []byte("objectformat = sha256")) {
		err = repo.InitSHA256(ctx, "main")
	} else {
		err = repo.Init(ctx, "main")
	}
	if err != nil {
		return err
	}
	gitDir := filepath.Join(dir, ".git")
	if cfg != nil {
		if err := repo.RestoreConfig(ctx, cfg); err != nil {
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
	if err := repo.RestoreRefs(ctx, gitstore.RefSnapshot{Refs: info.Refs, HeadRef: info.HeadRef, HeadOID: info.HeadOID}); err != nil {
		return err
	}
	if info.HeadOID != "" {
		if err := repo.ResetHard(ctx, info.HeadOID); err != nil {
			return err
		}
	}
	if !noFsck {
		if err := repo.CheckConnectivity(ctx); err != nil {
			return fmt.Errorf("%s does not pass git fsck: %w", info.Prefix, err)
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
