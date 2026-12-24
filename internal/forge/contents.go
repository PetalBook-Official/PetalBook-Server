package forge

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// Contents of a file from GitLab or Gitea (connections.ContentReader).

var _ connections.ContentReader = (*Provider)(nil)

// OpenContents reads a file of the repository from byte from. GitLab gives it
// by its blob id (and often ignores Range); Gitea by its path at the commit, as
// its blob endpoint does not give large files.
func (p *Provider) OpenContents(ctx context.Context, r *store.Remote, ref connections.FileRef, from, n int64) (*connections.Contents, error) {
	var out *connections.Contents
	err := p.readContents(ctx, r, ref, from, n, func(tok string) (err error) {
		var req *http.Request
		var check func(http.Header) error
		switch p.d.typ() {
		case "gitlab":
			req, err = p.contentRequest(ctx, http.MethodGet, "/api/v4/projects/"+strconv.FormatInt(r.RepoID, 10)+"/repository/blobs/"+ref.BlobID+"/raw", tok)
		default:
			owner, name, ok := p.ParseRepoURL(r.URL)
			if !ok {
				return connections.ContentRemote(p.id, nil)
			}
			segs := strings.Split(ref.Path, "/")
			for i := range segs {
				segs[i] = url.PathEscape(segs[i])
			}
			req, err = p.contentRequest(ctx, http.MethodGet, "/api/v1/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name)+
				"/raw/"+strings.Join(segs, "/")+"?ref="+ref.Commit, tok)
			// The path may hold something else than the table says: Gitea's tag
			// is the blob id of what it is about to send.
			check = func(h http.Header) error {
				tag := strings.Trim(strings.TrimPrefix(h.Get("ETag"), "W/"), `"`)
				if connections.IsBlobID(tag) && tag != ref.BlobID {
					return connections.MismatchError(p.id)
				}
				return nil
			}
		}
		if err != nil {
			return err
		}
		out, err = connections.OpenStream(p.c.hc, connections.StreamRequest{Provider: p.id, Request: req, From: from, N: n,
			Times: ref.Times, Now: p.m.opt.Now, Check: check})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ContentSize asks for the size of a file: GitLab by a HEAD of the file, Gitea
// by its first byte.
func (p *Provider) ContentSize(ctx context.Context, r *store.Remote, ref connections.FileRef) (size int64, rate connections.RateState, err error) {
	if connections.EmptyBlob(ref.BlobID) {
		return 0, connections.RateState{Limit: -1, Remaining: -1}, nil
	}
	if p.d.typ() != "gitlab" {
		c, err := p.OpenContents(ctx, r, ref, 0, 1)
		if err != nil {
			return 0, rate, err
		}
		c.Body.Close()
		if c.Size < 0 {
			return 0, c.Rate, connections.Errorf(p.id, http.StatusBadGateway, connections.CodeInvalid, "The host does not say how large the file is.")
		}
		return c.Size, c.Rate, nil
	}
	err = p.readContents(ctx, r, ref, 0, -1, func(tok string) error {
		req, err := p.contentRequest(ctx, http.MethodHead, "/api/v4/projects/"+strconv.FormatInt(r.RepoID, 10)+"/repository/files/"+
			url.PathEscape(ref.Path)+"?ref="+ref.Commit, tok)
		if err != nil {
			return err
		}
		h, rs, err := connections.HeadStream(p.c.hc, connections.StreamRequest{Provider: p.id, Request: req, Times: ref.Times, Now: p.m.opt.Now})
		if err != nil {
			return err
		}
		n, perr := strconv.ParseInt(h.Get("X-Gitlab-Size"), 10, 64)
		if perr != nil || n < 0 || h.Get("X-Gitlab-Blob-Id") != ref.BlobID {
			return connections.MismatchError(p.id)
		}
		size, rate = n, rs
		return nil
	})
	return size, rate, err
}

func (p *Provider) contentRequest(ctx context.Context, method, path, tok string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.c.base+path, nil)
	if err != nil {
		return nil, connections.Errorf(p.id, http.StatusBadRequest, connections.CodeInvalid, "That is not a part of a file.")
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return req, nil
}

// readContents checks what is asked, takes the token as Git does, and makes the
// call, once more with a renewed token when the host did not accept it.
func (p *Provider) readContents(ctx context.Context, r *store.Remote, ref connections.FileRef, from, n int64, call func(tok string) error) error {
	if err := ref.Check(p.id, from, n); err != nil {
		return err
	}
	if err := connections.ContentRemote(p.id, r); err != nil {
		return err
	}
	tok, err := p.GitToken(ctx, r, false)
	if err != nil {
		return connections.CredentialFailure(ctx, p.id, err)
	}
	var refusal error
	err = p.asUser(ctx, r.CredUserID, tok, func(tok string) error {
		err := call(tok)
		if errors.Is(err, connections.ErrUnauthorized) {
			refusal = err
			return &StatusError{Method: http.MethodGet, Kind: "contents", Status: http.StatusUnauthorized}
		}
		return err
	})
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusUnauthorized {
		err = refusal
	}
	if err != nil {
		var he *connections.Error
		if errors.As(err, &he) {
			p.m.log.Debug("a file was not read from the host", "provider", p.id, "code", he.Code, "cause", he.Err)
		}
	}
	return err
}
