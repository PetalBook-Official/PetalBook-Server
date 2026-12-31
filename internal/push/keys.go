package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/store"
)

// The keys of the services are sealed secrets of the site (internal/secrets), each a JSON
// object. No key is ever answered, logged or audited.

// ErrInvalid: what an administrator gave is not a key of the service.
type ErrInvalid struct{ Msg string }

func (e *ErrInvalid) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &ErrInvalid{fmt.Sprintf(format, a...)} }

type apnsKey struct {
	Key    string    `json:"key"`
	KeyID  string    `json:"keyId"`
	TeamID string    `json:"teamId"`
	Topic  string    `json:"topic"`
	SetAt  time.Time `json:"setAt"`

	key *ecdsa.PrivateKey
}

func (c *apnsKey) id() string {
	sum := sha256.Sum256([]byte(c.Key + "\x00" + c.KeyID + "\x00" + c.TeamID))
	return hex.EncodeToString(sum[:8])
}

type fcmKey struct {
	Account string    `json:"account"`
	SetAt   time.Time `json:"setAt"`

	ProjectID   string `json:"-"`
	ClientEmail string `json:"-"`
	keyID       string
	privateKey  []byte
}

// id names the account and its key, for what is made with them.
func (c *fcmKey) id() string { return c.ClientEmail + "\x00" + c.keyID }

type vapidKey struct {
	key    *ecdsa.PrivateKey
	public string
}

// conf is the keys of the services as they are now; nil where one is not set up.
type conf struct {
	apns, sandbox *apnsKey
	fcm           *fcmKey
	web           *vapidKey
}

func (c *conf) has(kind string) bool {
	switch kind {
	case store.PushAPNs:
		return c.apns != nil
	case store.PushAPNsSandbox:
		return c.sandbox != nil
	case store.PushFCM:
		return c.fcm != nil
	case store.PushWeb:
		return c.web != nil
	}
	return false
}

var appleID = regexp.MustCompile(`^[A-Z0-9]{10}$`)
var appleTopic = regexp.MustCompile(`^[A-Za-z0-9.-]{1,155}$`)
var googleProject = regexp.MustCompile(`^[a-z0-9.:-]{1,100}$`)

