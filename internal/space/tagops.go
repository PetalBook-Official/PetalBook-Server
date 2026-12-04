package space

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/page"
)

// MaxTagPages is the most pages one rename, merge or delete of a tag may
// change. It runs under the space's lock, so the number bounds how long that
// lock is held (about 1 ms a page, measured with RenameTypeField).
const MaxTagPages = 5000

// TagChange is a change of one tag in every place that names it. To is the
// new name, "" to remove the tag. Merge says that a tag that has the name To
// already is the one to put this tag into. Pages is the number of pages the
// caller was shown: the change is made only if the tag is on that many.
type TagChange struct {
	From, To string
	Merge    bool
	Pages    int
}

// TagResult is what ChangeTag did: the pages rewritten, the pages that have the
// tag and were not (their header cannot be read), and how the tag stands now
// (its colour, and how many saved views it has).
type TagResult struct {
	From, To string
	Merged   bool
	Pages    int
	Skipped  []SkippedPage
	Color    string
	Views    int
}

// TagChangedError says the tag is on another number of pages than the caller
// was shown.
type TagChangedError struct{ Pages int }

func (e *TagChangedError) Error() string {
	return fmt.Sprintf("the tag is on %d pages now, not the number shown", e.Pages)
}

// TagExistsError says the tag the change names as the new one exists, and the
// change did not say to merge. Pages is the number of pages that have it.
type TagExistsError struct{ Pages int }

func (e *TagExistsError) Error() string { return "a tag with that name exists: merge into it" }

// TagTooLargeError says the tag is on more pages than one change may rewrite.
type TagTooLargeError struct{ Pages, Max int }

func (e *TagTooLargeError) Error() string {
	return fmt.Sprintf("the tag is on %d pages, more than the %d one change may rewrite", e.Pages, e.Max)
}

// TagViewsFullError says a merge would leave the tag with more saved views
// than a tag has.
type TagViewsFullError struct{}

func (e *TagViewsFullError) Error() string {
	return fmt.Sprintf("the two tags have more than %d saved views together", MaxViews)
}

// ChangeTag renames a tag, merges it into another, or removes it (To ""): in
// the header of every page that has it, in the templates, and in the tags file
// (its colour and saved views), as one change. Tags are compared as the index
// compares them: trimmed, byte for byte, so renaming a does not touch a/b.
//
// The files are journaled as one transaction before the first is written, so a
// stop part way is finished at the next start: all the pages change or none.
// The rewrites are logged as rebase steps first, so that an editor open on a
// page, or a draft of it, is carried over to the new tag (rebase.go).
func (s *Space) ChangeTag(by Author, ch TagChange) (TagResult, error) {
	if s.evicted {
		return TagResult{}, unavailable(nil, "the space has no files here right now")
	}
	ch.From, ch.To = strings.TrimSpace(ch.From), strings.TrimSpace(ch.To)
	if err := checkTagName(ch.From); err != nil {
		return TagResult{}, err
	}
	if ch.To != "" {
		if err := checkTagName(ch.To); err != nil {
			return TagResult{}, err
		}
	}
	if ch.From == ch.To {
		return TagResult{}, invalidf("The tag already has that name.")
	}
	// What was edited outside PetalBook counts too, as it does for a listing:
	// the walk is throttled. The count guard does not need a fresh walk: it
	// compares with the count the caller was shown, which came from the same
	// index, and each page is read again before it is rewritten.
	s.resync()
	return mutate(s, by, func(tx *txn) (TagResult, error) { return s.changeTag(tx, ch) })
}

// tagPagesMax is MaxTagPages, unless a test says less.
func (s *Space) tagPagesMax() int {
	if s.tagLimit > 0 {
		return s.tagLimit
	}
	return MaxTagPages
}

