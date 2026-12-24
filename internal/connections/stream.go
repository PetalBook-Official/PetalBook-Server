package connections

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The one way a request for contents is made and its answer judged, for every
// host. Nothing a host says, and no address or token, goes into an error.

const (
	defaultHeaderTime = 30 * time.Second
	defaultIdleTime   = 60 * time.Second
)

// StreamRequest is a request for contents. Request carries the context, the
// address and the credential; From and N are as of OpenContents.
type StreamRequest struct {
	Provider string
	Request  *http.Request
	From, N  int64
	Times    StreamTimes
	Now      func() time.Time
	// Check looks at the headers of a good answer before any byte is given.
	Check func(http.Header) error
}

var (
	errHeaderTime = errors.New("the host did not answer in time")
	errIdleTime   = errors.New("the host stopped sending")
)

type streamAnswer struct {
	resp   *http.Response
	ctx    context.Context
	cancel context.CancelCauseFunc
	now    time.Time
}

func (a *streamAnswer) close() {
	a.cancel(nil)
	a.resp.Body.Close()
}

// send makes the request: identity encoding, no redirect, no limit on the
// whole, a limit to the headers. A status that is not of success is an error.
func send(hc *http.Client, r StreamRequest) (*streamAnswer, error) {
	parent := r.Request.Context()
	ctx, cancel := context.WithCancelCause(parent)
	req := r.Request.Clone(ctx)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "petalbook")
	cl := *hc
	cl.Timeout, cl.Jar = 0, nil
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	wait := r.Times.Headers
	if wait <= 0 {
		wait = defaultHeaderTime
	}
	timer := time.AfterFunc(wait, func() { cancel(errHeaderTime) })
	resp, err := cl.Do(req)
	// The text of an error is part of the answer waited for.
	defer timer.Stop()
	if err == nil && ctx.Err() != nil {
		resp.Body.Close()
		err = ctx.Err()
	}
	if err != nil {
		err = readFailure(r.Provider, parent, ctx, err)
		cancel(nil)
		return nil, err
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	a := &streamAnswer{resp: resp, ctx: ctx, cancel: cancel, now: now}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		err := statusFailure(r.Provider, resp, now)
		a.close()
		return nil, err
	}
	if !timer.Stop() {
		a.close()
		return nil, hostError(r.Provider, CodeUnavailable, http.StatusServiceUnavailable, errHeaderTime)
	}
	return a, nil
}

// OpenStream makes the request and gives the wanted bytes of the answer.
func OpenStream(hc *http.Client, r StreamRequest) (*Contents, error) {
	part := r.From > 0 || r.N >= 0
	if part {
		v := "bytes=" + strconv.FormatInt(r.From, 10) + "-"
		if r.N >= 0 && r.From+r.N > r.From {
			v += strconv.FormatInt(r.From+r.N-1, 10)
		}
		r.Request.Header.Set("Range", v)
	}
	a, err := send(hc, r)
	if err != nil {
		return nil, err
	}
	body, size, err := judge(r, part, a)
	if err != nil {
		a.close()
		return nil, err
	}
	var skip int64
	if a.resp.StatusCode == http.StatusOK {
		skip = r.From
	}
	return &Contents{Body: body, Size: size, Skip: skip, Rate: rateOf(a.resp.Header, a.now)}, nil
}

// HeadStream makes a request that has no body to read and gives its headers.
func HeadStream(hc *http.Client, r StreamRequest) (http.Header, RateState, error) {
	a, err := send(hc, r)
	if err != nil {
		return nil, RateState{}, err
	}
	defer a.close()
	return a.resp.Header, rateOf(a.resp.Header, a.now), nil
}

// judge decides by the status and Content-Range what of the body is wanted.
func judge(r StreamRequest, part bool, a *streamAnswer) (io.ReadCloser, int64, error) {
	resp := a.resp
	bad := func(why string) (io.ReadCloser, int64, error) {
		return nil, 0, hostError(r.Provider, CodeUnavailable, http.StatusServiceUnavailable, errors.New(why))
	}
	if e := resp.Header.Get("Content-Encoding"); e != "" && !strings.EqualFold(e, "identity") {
		return bad("the answer is encoded")
	}
	if r.Check != nil {
		if err := r.Check(resp.Header); err != nil {
			return nil, 0, err
		}
	}
	b := NewStreamBody(r.Request.Context(), a.ctx, a.cancel, resp.Body, r.Times.Idle, r.Provider)
	if resp.StatusCode == http.StatusPartialContent {
		from, to, size, ok := ContentRange(resp.Header.Get("Content-Range"))
		switch {
		case !part:
			return bad("a part was sent and none was asked for")
		case !ok || from != r.From:
			return bad("another part was sent than was asked for")
		case r.N < 0 && to != size-1:
			return bad("the part sent does not reach the end")
		case r.N >= 0 && (to-from+1 > r.N || to-from+1 < r.N && to != size-1):
			return bad("the part sent has another length than was asked for")
		case resp.ContentLength >= 0 && resp.ContentLength != to-from+1:
			return bad("the lengths of the answer disagree")
		}
		b.Limit(0, to-from+1, true)
		return b, size, nil
	}
	size := resp.ContentLength
	if size >= 0 && r.From > 0 && r.From >= size {
		return nil, 0, rangeFailure(r.Provider)
	}
	want := r.N
	if size >= 0 && (want < 0 || want > size-r.From) {
		want = size - r.From
	}
	b.Limit(r.From, want, size >= 0)
	return b, size, nil
}

