package settings

import "testing"

// The steps are in order, and each has one word.
func TestStepsAreInOrder(t *testing.T) {
	words := []string{SharingMembers, SharingOrganization, SharingSignedIn, SharingAnyone}
	for i, w := range words {
		if s := StepOf(w); int(s) != int(StepMembers)+i || s.String() != w {
			t.Errorf("%s: %v %s", w, s, s)
		}
	}
	if StepOf("") != StepMembers || StepOf("everybody") != StepMembers {
		t.Error("a word that is no step is not the narrowest one")
	}
}
