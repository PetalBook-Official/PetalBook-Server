package api_test

import "testing"

// orgRole is the role the session's user object gives in the organisation whose field (id or slug) is value, ""
// when it lists none: the memberships are the user's "tenants" (3.7), its "tenant" being the personal home.
func orgRole(u map[string]any, field, value string) string {
	l, _ := u["tenants"].([]any)
	for _, it := range l {
		if m, ok := it.(map[string]any); ok && m[field] == value {
			role, _ := m["role"].(string)
			return role
		}
	}
	return ""
}

// addToA and addToB make a person of the organisation, by an invitation of its administrator: an account of the
// personal home with a membership there.
func (f *tenFx) addToA(t *testing.T, username string) *client {
	t.Helper()
	return f.addTo(t, f.admA, username)
}

func (f *tenFx) addToB(t *testing.T, username string) *client {
	t.Helper()
	return f.addTo(t, f.admB, username)
}

func (f *tenFx) addTo(t *testing.T, adm *client, username string) *client {
	t.Helper()
	inv := adm.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
	c := f.a.newClient("")
	c.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": username, "name": username, "password": pw}).want(t, 201, "")
	return c
}
