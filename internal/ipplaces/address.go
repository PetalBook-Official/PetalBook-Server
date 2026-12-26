package ipplaces

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
)

// The addresses of the site's own, what may be chosen, and the secrets that go
// with it.

const (
	maxAddress = 2000
	maxSecret  = 2000
	markIP     = "{ip}"
	markKey    = "{key}"
)

// Invalid is why a document or a secret is not taken.
type Invalid struct {
	Field  string
	Reason string // "host_not_public" or ""
	Msg    string
}

func (e *Invalid) Error() string { return e.Msg }

// ReasonPublicHost is the reason of an address the server would never connect
// to.
const ReasonPublicHost = "host_not_public"

// checkAddress checks an address of the site's own as it is written. wantIP is
// the online one, which names where the address asked about goes. unsafe is a
// server started with --remote-unsafe. The message never repeats the address:
// it may hold a key somebody typed into it.
func checkAddress(field, raw string, wantIP, unsafe bool) *Invalid {
	bad := func(msg string) *Invalid { return &Invalid{Field: field, Msg: msg} }
	if len(raw) > maxAddress || !utf8.ValidString(raw) || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return bad("That is not an address of at most 2,000 characters.")
	}
	ips := strings.Count(raw, markIP)
	switch {
	case wantIP && ips != 1:
		return bad("The address has {ip} exactly once.")
	case !wantIP && ips != 0:
		return bad("This address has no {ip}.")
	case strings.Count(raw, markKey) > 1:
		return bad("The address has {key} at most once.")
	case strings.Contains(raw, "#"):
		return bad("The address has no fragment.")
	}
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || !strings.EqualFold(scheme, "https") && !(unsafe && strings.EqualFold(scheme, "http")) {
		return bad("The address starts with https://.")
	}
	authority := rest
	if i := strings.IndexAny(rest, "/?"); i >= 0 {
		authority = rest[:i]
	}
	if strings.ContainsAny(authority, "{}@") {
		return bad("The host of the address has no user and no placeholder.")
	}
	u, err := url.Parse(strings.NewReplacer(markIP, "0", markKey, "0").Replace(raw))
	if err != nil || u.Hostname() == "" {
		return bad("That is not an address with a host.")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err != nil || n == 0 {
			return bad("The port of the address is not valid.")
		}
	}
	if unsafe {
		return nil
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	ip, err := netip.ParseAddr(host)
	if err == nil && !dailyfetch.Public(ip) || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return &Invalid{Field: field, Reason: ReasonPublicHost, Msg: "The address is not a public one: the server never connects to it."}
	}
	return nil
}

// fill puts the address asked about and the key into their places, found in the
// text as written. An address with a key in it exists only where it is sent.
func fill(raw, ip, key string) string {
	path, query, has := strings.Cut(raw, "?")
	path = strings.ReplaceAll(strings.ReplaceAll(path, markIP, url.PathEscape(ip)), markKey, url.PathEscape(key))
	if !has {
		return path
	}
	query = strings.ReplaceAll(strings.ReplaceAll(query, markIP, url.QueryEscape(ip)), markKey, url.QueryEscape(key))
	return path + "?" + query
}

// takesSecret says whether an address or header of the site's own names a place
// for a secret.
func takesSecret(address, header string) bool {
	return header != "" || strings.Contains(address, markKey)
}

// The names the API gives the secrets, and those they are stored under. The
// last two belong to an address of the site's own.
const (
	secretCustom   = "custom"
	secretDatabase = "database"
)

var secretNames = map[string]string{
	"ipinfo":        secrets.IPInfoToken,
	"maxmind":       secrets.MaxMindLicenseKey,
	"ip2location":   secrets.IP2LocationKey,
	"ipregistry":    secrets.IPRegistryKey,
	"ipgeolocation": secrets.IPGeolocationKey,
	"ipdata":        secrets.IPDataKey,
	secretCustom:    secrets.IPPlacesOnlineSecret,
	secretDatabase:  secrets.IPPlacesDatabaseSecret,
}

// destination is the address and header a secret of the site's own was given
// for: the whole address, since another path of the same host may belong to
// somebody else, or say back what it was sent.
func destination(address, header string) string {
	sum := sha256.Sum256([]byte(address))
	return strings.ToLower(header) + "/" + hex.EncodeToString(sum[:])
}

// boundValue is what is sealed for a secret of the site's own.
type boundValue struct {
	For   string `json:"for"`
	Value string `json:"value"`
}

