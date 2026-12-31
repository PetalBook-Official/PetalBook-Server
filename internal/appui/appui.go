// Package appui offers newer interfaces to the apps: the signed list of a
// platform and the archives it names, below /app/ui/ (Core's
// docs/design/apps.md §10 and docs/api.md, "Interface updates for the apps").
//
// The files are made elsewhere, by Core's scripts/interface, and lie in a
// folder the operator names. The server has the public keys only. It offers a
// list once its signature holds, it is not older than the last good one seen and
// every archive in it is there whole; what does not fit is said in the log and
// nowhere else. Which interface an app takes is the app's choice, from the
// signed list, so a server that was broken into cannot decide it.
package appui

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

const (
	// Prefix is where the lists and the archives are.
	Prefix = "/app/ui/"
	// lookEvery is how often the folder is looked at for a new list.
	lookEvery = 15 * time.Second
	// perMinute is how many requests one address has: an app makes one or two
	// every six hours, and a school may be behind one address.
	perMinute = 600
	maxAddrs  = 100_000
)

var platforms = []string{"ios", "android", "desktop"}

// Keys are the public keys a list may be signed with. The private halves are
// never on the server.
type Keys struct {
	First, Reserve ed25519.PublicKey // no Reserve: nil
}

// ParseKeys reads the public keys as Core's tool prints them, 64 hex digits
// each; reserve may be "".
func ParseKeys(first, reserve string) (Keys, error) {
	read := func(s string) (ed25519.PublicKey, error) {
		b, err := hex.DecodeString(s)
		if err != nil || len(b) != ed25519.PublicKeySize {
			return nil, errors.New("a public key is 64 hex digits") // never what was given: it could be a private one
		}
		return b, nil
	}
	var k Keys
	var err error
	if k.First, err = read(first); err != nil {
		return k, err
	}
	if reserve == "" {
		return k, nil
	}
	if k.Reserve, err = read(reserve); err == nil && k.First.Equal(k.Reserve) {
		err = errors.New("the key in use and the reserve are the same key")
	}
	return k, err
}

// Options are what New needs. Without a Dir nothing is offered.
type Options struct {
	Dir        string
	Keys       Keys
	Store      *store.Store
	ClientAddr func(*http.Request) string
	Log        *slog.Logger
}

// Offers is what the server has for the apps, and the handler of Prefix.
type Offers struct {
	opt    Options
	asked  *ratelimit.Bucket
	now    atomic.Pointer[map[string]*offered] // by platform; never changed, only replaced
	said   map[string]string                   // by platform, the last line of the log; Check only
	hashed map[string]hashed                   // by name in Dir; Check only
}

// offered is a list that is on offer: its bytes as they were checked, and the
// archives as they were then.
type offered struct {
	file     []byte
	list     list
	etag     string
	archives map[string]archive // by address
}

type archive struct {
	name   string // below Dir
	sha256 string
	info   fs.FileInfo
}

// hashed is the SHA-256 of a file as it was, so that it is read once only.
type hashed struct {
	info   fs.FileInfo
	sha256 string
}

func New(opt Options) *Offers {
	o := &Offers{opt: opt, asked: ratelimit.NewBucket(maxAddrs, perMinute, perMinute, time.Now), said: map[string]string{}, hashed: map[string]hashed{}}
	o.now.Store(&map[string]*offered{})
	return o
}

// Handles says whether a path is below Prefix, or Prefix itself.
func Handles(path string) bool { return strings.HasPrefix(path+"/", Prefix) }

// Run looks for new lists until ctx ends. The first look is Check's, before
// the server listens.
func (o *Offers) Run(ctx context.Context) {
	if o.opt.Dir == "" {
		return
	}
	t := time.NewTicker(lookEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.Check(ctx)
		}
	}
}

// Check looks at the folder and changes what is on offer. It is not for two
// goroutines at once. Files that did not change are not read again, except the
// lists, which are small.
func (o *Offers) Check(ctx context.Context) {
	if o.opt.Dir == "" {
		return
	}
	before, after := *o.now.Load(), map[string]*offered{}
	root, err := os.OpenRoot(o.opt.Dir)
	if err == nil {
		defer root.Close()
	}
	used := map[string]hashed{}
	for _, platform := range platforms {
		var have *offered
		var l list
		problem := err
		if err == nil {
			have, l, problem = o.look(ctx, root, platform, before[platform], used)
		}
		if ctx.Err() != nil {
			return // stopping: nothing was found out
		}
		if have != nil {
			after[platform] = have
		}
		o.say(platform, have != nil, l, problem)
	}
	o.hashed = used
	o.now.Store(&after)
}

