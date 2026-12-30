// Package s3fake is a small S3-compatible server for tests: path-style PUT,
// GET, HEAD and DELETE of objects, ListObjectsV2, the Content-MD5 check of a
// PUT, and faults to inject (a bucket that is down, requests that fail, an
// upload cut off in the middle). An object is visible only when its whole body
// was received and checked, as in S3.
package s3fake

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"

	"petalbook.app/server/internal/connections/conntest"
)

// Keys are the access and secret keys of the fake (the access key is checked in
// the request's signature, the secret one is not).
const (
	AccessKey = "AKIATESTFAKEKEY0001"
	SecretKey = "secret-key-of-the-fake-s3-for-tests"
	Bucket    = "petalbook-test"
)

// Server is the fake.
type Server struct {
	*httptest.Server

	mu      sync.Mutex
	objects map[string][]byte
	calls   map[string]int
	down    bool
	fail    []int // statuses to answer the next requests with
	failDel int   // DELETEs to fail
	cuts    int   // PUTs to cut off after cutAt body bytes
	cutAt   int64
	ignore  bool // do not check Content-MD5
	badTag  bool // answer a wrong ETag for a PUT
	slowGet chan struct{}
	files   *conntest.Files // serves the GETs once FailGets was called

	stored, deleting func(key string)
}

// New starts a fake bucket named Bucket.
func New() *Server {
	s := &Server{objects: map[string][]byte{}, calls: map[string]int{}, cutAt: 0}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// SetDown makes every request fail (503) while down is true.
func (s *Server) SetDown(down bool) { s.mu.Lock(); s.down = down; s.mu.Unlock() }

// FailNext answers the next requests with these statuses, one each.
func (s *Server) FailNext(statuses ...int) {
	s.mu.Lock()
	s.fail = append(s.fail, statuses...)
	s.mu.Unlock()
}

// FailDeletes fails the next n DELETE requests (500).
func (s *Server) FailDeletes(n int) { s.mu.Lock(); s.failDel = n; s.mu.Unlock() }

// CutPuts closes the connection of the next times PUTs after n bytes of their bodies.
func (s *Server) CutPuts(times int, n int64) { s.mu.Lock(); s.cuts, s.cutAt = times, n; s.mu.Unlock() }

// IgnoreMD5 stops the check of Content-MD5 (a service that does not make it).
func (s *Server) IgnoreMD5(on bool) { s.mu.Lock(); s.ignore = on; s.mu.Unlock() }

// WrongETag makes the PUT answers carry an ETag that is not the digest.
func (s *Server) WrongETag(on bool) { s.mu.Lock(); s.badTag = on; s.mu.Unlock() }

// OnStored is called with the key of each PUT once its object is stored, before
// the answer (nil: no more).
func (s *Server) OnStored(fn func(key string)) { s.mu.Lock(); s.stored = fn; s.mu.Unlock() }

// OnDelete is called with the key of each DELETE before its object goes (nil:
// no more).
func (s *Server) OnDelete(fn func(key string)) { s.mu.Lock(); s.deleting = fn; s.mu.Unlock() }

// Has reports whether an object is stored at key.
func (s *Server) Has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[key]
	return ok
}

// Object returns the object at key.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	return append([]byte(nil), b...), ok
}

// Set stores an object directly (a test's setup: something the server did not write).
func (s *Server) Set(key string, data []byte) {
	s.mu.Lock()
	s.objects[key] = append([]byte(nil), data...)
	s.mu.Unlock()
}

// Keys lists every key stored, sorted.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.objects))
	for k := range s.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Calls is how many requests of a method (PUT, GET, DELETE, LIST) were made.