func (s *Space) changeTag(tx *txn, ch TagChange) (TagResult, error) {
	n, err := s.idx.TagCount(ch.From)
	if err != nil {
		return TagResult{}, err
	}
	inFile, err := s.tagsFileHas(ch.From)
	if err != nil {
		return TagResult{}, err
	}
	switch {
	case n == 0 && !inFile:
		return TagResult{}, ErrNotFound
	case n != ch.Pages:
		return TagResult{}, &TagChangedError{Pages: n}
	case n > s.tagPagesMax():
		return TagResult{}, &TagTooLargeError{Pages: n, Max: s.tagPagesMax()}
	}
	res := TagResult{From: ch.From, To: ch.To}
	if ch.To != "" {
		toN, err := s.idx.TagCount(ch.To)
		if err != nil {
			return TagResult{}, err
		}
		toFile, err := s.tagsFileHas(ch.To)
		if err != nil {
			return TagResult{}, err
		}
		if res.Merged = toN > 0 || toFile; res.Merged && !ch.Merge {
			return TagResult{}, &TagExistsError{Pages: toN}
		}
	}

	// Everything the change writes is planned before anything is written, as
	// one transaction (see RenameTypeField).
	if s.cm == nil || s.cm.j == nil {
		return TagResult{}, errors.New("the space has no journal")
	}
	b := s.cm.j.newTx()
	prepared := false
	defer func() {
		if !prepared {
			b.discard()
		}
	}()
	var pages []string
	var steps []rebaseStep
	var after string
	for {
		r, err := s.idx.List(index.Query{Tags: []string{ch.From}, Limit: 200, Cursor: after})
		if err != nil {
			return TagResult{}, err
		}
		for _, it := range r.Items {
			data, _, err := s.readFile(it.Path)
			if err != nil {
				return TagResult{}, err
			}
			doc := page.Parse(data)
			if len(doc.Problems()) > 0 {
				res.Skipped = append(res.Skipped, SkippedPage{ID: it.ID, Path: it.Path, Reason: "unreadable"})
				continue
			}
			if doc.Meta().ID() != it.ID {
				continue // the index is behind: that file is not this page
			}
			nd, changed, broke := retagData(data, ch.From, ch.To)
			if broke {
				res.Skipped = append(res.Skipped, SkippedPage{ID: it.ID, Path: it.Path, Reason: "unreadable"})
				continue
			}
			if !changed {
				continue
			}
			if err := b.add(txFile{path: it.Path, old: page.Rev(data), rev: page.Rev(nd), data: nd}); err != nil {
				return TagResult{}, err
			}
			pages = append(pages, it.Path)
			steps = append(steps, rebaseStep{ID: it.ID, Old: page.Rev(data), New: page.Rev(nd), OldAt: it.Path, NewAt: it.Path, Tag: &tagStep{From: ch.From, To: ch.To}})
		}
		if r.Next == "" {
			break
		}
		after = r.Next
	}
	res.Pages = len(pages)

	// New pages made from a template must not bring the old tag back.
	names, err := s.templateNames()
	if err != nil {
		return TagResult{}, err
	}
	for _, name := range names {
		data, err := s.readTemplateFile(name)
		if err != nil {
			return TagResult{}, err
		}
		if data == nil {
			continue
		}
		nd, changed, broke := retagData(data, ch.From, ch.To)
		if broke {
			res.Skipped = append(res.Skipped, SkippedPage{Path: templateRel(name), Reason: "unreadable"})
			continue
		}
		if !changed {
			continue
		}
		if err := b.add(txFile{path: templateRel(name), old: page.Rev(data), rev: page.Rev(nd), data: nd}); err != nil {
			return TagResult{}, err
		}
	}
	sort.Slice(res.Skipped, func(i, j int) bool { return res.Skipped[i].Path < res.Skipped[j].Path })

	var shown tagsShown
	yml, ymlChanged, ymlWritten, err := s.planTagsInline(tx, func(root *yaml.Node) (bool, error) {
		changed, st, err := moveTagEntry(root, ch.From, ch.To)
		shown = st
		return changed, err
	})
	if err != nil {
		return TagResult{}, err
	}
	res.Color, res.Views = shown.color, shown.views
	if ymlChanged {
		f := txFile{path: tagsFile, old: revOf(filepath.Join(s.root, filepath.FromSlash(tagsFile)))}
		if len(yml) > 0 { // nothing left to say: the file goes
			f.rev, f.data = page.Rev(yml), yml
		}
		if err := b.add(f); err != nil {
			return TagResult{}, err
		}
	}
	files := b.files()
	if len(files) == 0 {
		return res, nil
	}
	prepared = true
	id, err := tx.prepareBuild(b)
	if err != nil {
		return TagResult{}, err
	}
	if err := s.stepped("tag journaled"); err != nil {
		s.cm.forget(id)
		return TagResult{}, err
	}
	// Logged before the first file is written: a step whose rev never comes
	// to be is harmless (a chain needs its end to be the file's rev), and
	// one logged late would leave drafts stale after a crash.
	s.rb.add(steps...)
	if tx.remote {
		for _, f := range files {
			tx.touch(f.Path)
		}
	}
	read, closeRead := b.reader()
	defer closeRead()
	for i, f := range files {
		data, err := read(f)
		if err == nil {
			switch {
			case f.Rev == "":
				err = removeIn(s.root, f.Path)
				if errors.Is(err, fs.ErrNotExist) {
					err = nil
				}
			case strings.HasPrefix(f.Path, ".petalbook/"):
				err = writeIn(s.root, f.Path, data)
			default:
				var abs string
				if abs, err = s.abs(f.Path); err == nil {
					err = writeAtomic(abs, data)
				}
			}
		}
		if err != nil {
			if !tx.remote {
				for _, w := range files[:i] {
					tx.touch(w.Path)
				}
				s.cm.forget(id)
			}
			return TagResult{}, err
		}
		if err := s.stepped("tag written"); err != nil {
			if !tx.remote {
				for _, w := range files[:i+1] {
					tx.touch(w.Path)
				}
				s.cm.forget(id)
			}
			return TagResult{}, err
		}
	}
	s.cm.Applied(id)
	if ymlChanged {
		ymlWritten()
	}
	if len(pages) > 0 {
		if _, err := s.idx.Refresh(s.src, pages, nil); err != nil {
			return TagResult{}, err
		}
	}
	return res, nil
}

