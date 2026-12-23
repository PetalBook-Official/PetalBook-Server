package githubapptest

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // Git's own object names
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The branches, tags and commits of a repository through the Git Data API, on
// the same bare repository Git pushes to: what emptying one uses. A repository
// seeded for Pages (SeedPagesRepo) is served by its own store instead.

const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func (f *Fake) bareDir(rp *Repo) string {
	return filepath.Join(f.gitRoot, strings.ToLower(rp.Owner), strings.ToLower(rp.Name)+".git")
}

// refsOf is every ref of a bare repository.
func refsOf(dir string) map[string]string {
	out := map[string]string{}
	if b, err := os.ReadFile(filepath.Join(dir, "packed-refs")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if sha, ref, ok := strings.Cut(l, " "); ok && len(sha) == 40 {
				out[ref] = sha
			}
		}
	}
	_ = filepath.WalkDir(filepath.Join(dir, "refs"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, err := os.ReadFile(p); err == nil {
				rel, _ := filepath.Rel(dir, p)
				out[filepath.ToSlash(rel)] = strings.TrimSpace(string(b))
			}
		}
		return nil
	})
	return out
}

func setRef(dir, ref, sha string) error {
	p := filepath.Join(dir, filepath.FromSlash(ref))
	if sha != "" {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(sha+"\n"), 0o644)
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	packed := filepath.Join(dir, "packed-refs")
	b, err := os.ReadFile(packed)
	if err != nil {
		return nil
	}
	var keep []string
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.HasSuffix(l, " "+ref) {
			keep = append(keep, l)
		}
	}
	return os.WriteFile(packed, []byte(strings.Join(keep, "\n")), 0o644)
}

// putObject writes a loose object.
func putObject(dir, kind string, data []byte) (string, error) {
	full := append([]byte(fmt.Sprintf("%s %d\x00", kind, len(data))), data...)
	sum := sha1.Sum(full) //nolint:gosec // Git's own object names
	sha := hex.EncodeToString(sum[:])
	p := filepath.Join(dir, "objects", sha[:2], sha[2:])
	if _, err := os.Stat(p); err == nil {
		return sha, nil
	}
	var b bytes.Buffer
	z := zlib.NewWriter(&b)
	_, _ = z.Write(full)
	_ = z.Close()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return sha, os.WriteFile(p, b.Bytes(), 0o444)
}

// looseCommit reads a commit that is not in a pack (a small push leaves none).
func looseCommit(dir, sha string) (tree string, parents []string, message string, ok bool) {
	if len(sha) != 40 {
		return
	}
	file, err := os.Open(filepath.Join(dir, "objects", sha[:2], sha[2:]))
	if err != nil {
		return
	}
	defer file.Close()
	z, err := zlib.NewReader(file)
	if err != nil {
		return
	}
	b, _ := io.ReadAll(z)
	head, body, _ := strings.Cut(string(b), "\x00")
	if !strings.HasPrefix(head, "commit ") {
		return
	}
	top, message, _ := strings.Cut(body, "\n\n")
	for _, l := range strings.Split(top, "\n") {
		k, v, _ := strings.Cut(l, " ")
		switch k {
		case "tree":
			tree = v
		case "parent":
			parents = append(parents, v)
		}
	}
	return tree, parents, message, true
}

// serveRefs serves /repos/{owner}/{repo}/git/... for a repository of the fake.
func (f *Fake) serveRefs(w http.ResponseWriter, r *http.Request, p principal, seg []string) {
	full := strings.ToLower(seg[1] + "/" + seg[2])
	ref := ""
	if len(seg) > 5 {
		ref = "refs/" + strings.Join(seg[5:], "/")
	}
	if (seg[4] == "refs" || seg[4] == "commits") && r.Method != http.MethodGet && f.RefChange != nil {
		if st := f.RefChange(r.Method, full, ref); st != 0 {
			apiError(w, st, "Protected branch update failed.")
			return
		}
	}
	need := "read"
	if r.Method != http.MethodGet {
		need = "write"
	}
	if st := f.authorizeGitData(withPrincipal(r, p), seg[1], seg[2], need); st != 0 {
		apiError(w, st, "Resource not accessible by integration")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rp := f.repos[full]
	if rp == nil {
		apiError(w, 404, "Not Found")
		return
	}
	dir := f.bareDir(rp)
	refs := refsOf(dir)
	if len(refs) == 0 {
		apiError(w, 409, "Git Repository is empty.")
		return
	}
	commitJSON := func(sha string) (map[string]any, bool) {
		tree, parents, message, ok := looseCommit(dir, sha)
		ps := []map[string]string{}
		for _, x := range parents {
			ps = append(ps, map[string]string{"sha": x})
		}
		return map[string]any{"sha": sha, "tree": map[string]string{"sha": tree}, "parents": ps, "message": strings.TrimSuffix(message, "\n")}, ok
	}
	switch {
	case r.Method == http.MethodGet && seg[4] == "matching-refs":
		var names []string
		for n := range refs {
			if strings.HasPrefix(n, ref) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		lo, hi := page(r, w, len(names))
		out := []map[string]any{}
		for _, n := range names[lo:hi] {
			out = append(out, map[string]any{"ref": n, "object": map[string]string{"sha": refs[n], "type": "commit"}})
		}
		writeJSON(w, 200, out)
	case r.Method == http.MethodGet && seg[4] == "commits" && len(seg) == 6:
		if c, ok := commitJSON(seg[5]); ok {
			writeJSON(w, 200, c)
			return
		}
		apiError(w, 404, "Not Found")
	case r.Method == http.MethodPost && seg[4] == "commits" && len(seg) == 5:
		var b struct {
			Message, Tree string
			Parents       []string
			Author        struct{ Name, Email, Date string }
		}
		readBody(r, &b)
		if b.Tree != emptyTree || len(b.Parents) != 0 {
			apiError(w, 422, "This fake makes blank commits only.")
			return
		}
		_, err := putObject(dir, "tree", nil)
		who := fmt.Sprintf("%s <%s> %d +0000", b.Author.Name, b.Author.Email, f.Clock.Now().Unix())
		var sha string
		if err == nil {
			sha, err = putObject(dir, "commit", []byte("tree "+emptyTree+"\nauthor "+who+"\ncommitter "+who+"\n\n"+b.Message))
		}
		if err != nil {
			apiError(w, 500, "The object could not be written.")
			return
		}
		c, _ := commitJSON(sha)
		writeJSON(w, 201, c)
	case r.Method == http.MethodPatch && seg[4] == "refs":
		var b struct {
			SHA   string
			Force bool
		}
		readBody(r, &b)
		_, _, _, known := looseCommit(dir, b.SHA)
		if refs[ref] == "" || !known || !b.Force {
			apiError(w, 422, "Reference does not exist, or the update is not a fast forward.")
			return
		}
		if err := setRef(dir, ref, b.SHA); err != nil {
			apiError(w, 500, "The ref could not be written.")
			return
		}
		writeJSON(w, 200, map[string]any{"ref": ref, "object": map[string]string{"sha": b.SHA}})
	case r.Method == http.MethodDelete && seg[4] == "refs":
		if refs[ref] == "" {
			apiError(w, 422, "Reference does not exist")
			return
		}
		if ref == "refs/heads/main" {
			apiError(w, 422, "Cannot delete the default branch.")
			return
		}
		if err := setRef(dir, ref, ""); err != nil {
			apiError(w, 500, "The ref could not be deleted.")
			return
		}
		w.WriteHeader(204)
	default:
		apiError(w, 404, "Not Found")
	}
}