func parseP8(text string) (*ecdsa.PrivateKey, error) {
	b, _ := pem.Decode([]byte(text))
	if b == nil || !strings.Contains(b.Type, "PRIVATE KEY") {
		return nil, invalid("That is not a .p8 key.")
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	ec, ok := k.(*ecdsa.PrivateKey)
	if err != nil || !ok || ec.Curve != elliptic.P256() {
		return nil, invalid("That is not a .p8 key.")
	}
	return ec, nil
}

func (c *apnsKey) check() (err error) {
	if !appleID.MatchString(c.KeyID) || !appleID.MatchString(c.TeamID) {
		return invalid("A key ID and a team ID are 10 capital letters and digits.")
	}
	if !appleTopic.MatchString(c.Topic) {
		return invalid("The topic is the app's identifier.")
	}
	c.key, err = parseP8(c.Key)
	return err
}

func (c *fcmKey) check() error {
	var a struct {
		Type       string `json:"type"`
		ProjectID  string `json:"project_id"`
		Email      string `json:"client_email"`
		PrivateKey string `json:"private_key"`
		KeyID      string `json:"private_key_id"`
	}
	bad := invalid("That is not the key file of a service account.")
	if json.Unmarshal([]byte(c.Account), &a) != nil || a.Type != "service_account" || !googleProject.MatchString(a.ProjectID) ||
		a.Email == "" || len(a.Email) > 254 {
		return bad
	}
	b, _ := pem.Decode([]byte(a.PrivateKey))
	if b == nil {
		return bad
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if _, ok := k.(*rsa.PrivateKey); err != nil || !ok {
		return bad
	}
	c.ProjectID, c.ClientEmail, c.keyID, c.privateKey = a.ProjectID, a.Email, a.KeyID, []byte(a.PrivateKey)
	return nil
}

// errUnusable: a stored key cannot be opened with the server's key, or is none. Its service
// is one that is not set up.
var errUnusable = errors.New("the stored key cannot be used")

// open is the text of one secret; false when it is not set.
func (s *Service) open(ctx context.Context, q store.Q, name string) (string, bool, error) {
	text, ok, err := s.secrets.Open(ctx, q, "", name)
	if errors.Is(err, secret.ErrCannotDecrypt) {
		err = fmt.Errorf("%w: %w", errUnusable, err)
	}
	return text, ok, err
}

// load opens one secret into v; false when it is not set.
func (s *Service) load(ctx context.Context, q store.Q, name string, v any) (bool, error) {
	text, ok, err := s.open(ctx, q, name)
	if err != nil || !ok {
		return false, err
	}
	// What is wrong with it is not said: it may hold a key.
	if json.Unmarshal([]byte(text), v) != nil {
		return false, errUnusable
	}
	return true, nil
}

// config is the keys as they are now, read once and again after a change (Reload).
func (s *Service) config(ctx context.Context) (*conf, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conf != nil {
		return s.conf, nil
	}
	q := s.cfg.Store.Q()
	c := &conf{}
	// use loads and checks one key; false when its service is not set up.
	use := func(name string, k interface{ check() error }) (bool, error) {
		ok, err := s.load(ctx, q, name, k)
		if ok && k.check() != nil {
			ok, err = false, errUnusable
		}
		if errors.Is(err, errUnusable) {
			s.log.Warn("push: a key cannot be used; its service is off until it is set again", "secret", name, "error", err)
			return false, nil
		}
		return ok, err
	}
	for name, into := range map[string]**apnsKey{secrets.PushAPNsKey: &c.apns, secrets.PushAPNsSandboxKey: &c.sandbox} {
		k := &apnsKey{}
		if ok, err := use(name, k); err != nil {
			return nil, err
		} else if ok {
			*into = k
		}
	}
	k := &fcmKey{}
	ok, err := use(secrets.PushFCMAccount, k)
	if err != nil {
		return nil, err
	}
	if ok {
		c.fcm = k
	}
	if c.web, err = s.vapid(ctx, q); err != nil {
		return nil, err
	}
	s.conf = c
	return c, nil
}

// vapid is the server's own key pair for the browsers' services, made when there is none
// that can be used: the browsers then subscribe anew.
func (s *Service) vapid(ctx context.Context, q store.Q) (*vapidKey, error) {
	text, ok, err := s.open(ctx, q, secrets.PushVAPIDKey)
	if err != nil && !errors.Is(err, errUnusable) {
		return nil, err
	}
	if err != nil {
		s.log.Warn("push: the pair for the browsers cannot be used; a new one is made", "error", err)
	}
	var key *ecdsa.PrivateKey
	if ok {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		if err == nil {
			key, err = ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
		}
		if err != nil {
			key = nil
		}
	}
	if key == nil {
		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			return nil, err
		}
		raw, err := key.Bytes()
		if err != nil {
			return nil, err
		}
		if err := s.secrets.Set(ctx, q, "", secrets.PushVAPIDKey, base64.RawURLEncoding.EncodeToString(raw), ""); err != nil {
			return nil, err
		}
	}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		return nil, err
	}
	return &vapidKey{key: key, public: base64.RawURLEncoding.EncodeToString(pub)}, nil
}

// Reload forgets the keys held, after a change.
func (s *Service) Reload() {
	s.mu.Lock()
	s.conf = nil
	s.mu.Unlock()
	s.sender.forget()
}

// Kinds are the services that can be sent through now.
func (s *Service) Kinds(ctx context.Context) ([]string, error) {
	c, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, k := range []string{store.PushAPNs, store.PushAPNsSandbox, store.PushFCM, store.PushWeb} {
		if c.has(k) {
			out = append(out, k)
		}
	}
	return out, nil
}

// PublicKey is the key a browser subscribes with.
func (s *Service) PublicKey(ctx context.Context) (string, error) {
	c, err := s.config(ctx)
	if err != nil {
		return "", err
	}
	return c.web.public, nil
}

