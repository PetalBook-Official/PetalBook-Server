package settings

import "context"

// Access is what everyone in a space's organisation may do in it: nothing, read,
// or read and edit. The values are ordered: a larger one is wider.
type Access int8

const (
	AccessNone Access = iota
	AccessRead
	AccessEdit
)

// String is the word the API says.
func (a Access) String() string {
	switch a {
	case AccessRead:
		return "read"
	case AccessEdit:
		return "edit"
	}
	return "none"
}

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

// SharingRule is what the settings make of a shared space of one organisation.
// The personal home is no organisation: nothing asks for its rule.
type SharingRule struct {
	// Forced: SharingSpaceDefault is locked; forced is the value locked.
	Forced bool
	forced Access
	// open and edit are the two limits.
	open, edit bool
	// may says which choices the space's own layer may make (tighten, restrict);
	// none is always allowed.
	may [3]bool
	// value is the organisation's default, before the limits.
	value  Access
	reason *SharingReason
}

// InEffect is what everyone in the organisation has in a space whose own choice
// is stored.
func (r SharingRule) InEffect(stored Access) Access {
	a := stored
	if r.Forced {
		a = r.forced
	} else {
		// The loosest allowed value that is not looser than the space's own.
		for a > AccessNone && !r.may[a] {
			a--
		}
	}
	switch {
	case !r.open:
		return AccessNone
	case !r.edit && a > AccessRead:
		return AccessRead
	}
	return a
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
	out := []Access{AccessNone}
	for _, a := range []Access{AccessRead, AccessEdit} {
		if r.InEffect(a) == a {
			out = append(out, a)
		}
	}
	return out
}

// Reason is the setting that limits the choices, nil when all three are allowed.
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
	r := SharingRule{open: StepOf(open.Value) >= StepOrganization, edit: StepOf(edit.Value) >= StepOrganization, value: accessOfSetting(def.Value)}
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
	case !r.open:
		r.reason = limitReason(open)
	case !r.edit:
		r.reason = limitReason(edit)
	case !r.may[AccessRead] || !r.may[AccessEdit]:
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
	openBy, editBy                  *SharingReason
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
	return s == StepOrganization && r.Edits(true) || s == StepSignedIn && r.Edits(false)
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