// bound is the address and header the secret of name belongs to in p, and
// whether it belongs to any.
func bound(p settings.Places, name string) (address, header string, ok bool) {
	switch name {
	case secretCustom:
		return p.Online.Address, p.Online.Header, true
	case secretDatabase:
		return p.Database.Address, p.Database.Header, true
	}
	return "", "", false
}

// secretFor reads the secret of name for the document p. stored says there is
// one; value is "" when there is none, or when it was given for another address
// or header than p names, so that it is never sent there.
func (s *Service) secretFor(ctx context.Context, q Query, p settings.Places, name string) (value string, stored bool, err error) {
	return OpenSecret(ctx, s.opt.Secrets, q, p, name)
}

// OpenSecret is secretFor for a vault: the routes read within their own
// transaction.
func OpenSecret(ctx context.Context, vault *secrets.Service, q Query, p settings.Places, name string) (value string, stored bool, err error) {
	v, ok, err := vault.Open(ctx, q, "", secretNames[name])
	if err != nil || !ok {
		return "", false, err
	}
	address, header, isBound := bound(p, name)
	if !isBound {
		return v, true, nil
	}
	var b boundValue
	if json.Unmarshal([]byte(v), &b) != nil || b.For != destination(address, header) {
		return "", true, nil
	}
	return b.Value, true, nil
}

// PutSecret sets the secret of name, or clears it (nil), in the transaction q,
// and counts that in p, which the same transaction stores. A secret of the
// site's own is bound to the address and header p names.
func PutSecret(ctx context.Context, vault *secrets.Service, q Query, p *settings.Places, name string, value *string, by string) error {
	var err error
	if value == nil {
		err = vault.Clear(ctx, q, "", secretNames[name])
	} else {
		v := *value
		if address, header, ok := bound(*p, name); ok {
			var raw []byte
			if raw, err = json.Marshal(boundValue{destination(address, header), v}); err != nil {
				return err
			}
			v = string(raw)
		}
		err = vault.Set(ctx, q, "", secretNames[name], v, by)
	}
	if err != nil {
		return err
	}
	rev := map[string]int{}
	for k, n := range p.Rev {
		rev[k] = n
	}
	rev[name]++
	p.Rev = rev
	return nil
}

// SecretsSet says of every secret of the places, by its name in the API,
// whether it is set.
func SecretsSet(ctx context.Context, vault *secrets.Service, q Query) (map[string]bool, error) {
	list, err := vault.List(ctx, q, "")
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, m := range list {
		set[m.Name] = m.Set
	}
	out := map[string]bool{}
	for name, stored := range secretNames {
		out[name] = set[stored]
	}
	return out, nil
}

// CheckSecret checks the value of a secret given for name in the document p.
func CheckSecret(p settings.Places, name, value string) *Invalid {
	bad := func(msg string) *Invalid { return &Invalid{Field: "secrets." + name, Msg: msg} }
	if value == "" || len(value) > maxSecret || !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) {
		return bad("A secret is one line of at most 2,000 bytes; clear it with null.")
	}
	if address, header, ok := bound(p, name); ok && !takesSecret(address, header) {
		return bad("Neither the address has {key} nor is a header named: no secret is sent.")
	}
	return nil
}

// SecretName says whether the API knows a secret of this name.
func SecretName(name string) bool {
	_, ok := secretNames[name]
	return ok
}

// SecretAgain is the name of a stored secret of the site's own that p would
// move to another address or header than the one it was given for, "" for none.
// given are the names the request sets or clears.
func SecretAgain(ctx context.Context, vault *secrets.Service, q Query, p settings.Places, given map[string]*string, names ...string) (string, error) {
	for _, name := range names {
		if _, ok := given[name]; ok {
			continue
		}
		value, stored, err := OpenSecret(ctx, vault, q, p, name)
		if err != nil {
			return "", err
		}
		if stored && value == "" {
			return name, nil
		}
	}
	return "", nil
}

// checkOwn checks the address and header of one of the two.
func checkOwn(part, address, header string, chosen, wantIP, unsafe bool) *Invalid {
	if address == "" {
		if chosen {
			return &Invalid{Field: part + ".address", Msg: "The chosen source needs an address."}
		}
	} else if e := checkAddress(part+".address", address, wantIP, unsafe); e != nil {
		return e
	}
	if header != "" {
		if err := dailyfetch.CheckHeader(dailyfetch.Header{Name: header}); err != nil {
			return &Invalid{Field: part + ".header", Msg: "That is not a header the server can send."}
		}
		if strings.Contains(address, markKey) {
			return &Invalid{Field: part + ".header", Msg: "The secret goes in a header or in the address, not both."}
		}
	}
	return nil
}

