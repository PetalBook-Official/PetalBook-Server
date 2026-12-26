package ipplaces

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/KazuhaHub/authcore/geoip"
	"github.com/oschwald/maxminddb-golang"

	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Query reads the state database.
type Query = store.Q

const stateName = "state.json"

// Limits of a fetch. The caps are variables for the tests.
var (
	maxRead     = 256 * mib // as it arrives
	maxUnpacked = 400 * mib
)

const (
	fetchTimeout = 30 * time.Minute
	idleTimeout  = 60 * time.Second
	keepFree     = 1 << 30
)

// Why a fetch failed (lastTry.error; not codes of an API answer). Nothing else of a failure is kept, answered or
// logged: a request's error holds its address, and a redirect's is signed.
const (
	whyUnreachable = "unreachable"
	whyRefused     = "refused"
	whyLimited     = "limited"
	whyNotFound    = "not_found"
	whyMissingKey  = "missing_key"
	whyMissingFile = "missing_file"
	whyTooLarge    = "too_large"
	whyNotDatabase = "not_a_database"
	whyNoSpace     = "no_space"
	whyFailed      = "failed"
)

type failure struct {
	code   string
	status int
}

func (f *failure) Error() string { return f.code }

func fail(code string) error { return &failure{code: code} }

func randomN(n int64) int64 { return rand.Int64N(n) }

// Run fetches the database when it is due, until ctx ends. It is the only
// goroutine that fetches, so there is one fetch at a time.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-t.C:
		}
		s.tick(ctx)
	}
}

// Update asks Run to fetch now, whatever the settings say about doing it by
// itself.
func (s *Service) Update(ctx context.Context) error {
	if s == nil {
		return ErrOff
	}
	p, _, err := s.opt.Settings.PlacesOf(ctx)
	if err != nil {
		return err
	}
	if p.Database.Source == Off {
		return ErrOff
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return ErrBusy
	}
	s.pending, s.running = true, true
	s.poke()
	return nil
}

// fingerprint is what of the settings the database depends on. A secret is in
// it as the count of its changes.
func fingerprint(p settings.Places) string {
	d := p.Database
	of := []any{d.Source}
	switch d.Source {
	case MaxMindCity:
		of = append(of, p.MaxmindAccount, p.Rev["maxmind"])
	case IPInfoLite:
		of = append(of, p.Rev["ipinfo"])
	case URL:
		of = append(of, d.Address, d.Header, p.Rev[secretDatabase])
	}
	b, _ := json.Marshal(of)
	return string(b)
}

// tick looks once whether there is something to do, and does it.
func (s *Service) tick(ctx context.Context) {
	p, _, err := s.opt.Settings.PlacesOf(ctx)
	if err != nil {
		return
	}
	source := p.Database.Source
	s.keepCredit(p)
	print := fingerprint(p)
	s.mu.Lock()
	changed, forced := print != s.seen, s.pending
	s.seen, s.pending = print, false
	if source == Off {
		s.running = false
		s.mu.Unlock()
		s.drop()
		return
	}
	if !forced {
		auto, now := s.opt.Automatic && p.Database.Automatic, s.now()
		if !auto || !changed && now.Before(s.nextLocked(p, now)) {
			s.mu.Unlock()
			return
		}
		s.running = true
	}
	s.mu.Unlock()
	s.fetch(ctx, p, forced)
}

// keepCredit writes a credit line that changed for the file in use, without
// fetching it again.
func (s *Service) keepCredit(p settings.Places) {
	s.mu.Lock()
	credit := s.creditLocked(p)
	if s.watcher == nil || credit == s.st.Credit {
		s.mu.Unlock()
		return
	}
	s.st.Credit = credit
	st := s.st
	s.mu.Unlock()
	if err := s.writeState(st); err != nil {
		s.log.Warn("could not write the state of the address database", "error", err)
	}
}

