package announce

import (
	"context"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/store"
)

// Whether a person a sending comes to gets the e-mail, and if not, why.
type verdict int

const (
	mails verdict = iota
	// outside: the conditions leave them out; they are counted nowhere.
	outside
	disabled
	noAddress
	newsOff
)

// devicesMeeting is how many of the devices meet the conditions.
func (w *Conditions) devicesMeeting(r store.AnnouncementRecipient) (n int64) {
	for _, d := range r.Devices {
		if w.meetsDevice(DeviceOf(d)) {
			n++
		}
	}
	return n
}

// meets says whether the conditions leave the person in. One device that meets
// them is enough: an e-mail goes to the person.
func (w *Conditions) meets(r store.AnnouncementRecipient) bool {
	return w != nil && w.meetsPerson(r.Lang, r.OrgAdmin) && (len(w.Platforms) == 0 || w.devicesMeeting(r) > 0)
}

// Mailing is what decides, besides the announcement, who gets an e-mail of it.
type Mailing struct {
	NewsByDefault bool
	// Mailable says whether the server can mail the address.
	Mailable func(address string) bool
}

func (m Mailing) judge(kind string, w *Conditions, r store.AnnouncementRecipient) verdict {
	switch {
	case !w.meets(r):
		return outside
	case r.Disabled:
		return disabled
	case r.Email == "" || !m.Mailable(r.Email):
		return noAddress
	}
	// Product news alone can be switched off, and is not for an account that
	// waits to be deleted.
	if kind == store.AnnouncementGeneral {
		on := m.NewsByDefault
		if r.News != nil {
			on = *r.News
		}
		if !on || r.Deleting {
			return newsOff
		}
	}
	return mails
}

// Tally is whom an announcement reaches, in the app and by e-mail.
type Tally struct {
	Audience
	Mails, NoAddress, NewsOff int64
}

// tallyStep is how many accounts a count reads at once.
const tallyStep = 500

// Count walks the audience of a as a sending does and counts: a number that
// may have moved by the time it is sent.
func (m Mailing) Count(ctx context.Context, q store.Q, a store.Announcement, w *Conditions, now time.Time) (Tally, error) {
	var out Tally
	langs := map[string]int64{}
	since := now.AddDate(0, 0, -store.AudienceDays)
	for after := ""; ; {
		ids, err := store.AudienceIDs(ctx, q, a, now, after, tallyStep)
		if err != nil || len(ids) == 0 {
			for l, n := range langs {
				out.Langs = append(out.Langs, LangCount{l, n})
			}
			slices.SortFunc(out.Langs, func(a, b LangCount) int { return strings.Compare(a.Lang, b.Lang) })
			return out, err
		}
		after = ids[len(ids)-1]
		people, err := store.AnnouncementRecipients(ctx, q, ids, since)
		if err != nil {
			return out, err
		}
		for _, r := range people {
			v := m.judge(a.Kind, w, r)
			if v == outside {
				continue
			}
			if v == disabled {
				out.Disabled++
				continue
			}
			out.People++
			if w.Any() && len(w.Platforms) > 0 {
				out.Devices += w.devicesMeeting(r)
			} else {
				out.Devices += int64(len(r.Devices))
			}
			langs[r.Lang]++
			switch v {
			case mails:
				out.Mails++
			case noAddress:
				out.NoAddress++
			case newsOff:
				out.NewsOff++
			}
		}
	}
}
