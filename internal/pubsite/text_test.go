package pubsite

import (
	"strings"
	"testing"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
)

func TestVisibleTextIsWhatAReaderSees(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"# Head `c`\n\nab**cd**ef\nsoft  \nhard", "Head c\nabcdef soft hard"},
		{"- one\n  - in\n- [ ] two", "one\nin\n two"},
		{"| a | b |\n|---|---|\n| c | d |", "a\tb\t\nc\td"},
		{"[text](https://x.example \"zzrefuse\") ![al *t*](zzrefuse.png)", "text al t"},
		{"see https://zzrefuse.example/x 后 www.zzrefuse.example/a, <https://zzrefuse.example> end", "see   后    end"},
		{"网址https://zzrefuse.example/违禁示例", "网址 违禁示例"},
		{"a <b>raw</b> <!-- zzrefuse --> b\n\n<div>\nzzrefuse\n</div>\n\nc", "a raw  b\nc"},
		{"x $zzrefuse$ y\n\n$$\nzzrefuse\n$$\n\nz", "x  y\nz"},
		{"a[^1]\n\n[^1]: foot", "a\nfoot"},
		{"[zzrefuse](https://zzrefuse) [zzrefuse](mailto:zzrefuse) [zzrefuse](zzrefuse) [zz.refuse](zz.refuse)", "zzrefuse zzrefuse zzrefuse zz.refuse"},
		{"[zzrefuse/a.b](https://zzrefuse/a.b) [a@zzrefuse](mailto:a@zzrefuse) [zzrefuse.](https://zzrefuse.)", "zzrefuse/a.b a@zzrefuse zzrefuse."},
		{"a [zz.example/x](https://zz.example/x) b [i@zz.example](mailto:i@zz.example) c <i@zz.example> d [ZZ.example:80](http://zz.example:80) e", "a  b  c  d  e"},
		{"```zzrefuse\nx := 1\ny\n```\n\nafter", "x := 1\ny\nafter"},
		{"> quote\n\n[page](other.md \"01ABCDEFGH\")", "quote\npage"},
	} {
		if got := strings.ReplaceAll(visibleText(c.in, ""), "\u00a0", ""); got != c.want {
			t.Errorf("%q\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

func TestOnlyWhatIsShownOfTheHeaderIsRead(t *testing.T) {
	t.Parallel()
	meta := page.Meta{{Key: "title", Value: "T"}, {Key: "secret", Value: "zzrefuse"}, {Key: "shown", Value: []any{"one", "two"}}}
	fields := func(cfg space.PublishConfig) string {
		var out []string
		for _, x := range textsOf(meta, "Folder", "body", "t", cfg) {
			out = append(out, x.Field+"="+x.Value)
		}
		return strings.Join(out, "|")
	}
	if got := fields(space.PublishConfig{}); got != "title=T|slug=t|body=body" {
		t.Fatal(got)
	}
	if got := fields(space.PublishConfig{Fields: []string{"shown", "none"}, ShowFolders: true}); got != "title=T|slug=t|folder=Folder|field:shown=shown\none\ntwo|body=body" {
		t.Fatal(got)
	}
	a := shownKey("r", "f", space.PublishConfig{Fields: []string{"a", "b"}})
	if a != shownKey("r", "g", space.PublishConfig{Fields: []string{"b", "a"}, Theme: "x"}) || a == shownKey("r", "f", space.PublishConfig{Fields: []string{"a"}}) ||
		shownKey("r", "f", space.PublishConfig{ShowFolders: true}) == shownKey("r", "g", space.PublishConfig{ShowFolders: true}) {
		t.Fatal("the key is of the revision and of what is shown")
	}
}
