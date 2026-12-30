package api

import (
	"net/http"
	"strings"
)

// The discovery endpoints of SCIM (RFC 7644, 4): what this server supports, the
// two resource types and their schemas. Static, apart from the locations.

type scimSupported struct {
	Supported bool `json:"supported"`
}

func (s *server) scimServiceProviderConfig(c *scimCall) {
	scimWrite(c.w, http.StatusOK, map[string]any{
		"schemas":          []string{scimSchemaConfig},
		"documentationUri": "https://github.com/PetalBook-Official/PetalBook-Core/blob/main/docs/api.md#scim-20",
		"patch":            scimSupported{true},
		"bulk":             map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0},
		"filter":           map[string]any{"supported": true, "maxResults": scimMaxCount},
		"changePassword":   scimSupported{false},
		"sort":             scimSupported{false},
		"etag":             scimSupported{false},
		"authenticationSchemes": []map[string]any{{
			"type": "oauthbearertoken", "name": "Bearer token", "primary": true,
			"description": "The organization's SCIM token, made in its administration, sent as Authorization: Bearer.",
			"specUri":     "https://www.rfc-editor.org/rfc/rfc6750",
		}},
		"meta": map[string]any{"resourceType": "ServiceProviderConfig", "location": s.scimURL(c.r, "ServiceProviderConfig", "")},
	})
}

func (s *server) scimResourceTypeList(c *scimCall) []map[string]any {
	mk := func(id, name, endpoint, schema, desc string) map[string]any {
		return map[string]any{"schemas": []string{scimSchemaRType}, "id": id, "name": name, "endpoint": endpoint, "schema": schema, "description": desc,
			"meta": map[string]any{"resourceType": "ResourceType", "location": s.scimURL(c.r, "ResourceTypes", id)}}
	}
	return []map[string]any{
		mk("User", "User", "/Users", scimSchemaUser, "A person's membership of the organization."),
		mk("Group", "Group", "/Groups", scimSchemaGroup, "A synced group of the organization."),
	}
}

func (s *server) scimResourceTypes(c *scimCall) {
	l := s.scimResourceTypeList(c)
	scimList(c.w, len(l), 1, l, len(l))
}

func (s *server) scimResourceType(c *scimCall) {
	id := c.r.PathValue("id")
	for _, rt := range s.scimResourceTypeList(c) {
		if rt["id"] == id {
			scimWrite(c.w, http.StatusOK, rt)
			return
		}
	}
	s.scimErr(c.w, http.StatusNotFound, "", "Resource type "+clipText(id, 64)+" not found.", "not_found")
}

func attr(name, typ, desc string, multi bool, mut, uniq string, required bool, sub ...map[string]any) map[string]any {
	a := map[string]any{"name": name, "type": typ, "multiValued": multi, "description": desc, "required": required, "caseExact": false,
		"mutability": mut, "returned": "default", "uniqueness": uniq}
	if len(sub) > 0 {
		a["subAttributes"] = sub
	}
	return a
}

func (s *server) scimSchemaList(c *scimCall) []map[string]any {
	user := map[string]any{"schemas": []string{scimSchemaSchema}, "id": scimSchemaUser, "name": "User", "description": "A person's membership of the organization.",
		"attributes": []map[string]any{
			attr("userName", "string", "The person's email address, on one of the organization's verified domains.", false, "readWrite", "server", true),
			attr("externalId", "string", "The identifier the client keeps for the person.", false, "readWrite", "none", false),
			attr("displayName", "string", "The name the account shows (changed only while it is still the one the organization gave).", false, "readWrite", "none", false),
			attr("name", "complex", "The person's name.", false, "readWrite", "none", false,
				attr("formatted", "string", "The full name.", false, "readWrite", "none", false)),
			attr("emails", "complex", "The address in userName.", true, "readOnly", "none", false,
				attr("value", "string", "The address.", false, "readOnly", "none", false),
				attr("type", "string", "work.", false, "readOnly", "none", false),
				attr("primary", "boolean", "true.", false, "readOnly", "none", false)),
			attr("preferredLanguage", "string", "The account's language (en-US, zh-CN, zh-TW; read loosely). Changed only on an account the organization made, while the person has not chosen one.", false, "readWrite", "none", false),
			attr("active", "boolean", "false suspends the membership; true lifts the suspension.", false, "readWrite", "none", false),
		},
		"meta": map[string]any{"resourceType": "Schema", "location": s.scimURL(c.r, "Schemas", scimSchemaUser)}}
	group := map[string]any{"schemas": []string{scimSchemaSchema}, "id": scimSchemaGroup, "name": "Group", "description": "A synced group of the organization.",
		"attributes": []map[string]any{
			attr("displayName", "string", "The group's name.", false, "readWrite", "server", true),
			attr("externalId", "string", "The identifier the client keeps for the group.", false, "readWrite", "none", false),
			attr("members", "complex", "The people the client put in the group.", true, "readWrite", "none", false,
				attr("value", "string", "The person's id.", false, "immutable", "none", false),
				attr("display", "string", "The person's name.", false, "readOnly", "none", false),
				attr("$ref", "reference", "The person's location.", false, "readOnly", "none", false)),
		},
		"meta": map[string]any{"resourceType": "Schema", "location": s.scimURL(c.r, "Schemas", scimSchemaGroup)}}
	return []map[string]any{user, group}
}

func (s *server) scimSchemas(c *scimCall) {
	l := s.scimSchemaList(c)
	scimList(c.w, len(l), 1, l, len(l))
}

func (s *server) scimSchema(c *scimCall) {
	id := c.r.PathValue("id")
	for _, sc := range s.scimSchemaList(c) {
		if strings.EqualFold(sc["id"].(string), id) {
			scimWrite(c.w, http.StatusOK, sc)
			return
		}
	}
	s.scimErr(c.w, http.StatusNotFound, "", "Schema "+clipText(id, 64)+" not found.", "not_found")
}
