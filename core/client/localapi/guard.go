package localapi

import (
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"
)

// GuardOptions are what Wrap checks a request against before any handler.
type GuardOptions struct {
	Log *slog.Logger
	// RestrictHost is loopback-only mode: requests whose Host header is not a
	// loopback name, nor in OriginHosts, are refused. It stops a web page on
	// another site from reaching the server through DNS rebinding, and it makes
	// loopback origins on the request's port the server's own (CrossSite).
	RestrictHost bool
	// Origins are the allowed origins besides the server's own, normalised
	// (NormalizeOrigin); OriginHosts their hosts, which pass RestrictHost.
	Origins     map[string]bool
	OriginHosts map[string]bool
	// BodyType is the media type the body of a request that changes something
	// must have (BodyTypeOf).
	BodyType func(*http.Request) string
	// CrossSiteExempt, when set, names the requests that other sites send by
	// design (a sign-in provider's redirect, say): the cross-site rules do not
	// apply to them.
	CrossSiteExempt func(*http.Request) bool
	// RawBody, when set, names the requests whose handler checks the type of
	// the body itself.
	RawBody func(*http.Request) bool
	// Refuse, when set, may answer a refusal of these checks in the shape of
	// the endpoint asked (403 for a cross-site request, 415 for the body's
	// type), and reports whether it did; the API's error shape is used if not.
	Refuse func(w http.ResponseWriter, r *http.Request, status int, msg string) bool
}

// Wrap adds the Host check, the cross-site check, the check of the body's
// type, panic recovery and access logging in front of next.
func Wrap(next http.Handler, o GuardOptions) http.Handler {
	refuse := func(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
		if o.Refuse == nil || !o.Refuse(w, r, status, msg) {
			WriteError(w, status, code, msg)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &StatusWriter{ResponseWriter: w}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				o.Log.Error("panic in handler", "path", r.URL.Path, "panic", v)
				if sw.Status == 0 {
					WriteError(sw, http.StatusInternalServerError, "internal", "Internal error.")
				}
			}
			o.Log.Debug("request", "method", r.Method, "path", r.URL.Path, "status", sw.Status, "ms", time.Since(start).Milliseconds())
		}()
		sw.Header().Set("X-Content-Type-Options", "nosniff")
		if o.RestrictHost && !LoopbackHost(r.Host) && !o.OriginHosts[strings.ToLower(r.Host)] {
			WriteError(sw, http.StatusForbidden, "forbidden", "This server only answers requests addressed to localhost.")
			return
		}
		if o.CrossSiteExempt == nil || !o.CrossSiteExempt(r) {
			if why := CrossSite(r, o.Origins, o.RestrictHost); why != "" {
				refuse(sw, r, http.StatusForbidden, "forbidden", why)
				return
			}
		}
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
			// Even without a body: a plain HTML form cannot send this type, so
			// requiring it keeps pages on other sites from making changes.
			// A file upload is the one exception, and its type cannot be sent by a form either.
			want := o.BodyType(r)
			if o.RawBody != nil && o.RawBody(r) {
				next.ServeHTTP(sw, r)
				return
			}
			if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != want {
				msg := "send Content-Type: application/json with every request that changes something"
				if want == "application/x-www-form-urlencoded" {
					msg = "send the form with Content-Type: " + want
				} else if want != "application/json" {
					msg = "send the file with Content-Type: " + want
				}
				refuse(sw, r, http.StatusUnsupportedMediaType, "invalid", msg)
				return
			}
		}
		next.ServeHTTP(sw, r)
	})
}

// BodyTypeOf is the BodyType of a mux: a file for the patterns of uploads, a
// form for those form says are one (nil: none), JSON for every other.
func BodyTypeOf(mux *http.ServeMux, uploads map[string]bool, form func(pattern string) bool) func(*http.Request) string {
	return func(r *http.Request) string {
		if _, pattern := mux.Handler(r); uploads[pattern] {
			return "application/octet-stream"
		} else if form != nil && form(pattern) {
			return "application/x-www-form-urlencoded"
		}
		return "application/json"
	}
}

// Endpoint is a route as the mux knows it: a method and a pattern.
type Endpoint struct{ Method, Pattern string }

// MethodsFor lists the methods of the routes a path matches, preferring the
// most literal match (so /api/invites/accept is not also /api/invites/{id}).
func MethodsFor(routes []Endpoint, path string) []string {
	all := strings.Split(path, "/")
	best := -1
	var out []string
	for _, rt := range routes {
		segs := all
		ps := strings.Split(rt.Pattern, "/")
		if last := ps[len(ps)-1]; strings.HasSuffix(last, "...}") && len(segs) >= len(ps) {
			segs = append(append([]string{}, segs[:len(ps)-1]...), strings.Join(segs[len(ps)-1:], "/"))
		}
		if len(ps) != len(segs) {
			continue
		}
		wild, ok := 0, true
		for i := range ps {
			if strings.HasPrefix(ps[i], "{") {
				if segs[i] == "" {
					ok = false
				}
				wild++
			} else if ps[i] != segs[i] {
				ok = false
			}
		}
		if !ok {
			continue
		}
		if best < 0 || wild < best {
			best, out = wild, nil
		}
		if wild == best {
			out = append(out, rt.Method)
		}
	}
	return out
}

// NotFound answers a path no route has: 405 in the API's error shape when the
// path exists with other methods (the mux would answer in plain text), 404
// otherwise. It cannot be method-less patterns in the mux: they conflict with
// wildcard routes such as /api/invites/{id} next to /api/invites/accept.
func NotFound(routes []Endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if methods := MethodsFor(routes, r.URL.Path); len(methods) > 0 {
			allow := strings.Join(methods, ", ")
			w.Header().Set("Allow", allow)
			WriteError(w, http.StatusMethodNotAllowed, "invalid", "Method "+r.Method+" is not allowed here; use "+allow+".")
			return
		}
		WriteError(w, http.StatusNotFound, "not_found", "No such endpoint.")
	}
}
