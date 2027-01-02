package crashreport

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestScrubCases(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/scrub.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Name, In, Out string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := Scrub(c.In); got != c.Out {
			t.Errorf("%s: Scrub(%q) = %q, want %q", c.Name, c.In, got, c.Out)
		}
		if got := Scrub(c.Out); got != c.Out {
			t.Errorf("%s: scrubbed twice is %q", c.Name, got)
		}
	}
}

func sample() map[string]any {
	return map[string]any{"app": "desktop", "version": "0.1.0", "interfaceVersion": "v0.4.0-rc.6", "coreVersion": "v0.4.0", "platform": "linux",
		"osVersion": "7.0.0-48-generic", "arch": "x64", "kind": "engine_stopped", "message": "the engine stopped: exit code 2",
		"stack": "main.run(...)\n\tmain.go:12 +0x1d", "log": []string{"time=x level=ERROR msg=stopped"}, "time": "2027-01-02T10:00:00Z"}
}

func parse(t *testing.T, change func(map[string]any)) (*Report, error) {
	t.Helper()
	m := sample()
	change(m)
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return Parse(raw)
}

func TestParse(t *testing.T) {
	t.Parallel()
	if _, err := parse(t, func(map[string]any) {}); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(map[string]any){
		"unknown field":       func(m map[string]any) { m["title"] = "Diary" },
		"nested":              func(m map[string]any) { m["message"] = map[string]any{"a": map[string]any{"b": 1}} },
		"a number":            func(m map[string]any) { m["version"] = 1 },
		"no app":              func(m map[string]any) { delete(m, "app") },
		"unknown app":         func(m map[string]any) { m["app"] = "toaster" },
		"unknown kind":        func(m map[string]any) { m["kind"] = "x" },
		"version with spaces": func(m map[string]any) { m["version"] = "a b" },
		"os with slashes":     func(m map[string]any) { m["osVersion"] = "/home/ada" },
		"control in message":  func(m map[string]any) { m["message"] = "a\x1b[31m" },
		"newline in message":  func(m map[string]any) { m["message"] = "a\nb" },
		"escape in stack":     func(m map[string]any) { m["stack"] = "a\x00" },
		"newline in a line":   func(m map[string]any) { m["log"] = []string{"a\nb"} },
		"direction mark":      func(m map[string]any) { m["message"] = "a\u202eb" },
		"long message":        func(m map[string]any) { m["message"] = strings.Repeat("a", maxMessage+1) },
		"long stack":          func(m map[string]any) { m["stack"] = strings.Repeat("a", maxStack+1) },
		"long line":           func(m map[string]any) { m["log"] = []string{strings.Repeat("a", maxLine+1)} },
		"many lines":          func(m map[string]any) { m["log"] = make([]string, maxLines+1) },
		"bad time":            func(m map[string]any) { m["time"] = "yesterday" },
	} {
		if _, err := parse(t, change); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, raw := range map[string]string{
		"empty": "", "not JSON": "x", "an array": "[]", "null": "null", "two values": `{} {}`,
		"deep": strings.Repeat("[", 30000) + strings.Repeat("]", 30000), "huge": `{"message":"` + strings.Repeat("a", MaxBytes) + `"}`,
		"not UTF-8": "{\"app\":\"\xff\"}",
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignature(t *testing.T) {
	t.Parallel()
	of := func(change func(map[string]any)) string {
		r, err := parse(t, change)
		if err != nil {
			t.Fatal(err)
		}
		return r.Signature()
	}
	base := of(func(map[string]any) {})
	same := of(func(m map[string]any) {
		m["stack"] = "main.run(...)\n\tmain.go:99 +0x2f"
		m["message"] = "another"
		m["time"] = "2027-02-02T10:00:00Z"
		m["log"] = []string{}
	})
	if same != base {
		t.Error("line numbers, message, time and log lines tell one crash apart")
	}
	for name, change := range map[string]func(map[string]any){
		"app":    func(m map[string]any) { m["app"] = "ios" },
		"frames": func(m map[string]any) { m["stack"] = "main.other(...)" },
		"kind":   func(m map[string]any) { m["kind"] = "start_failed" },
	} {
		if of(change) == base {
			t.Errorf("another %s is the same crash", name)
		}
	}
	noStack := func(msg string) string {
		return of(func(m map[string]any) { m["stack"] = ""; m["message"] = msg })
	}
	if noStack("exit code 2") != noStack("exit code 3") || noStack("exit code 2") == noStack("killed") {
		t.Error("without a stack the message, less its numbers, tells crashes apart")
	}
}

func TestTheNoteIsBoundedAndScrubbed(t *testing.T) {
	t.Parallel()
	with := func(note string) (*Report, error) {
		raw, _ := json.Marshal(map[string]any{"app": "web", "version": "1", "interfaceVersion": "", "coreVersion": "", "platform": "linux",
			"osVersion": "", "arch": "", "kind": "interface", "message": "", "stack": "", "log": []string{}, "time": "2026-01-01T00:00:00Z", "note": note})
		return Parse(raw)
	}
	for _, bad := range []string{strings.Repeat("字", MaxNote+1), "a\u202eb", "a\x00b"} {
		if _, err := with(bad); err == nil {
			t.Fatalf("%q was taken", bad)
		}
	}
	r, err := with("  I opened /home/Ada Lovelace/x\nas ada@nas  ")
	if err != nil {
		t.Fatal(err)
	}
	r.Scrubbed()
	if r.Note != "I opened <home>/x\nas <email>" {
		t.Fatalf("%q", r.Note)
	}
	long, _ := with(strings.Repeat("a@b ", 125))
	long.Scrubbed()
	if n := utf8.RuneCountInString(long.Note); n > MaxNote {
		t.Fatal(n)
	}
}

func TestACrashIsOneOfAllVersionsAndBuilds(t *testing.T) {
	t.Parallel()
	a := Report{App: "web", Version: "1.0", Kind: "interface", Stack: "at f (index-Ab3_x9Qz.js:1:2)"}
	b := Report{App: "web", Version: "2.0", Kind: "interface", Stack: "at f (index-Zz9k2LmP.js:4:8)"}
	if a.Signature() != b.Signature() {
		t.Fatal("two of one crash")
	}
}

func TestFramesAndThePlaceOfACrash(t *testing.T) {
	t.Parallel()
	goTrace := "panic\npanic.go:1\npetalbook.app/core/engine/index.(*Index).Apply\nindex.go:412\nnet/http.HandlerFunc.ServeHTTP\nserver.go:2294"
	got := Frames(goTrace)
	want := []Frame{
		{Function: "panic", At: "panic.go:1"},
		{Function: "petalbook.app/core/engine/index.(*Index).Apply", At: "index.go:412", Own: true},
		{Function: "net/http.HandlerFunc.ServeHTTP", At: "server.go:2294"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%+v", got)
	}
	for stack, place := range map[string]string{
		goTrace: "index.go:412",
		"at x (vendor-1.js:1:2)\nat PageTitle (PageTitle.tsx:41:7)": "PageTitle.tsx:41",
		"at vendor-1.js:3:4": "vendor-1.js:3",
		"":                   "",
		"something":          "",
	} {
		if got := Place(stack); got != place {
			t.Errorf("%q: %q, want %q", stack, got, place)
		}
	}
}
