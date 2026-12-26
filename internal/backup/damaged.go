package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"petalbook.app/core/engine/gitstore"
)

// A repository that is not whole: an object that is gone, or a HEAD, a branch or an
// object that is an empty file, as a power cut leaves them. One of these must not
// keep the others from being backed up or restored. What can be read of it is copied,
// what is wrong is recorded (RepoInfo.Damaged), and the backup is incomplete.

// damage collects what is wrong with one repository.
type damage struct{ what []string }

func (d *damage) add(format string, a ...any) { d.what = append(d.what, fmt.Sprintf(format, a...)) }

// maxDamage is how many findings are told; a disk that fails has thousands.
const maxDamage = 5

func (d *damage) String() string {
	if n := len(d.what) - maxDamage; n > 0 {
		return strings.Join(d.what[:maxDamage], "; ") + fmt.Sprintf("; and %d more", n)
	}
	return strings.Join(d.what, "; ")
}

// reason is an error as part of a sentence: without the path of a file, on one line,
// and not the whole of what git said.
func reason(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	text := []rune(strings.Join(strings.Fields(err.Error()), " "))
	if len(text) > 300 {
		return string(text[:300]) + "..."
	}
	return string(text)
}

// copyDamaged copies what can be read of a repository that copyRepo failed on, for the
// reason cause. The refs are read from their files, since git refuses some of these
// repositories, and one that is damaged is taken from its log. Only refs whose object was
// copied are kept.
func copyDamaged(ctx context.Context, out entrySink, cp *copier, gitDir, prefix string, cause error) (*RepoInfo, error) {
	objects := filepath.Join(gitDir, "objects")
	if !isDir(objects) {
		return nil, fmt.Errorf("%s: %w", gitDir, errRepoGone)
	}
	dmg := &damage{}
	dmg.add("%s", strings.ReplaceAll(strings.ReplaceAll(reason(cause), gitDir+": ", ""), gitDir, ".git"))
	refs, head := readRefFiles(gitDir, dmg)
	want, found := map[string]bool{}, map[string]bool{}
	for _, oids := range refs {
		for _, oid := range oids {
			want[oid] = true
		}
	}
	if oidText.MatchString(head) {
		want[head] = true
	}
	var empty []string
	if err := out.put(prefix+"/loose", methodStore, 0o644, func(w io.Writer) error {
		var err error
		empty, err = copyLoose(ctx, w, cp, objects, want, found, dmg, nil)
		return err
	}); err != nil {
		return nil, err
	}
	if len(empty) > 0 {
		dmg.add("%d object files are empty", len(empty))
	}
	if err := copyPacks(ctx, out, cp, filepath.Join(objects, "pack"), prefix, want, found, dmg, func() bool { return true }, nil); err != nil {
		return nil, err
	}

	info := &RepoInfo{Prefix: prefix}
	names := make([]string, 0, len(refs))
	for name := range refs {
		names = append(names, name)
	}
	slices.Sort(names)
	at := map[string]string{}
	for _, name := range names {
		i := slices.IndexFunc(refs[name], func(oid string) bool { return found[oid] })
		if i < 0 {
			if len(refs[name]) > 0 {
				dmg.add("%s names the object %s, which is not there", name, refs[name][0])
			}
			continue
		}
		if i > 0 {
			dmg.add("%s is taken back to %s: the object %s is not there", name, refs[name][i], refs[name][0])
		}
		at[name] = refs[name][i]
		info.Refs = append(info.Refs, [2]string{name, at[name]})
	}
	switch {
	case oidText.MatchString(head) && found[head]:
		info.HeadOID = head
	case refText.MatchString(head):
		info.HeadRef, info.HeadOID = head, at[head]
	default:
		// HEAD says nothing: a space has one branch, and calls it main.
		var branches []string
		for name := range at {
			if strings.HasPrefix(name, "refs/heads/") {
				branches = append(branches, name)
			}
		}
		info.HeadRef = "refs/heads/main"
		if at[info.HeadRef] == "" && len(branches) == 1 {
			info.HeadRef = branches[0]
		}
		info.HeadOID = at[info.HeadRef]
		dmg.add("HEAD cannot be read and is taken for %s", info.HeadRef)
	}
	if info.HeadOID == "" {
		dmg.add("its newest commit is lost")
	}
	if err := copyGitFiles(out, gitDir, prefix); err != nil {
		if ferr := cp.fatal(); ferr != nil {
			return nil, ferr
		}
		dmg.add("its configuration cannot be read (%v)", reason(err))
	}
	info.Damaged = dmg.String()
	return info, cp.fatal()
}

