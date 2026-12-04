package localapi

import (
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"petalbook.app/server/internal/space"
)

// inlineTypes are the files a browser may show in place: the content type is
// decided here, by extension, never by what the file claims or looks like.
// Everything else is downloaded.
var inlineTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".svg": "image/svg+xml", ".bmp": "image/bmp",
	".ico": "image/x-icon",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg", ".wav": "audio/wav",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime",
	".pdf": "application/pdf",
	".txt": "text/plain; charset=utf-8",
}

// fileCSP keeps a file that is opened as a document (an SVG, a PDF) from
// running scripts or loading anything, and gives it an origin of its own.
const fileCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"

// filenameStar encodes a file name for `filename*=UTF-8”…` (RFC 5987): only
// attr-char stays as it is, everything else is percent-encoded byte by byte.
func filenameStar(name string) string {
	const hexdigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexdigits[c>>4])
		b.WriteByte(hexdigits[c&15])
	}
	return b.String()
}

func (h *Handlers) GetFile(c *Call) {
	rel := c.R.PathValue("path")
	h.host.Opened(c, Read{Kind: ViewFile, Subject: rel})
	// A browser that has the file of the attachment repository already is told
	// so from the table, before anything is fetched: also when the repository
	// cannot be reached.
	if tag := c.Space.Space.AssetTag(rel); tag != "" && NoneMatch(c.R.Header.Get("If-None-Match"), tag) {
		hdr := c.W.Header()
		hdr.Set("ETag", `"`+tag+`"`)
		hdr.Set("Cache-Control", "private, no-cache")
		c.W.WriteHeader(http.StatusNotModified)
		return
	}
	f, st, etag, err := c.Space.Space.OpenFileTag(c.R.Context(), rel)
	if err != nil {
		if errors.Is(err, space.ErrNotFound) {
			WriteError(c.W, http.StatusNotFound, "not_found", "No such file.")
			return
		}
		h.fail(c.W, err)
		return
	}
	defer f.Close()
	hdr := c.W.Header()
	name := path.Base(rel)
	ct, inline := inlineTypes[strings.ToLower(path.Ext(name))]
	disposition := "inline"
	if inline {
		h.host.Opened(c, Read{Kind: ReadFile, Subject: rel})
	} else {
		ct, disposition = "application/octet-stream", "attachment"
		h.host.Opened(c, Read{Kind: DownloadFile, Subject: rel})
	}
	hdr.Set("Content-Type", ct)
	// filename* carries any name safely (RFC 6266); no quoted form to escape.
	hdr.Set("Content-Disposition", disposition+"; filename*=UTF-8''"+filenameStar(name))
	// A browser's PDF viewer does not start inside a sandboxed document, and a
	// PDF cannot run script in the page's origin, so it goes without the policy.
	if ct != "application/pdf" {
		hdr.Set("Content-Security-Policy", fileCSP)
	}
	hdr.Set("Cache-Control", "private, no-cache")
	modTime := st.ModTime()
	if etag != "" {
		// A file of the attachment repository: its content id is the tag, and it
		// has no modification time (finding one would walk the history).
		hdr.Set("ETag", `"`+etag+`"`)
		modTime = time.Time{}
	}
	http.ServeContent(c.W, c.R, "", modTime, f)
}

// NoneMatch reports whether an If-None-Match header names the tag (weakly, as
// RFC 9110 has it for If-None-Match), or is "*".
func NoneMatch(header, tag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimSpace(t)
		if t == "*" || strings.TrimPrefix(t, "W/") == `"`+tag+`"` {
			return true
		}
	}
	return false
}

func (h *Handlers) PutAsset(c *Call) {
	id, ok := h.pageID(c)
	if !ok {
		return
	}
	name := c.R.URL.Query().Get("name")
	if strings.TrimSpace(name) == "" {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Give the file's name in the name parameter.")
		return
	}
	max := h.host.FileLimit(c)
	// The declared length is judged first: a file that says it is too large is
	// refused before a byte of it is read.
	if n := c.R.ContentLength; n > max {
		TooLarge(c.W, max, n, name)
		return
	}
	// The server's read timeout is sized for JSON; a file over a slow link
	// needs longer. A failure to extend it only means the default applies.
	// The write deadline runs from when the request began, so it moves as well.
	rc := http.NewResponseController(c.W)
	_ = rc.SetReadDeadline(time.Now().Add(uploadTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(uploadTimeout + time.Minute))
	data, err := io.ReadAll(http.MaxBytesReader(c.W, c.R.Body, max))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			TooLarge(c.W, max, 0, name)
		} else {
			WriteError(c.W, http.StatusBadRequest, "invalid", "Could not read the file.")
		}
		return
	}
	if len(data) == 0 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "The file is empty.")
		return
	}
	if err := h.host.Room(c, int64(len(data))); err != nil {
		h.fail(c.W, err)
		return
	}
	a, err := c.Space.Space.PutAsset(h.host.Author(c), id, name, data)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	status := http.StatusOK
	if a.Created {
		status = http.StatusCreated
	}
	WriteJSON(c.W, status, struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}{"/" + a.Rel, a.Name, a.Size})
}

// uploadTimeout is how long the body of an upload may take to arrive.
const uploadTimeout = 10 * time.Minute
