// Package welcomepages carries the built-in welcome pages in the binary: one folder for each language of the
// registry that has content (en-US, zh-CN, zh-TW), ten pages in each. They are the pages the site's console can make a
// welcome template of in one step (Core's docs/api.md, "Welcome pages").
//
// The copies are kept in step by hand with Core's welcome/ directory (see README.md here).
package welcomepages

import (
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
)

// Pages is the embedded set. The directories are named, not their files: names with spaces and
// non-ASCII letters are embedded that way.
//
//go:embed en-US zh-CN zh-TW
var Pages embed.FS

// Languages are the language folders, in the order the pages are written.
var Languages = []string{"en-US", "zh-CN", "zh-TW"}

// Items reads every page of every language folder as an item to import: the page keeps the id its file
// has (the links between the pages name those ids), and lies in its language's folder.
func Items() ([]space.ImportPage, error) {
	return ItemsOf(Pages, Languages)
}

// ItemsOf is Items for any file system with a folder for each language.
func ItemsOf(fsys fs.FS, langs []string) ([]space.ImportPage, error) {
	var items []space.ImportPage
	for _, lang := range langs {
		names, err := fs.Glob(fsys, lang+"/*.md")
		if err != nil {
			return nil, err
		}
		slices.Sort(names)
		for _, name := range names {
			data, err := fs.ReadFile(fsys, name)
			if err != nil {
				return nil, err
			}
			doc := page.Parse(data)
			meta := doc.Meta()
			id := meta.ID()
			if !page.ValidID(id) {
				return nil, fmt.Errorf("welcome page %s has no valid id", name)
			}
			var kept page.Meta
			for _, f := range meta {
				if f.Key != "id" {
					kept = append(kept, f)
				}
			}
			if !strings.HasPrefix(name, lang+"/") {
				return nil, fmt.Errorf("welcome page %s is outside %s", name, lang)
			}
			items = append(items, space.ImportPage{ID: id, Folder: lang, Meta: kept, Body: doc.Body})
		}
	}
	return items, nil
}
