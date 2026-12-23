package api

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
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

// textBody looks for a NUL in the strings of a JSON body as it is read. JSON has
// it only as the escape \u0000. The bodies the server reads itself are ids,
// names and settings; the engine reads those that hold the text of a page, where
// a NUL may be.
type textBody struct {
	io.ReadCloser
	seen int // how much of an escape was read
	nul  bool
}

const nulEscape = `\u0000`

func (b *textBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	for rest := p[:n]; len(rest) > 0 && !b.nul; {
		if b.seen == 0 {
			i := bytes.IndexByte(rest, '\\')
			if i < 0 {
				break
			}
			b.seen, rest = 1, rest[i+1:]
			continue
		}
		// Another character ends the escape: that of an escaped backslash too.
		if rest[0] == nulEscape[b.seen] {
			b.seen++
		} else {
			b.seen = 0
		}
		rest = rest[1:]
		if b.seen == len(nulEscape) {
			b.nul = true
		}
	}
	return n, err
}

// textOf is r with a body that is looked at as it is read.
func textOf(r *http.Request) (*http.Request, *textBody) {
	b := &textBody{ReadCloser: r.Body}
	r = r.WithContext(r.Context())
	r.Body = b
	return r, b
}

var errNUL = errors.New("the body holds a NUL character")

// readRaw reads a JSON body of at most max bytes for a handler that decodes it
// itself.
func readRaw(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	r, body := textOf(r)
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err == nil && body.nul {
		err = errNUL
	}
	return raw, err
}