// retagData is a page file (or a template) with the tag from named to (to "":
// removed) in its header. changed is false when the file has no such tag.
// broke is true when the rewritten file would have a problem the file does
// not have now (its header could no longer be read): the file is then to be
// left as it is.
func retagData(data []byte, from, to string) (out []byte, changed, broke bool) {
	doc := page.Parse(data)
	had := map[string]bool{}
	for _, p := range doc.Problems() {
		had[p.Code] = true
	}
	ok, err := retagDoc(doc, from, to)
	if err != nil {
		return data, false, true
	}
	if !ok {
		return data, false, false
	}
	nd := doc.Bytes()
	for _, p := range page.Parse(nd).Problems() {
		if !had[p.Code] {
			return data, false, true
		}
	}
	return nd, !bytes.Equal(nd, data), false
}

// retagDoc edits the tags of a page header (a variable for the tests).
var retagDoc = (*page.Doc).ReplaceTag

// tagsFileHas reports whether the tags file has an entry for the tag (a colour,
// views, or only the name).
func (s *Space) tagsFileHas(tag string) (bool, error) {
	doc, err := s.loadTags()
	if err != nil {
		if errors.Is(err, errTagsFile) {
			return false, tagsFileProblem()
		}
		return false, err
	}
	if doc == nil {
		return false, nil
	}
	tags, _ := mapValue(doc.Content[0], "tags")
	found := false
	eachPair(tags, func(k string, _ *yaml.Node, _ int) { found = found || k == tag })
	return found, nil
}

// planTagsInline is the content the tags file gets from edit, for a change that
// writes it as one of its files (see planSpaceInline): what is in the way of
// the file, and a file that cannot be used, are put right first, in
// transactions of their own. data is empty when the file is to go. after is
// called once the file is written.
func (s *Space) planTagsInline(tx *txn, edit func(root *yaml.Node) (bool, error)) (data []byte, changed bool, after func(), err error) {
	data, changed, rep, err := planSettingsEdit(s.root, tagsSettings, s.heal, edit, renderTags)
	if err != nil || !changed {
		return nil, false, nil, err
	}
	kept := ""
	if blocked, err := wayBlocked(s.root, tagsFile); err != nil {
		return nil, false, nil, err
	} else if blocked != "" {
		if kept, err = s.clearWayIn(tx, tagsFile, tagsFile); err != nil {
			return nil, false, nil, err
		}
	}
	if kept == "" && rep != nil && s.heal != nil {
		if kept, err = s.heal.keep(tagsSettings, s.keepIn(tx)); err != nil {
			return nil, false, nil, err
		}
	}
	after = func() {
		if len(data) > 0 {
			s.heal.wroteGood(tagsSettings, data)
		}
		if rep != nil && s.heal != nil {
			s.heal.repaired(tagsSettings, rep, kept)
		}
		s.cfgMu.Lock()
		s.tagCfg = tagCache{}
		s.cfgMu.Unlock()
	}
	return data, true, after, nil
}

