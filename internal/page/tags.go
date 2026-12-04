package page

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"

	"petalbook.app/server/internal/yamlfile"
)

// ReplaceTag gives the tag from of a page header the name to, and reports
// whether the header changed. An empty to removes the tag. Tags are compared
// as Tags returns them: trimmed and otherwise byte for byte.
//
// A single text value is one tag, so it becomes to, or the key goes. In a
// list the matching elements change in place, to is kept once (where it first
// stands), elements that are not text stay, and a list left empty removes the
// key. The header is returned as a copy; m is not changed.
func ReplaceTag(m Meta, from, to string) (Meta, bool) {
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	i := m.Index("tags")
	if i < 0 || from == "" || from == to {
		return m, false
	}
	switch v := m[i].Value.(type) {
	case string:
		if strings.TrimSpace(v) != from {
			return m, false
		}
		out := m.Clone()
		if to == "" {
			return append(out[:i], out[i+1:]...), true
		}
		out[i].Value = to
		return out, true
	case []any:
		found := false
		for _, e := range v {
			if s, ok := e.(string); ok && strings.TrimSpace(s) == from {
				found = true
				break
			}
		}
		if !found {
			return m, false
		}
		list := make([]any, 0, len(v))
		haveTo := false
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				list = append(list, cloneValue(e))
				continue
			}
			t := strings.TrimSpace(s)
			switch {
			case t == from:
				if to == "" || haveTo {
					continue
				}
				haveTo = true
				list = append(list, to)
			case to != "" && t == to:
				if haveTo {
					continue
				}
				haveTo = true
				list = append(list, e)
			default:
				list = append(list, e)
			}
		}
		out := m.Clone()
		if len(list) == 0 {
			return append(out[:i], out[i+1:]...), true
		}
		out[i].Value = list
		return out, true
	}
	return m, false
}

// ReplaceTag makes the change of the function ReplaceTag to the file itself,
// and reports whether it changed anything. The tags value is edited where it
// is written: only the elements that are the tag change (or go), keeping
// their comments and an anchor on them; the other elements stay as they are
// written (a number stays a number), and so do the comments and anchor of the
// list. Only the lines of the tags field are written again; every other byte
// of the file stays. Where those lines cannot be told apart from the rest
// (a header written as one {…} mapping, say), the whole header is written
// again from its nodes, as SetMeta does, with every comment kept.
//
// An encoding failure is returned and leaves the document as it was.
func (d *Doc) ReplaceTag(from, to string) (bool, error) {
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if !d.present || d.root == nil || from == "" || from == to {
		return false, nil
	}
	ki := -1
	for i := 0; i+1 < len(d.root.Content); i += 2 {
		if d.root.Content[i].Value == "tags" {
			ki = i
			break
		}
	}
	if ki < 0 {
		return false, nil
	}
	if _, ok := ReplaceTag(d.Meta(), from, to); !ok {
		return false, nil
	}
	// The change is made to a copy, so the document stays as it was until
	// the new header is in hand; an alias in the copy names the copy of its
	// anchor.
	root := yamlfile.Clone(d.root)
	key, val := root.Content[ki], root.Content[ki+1]
	if val.Kind == yaml.AliasNode {
		// The value is another field's: that field keeps it, this one gets
		// its own copy to change.
		target := val.Alias
		for target != nil && target.Kind == yaml.AliasNode {
			target = target.Alias
		}
		if target == nil {
			return false, nil
		}
		val = yamlfile.Clone(target)
		val.Anchor = ""
		root.Content[ki+1] = val
	}
	remove := retagNode(val, from, to)
	if remove {
		// A comment written above the field stays, above what follows it.
		if key.HeadComment != "" && ki+2 < len(root.Content) {
			next := root.Content[ki+2]
			next.HeadComment = strings.TrimSuffix(key.HeadComment+"\n"+next.HeadComment, "\n")
		}
		root.Content = append(root.Content[:ki:ki], root.Content[ki+2:]...)
	}

	text, ok := d.spliceTags(root, ki, key, val, remove)
	if !ok {
		var err error
		if text, err = encodeHeader(root); err != nil {
			return false, fmt.Errorf("cannot write the header: %w", err)
		}
	}
	nroot, perr := parseHeader(text)
	if perr != nil {
		// What the file would have instead of a header: the caller sees the
		// problem when it reads the file back, as it would for SetMeta.
		d.text, d.root, d.perr = text, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, perr
		return true, nil
	}
	d.text, d.root = text, nroot
	return true, nil
}

