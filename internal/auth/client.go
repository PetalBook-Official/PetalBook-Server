package auth

import (
	"context"
	"time"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// What a client says it is (internal/clientinfo). It is kept with its session and written on the rows of
// sign-ins, for diagnosis and counts. Which of the site's announcements a device is shown goes by what its request
// says; nothing ever decides a permission, a lifetime or a limit by it.

// clientEvery is the least time between two changes of what is kept of a session's client.
const clientEvery = time.Hour

// clientWriteTimeout bounds the write of a session's client: the request it is part of waits for it.
const clientWriteTimeout = 5 * time.Second

type clientInfoKey struct{}

// WithClientInfo says what the client of the request under ctx says it is.
func WithClientInfo(ctx context.Context, c clientinfo.Client) context.Context {
	return context.WithValue(ctx, clientInfoKey{}, c)
}

// ClientInfoFrom is what WithClientInfo put in ctx, the zero value when nothing.
func ClientInfoFrom(ctx context.Context) clientinfo.Client {
	c, _ := ctx.Value(clientInfoKey{}).(clientinfo.Client)
	return c
}

// stamped is the audit row of a sign-in with what the client says it is: "client" (platform.os for an app,
// web.browser for a browser) and, for an app, "clientVersion".
func stamped(ctx context.Context, ev AuditEvent) AuditEvent {
	c := ClientInfoFrom(ctx)
	if !c.Known() {
		return ev
	}
	if ev.Detail == nil {
		ev.Detail = map[string]any{}
	}
	ev.Detail["client"] = c.ID()
	if c.App() && c.Version != "" {
		ev.Detail["clientVersion"] = c.Version
	}
	return ev
}

// clientChange says whether what a request says of its client is to be written over what the session has, and
// makes *said what is to be written: a client not known yet, or a version not known yet, at once; any other
// change at most once an hour. What a request leaves unsaid changes nothing. s.cmu is held.
func (s *Service) clientChange(id string, has clientinfo.Client, said *clientinfo.Client, now time.Time) bool {
	if !said.Known() {
		return false
	}
	fills := !has.Known()
	if said.Platform == has.Platform {
		if said.Version == "" {
			said.Version = has.Version
		}
		if said.Build == "" {
			said.Build = has.Build
		}
		if said.OS == "" {
			said.OS = has.OS
		}
		fills = fills || has.Version == "" && said.Version != ""
	}
	if *said == has || !fills && now.Sub(s.clientWrote[id]) < clientEvery {
		return false
	}
	s.noteClientWritten(id, now)
	return true
}

// noteClientWritten remembers when a session's client was written. s.cmu is held.
func (s *Service) noteClientWritten(id string, now time.Time) {
	if len(s.clientWrote) >= maxCachedSessions {
		for k := range s.clientWrote {
			delete(s.clientWrote, k)
			break
		}
	}
	s.clientWrote[id] = now
}

// noteClient writes a session's client and counts it, also when the request at now has been given up: the cache
// says already that it is done. When it fails, what the cache has of the session is dropped, so the next request
// reads what is stored and tries again, whatever other requests made of the cached copy meanwhile.
func (s *Service) noteClient(ctx context.Context, use store.ClientUse) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), clientWriteTimeout)
	defer cancel()
	err := s.st.NoteClientUse(ctx, use)
	if err == nil {
		return
	}
	s.log.Warn("could not record a session's client", "error", err)
	s.cmu.Lock()
	defer s.cmu.Unlock()
	s.gen++ // a request that holds a copy does not put it back
	delete(s.sessions, use.SessionID)
	if use.Write && s.clientWrote[use.SessionID].Equal(use.At) {
		delete(s.clientWrote, use.SessionID)
	}
}

// usageOn says whether use is counted (the setting usage.overview); a read of the settings' cache.
func (s *Service) usageOn(ctx context.Context) bool {
	st := s.settings.Load()
	if st == nil {
		return true
	}
	e, err := st.Get(ctx, "", settings.UsageOverview)
	if err != nil {
		return true
	}
	on, ok := e.Value.(bool)
	return !ok || on
}
