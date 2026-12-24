package spaces

// Pushing a history in pieces. A push that is cut leaves nothing behind, so a
// large history goes as a row of smaller fast-forwards: each one the
// repository accepted stays, and its tip says where to go on.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// defaultPieceBytes is how much file content, before compression, a piece
// holds at most; a commit that alone has more is a piece of its own.
const defaultPieceBytes = 64 << 20

// uploadTimeout is how long one push of a piece may take.
func (m *Manager) uploadTimeout() time.Duration {
	if m.pushTimeout > 0 {
		return m.pushTimeout
	}
	return moveNetTimeout
}

// piece is one push: the commit the branch moves to, and the bytes of the files
// that go with it.
type piece struct {
	Commit string
	Bytes  int64
}

// pushReport is who a push in pieces answers to. Each field may be left out.
type pushReport struct {
	// Still is asked before each piece; its error ends the upload.
	Still func(context.Context) error
	// Pushing is told the commit about to go, before it goes, and what will have
	// been sent once it has landed: what was recorded covers a push that lands
	// just before the server stops, or whose answer is lost.
	Pushing func(commit string, pieces, bytes int64) error
	// Progress is told of each piece the repository accepted.
	Progress interface {
		Advanced()
		At(step string, done, total, bytesDone, bytesTotal int64)
	}
}

// pushPieces pushes the space's settled head (settledHead) to the repository of
// row, a piece at a time, and says which commit that is. Before every piece the
// repository has to be empty or have nothing but the space's own history:
// anything else is somebody else's, and stays as it is.
func (m *Manager) pushPieces(ctx context.Context, id string, sp *space.Space, row *store.Remote, cred gitstore.Credential, report *pushReport) (string, error) {
	root, _ := m.paths(id)
	src := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, Cred: cred, NetTimeout: m.uploadTimeout(), AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	head, err := settledHead(ctx, sp, src)
	if err != nil || head == "" {
		return "", err
	}
	dir := filepath.Join(m.opt.DataDir, "moves", id+"-push")
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return head, err
	}
	defer os.RemoveAll(dir)
	if report == nil {
		report = &pushReport{}
	}
	var pieces []piece
	var total, sent int64
	cut := false // the pieces have been worked out
	for i := 0; ; i++ {
		send := func() error {
			tip, err := m.remoteTip(ctx, id, row, cred)
			if err != nil {
				return err
			}
			if tip != "" {
				// The space may hold more than head, which a run before sent.
				if err := m.onlyOurs(ctx, id, tip, src.Head(ctx)); err != nil {
					return err
				}
			}
			if !cut {
				if pieces, err = m.pieces(ctx, src, tip, head); err != nil {
					return err
				}
				cut = true
				for _, p := range pieces {
					total += p.Bytes
				}
			}
			if i >= len(pieces) {
				return nil
			}
			if report.Pushing != nil {
				if err := report.Pushing(pieces[i].Commit, int64(i+1), sent+pieces[i].Bytes); err != nil {
					return err
				}
			}
			os.RemoveAll(dir)
			return m.pushScratch(ctx, src, dir, pieces[i].Commit, row)
		}
		if report.Still != nil {
			if err := report.Still(ctx); err != nil {
				return head, err
			}
		}
		for try := 0; ; try++ {
			err = send()
			// Only the first piece is tried again: a repository just made is
			// sometimes not found for a few seconds.
			if err == nil || i > 0 || errors.Is(err, ErrConnectConflict) || try >= len(m.opt.PushRetry) {
				break
			}
			select {
			case <-ctx.Done():
				return head, ctx.Err()
			case <-time.After(m.opt.PushRetry[try]):
			}
		}
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && i < len(pieces) {
			err = said(codeRemoteUnavailable, err, "A part of the history (%d MB) could not be uploaded within %s.", pieces[i].Bytes>>20, m.uploadTimeout())
		}
		if err != nil || i >= len(pieces) {
			return head, err
		}
		sent += pieces[i].Bytes
		if p := report.Progress; p != nil {
			p.Advanced()
			p.At("upload", int64(i+1), int64(len(pieces)), sent, total)
		}
		if i == len(pieces)-1 {
			return head, nil
		}
	}
}

