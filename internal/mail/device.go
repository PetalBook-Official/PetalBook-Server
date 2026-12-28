package mail

import (
	"slices"
	"strings"
	"time"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// Device is what new_device says of a sign-in; a field that is "" is left out.
type Device struct {
	At time.Time
	// App is web, desktop, ios or android; OS and Browser are the ones of clientinfo.
	App, OS, Browser string
	// Name is what an app calls the device. Whoever signs in writes it.
	Name  string
	IP    string
	Place Place
}

// Place is where an address is about: an ISO 3166 code, names in the reader's language, and the line that the source
// of it asks for.
type Place struct{ Country, Region, City, Credit string }

var systemNames = map[string]string{"windows": "Windows", "macos": "macOS", "linux": "Linux", "ios": "iOS", "android": "Android", "chromeos": "ChromeOS"}

var browserNames = map[string]string{"chrome": "Chrome", "edge": "Edge", "firefox": "Firefox", "safari": "Safari", "opera": "Opera"}

// device is the notice of a new device: a table of the sign-in, and what to do when it was somebody else.
func (m *composer) device() body {
	const k = KindNewDevice
	d := m.v.Device
	if d == nil {
		d = &Device{}
	}
	b := m.message(k)
	line := func(key string, parts ...string) {
		parts = slices.DeleteFunc(parts, func(p string) bool { return p == "" })
		if len(parts) > 0 {
			b.details = append(b.details, detail{m.t(k + "." + key), strings.Join(parts, " · ")})
		}
	}
	if !d.At.IsZero() {
		line("time", m.c.time("format.codeTime", d.At.UTC()))
	}
	name := d.Name
	if holdsLink(name) {
		name = ""
	}
	if name == "" && systemNames[d.OS] == "" {
		name = m.t(k + ".unknownDevice")
	}
	line("device", name, systemNames[d.OS])
	app := d.App
	if !m.c.has(k + ".app." + app) {
		app = "web"
	}
	line("app.name", m.t(k+".app."+app), browserNames[d.Browser])
	line("address", d.IP)
	if p := m.place(d.Place); p != "" {
		line("place", p)
		if d.Place.Credit != "" {
			b.facts = []string{d.Place.Credit}
		}
	}
	b.after = []string{m.t(k + ".advice")}
	return b
}

// place writes a place in the order of the language, each name once.
func (m *composer) place(p Place) string {
	country := p.Country
	if r, err := language.ParseRegion(country); err == nil {
		if n := display.Regions(m.c.lang).Name(r); n != "" {
			country = n
		}
	}
	names := map[string]string{"country": country, "region": p.Region, "city": p.City}
	var out []string
	for _, part := range m.c.lists["format.placeOrder"] {
		if n := names[part]; n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return strings.Join(out, m.t("format.placeSeparator"))
}