// APNsView, FCMView, WebView and View are what an administrator sees of the keys.
type APNsView struct {
	KeyID  string    `json:"keyId"`
	TeamID string    `json:"teamId"`
	Topic  string    `json:"topic"`
	SetAt  time.Time `json:"setAt"`
}

type FCMView struct {
	ProjectID   string    `json:"projectId"`
	ClientEmail string    `json:"clientEmail"`
	SetAt       time.Time `json:"setAt"`
}

type WebView struct {
	Key string `json:"key"`
}

type View struct {
	APNs        *APNsView        `json:"apns"`
	APNsSandbox *APNsView        `json:"apns_sandbox"`
	FCM         *FCMView         `json:"fcm"`
	Web         WebView          `json:"webpush"`
	Devices     map[string]int64 `json:"devices"`
	Missed      int64            `json:"missed"`
}

// Settings is what is set up, without any key, and how many devices there are of each kind.
func (s *Service) Settings(ctx context.Context) (View, error) {
	c, err := s.config(ctx)
	if err != nil {
		return View{}, err
	}
	out := View{Web: WebView{c.web.public}, Missed: s.Missed(), Devices: map[string]int64{store.PushAPNs: 0, store.PushAPNsSandbox: 0, store.PushFCM: 0, store.PushWeb: 0}}
	apple := func(k *apnsKey) *APNsView {
		if k == nil {
			return nil
		}
		return &APNsView{k.KeyID, k.TeamID, k.Topic, k.SetAt}
	}
	out.APNs, out.APNsSandbox = apple(c.apns), apple(c.sandbox)
	if c.fcm != nil {
		out.FCM = &FCMView{c.fcm.ProjectID, c.fcm.ClientEmail, c.fcm.SetAt}
	}
	n, err := store.PushTargetCounts(ctx, s.cfg.Store.Q())
	for k, v := range n {
		out.Devices[k] = v
	}
	return out, err
}

// APNsInput is a key for Apple as an administrator gives it; without Key the stored one stays.
type APNsInput struct {
	Key    string `json:"key"`
	KeyID  string `json:"keyId"`
	TeamID string `json:"teamId"`
	Topic  string `json:"topic"`
}

// FCMInput is the key file of a Google service account.
type FCMInput struct {
	Account string `json:"account"`
}

// Changes names the services to set or to remove. A service is named when its Set field is
// true; a nil value removes it.
type Changes struct {
	SetAPNs, SetSandbox, SetFCM bool
	APNs, Sandbox               *APNsInput
	FCM                         *FCMInput
}

// Change writes the named services, all of them or none, and says which changed.
func (s *Service) Change(ctx context.Context, ch Changes, by string) (changed []string, err error) {
	now := s.clock.Now().UTC().Truncate(time.Second)
	err = store.Atomically(ctx, s.cfg.Store.Q(), func(q store.Q) error {
		changed = nil
		write := func(name string, v any) error {
			if v == nil {
				changed = append(changed, name)
				return s.secrets.Clear(ctx, q, "", name)
			}
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			if len(b) > secrets.MaxBytes {
				return invalid("The key is too long.")
			}
			changed = append(changed, name)
			return s.secrets.Set(ctx, q, "", name, string(b), by)
		}
		apple := func(name string, set bool, in *APNsInput) error {
			switch {
			case !set:
				return nil
			case in == nil:
				return write(name, nil)
			}
			k := &apnsKey{Key: in.Key, KeyID: in.KeyID, TeamID: in.TeamID, Topic: in.Topic, SetAt: now}
			if k.Key == "" {
				var old apnsKey
				ok, err := s.load(ctx, q, name, &old)
				if err != nil && !errors.Is(err, errUnusable) {
					return err
				}
				if !ok {
					return invalid("Give the .p8 key.")
				}
				k.Key = old.Key
			}
			if err := k.check(); err != nil {
				return err
			}
			return write(name, k)
		}
		if err := apple(secrets.PushAPNsKey, ch.SetAPNs, ch.APNs); err != nil {
			return err
		}
		if err := apple(secrets.PushAPNsSandboxKey, ch.SetSandbox, ch.Sandbox); err != nil {
			return err
		}
		switch {
		case !ch.SetFCM:
			return nil
		case ch.FCM == nil:
			return write(secrets.PushFCMAccount, nil)
		}
		k := &fcmKey{Account: ch.FCM.Account, SetAt: now}
		if err := k.check(); err != nil {
			return err
		}
		return write(secrets.PushFCMAccount, k)
	})
	s.Reload()
	if err != nil {
		return nil, err
	}
	return changed, nil
}

