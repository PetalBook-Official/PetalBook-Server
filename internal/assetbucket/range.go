package assetbucket

import (
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"petalbook.app/server/internal/connections"
)

// GetRange opens n bytes of the object at key from byte from (n < 0: to the
// end), signed as Get is. size is the length the table has for the object
// (< 0: not known); another is KindChecksum. idle ends a bucket that stops
// sending (0: the request timeout). The caller closes the body.
func (c *Client) GetRange(ctx context.Context, key string, size, from, n int64, idle time.Duration) (io.ReadCloser, error) {
	if from < 0 || n == 0 {
		return nil, &Error{Kind: KindRefused, Msg: "That is not a part of an object."}
	}
	past := &Error{Kind: KindRefused, Msg: "That part is past the end of the object.", Err: connections.ErrRangeNotSatisfiable}
	if size >= 0 && from > 0 && from >= size {
		return nil, past
	}
	part := from > 0 || n >= 0
	in := &s3.GetObjectInput{Bucket: aws.String(c.cfg.Bucket), Key: aws.String(key)}
	if part {
		v := "bytes=" + strconv.FormatInt(from, 10) + "-"
		if n >= 0 && from+n > from {
			v += strconv.FormatInt(from+n-1, 10)
		}
		in.Range = aws.String(v)
	}
	rctx, cancel := context.WithCancelCause(ctx)
	out, err := c.s3.GetObject(rctx, in)
	if err != nil {
		cancel(nil)
		if ctx.Err() != nil {
			return nil, &Error{Kind: KindUnavailable, Msg: "The request ended.", Err: ctx.Err()}
		}
		return nil, c.fail("read", err)
	}
	refuse := func(msg string) (io.ReadCloser, error) {
		cancel(nil)
		out.Body.Close()
		return nil, &Error{Kind: KindChecksum, Msg: msg}
	}
	if e := aws.ToString(out.ContentEncoding); e != "" && !strings.EqualFold(e, "identity") {
		return refuse("The bucket sent the object encoded.")
	}
	length := int64(-1)
	if out.ContentLength != nil {
		length = *out.ContentLength
	}
	if idle <= 0 {
		idle = c.idle
	}
	body := connections.NewStreamBody(ctx, rctx, cancel, out.Body, idle, "bucket")
	// Without a Content-Range the bucket sent the whole object.
	if out.ContentRange == nil {
		if size >= 0 && length != size {
			return refuse("The bucket's object has another size than was written.")
		}
		if length >= 0 && from > 0 && from >= length {
			cancel(nil)
			out.Body.Close()
			return nil, past
		}
		want := n
		if length >= 0 && (want < 0 || want > length-from) {
			want = length - from
		}
		body.Limit(from, want, length >= 0)
		return body, nil
	}
	a, z, total, ok := connections.ContentRange(*out.ContentRange)
	got := z - a + 1
	switch {
	case !part || !ok || a != from:
		return refuse("The bucket sent another part than was asked for.")
	case size >= 0 && total != size:
		return refuse("The bucket's object has another size than was written.")
	case n < 0 && z != total-1, n >= 0 && (got > n || got < n && z != total-1):
		return refuse("The bucket sent a part of another length than was asked for.")
	case length >= 0 && length != got:
		return refuse("The lengths of the bucket's answer disagree.")
	}
	body.Limit(0, got, true)
	return body, nil
}
