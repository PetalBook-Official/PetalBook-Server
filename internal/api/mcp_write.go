package api

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
)

func (t *mcpTools) addWriteTools() {
	addTool(t, "page_create", "Make a page. Everything but space is optional; the server picks the id, the creation date and the file name, and applies the folder's template as the app does (template: \"\" for none). cover is the address of the cover image (a path of the space or a web address). props are header fields that are not built in. A requestId makes a repeated call (a retry) return the first result instead of making a second page. Needs write.", true, map[string]string{"props": "object"}, t.pageCreate)
	addTool(t, "page_update", "Change a page. baseRev is the rev from page_get or a page item (required): if the page changed since, the answer is conflict, with the current rev, and nothing is written. Say what changes and the rest stays byte for byte: title, subtitle, source, tags, type, cover (the address of the cover image, one line: a path of the space or a web address; \"\" removes it), set and unset for other header fields, and the body, either whole (body) or as edits, a list of {old, new} replacements applied in order, each old text occurring exactly once (edit_no_match or edit_ambiguous otherwise; nothing is written). Use edits for a change to a long text. A change of title renames the file and the links to it follow. Needs write.", true, map[string]string{"set": "object"}, t.pageUpdate)
	addTool(t, "page_move", "Move a page to a folder (made if needed; \"\" is the top level). The links to the page follow. With baseRev the answer is conflict if the page changed since. Needs write.", true, nil, t.pageMove)
	addToolWith(t, "tag_rename", "Give a tag another name in every page that has it, in the templates and in the tags file (its colour and saved views go with it), as one change. pages is the number of pages the tag is on now (from tags_list): if it is on another number, the answer is tag_changed with the current number and nothing is written. If a tag named to exists already the answer is exists: use tag_merge. Tags match exactly (a does not match a/b, and Foo is not foo). Needs write.", true, toolHints{idempotent: true}, nil, t.tagRename)
	addToolWith(t, "tag_merge", "Put a tag into another tag that exists: every page that has from has into instead (once), and the colour and saved views of from are folded into into (its colour wins; the colour of from is kept only if into has none; if no tag named into exists, this is a plain rename). The two cannot be told apart afterwards, which is why this tool is marked destructive. pages is the number of pages from is on now (from tags_list); tag_changed with the current number if it is another. If the saved views of the two together would be more than 20 the answer is views_full and nothing is written. Needs write.", true, toolHints{destructive: true, idempotent: true}, nil, t.tagMerge)
	addToolWith(t, "folder_pin", "Pin a page at the top of its folder's listing, for everyone who uses the space: at the end of the folder's pins, or ahead of the pinned page before. The page must be in the folder (invalid otherwise) and a folder has at most 20 pins (pin_limit). Pinning a page that is pinned changes nothing. Only pages can be pinned. Needs write.", true, toolHints{idempotent: true}, nil, t.folderPin)
	addToolWith(t, "folder_unpin", "Take a page off the pins of its folder. A page that is not pinned is not an error. The page itself is not touched. Needs write.", true, toolHints{idempotent: true}, nil, t.folderUnpin)
	addTool(t, "page_tag", "Add and remove tags of a page, keeping the other tags in their order and everything else byte for byte. Without baseRev it applies to the page as it is now; with it, conflict if the page changed since. Needs write.", true, nil, t.pageTag)
}

// tooBig is the refusal of text over the limit of a write.
func tooBig(what string, size int) *mcpError {
	return &mcpError{Code: "too_large", Message: what + " is larger than a write may carry.",
		Details: map[string]any{"limitBytes": mcpMaxWriteBody, "sizeBytes": size}}
}

// metaFrom reads a JSON object of header fields in the order it was written,
// numbers kept as they are.
func metaFrom(raw json.RawMessage, name string) (page.Meta, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var m page.Meta
	if err := m.UnmarshalJSON(raw); err != nil {
		return nil, mcpInvalid("%s must be an object of header fields: %v", name, err)
	}
	return m, nil
}

