package api

import (
	"encoding/json"
	"net/http"
	"strings"
)

// PATCH (RFC 7644, 3.5.2) as Entra ID and Okta send it. Entra writes the
// operation with a capital ("Replace") and booleans as strings ("False"), and
// may send a value object with no path; Okta sends lower case and, for groups,
// removes a member with a path filter (members[value eq "…"]). All of these are
// read; an attribute this server does not keep is read and left alone.

const scimMaxOps = 1000

type scimOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

type scimPatchBody struct {
	Schemas    []string `json:"schemas"`
	Operations []scimOp `json:"Operations"`
}

// scimPatchOps reads a PatchOp body; it answers and reports false when it
// cannot be read.
func (s *server) scimPatchOps(c *scimCall) ([]scimOp, bool) {
	var b scimPatchBody
	if !s.scimBody(c, &b) {
		return nil, false
	}
	if len(b.Operations) == 0 {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", "A PATCH has at least one operation.", "invalid")
		return nil, false
	}
	if len(b.Operations) > scimMaxOps {
		s.scimErr(c.w, http.StatusRequestEntityTooLarge, "", "A PATCH has at most 1,000 operations.", "too_large")
		return nil, false
	}
	for i := range b.Operations {
		op := &b.Operations[i]
		op.Op = strings.ToLower(strings.TrimSpace(op.Op))
		switch op.Op {
		case "add", "replace", "remove":
		default:
			s.scimErr(c.w, http.StatusBadRequest, "invalidSyntax", `An operation is "add", "replace" or "remove".`, "invalid")
			return nil, false
		}
		op.Path = strings.TrimSpace(op.Path)
	}
	return b.Operations, true
}

// scimAttr is the attribute a path names, lower case, without a schema's urn
// and without a filter or a sub-attribute selector after a bracket:
// emails[type eq "work"].value is "emails".
func scimAttr(path string) string {
	p := strings.ToLower(path)
	for _, urn := range []string{"urn:ietf:params:scim:schemas:core:2.0:user:", "urn:ietf:params:scim:schemas:core:2.0:group:"} {
		p = strings.TrimPrefix(p, urn)
	}
	if i := strings.IndexByte(p, '['); i >= 0 {
		p = p[:i]
	}
	return p
}

// scimPatchUserOps reads the operations of a PATCH of a user into one change.
func (s *server) scimPatchUserOps(c *scimCall) (scimUserChange, bool) {
	var ch scimUserChange
	ops, ok := s.scimPatchOps(c)
	if !ok {
		return ch, false
	}
	bad := func(msg string) (scimUserChange, bool) {
		s.scimErr(c.w, http.StatusBadRequest, "invalidValue", msg, "invalid")
		return ch, false
	}
	str := func(raw json.RawMessage) (string, bool) {
		var v string
		return v, json.Unmarshal(raw, &v) == nil
	}
	set := func(attr string, raw json.RawMessage, remove bool) bool {
		switch attr {
		case "active":
			if remove {
				return true
			}
			v, ok := scimBool(raw)
			if !ok {
				_, _ = bad("active is true or false.")
				return false
			}
			ch.active = &v
		case "username":
			if remove {
				return true
			}
			v, ok := str(raw)
			if !ok {
				_, _ = bad("userName is text.")
				return false
			}
			ch.userName = &v
		case "preferredlanguage":
			v := ""
			if !remove {
				var ok bool
				if v, ok = str(raw); !ok {
					_, _ = bad("preferredLanguage is text.")
					return false
				}
			}
			ch.lang = &v
		case "externalid":
			v := ""
			if !remove {
				var ok bool
				if v, ok = str(raw); !ok {
					_, _ = bad("externalId is text.")
					return false
				}
			}
			ch.external = &v
		case "displayname", "name.formatted":
			if remove {
				return true
			}
			v, ok := str(raw)
			if !ok {
				_, _ = bad("The name is text.")
				return false
			}
			ch.name = &v
		case "name.givenname", "name.familyname":
			if remove {
				return true
			}
			v, ok := str(raw)
			if !ok {
				_, _ = bad("The name is text.")
				return false
			}
			if attr == "name.givenname" {
				ch.given = &v
			} else {
				ch.family = &v
			}
		case "name":
			if remove {
				return true
			}
			var n struct {
				Formatted  *string `json:"formatted"`
				GivenName  *string `json:"givenName"`
				FamilyName *string `json:"familyName"`
			}
			if json.Unmarshal(raw, &n) != nil {
				_, _ = bad("name is an object.")
				return false
			}
			switch {
			case n.Formatted != nil && strings.TrimSpace(*n.Formatted) != "":
				ch.name = n.Formatted
			default:
				if n.GivenName != nil {
					ch.given = n.GivenName
				}
				if n.FamilyName != nil {
					ch.family = n.FamilyName
				}
			}
		}
		return true
	}
	for _, op := range ops {
		remove := op.Op == "remove"
		if op.Path == "" {
			// A value that is an object of attributes (Entra ID's and Okta's way to change several).
			var m map[string]json.RawMessage
			if remove || json.Unmarshal(op.Value, &m) != nil {
				return bad("An operation without a path has an object of attributes as its value.")
			}
			for k, v := range m {
				if !set(scimAttr(k), v, false) {
					return ch, false
				}
			}
			continue
		}
		if !set(scimAttr(op.Path), op.Value, remove) {
			return ch, false
		}
	}
	return ch, true
}
