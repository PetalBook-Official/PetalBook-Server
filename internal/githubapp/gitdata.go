package githubapp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// The part of the Git Data API that takes a repository's content away: its
// branches and tags are listed, deleted, and one is put on a commit that has
// nothing before it and holds no file.

// EmptyTree is the name of the tree with nothing in it, which every Git
// repository knows.
const EmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// Commit is a commit as the Git Data API says it.
type Commit struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Tree    struct {
		SHA string `json:"sha"`
	} `json:"tree"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

// Blank reports whether the commit holds no file and has no history.
func (c *Commit) Blank() bool { return c.Tree.SHA == EmptyTree && len(c.Parents) == 0 }

// Ref is a branch ("refs/heads/...") or a tag ("refs/tags/...").
type Ref struct {
	Ref    string `json:"ref"`
	Object struct {
		SHA string `json:"sha"`
	} `json:"object"`
}

const maxRefPages = 200

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

func gitPath(owner, name, rest string) (string, error) {
	if !validName(owner) || !validName(name) {
		return "", errors.New("github: unusable repository name")
	}
	return "/repos/" + owner + "/" + name + "/git/" + rest, nil
}

// refPath is a ref's place in a path: "heads/a/b" with each part escaped.
func refPath(ref string) (string, error) {
	rest, ok := strings.CutPrefix(ref, "refs/")
	if !ok || (!strings.HasPrefix(rest, "heads/") && !strings.HasPrefix(rest, "tags/")) {
		return "", errors.New("github: not a branch or a tag")
	}
	parts := strings.Split(rest, "/")
	for i, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", errors.New("github: unusable ref name")
		}
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/"), nil
}

// Refs lists the branches and the tags of a repository; none for one without a
// commit.
func (c *Client) Refs(ctx context.Context, token, owner, name string) ([]Ref, error) {
	var out []Ref
	for _, kind := range []string{"heads", "tags"} {
		path, err := gitPath(owner, name, "matching-refs/"+kind+"/")
		if err != nil {
			return nil, err
		}
		page := 1
		for n := 0; page > 0; n++ {
			if n == maxRefPages {
				return nil, errors.New("github: the repository has more branches or tags than this server lists")
			}
			var l []Ref
			h, err := c.bearer(ctx, token, http.MethodGet, path, pageQuery(page), nil, &l)
			if IsStatus(err, http.StatusConflict) && !isLimited(err) {
				return nil, nil // the repository is empty
			}
			if err != nil {
				return nil, err
			}
			for _, r := range l {
				if !strings.HasPrefix(r.Ref, "refs/"+kind+"/") {
					return nil, errors.New("github: the list of refs is not what was expected")
				}
			}
			out = append(out, l...)
			page = nextPage(h)
		}
	}
	return out, nil
}

// GetCommit reads one commit.
func (c *Client) GetCommit(ctx context.Context, token, owner, name, sha string) (*Commit, error) {
	path, err := gitPath(owner, name, "commits/"+sha)
	if err != nil || !shaRe.MatchString(sha) {
		return nil, errors.New("github: unusable commit")
	}
	var out Commit
	if _, err := c.bearer(ctx, token, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	if out.SHA != sha || out.Tree.SHA == "" {
		return nil, errors.New("github: the commit answer is incomplete")
	}
	return &out, nil
}

// CreateBlankCommit makes a commit without a file and without a parent. It is
// on no branch yet.
func (c *Client) CreateBlankCommit(ctx context.Context, token, owner, name, message string, at time.Time) (string, error) {
	path, err := gitPath(owner, name, "commits")
	if err != nil {
		return "", err
	}
	who := map[string]string{"name": "PetalBook", "email": "petalbook@localhost", "date": at.UTC().Format(time.RFC3339)}
	var out Commit
	body := map[string]any{"message": message, "tree": EmptyTree, "parents": []string{}, "author": who, "committer": who}
	if _, err := c.bearer(ctx, token, http.MethodPost, path, nil, body, &out); err != nil {
		return "", err
	}
	if !shaRe.MatchString(out.SHA) {
		return "", errors.New("github: the commit answer is incomplete")
	}
	return out.SHA, nil
}

// ForceRef puts a branch on a commit, whatever it was on.
func (c *Client) ForceRef(ctx context.Context, token, owner, name, ref, sha string) error {
	return c.changeRef(ctx, token, http.MethodPatch, owner, name, ref, map[string]any{"sha": sha, "force": true})
}

// DeleteRef deletes a branch or a tag.
func (c *Client) DeleteRef(ctx context.Context, token, owner, name, ref string) error {
	return c.changeRef(ctx, token, http.MethodDelete, owner, name, ref, nil)
}

func (c *Client) changeRef(ctx context.Context, token, method, owner, name, ref string, body any) error {
	rp, err := refPath(ref)
	if err != nil {
		return err
	}
	path, err := gitPath(owner, name, "refs/"+rp)
	if err != nil {
		return err
	}
	_, err = c.bearer(ctx, token, method, path, nil, body, nil)
	return err
}
