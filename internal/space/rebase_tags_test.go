package space

import (
	"os"
	"strings"
	"testing"

	"petalbook.app/server/internal/page"
)

// retagOnDisk does what a tag rename does to one page, by hand: the file is
// rewritten and the step from its old rev to the new one is logged.
func retagOnDisk(t *testing.T, s *Space, p *Page, from, to string) string {
	t.Helper()
	abs, err := s.abs(p.Path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		t.Fatal(err)
	}
	out := retagFile(data, tagStep{from, to})
	if string(out) == string(data) {
		t.Fatalf("nothing to retag in %s", p.Path)
	}
	if err := os.WriteFile(abs, out, 0o644); err != nil {
		t.Fatal(err)
	}
	s.rb.add(rebaseStep{ID: p.ID, Old: page.Rev(data), New: page.Rev(out), OldAt: p.Path, NewAt: p.Path, Tag: &tagStep{from, to}})
	return page.Rev(out)
}

func taggedMeta(title string, tags ...any) page.Meta {
	return page.Meta{{Key: "title", Value: title}, {Key: "tags", Value: tags}}
}

// An editor open on a page while its tag is renamed saves on the old rev: the
// save is accepted with the new tag, the body typed is kept, and textRev says
// the text was rewritten.
func TestSaveBasedBeforeATagRenameIsRebased(t *testing.T) {
	t.Parallel()
	s := open(t)
	p := mustCreate(t, s, "", taggedMeta("甲", "旧", "留"), "text\n")
	cur := retagOnDisk(t, s, p, "旧", "新")

	got, err := s.Save(Author{}, p.ID, p.Rev, taggedMeta("甲", "旧", "留"), "text\n\n新写的一段。\n")
	if err != nil {
		t.Fatalf("save on the old rev: %v", err)
	}
	if tags := got.Meta.Tags(); len(tags) != 2 || tags[0] != "新" || tags[1] != "留" {
		t.Fatalf("tags %v", tags)
	}
	if got.Body != "text\n\n新写的一段。\n" {
		t.Fatalf("body %q", got.Body)
	}
	if got.Rev == cur || got.TextRev == "" || got.TextRev == got.Rev {
		t.Fatalf("rev %s textRev %s (file was at %s)", got.Rev, got.TextRev, cur)
	}
	// Typing on after the save, on textRev, is rebased through the steps the
	// save logged.
	again, err := s.Save(Author{}, p.ID, got.TextRev, taggedMeta("甲", "旧", "留"), "text\n\n新写的一段，又改。\n")
	if err != nil {
		t.Fatalf("save on textRev: %v", err)
	}
	if tags := again.Meta.Tags(); tags[0] != "新" || !strings.Contains(again.Body, "又改") {
		t.Fatalf("%v %q", tags, again.Body)
	}
}

// Rebase gives a draft's header and body back rewritten, and is nothing for a
// base that something else than the service changed.
func TestRebaseRewritesTheDraftHeader(t *testing.T) {
	t.Parallel()
	s := open(t)
	p := mustCreate(t, s, "", taggedMeta("甲", "旧"), "text\n")
	cur := retagOnDisk(t, s, p, "旧", "")
	rev, m, body, ok := s.Rebase(p.ID, p.Rev, taggedMeta("甲", "旧"), "draft body\n")
	if !ok || rev != cur || body != "draft body\n" {
		t.Fatalf("%v %q %q", ok, rev, body)
	}
	if _, has := m.Get("tags"); has {
		t.Fatalf("tag deleted, the header still has %v", m)
	}
	if !s.Rebasable(p.ID, p.Rev, cur) {
		t.Fatal("not rebasable")
	}
	// A person's edit on top ends the chain.
	p2, err := s.Save(Author{}, p.ID, cur, taggedMeta("甲", "x"), "other\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := s.Rebase(p.ID, p.Rev, taggedMeta("甲", "旧"), "d\n"); ok {
		t.Fatalf("rebased across a person's edit (%s)", p2.Rev)
	}
}

// A file whose header cannot be read is left alone by a tag step.
func TestRetagFileSkipsAnUnreadableHeader(t *testing.T) {
	t.Parallel()
	in := []byte("---\ntags: [a, \n---\nbody\n")
	if out := retagFile(in, tagStep{"a", "b"}); string(out) != string(in) {
		t.Fatalf("%q", out)
	}
}
