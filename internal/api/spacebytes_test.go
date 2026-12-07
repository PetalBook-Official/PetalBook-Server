package api_test

import (
	"context"
	"testing"
)

// The Space's storage block tells a caller with manage the space's measured size on the server (what the
// administrators' list calls sizeBytes). A member without manage is not told, and a space never measured has none.
func TestSpaceStorageBytesAreForManagers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		mei := a.addUser("mei", pw, "member")
		measured := tang.do("POST", "/api/spaces", map[string]any{"name": "Measured"}).want(t, 201, "").body["id"].(string)
		fresh := tang.do("POST", "/api/spaces", map[string]any{"name": "Fresh"}).want(t, 201, "").body["id"].(string)
		for _, id := range []string{measured, fresh} {
			tang.do("POST", "/api/spaces/"+id+"/members", map[string]any{"username": "mei", "role": "editor"}).want(t, 201, "")
		}
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE spaces SET size_bytes = ? WHERE id = ?`, 734003200, measured); err != nil {
			t.Fatal(err)
		}
		bytesOf := func(c *client, id string) (any, bool) {
			t.Helper()
			for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				m := s.(map[string]any)
				if m["id"] == id {
					st, _ := m["storage"].(map[string]any)
					v, ok := st["bytes"]
					return v, ok
				}
			}
			t.Fatalf("space %s not listed", id)
			return nil, false
		}
		if v, ok := bytesOf(tang, measured); !ok || v != float64(734003200) {
			t.Fatalf("the manager is told %v, %v", v, ok)
		}
		if v, ok := bytesOf(tang, fresh); ok {
			t.Fatalf("a space never measured says %v", v)
		}
		if v, ok := bytesOf(mei, measured); ok {
			t.Fatalf("an editor without manage is told %v", v)
		}
	})
}
