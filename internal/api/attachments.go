package api

import (
	"context"
	"strconv"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Attachments no page refers to (Core's docs/api.md, "Attachments no page
// refers to"). The routes are Core's handlers, which decide what may go and
// remove it in one commit; the server's part is what they tell it afterwards:
// the audit row (the files are the person's, so who removed or put back how
// many is kept), and the space's size, which changed and is measured again by
// the background measurement like any other change, with no counting of its
// own.

var (
	_ localapi.AttachmentsObserver = serverHost{}
	_ localapi.AttachmentsRestorer = serverHost{}
)

func attachmentBytes(fs []space.AttachmentFile) int64 {
	var n int64
	for _, f := range fs {
		n += f.Bytes
	}
	return n
}

// AttachmentsRemoved is told after a cleanup removed files (none for a dry run
// or a cleanup that kept everything).
func (h serverHost) AttachmentsRemoved(c *localapi.Call, removed []space.AttachmentFile, commit string) {
	sc := callOf(c)
	h.s.audit(sc, auth.AuditEvent{Kind: "attachments_removed", Actor: sc.user().ID, Tenant: sc.sp.Info.TenantID,
		Detail: map[string]any{"space": sc.sp.Info.ID, "count": len(removed), "bytes": attachmentBytes(removed), "commit": commit}})
	h.queueSize(sc)
}

// AttachmentsRestored is told after files were put back.
func (h serverHost) AttachmentsRestored(c *localapi.Call, restored []space.AttachmentFile) {
	sc := callOf(c)
	h.s.audit(sc, auth.AuditEvent{Kind: "attachments_restored", Actor: sc.user().ID, Tenant: sc.sp.Info.TenantID,
		Detail: map[string]any{"space": sc.sp.Info.ID, "count": len(restored), "bytes": attachmentBytes(restored)}})
	h.queueSize(sc)
}

// queueSize has the space measured again at the next turn of the background
// measurement, which is where its size, and with it the usage of its owner and
// its organisation, is counted.
func (h serverHost) queueSize(sc *call) {
	if err := h.s.spaces.QueueSize(sc.r.Context(), sc.sp.Info.ID); err != nil {
		h.s.log.Warn("could not queue the measurement of a space after its attachments changed", "space", sc.sp.Info.ID, "error", err)
	}
}

// freesRoom is the handler of a route that may remove files of the space (a
// page or a folder deleted): afterwards, whatever the answer, what the uploads
// know of the space's size is forgotten, so an upload refused for want of room
// sees the room at once (spaces.Manager.RoomFreed).
func freesRoom(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		defer func() {
			if c.sp != nil {
				s.spaces.RoomFreed(c.sp.Info.ID)
			}
		}()
		h(s, c)
	}
}

// The automatic cleanup's setting (Core's docs/api.md, "Automatic cleanup"): the
// space's own values are a row of the state database (store.GetAutoClean), the
// layers above it the site's and the tenant's settings (settings.AutoCleanupRule,
// cached: no query). Single-user mode has no layers above: off, 30 days.

// autoCleanRule is what the layers above a space of the tenant say.
func (s *server) autoCleanRule(ctx context.Context, tenant string) (space.AutoCleanupRule, error) {
	if s.single {
		return space.AutoCleanupRule{Days: space.AutoCleanupDefaultDays}, nil
	}
	return s.settings.AutoCleanupRule(ctx, tenant)
}

// AutoCleanup is the space's own values and the rule above them.
func (h serverHost) AutoCleanup(c *localapi.Call) (space.AutoCleanupSetting, space.AutoCleanupRule, error) {
	ctx := c.R.Context()
	own, err := store.GetAutoClean(ctx, h.s.opt.Store.Q(), c.Space.ID)
	if err != nil {
		return space.AutoCleanupSetting{}, space.AutoCleanupRule{}, err
	}
	rule, err := h.s.autoCleanRule(ctx, c.Tenant)
	return space.AutoCleanupSetting{Enabled: own.Enabled, Days: own.Days}, rule, err
}

// SetAutoCleanup stores a change of the space's own values, after the layers
// above have been asked: a value they lock is 409 setting_locked, one outside
// what they allow 409 setting_restricted. Clearing a value (null: follow again)
// is always allowed.
func (h serverHost) SetAutoCleanup(c *localapi.Call, ch space.AutoCleanupChange) error {
	ctx := c.R.Context()
	rule, err := h.s.autoCleanRule(ctx, c.Tenant)
	if err != nil {
		return err
	}
	if ch.EnabledSet && ch.Enabled != nil {
		switch {
		case rule.EnabledLocked:
			return &settings.Error{Code: settings.CodeLocked, Msg: "Whether attachments are cleaned up automatically is set by the administrators."}
		case *ch.Enabled && rule.EnabledOnlyOff:
			return &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow automatic cleanup in this space."}
		}
	}
	if ch.DaysSet && ch.Days != nil {
		switch {
		case rule.DaysLocked:
			return &settings.Error{Code: settings.CodeLocked, Msg: "The days before an attachment is cleaned up are set by the administrators."}
		case *ch.Days > rule.Max():
			return &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators allow at most " + strconv.Itoa(rule.Max()) + " days."}
		}
	}
	now, err := store.SetAutoClean(ctx, h.s.opt.Store.Q(), c.Space.ID,
		store.AutoCleanChange{Enabled: ch.Enabled, EnabledSet: ch.EnabledSet, Days: ch.Days, DaysSet: ch.DaysSet})
	if err != nil {
		return err
	}
	sc := callOf(c)
	detail := map[string]any{"space": sc.sp.Info.ID, "enabled": nil, "days": nil}
	if now.Enabled != nil {
		detail["enabled"] = *now.Enabled
	}
	if now.Days != nil {
		detail["days"] = *now.Days
	}
	h.s.audit(sc, auth.AuditEvent{Kind: "attachments_auto_cleanup_changed", Actor: sc.user().ID, Tenant: sc.sp.Info.TenantID, Detail: detail})
	return nil
}
