package s3fake

import (
	"net/http"

	"petalbook.app/server/internal/connections/conntest"
)

// FailGets makes the objects' GETs answer as a host with these faults would
// (nil: as before, a whole object). Ranges are honoured from then on.
func (s *Server) FailGets(x *conntest.FileFaults) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if x == nil {
		s.files = nil
		return
	}
	s.files = conntest.NewFiles()
	s.files.Fail(*x)
}

// Files is what serves the GETs since FailGets.
func (s *Server) Files() *conntest.Files {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.files
}

func (s *Server) serveRange(w http.ResponseWriter, r *http.Request, data []byte) bool {
	files := s.Files()
	if files == nil {
		return false
	}
	files.Record(r)
	if files.Intercept(w, r) {
		return true
	}
	files.Serve(w, r, files.Put("", r.URL.Path, data))
	return true
}
