package api

// Last days for repositories: telling of them, prolonging them and the lists of
// who is not done (docs/api.md, "Prolonging a last day" and "Who is not done").

import (
	"context"
	"errors"
	"net/http"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// TellStorageDue tells those concerned of the last days that have come.
func (h *Handler) TellStorageDue(ctx context.Context) error { return h.s.due.Tell(ctx) }

// RunStorageDue does it once an hour until ctx ends.
func (h *Handler) RunStorageDue(ctx context.Context) { h.s.due.Run(ctx) }

var errEarlierDay = errors.New("an earlier day than the one given")

// adminPutStorageExtension moves the last day of a person or an organization.
func (s *server) adminPutStorageExtension(c *call) {
	var req struct {
		Kind  string `json:"kind"`
		ID    string `json:"id"`
		Until string `json:"until"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	invalid := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	ctx := c.r.Context()
	until, err := time.Parse(time.RFC3339, req.Until)
	if err != nil {
		invalid("until is a time as of RFC 3339.")
		return
	}
	until = until.UTC().Truncate(time.Millisecond)
	now := s.now()
	if !until.After(now) {
		invalid("until is in the future.")
		return
	}
	q := s.opt.Store.Q()
	switch req.Kind {
	case store.SubjectUser:
		_, err = store.GetUser(ctx, q, store.AllTenants(), req.ID)
	case store.SubjectTenant:
		if req.ID == store.DefaultTenantID {
			invalid("The spaces of the default organization are its people's: prolong a person's.")
			return
		}
		_, err = store.GetTenant(ctx, q, req.ID)
	default:
		invalid("kind is user or tenant.")
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such person or organization.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	notes, assets := s.spaces.RemotePolicy(), s.spaces.AttachmentsPolicy()
	before, err := store.DueSpacesOf(ctx, q, notes, assets, req.Kind, req.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var from time.Time
	err = s.opt.Store.Tx(ctx, func(q store.Q) error {
		var err error
		if from, err = store.ProlongedUntil(ctx, q, req.Kind, req.ID); err != nil {
			return err
		}
		set, err := store.Prolong(ctx, q, req.Kind, req.ID, until)
		if err == nil && !set {
			err = errEarlierDay
		}
		return err
	})
	if errors.Is(err, errEarlierDay) {
		invalid("until is not before the day given already.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// The day is given from here on: what follows does not undo it.
	ctx = context.WithoutCancel(ctx)
	if _, err := s.spaces.StoragePolicyChanged(ctx); err != nil {
		s.log.Warn("could not count the spaces by their last day", "error", err)
	}
	after, err := store.DueSpacesOf(ctx, q, notes, assets, req.Kind, req.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	was := map[string]store.DueSpace{}
	for _, d := range before {
		was[d.ID] = d
	}
	passed := func(d store.DueSpace) bool {
		return !d.Notes.IsZero() && now.After(d.Notes) || !d.Assets.IsZero() && now.After(d.Assets)
	}
	var moved []store.DueSpace
	writable := 0
	for _, d := range after {
		if old, ok := was[d.ID]; ok && (!old.Notes.Equal(d.Notes) || !old.Assets.Equal(d.Assets)) {
			moved = append(moved, d)
			if passed(old) && !passed(d) {
				writable++
			}
		}
	}
	detail := map[string]any{"kind": req.Kind, "id": req.ID, "from": nil, "to": until.Format(time.RFC3339), "spaces": len(moved)}
	if !from.IsZero() {
		detail["from"] = from.UTC().Format(time.RFC3339)
	}
	s.audit(c, auth.AuditEvent{Kind: "storage_deadline_extended", Actor: c.user().ID, Detail: detail})
	if err := s.due.Extended(ctx, moved); err != nil {
		s.log.Warn("could not tell of a prolonged last day", "error", err)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Until    string `json:"until"`
		Spaces   int    `json:"spaces"`
		Writable int    `json:"writable"`
	}{until.Format(time.RFC3339), len(moved), writable})
}
