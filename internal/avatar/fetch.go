package avatar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/images"
)

// Fetcher gets the picture of an account at a provider, once, when a person
// asks to take it. Every connection goes through the public-address check of
// dailyfetch (on the address about to be connected, after the name resolved),
// nothing is followed across a redirect, no proxy of the environment is used,
// the answer is read up to MaxBytes and the time is short.
type Fetcher struct {
	hc *http.Client
	// GitHubBase is where the pictures of GitHub accounts are: the address
	// https://avatars.githubusercontent.com unless a test says otherwise.
	GitHubBase string
	unsafe     bool
}

const fetchTimeout = 10 * time.Second

// MaxBytes is the most an image may be as sent or fetched.
const MaxBytes = 1 << 20

// NewFetcher makes a Fetcher. unsafe lets it reach loopback and private
// addresses over plain http, for tests and a lab.
func NewFetcher(unsafe bool) *Fetcher {
	d := &net.Dialer{Timeout: fetchTimeout}
	if !unsafe {
		d.Control = dailyfetch.RefuseAddrs(func(ip netip.Addr) bool { return !dailyfetch.Public(ip) })
	}
	return &Fetcher{
		unsafe:     unsafe,
		GitHubBase: "https://avatars.githubusercontent.com",
		hc: &http.Client{
			Timeout: fetchTimeout,
			Transport: &http.Transport{
				Proxy: nil, DialContext: d.DialContext, TLSHandshakeTimeout: fetchTimeout, ResponseHeaderTimeout: fetchTimeout,
				DisableKeepAlives: true, MaxResponseHeaderBytes: dailyfetch.MaxResponseHeaderBytes,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// ErrFetch is what a failed fetch is: the person is told only that the picture
// could not be fetched, the detail (an address, a DNS answer) stays in the log.
var ErrFetch = errors.New("avatar: the picture could not be fetched")

// ErrNoSource: the account has no picture the server can take. Only the public
// GitHub's can be: its address follows from the account's id.
var ErrNoSource = errors.New("avatar: no picture to take from that account")

// GitHubURL is the address of the picture of the GitHub account with this id
// (its immutable number), at the size kept. public says the account is at
// github.com, not at a GitHub Enterprise server whose ids are its own (a lab
// started unsafe takes any).
func (f *Fetcher) GitHubURL(accountID string, public bool) (string, error) {
	if (!public && !f.unsafe) || accountID == "" || len(accountID) > 20 {
		return "", ErrNoSource
	}
	for _, r := range accountID {
		if r < '0' || r > '9' {
			return "", ErrNoSource
		}
	}
	return f.GitHubBase + "/u/" + accountID + "?s=" + fmt.Sprint(images.Size), nil
}

// Fetch gets the bytes at raw, at most MaxBytes of them (a *TooLarge past
// that). Only https is fetched (http too when unsafe). The caller handles the
// bytes like any upload: what the host calls them is not asked.
func (f *Fetcher) Fetch(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && !(u.Scheme == "http" && f.unsafe)) {
		return nil, fmt.Errorf("%w: not an address to fetch", ErrFetch)
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFetch, err)
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/webp, image/gif")
	resp, err := f.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFetch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("%w: the host answered %d", ErrFetch, resp.StatusCode)
	}
	if resp.ContentLength > MaxBytes {
		return nil, images.ErrTooLarge{Limit: MaxBytes}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrFetch, err)
	}
	if len(b) > MaxBytes {
		return nil, images.ErrTooLarge{Limit: MaxBytes}
	}
	return b, nil
}
