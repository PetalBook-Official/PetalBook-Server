package mail

import (
	"context"
	"errors"
	"net/textproto"
	"regexp"
	"strings"
	"time"
)

// A message of a long sending (an announcement) is not queued: it is delivered
// at once, on a connection of its own, and how it ended is told, so that who
// sends it can count, try again and never send twice. It stands in no lane of
// the queue and before nothing that waits in one.

// BulkResult is how one such delivery ended.
type BulkResult int

const (
	// BulkDelivered: the server accepted the message.
	BulkDelivered BulkResult = iota
	// BulkRefused: refused for good, for this recipient or this message.
	BulkRefused
	// BulkBusy: refused for now, for this recipient or this message.
	BulkBusy
	// BulkNotSent: the server certainly does not have it, and it is not the
	// recipient's doing (no connection, TLS, signing in, the sender refused).
	BulkNotSent
	// BulkUnknown: handed over, and the answer was not heard. It may have gone.
	BulkUnknown
)

// Outcome is the result of a delivery, with the server's words: shortened, and
// without any address.
type Outcome struct {
	Result BulkResult
	Detail string
}

// errMessage is an error the server gave for the recipient or the message.
type errMessage struct{ err error }

func (e errMessage) Error() string { return e.err.Error() }
func (e errMessage) Unwrap() error { return e.err }

var anAddress = regexp.MustCompile(`[^\s<>()\[\],;:"']+@[^\s<>()\[\],;:"']+`)

// outcomeOf reads the error of send.
func outcomeOf(err error, c *Settings) Outcome {
	if err == nil {
		return Outcome{Result: BulkDelivered}
	}
	detail := anAddress.ReplaceAllString(Describe(err, c), "***")
	detail = strings.ToValidUTF8(detail, "")
	out := Outcome{BulkNotSent, detail}
	var answer *textproto.Error
	var of errMessage
	switch {
	case errors.As(err, new(errUnheard)):
		out.Result = BulkUnknown
	case errors.As(err, &of) && errors.As(err, &answer) && answer.Code != 421:
		// 421 is the server closing down, whoever it was about.
		switch answer.Code / 100 {
		case 5:
			out.Result = BulkRefused
		case 4:
			out.Result = BulkBusy
		}
	}
	return out
}

// SendBulk delivers m now by the site's settings. It returns ErrNotEnabled,
// and sends nothing, while mail is off.
func (s *Service) SendBulk(ctx context.Context, m Message) (Outcome, error) {
	c := s.cfgOf("")
	if c == nil {
		return Outcome{}, ErrNotEnabled
	}
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := s.send(dctx, *c, m, nil)
	out := outcomeOf(err, c)
	var noted error
	if err != nil {
		noted = errors.New(out.Detail)
	}
	s.note("", err == nil, noted, c)
	return out, nil
}