// say logs what became of a platform, once for each change.
func (o *Offers) say(platform string, on bool, l list, problem error) {
	level, line, args := slog.LevelInfo, "no interface updates for the apps of this platform", []any{"platform", platform}
	switch {
	case problem == nil && on:
		line = "interface updates are offered to the apps"
		args = append(args, "serial", l.Serial, "interfaces", len(l.Interfaces))
	case problem != nil && on:
		level, line = slog.LevelError, "a list of interface updates is not offered; the one before it still is"
		args = append(args, "reason", problem.Error())
	case problem != nil:
		level, line = slog.LevelError, "interface updates are not offered"
		args = append(args, "reason", problem.Error())
	}
	if said := fmt.Sprintln(line, args); o.said[platform] != said {
		o.said[platform] = said
		o.opt.Log.Log(context.Background(), level, line, args...)
	}
}

// look reads a platform's list and says what is to be offered now. A file that
// is no list, or an older one, leaves what was offered (before) as it is, as
// long as its archives are there: it may be an upload that is under way. A
// newer list whose archives do not fit ends the offer and is remembered all the
// same: the one before is then an older list, and may offer just what the new
// one takes back.
func (o *Offers) look(ctx context.Context, root *os.Root, platform string, before *offered, used map[string]hashed) (*offered, list, error) {
	file, err := readList(root, platform+".list")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, list{}, nil // taken away on purpose
	}
	if err == nil && before != nil && bytes.Equal(file, before.file) {
		if o.keep(root, before, used) {
			return before, before.list, nil
		}
		before = nil // an archive was written again or is gone: checked anew
	}
	var l list
	var signer ed25519.PublicKey
	if err == nil {
		l, signer, err = parse(file, platform, o.opt.Keys)
	}
	var had mark
	var sum string
	if err == nil {
		hash := sha256.Sum256(file)
		sum = hex.EncodeToString(hash[:])
		if had, err = o.mark(ctx, platform); err != nil {
			err = fmt.Errorf("reading the last serial: %w", err) // without it an older list could not be told
		} else {
			err = had.allows(l, signer, sum, o.opt.Keys)
		}
	}
	if err != nil {
		if before != nil && !o.keep(root, before, used) {
			before = nil
		}
		return before, l, err
	}
	// Remembered before its archives are looked at, or not offered: from here on
	// no older list is.
	if now := (mark{Key: hex.EncodeToString(signer), Serial: l.Serial, SHA256: sum}); now != had {
		if err := o.remember(ctx, platform, now); err != nil {
			return nil, l, fmt.Errorf("writing down the serial: %w", err)
		}
	}
	next := &offered{file: file, list: l, etag: `"` + sum[:32] + `"`, archives: map[string]archive{}}
	for _, i := range l.Interfaces {
		a, err := o.archive(ctx, root, platform, i, used)
		if err != nil {
			return nil, l, fmt.Errorf("the archive of %s: %w", i.Version, err)
		}
		next.archives[i.URL] = a
	}
	return next, l, nil
}

// keep says whether the archives of an offer are still as they were checked,
// and keeps their hashes.
func (o *Offers) keep(root *os.Root, before *offered, used map[string]hashed) bool {
	for _, a := range before.archives {
		info, err := root.Stat(a.name)
		if err != nil || !same(info, a.info) {
			return false
		}
		used[a.name] = hashed{a.info, a.sha256}
	}
	return true
}

// archive checks the size and the hash of an interface's archive.
func (o *Offers) archive(ctx context.Context, root *os.Root, platform string, i offer, used map[string]hashed) (archive, error) {
	name := platform + "/" + i.Version + ".zip"
	info, err := root.Stat(name)
	if err != nil {
		return archive{}, err
	}
	if !info.Mode().IsRegular() {
		return archive{}, errors.New("not a file")
	}
	if info.Size() != i.Size {
		return archive{}, fmt.Errorf("it has %d bytes, the list says %d", info.Size(), i.Size)
	}
	h, ok := used[name]
	if !ok {
		h, ok = o.hashed[name]
	}
	if !ok || !same(h.info, info) {
		if h, err = hashFile(ctx, root, name); err != nil {
			return archive{}, err
		}
	}
	used[name] = h
	if h.sha256 != i.SHA256 {
		return archive{}, errors.New("its hash is not the list's")
	}
	return archive{name, h.sha256, h.info}, nil
}

