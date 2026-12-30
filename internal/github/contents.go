package github

import (
	"context"
	"errors"
	"net/http"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
)

// Contents of a file from GitHub, by its blob id (connections.ContentReader).

var (
	_ connections.ContentReader = (*Service)(nil)
	_ connections.SizeLister    = (*Service)(nil)
)

// OpenContents reads a file of the repository from byte from.
func (s *Service) OpenContents(ctx context.Context, r *store.Remote, ref connections.FileRef, from, n int64) (*connections.Contents, error) {
	if err := ref.Check(s.id, from, n); err != nil {
		return nil, err
	}
	if err := connections.ContentRemote(s.id, r); err != nil {
		return nil, err
	}
	tok, err := s.GitToken(ctx, r, false)
	if err != nil {
		return nil, connections.CredentialFailure(ctx, s.id, err)
	}
	open := func(tok string) (*connections.Contents, error) {
		req, err := s.c.NewBlobRequest(ctx, tok, r.RepoID, ref.BlobID)
		if err != nil {
			return nil, s.errf(http.StatusBadRequest, connections.CodeInvalid, "That is not a part of a file.")
		}
		return connections.OpenStream(s.c.StreamClient(), connections.StreamRequest{Provider: s.id, Request: req, From: from, N: n,
			Times: ref.Times, Now: s.opt.Now})
	}
	out, err := open(tok)
	if errors.Is(err, connections.ErrUnauthorized) {
		if tok, err = s.freshToken(ctx, r, tok); err != nil {
			return nil, connections.CredentialFailure(ctx, s.id, err)
		}
		out, err = open(tok)
	}
	var he *connections.Error
	if errors.As(err, &he) {
		s.log.Debug("a file was not read from GitHub", "code", he.Code, "cause", he.Err)
	}
	return out, err
}

// freshToken is the token to try again with after GitHub did not accept tok:
// a new installation token, or the person's renewed one (the one stored, when
// it is no longer tok).
func (s *Service) freshToken(ctx context.Context, r *store.Remote, tok string) (string, error) {
	switch r.Via {
	case ViaApp:
		st, err := s.state(ctx)
		if err != nil {
			return "", offlineErr(err)
		}
		if st != nil {
			st.app.ForgetToken(githubapp.TokenSpec{Installation: r.InstallationID, RepoIDs: []int64{r.RepoID}, Perms: contentsWrite}, tok)
		}
	case ViaUser:
		cur, err := s.UserToken(ctx, r.CredUserID)
		if err == nil && cur == tok {
			_, err = s.tok.Renew(ctx, s.id, r.CredUserID)
		}
		if errors.Is(err, ErrNoAuthorization) || errors.Is(err, ErrAuthorizationExpired) {
			return "", credErr(CodeConnectionExpired, "the GitHub authorisation this space syncs with cannot be used; its owner must connect again", err)
		}
		if err != nil {
			return "", offlineErr(err)
		}
	}
	return s.GitToken(ctx, r, false)
}

// ContentSize asks for the size of a file by its first byte.
func (s *Service) ContentSize(ctx context.Context, r *store.Remote, ref connections.FileRef) (int64, connections.RateState, error) {
	if connections.EmptyBlob(ref.BlobID) {
		return 0, connections.RateState{Limit: -1, Remaining: -1}, nil
	}
	c, err := s.OpenContents(ctx, r, ref, 0, 1)
	if err != nil {
		return 0, connections.RateState{}, err
	}
	c.Body.Close()
	if c.Size < 0 {
		return 0, c.Rate, connections.Errorf(s.id, http.StatusBadGateway, connections.CodeInvalid, "The host does not say how large the file is.")
	}
	return c.Size, c.Rate, nil
}

// ContentSizes lists the sizes of the files at a commit, by their blob ids.
func (s *Service) ContentSizes(ctx context.Context, r *store.Remote, commit string) (map[string]int64, error) {
	if err := connections.ContentRemote(s.id, r); err != nil {
		return nil, err
	}
	tok, err := s.GitToken(ctx, r, false)
	if err != nil {
		return nil, connections.CredentialFailure(ctx, s.id, err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return s.c.TreeSizes(ctx, tok, r.RepoID, commit)
}
