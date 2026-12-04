package api

import "petalbook.app/server/internal/localapi"

// The plumbing and the resources the handlers share with the engine live in
// internal/localapi; these names keep the server's handlers reading as they
// did.

type (
	errorBody            = localapi.ErrorBody
	repoRefResp          = localapi.RepoRef
	codedError           = localapi.CodedError
	statusWriter         = localapi.StatusWriter
	badQuery             = localapi.BadQuery
	pageResp             = localapi.PageResp
	summaryResp          = localapi.SummaryResp
	draftResp            = localapi.DraftResp
	committedResp        = localapi.CommittedResp
	draftConflictBody    = localapi.DraftConflictBody
	pinsResp             = localapi.PinsResp
	templateResp         = localapi.TemplateResp
	typeResp             = localapi.TypeResp
	typeFieldResp        = localapi.TypeFieldResp
	viewsResp            = localapi.ViewsResp
	spaceResp            = localapi.Space
	spaceStorageResp     = localapi.SpaceStorage
	remoteNote           = localapi.RemoteNote
	errPinsMoved         = localapi.ErrPinsMoved
	historyItemResp      = localapi.HistoryItemResp
	viewList             = localapi.ViewList
	templateDefaultsResp = localapi.TemplateDefaultsResp
)

var (
	writeJSON          = localapi.WriteJSON
	writeError         = localapi.WriteError
	writeCoded         = localapi.WriteCoded
	rfc3339            = localapi.RFC3339
	nonNil             = localapi.NonNil
	loopbackHost       = localapi.LoopbackHost
	toPage             = localapi.ToPage
	toSaved            = localapi.ToSaved
	toSummary          = localapi.ToSummary
	toPins             = localapi.ToPins
	toTemplateDefaults = localapi.ToTemplateDefaults
	toTemplate         = localapi.ToTemplate
	toType             = localapi.ToType
	toViews            = localapi.ToViews
	viewsConflict      = localapi.ViewsConflict
	tooLarge           = localapi.TooLarge
	fileTooLargeBody   = localapi.FileTooLargeBody
	sizeText           = localapi.SizeText
	bearerToken        = localapi.BearerToken
	parseListQuery     = localapi.ParseListQuery
	wantsPins          = localapi.WantsPins
	pinsPage           = localapi.PinsPage
	pinsCursor         = localapi.PinsCursor
	noneMatch          = localapi.NoneMatch
)

// OriginOf returns scheme://host[:port], lower case, of a URL.
func OriginOf(raw string) string { return localapi.OriginOf(raw) }

// NormalizeOrigin lower-cases an origin and drops a trailing slash.
func NormalizeOrigin(o string) string { return localapi.NormalizeOrigin(o) }
