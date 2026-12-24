package githubapp

import (
	"context"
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

// StreamClient is the client blob requests are made with.
func (c *Client) StreamClient() *http.Client {
	if hc := c.stream.Load(); hc != nil {
		return hc
	}
	return c.http
}

// GuardStreams makes blob requests go through hc, the server's client with the
// host policy, unless the Client was made with a client of its own.
func (c *Client) GuardStreams(hc *http.Client) {
	if c.ownHTTP && hc != nil {
		c.stream.Store(hc)
	}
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
