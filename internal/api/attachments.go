package api

import (
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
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
