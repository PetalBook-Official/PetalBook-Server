package spaces

import (
	"context"
	"encoding/json"
	stdhtml "html"
	"maps"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/html"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/lowprio"
	"petalbook.app/server/internal/store"
)

// The files of drafts in the administration's export. An export holds the drafts of the
// person who makes it and nobody else's, and so it leaves out the attachments that only
// another person's draft refers to: a file uploaded into a draft is in assets/ (or in the
// attachment repository, or the bucket) before the page is saved.
//
// Left out is only what is known to be such a file. One whose name is in a saved page, a
// template, a setting or the maker's own draft, however it is written there, is exported,
// and so is one that nothing names (an old upload); and when the pages cannot be read,
// everything is.

// draftText is a draft as far as the files it refers to matter.
type draftText struct {
	own        bool // of the person who makes the export
	meta, body string
}

// withheld are the files an export leaves out, by index.RefKey of their path from the root
// of the space.
type withheld map[string]bool

func (w withheld) has(rel string) bool { return len(w) > 0 && w[index.RefKey(rel)] }

func withheldOf(rels []string) withheld {
	w := withheld{}
	for _, rel := range rels {
		w[index.RefKey(rel)] = true
	}
	return w
}

// filesOfOthers are the files under assets/ that drafts of others refer to and no draft of
// the maker's names, by key. Whether a page does is not known here.
func filesOfOthers(drafts []draftText) []string {
	others := withheld{}
	for _, d := range drafts {
		if d.own {
			continue
		}
		shown, values := shownFiles(d)
		for key := range shown {
			others[key] = true
		}
		// AssetRefs reads generously, as suits a file that is to be kept: of "assets/p/a b.png"
		// it gives "assets/p/a" too, which may be a file of its own that nothing refers to.
		for _, rel := range index.AssetRefs(values+"\n"+markdownEscape.ReplaceAllString(d.body, "$1"), "", "") {
			if key := index.RefKey(rel); !beginsOther(key, shown) {
				others[key] = true
			}
		}
	}
	names := namesOf(others)
	for _, d := range drafts {
		if d.own {
			names.drop(others, d.meta+"\n"+d.body)
		}
	}
	out := make([]string, 0, len(others))
	for key := range others {
		out = append(out, key)
	}
	return out
}

// shownFiles are the files under assets/ a draft refers to as a reader of it would find them:
// the links and pictures of the body, the addresses in its HTML and the properties. values
// are the texts among the properties, one a line.
func shownFiles(d draftText) (shown withheld, values string) {
	shown = withheld{}
	add := func(address string) {
		for _, rel := range index.AssetRefs("", strings.TrimSpace(address), "") {
			shown[index.RefKey(rel)] = true
		}
	}
	var meta page.Meta
	if json.Unmarshal([]byte(d.meta), &meta) == nil {
		if rel := publish.CoverRel(meta); rel != "" {
			shown[index.RefKey(rel)] = true
		}
	}
	for _, rel := range publish.Body(d.body, publish.Options{AssetURL: func(string) (string, bool) { return "x", true }}).Assets {
		shown[index.RefKey(markdownEscape.ReplaceAllString(rel, "$1"))] = true
	}
	for z := html.NewTokenizer(strings.NewReader(d.body)); z.Next() != html.ErrorToken; {
		for _, a := range z.Token().Attr {
			add(a.Val)
		}
	}
	var props any
	if json.Unmarshal([]byte(d.meta), &props) != nil {
		return shown, d.meta
	}
	var all strings.Builder
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			add(v)
			all.WriteString(v + "\n")
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for _, e := range v {
				walk(e)
			}
		}
	}
	walk(props)
	return shown, all.String()
}

// beginsOther says whether key is only the beginning of one of the names, and none of them.
func beginsOther(key string, names withheld) bool {
	if names[key] {
		return false
	}
	for name := range names {
		if strings.HasPrefix(name, key) {
			return true
		}
	}
	return false
}

// fileNames are the names (without their folders) of the files that are looked for in texts,
// each in the forms plain and spelled give it.
type fileNames map[string][2]string

func namesOf(files withheld) fileNames {
	n := fileNames{}
	for key := range files {
		base := path.Base(key)
		n[key] = [2]string{plain(base), spelled(base)}
	}
	return n
}

// drop takes those out of files whose name is in the text, wherever and however it is
// written: as part of another word too, for a file wrongly exported is what an export always
// held, and one wrongly left out is lost to who relies on it.
func (n fileNames) drop(files withheld, text string) {
	if len(files) == 0 {
		return
	}
	asIs, undone := plain(text), spelled(text)
	for key := range files {
		if name := n[key]; strings.Contains(asIs, name[0]) || strings.Contains(undone, name[1]) {
			delete(files, key)
		}
	}
}

