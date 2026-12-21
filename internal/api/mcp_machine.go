package api

import (
	"cmp"
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/locale"
	"petalbook.app/core/engine/page"
)

// Machine access additions of docs/api.md ("Machine access additions (5.9)"):
// the page_backlinks tool, the page resources and the two prompts.

const (
	// mcpResourceTemplate is the address of a page as a resource:
	// petalbook://spaces/{space}/pages/{id}.
	mcpResourceTemplate = "petalbook://spaces/{space}/pages/{id}"
	// mcpListedResources is how many pages resources/list answers, and
	// mcpListedSpaces the most spaces it looks into for them (a query for each).
	mcpListedResources = 20
	mcpListedSpaces    = 25
)

// addMachineTools registers page_backlinks, the resources and the prompts.
func (t *mcpTools) addMachineTools() {
	addTool(t, "page_backlinks", "The pages that link to a page, the most recently changed first: page items (no bodies) whose excerpt is the paragraph of the link, and total, the number of pages that link to it. Paged: pass next back as cursor. Same pages, order and cursor as GET …/pages/{id}/backlinks.", false, nil, t.pageBacklinks)
	t.srv.AddResourceTemplate(&mcp.ResourceTemplate{
		Name: "page", Title: "A page", URITemplate: mcpResourceTemplate, MIMEType: "text/markdown",
		Description: "A page of a space as Markdown: its header, then its body (the first 128 KiB; page_get reads a longer one in pieces). The space and id are those of spaces_list and pages_query.",
	}, t.readResource)
	t.addPrompts()
}

// --- page_backlinks ------------------------------------------------------------

type backlinksIn struct {
	Space  string `json:"space,omitempty" jsonschema:"space id from spaces_list; may be left out in single-user mode"`
	ID     string `json:"id" jsonschema:"the page's id"`
	Cursor string `json:"cursor,omitempty" jsonschema:"the next of the previous answer"`
	Limit  int    `json:"limit,omitempty" jsonschema:"1 to 200, default 50"`
}

func (t *mcpTools) pageBacklinks(c *mcpCall, in backlinksIn) (any, error) {
	limit, err := pageLimit(in.Limit, 50, 200)
	if err != nil {
		return nil, err
	}
	if !page.ValidID(in.ID) {
		return nil, mcpErr("not_found", "no such page")
	}
	h, err := c.open(in.Space, false)
	if err != nil {
		return nil, err
	}
	defer h.Release()
	rows, next, total, err := h.Space.BacklinksLimit(in.ID, in.Cursor, limit)
	if err != nil {
		return nil, err
	}
	types := h.Space.TypeResolver()
	items := make([]mcpItem, 0, len(rows))
	for _, b := range rows {
		s, ok, err := h.Space.PageSummary(b.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // gone since the index was read
		}
		it := toMCPItem(h.Info.ID, s, types)
		if b.Excerpt != "" {
			it.Excerpt = cutRunes(b.Excerpt, 240) // the paragraph the link is in
		}
		items = append(items, it)
	}
	return map[string]any{"items": items, "next": next, "total": total}, nil
}

// --- resources -------------------------------------------------------------------

// pageURI is the address of a page as a resource.
func pageURI(space, id string) string {
	return "petalbook://spaces/" + url.PathEscape(space) + "/pages/" + url.PathEscape(id)
}

// parsePageURI is the space and id of an address petalbook://spaces/{space}/pages/{id}.
func parsePageURI(raw string) (space, id string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "petalbook" || u.Host != "spaces" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(parts) != 3 || parts[1] != "pages" || parts[0] == "" || parts[2] == "" {
		return "", "", false
	}
	space, err1 := url.PathUnescape(parts[0])
	id, err2 := url.PathUnescape(parts[2])
	return space, id, err1 == nil && err2 == nil
}

// mcpResourceError is a refusal of a resource: the JSON-RPC error the
// protocol has for one that cannot be read, with the code of the API's error
// in its data.
func mcpResourceError(uri string, e *mcpError) error {
	data := map[string]any{"uri": uri, "error": e.Code}
	for k, v := range e.Details {
		data[k] = v
	}
	b, _ := json.Marshal(data)
	return &jsonrpc.Error{Code: mcp.CodeResourceNotFound, Message: e.Message, Data: b}
}

