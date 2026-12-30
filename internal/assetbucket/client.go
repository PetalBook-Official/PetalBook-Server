// Package assetbucket is the server's client of an S3-compatible bucket that
// holds attachments (docs/api.md "Attachments in an S3-compatible bucket"). It
// writes, reads and deletes objects and nothing more: which objects exist is
// the state database's business (store.BucketObjects), so the bucket is listed
// only to purge a space.
//
// Every call is made with the AWS SDK for Go v2, through an HTTP client that
// refuses to connect to a private address (the public-address check of the
// outbound calls an administrator's configuration makes), with the SDK's
// retries and backoff. Uploads are streamed from a file or from memory with a
// Content-MD5 the bucket checks; a body is never held whole in memory.
package assetbucket

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"petalbook.app/server/internal/dailyfetch"
)

// Config is where the bucket is and how to sign in to it.
type Config struct {
	Endpoint  string // https://host[:port], or http://127.0.0.1:port for a test
	Region    string
	Bucket    string
	Prefix    string // "" or ending in "/"
	PathStyle bool
	AccessKey string
	SecretKey string
}

// Options configures a Client beyond its Config.
type Options struct {
	// MaxAttempts is how many times a request is tried (default 4).
	MaxAttempts int
	// Backoff is the wait before try n (n from 1); default: exponential from
	// 200 ms with jitter, to 5 s.
	Backoff func(n int) time.Duration
	// RequestTimeout bounds the wait for a response's headers, after the request
	// is written (default 60 s).
	RequestTimeout time.Duration
}

// The kinds of failure a call reports.
type Kind int

const (
	// KindUnavailable: the bucket did not answer, or answered with a failure
	// that is the service's (5xx, throttling). Tried again later.
	KindUnavailable Kind = iota
	// KindRefused: the bucket answered and said no (keys, permission, no such
	// bucket). It will not change by trying again.
	KindRefused
	// KindChecksum: what the bucket stored or sent is not what was meant.
	KindChecksum
	// KindNotFound: no such object.
	KindNotFound
	// KindAddress: the address is not one the server may connect to.
	KindAddress
)

// Error is a failure of a call. Its text never has a key: it names the call,
// what the service said (its code and status) and nothing from the request.
type Error struct {
	Kind Kind
	Msg  string
	Err  error
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Err }

// KindOf returns the kind of an error of this package (KindUnavailable for any
// other: what is not understood is not a refusal).
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindUnavailable
}

// IsFull reports whether the bucket said that it has no room left.
func IsFull(err error) bool {
	var he interface{ HTTPStatusCode() int }
	return errors.As(err, &he) && he.HTTPStatusCode() == http.StatusInsufficientStorage
}

// ValidPrefix reports whether a prefix may name a folder of the bucket: empty,
// or segments of printable characters ending in "/", with no "..", no leading
// "/" and no control character.
func ValidPrefix(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > 512 || strings.HasPrefix(p, "/") || !strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return false
		}
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return false
		}
	}
	return true
}

// ParseEndpoint checks the address of a bucket: https, or plain http for a
// loopback address (a test). It returns the address without a path.
func ParseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("the endpoint is an address like https://s3.example.com")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !loopbackHost(u.Hostname()) {
			return nil, errors.New("the endpoint must be https (plain http is for a loopback address only)")
		}
	default:
		return nil, errors.New("the endpoint must be https")
	}
	u.Path = ""
	return u, nil
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.IsLoopback()
}

// Client is safe for concurrent use.
type Client struct {
	cfg Config
	s3  *s3.Client
}

