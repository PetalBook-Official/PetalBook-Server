package ipplaces

import (
	"encoding/json"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"petalbook.app/server/internal/dailyfetch"
)

// What any source answered is brought to one form here, and only here.

type obj = map[string]any

// clean is a text without control characters, cut; "" and "-" are nothing.
func clean(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText])
	}
	if s == "-" {
		return ""
	}
	return s
}

// reader reads the fields of one answer.
type reader struct {
	doc obj
	// tables: for each field the places to look at, first hit wins.
	paths table
	// repeats says a text says the secret back; it is left out.
	repeats func(string) bool
}

// first is the first of a field's places whose value read takes.
func (r reader) first(field string, read func(any) string) string {
	for _, rl := range r.paths[field] {
		v, ok := dailyfetch.At(r.doc, rl.path)
		if !ok {
			continue
		}
		if s := read(v); s != "" && !r.repeats(s) {
			return s
		}
	}
	return ""
}

func asText(v any) string {
	s, _ := v.(string)
	return clean(s)
}

// asTextOrNumber also takes a number, for what some sources write as one.
func asTextOrNumber(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return asText(v)
}

func asCountry(v any) string {
	if s := strings.ToUpper(asText(v)); len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z' {
		return s
	}
	return ""
}

func asASN(v any) string {
	s := strings.ToUpper(asTextOrNumber(v))
	n, err := strconv.ParseUint(strings.TrimPrefix(s, "AS"), 10, 32)
	if err != nil || n == 0 {
		return ""
	}
	return "AS" + strconv.FormatUint(n, 10)
}

// asTimezone: a source that gives only an offset gives "UTC+09:00".
func asTimezone(v any) string {
	s := asText(v)
	if len(s) == 6 && (s[0] == '+' || s[0] == '-') && s[3] == ':' {
		return "UTC" + s
	}
	return s
}

// splitAS takes "AS64500 Example Networks" apart, which some sources give as
// one text; without a number in front, the whole text is the name.
func splitAS(s string) (asn, name string) {
	first, rest, _ := strings.Cut(s, " ")
	if strings.HasPrefix(first, "AS") {
		if n := asASN(first); n != "" {
			return n, strings.TrimSpace(rest)
		}
	}
	return "", s
}

func asNetworkName(v any) string {
	_, name := splitAS(asText(v))
	return name
}

// types are the words of the sources for the five kinds of a network.
var types = map[string]string{
	"isp": "isp", "isp/mob": "isp", "mob": "isp", "residential": "isp", "cellular": "isp",
	"hosting": "hosting", "dch": "hosting", "cdn": "hosting", "content_delivery_network": "hosting",
	"business": "business", "com": "business", "org": "business",
	"education": "education", "edu": "education", "lib": "education", "college": "education", "school": "education", "library": "education",
	"government": "government", "gov": "government", "mil": "government", "military": "government",
	"inactive": "",
}

func asType(v any) string {
	s := asText(v)
	if t, ok := types[strings.ToLower(s)]; ok {
		return t
	}
	return s
}

func (r reader) number(field string, limit float64) (float64, bool) {
	for _, rl := range r.paths[field] {
		v, ok := dailyfetch.At(r.doc, rl.path)
		if !ok {
			continue
		}
		if f, ok := asCoordinate(v, limit); ok {
			return f, true
		}
	}
	return 0, false
}

func asCoordinate(v any, limit float64) (float64, bool) {
	f, ok := v.(float64)
	if s, text := v.(string); text {
		var err error
		f, err = strconv.ParseFloat(strings.TrimSpace(s), 64)
		ok = err == nil
	}
	return f, ok && !math.IsNaN(f) && f >= -limit && f <= limit
}

func (r reader) mark(field string) bool {
	for _, rl := range r.paths[field] {
		if rl.without != "" {
			v, _ := dailyfetch.At(r.doc, rl.without)
			if _, more := v.(obj); more {
				continue
			}
		}
		v, ok := dailyfetch.At(r.doc, rl.path)
		switch {
		case !ok:
		case rl.is != "":
			if asText(v) == rl.is {
				return true
			}
		case rl.there:
			if asText(v) != "" {
				return true
			}
		case v == true || v == float64(1) || v == "true":
			return true
		}
	}
	return false
}

