package spaces

import (
	"context"
	"errors"

	"petalbook.app/server/internal/store"
)

// InviteNote is the payload of the notification "invite": of an invitation to a
// space, or of having been added to one.
type InviteNote struct {
	Space   string `json:"space"`
	Role    string `json:"role"`
	By      string `json:"by"`
	ByID    string `json:"byId"`
	Invited bool   `json:"invited,omitempty"`
}

// PageSharedNote is the payload of "page_shared". Title is left out of an
// invitation: it opens nothing yet.
type PageSharedNote struct {
	Space      string `json:"space"`
	Page       string `json:"page"`
	Title      string `json:"title"`
	Access     string `json:"access"`
	By         string `json:"by"`
	ByID       string `json:"byId"`
	ByUsername string `json:"byUsername"`
	Invited    bool   `json:"invited"`
}

// maxWaitingTold is how many invitations of each sort a proved address is told of,
// the newest: the lists have the others.
const maxWaitingTold = 50

// TellWaiting writes the notices of the invitations to spaces and pages that wait
// for an address (EmailKey), to the person who holds it now: when they were invited
// nobody could be told. Only what they could accept is told.
func (m *Manager) TellWaiting(ctx context.Context, key string) error {
	if m.single != nil {
		return nil
	}
	q, now := m.opt.Store.Q(), m.opt.Now()
	l, err := store.WaitingSpaceInvites(ctx, q, key, now, maxWaitingTold)
	if err != nil {
		return err
	}
	for n := len(l) - 1; n >= 0; n-- { // the newest last, as they came
		i := l[n]
		if err := store.NotifyUserFrom(ctx, q, i.By.ID, "", i.User.ID, store.NotifyInvite, i.SpaceID, InviteNote{Space: i.SpaceName, Role: i.Role, By: i.By.Name, ByID: i.By.ID, Invited: true}, now); err != nil {
			return err
		}
	}
	user, err := store.EmailHolder(ctx, q, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	pages, err := store.WaitingPageInvites(ctx, q, user, key, now, maxWaitingTold)
	if err != nil {
		return err
	}
	for n := len(pages) - 1; n >= 0; n-- {
		i := pages[n]
		if _, err := m.InviteToPage(ctx, user, i.SpaceID, i.PageID); errors.Is(err, ErrNotFound) {
			continue // the page is gone, or the settings do not open it any more
		} else if err != nil {
			return err
		}
		access := "read"
		if i.Edit {
			access = "edit"
		}
		note := PageSharedNote{Space: i.SpaceID, Page: i.PageID, Access: access, By: i.ByName, ByID: i.ByID, ByUsername: i.ByUsername, Invited: true}
		if err := store.NotifyUserFrom(ctx, q, i.ByID, store.DefaultTenantID, user, store.NotifyPageShared, i.SpaceID+"/"+i.PageID, note, now); err != nil {
			return err
		}
	}
	return nil
}
