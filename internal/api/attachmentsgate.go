package api

// Past the last day for an attachment repository, or before there is one where
// an organization requires it, attachments are not added or replaced
// (spaces.CheckAttachmentsWritable). Every way in asks here before anything is
// made. Taking one out and bringing it back do not ask.

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"path"
	"strings"
)

// mayAddAttachments answers the refusal and reports false when the space takes
// no attachment now.
func (s *server) mayAddAttachments(c *call, spaceID string) bool {
	if s.single {
		return true
	}
	if err := s.spaces.AdmitAttachments(c.r.Context(), spaceID); err != nil {
		s.fail(c.w, err)
		return false
	}
	return true
}

// addsAttachments is a route of a space whose body is an attachment.
func addsAttachments(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if s.mayAddAttachments(c, c.sp.Info.ID) {
			h(s, c)
		}
	}
}

// importsAttachments is the import: a zip with files beside its pages is refused,
// or recorded as the first attachments, as an upload is, and any other body goes
// through. The body is looked into only where one of the two can be.
func importsAttachments(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if s.single || c.r.Body == nil {
			h(s, c)
			return
		}
		first, refused := s.spaces.FirstAttachment(c.r.Context(), c.sp.Info.ID)
		if refused == nil && !first {
			h(s, c)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, s.opt.MaxImport))
		// What could not be read whole is for the import to refuse, in its own words.
		if err == nil && zipHasFiles(data) {
			if refused != nil {
				s.fail(c.w, refused)
				return
			}
			if !s.mayAddAttachments(c, c.sp.Info.ID) {
				return
			}
		}
		var rest io.Reader = bytes.NewReader(data)
		if err != nil {
			rest = io.MultiReader(rest, c.r.Body)
		}
		c.r.Body = struct {
			io.Reader
			io.Closer
		}{rest, c.r.Body}
		h(s, c)
	}
}

// restoresAttachments is the route that brings removed attachments back.
func restoresAttachments(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if !s.single {
			s.spaces.AttachmentsReturn(c.r.Context(), c.sp.Info.ID)
		}
		h(s, c)
	}
}

// zipHasFiles reports whether data is a zip that holds anything but pages. Hidden
// files, and what macOS adds to an archive, do not count.
func zipHasFiles(data []byte) bool {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return false
	}
	for _, f := range z.File {
		name := f.Name
		if f.FileInfo().IsDir() || strings.HasPrefix(path.Base(name), ".") || strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		if ext := strings.ToLower(path.Ext(name)); ext != ".md" && ext != ".markdown" {
			return true
		}
	}
	return false
}
