package githubapp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"petalbook.app/server/internal/dailyfetch"
)

// The contents of files are streamed, so they need a client of their own: no
// limit on the whole request, and one that connects only where the server may.

// NewBlobRequest is the request for the raw contents of a blob of a repository
// by its id, with token. It goes to the API base and nowhere else.
func (c *Client) NewBlobRequest(ctx context.Context, token string, repoID int64, sha string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.api+"/repositories/"+strconv.FormatInt(repoID, 10)+"/git/blobs/"+url.PathEscape(sha), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github.raw+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return req, nil
}

// maxTree is the most of a listing of a tree that is read: GitHub cuts one at 7 MB.
const maxTree = 32 << 20

// TreeSizes is the size of each file in the tree of a commit, by its blob id, asked for in
// one request. Of a tree too large to be listed at once it has a part.
func (c *Client) TreeSizes(ctx context.Context, token string, repoID int64, commit string) (map[string]int64, error) {
	if !shaRe.MatchString(commit) {
		return nil, errors.New("github: unusable commit")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.api+"/repositories/"+strconv.FormatInt(repoID, 10)+"/git/trees/"+commit+"?recursive=1", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := c.StreamClient().Do(req)
	if err != nil {
		return nil, errors.New("github: the files of a commit could not be listed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("github: the files of a commit could not be listed: status " + strconv.Itoa(resp.StatusCode))
	}
	var list struct {
		Tree []struct {
			Type, SHA string
			Size      int64
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTree)).Decode(&list); err != nil {
		return nil, errors.New("github: the list of the files of a commit is not what was expected")
	}
	out := make(map[string]int64, len(list.Tree))
	for _, e := range list.Tree {
		if e.Type == "blob" && e.Size >= 0 {
			out[e.SHA] = e.Size
		}
	}
	return out, nil
}

// StreamClient is the client blob requests are made with.
func (c *Client) StreamClient() *http.Client {
	if hc := c.stream.Load(); hc != nil {
		return hc
	}
	return c.http
}

// GuardStreams makes blob requests go through hc, the server's client with the
// host policy, unless the Client was made with a client of its own or reaches
// the API through a proxy, which hc never uses.
func (c *Client) GuardStreams(hc *http.Client) {
	if c.ownHTTP && !c.proxied && hc != nil {
		c.stream.Store(hc)
	}
}

// proxiedClient is the client for a server that reaches the API through a proxy
// of its environment, as its other requests to GitHub do; nil when it does not.
// The proxy connects, so there is no address to check here: the API base is the
// one the server was started with, and no redirect is followed.
func proxiedClient(api string, proxy func(*http.Request) (*url.URL, error)) *http.Client {
	req, err := http.NewRequest(http.MethodGet, api, nil)
	if err != nil {
		return nil
	}
	if u, err := proxy(req); err != nil || u == nil {
		return nil
	}
	hc := guardedClient(api)
	t := hc.Transport.(*http.Transport)
	t.Proxy = proxy
	t.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	return hc
}

// guardedClient connects only to public addresses, or only to loopback when the
// API base is a loopback address; no proxy and no redirect.
func guardedClient(api string) *http.Client {
	refuse := func(ip netip.Addr) bool { return !dailyfetch.Public(ip) }
	if u, err := url.Parse(api); err == nil && IsLoopback(u.Hostname()) {
		refuse = func(ip netip.Addr) bool { return !ip.Unmap().IsLoopback() }
	}
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: dailyfetch.RefuseAddrs(refuse)}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:            d.DialContext,
			TLSHandshakeTimeout:    10 * time.Second,
			MaxResponseHeaderBytes: dailyfetch.MaxResponseHeaderBytes,
			MaxIdleConnsPerHost:    4,
			IdleConnTimeout:        60 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ForgetToken drops the cached token of spec when it is still tok (GitHub did
// not accept it), so that the next one asked for is new.
func (a *App) ForgetToken(spec TokenSpec, tok string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if k := spec.key(); a.tokens[k].token == tok {
		delete(a.tokens, k)
	}
}