// maxLogged is how many entries of a ref's log are looked at for its last good commit.
const maxLogged = 50

// readRefFiles reads the refs and HEAD from their files: for each ref the ids it can be
// at, the best first (its file, its log from the newest entry back, the packed refs).
// head is the name or the id in HEAD, or "" when there is neither.
func readRefFiles(gitDir string, dmg *damage) (refs map[string][]string, head string) {
	refs = map[string][]string{}
	add := func(name, oid string) {
		if oidText.MatchString(oid) && strings.Trim(oid, "0") != "" && !slices.Contains(refs[name], oid) {
			refs[name] = append(refs[name], oid)
		}
	}
	root := filepath.Join(gitDir, "refs")
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				dmg.add("some refs cannot be read (%v)", reason(err))
			}
			return nil
		}
		rel, rerr := filepath.Rel(gitDir, p)
		name := filepath.ToSlash(rel)
		if rerr != nil || !d.Type().IsRegular() || strings.HasSuffix(name, ".lock") || !refText.MatchString(name) {
			return nil
		}
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		text := strings.TrimSpace(string(data))
		if strings.HasPrefix(text, "ref: ") {
			return nil // a name for another ref (origin/HEAD)
		}
		refs[name] = nil
		add(name, text)
		if len(refs[name]) == 0 {
			dmg.add("%s cannot be read", name)
		}
		log, _ := os.ReadFile(filepath.Join(gitDir, "logs", filepath.FromSlash(name)))
		lines := strings.Split(strings.TrimSpace(string(log)), "\n")
		for i := len(lines) - 1; i >= 0 && i >= len(lines)-maxLogged; i-- {
			if f := strings.Fields(lines[i]); len(f) > 1 {
				add(name, f[1])
			}
		}
		return nil
	})
	packed, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		dmg.add("the packed refs cannot be read (%v)", reason(err))
	}
	for _, l := range strings.Split(string(packed), "\n") {
		if oid, name, ok := strings.Cut(strings.TrimSpace(l), " "); ok && refText.MatchString(name) {
			add(name, oid)
		}
	}
	data, _ := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	text := strings.TrimSpace(string(data))
	if name, ok := strings.CutPrefix(text, "ref: "); ok && refText.MatchString(name) {
		return refs, name
	}
	if oidText.MatchString(text) {
		return refs, text
	}
	return refs, ""
}

// checkRepo says what is wrong with a repository that was copied, "" for nothing: an
// object its refs reach is not there, or a file of its newest commit is an empty object
// (git's own check asks only whether the file exists).
func checkRepo(ctx context.Context, gitDir string, info *RepoInfo) (string, error) {
	repo := gitstore.New(gitstore.Options{Dir: gitDir})
	dmg := &damage{}
	if len(info.empty) > 0 && info.HeadOID != "" {
		files, err := repo.ListTree(ctx, info.HeadOID)
		if err != nil {
			dmg.add("%s", reason(err))
		}
		for _, f := range files {
			if slices.Contains(info.empty, f.ID) {
				dmg.add("the content of %s is an empty object", f.Path)
			}
		}
	}
	if err := repo.CheckConnectivity(ctx); err != nil && ctx.Err() == nil && isDir(gitDir) {
		// Git also checks its index and its logs, which are not copied, and may have been
		// repacking: what the refs reach is looked at again, and named.
		missing, lerr := repo.MissingAll(ctx)
		switch {
		case !isDir(gitDir): // moved away since: whole as far as it was copied
		case lerr != nil:
			dmg.add("%s", reason(lerr))
		case len(missing) == 0:
		case !repo.IsPartial(ctx):
			dmg.add("objects are missing (%d), among them %s", len(missing), missing[0])
		default: // a partial clone lacks objects by design; only git can tell which
			if err := repo.CheckConnectivity(ctx); err != nil {
				dmg.add("%s", reason(err))
			}
		}
	}
	return dmg.String(), ctx.Err()
}
