package localapi

import (
	"encoding/json"
	"net/http"
	"strconv"

	"petalbook.app/server/internal/index"
	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
)

// The resources as the API shows them (docs/api.md), shared by both hosts so
// that each answers the same JSON.

// PageResp is a page.
type PageResp struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Folder  string    `json:"folder"`
	Rev     string    `json:"rev"`
	Updated string    `json:"updated"`
	Meta    page.Meta `json:"meta"`
	Header  string    `json:"header"`
	Body    string    `json:"body"`
	// EffectiveType is the type the page has: its header's, else its folder's.
	EffectiveType string `json:"effectiveType"`
	// PartialProps are the keys of meta that a listing holds only in part
	// (the same list as the summary's); left out when there are none.
	PartialProps []string `json:"partialProps,omitempty"`
	// TextRev is in the answer to a save and a commit only: the rev the text
	// that was sent stands for, before the link rewrites the save made
	// (docs/api.md, "Typing during a save"). Equal to Rev when there were none.
	TextRev string `json:"textRev,omitempty"`
}

// ToSaved is ToPage for the answer to a save or a commit, with textRev. A save
// that wrote nothing (the draft was the file already) rewrote nothing either.
func ToSaved(p *space.Page) PageResp {
	r := ToPage(p)
	r.TextRev = p.TextRev
	if r.TextRev == "" {
		r.TextRev = p.Rev
	}
	return r
}

// ToPage is a page as the API shows it.
func ToPage(p *space.Page) PageResp {
	m := p.Meta
	if m == nil {
		m = page.Meta{}
	}
	return PageResp{ID: p.ID, Path: p.Path, Folder: p.Folder, Rev: p.Rev, Updated: RFC3339(p.Updated), Meta: m, Header: p.Header, Body: p.Body, EffectiveType: p.EffectiveType, PartialProps: p.PartialProps}
}

// SummaryResp is a page in a listing.
type SummaryResp struct {
	ID       string   `json:"id"`
	Path     string   `json:"path"`
	Folder   string   `json:"folder"`
	Title    string   `json:"title,omitempty"`
	Subtitle string   `json:"subtitle,omitempty"`
	Source   []string `json:"source"`
	Label    string   `json:"label"`
	Untitled bool     `json:"untitled"`
	Tags     []string `json:"tags"`
	Type     string   `json:"type"`
	Created  string   `json:"created,omitempty"`
	Updated  string   `json:"updated"`
	Excerpt  string   `json:"excerpt"`
	// Icon and Color are the page's own (a Lucide name or an emoji, one of the eight colours), from its header.
	Icon  string `json:"icon,omitempty"`
	Color string `json:"color,omitempty"`
	// EffectiveType is the type the page has: its header's, else its folder's.
	EffectiveType string `json:"effectiveType"`
	// Props and Rev are there when the listing was asked for them (props=1).
	Props json.RawMessage `json:"props,omitempty"`
	Rev   string          `json:"rev,omitempty"`
	// Body is the page's Markdown, there when the listing was asked for it
	// (body=1).
	Body *string `json:"body,omitempty"`
	// PartialProps are the keys of props that are not the whole of the value
	// in the file (see the index); left out when there are none.
	PartialProps []string `json:"partialProps,omitempty"`
	// Pinned is there (true) when the page is pinned in the folder it is in.
	Pinned bool `json:"pinned,omitempty"`
}

// ToSummary is a page of the index as a listing shows it.
func ToSummary(s index.Summary, types space.TypeResolver) SummaryResp {
	return SummaryResp{ID: s.ID, Path: s.Path, Folder: s.Folder, Title: s.Title, Subtitle: s.Subtitle, Source: NonNil(s.Sources), Label: s.Label,
		Untitled: s.Untitled, Tags: s.Tags, Type: s.Type, Created: s.Created, Updated: RFC3339(s.Updated), Excerpt: s.Excerpt, Icon: s.Icon, Color: s.Color,
		EffectiveType: types.For(s.Folder, s.Type), Props: s.Props, Rev: s.Rev, PartialProps: s.PartialProps}
}

// DraftResp is a person's draft of a page.
type DraftResp struct {
	Version string    `json:"version"`
	BaseRev string    `json:"baseRev"`
	Meta    page.Meta `json:"meta"`
	Body    string    `json:"body"`
	Updated string    `json:"updated"`
	Stale   bool      `json:"stale"`
}

