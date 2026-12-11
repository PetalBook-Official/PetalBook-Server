package github

// Device code sign-in for connecting GitHub where no browser can come back to
// the server (the local engine, a terminal): GitHub's device flow (RFC 8628).
// The server asks GitHub for a code pair and shows the person the user code
// and the address to enter it at; the device code stays here. The person's
// client then polls the server, which asks GitHub no sooner than GitHub's own
// interval says (and slower when it answers slow_down), and makes the
// connection when the person has approved. A flow belongs to the person who
// started it: the poll finds it by the caller, and no other person's poll can
// finish it.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"petalbook.app/server/internal/githubapp"
)

// Codes of the device flow (docs/api.md, "Identity additions", "GitHub").
const (
	CodeDeviceFlowExpired = "device_flow_expired"
	CodeDeviceFlowPending = "device_flow_pending"
)

// deviceCapacity bounds the flows in progress (one per person).
const deviceCapacity = 5000

type deviceFlow struct {
	deviceCode string
	expires    time.Time
	interval   int       // seconds GitHub asks between polls
	next       time.Time // the earliest the next poll goes to GitHub
	busy       bool      // a poll is with GitHub
}

// DeviceStart is what the person is shown.
type DeviceStart struct {
	UserCode        string
	VerificationURI string
	Interval        int
	ExpiresIn       int
}

// DevicePoll is the state of a flow after a poll: Done once the connection is
// made, else Interval is the seconds to wait before polling again.
type DevicePoll struct {
	Done     bool
	Interval int
}

func (s *Service) deviceStale(userID string, f *deviceFlow, now time.Time) bool {
	if now.Before(f.expires) {
		return false
	}
	if s.devices[userID] == f {
		delete(s.devices, userID)
	}
	return true
}

// StartDevice begins a device flow for the person, replacing the one they had.
func (s *Service) StartDevice(ctx context.Context, userID string) (*DeviceStart, error) {
	st, err := s.need(ctx)
	if err != nil {
		return nil, err
	}
	if s.owner != "site" {
		return nil, s.errf(http.StatusForbidden, CodeOwnerNotAllowed, "People do not connect their own accounts at an organisation's GitHub provider.")
	}
	if st.rec.ClientID == "" {
		return nil, s.errf(http.StatusConflict, CodeNotConfigured, "Users cannot connect GitHub accounts: the App's client id is needed.")
	}
	da, err := s.c.StartDevice(ctx, st.rec.ClientID)
	if err != nil {
		var oe *githubapp.OAuthError
		if errors.As(err, &oe) {
			s.log.Warn("GitHub refused a device flow", "provider", s.id, "reason", oe.Code)
			if oe.Code == "device_flow_disabled" {
				return nil, s.errf(http.StatusForbidden, CodeRefused, "The App's device flow is off: switch on \"Enable Device Flow\" in the App's settings on GitHub.")
			}
			return nil, s.errf(http.StatusForbidden, CodeRefused, "GitHub refused to start the sign-in (%s).", sanitize(oe.Code))
		}
		return nil, s.wrap(err)
	}
	if !httpsAddress(da.VerificationURI) {
		s.log.Warn("GitHub gave a verification address that is not https", "provider", s.id)
		return nil, s.errf(http.StatusBadGateway, CodeProviderError, "GitHub's answer has no https address to enter the code at: nothing was started.")
	}
	now := s.opt.Now()
	f := &deviceFlow{deviceCode: da.DeviceCode, expires: now.Add(time.Duration(da.ExpiresIn) * time.Second), interval: da.Interval,
		next: now.Add(time.Duration(da.Interval) * time.Second)}
	s.mu.Lock()
	if len(s.devices) >= deviceCapacity {
		for u, old := range s.devices {
			if !now.Before(old.expires) {
				delete(s.devices, u)
			}
		}
		for len(s.devices) >= deviceCapacity { // still full: the one nearest its end goes
			var first string
			var at time.Time
			for u, old := range s.devices {
				if first == "" || old.expires.Before(at) {
					first, at = u, old.expires
				}
			}
			delete(s.devices, first)
		}
	}
	s.devices[userID] = f
	s.mu.Unlock()
	return &DeviceStart{UserCode: da.UserCode, VerificationURI: da.VerificationURI, Interval: da.Interval, ExpiresIn: da.ExpiresIn}, nil
}

