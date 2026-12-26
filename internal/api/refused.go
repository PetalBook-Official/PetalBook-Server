package api

import (
	"net/http"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/moderation"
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
	case auth.FieldName, auth.FieldUsername, auth.FieldOrgName, auth.FieldOrgSlug: // the words, and no place
		out.Message = "This name cannot be used. Choose another one."
	default:
		out.Message = "This text cannot be made public. It contains: " + strings.Join(words, ", ") + ". Change it and try again."
		for _, h := range r.Hits {
			out.Places = append(out.Places, refusedPlace{h.Field, h.Word, h.Context, h.Start, h.End})
		}
	}
	writeJSON(w, http.StatusUnprocessableEntity, out)
}