// readResource is resources/read: the page as page_get answers it, the header
// as the file has it and the first piece of the body.
func (t *mcpTools) readResource(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	p := mcpIdentityFrom(ctx)
	spaceID, id, ok := parsePageURI(uri)
	if p == nil || !ok {
		return nil, mcpResourceError(uri, mcpErr("not_found", "no such page"))
	}
	c := &mcpCall{t: t, s: t.s, ctx: ctx, p: p}
	got, err := t.pageGet(c, getIn{Space: spaceID, ID: id})
	if err != nil {
		e := t.s.toolError(err)
		if e.Code == "token_scope" || e.Code == "no_permission" {
			// A page the credential cannot read is not there for it.
			e = mcpErr("not_found", "no such page")
		}
		return nil, mcpResourceError(uri, e)
	}
	out := got.(map[string]any)
	meta, _ := out["meta"].(page.Meta)
	doc := page.Parse(nil)
	if err := doc.SetMeta(meta); err != nil {
		return nil, mcpResourceError(uri, mcpErr("internal", "Could not write the header of the page."))
	}
	body, _ := out["body"].(string)
	doc.SetBody(body)
	res := &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "text/markdown", Text: string(doc.Bytes())}}}
	if next, ok := out["next"].(int); ok {
		// A body longer than a piece: where page_get goes on.
		res.Meta = mcp.Meta{"next": next, "bodyBytes": out["bodyBytes"], "tool": "page_get"}
	}
	return res, nil
}

// listResources is resources/list: the pages most recently updated across the
// credential's spaces. One query for each space (its newest pages), at most
// mcpListedSpaces spaces, and the newest of them all.
func (t *mcpTools) listResources(ctx context.Context) ([]*mcp.Resource, error) {
	p := mcpIdentityFrom(ctx)
	if p == nil {
		return []*mcp.Resource{}, nil
	}
	c := &mcpCall{t: t, s: t.s, ctx: ctx, p: p}
	l, err := t.s.spaces.List(ctx, p.User.ID)
	if err != nil {
		return nil, err
	}
	g := p.Grant
	type found struct {
		space, name string
		sum         index.Summary
	}
	var all []found
	looked := 0
	for _, in := range l {
		if g == nil || !g.Names(in.ID) || !g.InTenant(in.TenantID) || in.Disabled {
			continue
		}
		if looked == mcpListedSpaces {
			break
		}
		h, err := c.open(in.ID, false)
		if err != nil {
			continue // not readable by this person now
		}
		looked++
		res, err := h.Space.List(index.Query{Limit: mcpListedResources})
		h.Release()
		if err != nil {
			return nil, err
		}
		for _, s := range res.Items {
			all = append(all, found{in.ID, in.Name, s})
		}
	}
	slices.SortStableFunc(all, func(a, b found) int { return cmp.Compare(b.sum.Updated.UnixNano(), a.sum.Updated.UnixNano()) })
	out := make([]*mcp.Resource, 0, min(len(all), mcpListedResources))
	for _, f := range all[:min(len(all), mcpListedResources)] {
		title := f.sum.Label
		out = append(out, &mcp.Resource{URI: pageURI(f.space, f.sum.ID), Name: cmp.Or(title, f.sum.Path), Title: title, MIMEType: "text/markdown",
			Description: f.name + ": " + f.sum.Path + ", changed " + rfc3339(f.sum.Updated)})
	}
	return out, nil
}

// --- prompts ---------------------------------------------------------------------

// promptID is what a prompt takes as the name of a space or an id: the
// characters of ids, so that no argument writes more than a name into the text.
var promptID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func (t *mcpTools) addPrompts() {
	t.srv.AddPrompt(&mcp.Prompt{
		Name: "summarize_page", Title: "Summarise a page",
		Description: "Read a page and the pages that link to it, then summarise it.",
		Arguments: []*mcp.PromptArgument{
			{Name: "space", Description: "space id from spaces_list; may be left out in single-user mode"},
			{Name: "id", Description: "the page's id", Required: true},
		},
	}, t.summarizePrompt)
	t.srv.AddPrompt(&mcp.Prompt{
		Name: "daily_note", Title: "Today's note",
		Description: "Find today's page in the inbox of a space, or say how to make one.",
		Arguments:   []*mcp.PromptArgument{{Name: "space", Description: "space id from spaces_list; may be left out in single-user mode"}},
	}, t.dailyPrompt)
}