// nextLocked is when the source of p is next due by itself. A file of another
// address counts as another source, also after a restart. now is one reading of
// the clock for the question and the answer, or what is due never is.
func (s *Service) nextLocked(p settings.Places, now time.Time) time.Time {
	source, from := p.Database.Source, ""
	if source == URL {
		from = origin(p.Database.Address)
	}
	st, spec := s.st, sourceSpec{}
	spec, _ = specOf(source)
	next := now
	switch {
	case st.Error != "" && st.TrySource == source && st.TryOrigin == from:
		wait := day
		if st.Error != whyMissingKey && st.Error != whyMissingFile && st.Tries < 6 {
			wait = min(day, time.Hour<<max(st.Tries-1, 0))
		}
		next = st.LastTry.Add(wait)
	case s.watcher == nil || st.Source != source || st.Origin != from:
	case spec.monthly():
		u := now.UTC()
		if st.Month == u.Format("2006-01") {
			next = time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		} else {
			// The month before stands in: the new one is asked for daily.
			next = st.LastTry.Add(day)
		}
	case source == Own:
		next = st.LastTry.Add(day)
	default:
		next = st.Fetched.Add(spec.every)
	}
	if next.Before(s.first) {
		return s.first
	}
	return next
}

// drop closes and deletes the database: the source is off.
func (s *Service) drop() {
	s.mu.Lock()
	w := s.watcher
	if w == nil && s.st.File == "" {
		s.mu.Unlock()
		return
	}
	s.watcher = nil
	s.st = stateFile{}
	st := s.st
	s.mu.Unlock()
	_ = w.Close()
	if err := s.writeState(st); err != nil {
		s.log.Warn("could not write the state of the address database", "error", err)
	}
	s.sweep("")
}

// fetch gets the database of p's source and records how it went.
func (s *Service) fetch(ctx context.Context, p settings.Places, forced bool) {
	source, from := p.Database.Source, ""
	if source == URL {
		from = origin(p.Database.Address)
	}
	s.mu.Lock()
	old := s.st
	s.mu.Unlock()
	st, installed, err := s.get(ctx, p, forced, old)
	if ctx.Err() != nil {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
		return
	}
	st.LastTry, st.TrySource, st.TryOrigin = s.now().UTC(), source, from
	if err != nil {
		var f *failure
		if !errors.As(err, &f) {
			// An error of the disk: it holds paths of this server and nothing
			// of the source.
			code := whyFailed
			if errors.Is(err, syscall.ENOSPC) {
				code = whyNoSpace
			}
			s.log.Warn("could not fetch the address database", "source", source, "error", err)
			f = &failure{code: code}
		}
		s.log.Warn("the address database was not updated", "source", source, "code", f.code, "status", f.status)
		st = old
		st.LastTry, st.Error = s.now().UTC(), f.code
		if old.TrySource != source || old.TryOrigin != from {
			st.Tries = 0
		}
		st.TrySource, st.TryOrigin, st.Tries = source, from, st.Tries+1
	} else {
		st.Error, st.Tries = "", 0
	}
	if err := s.writeState(st); err != nil {
		s.log.Warn("could not write the state of the address database", "error", err)
		// The database in use stays. The try is kept in memory all the same:
		// it is what is shown, and what the next one waits for.
		why := st.Error
		if why == "" {
			why = whyFailed
			if errors.Is(err, syscall.ENOSPC) {
				why = whyNoSpace
			}
		}
		tries := 1
		if old.TrySource == source && old.TryOrigin == from {
			tries = old.Tries + 1
		}
		at := st.LastTry
		installed = false
		st = old
		st.LastTry, st.TrySource, st.TryOrigin, st.Error, st.Tries = at, source, from, why, tries
	}
	var closing *geoip.Watcher
	s.mu.Lock()
	s.st = st
	if installed {
		closing, s.watcher = s.watcher, geoip.NewWatcher(geoip.WithPath(filepath.Join(s.opt.Dir, st.File)))
	}
	s.running = false
	s.mu.Unlock()
	if installed {
		_ = closing.Close()
		s.sweep(st.File)
		s.log.Info("the address database was updated", "source", st.Source, "built", stamp(st.Built))
	}
}

