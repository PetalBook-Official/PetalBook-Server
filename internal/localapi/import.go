package localapi

import (
	"errors"
	"io"
	"net/http"
	"path"
	"time"

	"petalbook.app/server/internal/importer"
	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
)

// importMarkdown brings one Markdown file or a zip of them into the space
// (docs/api.md, "Import"). Reading and deciding is the importer's; creating
// the pages is one change of the space.
func (h *Handlers) ImportMarkdown(c *Call) {
	folder := c.R.URL.Query().Get("folder")
	if err := space.ValidFolder(folder); err != nil {
		h.fail(c.W, err)
		return
	}
	if err := space.ValidNewFolder(folder); err != nil {
		h.fail(c.W, err)
		return
	}
	// One import at a time: each holds its file and what it unpacks in memory.
	select {
	case h.importing <- struct{}{}:
		defer func() { <-h.importing }()
	case <-c.R.Context().Done():
		return
	}
	max := h.opt.MaxImport
	rc := http.NewResponseController(c.W)
	_ = rc.SetReadDeadline(time.Now().Add(uploadTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(2 * uploadTimeout))
	data, err := io.ReadAll(http.MaxBytesReader(c.W, c.R.Body, max))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteError(c.W, http.StatusRequestEntityTooLarge, "invalid", "The file is larger than "+SizeText(max)+", the most this server imports at once.")
		} else {
			WriteError(c.W, http.StatusBadRequest, "invalid", "Could not read the file.")
		}
		return
	}
	if len(data) == 0 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "The file is empty.")
		return
	}
	var plan *importer.Plan
	if importer.IsZip(data) {
		plan, err = importer.Zip(data, importer.Options{MaxPage: h.opt.MaxBody, MaxAsset: h.opt.MaxUpload, MaxTotal: 4 * max,
			ValidFolder: func(rel string) error { return space.ValidNewFolder(path.Join(folder, rel)) }})
	} else {
		plan, err = importer.Single(c.R.URL.Query().Get("name"), data, h.opt.MaxBody)
	}
	if err != nil {
		var ie *importer.Error
		if errors.As(err, &ie) {
			WriteError(c.W, http.StatusBadRequest, "invalid", ie.Msg)
			return
		}
		h.fail(c.W, err)
		return
	}
	// Every file the import would write is judged before the first is: the
	// refusal names the first that is over the limit and nothing is written.
	if limit := h.host.FileLimit(c); limit > 0 {
		for _, p := range plan.Pages {
			if n := PageFileSize(p.Meta, p.Body); n > limit {
				TooLarge(c.W, limit, n, importName(p.Source, p.Meta))
				return
			}
			for _, a := range p.Assets {
				if n := int64(len(a.Data)); n > limit {
					TooLarge(c.W, limit, n, a.Name)
					return
				}
			}
		}
	}
	items := make([]space.ImportPage, len(plan.Pages))
	for i, p := range plan.Pages {
		it := space.ImportPage{Folder: p.Folder, Meta: p.Meta, Body: p.Body}
		for _, a := range p.Assets {
			it.Assets = append(it.Assets, space.ImportAsset{Token: a.Token, Name: a.Name, Data: a.Data})
		}
		items[i] = it
	}
	extra := int64(len(data))
	var planned int64
	for _, it := range items {
		planned += int64(len(it.Body))
		for _, a := range it.Assets {
			planned += int64(len(a.Data))
		}
	}
	if planned > extra {
		extra = planned
	}
	if err := h.host.Room(c, extra); err != nil {
		h.fail(c.W, err)
		return
	}
	pages, files, err := c.Space.Space.Import(h.host.Author(c), folder, items)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	skipped := plan.Skipped
	if skipped == nil {
		skipped = []importer.Skipped{}
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Pages       int                `json:"pages"`
		Files       int                `json:"files"`
		Skipped     []importer.Skipped `json:"skipped"`
		SkippedMore int                `json:"skippedMore,omitempty"`
	}{pages, files, skipped, plan.SkippedMore})
}

// importName is how a page of an import is called in a refusal: the path it
// came from, else its title.
func importName(source string, meta page.Meta) string {
	if source != "" {
		return source
	}
	return meta.Title()
}

// pageFileSize is the size of the file of a page with this header and body.
func PageFileSize(meta page.Meta, body string) int64 {
	doc := page.Parse(nil)
	if err := doc.SetMeta(meta); err != nil {
		return int64(len(body))
	}
	doc.SetBody(body)
	return int64(len(doc.Bytes()))
}
