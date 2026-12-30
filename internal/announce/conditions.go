package announce

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"

	"petalbook.app/core/engine/locale"
	"petalbook.app/server/internal/clientinfo"
)

// Platforms are where a device can be, as a condition names it, in the order
// of the contract.
var Platforms = []string{"ios", "android", "windows", "macos", "linux", platformWeb}

const (
	platformWeb = "web"
	// RoleOrgAdmin: only those who administer an organisation.
	RoleOrgAdmin = "org_admin"
)

// Conditions narrow who of an audience an announcement is for (Core's
// docs/api.md, "Conditions"): the entries of a list join with OR, the three
// kinds with AND, and an empty kind asks nothing. They come from
// ParseConditions alone; a nil *Conditions is one that cannot be read, which
// nobody meets.
type Conditions struct {
	Platforms []PlatformCondition `json:"platforms"`
	Role      string              `json:"role"`
	Langs     []string            `json:"langs"`
}

// PlatformCondition is a platform and the versions of it: not older than From
// and older than Below ("": not set).
type PlatformCondition struct {
	Platform string `json:"platform"`
	From     string `json:"from"`
	Below    string `json:"below"`

	from, below clientinfo.Version
}

// NoConditions is met by everybody.
func NoConditions() *Conditions {
	return &Conditions{Platforms: []PlatformCondition{}, Langs: []string{}}
}

var errConditions = errors.New("not conditions of an announcement")

// ParseConditions reads conditions, those of a request and those that are
// kept. It is strict: whatever it does not know is an error, never "no
// condition".
func ParseConditions(raw []byte) (*Conditions, error) {
	c := NoConditions()
	keys, ok := object(raw, "platforms", "role", "langs")
	if !ok {
		return nil, errConditions
	}
	var platforms []json.RawMessage
	var langs []string
	if !value(keys, "platforms", &platforms) || !value(keys, "role", &c.Role) || !value(keys, "langs", &langs) ||
		c.Role != "" && c.Role != RoleOrgAdmin {
		return nil, errConditions
	}
	for _, raw := range platforms {
		var p PlatformCondition
		keys, ok := object(raw, "platform", "from", "below")
		if !ok || !value(keys, "platform", &p.Platform) || !value(keys, "from", &p.From) || !value(keys, "below", &p.Below) ||
			!slices.Contains(Platforms, p.Platform) ||
			slices.ContainsFunc(c.Platforms, func(o PlatformCondition) bool { return o.Platform == p.Platform }) ||
			p.Platform == platformWeb && p.From+p.Below != "" {
			return nil, errConditions
		}
		if p.From != "" {
			if p.from, ok = clientinfo.ParseVersion(p.From); !ok {
				return nil, errConditions
			}
		}
		if p.Below != "" {
			if p.below, ok = clientinfo.ParseVersion(p.Below); !ok {
				return nil, errConditions
			}
		}
		c.Platforms = append(c.Platforms, p)
	}
	for _, l := range langs {
		if !slices.ContainsFunc(locale.Offered(), func(o locale.Language) bool { return o.Tag == l }) {
			return nil, errConditions
		}
		if !slices.Contains(c.Langs, l) {
			c.Langs = append(c.Langs, l)
		}
	}
	return c, nil
}

// object is raw as a JSON object that has none but these keys, each once at
// most. (Decoding into a struct would take a null, and a key in another case,
// for "not set", and the last of a key given twice.)
func object(raw []byte, allowed ...string) (map[string]json.RawMessage, bool) {
	if !json.Valid(raw) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	m := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		k, ok := t.(string)
		if _, twice := m[k]; err != nil || !ok || twice || !slices.Contains(allowed, k) {
			return nil, false
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, false
		}
		m[k] = v
	}
	return m, true
}

// value reads a key into v, which it leaves alone when the key is not there. A
// null is no value.
func value(m map[string]json.RawMessage, key string, v any) bool {
	raw, ok := m[key]
	return !ok || !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && json.Unmarshal(raw, v) == nil
}

// String is how they are kept.
func (c *Conditions) String() string {
	b, err := json.Marshal(c)
	if c == nil || err != nil {
		return ""
	}
	return string(b)
}

// Any reports whether there is any condition.
func (c *Conditions) Any() bool {
	return c == nil || len(c.Platforms) > 0 || c.Role != "" || len(c.Langs) > 0
}

// possible reports whether they can be read and no range of versions is empty.
func (c *Conditions) possible() bool {
	return c != nil && !slices.ContainsFunc(c.Platforms, func(p PlatformCondition) bool {
		return p.From != "" && p.Below != "" && p.from.Compare(p.below) >= 0
	})
}

// Device is what a condition asks of the client.
type Device struct {
	// Platform is one of Platforms, "" when it is not known or another.
	Platform string
	version  clientinfo.Version
	known    bool
}

// DeviceOf is the device of a client.
func DeviceOf(c clientinfo.Client) Device {
	d := Device{Platform: c.Platform}
	if c.Platform == "desktop" {
		d.Platform = c.OS
	}
	if !slices.Contains(Platforms, d.Platform) || c.Platform == "desktop" && (d.Platform == "ios" || d.Platform == "android") {
		return Device{}
	}
	if d.Platform != platformWeb {
		d.version, d.known = clientinfo.ParseVersion(c.Version)
	}
	return d
}

func (c *Conditions) meetsDevice(d Device) bool {
	return len(c.Platforms) == 0 || slices.ContainsFunc(c.Platforms, func(p PlatformCondition) bool {
		if d.Platform != p.Platform {
			return false
		}
		if p.From == "" && p.Below == "" {
			return true
		}
		return d.known && (p.From == "" || d.version.Compare(p.from) >= 0) && (p.Below == "" || d.version.Compare(p.below) < 0)
	})
}

func (c *Conditions) meetsPerson(lang string, orgAdmin bool) bool {
	return (c.Role == "" || orgAdmin) &&
		(len(c.Langs) == 0 || lang != "" && slices.ContainsFunc(c.Langs, func(l string) bool {
			as := readAs(lang)
			return slices.Contains(as[:], l)
		}))
}

// Meet reports whether p, on the device p asks from, meets them.
func (c *Conditions) Meet(p Person) bool {
	return c != nil && c.meetsPerson(p.Lang, p.OrgAdmin) && c.meetsDevice(p.Device)
}