// CommittedResp is a draft the server applied: its version, the rev of the
// file it made, and the rev the draft's text stands for (the page's textRev).
type CommittedResp struct {
	Version string `json:"version"`
	Rev     string `json:"rev"`
	TextRev string `json:"textRev"`
}

// DraftConflictBody is the 409 of the draft endpoints: the draft there is (or
// null) and the page as the file has it. Unlike ErrorBody, draft is always present.
type DraftConflictBody struct {
	Error   string     `json:"error"`
	Message string     `json:"message"`
	Draft   *DraftResp `json:"draft"`
	Current PageResp   `json:"current"`
	// Committed is there when the draft is gone because the server applied it
	// and the file is still as that left it.
	Committed *CommittedResp `json:"committed,omitempty"`
}

// PinsResp is the pinned pages of a folder.
type PinsResp struct {
	Folder string   `json:"folder,omitempty"`
	Pins   []string `json:"pins"`
	Rev    string   `json:"rev"`
}

// ToPins is the pins of a folder as the API shows them.
func ToPins(folder string, l space.PinList) PinsResp {
	return PinsResp{Folder: folder, Pins: l.Pins, Rev: l.Rev}
}

// TemplateResp is a template; Body is there when it was asked for.
type TemplateResp struct {
	Name string    `json:"name"`
	Path string    `json:"path"`
	Rev  string    `json:"rev"`
	Meta page.Meta `json:"meta"`
	Body *string   `json:"body,omitempty"`
}

// ToTemplate is a template as the API shows it.
func ToTemplate(t space.Template, withBody bool) TemplateResp {
	m := t.Meta
	if m == nil {
		m = page.Meta{}
	}
	out := TemplateResp{Name: t.Name, Path: t.Path, Rev: t.Rev, Meta: m}
	if withBody {
		out.Body = &t.Body
	}
	return out
}

// TypeFieldResp is a field of a type.
type TypeFieldResp struct {
	Key     string          `json:"key"`
	Title   string          `json:"title"`
	Kind    string          `json:"kind"`
	Options []string        `json:"options,omitempty"`
	Schema  json.RawMessage `json:"schema"`
}

// TypeResp is a type of pages.
type TypeResp struct {
	Name   string          `json:"name"`
	Title  string          `json:"title"`
	Fields []TypeFieldResp `json:"fields"`
	Icon   string          `json:"icon,omitempty"`
	Color  string          `json:"color,omitempty"`
	Error  string          `json:"error,omitempty"`
	Rev    string          `json:"rev"`
}

// ToType is a type as the API shows it.
func ToType(t space.TypeInfo) TypeResp {
	out := TypeResp{Name: t.Name, Title: t.Title, Fields: make([]TypeFieldResp, len(t.Fields)), Icon: t.Icon, Color: t.Color, Error: t.Error, Rev: t.Rev}
	for i, f := range t.Fields {
		out.Fields[i] = TypeFieldResp{Key: f.Key, Title: f.Title, Kind: f.Kind, Options: f.Options, Schema: f.Schema}
	}
	return out
}

// ViewsResp is the saved views of a folder or a tag.
type ViewsResp struct {
	Views []space.View `json:"views"`
	Rev   string       `json:"rev"`
}

// ToViews is the views as the API shows them.
func ToViews(l space.ViewList) ViewsResp { return ViewsResp{Views: l.Views, Rev: l.Rev} }

// ViewsConflict is the body of the 409 of PUT views.
func ViewsConflict(e *space.ViewsConflictError) ErrorBody {
	return ErrorBody{Error: "conflict", Message: "The views changed since you opened them; here is how they are now.", Current: ToViews(e.Current)}
}

// TooLarge answers 413 file_too_large. size is 0 when the body was cut off at
// the limit and its size is not known.
func TooLarge(w http.ResponseWriter, limit, size int64, name string) {
	WriteJSON(w, http.StatusRequestEntityTooLarge, FileTooLargeBody(limit, size, name))
}

// FileTooLargeBody is the body of 413 file_too_large.
func FileTooLargeBody(limit, size int64, name string) ErrorBody {
	b := ErrorBody{Error: "file_too_large", Name: name, Limit: &limit,
		Message: "The file is larger than " + SizeText(limit) + ", the most a file may be here."}
	if size > 0 {
		b.Size = &size
	}
	return b
}

// SizeText is a size as a message says it: whole MiB when it is, else bytes.
func SizeText(n int64) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return strconv.FormatInt(n>>20, 10) + " MiB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}