// tagsShown is how a tag stands in the tags file after a change.
type tagsShown struct {
	color string
	views int
}

func tagColorOf(entry *yaml.Node) string {
	if c, _ := mapValue(entry, "color"); c != nil && c.Kind == yaml.ScalarNode {
		if v, ok := NormalTagColor(c.Value); ok {
			return v
		}
	}
	return ""
}

// moveTagEntry makes the change to the tags mapping of the file: the entry of
// from takes the name to (to "": it goes). Where to has an entry already the
// two are merged: the colour of to stays, and from's is taken only where to has
// none; the views of to come first, then those of from; any other key of
// from is taken where to has none. More views than a tag may have is a
// *TagViewsFullError, with nothing changed.
func moveTagEntry(root *yaml.Node, from, to string) (changed bool, shown tagsShown, err error) {
	tags, err := tagsNode(root, false)
	if err != nil || tags == nil {
		return false, shown, err
	}
	fromEntry, fromAt, _ := tagEntry(tags, from)
	if fromAt < 0 {
		return false, shown, nil
	}
	if to == "" {
		removeKey(tags, from)
		dropEmptyTag(root, tags, -1)
		return true, shown, nil
	}
	toEntry, toAt, toOdd := tagEntry(tags, to)
	switch {
	case toAt < 0:
		// A plain rename: the entry keeps its place and what is written in it.
		k := tags.Content[fromAt]
		nk := textNode(to)
		nk.HeadComment, nk.LineComment, nk.FootComment = k.HeadComment, k.LineComment, k.FootComment
		tags.Content[fromAt] = nk
		removeKey(tags, from)
		e, _, _ := tagEntry(tags, to)
		return true, tagsShown{tagColorOf(e), len(viewNodes(e))}, nil
	case fromEntry == nil:
		removeKey(tags, from) // nothing written under it: only the name goes
		return true, tagsShown{tagColorOf(toEntry), len(viewNodes(toEntry))}, nil
	case toEntry == nil:
		// The target holds nothing: it takes what the source has.
		if toOdd {
			noteReplaced(root, to)
		}
		tags.Content[toAt+1] = tags.Content[fromAt+1]
		removeKey(tags, from)
		e, _, _ := tagEntry(tags, to)
		return true, tagsShown{tagColorOf(e), len(viewNodes(e))}, nil
	}

	toE := own(tags, toAt+1)
	fromE := own(tags, fromAt+1)
	toViews, fromViews := viewNodes(toE), viewNodes(fromE)
	if len(toViews)+len(fromViews) > MaxViews {
		return false, shown, &TagViewsFullError{}
	}
	if tagColorOf(toE) == "" {
		if c := tagColorOf(fromE); c != "" {
			setKey(toE, "color", textNode(c))
		}
	}
	if len(fromViews) > 0 {
		moved := make([]*yaml.Node, len(fromViews))
		for i, v := range fromViews {
			moved[i] = owned(v)
		}
		cur, vat := mapValue(toE, "views")
		switch {
		case cur != nil && cur.Kind == yaml.SequenceNode:
			seq := own(toE, vat+1)
			_, slots := viewSlots(toE)
			ins := 0
			if len(slots) > 0 {
				ins = slots[len(slots)-1] + 1
			}
			rest := append([]*yaml.Node{}, seq.Content[ins:]...)
			seq.Content = append(append(seq.Content[:ins:ins], moved...), rest...)
		default:
			seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: moved}
			if vat >= 0 {
				noteReplaced(root, to+": views")
				toE.Content[vat+1] = seq
			} else {
				toE.Content = append(toE.Content, textNode("views"), seq)
			}
		}
	}
	for i := 0; i+1 < len(fromE.Content); i += 2 {
		k, ok := keyText(fromE.Content[i])
		if !ok || k == "color" || k == "views" || hasKey(toE, k) {
			continue
		}
		toE.Content = append(toE.Content, fromE.Content[i], fromE.Content[i+1])
	}
	removeKey(tags, from)
	return true, tagsShown{tagColorOf(toE), len(viewNodes(toE))}, nil
}
