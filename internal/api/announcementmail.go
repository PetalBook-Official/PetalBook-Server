package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// The e-mail of the site's announcements in the console (stop, continue, try
// again, the failures, a trial to oneself), the ones set for a time, and the
// link that switches product news off. The sending itself is internal/announce's.

const (
	announcementResumeRoute = "POST /api/admin/announcements/{id}/mail/resume"
	announcementRetryRoute  = "POST /api/admin/announcements/{id}/mail/retry"
	unsubscribeRoute        = "POST /api/mail/unsubscribe/{token}"
)

var announcementMailRoutes = []route{
	{"POST", "/api/admin/announcements/{id}/test", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminTestAnnouncement},
	{"POST", "/api/admin/announcements/{id}/cancel", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminCancelAnnouncement},
	{"POST", "/api/admin/announcements/{id}/mail/stop", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminStopAnnouncementMail},
	{"POST", "/api/admin/announcements/{id}/mail/resume", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminResumeAnnouncementMail},
	{"POST", "/api/admin/announcements/{id}/mail/retry", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminRetryAnnouncementMail},
	{"GET", "/api/admin/announcements/{id}/failures", needs(authz.SiteAnnouncementsManage).always(), true, false, false, (*server).adminAnnouncementFailures},
	{"POST", "/api/mail/unsubscribe", public.always(), true, false, false, (*server).unsubscribe},
	{"POST", "/api/mail/unsubscribe/{token}", public.always(), true, false, false, (*server).unsubscribeOneClick},
}

func init() {
	routeTable = append(routeTable, announcementMailRoutes...)
	highRiskRoutes[announcementResumeRoute] = true
	highRiskRoutes[announcementRetryRoute] = true
}

// oneClick is the request a mail program sends to switch product news off: a
// form from anywhere, with no cookie read, that can do nothing else.
func oneClick(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/mail/unsubscribe/")
	return ok && r.Method == http.MethodPost && rest != "" && !strings.Contains(rest, "/")
}

// --- the console --------------------------------------------------------------------------

