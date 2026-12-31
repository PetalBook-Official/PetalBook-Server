package mail

import (
	"slices"
	"time"
)

// KindStorageDue is the email of a last day for moving spaces to repositories of
// one's own, or of the organization. It names no space, and its link is the plain
// address of a list, so it is kept across a restart.
const KindStorageDue = "storage_due"

func init() { Kinds = append(Kinds, KindStorageDue) }

// The stages of StorageDueMail.
const (
	StageStart    = "start"
	StageWeek     = "week"
	StageDay      = "day"
	StageOverdue  = "overdue"
	StageExtended = "extended"
)

var storageStages = []string{StageStart, StageWeek, StageDay, StageOverdue, StageExtended}

// StorageDueMail is what KindStorageDue says: how many spaces, and the nearest
// last days of their notes and of their attachments (zero: none). Vars.Org names
// the organization whose spaces they are.
type StorageDueMail struct {
	Stage         string
	Spaces        int
	Notes, Assets time.Time
}

func (m *composer) storageDue() body {
	d := m.v.Storage
	if d == nil {
		d = &StorageDueMail{}
	}
	const k = KindStorageDue
	stage := d.Stage
	if !slices.Contains(storageStages, stage) {
		stage = StageStart
	}
	title, paragraph := k+".title."+stage, k+".paragraph"
	if m.v.Org != "" {
		title, paragraph = k+".titleOrg."+stage, k+".paragraphOrg"
	}
	m.vals["count"] = d.Spaces
	b := body{subject: m.t(title), title: m.t(title), why: m.t(k + ".why"), paras: []string{m.t(paragraph)},
		link: m.v.Link, button: m.t(k + ".button")}
	after := "notes"
	for _, day := range []struct {
		label string
		at    time.Time
	}{{"notes", d.Notes}, {"assets", d.Assets}} {
		if day.at.IsZero() {
			continue
		}
		b.details = append(b.details, detail{label: m.t(k + "." + day.label), value: m.c.time("format.deletionTime", day.at.UTC())})
	}
	switch {
	case !d.Notes.IsZero() && !d.Assets.IsZero():
		after = "both"
	case !d.Assets.IsZero():
		after = "assets"
	}
	b.after = []string{m.t(k + ".after." + after)}
	return b
}