// get fetches, checks and renames the database. It answers the state that
// names it, and installed false when the one in use stays.
func (s *Service) get(ctx context.Context, p settings.Places, forced bool, old stateFile) (stateFile, bool, error) {
	source, credit := p.Database.Source, p.Database.Credit
	spec, ok := specOf(source)
	if !ok {
		return old, false, fail(whyFailed)
	}
	have := s.Source() == source
	if source == Own {
		path := filepath.Join(s.opt.Dir, ownFile)
		fi, err := os.Stat(path)
		if err != nil || !fi.Mode().IsRegular() {
			return old, false, fail(whyMissingFile)
		}
		if !forced && have && fi.Size() == old.OwnSize && fi.ModTime().Equal(old.OwnTime) {
			return old, false, nil
		}
		if err := s.room(fi.Size()); err != nil {
			return old, false, err
		}
		// A copy: a mapped file somebody overwrites in place ends the process.
		f, err := os.Open(path)
		if err != nil {
			return old, false, err
		}
		defer f.Close()
		st, err := s.install(source, f, nil)
		if err != nil {
			return old, false, err
		}
		st.OwnSize, st.OwnTime, st.Credit = fi.Size(), fi.ModTime(), credit
		return st, true, nil
	}

	// What goes with the request: the account and key of a fixed source, or the
	// secret bound to the address of the site's own.
	ask := download{source: source, address: spec.url}
	switch source {
	case MaxMindCity:
		key, _, err := s.secretFor(ctx, s.opt.Query, p, "maxmind")
		if err != nil {
			return old, false, err
		}
		if key == "" || p.MaxmindAccount == "" {
			return old, false, fail(whyMissingKey)
		}
		ask.user, ask.password, ask.secret = p.MaxmindAccount, key, key
	case IPInfoLite:
		token, _, err := s.secretFor(ctx, s.opt.Query, p, "ipinfo")
		if err != nil {
			return old, false, err
		}
		if token == "" {
			return old, false, fail(whyMissingKey)
		}
		ask.user, ask.secret = token, token
	case URL:
		d, key := p.Database, ""
		if checkOwn("database", d.Address, d.Header, true, false, s.opt.Unsafe) != nil {
			return old, false, fail(whyFailed)
		}
		if takesSecret(d.Address, d.Header) {
			var err error
			if key, _, err = s.secretFor(ctx, s.opt.Query, p, secretDatabase); err != nil {
				return old, false, err
			}
			if key == "" {
				return old, false, fail(whyMissingKey)
			}
		}
		ask.address, ask.secret = fill(d.Address, "", key), key
		if d.Header != "" {
			ask.header, ask.value = d.Header, key
		}
	}
	if err := s.room(spec.expected); err != nil {
		return old, false, err
	}
	if !spec.monthly() {
		st, err := s.request(ctx, ask)
		if err != nil {
			return old, false, err
		}
		if source == URL {
			st.Origin, st.Credit = origin(p.Database.Address), credit
		}
		return st, true, nil
	}
	now := s.now().UTC()
	month := now.Format("2006-01")
	st, err := s.request(ctx, download{source: source, address: strings.ReplaceAll(spec.url, "{month}", month)})
	var f *failure
	if errors.As(err, &f) && f.code == whyNotFound {
		// Not out yet: the month before, when it is newer than what is here.
		month = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1).Format("2006-01")
		if !forced && have && old.Month >= month {
			return old, false, nil
		}
		st, err = s.request(ctx, download{source: source, address: strings.ReplaceAll(spec.url, "{month}", month)})
	}
	if err != nil {
		return old, false, err
	}
	st.Month = month
	return st, true, nil
}

// room refuses a fetch after which less than 1 GiB would be left.
func (s *Service) room(expected int64) error {
	if s.opt.Free == nil {
		return nil
	}
	if free, ok := s.opt.Free(); ok && free < uint64(expected)+keepFree {
		return fail(whyNoSpace)
	}
	return nil
}

