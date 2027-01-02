package crashreport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The limits of a report.
const (
	// MaxBytes is the most a whole report is, as sent.
	MaxBytes   = 64 << 10
	maxMessage = 500
	// MaxNote is the most of what the person says they were doing, in characters.
	MaxNote  = 500
	maxStack = 16000
	maxLines = 100
	maxLine  = 500
	// topFrames is how many frames of a stack tell two crashes apart.
	topFrames = 8
)

// Report is one report, as it is sent and as it is kept.
type Report struct {
	App       string   `json:"app"`
	Version   string   `json:"version"`
	Interface string   `json:"interfaceVersion"`
	Core      string   `json:"coreVersion"`
	Platform  string   `json:"platform"`
	OSVersion string   `json:"osVersion"`
	Arch      string   `json:"arch"`
	Kind      string   `json:"kind"`
	Message   string   `json:"message"`
	Stack     string   `json:"stack"`
	Log       []string `json:"log"`
	Time      string   `json:"time"`
	// Note is what the person who sent it says they were doing; "" when they said nothing.
	Note string `json:"note,omitempty"`
}

var (
	apps      = []string{"desktop", "android", "ios", "web"}
	platforms = []string{"linux", "windows", "macos", "android", "ios", "chromeos", "other"}
	kinds     = []string{"engine_stopped", "start_failed", "interface"}
	version   = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,39}$`)
	system    = regexp.MustCompile(`^[0-9A-Za-z ._,+()-]{0,64}$`)
	arch      = regexp.MustCompile(`^[0-9A-Za-z_-]{0,16}$`)
)

var errRefused = errors.New("crashreport: refused")

// printable says whether s has no character that says something other than itself: controls (but the ones named),
// line separators and the marks that turn the direction of a text around.
func printable(s string, also string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		if strings.ContainsRune(also, r) {
			return false
		}
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r >= '\u202a' && r <= '\u202e' || r >= '\u2066' && r <= '\u2069'
	})
}

// Parse reads a report and takes nothing but the fields it knows, each within its limit. The error says nothing of
// why: whoever sends is told only that the report was refused.
func Parse(raw []byte) (*Report, error) {
	if len(raw) > MaxBytes || !utf8.Valid(raw) {
		return nil, errRefused
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var r Report
	if err := dec.Decode(&r); err != nil {
		return nil, errRefused
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errRefused
	}
	optional := func(v string) bool { return v == "" || version.MatchString(v) }
	switch {
	case !slices.Contains(apps, r.App), !version.MatchString(r.Version), !optional(r.Interface), !optional(r.Core),
		!slices.Contains(platforms, r.Platform), !system.MatchString(r.OSVersion), !arch.MatchString(r.Arch),
		!slices.Contains(kinds, r.Kind):
		return nil, errRefused
	case utf8.RuneCountInString(r.Message) > maxMessage || !printable(r.Message, ""),
		len(r.Stack) > maxStack || !printable(r.Stack, "\n\t"),
		len(r.Log) > maxLines,
		utf8.RuneCountInString(r.Note) > MaxNote || !printable(r.Note, "\n\t"):
		return nil, errRefused
	}
	for _, l := range r.Log {
		if utf8.RuneCountInString(l) > maxLine || !printable(l, "\t") {
			return nil, errRefused
		}
	}
	if _, err := time.Parse(time.RFC3339, r.Time); err != nil || len(r.Time) > 40 {
		return nil, errRefused
	}
	if r.Log == nil {
		r.Log = []string{}
	}
	return &r, nil
}

// SaysTheSame says whether two reports differ in no more than when they were made and the words of who sent them.
func (r *Report) SaysTheSame(o *Report) bool {
	a, b := *r, *o
	a.Time, a.Note, b.Time, b.Note = "", "", "", ""
	return reflect.DeepEqual(a, b)
}

// Scrubbed takes out of the report's texts what Scrub takes.
func (r *Report) Scrubbed() {
	r.Message, r.Stack = Scrub(r.Message), Scrub(r.Stack)
	if r.Note = strings.TrimSpace(Scrub(r.Note)); utf8.RuneCountInString(r.Note) > MaxNote {
		r.Note = string([]rune(r.Note)[:MaxNote])
	}
	for i, l := range r.Log {
		r.Log[i] = Scrub(l)
	}
}

var (
	varying = regexp.MustCompile(`0x[0-9a-fA-F]+|\+0x[0-9a-fA-F]+|\bgoroutine \d+`)
	numbers = regexp.MustCompile(`\d+`)
	// The hash a build puts into the name of a script.
	buildHash = regexp.MustCompile(`-[A-Za-z0-9_-]{8}(\.(?:m?js)\b)`)
)

// Signature is the same for two reports of one crash, of whatever version: the app, the kind and the top of the
// stack without its numbers, addresses and build hashes; without a stack, the message in the same way.
func (r *Report) Signature() string {
	var top []string
	for _, l := range strings.Split(r.Stack, "\n") {
		l = buildHash.ReplaceAllString(l, "$1")
		l = strings.TrimSpace(numbers.ReplaceAllString(varying.ReplaceAllString(l, ""), "N"))
		if l == "" {
			continue
		}
		if top = append(top, l); len(top) == topFrames {
			break
		}
	}
	if len(top) == 0 {
		top = []string{numbers.ReplaceAllString(varying.ReplaceAllString(r.Message, ""), "N")}
	}
	sum := sha256.Sum256([]byte(strings.Join(append([]string{r.App, r.Kind}, top...), "\n")))
	return hex.EncodeToString(sum[:])
}
