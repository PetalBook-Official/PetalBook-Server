package api

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

func (s *server) putAsset(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	name := c.r.URL.Query().Get("name")
	if strings.TrimSpace(name) == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the file's name in the name parameter.")
		return
	}
	max := s.fileLimit(c)
	// The declared length is judged first: a file that says it is too large is
	// refused before a byte of it is read.
	if n := c.r.ContentLength; n > max {
		tooLarge(c.w, max, n, name)
		return
	}
	// The server's read timeout is sized for JSON; a file over a slow link
	// needs longer. A failure to extend it only means the default applies.
	// The write deadline runs from when the request began, so it moves as well.
	rc := http.NewResponseController(c.w)
	_ = rc.SetReadDeadline(time.Now().Add(uploadTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(uploadTimeout + time.Minute))
	data, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, max))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			tooLarge(c.w, max, 0, name)
		} else {
			writeError(c.w, http.StatusBadRequest, "invalid", "Could not read the file.")
		}
		return
	}
	if len(data) == 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "The file is empty.")
		return
	}
	if err := s.spaces.CheckRoom(c.r.Context(), c.sp, int64(len(data))); err != nil {
		s.fail(c.w, err)
		return
	}
	a, err := c.sp.Space.PutAsset(s.author(c), id, name, data)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	status := http.StatusOK
	if a.Created {
		status = http.StatusCreated
	}
	writeJSON(c.w, status, struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}{"/" + a.Rel, a.Name, a.Size})
}

// uploadTimeout is how long the body of an upload may take to arrive.
const uploadTimeout = 10 * time.Minute
