package settings

import (
	"context"

	"petalbook.app/server/internal/store"
)

// Access is a space's general access: what everyone in its organisation may do in
// it (nothing, read, or read and edit), or, with the two of the link, they and
// everyone with an account who opened the space's link. See Wider.
type Access int8

const (
	AccessNone Access = iota
	AccessRead
	AccessEdit
	AccessLinkRead
	AccessLinkEdit
)

// Accesses are all of them, narrowest step first.
func Accesses() []Access {
	return []Access{AccessNone, AccessRead, AccessEdit, AccessLinkRead, AccessLinkEdit}
}

// String is the word the API says for what is given.
func (a Access) String() string {
	switch {
	case a == AccessNone:
		return "none"
	case a.Edits():
		return "edit"
	}
	return "read"
}

// ByLink says whether a is given to who opened the link too, and Edits whether
// more than reading is.
func (a Access) ByLink() bool { return a == AccessLinkRead || a == AccessLinkEdit }
func (a Access) Edits() bool  { return a == AccessEdit || a == AccessLinkEdit }

// Step is who has it.
func (a Access) Step() Step {
	switch {
	case a.ByLink():
		return StepSignedIn
	case a == AccessNone:
		return StepMembers
	}
	return StepOrganization
}

// WithoutLink is what the organisation has of a.
func (a Access) WithoutLink() Access {
	switch a {
	case AccessLinkRead:
		return AccessRead
	case AccessLinkEdit:
		return AccessEdit
	}
	return a
}

// Wider says whether a gives anybody something that b does not.
func (a Access) Wider(b Access) bool { return a.Step() > b.Step() || a.Edits() && !b.Edits() }

// accessOfSetting is the access a value of SharingSpaceDefault names; a value
// that is none of them (a definition of a newer version) names none.
func accessOfSetting(v any) Access {
	switch v {
	case SharingOrganizationRead:
		return AccessRead
	case SharingOrganizationEdit:
		return AccessEdit
	}
	return AccessNone
}

func settingOfAccess(a Access) string {
	switch a {
	case AccessRead:
		return SharingOrganizationRead
	case AccessEdit:
		return SharingOrganizationEdit
	}
	return SharingMembers
}

// SharingReason names the one setting that limits what a space may choose.
type SharingReason struct {
	Key  string
	By   Layer  // Site or Tenant
	Mode string // Lock, Tighten or Restrict
	Note string
}

// SharingRule is what the settings make of a shared space of one organisation, or
// of the personal home, which has no organisation: only the link can open a space
// there, by the site's values.
type SharingRule struct {
	home bool
	// Forced: SharingSpaceDefault is locked; forced is the value locked.
	Forced bool
	forced Access
	// open and edit are the two limits.
	open, edit Step
	// link: SharingSpaceDefault has no rule for the layers below. It has no value
	// for the link, so any rule leaves the link out.
	link bool
	// may says which choices the space's own layer may make (tighten, restrict);
	// none is always allowed.
	may [3]bool
	// value is the organisation's default, before the limits.
	value  Access
	reason *SharingReason
}

// InEffect is the general access of a space whose own choice is stored. With the
// link and "edit", those who came by the link may still only read: see ByLink.
func (r SharingRule) InEffect(stored Access) Access {
	a := stored
	if r.Forced {
		a = r.forced
	}
	if a.ByLink() && (!r.link || r.open < StepSignedIn) {
		a = r.Closed(a)
	}
	if !a.ByLink() && !r.Forced {
		// The loosest allowed value that is not looser than the space's own.
		for a > AccessNone && !r.may[a] {
			a--
		}
	}
	switch {
	case r.open < StepOrganization, r.home && !a.ByLink():
		return AccessNone
	case !a.Edits():
		return a
	case r.edit >= StepSignedIn || r.edit >= StepOrganization && !r.home:
		return a
	case a.ByLink():
		return AccessLinkRead
	}
	return AccessRead
}

// Closed is what is left of an access in effect while the link opens nothing: a
// takedown closes it.
func (r SharingRule) Closed(a Access) Access {
	if r.home {
		return AccessNone
	}
	return a.WithoutLink()
}

// ByLink is what who opened the link has while a is in effect, and nothing else
// lets them in: AccessNone, AccessRead or AccessEdit.
func (r SharingRule) ByLink(a Access) Access {
	switch {
	case !a.ByLink():
		return AccessNone
	case a.Edits() && r.edit >= StepSignedIn:
		return AccessEdit
	}
	return AccessRead
}

