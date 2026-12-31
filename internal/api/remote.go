package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// remoteBodyLimit caps the bodies of the remote endpoints: an address and a token.
const remoteBodyLimit = 64 << 10

type credentialResp struct {
	Type        string `json:"type"`
	Username    string `json:"username,omitempty"`
	PublicKey   string `json:"publicKey,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	// A connection credential: the provider, how it syncs, and what it syncs.
	Provider       string        `json:"provider,omitempty"`
	Via            string        `json:"via,omitempty"`
	InstallationID *int64        `json:"installationId,omitempty"`
	Account        string        `json:"account,omitempty"`
	RepoID         *int64        `json:"repoId,omitempty"`
	User           *connUserResp `json:"user,omitempty"`
	Login          string        `json:"login,omitempty"`
	// Target is the organisation's storage target the repository was made at
	// (via is then "tenant").
	Target string `json:"target,omitempty"`
}

type connUserResp struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

type rewrittenResp struct {
	LastGood string `json:"lastGood"`
	Remote   string `json:"remote"`
}

type remoteResp struct {
	URL        string         `json:"url"`
	Branch     string         `json:"branch"`
	Provider   string         `json:"provider"`
	Credential credentialResp `json:"credential"`
	State      string         `json:"state"`
	LastSync   string         `json:"lastSync,omitempty"`
	Error      string         `json:"error"`
	ErrorCode  string         `json:"errorCode"`
	HostKey    string         `json:"hostKey,omitempty"`
	Rewritten  *rewrittenResp `json:"rewritten"`
	// Updates says how the space learns of changes made on the remote (5.6).
	Updates updatesResp `json:"updates"`
}

// updatesResp: mode "push" (told of each push: via "app" or "hook", the time
// of the last good delivery) or "poll" (reason says why).
type updatesResp struct {
	Mode         string `json:"mode"`
	Via          string `json:"via,omitempty"`
	LastDelivery string `json:"lastDelivery,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

func toRemote(v *spaces.RemoteView) remoteResp {
	r := remoteResp{URL: v.URL, Branch: v.Branch, Provider: v.Provider, State: v.State, Error: v.Error, ErrorCode: v.ErrorCode, HostKey: v.HostKey,
		Credential: credentialResp{Type: v.CredType, Username: v.Username, PublicKey: v.PublicKey, Fingerprint: v.Fingerprint}}
	if g := v.Connection; g != nil {
		c := &r.Credential
		c.Provider = v.Provider
		c.Via, c.Account, c.Login = g.Via, g.Account, g.Login
		repo := g.RepoID
		c.RepoID = &repo
		if g.Via == "app" {
			inst := g.InstallationID
			c.InstallationID = &inst
		} else {
			c.User = &connUserResp{ID: g.UserID, Username: g.Username}
		}
		if g.Target != "" {
			c.Via, c.Target = "tenant", g.Target
			if g.TargetSite {
				c.Via = "site" // the site's storage organisation, not the tenant's target
			}
		}
	}
	r.Updates = updatesResp{Mode: v.Updates.Mode, Via: v.Updates.Via, Reason: v.Updates.Reason}
	if !v.Updates.LastDelivery.IsZero() {
		r.Updates.LastDelivery = rfc3339(v.Updates.LastDelivery)
	}
	if !v.LastSync.IsZero() {
		r.LastSync = rfc3339(v.LastSync)
	}
	if v.Rewritten != nil {
		r.Rewritten = &rewrittenResp{LastGood: v.Rewritten.LastGood, Remote: v.Rewritten.Remote}
	}
	return r
}

func (s *server) getRemote(c *call) {
	v, err := s.spaces.Remote(c.r.Context(), c.sp)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toRemote(v))
}

