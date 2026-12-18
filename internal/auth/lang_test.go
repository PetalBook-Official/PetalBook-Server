package auth

import (
	"context"
	"testing"

	"petalbook.app/server/internal/store"
)

// The language of a message is the person's own, else the request's, else the
// default; what is stored from before the registry (`en`, `zh-Hans`: a join
// request's, a queued job's) is read through locale.Resolve.
func TestMailLangReadsOldStoredValuesAndPutsThePersonFirst(t *testing.T) {
	t.Parallel()
	s := &Service{}
	ctx := context.Background()
	for _, c := range []struct {
		person  *store.User
		request string
		want    string
	}{
		{nil, "zh-Hans", "zh-CN"},
		{nil, "en", "en-US"},
		{nil, "zh_CN.UTF-8", "zh-CN"},
		{nil, "zh-Hant", "zh-TW"},
		{nil, "", "en-US"},
		{nil, "fr", "en-US"},
		{&store.User{Lang: "zh-SG"}, "en", "zh-SG"},
		{&store.User{}, "zh-Hans", "zh-CN"},
	} {
		if got := s.mailLang(ctx, "", c.person, c.request); got != c.want {
			t.Errorf("person %+v, request %q: %q, want %q", c.person, c.request, got, c.want)
		}
	}
}