// promptLang is the language of a prompt: the content tag (zh-CN or en-US) of
// the signed-in account's language, else the one the request asks for, else en-US.
func promptLang(ctx context.Context) string {
	l := ""
	if p := mcpIdentityFrom(ctx); p != nil {
		l = p.User.Lang
	}
	if r := mcpRequestFrom(ctx); l == "" && r != nil {
		l = locale.ResolveAcceptLanguage(r.Header.Get("Accept-Language"))
	}
	if locale.ContentOf(l) == locale.ZhCN {
		return locale.ZhCN
	}
	return locale.EnUS
}

func promptArg(req *mcp.GetPromptRequest, name string, required bool) (string, error) {
	v := strings.TrimSpace(req.Params.Arguments[name])
	if v == "" && !required {
		return "", nil
	}
	if !promptID.MatchString(v) {
		return "", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: name + " must be an id, as spaces_list and pages_query give it"}
	}
	return v, nil
}

func promptResult(desc, text string) *mcp.GetPromptResult {
	return &mcp.GetPromptResult{Description: desc, Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: text}}}}
}

// spaceClause is how a prompt names the space in a call: "" in single-user
// mode, where it may be left out.
func spaceClause(space string) string {
	if space == "" {
		return ""
	}
	return `space "` + space + `", `
}

// spaceName is how a prompt speaks of its space: with the id when it has one.
func spaceName(space, with, without string) string {
	if space == "" {
		return without
	}
	return with + space
}

func (t *mcpTools) summarizePrompt(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	id, err := promptArg(req, "id", true)
	if err != nil {
		return nil, err
	}
	space, err := promptArg(req, "space", false)
	if err != nil {
		return nil, err
	}
	sc := spaceClause(space)
	if promptLang(ctx) == locale.ZhCN {
		return promptResult("总结一个页面", "请总结页面 "+id+"。先用 page_get（"+sc+`id "`+id+`"`+"）读这个页面；正文很长时，用返回的 next 作为 offset 继续读，直到 next 为 null。"+
			"再用 page_backlinks（"+sc+`id "`+id+`"`+"）看哪些页面链接到它。然后用几句话概括这个页面，并说明链接到它的页面各自为什么引用它。不要修改任何内容。"), nil
	}
	return promptResult("Summarise a page", "Summarise the page "+id+". First read it with page_get ("+sc+`id "`+id+`"`+"); a long body comes in pieces, so repeat with offset = next until next is null. "+
		"Then list the pages that link to it with page_backlinks ("+sc+`id "`+id+`"`+"). Write a short summary of the page and say why each page that links to it does. Do not change anything."), nil
}

func (t *mcpTools) dailyPrompt(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	space, err := promptArg(req, "space", false)
	if err != nil {
		return nil, err
	}
	today := t.s.now().UTC().Format(time.DateOnly)
	sc := spaceClause(space)
	if promptLang(ctx) == locale.ZhCN {
		return promptResult("今天的笔记", "在"+spaceName(space, "空间 ", "这个空间")+"的收件箱里找今天（"+today+"）的页面。先用 spaces_list 看这个空间的收件箱文件夹，"+
			"再用 pages_query（"+sc+`folder 为收件箱，createdFrom "`+today+`"`+"）找今天建立的页面。找到了就用 page_get 读出来给我看；"+
			"没有就告诉我没有，并说明可以用 page_create（"+sc+`folder 为收件箱，title "`+today+`"`+"）新建一个，等我同意后再建。"), nil
	}
	return promptResult("Today's note", "Find today's page ("+today+") in the inbox of "+spaceName(space, "the space ", "the space")+". First see which folder is the space's inbox with spaces_list, "+
		"then look for pages created today with pages_query ("+sc+`folder = the inbox, createdFrom "`+today+`"`+"). If there is one, read it with page_get and show it. "+
		"If there is none, say so and explain that page_create ("+sc+`folder = the inbox, title "`+today+`"`+") makes it; do not create it unless I say so."), nil
}
