package localapi

import (
	"context"
	"net/http"

	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/userstate"
)

// Call is a request after its host has decided it may proceed: who is asking
// and which space. A handler reads both from here and never decides either.
type Call struct {
	W http.ResponseWriter
	R *http.Request
	// UserID is the person asking; "" on a public route without a caller.
	UserID string
	// Tenant is the tenant the request acts in; "" in the engine, which has none.
	Tenant string
	// Space is the {space} of a space route, opened for the caller.
	Space *Opened
	// ViewAs: the call is an administrator's view as a person (the server's
	// alone). It reads what the person may read, but never the person's own
	// drafts.
	ViewAs bool
	// Host is the host's own value for the request (the server's call); the
	// handlers never read it, only the host's methods do.
	Host any
}

// Opened is the space of a space route, as its host opened it for the caller.
type Opened struct {
	Space *space.Space
	// ID, Name and Inbox are the space's; Tenant is the tenant it is in.
	ID, Name, Inbox, Tenant string
	// CanManage: the caller holds the manage permission in the space (what a
	// type change asks). ViaAdmin: the caller reached the space as an
	// administrator, not as its member (favourites are a member's). IndexOnly:
	// the space was opened for its index alone (an evicted space, not restored).
	CanManage, ViaAdmin, IndexOnly bool
}

// ReadKind is what a handler tells its host a caller opened (Host.Opened).
type ReadKind int

const (
	// ViewBodies: a listing that reads the text of its pages.
	ViewBodies ReadKind = iota + 1
	// ViewPage and ViewFile come before the thing is looked for: an
	// administrator's view of it is noted whether or not it is there.
	ViewPage
	ViewFile
	// ReadPage, ReadFile and DownloadFile come once the thing is found: a
	// page is read; a file is shown in place, or sent as a download.
	ReadPage
	ReadFile
	DownloadFile
)

// Read is what a caller opened: a page by its id, a file by its path.
type Read struct {
	Kind    ReadKind
	Subject string
}

// Host is what the handlers ask of the program that runs them: the server
// (accounts and single-user mode) or the engine (local.go). Every method is
// given the call and nothing else of the handler, and none runs inside a
// transaction of State, so a host reads its settings outside every one.
type Host interface {
	// Author is who a change by the caller is credited to in the space's
	// history. Called only when something is written: the server notes a
	// person's first write.
	Author(c *Call) space.Author
	// FileLimit is the largest file a write by the caller may create.
	FileLimit(c *Call) int64
	// Room says whether the caller's space may grow by extra bytes: an error
	// when a quota would be crossed, nil when there is room.
	Room(c *Call, extra int64) error
	// Opened notes that the caller opened or downloaded something, for the
	// audit of reads and of views: nothing in the engine, which has no audit.
	Opened(c *Call, what Read)
	// DailyOwn says whether the caller's space may have a daily source of its
	// own (what GET …/daily/settings reports as in effect).
	DailyOwn(c *Call) (bool, error)
	// Daily is the administrators' part of the daily text, read before the
	// space's own source is.
	Daily(c *Call) (Daily, error)
	// Session is the body of GET /api/session: who is asking, as the host
	// knows them.
	Session(c *Call) (any, error)
	// Spaces are the caller's spaces, as GET /api/meta and GET /api/spaces
	// list them.
	Spaces(c *Call) ([]Space, error)
	// Fail answers err when it is one of the host's own error types, and
	// reports whether it did; the handlers answer the rest (Fail).
	Fail(w http.ResponseWriter, err error) bool
}

// State is where a person's own state is kept (drafts, favourites, folder
// moves, the marks of notifications): the server's state database, or the
// engine's own file.
type State interface {
	// Q runs queries outside a transaction.
	Q() userstate.Q
	// Tx runs fn in one transaction, committed when it returns nil. lockUser,
	// when not "", is the person whose state fn reads and then changes: the
	// host keeps two such transactions of one person from interleaving. fn is
	// given the transaction alone, never the call or the host, so nothing it
	// does can read a setting while the transaction is open.
	Tx(ctx context.Context, lockUser string, fn func(q userstate.Q) error) error
}