func hashFile(ctx context.Context, root *os.Root, name string) (hashed, error) {
	f, err := root.Open(name)
	if err != nil {
		return hashed{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return hashed{}, err
	}
	sum, buf := sha256.New(), make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return hashed{}, err
		}
		n, err := f.Read(buf)
		sum.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return hashed{}, err
		}
	}
	after, err := f.Stat()
	if err != nil {
		return hashed{}, err
	}
	if !same(info, after) {
		return hashed{}, errors.New("it is being written")
	}
	return hashed{info, hex.EncodeToString(sum.Sum(nil))}, nil
}

// same says whether a file is the one it was, unchanged.
func same(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// mark is what is remembered of the last list of a platform that was signed,
// readable and not older, whether or not its archives were there, so that an
// older one is known after a restart too.
type mark struct {
	Key    string `json:"key"`
	Serial int64  `json:"serial"`
	SHA256 string `json:"sha256"`
}

// allows says whether a list may follow the marked one, by the apps' own rules:
// each key's serial is counted apart, and once the reserve key has signed, the
// first is refused for good.
func (m mark) allows(l list, signer ed25519.PublicKey, sum string, keys Keys) error {
	switch m.Key {
	case hex.EncodeToString(signer):
		if l.Serial < m.Serial {
			return fmt.Errorf("serial %d is older than %d, which was here before", l.Serial, m.Serial)
		}
		if l.Serial == m.Serial && sum != m.SHA256 {
			return fmt.Errorf("serial %d was here before with another list", l.Serial)
		}
	case hex.EncodeToString(keys.Reserve): // the signer is the first
		if keys.Reserve != nil {
			return errors.New("it is signed with the first key, but a list of the reserve key was here before")
		}
	}
	return nil
}

func recordKey(platform string) string { return "interface_list." + platform }

func (o *Offers) mark(ctx context.Context, platform string) (m mark, err error) {
	text, ok, err := store.GetSiteRecord(ctx, o.opt.Store.Q(), recordKey(platform))
	if err != nil || !ok {
		return m, err
	}
	return m, json.Unmarshal([]byte(text), &m)
}

func (o *Offers) remember(ctx context.Context, platform string, m mark) error {
	text, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return store.SetSiteRecord(ctx, o.opt.Store.Q(), recordKey(platform), string(text), time.Now())
}

// ServeHTTP answers a list, or an archive that a list on offer names; nothing
// else in the folder can be asked for. It reads no session and sets no cookie.
func (o *Offers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		localapi.WriteError(w, http.StatusMethodNotAllowed, "invalid", "Method "+r.Method+" is not allowed here; use GET, HEAD.")
		return
	}
	if o.opt.Dir == "" {
		localapi.WriteError(w, http.StatusNotFound, "not_found", "This server offers no interface updates.")
		return
	}
	if wait, ok := o.asked.Take(o.opt.ClientAddr(r)); !ok {
		h.Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		localapi.WriteError(w, http.StatusTooManyRequests, "rate_limited", "Too many requests. Try again later.")
		return
	}
	now := *o.now.Load()
	name := strings.TrimPrefix(r.URL.Path, Prefix)
	if platform, ok := strings.CutSuffix(name, ".list"); ok {
		if of := now[platform]; of != nil {
			// A minute: a withdrawal has to arrive soon. No proxy may change a byte.
			h.Set("Cache-Control", "public, max-age=60, no-transform")
			h.Set("Content-Type", "application/octet-stream")
			h.Set("ETag", of.etag)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(of.file))
			return
		}
		localapi.WriteError(w, http.StatusNotFound, "not_found", "This server offers no interface updates for this platform.")
		return
	}
	platform, _, _ := strings.Cut(name, "/")
	if of := now[platform]; of != nil {
		if a, ok := of.archives[r.URL.Path]; ok && o.send(w, r, a) {
			return
		}
	}
	localapi.WriteError(w, http.StatusNotFound, "not_found", "This interface is not on offer.")
}

// send answers with an archive, unless the file is no longer the one that was
// checked.
func (o *Offers) send(w http.ResponseWriter, r *http.Request, a archive) bool {
	root, err := os.OpenRoot(o.opt.Dir)
	if err != nil {
		return false
	}
	defer root.Close()
	f, err := root.Open(a.name)
	if err != nil {
		return false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !same(info, a.info) {
		return false
	}
	h := w.Header()
	h.Set("Cache-Control", "public, max-age=31536000, immutable, no-transform")
	h.Set("Content-Type", "application/zip")
	h.Set("ETag", `"`+a.sha256[:32]+`"`)
	http.ServeContent(pubsite.Paced(w), r, "", time.Time{}, f)
	return true
}
