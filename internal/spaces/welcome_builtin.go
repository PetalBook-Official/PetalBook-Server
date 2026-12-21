package spaces

import (
	"context"
	"errors"
	"fmt"

	"petalbook.app/core/engine/locale"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/spaces/welcomepages"
	"petalbook.app/server/internal/store"
)

// The built-in welcome pages (Core's docs/api.md, "POST /api/admin/welcome/builtin"): the pages the binary carries,
// made into a space of the site's scope in one commit, once. The server remembers the space it made in a site
// record, and makes another only when that one is gone.

const (
	// BuiltinWelcomeRecord is the site record that holds the id of the space the server made from its built-in pages.
	BuiltinWelcomeRecord = "welcome_builtin"

	builtinWelcomeMessage = "Add the built-in welcome pages"
)

// ErrWelcomeNotMade says the built-in space could not be made now (the repository or the database failed): nothing
// is set and nothing is left that the next call would take for the space.
var ErrWelcomeNotMade = errors.New("the built-in welcome space could not be made")

// BuiltinWelcomeID is the space the server made from its built-in pages and that is still there: a space of the
// site's scope that is not personal and has a row (one in the recycle bin has none). "" when there is none.
func (m *Manager) BuiltinWelcomeID(ctx context.Context) (string, error) {
	q := m.opt.Store.Q()
	id, ok, err := store.GetSiteRecord(ctx, q, BuiltinWelcomeRecord)
	if err != nil || !ok || id == "" {
		return "", err
	}
	b, err := store.GetSpaceBrief(ctx, q, id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	case b.Personal || b.TenantID != store.DefaultTenantID:
		return "", nil
	}
	return id, nil
}

// MakeBuiltinWelcome returns the built-in welcome space, making it when there is none: named by the registry's word
// for lang, owned by the user, holding the pages of every language folder in one commit by the service. Calls are
// taken one at a time, so two at once make one space. A space that is there is never touched, so that what was
// edited stays. created says whether this call made it.
//
// A refusal to make a new space (the limits) is the error of Create; any other failure is ErrWelcomeNotMade, and
// the space half made is put in the recycle bin.
func (m *Manager) MakeBuiltinWelcome(ctx context.Context, userID, lang string) (in Info, created bool, err error) {
	if m.single != nil {
		return Info{}, false, ErrNotFound
	}
	m.builtinMu.Lock()
	defer m.builtinMu.Unlock()
	id, err := m.BuiltinWelcomeID(ctx)
	if err != nil {
		return Info{}, false, err
	}
	if id != "" {
		b, err := store.GetSpaceBrief(ctx, m.opt.Store.Q(), id)
		if err != nil {
			return Info{}, false, err
		}
		return Info{ID: b.ID, Name: b.Name}, false, nil
	}
	items, err := welcomepages.Items()
	if err != nil {
		return Info{}, false, fmt.Errorf("%w: %v", ErrWelcomeNotMade, err)
	}
	name := locale.WordsFor(lang, locale.Default).WelcomeSpace
	in, err = m.Create(ctx, userID, name)
	if err != nil {
		return Info{}, false, err
	}
	// From here the space exists: a client that goes away must not leave one nobody remembers.
	ctx = context.WithoutCancel(ctx)
	fail := func(cause error) (Info, bool, error) {
		m.log.Error("could not make the built-in welcome space", "space", in.ID, "error", cause)
		sc := store.AllTenants()
		if _, err := m.RecycleSpace(ctx, sc, in.ID, RecycleOptions{By: userID, Reason: "the built-in welcome pages were not written"}); err != nil {
			m.log.Error("could not put the half made welcome space in the recycle bin", "space", in.ID, "error", err)
		}
		return Info{}, false, fmt.Errorf("%w: %v", ErrWelcomeNotMade, cause)
	}
	if b, err := store.GetSpaceBrief(ctx, m.opt.Store.Q(), in.ID); err != nil {
		return fail(err)
	} else if b.TenantID != store.DefaultTenantID {
		return fail(fmt.Errorf("the space was made in organisation %s, not in the site's scope", b.TenantID))
	}
	if err := m.welcomeStep("builtin_write"); err != nil {
		return fail(err)
	}
	sp, release, err := m.Acquire(ctx, in.ID)
	if err != nil {
		return fail(err)
	}
	svc := m.serviceIdentity()
	_, _, err = sp.ImportCommitted(space.Author{Name: svc.Name, Email: svc.Email}, "", items, builtinWelcomeMessage)
	release()
	if err != nil {
		return fail(err)
	}
	if err := store.SetSiteRecord(ctx, m.opt.Store.Q(), BuiltinWelcomeRecord, in.ID, m.opt.Now()); err != nil {
		return fail(err)
	}
	return in, true, nil
}

// SetWelcomeFault sets a function that may fail a step of the welcome work (tests only).
func (m *Manager) SetWelcomeFault(f func(step string) error) {
	m.welcomeMu.Lock()
	m.welcomeFault = f
	m.welcomeMu.Unlock()
}
