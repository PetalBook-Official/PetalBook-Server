package main

import (
	"context"
	"path/filepath"
	"testing"

	"petalbook.app/server/internal/store"
)

// `user add --lang` stores what the value reads as; none, or one that reads as
// no language, leaves the language empty.
func TestUserAddTakesALanguage(t *testing.T) {
	data := tempDir(t)
	for name, lang := range map[string]string{"zhuser": "zh_CN.UTF-8", "enuser": "en", "noneuser": "", "badser": "klingon"} {
		args := []string{"user", "add", "--data", data, "--username", name}
		if lang != "" {
			args = append(args, "--lang", lang)
		}
		if _, err := runIn(t, "a-long-password-1\n", args...); err != nil {
			t.Fatal(name, err)
		}
	}
	st, err := store.Open(context.Background(), filepath.Join(data, "petalbook.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for name, want := range map[string]string{"zhuser": "zh-CN", "enuser": "en-US", "noneuser": "", "badser": ""} {
		u, err := store.GetUserByUsername(context.Background(), st.Q(), name)
		if err != nil {
			t.Fatal(err)
		}
		if u.Lang != want {
			t.Errorf("%s: lang %q, want %q", name, u.Lang, want)
		}
	}
}
