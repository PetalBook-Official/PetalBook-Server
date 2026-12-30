package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/jwt"

	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/store"
)

// The addresses of the services. Those of the browsers are in the subscriptions.
const (
	apnsURL        = "https://api.push.apple.com"
	apnsSandboxURL = "https://api.sandbox.push.apple.com"
	fcmURL         = "https://fcm.googleapis.com"
	fcmTokenURL    = "https://oauth2.googleapis.com/token"
	fcmScope       = "https://www.googleapis.com/auth/firebase.messaging"
	// apnsTokenAge is when the token for Apple is signed again.
	apnsTokenAge = 40 * time.Minute
)

// webHosts are the push services of the browsers, by name and by the names below.
var webHosts = map[string]bool{"fcm.googleapis.com": true, "updates.push.services.mozilla.com": true, "web.push.apple.com": true}

const webSuffix = ".notify.windows.com"

// CheckEndpoint says whether an address a browser gave is one of a push service the server
// calls: https, no port, one of the known hosts.
func CheckEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.Host == "" || u.Host != u.Hostname() {
		return errors.New("push: not an address of a push service")
	}
	host := u.Host
	if webHosts[host] || strings.HasSuffix(host, webSuffix) && len(host) > len(webSuffix) && !strings.ContainsAny(host, "%[]") {
		return nil
	}
	return errors.New("push: not an address of a push service")
}

// message is what one address is sent.
type message struct {
	// id is the notice's, "" for the one that stands for several and for a test.
	id, group, sentence, collapse, thread string
	// details are sealed for a phone; body is the whole message of a browser.
	details string
	body    []byte
	// read are the ids a phone may take away: then nothing else is said.
	read    []string
	expires time.Time
}

type outcome int

const (
	sent outcome = iota
	gone
	later
	refused
)

// result is what a service answered.
type result struct {
	outcome outcome
	status  int
	// reason is the service's word, never an address or a key.
	reason string
	after  time.Duration
}

type sender struct {
	now     func() time.Time
	subject string

	apns, fcm, web *http.Client

	mu       sync.Mutex
	apnsJWTs map[string]signed
	webJWTs  map[string]signed
	sources  map[string]oauth2.TokenSource
}

type signed struct {
	token string
	at    time.Time
}

func (s *sender) init(transport http.RoundTripper, now func() time.Time, subject string) {
	s.now, s.subject = now, subject
	s.apnsJWTs, s.webJWTs, s.sources = map[string]signed{}, map[string]signed{}, map[string]oauth2.TokenSource{}
	client := func(t http.RoundTripper) *http.Client {
		if transport != nil {
			t = transport
		}
		return &http.Client{Transport: t, Timeout: sendTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	// One connection to Apple and one to Google is kept and used for everything; a quiet
	// one is asked after an hour whether it is still there.
	kept := func() *http.Transport {
		return &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: workers,
			HTTP2: &http.HTTP2Config{SendPingTimeout: time.Hour, PingTimeout: 15 * time.Second}, MaxResponseHeaderBytes: dailyfetch.MaxResponseHeaderBytes}
	}
	s.apns, s.fcm = client(kept()), client(kept())
	// A browser's address comes from the client: nothing private is connected to, whatever
	// the name resolves to.
	d := &net.Dialer{Timeout: sendTimeout, Control: dailyfetch.RefuseAddrs(func(ip netip.Addr) bool { return !dailyfetch.Public(ip) })}
	s.web = client(&http.Transport{DialContext: d.DialContext, Proxy: nil, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: workers,
		IdleConnTimeout: 2 * time.Minute, MaxResponseHeaderBytes: dailyfetch.MaxResponseHeaderBytes})
}

// forget drops what was made with keys that changed, and the connections with it.
func (s *sender) forget() {
	s.mu.Lock()
	clear(s.apnsJWTs)
	clear(s.webJWTs)
	clear(s.sources)
	s.mu.Unlock()
	s.apns.CloseIdleConnections()
	s.fcm.CloseIdleConnections()
}

// jws is a token signed with ES256.
func jws(key *ecdsa.PrivateKey, header, claims map[string]any) (string, error) {
	h, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	text := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	sum := sha256.Sum256([]byte(text))
	r, sv, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	sv.FillBytes(sig[32:])
	return text + "." + enc.EncodeToString(sig), nil
}

// failure is a request that got no answer. The error of the client names the address, so
// only what went wrong under it is kept.
func failure(err error) result {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	reason := "unreachable"
	var n net.Error
	if errors.As(err, &n) && n.Timeout() {
		reason = "timeout"
	}
	return result{outcome: later, reason: reason}
}

// answer reads the status of a service and the little of its body that is wanted.
func (s *sender) answer(res *http.Response) (result, []byte) {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
	res.Body.Close()
	r := result{status: res.StatusCode, outcome: refused}
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		r.outcome = sent
	case res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500:
		r.outcome = later
		if v := res.Header.Get("Retry-After"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				r.after = time.Duration(min(n, 86400)) * time.Second
			} else if t, err := http.ParseTime(v); err == nil {
				r.after = max(t.Sub(s.now()), 0)
			}
		}
	}
	return r, b
}

