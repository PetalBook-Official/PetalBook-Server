// Package localapi is the HTTP layer of one person's spaces: the handlers of
// the routes single-user mode answers, and the plumbing under them. Two hosts
// run the same handlers: the server (internal/api), which decides who is
// asking and what they may do before a handler runs, and the client-only
// engine (cmd/petalbook-engine, local.go), which has one person and no roles.
//
// It belongs to the client set (internal/boundary): it may import the engine
// packages, the other client packages, net/http and the SQLite driver, and
// nothing that exists only on the server.
package localapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/sentence"
	"petalbook.app/server/internal/space"
)

// oneStop is a message with one full stop at its end: an error made of another
// error's sentence and a full stop of its own would end with two.
func oneStop(m string) string {
	if strings.HasSuffix(m, "..") && !strings.HasSuffix(m, "...") {
		return m[:len(m)-1]
	}
	return m
}

// WriteJSON answers with v as JSON, never cached.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	if e, ok := v.(ErrorBody); ok {
		e.Message = oneStop(e.Message)
		v = e
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		http.Error(w, `{"error":"internal","message":"Could not encode the response."}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

// WriteError answers an error in the API's error shape.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	// Whatever the message was made from, it goes out as a sentence.
	WriteJSON(w, status, ErrorBody{Error: code, Message: sentence.End(msg)})
}

// ErrorBody is the body of every error the API answers (docs/api.md, "Errors").
// It holds every field any refusal carries, the server's own included, so that
// both hosts answer one shape. A field whose type belongs to a server package
// is typed any here: the server sets it only when it has a value, as omitempty
// does not leave out an interface that holds a nil pointer.
type ErrorBody struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	// Via and Owned: how a person owns the spaces an owns_spaces answer names, and which.
	Via     string   `json:"via,omitempty"`
	Owned   []string `json:"owned,omitempty"`
	Current any      `json:"current,omitempty"`
	// Provider is the id of the provider an error of a connection is about.
	Provider string `json:"provider,omitempty"`
	// Host is the host a refused connection is about (partial_unsupported).
	Host string `json:"host,omitempty"`
	// Repo is the empty repository a failed space creation left on the platform.
	Repo *RepoRef `json:"repo,omitempty"`
	// AssetsRepo is the attachment repository made with the space's (milestone 3.1).
	AssetsRepo *RepoRef `json:"assetsRepo,omitempty"`
	// InstallURL is where the App is installed (app_not_installed).
	InstallURL string `json:"installUrl,omitempty"`
	// Permission is the first permission an App lacks (app_missing_permission),
	// or the permission key a refused route needs (forbidden, feature_off).
	Permission string `json:"permission,omitempty"`
	// Feature is the tenant feature that is off (feature_off).
	Feature string `json:"feature,omitempty"`
	// Tenant, Start and Verify: the organisation a session has not proved itself to (tenant_sso_required,
	// passkey_required, session_expired_for_tenant, tenant_disabled), where its single sign-on starts, and
	// what it asks for (the server's verify block).
	Tenant string `json:"tenant,omitempty"`
	Start  string `json:"start,omitempty"`
	Verify any    `json:"verify,omitempty"`
	// What some refusals are about (docs/api.md, "Daily text refusals"): a
	// request header, a field of an interface.
	Header string `json:"header,omitempty"`
	Field  string `json:"field,omitempty"`
	// Accounts is how many accounts a refused provider deletion would have left without a way in.
	Accounts *int `json:"accounts,omitempty"`
	// Methods and SignIn are what a person can verify again with (reverify_required): passkey, password, email,
	// signin; and the providers of signin (the server's sign-in options).
	Methods []string `json:"methods,omitempty"`
	SignIn  any      `json:"signin,omitempty"`
	// Plan is what a change would stop, by tenant (confirm_required).
	Plan []any `json:"plan,omitempty"`
	// Organization is the organisation that manages an email domain (domain_managed).
	Organization any `json:"organization,omitempty"`
	// SSO is where an sso_required answer sends the person: the answer of
	// POST /api/auth/discover for the address (absent when it routes nowhere).
	SSO any `json:"sso,omitempty"`
	// What a refused group request is about: how many spaces and provider
	// entries keep a group, the ids of people that do not exist.
	Spaces *int `json:"spaces,omitempty"`
	// Reason says what is wrong with a configuration (invalid, of a provider).
	Reason string `json:"reason,omitempty"`
	// Connections is how many people are connected through a provider that cannot
	// be removed (provider_in_use).
	Connections *int     `json:"connections,omitempty"`
	Mappings    *int     `json:"mappings,omitempty"`
	Missing     []string `json:"missing,omitempty"`
	// What a refused quota is about (quota_exceeded): which one, its limit, and
	// what is used.
	Quota string `json:"quota,omitempty"`
	Limit *int64 `json:"limit,omitempty"`
	Used  *int64 `json:"used,omitempty"`
	// What file_too_large is about: the size of the file (absent when the body
	// was cut off at the limit) and its name; the limit is Limit.
	Size *int64 `json:"size,omitempty"`
	Name string `json:"name,omitempty"`
	// What the storage refusals say (see "Server storage"): remote_required has
	// the requirement and, for an existing space, its deadline; not_cached says
	// whether a fetch goes on; restoring says how far the restore is; an
	// unavailable restore carries the remote's errorCode.
	Require   string `json:"require,omitempty"`
	Deadline  string `json:"deadline,omitempty"`
	Fetching  *bool  `json:"fetching,omitempty"`
	Phase     string `json:"phase,omitempty"`
	ErrorCode string `json:"errorCode,omitempty"`
}

// RepoRef is a repository on a platform, as an error names it.
type RepoRef struct {
	ID       int64  `json:"id"`
	FullName string `json:"fullName"`
	HTMLURL  string `json:"htmlUrl"`
}

// CodedError is a 400 whose error code is Code, with what it is about.
type CodedError struct{ Code, Header, Field, Msg string }

func (e *CodedError) Error() string { return e.Msg }

// Body is the error as the API answers it.
func (e *CodedError) Body() ErrorBody {
	return ErrorBody{Error: e.Code, Message: e.Msg, Header: e.Header, Field: e.Field}
}

// WriteCoded answers e as a 400.
func WriteCoded(w http.ResponseWriter, e *CodedError) { WriteJSON(w, http.StatusBadRequest, e.Body()) }

// ReadJSON decodes the request body, at most max bytes, into v. An empty body
// is accepted when optional is true. Invalid UTF-8 is refused outright:
// encoding/json would silently replace it, and the API promises 400 for it. It
// answers the refusal itself and reports false.
func ReadJSON(w http.ResponseWriter, r *http.Request, v any, optional bool, max int64) bool {
	ct := r.Header.Get("Content-Type")
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteError(w, http.StatusRequestEntityTooLarge, "invalid", fmt.Sprintf("The request body is larger than %d bytes.", max))
		} else {
			WriteError(w, http.StatusBadRequest, "invalid", "Could not read the request body.")
		}
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 && optional {
		return true
	}
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		WriteError(w, http.StatusUnsupportedMediaType, "invalid", "Send the body as application/json.")
		return false
	}
	if !utf8.Valid(raw) {
		WriteError(w, http.StatusBadRequest, "invalid", "The request body is not valid UTF-8.")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		var inv *space.InvalidError
		if errors.As(err, &inv) && inv.Code != "" {
			WriteCoded(w, &CodedError{Code: inv.Code, Msg: inv.Msg})
			return false
		}
		WriteError(w, http.StatusBadRequest, "invalid", "The request body is not valid JSON for this endpoint: "+err.Error()+".")
		return false
	}
	if dec.More() {
		WriteError(w, http.StatusBadRequest, "invalid", "The request body has data after the JSON value.")
		return false
	}
	return true
}

// StatusWriter remembers the status a handler answered with.
type StatusWriter struct {
	http.ResponseWriter
	Status int
}

func (w *StatusWriter) WriteHeader(code int) {
	if w.Status == 0 {
		w.Status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *StatusWriter) Write(b []byte) (int, error) {
	if w.Status == 0 {
		w.Status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap gives the writer underneath to http.ResponseController, so that a
// handler can move its deadlines (an upload or an import takes longer than
// the server's read timeout allows) and flush. Without it those calls are
// refused as not supported, and the handler keeps the short deadline.
func (w *StatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// RFC3339 is a time as the API writes it: UTC, to the second.
func RFC3339(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// NonNil is s, or an empty list for nil, so that JSON says [] and not null.
func NonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
