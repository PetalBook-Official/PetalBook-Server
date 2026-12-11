package api

import (
	"net/http"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/github"
)

// Device code sign-in for connecting GitHub (docs/api.md, "Identity additions",
// "GitHub"): where no browser can come back to the server (the local engine, a
// terminal), the person is shown a code to enter on GitHub, and their client
// polls until they have approved. The flow is the caller's own: the poll finds
// it by who asks, never by anything the client sends.
var githubDeviceRoutes = []route{
	{"POST", "/api/connections/{provider}/device", signedIn.always(), true, false, false, (*server).connDeviceStart},
	{"POST", "/api/connections/{provider}/device/poll", signedIn.always(), true, false, false, (*server).connDevicePoll},
}

func init() { routeTable = append(routeTable, githubDeviceRoutes...) }

func (s *server) connDeviceStart(c *call) {
	svc, ok := s.githubServiceFor(c, c.r.PathValue("provider"))
	if !ok {
		return
	}
	start, err := svc.StartDevice(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, http.StatusOK, struct {
		UserCode        string `json:"userCode"`
		VerificationURI string `json:"verificationUri"`
		Interval        int    `json:"interval"`
		ExpiresIn       int    `json:"expiresIn"`
	}{start.UserCode, start.VerificationURI, start.Interval, start.ExpiresIn})
}

func (s *server) connDevicePoll(c *call) {
	svc, ok := s.githubServiceFor(c, c.r.PathValue("provider"))
	if !ok {
		return
	}
	poll, err := svc.PollDevice(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	if !poll.Done {
		// Still waiting for the person: 202 with the code of the wait, and the
		// seconds to leave before the next poll.
		writeJSON(c.w, http.StatusAccepted, struct {
			Error    string `json:"error"`
			Message  string `json:"message"`
			Interval int    `json:"interval"`
		}{github.CodeDeviceFlowPending, "Waiting for the approval on GitHub.", poll.Interval})
		return
	}
	in, err := svc.Info(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if in.Connection != nil {
		s.audit(c, auth.AuditEvent{Kind: "account_connected", Actor: c.user().ID, User: c.user().ID,
			Detail: map[string]any{"provider": svc.ID(), "login": in.Connection.Login, "via": "device"}})
	}
	writeJSON(c.w, http.StatusOK, struct {
		Connected  bool            `json:"connected"`
		Connection *connectionResp `json:"connection"`
	}{true, toConnection(in.Connection)})
}
