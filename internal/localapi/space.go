package localapi

// Space is a space as the API lists it (docs/api.md, "Space").
type Space struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Role is the caller's role as a member; "" for an administrator who is not one.
	Role string `json:"role"`
	// RoleName is the name of Role when it is the id of a space role (absent for a built-in role).
	RoleName string `json:"roleName,omitempty"`
	// Permissions is what the caller may do in the space; clients show and hide
	// controls by these, never by the role's name.
	Permissions []string `json:"permissions"`
	Personal    bool     `json:"personal"`
	Sync        string   `json:"sync"`
	Inbox       string   `json:"inbox"`
	// Disabled: an administrator switched the space off; it is listed but cannot be opened.
	Disabled bool `json:"disabled"`
	// DirectRole is the caller's own role, "" when they reach the space only
	// through groups; ViaGroups is whether a group of theirs is a member.
	DirectRole     string `json:"directRole"`
	DirectRoleName string `json:"directRoleName,omitempty"`
	ViaGroups      bool   `json:"viaGroups"`
	// Storage is what the space's copy on the server is and what the storage
	// policy asks of it (see "Server storage"); absent in single-user mode.
	Storage *SpaceStorage `json:"storage,omitempty"`
}

// SpaceStorage is the storage block of a Space.
type SpaceStorage struct {
	Cache  string      `json:"cache"`
	Assets string      `json:"assets"`
	Remote *RemoteNote `json:"remote"`
}

// RemoteNote is a requirement a space does not meet yet.
type RemoteNote struct {
	Required string `json:"required"`
	Deadline string `json:"deadline"`
	Overdue  bool   `json:"overdue"`
}