// builtinAt puts a built-in field after the last of the fields a header starts
// with (as a new page's header has them), or replaces its value.
func putBuiltin(meta page.Meta, key string, v any) page.Meta {
	if i := meta.Index(key); i >= 0 {
		meta[i].Value = v
		return meta
	}
	at := 0
	for i, f := range meta {
		switch f.Key {
		case "id", "title", "subtitle", "source", "tags":
			at = i + 1
		}
	}
	out := make(page.Meta, 0, len(meta)+1)
	out = append(out, meta[:at]...)
	out = append(out, page.Field{Key: key, Value: v})
	return append(out, meta[at:]...)
}

func dropField(meta page.Meta, key string) page.Meta {
	if i := meta.Index(key); i >= 0 {
		return append(meta[:i], meta[i+1:]...)
	}
	return meta
}

// cleanTags trims tag names, drops empty ones and repeats, and checks the rest.
func cleanTags(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, tag := range in {
		if tag = strings.TrimSpace(tag); tag == "" {
			continue
		}
		if err := space.CheckTagName(tag); err != nil {
			return nil, err
		}
		if !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	return out, nil
}

func tagValue(tags []string) []any {
	v := make([]any, len(tags))
	for i, t := range tags {
		v[i] = t
	}
	return v
}

// changeTags removes and adds tags in a page's header, touching only the tags
// that change: items that are not text stay where they are, and a single string
// stays a string while it is still the one item. Nothing to change gives meta
// back as it was.
func changeTags(meta page.Meta, add, remove []string) page.Meta {
	raw, _ := meta.Get("tags")
	var items []any
	scalar, isScalar := raw.(string)
	switch x := raw.(type) {
	case nil:
	case []any:
		items = slices.Clone(x)
	default:
		items = []any{x} // a string, or something else a hand-written file has
	}
	changed := false
	items = slices.DeleteFunc(items, func(it any) bool {
		s, ok := it.(string)
		gone := ok && slices.Contains(remove, strings.TrimSpace(s))
		changed = changed || gone
		return gone
	})
	for _, a := range add {
		if !slices.ContainsFunc(items, func(it any) bool { s, ok := it.(string); return ok && strings.TrimSpace(s) == a }) {
			items = append(items, a)
			changed = true
		}
	}
	if !changed {
		return meta
	}
	if len(items) == 0 {
		return dropField(meta, "tags")
	}
	if isScalar && len(items) == 1 && items[0] == scalar {
		return putBuiltin(meta, "tags", scalar)
	}
	return putBuiltin(meta, "tags", items)
}

// --- page_create ------------------------------------------------------------------

type createIn struct {
	Space     string          `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	Folder    string          `json:"folder,omitempty" jsonschema:"folder to make the page in (made if needed); the top level when left out"`
	Title     string          `json:"title,omitempty"`
	Subtitle  string          `json:"subtitle,omitempty"`
	Source    []string        `json:"source,omitempty" jsonschema:"where the text comes from: a list, like tags"`
	Tags      []string        `json:"tags,omitempty"`
	Type      string          `json:"type,omitempty" jsonschema:"the page type, from types_list"`
	Cover     string          `json:"cover,omitempty" jsonschema:"the address of the page's cover image, one line: a path of the space (as an image in the body is written) or a web address"`
	Props     json.RawMessage `json:"props,omitempty" jsonschema:"an object of other header fields, e.g. the typed fields of the type"`
	Body      string          `json:"body,omitempty" jsonschema:"the Markdown text, at most 1 MiB"`
	Template  *string         `json:"template,omitempty" jsonschema:"name of a template to make the page from; \"\" for none; left out for the folder's default"`
	TZ        *int            `json:"tz,omitempty" jsonschema:"minutes east of UTC, for the date and time in a template"`
	RequestID string          `json:"requestId,omitempty" jsonschema:"at most 100 characters; the same requestId for the same space within an hour returns the first result"`
}

func (t *mcpTools) pageCreate(c *mcpCall, in createIn) (any, error) {
	if len(in.Body) > mcpMaxWriteBody {
		return nil, tooBig("body", len(in.Body))
	}
	if len(in.RequestID) > mcpMaxRequestID {
		return nil, mcpInvalid("requestId is at most %d characters", mcpMaxRequestID)
	}
	props, err := metaFrom(in.Props, "props")
	if err != nil {
		return nil, err
	}
	tags, err := cleanTags(in.Tags)
	if err != nil {
		return nil, err
	}
	if in.TZ != nil && (*in.TZ < -840 || *in.TZ > 840) {
		return nil, mcpInvalid("tz is minutes east of UTC, from -840 to 840")
	}
	var meta page.Meta
	for _, f := range []struct{ k, v string }{{"title", in.Title}, {"subtitle", in.Subtitle}} {
		if v := strings.TrimSpace(f.v); v != "" {
			meta = append(meta, page.Field{Key: f.k, Value: v})
		}
	}
	sources, err := cleanTags(in.Source)
	if err != nil {
		return nil, err
	}
	if len(sources) > 0 {
		meta = append(meta, page.Field{Key: "source", Value: tagValue(sources)})
	}
	if len(tags) > 0 {
		meta = append(meta, page.Field{Key: "tags", Value: tagValue(tags)})
	}
	if v := strings.TrimSpace(in.Type); v != "" {
		meta = append(meta, page.Field{Key: "type", Value: v})
	}
	if v := strings.TrimSpace(in.Cover); v != "" {
		if strings.ContainsAny(v, "\r\n") {
			return nil, mcpInvalid("cover is one line: the address of the cover image")
		}
		meta = append(meta, page.Field{Key: "cover", Value: v})
	}
	if meta, err = space.PatchMeta(meta, props, nil); err != nil {
		return nil, err
	}
	create := func() (*mcpItem, error) {
		h, err := c.open(in.Space, true)
		if err != nil {
			return nil, err
		}
		defer h.Release()
		ci := space.CreateInput{Folder: in.Folder, Meta: meta, Body: in.Body}
		tz := 0
		if in.TZ != nil {
			tz = *in.TZ
		}
		quick := in.Folder != "" && page.NameKey(strings.Trim(in.Folder, "/")) == page.NameKey(h.Info.Inbox)
		if err := h.Space.ApplyTemplate(&ci, in.Template, quick, tz); err != nil {
			return nil, err
		}
		p, err := h.Space.Create(c.author(), ci)
		if err != nil {
			return nil, err
		}
		item, err := c.itemOf(h.Info.ID, h.Space, p)
		if err != nil {
			return nil, err
		}
		return &item, nil
	}
	if in.RequestID == "" {
		item, err := create()
		if err != nil {
			return nil, err
		}
		return map[string]any{"page": item, "replayed": false}, nil
	}
	g := c.p.Grant
	// The same requestId for another space is another request.
	item, replayed, err := t.idem.do(c.ctx, g.Kind+"\x00"+g.ID+"\x00"+in.Space+"\x00"+in.RequestID, create)
	if err != nil {
		return nil, err
	}
	if replayed {
		// The owner may have lost the space, or the right to write in it, since.
		h, err := c.open(in.Space, true)
		if err != nil {
			return nil, err
		}
		h.Release()
	}
	return map[string]any{"page": item, "replayed": replayed}, nil
}

// --- page_update ------------------------------------------------------------------

type editIn struct {
	Old string `json:"old" jsonschema:"the text to replace; not empty, and it must occur exactly once"`
	New string `json:"new" jsonschema:"what to put in its place"`
}

type updateIn struct {
	Space    string          `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	ID       string          `json:"id" jsonschema:"the page's id"`
	BaseRev  string          `json:"baseRev" jsonschema:"the rev you read the page at (from page_get or a page item)"`
	Title    *string         `json:"title,omitempty" jsonschema:"\"\" removes it"`
	Subtitle *string         `json:"subtitle,omitempty" jsonschema:"\"\" removes it"`
	Source   *[]string       `json:"source,omitempty" jsonschema:"all the sources the page is to have; [] removes them"`
	Tags     *[]string       `json:"tags,omitempty" jsonschema:"all the tags the page is to have; [] removes them (page_tag adds and removes single tags)"`
	Type     *string         `json:"type,omitempty" jsonschema:"\"\" removes it"`
	Cover    *string         `json:"cover,omitempty" jsonschema:"the address of the page's cover image, one line: a path of the space (as an image in the body is written) or a web address; \"\" removes it"`
	Set      json.RawMessage `json:"set,omitempty" jsonschema:"an object of other header fields to set; a null or empty value removes the field"`
	Unset    []string        `json:"unset,omitempty" jsonschema:"other header fields to remove"`
	Body     *string         `json:"body,omitempty" jsonschema:"the whole new body, at most 1 MiB; not together with edits"`
	Edits    []editIn        `json:"edits,omitempty" jsonschema:"replacements applied to the body in order, at most 50"`
}

// applyEdits makes the replacements of edits, each of which must find its text
// exactly once in the body as it is by then.
func applyEdits(body string, edits []editIn) (string, error) {
	for i, e := range edits {
		old := strings.ReplaceAll(e.Old, "\r\n", "\n")
		at := strings.Index(body, old)
		if at < 0 {
			return "", &mcpError{Code: "edit_no_match", Message: "The text of edit " + itoa(i) + " is not in the page; read it again with page_get.", Details: map[string]any{"index": i}}
		}
		// A second occurrence may overlap the first.
		_, size := utf8.DecodeRuneInString(body[at:])
		if strings.Contains(body[at+size:], old) {
			return "", &mcpError{Code: "edit_ambiguous", Message: "The text of edit " + itoa(i) + " is in the page more than once; add some of the text around it to say which.", Details: map[string]any{"index": i}}
		}
		body = body[:at] + strings.ReplaceAll(e.New, "\r\n", "\n") + body[at+len(old):]
	}
	return body, nil
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func (t *mcpTools) pageUpdate(c *mcpCall, in updateIn) (any, error) {
	if in.BaseRev == "" {
		return nil, mcpInvalid("baseRev is required: the rev you read the page at")
	}
	if in.Body != nil && len(in.Edits) > 0 {
		return nil, mcpInvalid("give the body whole or as edits, not both")
	}
	if in.Body != nil && len(*in.Body) > mcpMaxWriteBody {
		return nil, tooBig("body", len(*in.Body))
	}
	if len(in.Edits) > mcpMaxEdits {
		return nil, mcpInvalid("at most %d edits", mcpMaxEdits)
	}
	size := 0
	for i, e := range in.Edits {
		if e.Old == "" {
			return nil, mcpInvalid("edit %d has no old text", i)
		}
		size += len(e.Old) + len(e.New)
	}
	if size > mcpMaxWriteBody {
		return nil, tooBig("the edits", size)
	}
	set, err := metaFrom(in.Set, "set")
	if err != nil {
		return nil, err
	}
	// Core refuses a built-in key in set and unset; for the cover, say where it goes.
	if set.Index("cover") >= 0 || slices.Contains(in.Unset, "cover") {
		return nil, mcpInvalid("cover is a field of every page: change it with the cover argument (\"\" removes it), not with set or unset")
	}
	if in.Title == nil && in.Subtitle == nil && in.Source == nil && in.Tags == nil && in.Type == nil && in.Cover == nil && len(set) == 0 && len(in.Unset) == 0 && in.Body == nil && len(in.Edits) == 0 {
		return nil, mcpInvalid("nothing to change: give title, subtitle, source, tags, type, cover, set, unset, body or edits")
	}
	var tags, sources []string
	if in.Tags != nil {
		if tags, err = cleanTags(*in.Tags); err != nil {
			return nil, err
		}
	}
	if in.Source != nil {
		if sources, err = cleanTags(*in.Source); err != nil {
			return nil, err
		}
	}
	if !page.ValidID(in.ID) {
		return nil, mcpErr("not_found", "no such page")
	}
	produce := func(meta page.Meta, body string) (page.Meta, string, error) {
		for _, f := range []struct {
			k string
			v *string
		}{{"title", in.Title}, {"subtitle", in.Subtitle}, {"type", in.Type}, {"cover", in.Cover}} {
			if f.v == nil {
				continue
			}
			if v := strings.TrimSpace(*f.v); v != "" {
				meta = putBuiltin(meta, f.k, v)
			} else {
				meta = dropField(meta, f.k)
			}
		}
		if in.Source != nil {
			if len(sources) > 0 {
				meta = putBuiltin(meta, "source", tagValue(sources))
			} else {
				meta = dropField(meta, "source")
			}
		}
		if in.Tags != nil {
			if len(tags) > 0 {
				meta = putBuiltin(meta, "tags", tagValue(tags))
			} else {
				meta = dropField(meta, "tags")
			}
		}
		meta, err := space.PatchMeta(meta, set, in.Unset)
		if err != nil {
			return nil, "", err
		}
		switch {
		case in.Body != nil:
			body = *in.Body
		case len(in.Edits) > 0:
			if body, err = applyEdits(body, in.Edits); err != nil {
				return nil, "", err
			}
		}
		return meta, body, nil
	}
	// A whole body is the caller's text, based on baseRev, as a save is.
	return t.writePage(c, in.Space, in.ID, in.BaseRev, in.Body != nil, produce)
}

// writePage changes a page as the credential's owner through space.Update (or
// UpdateBody, when the body produce returns is the caller's, based on
// baseRev), as the save of a token does: the owner's draft of it is left alone.
func (t *mcpTools) writePage(c *mcpCall, spaceID, id, baseRev string, ownBody bool, produce func(page.Meta, string) (page.Meta, string, error)) (any, error) {
	h, err := c.open(spaceID, true)
	if err != nil {
		return nil, err
	}
	defer h.Release()
	p, err := c.s.drafts.Write(c.ctx, h.Space, h.Info.ID, c.p.User.ID, id, func(by space.Author) (*space.Page, error) {
		if ownBody {
			return h.Space.UpdateBody(by, id, baseRev, produce)
		}
		return h.Space.Update(by, id, baseRev, produce)
	})
	if err != nil {
		return nil, err
	}
	item, err := c.itemOf(h.Info.ID, h.Space, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"page": item}, nil
}

// --- page_move --------------------------------------------------------------------

type moveIn struct {
	Space   string `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	ID      string `json:"id" jsonschema:"the page's id"`
	Folder  string `json:"folder" jsonschema:"the folder to move it to; \"\" is the top level"`
	BaseRev string `json:"baseRev,omitempty" jsonschema:"the rev you read the page at: conflict if it changed since"`
}

func (t *mcpTools) pageMove(c *mcpCall, in moveIn) (any, error) {
	if !page.ValidID(in.ID) {
		return nil, mcpErr("not_found", "no such page")
	}
	h, err := c.open(in.Space, true)
	if err != nil {
		return nil, err
	}
	defer h.Release()
	p, err := h.Space.MoveIf(c.author(), in.ID, in.Folder, in.BaseRev)
	if err != nil {
		return nil, err
	}
	item, err := c.itemOf(h.Info.ID, h.Space, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"page": item}, nil
}

// --- tag_rename and tag_merge ----------------------------------------------------

type tagRenameIn struct {
	Space string `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	From  string `json:"from" jsonschema:"the tag to rename"`
	To    string `json:"to" jsonschema:"the new name; a tag that has it already is refused (exists): use tag_merge"`
	Pages *int   `json:"pages" jsonschema:"the number of pages the tag is on now, from tags_list"`
}

type tagMergeIn struct {
	Space string `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	From  string `json:"from" jsonschema:"the tag that goes into the other"`
	Into  string `json:"into" jsonschema:"the tag that stays"`
	Pages *int   `json:"pages" jsonschema:"the number of pages from is on now, from tags_list"`
}

func (t *mcpTools) tagRename(c *mcpCall, in tagRenameIn) (any, error) {
	return t.changeTag(c, in.Space, in.From, in.To, false, in.Pages)
}

func (t *mcpTools) tagMerge(c *mcpCall, in tagMergeIn) (any, error) {
	return t.changeTag(c, in.Space, in.From, in.Into, true, in.Pages)
}

func (t *mcpTools) changeTag(c *mcpCall, spaceID, from, to string, merge bool, pages *int) (any, error) {
	if pages == nil || *pages < 0 {
		return nil, mcpInvalid("pages is required: the number of pages the tag is on now, from tags_list")
	}
	if strings.TrimSpace(to) == "" {
		return nil, mcpInvalid("the new name must not be empty")
	}
	h, err := c.open(spaceID, true)
	if err != nil {
		return nil, err
	}
	defer h.Release()
	defer localapi.TagChangesIn(h.Info.ID)()
	r, err := h.Space.ChangeTag(c.author(), space.TagChange{From: from, To: to, Merge: merge, Pages: *pages})
	if err != nil {
		return nil, err
	}
	c.s.shared.FollowTag(c.ctx, h.Info.ID, r.From, r.To)
	skipped := r.Skipped
	if skipped == nil {
		skipped = []space.SkippedPage{}
	}
	return map[string]any{"from": r.From, "to": r.To, "merged": r.Merged, "pages": r.Pages, "skipped": skipped, "color": r.Color, "views": r.Views}, nil
}

// --- page_tag ---------------------------------------------------------------------

type tagIn struct {
	Space   string   `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	ID      string   `json:"id" jsonschema:"the page's id"`
	Add     []string `json:"add,omitempty" jsonschema:"tags to add (at most 50)"`
	Remove  []string `json:"remove,omitempty" jsonschema:"tags to remove (at most 50)"`
	BaseRev string   `json:"baseRev,omitempty" jsonschema:"the rev you read the page at: conflict if it changed since"`
}

func (t *mcpTools) pageTag(c *mcpCall, in tagIn) (any, error) {
	if len(in.Add) > mcpMaxTagChanges || len(in.Remove) > mcpMaxTagChanges {
		return nil, mcpInvalid("at most %d tags to add and %d to remove", mcpMaxTagChanges, mcpMaxTagChanges)
	}
	add, err := cleanTags(in.Add)
	if err != nil {
		return nil, err
	}
	remove, err := cleanTags(in.Remove)
	if err != nil {
		return nil, err
	}
	if len(add) == 0 && len(remove) == 0 {
		return nil, mcpInvalid("nothing to change: give add or remove")
	}
	for _, a := range add {
		if slices.Contains(remove, a) {
			return nil, mcpInvalid("the tag %q is both added and removed", a)
		}
	}
	if !page.ValidID(in.ID) {
		return nil, mcpErr("not_found", "no such page")
	}
	produce := func(meta page.Meta, body string) (page.Meta, string, error) {
		return changeTags(meta, add, remove), body, nil
	}
	return t.writePage(c, in.Space, in.ID, in.BaseRev, false, produce)
}

// --- folder_pin and folder_unpin ------------------------------------------------

type pinIn struct {
	Space  string `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	Folder string `json:"folder" jsonschema:"the folder the page is in (\"\" is the top level)"`
	ID     string `json:"id" jsonschema:"the page's id"`
	Before string `json:"before,omitempty" jsonschema:"the id of a page that is pinned in the folder: pin this one ahead of it"`
}

type unpinIn struct {
	Space  string `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	Folder string `json:"folder" jsonschema:"the folder the page is pinned in (\"\" is the top level)"`
	ID     string `json:"id" jsonschema:"the page's id"`
}

func (t *mcpTools) folderPin(c *mcpCall, in pinIn) (any, error) {
	h, err := c.open(in.Space, true)
	if err != nil {
		return nil, err
	}
	defer h.Release()
	l, err := h.Space.PinPage(c.author(), in.Folder, in.ID, in.Before)
	if err != nil {
		return nil, err
	}
	return map[string]any{"folder": in.Folder, "pins": l.Pins, "rev": l.Rev}, nil
}

func (t *mcpTools) folderUnpin(c *mcpCall, in unpinIn) (any, error) {
	h, err := c.open(in.Space, true)
	if err != nil {
		return nil, err
	}
	defer h.Release()
	l, err := h.Space.UnpinPage(c.author(), in.Folder, in.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"folder": in.Folder, "pins": l.Pins, "rev": l.Rev}, nil
}