// normalise reads doc with the paths of its source. given are the paths an
// administrator chose for a custom one: such a field is looked for there only,
// and "" says not to look.
func normalise(doc obj, paths table, given map[string]string, ip netip.Addr, repeats func(string) bool) Details {
	if len(given) != 0 {
		own := table{}
		for field, rules := range paths {
			own[field] = rules
		}
		for field, path := range given {
			own[field] = nil
			if path != "" {
				own[field] = at(path)
			}
		}
		paths = own
	}
	r := reader{doc: doc, paths: paths, repeats: repeats}
	// auto: nobody gave a path, so the common shapes that hold two fields in one
	// text are read too.
	auto := func(field string) bool { _, ok := given[field]; return !ok }
	var d Details

	place := DeepPlace{
		Country:    r.first("country", asCountry),
		Region:     r.first("region", asText),
		City:       r.first("city", asText),
		PostalCode: r.first("postalCode", asTextOrNumber),
		Timezone:   r.first("timezone", asTimezone),
	}
	lat, latOK := r.number("latitude", 90)
	lon, lonOK := r.number("longitude", 180)
	if !latOK && !lonOK && auto("latitude") && auto("longitude") {
		// "35.69,139.75"
		x, y, _ := strings.Cut(asText(doc["loc"]), ",")
		lat, latOK = asCoordinate(x, 90)
		lon, lonOK = asCoordinate(y, 180)
	}
	if latOK && lonOK {
		place.Latitude, place.Longitude = &lat, &lon
	}
	if place != (DeepPlace{}) {
		d.Place = &place
	}

	readName := asText
	if auto("name") {
		readName = asNetworkName
	}
	network := Network{ASN: r.first("asn", asASN), Name: r.first("name", readName), Domain: r.first("domain", asText), Type: r.first("type", asType)}
	for _, at := range []string{"as", "org"} {
		text := asText(doc[at])
		if text == "" || repeats(text) {
			continue
		}
		asn, name := splitAS(text)
		if network.ASN == "" && auto("asn") {
			network.ASN = asn
		}
		if network.Name == "" && auto("name") {
			network.Name = name
		}
	}
	if network != (Network{}) {
		d.Network = &network
	}

	if h := r.first("hostname", asText); h != ip.String() {
		d.Hostname = h
	}
	d.Service = r.first("service", asText)
	for _, m := range markNames {
		if r.mark(m) {
			d.Marks = append(d.Marks, m)
		}
	}
	return d
}

// empty says nothing was read.
func (d Details) empty() bool {
	return d.Place == nil && d.Network == nil && d.Hostname == "" && d.Service == "" && len(d.Marks) == 0
}

// softError is a failure a source says with status 200.
func softError(doc obj) error {
	failed := false
	switch v := doc["error"].(type) {
	case bool:
		failed = v
	case string:
		failed = v != "" && v != "false"
	case map[string]any:
		failed = len(v) != 0
	case []any:
		failed = len(v) != 0
	case float64:
		failed = v != 0
	}
	if ok, is := doc["success"].(bool); is && !ok {
		failed = true
	}
	if s, _ := doc["status"].(string); strings.EqualFold(s, "fail") || strings.EqualFold(s, "error") {
		failed = true
	}
	if !failed {
		return nil
	}
	words, _ := json.Marshal([]any{doc["error"], doc["message"], doc["reason"]})
	if w := strings.ToLower(string(words)); strings.Contains(w, "limit") || strings.Contains(w, "quota") {
		return ErrLimit
	}
	return ErrUnreachable
}

// Leaf is one value of a custom source's answer and where it is.
type Leaf struct {
	Path  string `json:"path"`
	Value string `json:"value"`
}

const (
	leafDepth = 8
	maxLeaves = 100
	leafText  = 80
	hidden    = "•••"
)

// leaves are the values of a decoded answer, in the order of their names.
func leaves(doc any, repeats func(string) bool) []Leaf {
	out := []Leaf{}
	var walk func(v any, path []string)
	walk = func(v any, path []string) {
		if len(out) >= maxLeaves || len(path) > leafDepth {
			return
		}
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				walk(x[k], append(path, k))
			}
		case []any:
			for i, e := range x {
				walk(e, append(path, strconv.Itoa(i)))
			}
		default:
			value, ok := x.(string)
			if !ok {
				b, _ := json.Marshal(x)
				value = string(b)
			}
			p := strings.Join(path, ".")
			// Looked for before cutting: a cut secret is still most of it.
			if repeats(value) {
				value = hidden
			}
			if repeats(p) {
				p = hidden
			}
			out = append(out, Leaf{cut(p, maxText), cut(value, leafText)})
		}
	}
	walk(doc, nil)
	return out
}

func cut(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
