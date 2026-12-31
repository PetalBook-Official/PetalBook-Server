package api

// Who is in a space from outside, by a link or by an invitation to one page, is
// told nothing of what the storage policy asks of it: a write it refuses says
// only that nothing can be added or saved.

import "net/http"

// outsiderWriter marks the answers to such a person's writes (failServer).
type outsiderWriter struct{ http.ResponseWriter }

func (w outsiderWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// asOutsider marks the answer of a request that writes.
func asOutsider(c *call) {
	if c.r.Method != http.MethodGet && c.r.Method != http.MethodHead {
		c.w = outsiderWriter{c.w}
	}
}

func forOutsider(w http.ResponseWriter) bool {
	for w != nil {
		if _, ok := w.(outsiderWriter); ok {
			return true
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = u.Unwrap()
	}
	return false
}

// refusedOutsider is the refusal of the storage policy as an outsider reads it.
func refusedOutsider(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "remote_required", "Nothing can be added or saved here at the moment.")
}