func (s *server) adminTestAnnouncement(c *call) {
	var req struct {
		Lang string `json:"lang"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	t, has := a.Texts[req.Lang]
	if !has || strings.TrimSpace(t.Title) == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "The announcement has no text in that language.")
		return
	}
	sent, message, err := s.auth.TestAnnouncement(c.r.Context(), a, req.Lang, c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}{sent, message})
}

func (s *server) adminCancelAnnouncement(c *call) {
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	err := store.UnscheduleAnnouncement(c.r.Context(), s.opt.Store.Q(), a.ID, false, s.now())
	if errors.Is(err, store.ErrAnnouncementChanged) {
		announcementState(c.w, a.State, "Only a scheduled announcement can be canceled.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.auditAnnouncement(c, auth.AuditEvent{Kind: "announcement_canceled"}, a, nil)
	s.answerAnnouncement(c, http.StatusOK, a.ID)
}

// changeMail runs change on the sending of a live announcement and answers it;
// refused says why change found nothing to do.
func (s *server) changeMail(c *call, ev auth.AuditEvent, refused string, change func(ctx context.Context, q store.Q, id string) (bool, error)) {
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	ctx := c.r.Context()
	done := false
	if a.State == store.AnnouncementLive {
		if err := s.opt.Store.Tx(ctx, func(q store.Q) (err error) {
			done, err = change(ctx, q, a.ID)
			return err
		}); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	if !done {
		announcementState(c.w, a.State, refused)
		return
	}
	more := map[string]any{}
	if m, err := store.GetAnnouncementMail(ctx, s.opt.Store.Q(), a.ID); err == nil {
		more["sent"], more["failed"], more["total"] = m.Sent, m.Failed, m.Total
	}
	s.auditAnnouncement(c, ev, a, more)
	if s.mailer != nil {
		s.mailer.Wake()
	}
	s.answerAnnouncement(c, http.StatusOK, a.ID)
}

func (s *server) adminStopAnnouncementMail(c *call) {
	s.changeMail(c, auth.AuditEvent{Kind: "announcement_mail_stopped"}, "No e-mail of it is being sent.", func(ctx context.Context, q store.Q, id string) (bool, error) {
		return store.StopAnnouncementMail(ctx, q, id, s.now())
	})
}

func (s *server) adminResumeAnnouncementMail(c *call) {
	s.changeMail(c, auth.AuditEvent{Kind: "announcement_mail_resumed"}, "Only e-mail stopped within the last 7 days can be continued.", func(ctx context.Context, q store.Q, id string) (bool, error) {
		return store.ResumeAnnouncementMail(ctx, q, id, s.now())
	})
}

func (s *server) adminRetryAnnouncementMail(c *call) {
	// Tried once more: the count stands at the last try already.
	s.changeMail(c, auth.AuditEvent{Kind: "announcement_mail_resumed"}, "There is nothing to send again, or the e-mail is not over.", func(ctx context.Context, q store.Q, id string) (bool, error) {
		return store.RetryAnnouncementMail(ctx, q, id, 2, s.now())
	})
}

func (s *server) adminAnnouncementFailures(c *call) {
	limit, present, ok := intParam(c, "limit", 1, 100)
	if !ok {
		return
	}
	if !present {
		limit = 50
	}
	after := ""
	if v := c.r.URL.Query().Get("cursor"); v != "" {
		if after, ok = readCursor(v); !ok {
			writeError(c.w, http.StatusBadRequest, "invalid", "That is not a cursor.")
			return
		}
	}
	a, ok := s.announcement(c, c.r.PathValue("id"))
	if !ok {
		return
	}
	rows, err := store.AnnouncementFailures(c.r.Context(), s.opt.Store.Q(), a.ID, after, limit)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type failure struct {
		User   namedID `json:"user"`
		Reason string  `json:"reason"`
		Detail string  `json:"detail"`
		At     string  `json:"at"`
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = base64.RawURLEncoding.EncodeToString([]byte(rows[limit-1].UserID))
	}
	items := []failure{}
	for _, f := range rows {
		name := f.Name
		if name == "" {
			name = f.Username
		}
		items = append(items, failure{namedID{ID: f.UserID, Name: name, Email: f.Email}, f.Reason, f.Detail, rfc3339(f.At)})
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []failure `json:"items"`
		Next  string    `json:"next"`
	}{items, next})
}

// --- those set for a time --------------------------------------------------------------------

func (s *server) wakeScheduler() {
	select {
	case s.scheduled <- struct{}{}:
	default:
	}
}

// sendDue sends the scheduled ones whose time came and says how long until the
// next look.
func (s *server) sendDue(ctx context.Context) time.Duration {
	due, next, err := store.ScheduledAnnouncements(ctx, s.opt.Store.Q(), s.now())
	if err != nil {
		s.log.Warn("could not read the scheduled announcements", "error", err)
		return time.Minute
	}
	for _, id := range due {
		if err := s.sendScheduled(ctx, id); err != nil {
			s.log.Warn("could not send a scheduled announcement", "announcement", id, "error", err)
			return time.Minute
		}
	}
	// At most a minute: a clock that is set is followed.
	if next.IsZero() {
		return time.Minute
	}
	return min(max(next.Sub(s.now()), time.Second), time.Minute)
}

// sendScheduled sends one, or makes it a draft again: when it is more than 6
// hours late ("maintenance tonight" is not told tomorrow), when who set it may
// no longer send, or when it can no longer be sent.
func (s *server) sendScheduled(ctx context.Context, id string) error {
	a, err := store.GetAnnouncement(ctx, s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) || err == nil && a.State != store.AnnouncementScheduled {
		return nil
	}
	if err != nil {
		return err
	}
	audit := func(ev auth.AuditEvent, more map[string]any) {
		detail := map[string]any{"id": a.ID, "kind": a.Kind, "audience": a.Audience, "conditions": conditionsOf(a), "title": a.Texts[a.Lang].Title, "scheduled": true}
		for k, v := range more {
			detail[k] = v
		}
		ev.Actor, ev.Tenant, ev.Detail = a.SentBy, "-", detail
		s.auth.AuditIn(ctx, ev)
	}
	back := func(why string) error {
		err := store.UnscheduleAnnouncement(ctx, s.opt.Store.Q(), a.ID, true, s.now())
		if errors.Is(err, store.ErrAnnouncementChanged) {
			return nil
		}
		if err == nil {
			s.log.Warn("a scheduled announcement was not sent and is a draft again", "announcement", a.ID, "reason", why)
			audit(auth.AuditEvent{Kind: "announcement_canceled"}, map[string]any{"reason": why})
		}
		return err
	}
	if s.now().Sub(a.PublishAt) > scheduleMissed {
		return back("missed")
	}
	u, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), a.SentBy)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err != nil || u.Disabled || !u.IsSiteAdmin() {
		return back("permission")
	}
	if len(problemsOf(a)) > 0 {
		return back("problems")
	}
	err = s.publishAnnouncement(ctx, a, audit)
	switch {
	case errors.Is(err, errTooManyLive):
		return back("too_many_live")
	case errors.Is(err, store.ErrAnnouncementChanged):
		return nil
	}
	return err
}

// RunAnnouncements sends the scheduled announcements when their time comes, and
// the e-mail of the sent ones, until ctx ends. The serving process runs it.
func (h *Handler) RunAnnouncements(ctx context.Context) {
	s := h.s
	if s.mailer == nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.mailer.Run(ctx)
	}()
	defer wg.Wait()
	for ctx.Err() == nil {
		t := time.NewTimer(s.sendDue(ctx))
		select {
		case <-ctx.Done():
		case <-s.scheduled:
		case <-t.C:
		}
		t.Stop()
	}
}

// --- switching product news off ----------------------------------------------------------------

const maxUnsubscribesPerHour = 60

func (s *server) unsubscribeAllowed(c *call) bool {
	s.unsubscribes.once.Do(func() { s.unsubscribes.tries = ratelimit.NewWindow(4000, time.Hour, ratelimit.EvictFree, s.now) })
	wait, ok := s.unsubscribes.tries.TakeAll(ratelimit.Cost{Key: s.auth.ClientAddr(c.r), Limit: maxUnsubscribesPerHour})
	if !ok {
		s.fail(c.w, auth.TooSoon(wait))
	}
	return ok
}

// switchNewsOff answers the same whatever the token is. A good one is never held
// back: mail providers ask from few addresses for many people. Wrong ones are
// counted by address.
func (s *server) switchNewsOff(c *call, token string) {
	ok, err := s.auth.Unsubscribe(c.r.Context(), token)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !ok && !s.unsubscribeAllowed(c) {
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// unsubscribe is the page's button.
func (s *server) unsubscribe(c *call) {
	var req struct {
		Token string `json:"token"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	s.switchNewsOff(c, req.Token)
}

// unsubscribeOneClick is what a mail program calls (RFC 8058).
func (s *server) unsubscribeOneClick(c *call) {
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, 1<<10)
	if err := c.r.ParseMultipartForm(1 << 10); err != nil && !errors.Is(err, http.ErrNotMultipart) ||
		len(c.r.PostForm["List-Unsubscribe"]) != 1 || c.r.PostForm.Get("List-Unsubscribe") != "One-Click" {
		writeError(c.w, http.StatusBadRequest, "invalid", "The body is List-Unsubscribe=One-Click.")
		return
	}
	s.switchNewsOff(c, c.r.PathValue("token"))
}
