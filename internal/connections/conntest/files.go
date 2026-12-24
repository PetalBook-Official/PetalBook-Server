package conntest

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Files is what a fake host serves the contents of files from, with the
// failures the real ones have as switches. The other fakes use it for their
// raw file endpoints.
type Files struct {
	mu     sync.Mutex
	byID   map[string][]byte
	byPath map[string]string // commit + "/" + path -> id
	faults FileFaults
	reqs   []FileRequest
	gone   chan struct{} // receives when a client left a stalled answer
}

// FileFaults are the switches. The zero value is a host that honours Range.
type FileFaults struct {
	IgnoreRange bool // answer 200 with the whole file
	Gzip        bool // compress, whatever was asked
	Wrong       bool // other bytes of the same length
	Unsatisfied bool // answer 416
	// Unauthorized is how many of the next requests are answered 401.
	Unauthorized int
	// Cut closes the connection after CutAfter bytes of the body.
	Cut      bool
	CutAfter int
	// Stall sends StallAfter bytes (none, and no headers, when NoHeaders) and
	// then waits until the client is gone.
	Stall      bool
	StallAfter int
	NoHeaders  bool
	Redirect   string // answer 302 to this address
	// Status, when set, is answered with Header and Body and nothing else.
	Status int
	Header map[string]string
	Body   string
	ETag   string // the ETag sent instead of the content id
	// Wait is how long every answer takes to begin.
	Wait time.Duration
	// Times, when set, is how many requests Status answers; the next ones are
	// answered as if there were no fault.
	Times int
}

// FileRequest is one request for contents.
type FileRequest struct {
	Method, Path string
	Header       http.Header
}

// NewFiles returns an empty set of files.
func NewFiles() *Files {
	return &Files{byID: map[string][]byte{}, byPath: map[string]string{}, gone: make(chan struct{}, 16)}
}

// BlobID is git's id of the contents: SHA-1, or SHA-256.
func BlobID(data []byte, sha256ID bool) string {
	b := append([]byte("blob "+strconv.Itoa(len(data))+"\x00"), data...)
	if sha256ID {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	s := sha1.Sum(b)
	return hex.EncodeToString(s[:])
}

// Put keeps a file at path as of commit and returns its blob id.
func (f *Files) Put(commit, path string, data []byte) string {
	id := BlobID(data, false)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byID[id] = append([]byte{}, data...)
	f.byPath[commit+"/"+path] = id
	return id
}

// Fail sets the switches.
func (f *Files) Fail(x FileFaults) { f.mu.Lock(); f.faults = x; f.mu.Unlock() }

// Requests are the requests for contents so far.
func (f *Files) Requests() []FileRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FileRequest(nil), f.reqs...)
}

// Gone receives when a client closed a stalled answer.
func (f *Files) Gone() <-chan struct{} { return f.gone }

// ID is the blob id of path at commit, "" when there is none.
func (f *Files) ID(commit, path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byPath[commit+"/"+path]
}

// Size is the length of the contents with the id.
func (f *Files) Size(id string) (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.byID[id]
	return len(b), ok
}

// Record notes a request.
func (f *Files) Record(r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, FileRequest{Method: r.Method, Path: r.URL.EscapedPath(), Header: r.Header.Clone()})
	f.mu.Unlock()
}

// Intercept answers in the host's place when a switch says so, before the
// host looks at the credential.
func (f *Files) Intercept(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	x := f.faults
	if f.faults.Unauthorized > 0 {
		f.faults.Unauthorized--
	}
	if f.faults.Times > 0 {
		if f.faults.Times--; f.faults.Times == 0 {
			f.faults.Status = 0
		}
	}
	f.mu.Unlock()
	if x.Wait > 0 {
		select {
		case <-r.Context().Done():
		case <-time.After(x.Wait):
		}
	}
	switch {
	case x.Unauthorized > 0:
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"Bad credentials of the fake host"}`))
	case x.Redirect != "":
		http.Redirect(w, r, x.Redirect, http.StatusFound)
	case x.Status != 0:
		for k, v := range x.Header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(x.Status)
		w.Write([]byte(x.Body))
	case x.Stall && x.NoHeaders:
		f.stall(r)
	default:
		return false
	}
	return true
}

func (f *Files) stall(r *http.Request) {
	select {
	case <-r.Context().Done():
		select {
		case f.gone <- struct{}{}:
		default:
		}
	case <-time.After(5 * time.Second):
	}
}

// Serve answers with the contents of id.
func (f *Files) Serve(w http.ResponseWriter, r *http.Request, id string) {
	f.mu.Lock()
	x := f.faults
	data, ok := f.byID[id]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"message":"404 of the fake host"}`))
		return
	}
	if x.Wrong {
		data = bytes.Repeat([]byte{'X'}, len(data))
	}
	tag := id
	if x.ETag != "" {
		tag = x.ETag
	}
	h := w.Header()
	h.Set("ETag", `"`+tag+`"`)
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-RateLimit-Limit", "5000")
	h.Set("X-RateLimit-Remaining", "4999")
	h.Set("X-RateLimit-Reset", "1900000000")
	status := http.StatusOK
	size := len(data)
	if rg := r.Header.Get("Range"); rg != "" && !x.IgnoreRange {
		a, b, _ := strings.Cut(strings.TrimPrefix(rg, "bytes="), "-")
		from, err := strconv.Atoi(a)
		if err != nil || from >= size || x.Unsatisfied {
			h.Set("Content-Range", "bytes */"+strconv.Itoa(size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		to := size - 1
		if n, err := strconv.Atoi(b); err == nil && n < to {
			to = n
		}
		h.Set("Content-Range", "bytes "+strconv.Itoa(from)+"-"+strconv.Itoa(to)+"/"+strconv.Itoa(size))
		data, status = data[from:to+1], http.StatusPartialContent
	}
	if x.Unsatisfied {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if x.Gzip {
		var z bytes.Buffer
		zw := gzip.NewWriter(&z)
		zw.Write(data)
		zw.Close()
		data = z.Bytes()
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	switch {
	case x.Cut:
		w.Write(data[:min(x.CutAfter, len(data))])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	case x.Stall:
		w.Write(data[:min(x.StallAfter, len(data))])
		w.(http.Flusher).Flush()
		f.stall(r)
		panic(http.ErrAbortHandler)
	default:
		w.Write(data)
	}
}