// ContentRange reads "bytes from-to/size"; size is -1 when it is "*".
func ContentRange(v string) (from, to, size int64, ok bool) {
	v, ok = strings.CutPrefix(v, "bytes ")
	span, total, ok2 := strings.Cut(v, "/")
	a, z, ok3 := strings.Cut(span, "-")
	if !ok || !ok2 || !ok3 {
		return 0, 0, 0, false
	}
	var e1, e2, e3 error
	from, e1 = strconv.ParseInt(a, 10, 64)
	to, e2 = strconv.ParseInt(z, 10, 64)
	size = -1
	if total != "*" {
		size, e3 = strconv.ParseInt(total, 10, 64)
	}
	ok = e1 == nil && e2 == nil && e3 == nil && from >= 0 && to >= from && (size == -1 || to < size)
	return from, to, size, ok
}

func rateNumber(h http.Header, name string) (int64, bool) {
	for _, prefix := range []string{"X-RateLimit-", "RateLimit-"} {
		if n, err := strconv.ParseInt(h.Get(prefix+name), 10, 64); err == nil && n >= 0 {
			return n, true
		}
	}
	return 0, false
}

func rateOf(h http.Header, now time.Time) RateState {
	s := RateState{Limit: -1, Remaining: -1}
	if n, ok := rateNumber(h, "Limit"); ok {
		s.Limit = int(n)
	}
	if n, ok := rateNumber(h, "Remaining"); ok {
		s.Remaining = int(n)
	}
	if n, ok := rateNumber(h, "Reset"); ok && n > 0 {
		if n < 1e9 { // seconds from now
			s.Reset = now.Add(time.Duration(n) * time.Second)
		} else {
			s.Reset = time.Unix(n, 0)
		}
	}
	return s
}

// hostError is an error whose texts are the server's own.
func hostError(provider, code string, status int, cause error) *Error {
	msg := "The repository's host could not give the file right now."
	switch code {
	case CodeNotFound:
		msg = "The repository's host does not have the file."
	case CodeRefused:
		msg = "The repository's host refused to give the file."
	case CodeTooLarge:
		msg = "The file is too large to be read from the repository's host this way."
	case CodeRateLimited:
		msg = "The repository's host is limiting this server for a moment."
	case CodeRangeNotSatisfiable:
		msg = "That part is past the end of the file."
	}
	return &Error{Provider: provider, Code: code, Status: status, Msg: msg, Err: cause}
}

// MismatchError is the answer when a host's file is not the one asked for.
func MismatchError(provider string) *Error {
	return hostError(provider, CodeUnavailable, http.StatusServiceUnavailable, ErrContentMismatch)
}

func rangeFailure(provider string) *Error {
	return hostError(provider, CodeRangeNotSatisfiable, http.StatusRequestedRangeNotSatisfiable, ErrRangeNotSatisfiable)
}

func statusFailure(provider string, resp *http.Response, now time.Time) *Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	said := strings.ToLower(string(body))
	h := resp.Header
	status := resp.StatusCode
	cause := errors.New("the host answered " + strconv.Itoa(status))
	rate := rateOf(h, now)
	retry := h.Get("Retry-After")
	switch {
	case status == http.StatusTooManyRequests ||
		status == http.StatusForbidden && (retry != "" || rate.Remaining == 0 || strings.Contains(said, "rate limit")):
		e := hostError(provider, CodeRateLimited, http.StatusTooManyRequests, cause)
		e.RetryAfter = time.Minute
		if s, err := strconv.ParseInt(retry, 10, 64); err == nil && s >= 0 {
			e.RetryAfter = time.Duration(s) * time.Second
		} else if at, err := http.ParseTime(retry); err == nil {
			e.RetryAfter = at.Sub(now)
		} else if !rate.Reset.IsZero() && (status == http.StatusTooManyRequests || rate.Remaining == 0) {
			e.RetryAfter = rate.Reset.Sub(now)
		}
		e.RetryAfter = max(e.RetryAfter, time.Second)
		return e
	case status == http.StatusUnauthorized:
		return hostError(provider, CodeRefused, http.StatusForbidden, ErrUnauthorized)
	case status == http.StatusRequestEntityTooLarge || status == http.StatusForbidden && strings.Contains(said, "too_large"):
		return hostError(provider, CodeTooLarge, http.StatusRequestEntityTooLarge, cause)
	case status == http.StatusForbidden:
		return hostError(provider, CodeRefused, http.StatusForbidden, cause)
	case status == http.StatusNotFound || status == http.StatusGone:
		return hostError(provider, CodeNotFound, http.StatusNotFound, cause)
	case status == http.StatusRequestedRangeNotSatisfiable:
		return rangeFailure(provider)
	}
	return hostError(provider, CodeUnavailable, http.StatusServiceUnavailable, cause)
}