// keysPurpose names what is sealed for one address.
func keysPurpose(id string) string { return "push.target:" + id }

// SealKeys seals a device's public key and secret for the row of its address.
func (s *Service) SealKeys(kind, address string, public, auth []byte) (string, error) {
	return s.cfg.Box.Seal("site", keysPurpose(store.PushTargetID(kind, address)), append(append([]byte{}, public...), auth...))
}

func (s *Service) openKeys(t store.PushTarget) (public, auth []byte, err error) {
	b, err := s.cfg.Box.Open("site", keysPurpose(t.ID), t.Keys)
	if err != nil || len(b) != 65+16 {
		return nil, nil, errors.New("push: the keys of an address cannot be opened")
	}
	return b[:65], b[65:], nil
}

// Register stores the address of a device or a browser; nothing is written when nothing
// changed.
func (s *Service) Register(ctx context.Context, t store.PushTarget, public, auth []byte) error {
	q := s.cfg.Store.Q()
	old, err := store.GetPushTarget(ctx, q, store.PushTargetID(t.Kind, t.Address))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if old != nil && old.UserID == t.UserID && old.DeviceID == t.DeviceID && old.SessionID == t.SessionID && old.AsOf.Equal(t.AsOf) && old.Until.Equal(t.Until) {
		if p, a, err := s.openKeys(*old); err == nil && string(p) == string(public) && string(a) == string(auth) {
			return nil
		}
	}
	if t.Keys, err = s.SealKeys(t.Kind, t.Address, public, auth); err != nil {
		return err
	}
	t.Created = s.clock.Now()
	if old != nil && old.UserID == t.UserID {
		// The same address keeps its place among a person's ten.
		t.Created = old.Created
	}
	return store.SetPushTarget(ctx, q, t)
}

// TestResult is what a service answered to a test.
type TestResult struct {
	Kind   string `json:"kind"`
	Device string `json:"device"`
	OK     bool   `json:"ok"`
	Status int    `json:"status"`
	Reason string `json:"reason"`
}

// Test sends the sentence of the results to every device of the person, whatever they
// chose, and waits for the answers.
func (s *Service) Test(ctx context.Context, userID string) ([]TestResult, error) {
	q := s.cfg.Store.Q()
	targets, err := store.PushTargetsOf(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	p, err := s.personOf(ctx, userID, targets)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	type test struct {
		to reader
		m  *message
	}
	var messages []test
	for _, t := range p.readers {
		m, err := s.more(ctx, p, t, s.clock.Now().Add(MaxAge))
		if err != nil {
			return nil, err
		}
		if m != nil {
			messages = append(messages, test{t, m})
		}
	}
	out := make([]TestResult, len(messages))
	done := make(chan struct{})
	for i, j := range messages {
		t := j.to
		device := ""
		if t.DeviceID != "" {
			if d, err := store.GetAppDevice(ctx, q, t.DeviceID); err == nil {
				device = d.Name
			}
		} else {
			device = strings.TrimSpace(t.device.Browser + " " + t.device.OS)
		}
		go func() {
			defer func() { done <- struct{}{} }()
			r := s.send(ctx, t.PushTarget, *j.m)
			if r.outcome == gone {
				if err := store.DeletePushTarget(context.WithoutCancel(ctx), q, t.ID); err != nil {
					s.log.Warn("push: could not forget a dead address", "error", err)
				}
			}
			out[i] = TestResult{Kind: t.Kind, Device: device, OK: r.outcome == sent, Status: r.status, Reason: r.reason}
			if r.outcome == sent {
				out[i].Reason = ""
			}
		}()
	}
	for range messages {
		<-done
	}
	return out, nil
}