// pieces cuts what head has and from does not ("" for all of it) along head's
// first parents, oldest first: each piece's commit can be pushed after the one
// before it, and brings the commits merged into it.
func (m *Manager) pieces(ctx context.Context, src *gitstore.Repo, from, head string) ([]piece, error) {
	g, err := m.newCommits(ctx, src, from, head)
	if err != nil {
		return nil, err
	}
	var chain []string
	for c := head; ; {
		parents, ok := g.parents[c]
		if !ok {
			break
		}
		chain = append(chain, c)
		if len(parents) == 0 {
			break
		}
		c = parents[0]
	}
	slices.Reverse(chain)
	limit := m.pieceBytes
	if limit <= 0 {
		limit = defaultPieceBytes
	}
	// after[c]: c has from in its history, so that pushing c moves the branch
	// forward. A side branch may have it where the first parents do not yet.
	after := map[string]bool{}
	seen := map[string]bool{}
	// take counts c and the commits under it that no piece has yet.
	take := func(c string) (n int64) {
		stack := []string{c}
		for len(stack) > 0 {
			c := stack[len(stack)-1]
			if _, done := after[c]; done {
				stack = stack[:len(stack)-1]
				continue
			}
			ready, has := true, from == ""
			for _, p := range g.parents[c] {
				_, in := g.parents[p]
				if _, done := after[p]; in && !done {
					stack, ready = append(stack, p), false
				}
				has = has || p == from || after[p]
			}
			if !ready {
				continue
			}
			stack = stack[:len(stack)-1]
			after[c] = has
			for _, b := range g.blobs[c] {
				if !seen[b] {
					seen[b] = true
					n += g.sizes[b]
				}
			}
		}
		return n
	}
	var out []piece
	var size int64
	end := "" // the newest commit the piece being filled can end at
	for _, c := range chain {
		n := take(c)
		if end != "" && size > 0 && size+n > limit {
			out, size, end = append(out, piece{end, size}), 0, ""
		}
		size += n
		if after[c] {
			end = c
		}
	}
	if len(chain) > 0 {
		out = append(out, piece{head, size})
	}
	return out, nil
}

// commitGraph is the commits to be sent: their parents, the files' contents
// each one brings and the size of each.
type commitGraph struct {
	parents, blobs map[string][]string
	sizes          map[string]int64
}

// newCommits reads the commits head has and from does not. The lists are read as
// they come: a long history's are larger than what the runner keeps.
func (m *Manager) newCommits(ctx context.Context, src *gitstore.Repo, from, head string) (*commitGraph, error) {
	g := &commitGraph{parents: map[string][]string{}, blobs: map[string][]string{}, sizes: map[string]int64{}}
	revs := []string{"rev-list", "--parents", head}
	log := []string{"log", "--raw", "--no-abbrev", "--no-renames", "-z", "--format=%H", head}
	if from != "" {
		revs, log = append(revs, "--not", from), append(log, "^"+from)
	}
	err := m.eachRecord(ctx, src, gitstore.Cmd{Args: revs}, '\n', func(line string) {
		if f := strings.Fields(line); len(f) > 0 {
			g.parents[f[0]] = f[1:]
		}
	})
	if err != nil || len(g.parents) == 0 {
		return g, err
	}
	// The log is "<commit>", then ":<modes> <ids> <status>" and a path for each
	// file, all ending in NUL.
	commit, path := "", false
	var ids []string
	err = m.eachRecord(ctx, src, gitstore.Cmd{Args: append(log, "--")}, 0, func(rec string) {
		rec = strings.TrimPrefix(rec, "\n")
		switch {
		case path:
			path = false
		case strings.HasPrefix(rec, ":"):
			path = true
			f := strings.Fields(rec)
			if len(f) < 5 || f[4] == "D" || f[1] == "160000" { // removed, or a commit of another repository
				return
			}
			g.blobs[commit] = append(g.blobs[commit], f[3])
			if _, ok := g.sizes[f[3]]; !ok {
				g.sizes[f[3]] = 0
				ids = append(ids, f[3])
			}
		case rec != "":
			commit = rec
		}
	})
	if err != nil {
		return nil, err
	}
	for part := range slices.Chunk(ids, 10000) {
		c := gitstore.Cmd{Args: []string{"cat-file", "--batch-check"}, Stdin: []byte(strings.Join(part, "\n") + "\n")}
		err := m.eachRecord(ctx, src, c, '\n', func(line string) {
			if f := strings.Fields(line); len(f) == 3 {
				g.sizes[f[0]], _ = strconv.ParseInt(f[2], 10, 64)
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return g, nil
}

// eachRecord runs a git command in src and calls f with each record of its
// output, which ends in sep, without holding the whole.
func (m *Manager) eachRecord(ctx context.Context, src *gitstore.Repo, c gitstore.Cmd, sep byte, f func(string)) error {
	w := &recordWriter{sep: sep, f: f}
	c.Dir, c.Stdout, c.AllowUnsafe = src.Dir(), w, m.opt.RemotePolicy.AllowUnsafe
	_, stderr, err := m.gitRunner().Run(ctx, c)
	if err != nil {
		sub, _ := gitstore.Subcommand(c.Args)
		return &gitstore.GitError{Sub: sub, Stderr: stderr, Err: err}
	}
	return nil
}

type recordWriter struct {
	sep  byte
	rest []byte
	f    func(string)
}

func (w *recordWriter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, w.sep)
		if i < 0 {
			w.rest = append(w.rest, p...)
			return n, nil
		}
		w.f(string(append(w.rest, p[:i]...)))
		w.rest, p = w.rest[:0], p[i+1:]
	}
}