// readFailure turns a failure of the transport into an error whose cause says
// only what kind of failure it was.
func readFailure(provider string, parent, ctx context.Context, err error) *Error {
	var (
		dns  *net.DNSError
		cert *tls.CertificateVerificationError
		op   *net.OpError
		ne   net.Error
	)
	cause := errors.New("the connection failed")
	switch why := context.Cause(ctx); {
	case parent.Err() != nil:
		cause = parent.Err()
	case errors.Is(why, errHeaderTime), errors.Is(why, errIdleTime):
		cause = why
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		cause = io.ErrUnexpectedEOF
	case errors.As(err, &dns):
		cause = errors.New("the host's name was not found")
	case errors.As(err, &cert):
		cause = errors.New("the host's certificate was not accepted")
	case errors.As(err, &op) && op.Op == "dial":
		cause = errors.New("the host could not be connected to")
	case errors.As(err, &ne) && ne.Timeout():
		cause = errors.New("the connection timed out")
	}
	return hostError(provider, CodeUnavailable, http.StatusServiceUnavailable, cause)
}

// StreamBody reads an answer's body: it skips to the part, never gives more
// than was announced, ends a request that stops sending, and reports one that
// ends early.
type StreamBody struct {
	parent, ctx context.Context
	cancel      context.CancelCauseFunc
	rc          io.ReadCloser
	idle        time.Duration
	timer       *time.Timer
	provider    string
	skip, left  int64 // left < 0: to the end
	exact       bool  // left bytes must come
}

// NewStreamBody wraps rc, the body of a request made with ctx, a child of
// parent that cancel ends.
func NewStreamBody(parent, ctx context.Context, cancel context.CancelCauseFunc, rc io.ReadCloser, idle time.Duration, provider string) *StreamBody {
	if idle <= 0 {
		idle = defaultIdleTime
	}
	return &StreamBody{parent: parent, ctx: ctx, cancel: cancel, rc: rc, idle: idle, provider: provider, left: -1}
}

// Limit says what of the body is given: n bytes (< 0: to the end) after skip;
// exact when that many are known to be there.
func (b *StreamBody) Limit(skip, n int64, exact bool) { b.skip, b.left, b.exact = skip, n, exact }

func (b *StreamBody) read(p []byte) (int, error) {
	if b.timer == nil {
		b.timer = time.AfterFunc(b.idle, func() { b.cancel(errIdleTime) })
	} else {
		b.timer.Reset(b.idle)
	}
	n, err := b.rc.Read(p)
	b.timer.Stop()
	if err != nil && err != io.EOF {
		err = readFailure(b.provider, b.parent, b.ctx, err)
	}
	return n, err
}

func (b *StreamBody) Read(p []byte) (int, error) {
	if err := b.parent.Err(); err != nil {
		return 0, readFailure(b.provider, b.parent, b.ctx, err)
	}
	for b.skip > 0 {
		var scratch [32 << 10]byte
		n, err := b.read(scratch[:min(int64(len(scratch)), b.skip)])
		b.skip -= int64(n)
		if err == io.EOF && (b.skip > 0 || b.exact) {
			return 0, readFailure(b.provider, b.parent, b.ctx, io.ErrUnexpectedEOF)
		}
		if err != nil {
			return 0, err
		}
	}
	if b.left == 0 {
		return 0, io.EOF
	}
	if b.left > 0 && int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.read(p)
	if b.left > 0 {
		b.left -= int64(n)
	}
	if err == io.EOF && b.exact && b.left > 0 {
		err = readFailure(b.provider, b.parent, b.ctx, io.ErrUnexpectedEOF)
	}
	return n, err
}

// Close ends the request.
func (b *StreamBody) Close() error {
	b.cancel(nil)
	return b.rc.Close()
}
