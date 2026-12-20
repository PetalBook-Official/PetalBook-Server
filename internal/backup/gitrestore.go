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
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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
	initArgs := []string{"init", "-q"}
	if bytes.Contains(bytes.ToLower(cfg), []byte("objectformat = sha256")) {
		initArgs = append(initArgs, "--object-format=sha256")
	}
	if _, err := runGit(ctx, dir, nil, append(initArgs, ".")...); err != nil {
		return err
	}
	gitDir := filepath.Join(dir, ".git")
	if cfg != nil {
		if err := writeSafeConfig(ctx, dir, gitDir, cfg); err != nil {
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
	if len(info.Refs) > 0 {
		var in bytes.Buffer
		for _, o := range info.Refs {
			fmt.Fprintf(&in, "create %s %s\n", o[0], o[1])
		}
		if _, err := runGit(ctx, dir, &in, "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	switch {
	case info.HeadRef != "":
		if _, err := runGit(ctx, dir, nil, "symbolic-ref", "HEAD", info.HeadRef); err != nil {
			return err
		}
	case info.HeadOID != "":
		if _, err := runGit(ctx, dir, nil, "update-ref", "--no-deref", "HEAD", info.HeadOID); err != nil {
			return err
		}
	}
	if info.HeadOID != "" {
		if _, err := runGit(ctx, dir, nil, "reset", "--hard", "-q"); err != nil {
			return err
		}
	}
	if !noFsck {
		if _, err := runGit(ctx, dir, nil, "fsck", "--connectivity-only", "--no-dangling"); err != nil {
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

// runGit runs git in the work tree dir, with nothing from the user's or the
// system's configuration, and with no program the repository's own config could
// name (a file system monitor, hooks).
func runGit(ctx context.Context, dir string, stdin io.Reader, args ...string) (string, error) {
	full := append([]string{"-C", dir, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	cmd.Stdin = stdin
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out.String(), nil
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

// safeConfigKey says whether a key of a copied config is one a restore keeps: the
// format of the repository, the remotes with the settings of a partial clone, and
// what a branch follows. Everything else (a work tree elsewhere, filters, hooks,
// aliases, includes, commands) is left out: the server passes what it needs on
// each command.
func safeConfigKey(key, value string) bool {
	switch {
	case key == "core.repositoryformatversion":
		return true
	case strings.HasPrefix(key, "extensions."):
		return key != "extensions.refstorage" && key != "extensions.worktreeconfig"
	}
	parts := strings.Split(key, ".")
	if len(parts) < 3 {
		return false
	}
	last := parts[len(parts)-1]
	switch parts[0] {
	case "remote":
		switch last {
		case "fetch", "promisor", "partialclonefilter":
			return true
		case "url", "pushurl":
			// A transport that runs a program (ext::, fd::) is not a place to fetch from.
			return !strings.Contains(value, "::")
		}
	case "branch":
		return last == "remote" || last == "merge"
	}
	return false
}

// writeSafeConfig writes the whitelisted keys of the copied config into the new
// repository's own, which git init made.
func writeSafeConfig(ctx context.Context, dir, gitDir string, cfg []byte) error {
	src := filepath.Join(gitDir, "config.copied")
	if err := os.WriteFile(src, cfg, 0o600); err != nil {
		return err
	}
	defer os.Remove(src)
	// The copy is only read as a list of keys: with no include, so nothing outside it is read.
	out, err := runGit(ctx, dir, nil, "config", "--file", src, "--no-includes", "--list", "-z")
	if err != nil {
		return fmt.Errorf("the copied git config is not readable: %w", err)
	}
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		key, value, _ := strings.Cut(rec, "\n")
		if !safeConfigKey(key, value) || strings.ContainsAny(key, " \t") {
			continue
		}
		verb := "--add"
		if strings.HasPrefix(key, "core.") || strings.HasPrefix(key, "extensions.") {
			verb = "--replace-all" // set once: git init has made the key already
		}
		if _, err := runGit(ctx, dir, nil, "config", "--local", verb, key, value); err != nil {
			return err
		}
	}
	return nil
}