var errRedirect = errors.New("redirect refused")

// download is one request for a database file. Its address may hold a secret:
// it is never logged or part of an error.
type download struct {
	source, address string
	user, password  string
	header, value   string
	// secret is what none of its addresses on another host may hold.
	secret string
}

var escape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// holds says whether an address has the secret anywhere in it, as it is or
// escaped, also when the address is itself inside another. A wrong escape
// beside it hides nothing.
func holds(address, secret string) bool {
	if secret == "" {
		return false
	}
	repeats, whole := dailyfetch.Repeats(secret), strings.ToLower(secret)
	for _, t := range []string{address, strings.ReplaceAll(address, "+", " ")} {
		for range 4 {
			if repeats(t) || strings.Contains(strings.ToLower(t), whole) {
				return true
			}
			t = escape.ReplaceAllStringFunc(t, func(e string) string {
				b, _ := hex.DecodeString(e[1:])
				return string(b)
			})
		}
	}
	return false
}

// request downloads what d names and installs what it holds.
func (s *Service) request(ctx context.Context, d download) (stateFile, error) {
	source := d.source
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.address, nil)
	if err != nil {
		return stateFile{}, fail(whyFailed)
	}
	if d.user != "" {
		req.SetBasicAuth(d.user, d.password)
	}
	if d.header != "" {
		req.Header.Set(d.header, d.value)
	}
	transport := s.download
	if source == URL {
		transport = s.ownDownload
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		// MaxMind and IPinfo send the download on to signed storage, and an
		// address of the site's own may; DB-IP does not.
		if source != MaxMindCity && source != IPInfoLite && source != URL {
			return http.ErrUseLastResponse
		}
		// http only for an address of the site's own that was http all along.
		plain := source == URL && s.opt.Unsafe && next.URL.Scheme == "http" && via[len(via)-1].URL.Scheme == "http"
		if len(via) > 3 || next.URL.Scheme != "https" && !plain {
			return errRedirect
		}
		// The address before may hold the secret.
		next.Header.Del("Referer")
		if next.URL.Host != via[0].URL.Host {
			// "To www" with the same query would send the secret on.
			if holds(next.URL.String(), d.secret) {
				return errRedirect
			}
			next.Header.Del("Authorization")
			if d.header != "" {
				next.Header.Del(d.header)
			}
		}
		return nil
	}}
	idle := time.AfterFunc(idleTimeout, cancel)
	defer idle.Stop()
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errRedirect) {
			return stateFile{}, fail(whyFailed)
		}
		return stateFile{}, fail(whyUnreachable)
	}
	defer resp.Body.Close()
	code := ""
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		code = whyRefused
	case resp.StatusCode == http.StatusTooManyRequests:
		code = whyLimited
	case resp.StatusCode == http.StatusNotFound:
		code = whyNotFound
	case resp.StatusCode >= 500:
		code = whyUnreachable
	default:
		code = whyFailed
	}
	if code != "" {
		return stateFile{}, &failure{code: code, status: resp.StatusCode}
	}
	body := &network{r: resp.Body, left: maxRead, got: func() { idle.Reset(idleTimeout) }}
	return s.install(source, body, body)
}

// network is a body being downloaded: it keeps why reading it stopped, apart
// from what is wrong with what was read.
type network struct {
	r    io.Reader
	left int64
	got  func()
	err  error
}

func (n *network) Read(p []byte) (int, error) {
	c, err := n.r.Read(p)
	if c > 0 {
		n.got()
	}
	if n.left -= int64(c); n.left < 0 {
		n.err = fail(whyTooLarge)
		return 0, n.err
	}
	if err != nil && err != io.EOF {
		n.err = fail(whyUnreachable)
	}
	return c, err
}

// disk keeps an error of writing apart from one of reading.
type disk struct {
	w   io.Writer
	err error
}

