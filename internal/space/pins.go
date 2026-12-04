package space

import (
	"errors"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/page"
)

// MaxFolderPins is the most pages a folder has pinned, the same as the most
// views it has.
const MaxFolderPins = MaxViews

// maxPinsRead is the most pinned ids read from one folder's entry. A person
// who edits the file by hand may write more than MaxFolderPins; the extra ones
// cost no more than this to read, and the next write of the folder drops them.
const maxPinsRead = 100

// A folder's pins are the pages its editors chose to show first, kept in
// space.yml under the folder's entry, in block style so that an outside edit
// merges line by line:
//
//	folders:
//	  Copy:
//	    pins:
//	      - K3F9AB12CD
//	      - M1X2Y3Z4A5
//
// A pin is the page's id, so a page renamed within the folder keeps it. It
// counts only while the page is in that folder: a page moved out stops being
// pinned and one that comes back (or is restored from the recycle bin) is
// pinned again, until a write of the folder's pins drops the stale id. The
// entry moves with the folder (rebind) and goes with it (forgetFolders), so
// nothing here handles a folder move. An entry of the list that is not an id
// (a mapping is reserved for pinning a subfolder later) is skipped on read and
// kept on write.

// PinList is the pages pinned in a folder, in order, with the rev they are
// changed from: a digest of the ids, so that any change to them, by the server
// or by hand, is a new rev.
type PinList struct {
	Pins []string
	Rev  string
}

func newPinList(ids []string) PinList {
	if ids == nil {
		ids = []string{}
	}
	return PinList{Pins: ids, Rev: page.Rev([]byte(strings.Join(ids, "\n")))}
}

// PinsConflictError means the pins are not as the request thought: another
// change came first. Current is how they are now.
type PinsConflictError struct{ Current PinList }

func (e *PinsConflictError) Error() string { return "the pins were changed by someone else" }

// PinLimitError means the folder has as many pins as it may.
type PinLimitError struct{ Max int }

func (e *PinLimitError) Error() string {
	return fmt.Sprintf("a folder has at most %d pinned pages", e.Max)
}

type pinKey struct{ folder, id string }

// pinsOf reads the pinned ids of the folders of a settings document, by
// folder: the entries that are page ids, repeats counted once at their first
// place. An entry written twice counts as its last writing.
func pinsOf(doc *yaml.Node) (map[string][]string, map[pinKey]struct{}) {
	if doc == nil || len(doc.Content) == 0 {
		return nil, nil
	}
	folders, _ := mapValue(doc.Content[0], "folders")
	if folders == nil || folders.Kind != yaml.MappingNode {
		return nil, nil
	}
	out := map[string][]string{}
	var r reading
	eachPair(folders, func(k string, entry *yaml.Node, _ int) {
		key := bindingKey(k)
		delete(out, key)
		n, _ := r.value(entry, "pins")
		if ids, _ := idsIn(n, maxPinsRead); len(ids) > 0 {
			out[key] = ids
		}
	})
	if len(out) == 0 {
		return nil, nil
	}
	set := map[pinKey]struct{}{}
	for f, ids := range out {
		for _, id := range ids {
			set[pinKey{f, id}] = struct{}{}
		}
	}
	return out, set
}

