package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A person's language is written with the account, read by every read of a
// person, set by SetUserLang, and filled by SetUserLangIfEmpty only while it is
// empty.
func TestAUsersLanguageIsStoredAndFilledOnlyWhileEmpty(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Now()
		for _, u := range []store.User{
			{ID: "Ua", Username: "ua", Name: "ua", Role: "member", Created: now},
			{ID: "Ub", Username: "ub", Name: "ub", Role: "member", Created: now.Add(time.Second), Lang: "zh-CN"},
		} {
			if err := store.InsertUser(ctx, q, u); err != nil {
				t.Fatal(err)
			}
		}
		get := func(id string) string {
			t.Helper()
			u, err := store.GetUser(ctx, q, store.AllTenants(), id)
			if err != nil {
				t.Fatal(err)
			}
			return u.Lang
		}
		if get("Ua") != "" || get("Ub") != "zh-CN" {
			t.Fatalf("written with the account: %q %q", get("Ua"), get("Ub"))
		}
		list, err := store.ListUsers(ctx, q, store.AllTenants())
		if err != nil || len(list) != 2 || list[0].Lang != "" || list[1].Lang != "zh-CN" {
			t.Fatalf("the list of people: %+v %v", list, err)
		}
		if ok, err := store.SetUserLangIfEmpty(ctx, q, "Ub", "en-US"); err != nil || ok || get("Ub") != "zh-CN" {
			t.Fatalf("a language that is set was filled: %v %v %q", ok, err, get("Ub"))
		}
		if ok, err := store.SetUserLangIfEmpty(ctx, q, "Ua", "en-GB"); err != nil || !ok || get("Ua") != "en-GB" {
			t.Fatalf("an empty language was not filled: %v %v %q", ok, err, get("Ua"))
		}
		if err := store.SetUserLang(ctx, q, "Ua", "zh-TW"); err != nil || get("Ua") != "zh-TW" {
			t.Fatalf("SetUserLang: %v %q", err, get("Ua"))
		}
		if err := store.SetUserLang(ctx, q, "nobody", "zh-TW"); err == nil {
			t.Fatal("a person who does not exist was given a language")
		}
	})
}
