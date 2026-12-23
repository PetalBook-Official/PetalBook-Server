package pubsite

// The record of a target is written before the branch moves, and again after.
// When the second writing did not happen (the move failed, its answer was
// lost, or the process stopped) a row is unsure: the branch may hold the new
// content or the old. Before anything is built or removed by such a record, the
// branch is read at those paths and the record made to say what is there.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/client/ghpages"

	"petalbook.app/server/internal/store"
)

// unsure reports whether a row of the record needs the branch to be read.
func unsure(rec map[string]store.PagesFile) bool {
	for _, f := range rec {
		if f.Unsure {
			return true
		}
	}
	return false
}

// settle gives the record with no unsure row, by what the branch holds: the new
// content, so the push landed; the old, so it did not; no file, so no row.
// Something else is someone else's: a row keeps the old name, so that the push
// reports the file as changed, and a path that was to be new has no row, so
// that it is taken.
func (s *Service) settle(ctx context.Context, c *ghpages.Client, t ghpages.Target, rec map[string]store.PagesFile) (map[string]store.PagesFile, error) {
	var paths []string
	for p, f := range rec {
		if f.Unsure {
			paths = append(paths, p)
		}
	}
	there, err := readBranch(ctx, c, t, paths)
	if err != nil {
		return nil, err
	}
	out := make(map[string]store.PagesFile, len(rec))
	for p, f := range rec {
		if !f.Unsure {
			out[p] = f
			continue
		}
		have, ok := there[p]
		switch {
		case !ok:
		case have.SHA == f.SHA:
			out[p] = store.PagesFile{SHA: f.SHA, Size: have.Size}
		case f.Was == have.SHA:
			out[p] = store.PagesFile{SHA: f.Was, Size: have.Size}
		case f.Was != "":
			out[p] = store.PagesFile{SHA: f.Was}
		}
	}
	return out, nil
}

type branchFile struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

// readBranch is what the branch holds at the paths: a path with no file is not
// in the answer, and nothing is when there is no such branch.
func readBranch(ctx context.Context, c *ghpages.Client, t ghpages.Target, paths []string) (map[string]branchFile, error) {
	rp := "/repos/" + url.PathEscape(t.Owner) + "/" + url.PathEscape(t.Repo)
	parts := strings.Split(t.Branch, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := get(ctx, c, rp+"/git/ref/heads/"+strings.Join(parts, "/"), &ref); err != nil {
		if !ghpages.IsStatus(err, 404) {
			return nil, err
		}
		// A repository that cannot be seen answers the same as a branch that is not there.
		if _, rerr := c.Repo(ctx, t.Owner, t.Repo); rerr != nil {
			return nil, rerr
		}
		return map[string]branchFile{}, nil
	}
	var commit struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := get(ctx, c, rp+"/git/commits/"+ref.Object.SHA, &commit); err != nil {
		return nil, err
	}
	type listing struct {
		Truncated bool         `json:"truncated"`
		Tree      []branchFile `json:"tree"`
	}
	var all listing
	if err := get(ctx, c, rp+"/git/trees/"+commit.Tree.SHA+"?recursive=1", &all); err != nil {
		return nil, err
	}
	out := map[string]branchFile{}
	if !all.Truncated {
		want := make(map[string]bool, len(paths))
		for _, p := range paths {
			want[p] = true
		}
		for _, e := range all.Tree {
			if e.Type == "blob" && want[e.Path] {
				out[e.Path] = e
			}
		}
		return out, nil
	}
	// Too large to be listed at once: folder by folder, along the paths.
	folders := map[string][]branchFile{}
	list := func(sha string) ([]branchFile, error) {
		if l, ok := folders[sha]; ok {
			return l, nil
		}
		var one listing
		if err := get(ctx, c, rp+"/git/trees/"+sha, &one); err != nil {
			return nil, err
		}
		folders[sha] = one.Tree
		return one.Tree, nil
	}
	for _, p := range paths {
		sha, names := commit.Tree.SHA, strings.Split(p, "/")
		for i, name := range names {
			entries, err := list(sha)
			if err != nil {
				return nil, err
			}
			sha = ""
			for _, e := range entries {
				switch {
				case e.Path != name:
				case i == len(names)-1 && e.Type == "blob":
					out[p] = e
				case i < len(names)-1 && e.Type == "tree":
					sha = e.SHA
				}
			}
			if sha == "" {
				break
			}
		}
	}
	return out, nil
}

var settleHTTP = &http.Client{Timeout: time.Minute}

// get reads one object of GitHub's API with the client's credential; a refusal
// is the same error as the client's own requests give.
func get(ctx context.Context, c *ghpages.Client, path string, out any) error {
	base := strings.TrimRight(c.API, "/")
	if base == "" {
		base = ghpages.DefaultAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", c.UserAgent)
	h := c.HTTP
	if h == nil {
		h = settleHTTP
	}
	res, err := h.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 != 2 {
		ae := &ghpages.APIError{Status: res.StatusCode, Method: http.MethodGet, Path: path}
		var m struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &m) != nil || m.Message == "" {
			m.Message = strings.ToValidUTF8(string(data[:min(len(data), 200)]), "")
		}
		ae.Message = m.Message
		if n, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && n > 0 {
			ae.RetryAfter = time.Duration(n) * time.Second
		} else if res.Header.Get("X-RateLimit-Remaining") == "0" {
			if at, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				ae.RetryAfter = max(time.Until(time.Unix(at, 0)), time.Second)
			}
		}
		return ae
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("GitHub's answer to GET %s is not JSON: %w", path, err)
	}
	return nil
}