// retagNode makes the change to the tags value n (a copy, changed in place),
// and reports whether the field is to go: its one tag was removed, or its
// list left empty.
func retagNode(n *yaml.Node, from, to string) (remove bool) {
	isTag := func(c *yaml.Node, key string) (string, bool) {
		s, ok := nodeValue(key, c, 0).(string)
		return strings.TrimSpace(s), ok
	}
	renamed := func(was *yaml.Node) *yaml.Node {
		nn := valueNode("tags", to)
		nn.HeadComment, nn.LineComment, nn.FootComment = was.HeadComment, was.LineComment, was.FootComment
		if was.Kind != yaml.AliasNode {
			nn.Anchor = was.Anchor
		}
		*was = *nn
		return was
	}
	switch n.Kind {
	case yaml.ScalarNode:
		if s, ok := isTag(n, "tags"); ok && s == from {
			if to == "" {
				return true
			}
			renamed(n)
		}
		return false
	case yaml.SequenceNode:
		out := n.Content[:0:0]
		haveTo := false
		for _, c := range n.Content {
			s, ok := isTag(c, "id")
			switch {
			case ok && s == from:
				if to == "" || haveTo {
					continue
				}
				haveTo = true
				out = append(out, renamed(c))
			case ok && to != "" && s == to:
				if haveTo {
					continue
				}
				haveTo = true
				out = append(out, c)
			default:
				out = append(out, c)
			}
		}
		n.Content = out
		return len(out) == 0
	}
	return false
}

// spliceTags is the header text with the lines of the tags field (key ki of
// the header as it is) written again from key and val, or taken out when
// remove is true. changed is the whole header as changed; ok is false when those lines cannot be told apart from the
// rest, or the text would not read as the changed header.
func (d *Doc) spliceTags(changed *yaml.Node, ki int, key, val *yaml.Node, remove bool) (string, bool) {
	old := d.root.Content[ki]
	if d.root.Style&yaml.FlowStyle != 0 || old.Kind != yaml.ScalarNode || old.Column != 1 || old.Line < 1 {
		return "", false
	}
	lines := strings.SplitAfter(d.text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	start := old.Line - 1
	end := len(lines) // exclusive
	if ki+2 < len(d.root.Content) {
		next := d.root.Content[ki+2]
		if next.Line-1 <= start || next.Line-1 > len(lines) {
			return "", false
		}
		end = next.Line - 1
	}
	// Blank lines and comments after the value belong to what follows.
	for end > start+1 {
		l := strings.TrimSpace(lines[end-1])
		if l != "" && !strings.HasPrefix(l, "#") {
			break
		}
		end--
	}
	if start >= len(lines) || end > len(lines) {
		return "", false
	}
	frag := ""
	if !remove {
		k := *key
		k.HeadComment = "" // written on the lines before, which stay
		f, err := encodeHeader(&yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{&k, val}})
		if err != nil {
			return "", false
		}
		frag = f
	}
	text := strings.Join(lines[:start], "") + frag + strings.Join(lines[end:], "")
	// The spliced text must read as the changed header does: the same
	// values, comments and anchors, as the writer would put them.
	got, perr := parseHeader(text)
	if perr != nil {
		return "", false
	}
	a, err := encodeHeader(got)
	if err != nil {
		return "", false
	}
	b, err := encodeHeader(changed)
	if err != nil || a != b {
		return "", false
	}
	return text, true
}
