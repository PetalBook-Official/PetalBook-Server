package api

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// plainText says whether v can be text in the database: valid UTF-8 with no
// NUL, which PostgreSQL does not take.
func plainText(v string) bool { return utf8.ValidString(v) && !strings.ContainsRune(v, 0) }

// textOnly is in front of every route: what a path or a query names is text
// before a handler, and the database, sees it. A path that is none names
// nothing (404); a query parameter that is none is bad input (400).
//
// The parameter name of an upload is a file's name, which the handler cleans.
// returns are the requests another site sends the browser back with: their
// handlers answer a bad one with a page or a redirect.
func textOnly(mux *http.ServeMux, uploads map[string]bool, returns func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !plainText(r.URL.Path) && !plainAbove(mux, r) {
			if isSCIMPath(r) {
				scimRefuse(w, http.StatusNotFound, "No such resource.")
				return
			}
			writeError(w, http.StatusNotFound, "not_found", "Not found.")
			return
		}
		// Bad text comes percent-encoded, or as bytes that are not UTF-8.
		if q := r.URL.RawQuery; (strings.Contains(q, "%") || !plainText(q)) && !returns(r) {
			for name, vals := range r.URL.Query() {
				for _, v := range vals {
					if plainText(v) || name == "name" && isUpload(mux, uploads, r) {
						continue
					}
					const msg = "A query parameter is not text: it must be UTF-8 without a NUL character."
					if isSCIMPath(r) {
						scimRefuse(w, http.StatusBadRequest, msg)
						return
					}
					writeError(w, http.StatusBadRequest, "invalid", msg)
					return
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func isUpload(mux *http.ServeMux, uploads map[string]bool, r *http.Request) bool {
	_, pattern := mux.Handler(r)
	return uploads[pattern]
}

// plainAbove says whether r is for a route that ends in the path of a file, and
// is text up to there: a file in a repository may have a name of any bytes.
func plainAbove(mux *http.ServeMux, r *http.Request) bool {
	_, pattern := mux.Handler(r)
	if !strings.HasSuffix(pattern, "...}") {
		return false
	}
	n := strings.Count(pattern, "/")
	parts := strings.SplitN(r.URL.EscapedPath(), "/", n+1)
	above, err := url.PathUnescape(strings.Join(parts[:min(n, len(parts))], "/"))
	return err == nil && plainText(above)
}

// readCursor is the text of a cursor that was given in base64.
func readCursor(cur string) (string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(cur)
	return string(b), err == nil && plainText(string(b))
}