func (s *sender) sendAPNs(ctx context.Context, c *apnsKey, sandbox bool, address string, m message, log *slog.Logger) result {
	base := apnsURL
	if sandbox {
		base = apnsSandboxURL
	}
	var payload map[string]any
	if m.read != nil {
		payload = map[string]any{"aps": map[string]any{"content-available": 1}, "read": m.read}
	} else {
		aps := map[string]any{"alert": map[string]any{"body": m.sentence}, "category": m.group, "thread-id": m.thread, "sound": "default"}
		payload = map[string]any{"aps": aps, "n": m.id, "g": m.group}
		if m.details != "" {
			aps["mutable-content"] = 1
			payload["e"] = m.details
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return result{outcome: refused, reason: "encoding"}
	}
	for try := 0; ; try++ {
		token, err := s.apnsToken(c)
		if err != nil {
			return result{outcome: refused, reason: "key"}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/3/device/"+url.PathEscape(address), bytes.NewReader(body))
		if err != nil {
			return result{outcome: refused, reason: "address"}
		}
		req.Header.Set("authorization", "bearer "+token)
		req.Header.Set("apns-topic", c.Topic)
		if m.read != nil {
			req.Header.Set("apns-push-type", "background")
			req.Header.Set("apns-priority", "5")
		} else {
			req.Header.Set("apns-push-type", "alert")
			req.Header.Set("apns-priority", "10")
			req.Header.Set("apns-collapse-id", m.collapse)
			req.Header.Set("apns-expiration", strconv.FormatInt(m.expires.Unix(), 10))
		}
		res, err := s.apns.Do(req)
		if err != nil {
			return failure(err)
		}
		r, b := s.answer(res)
		var said struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(b, &said)
		r.reason = word(said.Reason)
		switch {
		case r.status == http.StatusGone:
			r.outcome = gone
		case r.status == http.StatusBadRequest && r.reason == "BadDeviceToken":
			// Also what a key or an app of the other environment gets: say so.
			log.Info("push: Apple calls an address bad; it is forgotten", "sandbox", sandbox)
			r.outcome = gone
		case r.status == http.StatusForbidden && r.reason == "ExpiredProviderToken" && try == 0:
			s.mu.Lock()
			delete(s.apnsJWTs, c.id())
			s.mu.Unlock()
			continue
		}
		return r
	}
}

// word keeps of a service's reason what is a word, so that nothing it echoes is logged.
func word(s string) string {
	if len(s) > 64 || strings.IndexFunc(s, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_') }) >= 0 {
		return ""
	}
	return s
}

func (s *sender) apnsToken(c *apnsKey) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if t, ok := s.apnsJWTs[c.id()]; ok && now.Sub(t.at) < apnsTokenAge && !now.Before(t.at) {
		return t.token, nil
	}
	token, err := jws(c.key, map[string]any{"alg": "ES256", "kid": c.KeyID}, map[string]any{"iss": c.TeamID, "iat": now.Unix()})
	if err != nil {
		return "", err
	}
	s.apnsJWTs[c.id()] = signed{token, now}
	return token, nil
}

func (s *sender) source(c *fcmKey) oauth2.TokenSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	src, ok := s.sources[c.ClientEmail]
	if !ok {
		// The token is asked for at Google's address, never at one the file names.
		conf := &jwt.Config{Email: c.ClientEmail, PrivateKey: c.privateKey, PrivateKeyID: c.keyID, Scopes: []string{fcmScope}, TokenURL: fcmTokenURL}
		src = conf.TokenSource(context.WithValue(context.Background(), oauth2.HTTPClient, s.fcm))
		s.sources[c.ClientEmail] = src
	}
	return src
}