func (d *disk) Write(p []byte) (int, error) {
	n, err := d.w.Write(p)
	if err != nil {
		d.err = err
	}
	return n, err
}

// install unpacks src into a temporary file, checks that it is a database, and
// renames it into place. body is nil for a file of this server.
func (s *Service) install(source string, src io.Reader, body *network) (stateFile, error) {
	tmp, err := os.CreateTemp(s.opt.Dir, "fetch-*.tmp")
	if err != nil {
		return stateFile{}, err
	}
	defer os.Remove(tmp.Name()) // gone already when it was renamed
	defer tmp.Close()
	out := &disk{w: tmp}
	n, err := unpack(out, src)
	switch {
	case body != nil && body.err != nil:
		return stateFile{}, body.err
	case out.err != nil:
		return stateFile{}, out.err
	case errors.Is(err, errTooLarge):
		return stateFile{}, fail(whyTooLarge)
	case err != nil:
		return stateFile{}, fail(whyNotDatabase)
	}
	if err := tmp.Sync(); err != nil {
		return stateFile{}, err
	}
	r, err := geoip.Open(tmp.Name())
	if err != nil {
		return stateFile{}, fail(whyNotDatabase)
	}
	info := r.Info()
	places := info.Type != "" && holdsPlaces(tmp.Name(), r)
	_ = r.Close()
	if !places {
		return stateFile{}, fail(whyNotDatabase)
	}
	name := source + "-" + strconv.FormatUint(uint64(info.BuildEpoch), 10) + ".mmdb"
	if err := os.Rename(tmp.Name(), filepath.Join(s.opt.Dir, name)); err != nil {
		return stateFile{}, err
	}
	return stateFile{File: name, Source: source, Granularity: info.Granularity, Built: time.Unix(int64(info.BuildEpoch), 0).UTC(), Fetched: s.now().UTC(), Bytes: n}, nil
}

// probes is how many networks of a file are looked at for one with a country.
const probes = 2000

// holdsPlaces says whether the file says where addresses are: a database of
// autonomous systems is a good file and holds no places. The records are read by
// r; the file is opened once more only to name some of its networks.
func holdsPlaces(path string, r *geoip.Reader) bool {
	db, err := maxminddb.Open(path)
	if err != nil {
		return false
	}
	defer db.Close()
	networks := db.Networks(maxminddb.SkipAliasedNetworks)
	for range probes {
		if !networks.Next() {
			break
		}
		var skip struct{}
		n, err := networks.Network(&skip)
		if err != nil {
			return false
		}
		if loc, err := r.Lookup(n.IP.String()); err == nil && loc.CountryCode != "" {
			return true
		}
	}
	return false
}

var errTooLarge = errors.New("too large")

// capped fails, rather than ends, past left bytes.
type capped struct {
	r    io.Reader
	left int64
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		return 0, errTooLarge
	}
	return n, err
}

// unpack streams the database of src to w: src is the file, gzipped, or a tar
// that holds it, told by what is in it. A name inside a tar is never a path.
func unpack(w io.Writer, src io.Reader) (int64, error) {
	br := bufio.NewReader(src)
	var r io.Reader = br
	if magic, err := br.Peek(2); err == nil && bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		z, err := gzip.NewReader(br)
		if err != nil {
			return 0, err
		}
		defer z.Close()
		r = z
	}
	in := bufio.NewReader(&capped{r: r, left: maxUnpacked})
	if head, _ := in.Peek(512); len(head) == 512 && string(head[257:262]) == "ustar" {
		t := tar.NewReader(in)
		for {
			h, err := t.Next()
			if err != nil {
				return 0, err // no database in it
			}
			if h.Typeflag == tar.TypeReg && strings.HasSuffix(h.Name, ".mmdb") {
				return io.Copy(w, t)
			}
		}
	}
	return io.Copy(w, in)
}

// writeState replaces state.json.
func (s *Service) writeState(st stateFile) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.opt.Dir, "state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(s.opt.Dir, stateName))
}
