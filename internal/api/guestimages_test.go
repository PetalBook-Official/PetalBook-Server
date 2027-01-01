package api

import (
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/publish"
)

func TestPicturesOfOtherHostsAreSeen(t *testing.T) {
	t.Parallel()
	const far = "https://far.example/p.png"
	for _, body := range []string{
		"![x](" + far + ")", "![x](<" + far + ">)", "![x](\n> " + far + " \"t\")", "![a [b](c) d](" + far + ")", "[![x](" + far + ")](page.md)",
		"![x](//far.example/p.png)", `![x](\\\\far.example/p.png)`, "![x](HTTPS://far.example/p.png)",
		"| a | b |\n|---|---|\n| ` | ![x](" + far + ") ` |", "a[^1]\n\n[^1]: ![x](" + far + ")", "$`$ ![x](" + far + ") `",
		"![a `]` b](" + far + ")", "![a $]$ b](" + far + ")", `![a \] b](` + far + ")", "![a <b c=\"]\"> d](" + far + ")",
		"![x](&#104;ttps://far.example/p.png)", "![x](https&colon;//far.example/p.png)", `![x](https\://far.example/p.png)`,
		"![x][p]\n\n[P]: " + far, "![p][]\n\n[p]: <" + far + ">", "![p]\n\n> [p]:\n> " + far, "![a  b]\n\n[A b]: " + far,
		`<img alt=">" src="` + far + `">`, `<img src="\\far.example/p.png">`, "<video\nposter='" + far + "'>", "<img src=" + far, `<div style="background:url(` + far + `)">`,
		"<img src=&#104;ttps://far.example/p.png>", "<img alt=a\" src=" + far + ">", `<a style="background:url(` + far + `)">`,
		"![a\n     >\nb](" + far + ")", "![a\n" + strings.Repeat(" ", 300) + "b](" + far + ")", "![a](" + strings.Repeat(" ", 9000) + far + ")",
		"![ß]\n\n[SS]: " + far, `![a][p\]]` + "\n\n" + `[p\]]: ` + far, "![" + strings.Repeat("字", 400) + "]\n\n[" + strings.Repeat("字", 400) + "]: " + far,
		"![p](a b c)\n\n[p]: " + far, "![[a]][p]\n\n[p]: " + far,
		"```mermaid\nflowchart TD\n  A@{ img: \"\\x68ttps://far.example/p.png\" }\n```", "> - ~~~ {.Mermaid}\n>   %%{init: {}}%%\n>   ~~~",
		"```mmd\nx\n```", "```&#10;mermaid\nx\n```", "```&NewLine;mermaid\nx\n```", "~~~&#x0A;mmd\nx\n~~~", "```mer&#109;aid\nx\n```", "[^1]: ```mermaid\n    x", "x\r```mermaid\rx", "```\nx\n```\n\n1. ~~~~ mermaid\n   x",
		"![a\n\u00a0\nb](" + far + ")", "![a\n\f\nb](" + far + ")", "![a\n\u3000\nb](" + far + ")",
		"```mermaid\n---\nconfig: {}\n---\nflowchart TD\n```", "```mermaid\nA\n       ```\nB@{ shape: x }\n```",
	} {
		if len(farPictures(body, false)) == 0 {
			t.Errorf("not seen: %q", body)
		}
	}
	for _, body := range []string{
		"", "text", "![x](pictures/a.png)", "![x](/files/a.png)", "[x](" + far + ")", "<" + far + ">", far, `<a href="` + far + `">x</a>`,
		"![x](a.png) and [x](" + far + ")", "![x](a.png) for $5 and `code` [x](" + far + ")", "![p](a.png)\n\n[q]: " + far + "\n\n[q]",
		"![[a.png]]\n\n[q]: " + far, "```go\na := b@{}\n```",
		"[![x](a.png)](" + far + ")", "![x](data:image/png;base64,AA==)",
	} {
		if l := farPictures(body, false); len(l) > 0 {
			t.Errorf("%q: %v", body, l)
		}
	}
	page := "![x](" + far + ") words"
	if addsFarPicture("new ![x]("+far+"). words\n\n[l]("+far+"?2)", page) || !addsFarPicture("![x]("+far+"?2)", page) || !addsFarPicture(page) {
		t.Error("what a page has already is not new, and anything else is")
	}
	for _, e := range [][2]string{
		{"-   a\n\n    ```mermaid\n    A --> B\n      C\n    ```\n", "- a\n\n  ```mermaid\n  A --> B\n    C\n  ```\n"},
		{"Type ```` ```mermaid ```` for a diagram.\n\nx\n", "Type ```` ```mermaid ```` for a diagram.\n\ny\n"},
		{"```js title=mermaid-test\nx\n```\n", "```js title=mermaid-test\ny\n```\n"},
		{"```mermaid\nA --> B", "more\n\n```mermaid\nA --> B\n"},
	} {
		if addsFarPicture(e[1], e[0]) {
			t.Errorf("%q is refused on a page with %q", e[1], e[0])
		}
	}
	page = "[site]: " + far + "\n\n```mermaid\nA --> B\n```\n"
	if addsFarPicture("![x](a(1).png)\n\n"+page+"\nmore", page) || !addsFarPicture(strings.Replace(page, "A", "C", 1), page) {
		t.Error("a diagram stays as it is, and what stands beside it may change")
	}
}

