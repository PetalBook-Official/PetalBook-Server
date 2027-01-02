package crashreport

import (
	"regexp"
	"strings"
)

// Frame is one frame of a stack, as far as it can be read. Own: it is PetalBook's code, not a library's or the
// system's.
type Frame struct {
	Function string `json:"function"`
	// Where it is: the file's name and the line; "" where the stack does not say.
	At  string `json:"at"`
	Own bool   `json:"own"`
}

var (
	// "at name (file:line:column)" or "at file:line:column", as a page writes its frames.
	scriptFrame = regexp.MustCompile(`^at (?:(.+?) \()?([^()]+?):(\d+):\d+\)?$`)
	// The line under a function of a Go trace.
	goPlace = regexp.MustCompile(`^[\w.-]+\.(?:go|s):\d+$`)
	// Scripts of a build that hold libraries alone.
	vendorScript = regexp.MustCompile(`^(?:vendor|react|script$)`)
)

// Frames reads the frames of a stack: a page's ("at f (a.js:1:2)"), a Go trace's (a function, then its file and
// line), or else each line as it is.
func Frames(stack string) []Frame {
	out := []Frame{}
	var lines []string
	for _, l := range strings.Split(stack, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		if m := scriptFrame.FindStringSubmatch(l); m != nil {
			out = append(out, Frame{Function: m[1], At: m[2] + ":" + m[3], Own: !vendorScript.MatchString(m[2])})
			continue
		}
		f := Frame{Function: l}
		if goPlace.MatchString(l) {
			f = Frame{At: l}
		} else if i+1 < len(lines) && goPlace.MatchString(lines[i+1]) {
			i++
			f.At = lines[i]
		}
		f.Own = strings.Contains(f.Function, "petalbook.app/") || strings.HasPrefix(f.Function, "main.") ||
			strings.Contains(f.Function, "app.petalbook.")
		out = append(out, f)
	}
	return out
}

// Place is where a crash happened: the file and line of the first frame of PetalBook's own code, else of the first
// frame that says one; "" without either.
func Place(stack string) string {
	first := ""
	for _, f := range Frames(stack) {
		if f.At == "" {
			continue
		}
		if f.Own {
			return f.At
		}
		if first == "" {
			first = f.At
		}
	}
	return first
}
