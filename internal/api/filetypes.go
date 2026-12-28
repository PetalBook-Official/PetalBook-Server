package api

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"petalbook.app/core/engine/filetypes"
	"petalbook.app/server/internal/settings"
)

// Which types may be attached (docs/api.md, "Which types may be attached"): the value of attachments.types of the
// organization a space is in, asked at every way a new file comes in: for its name before anything of the body is read, and
// then for its first bytes.

// attachmentTypes is what may be attached in the tenant's spaces, written out: extensions, or ["*"]. Nil where there is
// no rule: single-user mode, and settings that cannot be read. One lookup in the settings cache.
func (s *server) attachmentTypes(ctx context.Context, tenant string) []string {
	if s.single || s.settings == nil {
		return nil
	}
	e, err := s.settings.Get(ctx, tenant, settings.AttachmentsTypes)
	if err != nil {
		return nil
	}
	l, _ := e.Value.([]string)
	return filetypes.Expand(l)
}

// ofType refuses an upload of a type the space does not take before anything else is asked of it (the storage band, the
// quota, the size). The shared handler asks again, as the engine needs it to.
func ofType(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if name := c.r.URL.Query().Get("name"); c.sp != nil && strings.TrimSpace(name) != "" {
			if err := filetypes.Check(s.attachmentTypes(c.r.Context(), c.sp.Info.TenantID), name); err != nil {
				s.fail(c.w, err)
				return
			}
		}
		h(s, c)
	}
}

// refuseType answers an attachment of a device's change at path `at` that the space does not take, and reports whether
// err was such a refusal.
func refuseType(w http.ResponseWriter, at string, err error) bool {
	var other *filetypes.ContentError
	if errors.As(err, &other) {
		writeJSON(w, http.StatusUnsupportedMediaType, deviceRefusal{Error: "file_content_mismatch", Message: other.Error(),
			Path: at, Name: other.Name, Type: &other.Type})
		return true
	}
	var not *filetypes.NotAllowedError
	if !errors.As(err, &not) {
		return false
	}
	writeJSON(w, http.StatusUnsupportedMediaType, deviceRefusal{Error: "file_type_not_allowed", Message: not.Error(),
		Path: at, Name: not.Name, Type: &not.Type, Allowed: not.Allowed})
	return true
}

// firstBytes is what filetypes.CheckContent looks at of a file on the disk.
func firstBytes(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, filetypes.HeadSize))
}

// copyRules is the word of heads that is another one whenever the largest file or the types of a space are.
func (s *server) copyRules(ctx context.Context, tenant string) string {
	if s.settings == nil {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(strconv.FormatInt(s.settings.FileLimit(ctx, tenant), 10) + " " +
		strings.Join(s.attachmentTypes(ctx, tenant), " ")))
	return strconv.FormatUint(h.Sum64(), 36)
}