func checkCredit(part, credit string) *Invalid {
	if utf8.RuneCountInString(credit) > maxText || strings.ContainsFunc(credit, unicode.IsControl) {
		return &Invalid{Field: part + ".credit", Msg: "A credit line is one line of at most 200 characters."}
	}
	return nil
}

// CheckOnline checks what belongs to the online source, and puts the account in
// its normal form. stored is the document as it is: the address and header of a
// source that is not chosen may stay as they were stored, also when this server
// would not take them any more (it was started without --remote-unsafe since).
// Before each request they are checked again.
func CheckOnline(p *settings.Places, stored settings.Places, unsafe bool) *Invalid {
	o := &p.Online
	if _, ok := onlineSpecOf(o.Provider); !ok {
		return &Invalid{Field: "online.provider", Msg: "There is no such online source."}
	}
	chosen := o.Provider == custom
	if chosen || o.Address != stored.Online.Address || o.Header != stored.Online.Header {
		if e := checkOwn("online", o.Address, o.Header, chosen, true, unsafe); e != nil {
			return e
		}
	}
	if e := checkCredit("online", o.Credit); e != nil {
		return e
	}
	for name, path := range o.Fields {
		if !slices.Contains(fieldNames, name) || utf8.RuneCountInString(path) > maxText || strings.ContainsFunc(path, unicode.IsControl) {
			return &Invalid{Field: "online.fields", Msg: "A field is one of the known names, with a path of at most 200 characters."}
		}
	}
	if o.Fields == nil {
		o.Fields = map[string]string{}
	}
	a := strings.TrimSpace(p.MaxmindAccount)
	if len(a) > 20 || strings.Trim(a, "0123456789") != "" {
		return &Invalid{Field: "maxmindAccount", Msg: "The account ID is up to 20 digits."}
	}
	p.MaxmindAccount = a
	return nil
}

// Check checks a whole document that takes the place of stored (see
// CheckOnline).
func Check(p *settings.Places, stored settings.Places, unsafe bool) *Invalid {
	d := p.Database
	if _, ok := specOf(d.Source); !ok {
		return &Invalid{Field: "database.source", Msg: "There is no such source of the database."}
	}
	chosen := d.Source == URL
	if chosen || d.Address != stored.Database.Address || d.Header != stored.Database.Header {
		if e := checkOwn("database", d.Address, d.Header, chosen, false, unsafe); e != nil {
			return e
		}
	}
	if e := checkCredit("database", d.Credit); e != nil {
		return e
	}
	return CheckOnline(p, stored, unsafe)
}

// NeedOnline is the account or secret the chosen online source cannot do without, as the field
// of the API that gives it, "" for nothing missing. has says whether the secret
// of a name would be there.
func NeedOnline(p settings.Places, has func(name string) bool) string {
	spec, _ := onlineSpecOf(p.Online.Provider)
	switch {
	case spec.account && p.MaxmindAccount == "":
		return "maxmindAccount"
	case spec.needs && !has(spec.secret):
		return "secrets." + spec.secret
	case spec.id == custom && takesSecret(p.Online.Address, p.Online.Header) && !has(secretCustom):
		return "secrets." + secretCustom
	}
	return ""
}

// OnlineSecret is the name of the secret the chosen online source would be
// sent, "" for a custom one that names no place for it.
func OnlineSecret(p settings.Places) string {
	spec, _ := onlineSpecOf(p.Online.Provider)
	if spec.id == custom && !takesSecret(p.Online.Address, p.Online.Header) {
		return ""
	}
	return spec.secret
}

// NeedDatabase is NeedOnline for the source of the database.
func NeedDatabase(p settings.Places, has func(name string) bool) string {
	name := ""
	switch p.Database.Source {
	case MaxMindCity:
		if p.MaxmindAccount == "" {
			return "maxmindAccount"
		}
		name = "maxmind"
	case IPInfoLite:
		name = "ipinfo"
	case URL:
		if takesSecret(p.Database.Address, p.Database.Header) {
			name = secretDatabase
		}
	}
	if name != "" && !has(name) {
		return "secrets." + name
	}
	return ""
}

// origin names an address of the database without saying it.
func origin(address string) string {
	sum := sha256.Sum256([]byte(address))
	return hex.EncodeToString(sum[:])
}