func (s *Server) Calls(method string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[method] }

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	down, ign, bad := s.down, s.ignore, s.badTag
	var status int
	if len(s.fail) > 0 {
		status, s.fail = s.fail[0], s.fail[1:]
	}
	method := r.Method
	if method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		method = "LIST"
	}
	s.calls[method]++
	failDel := method == http.MethodDelete && s.failDel > 0
	if failDel {
		s.failDel--
	}
	cut := int64(-1)
	if method == http.MethodPut && s.cuts > 0 {
		cut = s.cutAt
		s.cuts--
	}
	s.mu.Unlock()
	if down {
		drain(r)
		xmlError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "down")
		return
	}
	if status != 0 {
		drain(r)
		xmlError(w, status, "InternalError", "injected")
		return
	}
	if failDel {
		xmlError(w, http.StatusInternalServerError, "InternalError", "delete failed")
		return
	}
	if !strings.Contains(r.Header.Get("Authorization"), "Credential="+AccessKey+"/") {
		drain(r)
		xmlError(w, http.StatusForbidden, "InvalidAccessKeyId", "the key is not known")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	name, key, _ := strings.Cut(path, "/")
	if name != Bucket {
		drain(r)
		xmlError(w, http.StatusNotFound, "NoSuchBucket", "no such bucket")
		return
	}
	switch {
	case r.Method == http.MethodGet && key == "":
		s.list(w, r)
	case r.Method == http.MethodPut:
		s.put(w, r, key, cut, ign, bad)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		b, ok := s.Object(key)
		if !ok {
			xmlError(w, http.StatusNotFound, "NoSuchKey", "no such key")
			return
		}
		if r.Method == http.MethodGet && s.serveRange(w, r, b) {
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("ETag", `"`+hexMD5(b)+`"`)
		if r.Method == http.MethodGet {
			w.Write(b)
		}
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		hook := s.deleting
		s.mu.Unlock()
		if hook != nil {
			hook(key)
		}
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		xmlError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "no")
	}
}

func (s *Server) put(w http.ResponseWriter, r *http.Request, key string, cut int64, ignoreMD5, wrongTag bool) {
	if cut >= 0 {
		// Read part of the body and drop the connection: the client's request
		// fails and no object exists.
		io.CopyN(io.Discard, r.Body, cut)
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				c.Close()
			}
		}
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || (r.ContentLength >= 0 && int64(len(body)) != r.ContentLength) {
		xmlError(w, http.StatusBadRequest, "IncompleteBody", "the body is not all there")
		return
	}
	sum := md5.Sum(body)
	if want := r.Header.Get("Content-MD5"); want != "" && !ignoreMD5 {
		if want != base64.StdEncoding.EncodeToString(sum[:]) {
			xmlError(w, http.StatusBadRequest, "BadDigest", "the Content-MD5 did not match")
			return
		}
	}
	s.mu.Lock()
	s.objects[key] = body
	hook := s.stored
	s.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	tag := hex.EncodeToString(sum[:])
	if wrongTag {
		tag = strings.Repeat("0", 32)
	}
	w.Header().Set("ETag", `"`+tag+`"`)
	w.WriteHeader(http.StatusOK)
}

type listResult struct {
	XMLName     xml.Name `xml:"ListBucketResult"`
	Name        string   `xml:"Name"`
	Prefix      string   `xml:"Prefix"`
	KeyCount    int      `xml:"KeyCount"`
	MaxKeys     int      `xml:"MaxKeys"`
	IsTruncated bool     `xml:"IsTruncated"`
	Next        string   `xml:"NextContinuationToken,omitempty"`
	Contents    []struct {
		Key  string `xml:"Key"`
		Size int    `xml:"Size"`
	} `xml:"Contents"`
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	prefix, after := r.URL.Query().Get("prefix"), r.URL.Query().Get("continuation-token") // the last key of the page before
	max := 1000
	if n, err := strconv.Atoi(r.URL.Query().Get("max-keys")); err == nil && n > 0 && n < max {
		max = n
	}
	res := listResult{Name: Bucket, Prefix: prefix, MaxKeys: max}
	for _, k := range s.Keys() {
		if !strings.HasPrefix(k, prefix) || k <= after {
			continue
		}
		if len(res.Contents) == max {
			res.IsTruncated, res.Next = true, res.Contents[max-1].Key
			break
		}
		b, _ := s.Object(k)
		res.Contents = append(res.Contents, struct {
			Key  string `xml:"Key"`
			Size int    `xml:"Size"`
		}{k, len(b)})
	}
	res.KeyCount = len(res.Contents)
	w.Header().Set("Content-Type", "application/xml")
	xml.NewEncoder(w).Encode(res)
}

func hexMD5(b []byte) string { s := md5.Sum(b); return hex.EncodeToString(s[:]) }

func drain(r *http.Request) { io.Copy(io.Discard, r.Body) }

func xmlError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>`+msg+`</Message></Error>`)
}