// New makes a client. It does not connect.
func New(cfg Config, o Options) (*Client, error) {
	u, err := ParseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	if cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("the bucket and both keys are required")
	}
	if !ValidPrefix(cfg.Prefix) {
		return nil, errors.New("the prefix is folders that end in /, like pb/")
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 4
	}
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = 60 * time.Second
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	backoff := retry.BackoffDelayer(retry.NewExponentialJitterBackoff(5 * time.Second))
	if o.Backoff != nil {
		backoff = backoffFunc(o.Backoff)
	}
	hc := httpClient(u, o.RequestTimeout)
	cl := s3.New(s3.Options{
		Region:       region,
		BaseEndpoint: aws.String(u.String()),
		UsePathStyle: cfg.PathStyle,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		HTTPClient:   hc,
		Retryer: retry.NewStandard(func(so *retry.StandardOptions) {
			so.MaxAttempts = o.MaxAttempts
			so.Backoff = backoff
			so.RateLimiter = ratelimit.None
		}),
		// A checksum is sent where the request has one (Content-MD5, below), not
		// added to every request: many S3-compatible services refuse the
		// SDK's default trailing checksum.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &Client{cfg: cfg, s3: cl}, nil
}

type backoffFunc func(n int) time.Duration

func (f backoffFunc) BackoffDelay(attempt int, _ error) (time.Duration, error) {
	return f(attempt), nil
}

// httpClient connects only to public addresses (the check of the outbound
// calls, at connect time, on the address the name resolves to), except for a
// loopback endpoint over plain http, which connects only to loopback. Redirects
// are not followed.
func httpClient(u *url.URL, headerTimeout time.Duration) *http.Client {
	refuse := func(ip netip.Addr) bool { return !dailyfetch.Public(ip) }
	if u.Scheme == "http" {
		refuse = func(ip netip.Addr) bool { return !ip.Unmap().IsLoopback() }
	}
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second, Control: dailyfetch.RefuseAddrs(refuse)}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:            d.DialContext,
			Proxy:                  nil,
			TLSHandshakeTimeout:    15 * time.Second,
			ResponseHeaderTimeout:  headerTimeout,
			MaxResponseHeaderBytes: dailyfetch.MaxResponseHeaderBytes,
			MaxIdleConnsPerHost:    8,
			IdleConnTimeout:        60 * time.Second,
			ExpectContinueTimeout:  time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Prefix is the prefix the objects are under.
func (c *Client) Prefix() string { return c.cfg.Prefix }

// SpacePrefix is the folder of a space: <prefix><space id>/.
func (c *Client) SpacePrefix(space string) string { return c.cfg.Prefix + space + "/" }

// Key is the key of the file rel (below assets/) of a space.
func (c *Client) Key(space, rel string) string { return c.SpacePrefix(space) + rel }

// SplitKey is the space and the path of a key made by Key; ok is false for a key
// that is not one.
func (c *Client) SplitKey(key string) (space, rel string, ok bool) {
	below, ok := strings.CutPrefix(key, c.cfg.Prefix)
	if !ok {
		return "", "", false
	}
	space, rel, ok = strings.Cut(below, "/")
	return space, rel, ok && space != "" && rel != ""
}

// Source is what an upload sends: a file or memory, size bytes, read from the
// start each time it is tried (Seek).
type Source struct {
	Body io.ReadSeeker
	Size int64
	// MD5 is the digest of the whole body; the bucket checks it.
	MD5 [md5.Size]byte
}

// MemorySource is the source of data held in memory.
func MemorySource(data []byte) Source {
	return Source{Body: bytes.NewReader(data), Size: int64(len(data)), MD5: md5.Sum(data)}
}

// FileSource is the source of a file: read once to take its digest, then
// streamed from the start by each try. f is not closed.
func FileSource(f *os.File, size int64) (Source, error) {
	h := md5.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, size))
	if err != nil {
		return Source{}, err
	}
	if n != size {
		return Source{}, fmt.Errorf("the file has %d bytes, not %d", n, size)
	}
	var s Source
	copy(s.MD5[:], h.Sum(nil))
	s.Body, s.Size = io.NewSectionReader(f, 0, size), size
	return s, nil
}

// Put writes the object at key with the source's contents, which the bucket
// checks against the digest. The object is visible only when all of it was
// received (that is how a PUT works): an upload cut short leaves nothing.
func (c *Client) Put(ctx context.Context, key string, src Source) error {
	if _, err := src.Body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	out, err := c.s3.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(c.cfg.Bucket),
		Key:           aws.String(key),
		Body:          src.Body,
		ContentLength: aws.Int64(src.Size),
		ContentMD5:    aws.String(base64.StdEncoding.EncodeToString(src.MD5[:])),
	})
	if err != nil {
		return c.fail("write", err)
	}
	// An endpoint that answers an ETag of a plain upload gives the digest back:
	// a different one is a body that arrived changed.
	if etag := strings.Trim(aws.ToString(out.ETag), `"`); len(etag) == 32 && isHex(etag) && !strings.EqualFold(etag, hex.EncodeToString(src.MD5[:])) {
		return &Error{Kind: KindChecksum, Msg: "The bucket stored the object with another digest than it was sent with."}
	}
	return nil
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// Get opens the object at key for reading; size is the length the table has
// for it and the object must have the same (a different one is KindChecksum).
// The caller closes the body. KindNotFound when there is no such object.
func (c *Client) Get(ctx context.Context, key string, size int64) (io.ReadCloser, error) {
	out, err := c.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.cfg.Bucket), Key: aws.String(key)})
	if err != nil {
		return nil, c.fail("read", err)
	}
	if got := aws.ToInt64(out.ContentLength); size >= 0 && got != size {
		out.Body.Close()
		return nil, &Error{Kind: KindChecksum, Msg: fmt.Sprintf("The bucket's object has %d bytes, and %d were written.", got, size)}
	}
	return out.Body, nil
}

// Delete deletes the object at key; one that is not there is not an error.
func (c *Client) Delete(ctx context.Context, key string) error {
	_, err := c.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(c.cfg.Bucket), Key: aws.String(key)})
	if err != nil {
		if e := c.fail("delete", err); KindOf(e) != KindNotFound {
			return e
		}
	}
	return nil
}