func (s *server) remoteKey(c *call) {
	var req struct {
		Rotate bool `json:"rotate"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, remoteBodyLimit) {
		return
	}
	pub, fp, err := s.spaces.SSHKey(c.r.Context(), c.sp, req.Rotate)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		PublicKey   string `json:"publicKey"`
		Fingerprint string `json:"fingerprint"`
	}{pub, fp})
}

func (s *server) putRemote(c *call) {
	var req struct {
		URL        string `json:"url"`
		Branch     string `json:"branch"`
		Credential struct {
			Type     string `json:"type"`
			Username string `json:"username"`
			Token    string `json:"token"`
			Provider string `json:"provider"`
			Via      string `json:"via"`
		} `json:"credential"`
		Attachments json.RawMessage `json:"attachments"`
		StartAgain  bool            `json:"startAgain"`
		Create      *struct {
			Owner   string `json:"owner"`
			Name    string `json:"name"`
			Private *bool  `json:"private"`
		} `json:"create"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, remoteBodyLimit) {
		return
	}
	attachments, ok := connectAttachments(req.Attachments)
	if !ok {
		writeError(c.w, http.StatusBadRequest, "invalid", `Attachments is "stay", "repository", {"name": …} or {"url": …, "branch": …}.`)
		return
	}
	// Connecting reaches the network and may upload a whole history: it is a job,
	// waited for a moment here.
	wait := s.connectAnswer()
	_ = http.NewResponseController(c.w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	var create *spaces.ConnectCreate
	if n := req.Create; n != nil {
		create = &spaces.ConnectCreate{Owner: n.Owner, Name: n.Name, Public: n.Private != nil && !*n.Private}
	}
	job, done, err := s.spaces.StartConnect(c.r.Context(), c.sp, spaces.ConnectRequest{Create: create, URL: req.URL, Branch: req.Branch,
		CredType: req.Credential.Type, Username: req.Credential.Username, Token: req.Credential.Token,
		Provider: req.Credential.Provider, Via: req.Credential.Via, UserID: c.user().ID, Attachments: attachments, StartAgain: req.StartAgain})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerConnect(c, job, done, wait)
}

// connectAttachments reads what a connection is to do with attachments on the server's disk:
// nil for a request that does not say.
func connectAttachments(raw json.RawMessage) (*spaces.ConnectAttachments, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var word string
	if json.Unmarshal(raw, &word) == nil {
		return &spaces.ConnectAttachments{Stay: word == attachmentsStay}, word == attachmentsStay || word == "repository"
	}
	var at struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		Branch string `json:"branch"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&at) != nil || (at.Name == "") == (at.URL == "") || at.URL == "" && at.Branch != "" {
		return nil, false
	}
	return &spaces.ConnectAttachments{Name: at.Name, URL: at.URL, Branch: at.Branch}, true
}

// attachmentsStay is the word that attachments on the server's disk may stay there.
const attachmentsStay = "stay"

// DefaultConnectAnswer is Options.ConnectAnswer when none is given.
const DefaultConnectAnswer = 10 * time.Second

func (s *server) connectAnswer() time.Duration {
	if s.opt.ConnectAnswer > 0 {
		return s.opt.ConnectAnswer
	}
	return DefaultConnectAnswer
}

// answerConnect answers a connection that was started: with its end when that
// comes within wait, and with its job otherwise.
func (s *server) answerConnect(c *call, job *store.Job, done <-chan jobs.Result, wait time.Duration) {
	late := time.NewTimer(wait)
	defer late.Stop()
	select {
	case <-c.r.Context().Done():
		return
	case res := <-done:
		v, err := s.spaces.ConnectOutcome(context.WithoutCancel(c.r.Context()), res)
		if errors.Is(err, jobs.ErrClosed) {
			break // the server is stopping: the job goes on at its next start
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
		writeJSON(c.w, http.StatusOK, toRemote(v))
		return
	case <-late.C:
		if now, err := s.spaces.ConnectJob(c.r.Context(), c.sp.Info.ID); err == nil && now.ID == job.ID {
			job = now
		}
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Job jobResp `json:"job"`
	}{s.connectJobOf(c, job)})
}

// getConnectJob is the space's latest connection, told to the person who
// started it and to those who manage the space.
func (s *server) getConnectJob(c *call) {
	id := c.sp.Info.ID
	j, err := s.spaces.ConnectJob(c.r.Context(), id)
	if err != nil && !errors.Is(err, spaces.ErrNoConnect) {
		s.fail(c.w, err)
		return
	}
	if j == nil || j.MadeBy != c.user().ID {
		ok, merr := s.spaces.Manages(c.r.Context(), c.user().ID, id)
		if merr != nil {
			s.fail(c.w, merr)
			return
		}
		if !ok {
			writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
			return
		}
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Job jobResp `json:"job"`
	}{s.connectJobOf(c, j)})
}

// connectJobOf is a connection's job as its space answers it: with the
// repository it is for, when the caller manages the space's remote. An address
// never holds a password or token (gitstore.ParseURL refuses one).
func (s *server) connectJobOf(c *call, j *store.Job) jobResp {
	out := c.jobOf(j)
	if ok, err := s.spaces.Manages(c.r.Context(), c.user().ID, j.Subject); err == nil && ok {
		out.Address, out.Branch = spaces.ConnectAddress(j)
	}
	return out
}

// retryConnectJob starts a failed connection again, and answers as putRemote.
func (s *server) retryConnectJob(c *call) {
	var req struct {
		StartAgain bool `json:"startAgain"`
	}
	if !s.readJSON(c.w, c.r, &req, true) {
		return
	}
	wait := s.connectAnswer()
	_ = http.NewResponseController(c.w).SetWriteDeadline(time.Now().Add(wait + time.Minute))
	job, done, err := s.spaces.RetryConnect(c.r.Context(), c.sp, c.user().ID, req.StartAgain)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerConnect(c, job, done, wait)
}

func (s *server) deleteRemote(c *call) {
	if err := s.spaces.Disconnect(c.r.Context(), c.sp); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) syncRemote(c *call) {
	v, err := s.spaces.Sync(c.r.Context(), c.sp)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toRemote(v))
}

func (s *server) acceptRemote(c *call) {
	var req struct {
		Commit string `json:"commit"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, remoteBodyLimit) {
		return
	}
	if req.Commit == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Accepting needs commit, the remote commit shown in rewritten.remote.")
		return
	}
	v, err := s.spaces.Accept(c.r.Context(), c.sp, req.Commit)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toRemote(v))
}

// --- history ------------------------------------------------------------------