func (s *sender) sendFCM(ctx context.Context, c *fcmKey, address string, m message) result {
	data := map[string]string{}
	android := map[string]any{"priority": "HIGH"}
	if m.read != nil {
		data["read"] = strings.Join(m.read, ",")
		android["priority"] = "NORMAL"
	} else {
		data = map[string]string{"n": m.id, "g": m.group, "s": m.sentence, "c": m.collapse, "t": m.thread}
		if m.details != "" {
			data["e"] = m.details
		}
		android["ttl"] = strconv.FormatInt(max(int64(m.expires.Sub(s.now())/time.Second), 0), 10) + "s"
	}
	body, err := json.Marshal(map[string]any{"message": map[string]any{"fid": address, "data": data, "android": android}})
	if err != nil {
		return result{outcome: refused, reason: "encoding"}
	}
	for try := 0; ; try++ {
		token, err := s.source(c).Token()
		if err != nil {
			var re *oauth2.RetrieveError
			if errors.As(err, &re) && re.Response != nil && re.Response.StatusCode < 500 && re.Response.StatusCode != http.StatusTooManyRequests {
				return result{outcome: refused, status: re.Response.StatusCode, reason: "account"}
			}
			return result{outcome: later, reason: "token"}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fcmURL+"/v1/projects/"+url.PathEscape(c.ProjectID)+"/messages:send", bytes.NewReader(body))
		if err != nil {
			return result{outcome: refused, reason: "project"}
		}
		req.Header.Set("Authorization", "Bearer "+token.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		res, err := s.fcm.Do(req)
		if err != nil {
			return failure(err)
		}
		r, b := s.answer(res)
		var said struct {
			Error struct {
				Status  string `json:"status"`
				Details []struct {
					ErrorCode string `json:"errorCode"`
				} `json:"details"`
			} `json:"error"`
		}
		_ = json.Unmarshal(b, &said)
		r.reason = word(said.Error.Status)
		for _, d := range said.Error.Details {
			if d.ErrorCode != "" {
				r.reason = word(d.ErrorCode)
			}
		}
		switch {
		case r.status == http.StatusNotFound && r.reason == "UNREGISTERED":
			r.outcome = gone
		case r.status == http.StatusUnauthorized && try == 0:
			s.mu.Lock()
			delete(s.sources, c.ClientEmail)
			s.mu.Unlock()
			continue
		}
		return r
	}
}

func (s *sender) sendWeb(ctx context.Context, c *vapidKey, address string, m message) result {
	// Checked when it was registered; asked again, so that no row sends the server elsewhere.
	if CheckEndpoint(address) != nil {
		return result{outcome: gone, reason: "endpoint"}
	}
	u, err := url.Parse(address)
	if err != nil {
		return result{outcome: gone, reason: "endpoint"}
	}
	token, err := s.webToken(c, u.Scheme+"://"+u.Host)
	if err != nil {
		return result{outcome: refused, reason: "key"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(m.body))
	if err != nil {
		return result{outcome: gone, reason: "endpoint"}
	}
	req.Header.Set("Authorization", "vapid t="+token+", k="+c.public)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.FormatInt(max(int64(m.expires.Sub(s.now())/time.Second), 0), 10))
	req.Header.Set("Urgency", "high")
	req.Header.Set("Topic", m.collapse)
	res, err := s.web.Do(req)
	if err != nil {
		return failure(err)
	}
	r, _ := s.answer(res)
	if r.status == http.StatusNotFound || r.status == http.StatusGone {
		r.outcome = gone
	}
	return r
}

func (s *sender) webToken(c *vapidKey, audience string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if t, ok := s.webJWTs[audience]; ok && now.Sub(t.at) < time.Hour && !now.Before(t.at) {
		return t.token, nil
	}
	token, err := jws(c.key, map[string]any{"typ": "JWT", "alg": "ES256"}, map[string]any{"aud": audience, "exp": now.Add(12 * time.Hour).Unix(), "sub": s.subject})
	if err != nil {
		return "", err
	}
	// The audiences are the few hosts of CheckEndpoint; the names below the last are kept short.
	if len(s.webJWTs) >= 100 {
		clear(s.webJWTs)
	}
	s.webJWTs[audience] = signed{token, now}
	return token, nil
}

// service is which queue and which kind of configuration a target's kind is of.
func service(kind string) string {
	if kind == store.PushAPNsSandbox {
		return store.PushAPNs
	}
	return kind
}