// plain is text as names are compared, without what a line may be folded at.
func plain(text string) string {
	return index.RefKey(strings.Map(func(r rune) rune {
		if r == '\\' || unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text))
}

var (
	codeEscape     = regexp.MustCompile(`\\(?:x[0-9a-fA-F]{2}|u[0-9a-fA-F]{4}|U[0-9a-fA-F]{8})`)
	markdownEscape = regexp.MustCompile(`\\([[:punct:]])`)
	percentEscape  = regexp.MustCompile(`(?:%[0-9a-fA-F]{2})+`)
)

// spelled is plain of the text with the ways to write a character otherwise undone: the
// escapes of JSON and YAML, of HTML, and of addresses.
func spelled(text string) string {
	if strings.Contains(text, `\`) {
		text = codeEscape.ReplaceAllStringFunc(text, func(s string) string {
			n, _ := strconv.ParseUint(s[2:], 16, 32)
			return string(rune(n))
		})
	}
	text = stdhtml.UnescapeString(text)
	if strings.Contains(text, "%") {
		text = percentEscape.ReplaceAllStringFunc(text, func(s string) string {
			if dec, err := url.PathUnescape(s); err == nil {
				return dec
			}
			return s
		})
	}
	return plain(text)
}

// withhold are those of the files (filesOfOthers) that nothing in the commit names, which is
// what the export leaves out. The index of the space, when it is open, is asked first: most
// files of a draft are of the saved page too, and then no page is read. What it does not know
// a page to refer to is looked for in the texts of the commit, for the index keeps what the
// body and the cover refer to and not, say, the other properties. They are read from the
// repository, so nobody who writes waits for it. Without a commit, or when it cannot be read,
// nothing says that a file is of a saved page, and all of them are left out.
func (m *Manager) withhold(ctx context.Context, sp *space.Space, repo *gitstore.Repo, commit string, files []string, pace *lowprio.Pacer) (withheld, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if commit == "" {
		return withheldOf(files), nil
	}
	if sp != nil {
		var unused []string
		err := sp.WhileUnused(ctx, files, nil, func(un []string) error {
			unused = append(unused, un...)
			return nil
		})
		if err == nil {
			files = unused
		} else {
			m.log.Info("the index cannot say which attachments pages refer to: an export asks the pages alone", "error", err)
		}
	}
	w := withheldOf(files)
	if err := dropNamed(ctx, repo, commit, w, pace); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		m.log.Warn("an export could not read which attachments the pages refer to, and leaves out those that unsaved texts of others name", "files", len(files), "error", err)
		return withheldOf(files), nil
	}
	return w, nil
}

// withholdLater adds to out the files that drafts of others refer to by now and did not when
// asked was found.
func (m *Manager) withholdLater(ctx context.Context, sp *space.Space, repo *gitstore.Repo, commit string, drafts []store.Draft, own func(userID string) bool, asked []string, out withheld, pace *lowprio.Pacer) (withheld, error) {
	texts := make([]draftText, len(drafts))
	for i, d := range drafts {
		texts[i] = draftText{own: own(d.UserID), meta: d.Meta, body: d.Body}
	}
	known := withheldOf(asked)
	var files []string
	for _, rel := range filesOfOthers(texts) {
		if !known.has(rel) {
			files = append(files, rel)
		}
	}
	later, err := m.withhold(ctx, sp, repo, commit, files, pace)
	if err != nil {
		return nil, err
	}
	all := withheld{}
	maps.Copy(all, out)
	maps.Copy(all, later)
	return all, nil
}

// How many files of a commit, and how much of them, are held in memory while they are read
// (one that is larger is read alone). The work rests after each lot, for two seconds more
// while the machine is busy: small lots would make a large space wait for the rests alone.
const (
	pagesAtOnce     = 1024
	pageBytesAtOnce = 8 << 20
)

// dropNamed takes those out of w that a page, a template or a setting of the commit names.
// It reads each once, and none when w is empty.
func dropNamed(ctx context.Context, repo *gitstore.Repo, commit string, w withheld, pace *lowprio.Pacer) error {
	if len(w) == 0 {
		return nil
	}
	tree, err := repo.ListTree(ctx, commit)
	if err != nil {
		return err
	}
	var texts []string
	for _, e := range tree {
		if e.Type == "blob" && e.Mode != "120000" && mayNameFiles(e.Path) {
			texts = append(texts, e.ID)
		}
	}
	sizes, err := repo.BlobSizes(ctx, texts)
	if err != nil {
		return err
	}
	names := namesOf(w)
	for len(texts) > 0 && len(w) > 0 {
		if pace != nil {
			if err := pace.Wait(ctx); err != nil {
				return err
			}
		}
		n, bytes := 1, sizes[texts[0]]
		for n < min(pagesAtOnce, len(texts)) && bytes+sizes[texts[n]] <= pageBytesAtOnce {
			bytes += sizes[texts[n]]
			n++
		}
		data, err := repo.ReadBlobsByID(ctx, texts[:n])
		if err != nil {
			return err
		}
		for _, id := range texts[:n] {
			names.drop(w, string(data[id]))
		}
		texts = texts[n:]
	}
	return nil
}

// mayNameFiles: the pages, and what is in .petalbook/ (templates, types, settings) but for
// the pictures there. What is in assets/ is no page, whatever it is called.
func mayNameFiles(rel string) bool {
	ext := strings.ToLower(path.Ext(rel))
	if strings.HasPrefix(rel, ".petalbook/") {
		switch ext {
		case ".png", ".webp", ".jpg", ".jpeg", ".gif":
			return false
		}
		return true
	}
	return ext == ".md" && !strings.HasPrefix(rel, space.AssetsDir+"/")
}
