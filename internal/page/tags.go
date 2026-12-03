package page

import "strings"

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