// Whatever a published page shows a picture for is seen: texts made at random of the
// characters that matter.
func TestPicturesOfAPublishedPageAreSeen(t *testing.T) {
	t.Parallel()
	parts := []string{"![", "![a", "]", "](", ")", "[", "[p]", "[p]: ", "https://far.example/p.png", "`", "``", "$", "$$", "\\", "\n", "\n\n", "    ", " ", ">", "> ", "- ", "|", "|---|", "a",
		"![x](https://far.example/p.png)", "![p]", "![a][p]", "\n\n[p]: https://far.example/p.png", "[^1]", "\n[^1]: ", "<b>", "<", "(", "\"", "~~~\n", "```\n", "&#93;", "*", "_", "![[", "\u00a0", "\f", "\v", "\u3000", "\u0085", "\r", "\t"}
	r := rand.New(rand.NewPCG(20270101, 1))
	n, shown := 30_000, 0
	if v, _ := strconv.Atoi(os.Getenv("PICTURES")); v > 0 {
		n, r = v, rand.New(rand.NewPCG(uint64(v), uint64(time.Now().UnixNano())))
	}
	for range n {
		var b strings.Builder
		for range 2 + r.IntN(14) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		if body := b.String(); strings.Contains(publish.Body(body, publish.Options{}).HTML, `<img src="https://far`) {
			shown++
			if len(scanPictures(lineEnds.Replace(body), false)) == 0 {
				t.Fatalf("not seen: %q", body)
			}
		}
	}
	if shown < n/100 {
		t.Fatalf("only %d of the texts show a picture", shown)
	}
}

func TestLookingForPicturesTakesNoLongerForStrangeText(t *testing.T) {
	t.Parallel()
	for _, part := range []string{"![", "![`", "![a](", "![a][", "[a]: ", "<a ", "<b \"", "\n", "![](<", "](", "![](   ", "![[", "```mermaid\n", " ![a\n"} {
		took := func(n int) time.Duration {
			at := time.Now()
			farPictures(strings.Repeat(part, n/len(part)), false)
			return time.Since(at)
		}
		// Eight times the text takes about eight times as long, not sixty-four; on a busy
		// machine one of the two may be held up.
		ok := false
		var short, long time.Duration
		for range 3 {
			short, long = took(32<<10), took(256<<10)
			if ok = long < 24*short+100*time.Millisecond; ok {
				break
			}
		}
		if !ok {
			t.Errorf("%q: %v, and eight times as much %v", part, short, long)
		}
	}
}
