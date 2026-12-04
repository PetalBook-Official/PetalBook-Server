package store

import "petalbook.app/core/client/userstate"

// The rows of a person's own state (drafts, favourites, folder moves, the
// marks of notifications) and the statements that read and change them are
// Core's client/userstate's, which the engine's own file runs as well. These names
// keep the server's callers as they were; what needs an account or a space's
// tenant (the writers of notifications, the lock of favourites) stays here.

type (
	Draft         = userstate.Draft
	DraftConflict = userstate.DraftConflict
	Favorite      = userstate.Favorite
	FolderMove    = userstate.FolderMove
	Notification  = userstate.Notification
	NotifyFilter  = userstate.NotifyFilter
)

// draftCols are the columns of a draft (the joins of PageDrafts and
// SpaceDrafts add the username to them).
const draftCols = userstate.DraftCols

// Kinds of favourite, and the most one person has in one space.
const (
	FavPage      = userstate.FavPage
	FavFolder    = userstate.FavFolder
	FavView      = userstate.FavView
	MaxFavorites = userstate.MaxFavorites
)

// ErrFavoritesFull is the refusal of a favourite beyond MaxFavorites.
var ErrFavoritesFull = userstate.ErrFavoritesFull

var (
	GetDraft           = userstate.GetDraft
	UserDrafts         = userstate.UserDrafts
	PutDraft           = userstate.PutDraft
	DeleteDraft        = userstate.DeleteDraft
	DeleteDraftVersion = userstate.DeleteDraftVersion
	DeletePageDrafts   = userstate.DeletePageDrafts
	HoldDraft          = userstate.HoldDraft
	DelayDraft         = userstate.DelayDraft
	DueDrafts          = userstate.DueDrafts
	RescheduleDrafts   = userstate.RescheduleDrafts

	ListFavorites        = userstate.ListFavorites
	AddFavorite          = userstate.AddFavorite
	RemoveFavorite       = userstate.RemoveFavorite
	OrderFavorites       = userstate.OrderFavorites
	MoveFolderFavorites  = userstate.MoveFolderFavorites
	MoveTagViewFavorites = userstate.MoveTagViewFavorites
	SplitViewTarget      = userstate.SplitViewTarget
	RecordFolderMove     = userstate.RecordFolderMove
	PendingFolderMoves   = userstate.PendingFolderMoves
	DoneFolderMove       = userstate.DoneFolderMove

	ListNotifications        = userstate.ListNotifications
	UnreadCapped             = userstate.UnreadCapped
	MarkNotificationsRead    = userstate.MarkNotificationsRead
	MarkAllNotificationsRead = userstate.MarkAllNotificationsRead
	ListSeen                 = userstate.ListSeen
	SetSeen                  = userstate.SetSeen
	ForgetSeen               = userstate.ForgetSeen
)