// DeletePrefix deletes up to max objects under prefix with del, which may leave
// one (gone is false; nil: Delete), and says whether none is left but those: a
// whole look at the prefix deleted nothing. One LIST per 1000 objects.
func (c *Client) DeletePrefix(ctx context.Context, prefix string, max int, del func(ctx context.Context, key string) (gone bool, err error)) (done bool, n int, err error) {
	if del == nil {
		del = func(ctx context.Context, key string) (bool, error) { return true, c.Delete(ctx, key) }
	}
	for n < max {
		before := n
		var next *string
		for {
			out, err := c.s3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(c.cfg.Bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1000), ContinuationToken: next})
			if err != nil {
				return false, n, c.fail("list", err)
			}
			for _, o := range out.Contents {
				gone, err := del(ctx, aws.ToString(o.Key))
				if err != nil {
					return false, n, err
				}
				if gone {
					n++
				}
			}
			next = out.NextContinuationToken
			if n >= max || !aws.ToBool(out.IsTruncated) || aws.ToString(next) == "" {
				break
			}
		}
		if n == before {
			return true, n, nil
		}
	}
	return false, n, nil
}

// Check writes, reads back and deletes a probe object under the prefix: the
// keys, the permissions and the checksum all work. The error says why not.
func (c *Client) Check(ctx context.Context) error {
	var r [8]byte
	if _, err := rand.Read(r[:]); err != nil {
		return err
	}
	key := c.cfg.Prefix + ".petalbook-check/" + hex.EncodeToString(r[:])
	body := []byte("petalbook " + hex.EncodeToString(r[:]))
	if err := c.Put(ctx, key, MemorySource(body)); err != nil {
		return err
	}
	rc, err := c.Get(ctx, key, int64(len(body)))
	if err != nil {
		c.Delete(context.WithoutCancel(ctx), key)
		return err
	}
	got, rerr := io.ReadAll(io.LimitReader(rc, int64(len(body))+1))
	rc.Close()
	if err := c.Delete(ctx, key); err != nil {
		return err
	}
	if rerr != nil {
		return c.fail("read", rerr)
	}
	if !bytes.Equal(got, body) {
		return &Error{Kind: KindChecksum, Msg: "The bucket gave back something other than what was written."}
	}
	return nil
}

// fail turns an SDK error into one of this package's, with a text that has
// nothing of the request in it.
func (c *Client) fail(what string, err error) error {
	var ae smithy.APIError
	var he interface{ HTTPStatusCode() int }
	status := 0
	if errors.As(err, &he) {
		status = he.HTTPStatusCode()
	}
	if errors.As(err, &ae) {
		code := ae.ErrorCode()
		switch {
		case code == "NoSuchKey" || code == "NotFound" || status == http.StatusNotFound && code != "NoSuchBucket":
			return &Error{Kind: KindNotFound, Msg: "There is no such object in the bucket.", Err: err}
		case code == "BadDigest" || code == "InvalidDigest" || code == "XAmzContentSHA256Mismatch" || code == "InvalidChecksum":
			return &Error{Kind: KindChecksum, Msg: "The bucket refused the object: its contents did not match the digest sent (" + code + ").", Err: err}
		case code == "NoSuchBucket":
			return &Error{Kind: KindRefused, Msg: "The bucket does not exist at that endpoint.", Err: err}
		case code == "InvalidAccessKeyId" || code == "SignatureDoesNotMatch" || code == "AccessDenied" || code == "InvalidToken" || code == "AuthorizationHeaderMalformed" ||
			code == "AllAccessDisabled" || status == http.StatusForbidden || status == http.StatusUnauthorized:
			return &Error{Kind: KindRefused, Msg: fmt.Sprintf("The bucket refused the %s: the keys or their permissions are not right (%s).", what, code), Err: err}
		case status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout:
			return &Error{Kind: KindRefused, Msg: fmt.Sprintf("The bucket refused the %s (%d %s).", what, status, code), Err: err}
		}
		return &Error{Kind: KindUnavailable, Msg: fmt.Sprintf("The bucket could not do the %s (%d %s).", what, status, code), Err: err}
	}
	var ne *net.OpError
	switch {
	case strings.Contains(err.Error(), "is not a public address") || strings.Contains(err.Error(), "not an address"):
		return &Error{Kind: KindAddress, Msg: "The endpoint is not a public address.", Err: err}
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{Kind: KindUnavailable, Msg: "The bucket did not answer in time.", Err: err}
	case errors.As(err, &ne), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return &Error{Kind: KindUnavailable, Msg: "The bucket cannot be reached.", Err: err}
	}
	return &Error{Kind: KindUnavailable, Msg: "The bucket could not do the " + what + ".", Err: err}
}
