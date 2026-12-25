package api

import (
	"net/http"
	"strings"

	"petalbook.app/server/internal/moderation"
)

// The fields of names (Core's docs/api.md, "Names"): their answer says the words and no place.
const (
	fieldName     = "name"
	fieldUsername = "username"
	fieldOrgName  = "organizationName"
	fieldOrgSlug  = "organizationSlug"
)

type refusedPlace struct {
	Field string `json:"field"`
	Word  string `json:"word"`
	Text  string `json:"text"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// writeRefused answers a text or a name with words the filter refuses: 422 content_refused.
func writeRefused(w http.ResponseWriter, r *moderation.Refused) {
	words := r.Words()
	out := struct {
		errorBody
		Field  string         `json:"field"`
		Words  []string       `json:"words"`
		Places []refusedPlace `json:"places,omitempty"`
	}{errorBody: errorBody{Error: "content_refused"}, Field: r.Hits[0].Field, Words: words}
	switch out.Field {
	case fieldName, fieldUsername, fieldOrgName, fieldOrgSlug:
		out.Message = "This name cannot be used. Choose another one."
	default:
		out.Message = "This text cannot be made public. It contains: " + strings.Join(words, ", ") + ". Change it and try again."
		for _, h := range r.Hits {
			out.Places = append(out.Places, refusedPlace{h.Field, h.Word, h.Context, h.Start, h.End})
		}
	}
	writeJSON(w, http.StatusUnprocessableEntity, out)
}