// idsIn lists the page ids of a sequence node, the first max of them, each
// once. A single id written as text is a list of one.
func idsIn(n *yaml.Node, max int) (ids []string, over bool) {
	n = deref(n)
	if n == nil {
		return nil, false
	}
	var items []*yaml.Node
	switch n.Kind {
	case yaml.SequenceNode:
		items = n.Content
	case yaml.ScalarNode:
		items = []*yaml.Node{n}
	}
	seen := map[string]bool{}
	for _, it := range items {
		id, ok := pinID(it)
		if !ok || seen[id] {
			continue
		}
		if len(ids) == max {
			return ids, true
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, false
}

// pinID is the page id an element of a pins list is, if it is one.
func pinID(n *yaml.Node) (string, bool) {
	n = deref(n)
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return "", false
	}
	id := strings.TrimSpace(n.Value)
	return id, page.ValidID(id)
}

// IsPinned reports whether the page is pinned in folder, which is the folder
// it is in: a pin of a page that moved out does not count. It reads the
// settings as cached, so a listing asks it for every row at the cost of a map
// lookup.
func (s *Space) IsPinned(folder, id string) bool {
	if s.evicted {
		return false
	}
	_, ok := s.config().pinned[pinKey{bindingKey(folder), id}]
	return ok
}

// PinResolver answers IsPinned for a whole listing from one read of the
// settings.
type PinResolver struct{ set map[pinKey]struct{} }

// PinResolver reads the settings once for a whole listing.
func (s *Space) PinResolver() PinResolver {
	if s.evicted {
		return PinResolver{}
	}
	return PinResolver{s.config().pinned}
}

// Pinned reports whether the page, which is in folder, is pinned there.
func (r PinResolver) Pinned(folder, id string) bool {
	if len(r.set) == 0 {
		return false
	}
	_, ok := r.set[pinKey{bindingKey(folder), id}]
	return ok
}

// PinnedPages returns the pages pinned in a folder, in order, and the rev of
// their ids. It does no file read: the ids are in the cached settings and the
// summaries come from one index query of at most MaxFolderPins ids (more only
// when a person wrote more by hand).
func (s *Space) PinnedPages(folder string) ([]index.Summary, string, error) {
	if s.evicted {
		return nil, newPinList(nil).Rev, nil
	}
	folder = bindingKey(folder)
	ids := s.config().pins[folder]
	if len(ids) == 0 {
		return nil, newPinList(nil).Rev, nil
	}
	sums, err := s.idx.Pinned(folder, ids)
	if err != nil {
		return nil, "", err
	}
	got := make([]string, len(sums))
	for i, sm := range sums {
		got[i] = sm.ID
	}
	return sums, newPinList(got).Rev, nil
}

// FolderPins returns the ids of the pages pinned in a folder, in order, and
// their rev.
func (s *Space) FolderPins(folder string) ([]string, string) {
	sums, rev, err := s.PinnedPages(folder)
	if err != nil {
		return nil, rev
	}
	ids := make([]string, len(sums))
	for i, sm := range sums {
		ids[i] = sm.ID
	}
	return ids, rev
}

// PinPage pins a page of a folder: at the end, or ahead of the pinned page
// before. A page that is pinned stays where it is unless before is given, so
// repeating the call changes nothing. The page must be in the folder, and the
// folder must have room.
func (s *Space) PinPage(by Author, folder, id, before string) (PinList, error) {
	if err := checkRel(folder); err != nil {
		return PinList{}, err
	}
	if !page.ValidID(id) || (before != "" && !page.ValidID(before)) {
		return PinList{}, invalidf("That is not a page id.")
	}
	return s.editPins(by, folder, func(cur []string, here func(string) bool) ([]string, error) {
		if !here(id) {
			return nil, invalidf("The page is not in this folder, so it cannot be pinned here.")
		}
		pos := -1
		for i, p := range cur {
			if p == id {
				pos = i
			}
		}
		if before == "" || before == id {
			if pos >= 0 {
				return cur, nil
			}
			if len(cur) >= MaxFolderPins {
				return nil, &PinLimitError{Max: MaxFolderPins}
			}
			return append(append([]string(nil), cur...), id), nil
		}
		rest := make([]string, 0, len(cur)+1)
		at := -1
		for _, p := range cur {
			if p == id {
				continue
			}
			if p == before {
				at = len(rest)
			}
			rest = append(rest, p)
		}
		if at < 0 {
			return nil, invalidf("The page to pin it before is not pinned in this folder.")
		}
		if pos < 0 && len(cur) >= MaxFolderPins {
			return nil, &PinLimitError{Max: MaxFolderPins}
		}
		return append(rest[:at], append([]string{id}, rest[at:]...)...), nil
	})
}

// UnpinPage takes a page off the folder's pins. A page that is not pinned is
// not an error.
func (s *Space) UnpinPage(by Author, folder, id string) (PinList, error) {
	if err := checkRel(folder); err != nil {
		return PinList{}, err
	}
	if !page.ValidID(id) {
		return PinList{}, invalidf("That is not a page id.")
	}
	return s.editPins(by, folder, func(cur []string, _ func(string) bool) ([]string, error) {
		out := make([]string, 0, len(cur))
		for _, p := range cur {
			if p != id {
				out = append(out, p)
			}
		}
		return out, nil
	})
}

// OrderPins puts the pinned pages of a folder in the order of ids, which must
// be exactly the pages pinned now. baseRev is the rev of the pins the request
// was made from; when they are not as that says nothing is written and the
// answer is a *PinsConflictError.
func (s *Space) OrderPins(by Author, folder, baseRev string, ids []string) (PinList, error) {
	if err := checkRel(folder); err != nil {
		return PinList{}, err
	}
	return s.editPins(by, folder, func(cur []string, _ func(string) bool) ([]string, error) {
		if now := newPinList(cur); now.Rev != baseRev {
			return nil, &PinsConflictError{now}
		}
		if len(ids) != len(cur) {
			return nil, invalidf("The order must name each of the %d pinned pages once.", len(cur))
		}
		want := make(map[string]bool, len(cur))
		for _, p := range cur {
			want[p] = true
		}
		for _, id := range ids {
			if !want[id] {
				return nil, invalidf("The order must name each pinned page once.")
			}
			delete(want, id)
		}
		return append([]string(nil), ids...), nil
	})
}

// editPins is one change of a folder's pins. op gets the pages pinned now (in
// the folder, in order) and says what they are to be; here says whether a page
// is in the folder. Pins of pages that are gone or elsewhere are dropped from
// the file whenever it is written. Nothing is written when op leaves the pins
// as they were.
func (s *Space) editPins(by Author, folder string, op func(cur []string, here func(id string) bool) ([]string, error)) (PinList, error) {
	if s.evicted {
		return PinList{}, unavailable(nil, "the space has no files here right now")
	}
	// What was edited outside PetalBook counts too.
	s.resyncNow()
	return mutate(s, by, func(tx *txn) (PinList, error) {
		canon, existed, err := s.resolveFolder(folder)
		if errors.Is(err, ErrExists) || (err == nil && !existed) {
			return PinList{}, ErrNoFolder
		}
		if err != nil {
			return PinList{}, err
		}
		key := bindingKey(canon)
		raw := s.config().pins[key]
		cur := raw
		if len(raw) > 0 {
			sums, err := s.idx.Pinned(key, raw)
			if err != nil {
				return PinList{}, err
			}
			cur = make([]string, len(sums))
			for i, sm := range sums {
				cur[i] = sm.ID
			}
		}
		here := func(id string) bool {
			m, err := s.idx.Pinned(key, []string{id})
			return err == nil && len(m) == 1
		}
		next, err := op(cur, here)
		if err != nil {
			return PinList{}, err
		}
		out := newPinList(next)
		if equalIDs(next, cur) {
			return out, nil
		}
		err = s.editSpaceFile(tx, func(root *yaml.Node) (bool, error) { return setPins(root, key, next) })
		return out, err
	})
}

func equalIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// setPins makes the pins of a folder's entry be ids, in that order. Elements
// of the list that are not page ids stay, after the ids; ids that are not in
// ids go, repeats too. Other keys of the entry stay as they are.
func setPins(root *yaml.Node, folder string, ids []string) (bool, error) {
	set := len(ids) > 0
	folders, err := foldersNode(root, set)
	if err != nil || folders == nil {
		return false, err
	}
	i := entryAt(folders, folder)
	if i < 0 {
		if !set {
			return false, nil
		}
		e := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setKey(e, "pins", pinsNode(ids, nil))
		folders.Content = append(folders.Content, textNode(folder), e)
		return true, nil
	}
	e := deref(folders.Content[i+1])
	if e == nil || e.Kind != yaml.MappingNode {
		if !set {
			return false, nil
		}
		if e != nil && !(e.Kind == yaml.ScalarNode && (e.Tag == "!!null" || e.Value == "")) {
			noteReplaced(root, folder)
		}
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		setKey(n, "pins", pinsNode(ids, nil))
		folders.Content[i+1] = n
		return true, nil
	}
	mine := own(folders, i+1)
	cur, _ := mapValue(mine, "pins")
	var old *yaml.Node
	if cur != nil && cur.Kind == yaml.SequenceNode {
		old = cur
	}
	node := pinsNode(ids, old)
	if len(node.Content) == 0 {
		removeKey(mine, "pins")
		if emptied(folders.Content[i+1]) {
			dropEmpty(root, folders, i)
		}
		return true, nil
	}
	setKey(mine, "pins", node)
	return true, nil
}

// pinsNode is the list of ids as a block sequence. Where old has the id
// already its node is reused (a comment on its line stays); the elements of
// old that are not ids are put after the ids.
func pinsNode(ids []string, old *yaml.Node) *yaml.Node {
	seq := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	var oddOnes []*yaml.Node
	have := map[string]*yaml.Node{}
	if old != nil {
		seq.HeadComment, seq.LineComment, seq.FootComment = old.HeadComment, old.LineComment, old.FootComment
		for _, it := range old.Content {
			if id, ok := pinID(it); ok {
				if _, seen := have[id]; !seen {
					have[id] = it
				}
			} else {
				oddOnes = append(oddOnes, it)
			}
		}
	}
	for _, id := range ids {
		if n := have[id]; n != nil {
			seq.Content = append(seq.Content, n)
		} else {
			seq.Content = append(seq.Content, textNode(id))
		}
	}
	seq.Content = append(seq.Content, oddOnes...)
	return seq
}