// New is the choice stored in a space made without one: the organisation's
// default as far as the settings allow it.
func (r SharingRule) New() Access { return r.InEffect(r.value) }

// Allowed are the choices the settings leave, narrowest first: only the value
// in effect while forced.
func (r SharingRule) Allowed() []Access {
	if r.Forced {
		return []Access{r.InEffect(AccessNone)}
	}
	var out []Access
	for _, a := range Accesses() {
		if r.InEffect(a) == a && (a != AccessLinkEdit || r.edit >= StepSignedIn) {
			out = append(out, a)
		}
	}
	return out
}

// AllowedNew are the choices a new space may be made with: the link is chosen once
// the space is there.
func (r SharingRule) AllowedNew() []Access {
	var out []Access
	for _, a := range r.Allowed() {
		if !a.ByLink() {
			out = append(out, a)
		}
	}
	return out
}

// Reason is the setting that limits the choices, nil when all are allowed.
func (r SharingRule) Reason() *SharingReason { return r.reason }

// SharingRule reads the tenant's cached settings: no query.
func (s *Service) SharingRule(ctx context.Context, tenant string) (SharingRule, error) {
	m, err := s.For(ctx, tenant)
	if err != nil {
		return SharingRule{}, err
	}
	def, open, edit := m[SharingSpaceDefault], m[SharingMaxOpen], m[SharingMaxEdit]
	if def == nil || open == nil || edit == nil {
		return SharingRule{}, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	r := SharingRule{home: tenant == "" || tenant == store.DefaultTenantID, open: StepOf(open.Value), edit: StepOf(edit.Value),
		link: def.Below.Mode == Allow || def.Below.Mode == "", value: accessOfSetting(def.Value)}
	r.may[AccessNone] = true
	if def.Below.Mode == Lock {
		r.Forced, r.forced = true, r.value
		r.may = [3]bool{true, true, true}
		r.reason = &SharingReason{Key: SharingSpaceDefault, By: byLayer(def.LockedBy), Mode: Lock, Note: def.Below.Note}
		return r, nil
	}
	for _, a := range []Access{AccessRead, AccessEdit} {
		r.may[a] = def.Below.AllowsOver(def.Def, settingOfAccess(a), def.Value)
	}
	switch {
	case r.open < StepSignedIn:
		r.reason = limitReason(open)
	case r.edit < StepSignedIn:
		r.reason = limitReason(edit)
	case !r.link:
		by := Site
		if def.Tenant != nil && def.Tenant.Lower != nil && (def.Above.Mode == Allow || def.Above.Mode == "") {
			by = Tenant
		}
		r.reason = &SharingReason{Key: SharingSpaceDefault, By: by, Mode: def.Below.Mode, Note: def.Below.Note}
	}
	return r, nil
}

// Step is who may read one page beside the people of its space (Core's
// docs/api.md, "Sharing one page, and links"). A larger one is wider and
// includes the narrower.
type Step int8

const (
	StepMembers Step = iota
	StepOrganization
	StepSignedIn
	StepAnyone
)

// String is the word the API and SharingMaxOpen say.
func (s Step) String() string {
	switch s {
	case StepOrganization:
		return SharingOrganization
	case StepSignedIn:
		return SharingSignedIn
	case StepAnyone:
		return SharingAnyone
	}
	return SharingMembers
}

// StepOf is the step a word names; one that is none of them names the narrowest.
func StepOf(v any) Step {
	switch v {
	case SharingOrganization:
		return StepOrganization
	case SharingSignedIn:
		return StepSignedIn
	case SharingAnyone:
		return StepAnyone
	}
	return StepMembers
}

// PageLimit is the widest step the settings allow for the pages of the tenant's
// spaces (the personal home has the site's), and the setting that says so, nil
// when every step is allowed. It reads the cached settings: no query.
func (s *Service) PageLimit(ctx context.Context, tenant string) (Step, *SharingReason, error) {
	m, err := s.For(ctx, tenant)
	if err != nil {
		return StepMembers, nil, err
	}
	open := m[SharingMaxOpen]
	if open == nil {
		return StepMembers, nil, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	max := StepOf(open.Value)
	if max == StepAnyone {
		return max, nil, nil
	}
	return max, limitReason(open), nil
}

// PageRule is what the settings let a page of the tenant's spaces be opened to.
type PageRule struct {
	Max Step // the widest step
	// MaxEdit is who may be given more than reading: StepSignedIn is anyone with
	// an account, StepOrganization the people of the organisation, StepMembers
	// nobody but the space's own.
	MaxEdit Step
	// PeoplePerPage and NewPeoplePerHour are the limits of adding people, and
	// ShowEmails whether colleagues see each other's address.
	PeoplePerPage, NewPeoplePerHour int
	ShowEmails                      bool
	// GuestEdit: a page open to anyone may be one that people without an account
	// edit; GuestsPerPage at once, and GuestWrites into the space in an hour.
	GuestEdit                  bool
	GuestsPerPage, GuestWrites int
	openBy, editBy             *SharingReason
}

// Opens says whether a person can be let into a page by name, and Edits whether
// they may be given more than reading: insider for one of the space's organisation.
func (r PageRule) Opens(insider bool) bool { return withinStep(r.Max, insider) }
func (r PageRule) Edits(insider bool) bool { return withinStep(r.MaxEdit, insider) }

func withinStep(s Step, insider bool) bool {
	return s >= StepSignedIn || insider && s >= StepOrganization
}

// EditAt says whether "edit" is offered for a step of the general access.
func (r PageRule) EditAt(s Step) bool {
	return s == StepOrganization && r.Edits(true) || s == StepSignedIn && r.Edits(false) || s == StepAnyone && r.Max == StepAnyone && r.GuestEdit
}

// Reason is the setting that leaves out a choice, nil when none does.
func (r PageRule) Reason() *SharingReason {
	if r.openBy != nil {
		return r.openBy
	}
	return r.editBy
}

// PageRule reads the tenant's cached settings: no query.
func (s *Service) PageRule(ctx context.Context, tenant string) (PageRule, error) {
	m, err := s.For(ctx, tenant)
	if err != nil {
		return PageRule{}, err
	}
	open, edit, per, hour, show := m[SharingMaxOpen], m[SharingMaxEdit], m[SharingPeoplePerPage], m[SharingNewPeoplePerHour], m[PeopleShowEmails]
	if open == nil || edit == nil || per == nil || hour == nil || show == nil {
		return PageRule{}, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	r := PageRule{Max: StepOf(open.Value), MaxEdit: min(StepOf(edit.Value), StepSignedIn)}
	n, _ := per.Value.(int64)
	h, _ := hour.Value.(int64)
	r.PeoplePerPage, r.NewPeoplePerHour = int(n), int(h)
	r.ShowEmails, _ = show.Value.(bool)
	guests, places, writes := m[SharingGuestEdit], m[SharingGuestPerPage], m[SharingGuestWritesPerHour]
	if guests == nil || places == nil || writes == nil {
		return PageRule{}, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	on, _ := guests.Value.(bool)
	r.GuestEdit = on && r.Edits(false)
	n, _ = places.Value.(int64)
	h, _ = writes.Value.(int64)
	r.GuestsPerPage, r.GuestWrites = int(n), int(h)
	if r.Max < StepAnyone {
		r.openBy = limitReason(open)
	}
	if r.MaxEdit < StepSignedIn {
		r.editBy = limitReason(edit)
	}
	return r, nil
}

func byLayer(l Layer) Layer {
	if l == Tenant {
		return Tenant
	}
	return Site
}

// limitReason is the reason of a limit at its strict value: the layer whose
// value it is, and that layer's note.
func limitReason(e *Effective) *SharingReason {
	out := &SharingReason{Key: e.Def.Key, By: byLayer(e.Source), Mode: Tighten, Note: e.Above.Note}
	if out.By == Tenant {
		out.Note = ""
		if e.Tenant != nil && e.Tenant.Lower != nil {
			out.Note = e.Tenant.Lower.Note
		}
	}
	return out
}

// GuestLimits are the limits of guests that are the same for the whole server: how many
// edit at once, and how many days their log is kept.
func (s *Service) GuestLimits(ctx context.Context) (editors, logDays int, err error) {
	m, _, err := s.Site(ctx)
	if err != nil {
		return 0, 0, err
	}
	e, d := m[SharingGuestEditors], m[SharingGuestLogDays]
	if e == nil || d == nil {
		return 0, 0, &Error{Code: CodeNotFound, Msg: "no such setting"}
	}
	n, _ := e.Value.(int64)
	k, _ := d.Value.(int64)
	return int(n), int(k), nil
}
