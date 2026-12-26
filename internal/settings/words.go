package settings

import (
	"context"
	"encoding/json"
	"errors"

	"petalbook.app/server/internal/store"
)

// Words is the document of moderation.words: one layer's lists, each as its administrators typed them. Allow is the
// site's only.
type Words struct {
	Refuse []string `json:"refuse"`
	Flag   []string `json:"flag"`
	Allow  []string `json:"allow"`
}

func (w Words) doc() map[string]any {
	list := func(l []string) []any {
		out := make([]any, len(l))
		for i, s := range l {
			out[i] = s
		}
		return out
	}
	return map[string]any{"refuse": list(w.Refuse), "flag": list(w.Flag), "allow": list(w.Allow)}
}

func wordsOf(v any) Words {
	var w Words
	if raw, err := json.Marshal(v); err == nil {
		_ = json.Unmarshal(raw, &w)
	}
	return w
}

// WordsOf are the site's words and the tenant's own (none for the default one, which follows the site), from the cache.
// The two are not joined here: who asks says what each may do.
func (s *Service) WordsOf(ctx context.Context, tenant string) (site, own Words, err error) {
	e, err := s.Get(ctx, tenant, ModerationWords)
	if err != nil {
		return site, own, err
	}
	site = wordsOf(e.Site.Value)
	if e.Tenant != nil && e.Tenant.Value != nil {
		own = wordsOf(e.Tenant.Value)
		own.Allow = nil
	}
	return site, own, nil
}

// ChangeWords changes the words of the site (tenant "") or of a tenant: change gets those stored and gives the new
// ones, within one transaction, so that two changes at once both count. An error of change writes nothing.
func (s *Service) ChangeWords(ctx context.Context, tenant, by string, change func(Words) (Words, error)) error {
	row := store.LayeredRow{Layer: string(Site), Key: ModerationWords}
	if tenant != "" {
		if err := FollowsSite(tenant); err != nil {
			return err
		}
		row.Layer, row.LayerID = string(Tenant), tenant
	}
	rev, err := s.changeDoc(ctx, row, by, func(q store.Q, stored string) (any, error) {
		var cur Words
		if stored != "" {
			if err := json.Unmarshal([]byte(stored), &cur); err != nil {
				return nil, err
			}
		}
		next, err := change(cur)
		if err != nil {
			return nil, err
		}
		return next.doc(), nil
	})
	if err != nil {
		return err
	}
	s.seenRev.CompareAndSwap(rev-1, rev) // our own count, as in write
	if tenant == "" {
		s.Invalidate()
	} else {
		s.InvalidateTenant(tenant)
	}
	return nil
}

// changeDoc rewrites the document of one row within one transaction, so that two changes at once both count: change
// gets what is stored ("" for nothing), may write what belongs with it through q, and gives the new document. An error
// of change writes nothing. It answers the settings' revision the change made.
func (s *Service) changeDoc(ctx context.Context, row store.LayeredRow, by string, change func(q store.Q, stored string) (any, error)) (rev int64, err error) {
	err = s.st.Tx(ctx, func(q store.Q) error {
		// The revision first: its row is held until the end, so that the next change reads what this one wrote.
		var err error
		if rev, err = store.BumpSettingsRev(ctx, q); err != nil {
			return err
		}
		stored := ""
		have, err := store.GetLayered(ctx, q, row.Layer, row.LayerID, row.Key, store.SourceManual)
		switch {
		case err == nil:
			stored = have.Value
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		next, err := change(q, stored)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		row.Value, row.SetBy, row.Updated = string(raw), by, s.now()
		return store.PutLayeredFields(ctx, q, row, true, false)
	})
	return rev, err
}
