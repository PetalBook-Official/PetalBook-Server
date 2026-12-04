package localapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/langtag"
	"petalbook.app/server/internal/space"
)

// getDailySettings tells where the daily text of the space comes from.
func (h *Handlers) GetDailySettings(c *Call) {
	h.answerDailySettings(c, c.Space.Space.Daily())
}

// answerDailySettings gives the source of the space, and whether it is in
// effect: not when the administrators do not let spaces use their own (what
// was saved is kept, and works again when they do).
func (h *Handlers) answerDailySettings(c *Call, d *space.DailyConfig) {
	inEffect, err := h.host.DailyOwn(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	WriteJSON(c.W, http.StatusOK, struct {
		Daily    *space.DailyConfig `json:"daily"`
		InEffect bool               `json:"inEffect"`
	}{d, inEffect})
}

// putDailySettings sets, or with null removes, where the daily text comes from.
func (h *Handlers) PutDailySettings(c *Call) {
	var req map[string]json.RawMessage
	if !h.readJSON(c.W, c.R, &req, false) {
		return
	}
	raw, ok := req["daily"]
	if !ok || len(req) != 1 {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Give daily: the source of the daily text, or null to remove it.")
		return
	}
	var cfg *space.DailyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		var inv *space.InvalidError
		if errors.As(err, &inv) && inv.Code != "" {
			WriteCoded(c.W, &CodedError{Code: inv.Code, Msg: "Daily: " + inv.Msg + "."})
			return
		}
		WriteError(c.W, http.StatusBadRequest, "invalid", "Daily: "+err.Error()+".")
		return
	}
	d, err := c.Space.Space.SetDaily(h.host.Author(c), cfg)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	h.answerDailySettings(c, d)
}

type dailyPageResp struct {
	SummaryResp
	// Body is the page's Markdown, cut to space.DailyBodyLimit characters.
	Body          string `json:"body"`
	BodyTruncated bool   `json:"bodyTruncated"`
	// Author is the page's `author` (or `作者`) property, when it has one.
	Author string `json:"author,omitempty"`
}

// getDaily answers with the daily text of a day, from the first of: the
// space's own source, the external interface the space chose, the server's
// default (see dailysite.go).
func (h *Handlers) GetDaily(c *Call) {
	v := c.R.URL.Query()
	date := v.Get("date")
	if date == "" {
		date = time.Now().UTC().Format("2006-01-02")
	}
	if !space.ValidDailyDate(date) {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Date must be a day like 2026-11-23.")
		return
	}
	skip := 0
	if raw := v.Get("skip"); raw != "" {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil || n < 0:
			WriteError(c.W, http.StatusBadRequest, "invalid", "Skip must be a number from 0 up.")
			return
		case !space.ValidDailySkip(n):
			WriteCoded(c.W, &CodedError{Code: CodeSkipTooLarge, Msg: "Skip is too large."})
			return
		}
		skip = n
	}
	lang := ""
	if raw := v.Get("lang"); raw != "" {
		var ok bool
		if lang, ok = langtag.Canonical(raw); !ok {
			WriteCoded(c.W, &CodedError{Code: space.CodeBadLanguage, Msg: "Lang is a language tag like zh-Hans, en or pt-BR."})
			return
		}
	}
	tz, ok := ParseTZ(v)
	if !ok {
		WriteError(c.W, http.StatusBadRequest, "invalid", "Tz is minutes east of UTC, from -840 to 840.")
		return
	}
	type none struct {
		Page   *dailyPageResp `json:"page"`
		Reason string         `json:"reason"`
	}
	// What the host's administrators decided, read before the space's own.
	d, err := h.host.Daily(c)
	if err != nil {
		h.fail(c.W, err)
		return
	}
	// 1. The space's own, unless the administrators do not let spaces have one.
	var pick *space.DailyPick
	var why space.DailyNone
	if d.Own {
		pick, why, err = c.Space.Space.DailyText(c.Space.ID, date, skip, lang)
		if err != nil {
			h.fail(c.W, err)
			return
		}
	}
	if pick != nil {
		h.writeDaily(c, struct {
			Page   *dailyPageResp `json:"page"`
			Count  int            `json:"count"`
			Origin string         `json:"origin"`
		}{&dailyPageResp{ToSummary(pick.Page, c.Space.Space.TypeResolver()), pick.Body, pick.Truncated, pick.Author}, pick.Count, "space"})
		return
	}
	if why == space.DailyNoMatch {
		h.writeDaily(c, none{nil, "no_match"})
		return
	}
	// 2 and 3. What the administrators gave (the server's accounts mode only).
	if d.Fetch != nil {
		f, reason, err := d.Fetch(date, skip, lang, tz)
		switch {
		case errors.Is(err, ErrDailyRateLimited):
			c.W.Header().Set("Retry-After", "10")
			WriteError(c.W, http.StatusTooManyRequests, "rate_limited", "Another text was asked for too often; try again in a moment.")
			return
		case err != nil:
			h.fail(c.W, err)
			return
		case f != nil:
			h.writeDaily(c, struct {
				Page   *dailyPageResp `json:"page"`
				Quote  any            `json:"quote"`
				Origin string         `json:"origin"`
			}{nil, f.Quote, f.Origin})
			return
		case reason != "":
			h.writeDaily(c, none{nil, reason})
			return
		}
	}
	h.writeDaily(c, none{nil, "no_source"})
}

// writeDaily answers a request for the daily text. A browser keeps it (it is
// the person's own: private) but asks again every time (no-cache): what the
// administrators chose can change at any moment, and a text kept until the
// end of the day would go on showing the old choice. The ETag makes asking
// cheap: a request that carries the ETag of what would be sent gets a 304
// without a body, and the answer itself is cheap because the server keeps
// each period's text.
func (h *Handlers) writeDaily(c *Call, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		h.fail(c.W, err)
		return
	}
	sum := sha256.Sum256(buf.Bytes())
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	hdr := c.W.Header()
	hdr.Set("ETag", etag)
	hdr.Set("Cache-Control", "private, no-cache")
	if match := c.R.Header.Get("If-None-Match"); match != "" {
		for _, m := range strings.Split(match, ",") {
			if strings.TrimPrefix(strings.TrimSpace(m), "W/") == etag {
				c.W.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	hdr.Set("Content-Type", "application/json; charset=utf-8")
	c.W.WriteHeader(http.StatusOK)
	c.W.Write(buf.Bytes())
}

func ParseTZ(v url.Values) (*int, bool) {
	raw := v.Get("tz")
	if raw == "" {
		return nil, true
	}
	n, ok := atoiRange(raw, -840, 840)
	if !ok {
		return nil, false
	}
	return &n, true
}

func atoiRange(s string, lo, hi int) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= lo && n <= hi
}

// CodeSkipTooLarge is the code of the refusal of a skip beyond what a space
// can answer.
const CodeSkipTooLarge = "skip_too_large"

// ErrDailyRateLimited is what Daily.Fetch answers when another text was asked
// for too often.
var ErrDailyRateLimited = errors.New("another daily text was asked for too often")

// Daily is what the host's administrators decided about the daily text of the
// caller's space (Host.Daily).
type Daily struct {
	// Own: the space's own source counts, as the administrators let spaces have one.
	Own bool
	// Fetch answers when the space has no text of its own: the interface the
	// space chose, else the administrators' default. Nil where there is none
	// (the engine). reason, when there is no text, says why.
	Fetch func(date string, skip int, lang string, tz *int) (f *Fetched, reason string, err error)
}

// Fetched is a text the host fetched for the day: its JSON, and where it
// came from.
type Fetched struct {
	Quote  any
	Origin string
}