func waitSeconds(d time.Duration) int {
	n := int((d + time.Second - 1) / time.Second)
	if n < 1 {
		n = 1
	}
	return n
}

// PollDevice asks whether the person approved their flow. Before GitHub's
// interval has passed it answers without asking GitHub.
func (s *Service) PollDevice(ctx context.Context, userID string) (*DevicePoll, error) {
	now := s.opt.Now()
	s.mu.Lock()
	f := s.devices[userID]
	if f == nil || s.deviceStale(userID, f, now) {
		s.mu.Unlock()
		return nil, s.errf(http.StatusGone, CodeDeviceFlowExpired, "There is no sign-in waiting: start again.")
	}
	if f.busy || now.Before(f.next) {
		wait := waitSeconds(f.next.Sub(now))
		s.mu.Unlock()
		return &DevicePoll{Interval: wait}, nil
	}
	f.busy = true
	code, interval := f.deviceCode, f.interval
	s.mu.Unlock()

	end := func(drop bool) {
		s.mu.Lock()
		f.busy = false
		if drop && s.devices[userID] == f {
			delete(s.devices, userID)
		}
		s.mu.Unlock()
	}
	st, err := s.need(ctx)
	if err != nil {
		end(true)
		return nil, err
	}
	tok, err := s.c.PollDevice(ctx, st.rec.ClientID, code)
	if err != nil {
		var oe *githubapp.OAuthError
		if !errors.As(err, &oe) {
			// GitHub could not be asked: the flow stays and is asked again after the interval.
			s.mu.Lock()
			f.next = s.opt.Now().Add(time.Duration(interval) * time.Second)
			s.mu.Unlock()
			end(false)
			return nil, s.wrap(err)
		}
		switch oe.Code {
		case "authorization_pending", "slow_down":
			if oe.Code == "slow_down" {
				interval = oe.Interval
				if interval <= f.interval {
					interval = f.interval + 5
				}
			}
			s.mu.Lock()
			f.interval, f.next = interval, s.opt.Now().Add(time.Duration(interval)*time.Second)
			s.mu.Unlock()
			end(false)
			return &DevicePoll{Interval: interval}, nil
		case "expired_token":
			end(true)
			return nil, s.errf(http.StatusGone, CodeDeviceFlowExpired, "The code expired: start again.")
		case "access_denied":
			end(true)
			return nil, s.errf(http.StatusForbidden, CodeRefused, "The sign-in was not approved on GitHub.")
		}
		end(true)
		s.log.Warn("GitHub refused to finish a device flow", "provider", s.id, "reason", oe.Code)
		return nil, s.errf(http.StatusBadGateway, CodeProviderError, "GitHub refused to finish the sign-in (%s).", sanitize(oe.Code))
	}
	acct, err := s.c.User(ctx, tok.Access)
	if err != nil {
		s.mu.Lock()
		f.next = s.opt.Now().Add(time.Duration(interval) * time.Second)
		s.mu.Unlock()
		end(false)
		return nil, s.wrap(err)
	}
	// The tokens are GitHub's one answer to this device code: the flow is over
	// whether they can be stored or not.
	end(true)
	if c := s.storeLink(ctx, userID, tok, acct); c != "" {
		return nil, s.deviceStoreError(c)
	}
	s.forgetNoApp(acct.Login)
	s.changed(userID)
	return &DevicePoll{Done: true}, nil
}

// deviceStoreError says a refusal of storing the link (the callback's code) as an answer.
func (s *Service) deviceStoreError(c string) error {
	switch c {
	case cbInUse:
		return s.errf(http.StatusConflict, "account_in_use", "This GitHub account is connected to another person here.")
	case cbDifferent:
		return s.errf(http.StatusConflict, "different_account", "You are connected as another GitHub account, and spaces sync through that connection: disconnect it first.")
	case cbLastMethod:
		return s.errf(http.StatusConflict, "last_method", "That would leave you with no way to sign in.")
	}
	return s.errf(http.StatusInternalServerError, CodeInternal, "The connection could not be stored (%s).", strconv.Quote(c))
}

// httpsAddress says whether v is an absolute https address with a host and no
// user: the one kind of address shown to a person as a link.
func httpsAddress(v string) bool {
	u, err := url.Parse(v)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Opaque == ""
}
