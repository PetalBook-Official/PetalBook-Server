package settings

import (
	"context"
	"encoding/json"

	"petalbook.app/server/internal/store"
)

// Places is the document of audit.places: what was chosen for the places of addresses (docs/api.md, "Places of
// addresses"). The secrets of the sources are not in it; they are written with it, in one transaction.
type Places struct {
	Database       PlacesDatabase `json:"database"`
	Online         PlacesOnline   `json:"online"`
	MaxmindAccount string         `json:"maxmindAccount"`
	// Mail says whether the mail about a sign-in on a new device has the place of its address.
	Mail bool `json:"mail"`
	// Rev counts, for each secret by its name in the API, how often it was set or cleared, so that a change of a
	// secret is a change of the document: every process on the state database learns of it through the settings'
	// revision. It is stored and never answered.
	Rev map[string]int `json:"rev,omitempty"`
}

// PlacesDatabase is which database file says where addresses are.
type PlacesDatabase struct {
	Source    string `json:"source"`
	Automatic bool   `json:"automatic"`
	Address   string `json:"address"`
	Header    string `json:"header"`
	Credit    string `json:"credit"`
}

// PlacesOnline is the online source of the details of one address.
type PlacesOnline struct {
	On       bool              `json:"on"`
	Provider string            `json:"provider"`
	Address  string            `json:"address"`
	Header   string            `json:"header"`
	Credit   string            `json:"credit"`
	Fields   map[string]string `json:"fields"`
}

// DefaultPlaces is the document of a new server.
func DefaultPlaces() Places {
	return Places{Database: PlacesDatabase{Source: "dbip-city", Automatic: true},
		Online: PlacesOnline{Provider: "ipinfo", Fields: map[string]string{}}, Mail: true}
}

func (p Places) doc() map[string]any {
	out := map[string]any{}
	if raw, err := json.Marshal(p); err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// parsePlaces reads a stored document; what it does not say is as on a new server.
func parsePlaces(raw []byte) (Places, error) {
	p := DefaultPlaces()
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return DefaultPlaces(), err
		}
	}
	if p.Online.Fields == nil {
		p.Online.Fields = map[string]string{}
	}
	return p, nil
}

type placesSnapshot struct {
	serial uint64
	p      Places
}

// PlacesOf is the document in effect, from the cache, with a number that moves when the site's values do. The maps of
// the answer are shared: nobody writes into them.
func (s *Service) PlacesOf(ctx context.Context) (Places, uint64, error) {
	eff, serial, err := s.Site(ctx)
	if err != nil {
		return DefaultPlaces(), 0, err
	}
	if have := s.places.Load(); have != nil && have.serial == serial {
		return have.p, serial, nil
	}
	var raw []byte
	if e := eff[AuditPlaces]; e != nil {
		if raw, err = json.Marshal(e.Value); err != nil {
			return DefaultPlaces(), 0, err
		}
	}
	p, err := parsePlaces(raw)
	if err != nil {
		return p, 0, err
	}
	s.places.Store(&placesSnapshot{serial, p})
	return p, serial, nil
}

// ChangePlaces changes the document: change gets the one stored, may write the secrets with q, and gives the new one,
// all within one transaction. An error of change writes nothing.
func (s *Service) ChangePlaces(ctx context.Context, by string, change func(q store.Q, cur Places) (Places, error)) (Places, error) {
	var next Places
	rev, err := s.changeDoc(ctx, store.LayeredRow{Layer: string(Site), Key: AuditPlaces}, by, func(q store.Q, stored string) (any, error) {
		cur, err := parsePlaces([]byte(stored))
		if err != nil {
			return nil, err
		}
		next, err = change(q, cur)
		return next, err
	})
	if err != nil {
		return Places{}, err
	}
	s.seenRev.CompareAndSwap(rev-1, rev) // our own count, as in write
	s.Invalidate()
	return next, nil
}
