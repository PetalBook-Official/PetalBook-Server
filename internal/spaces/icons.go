package spaces

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"

	"petalbook.app/core/engine/images"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// A space's icon is kept in its repository (docs/api.md, "A space's icon"). The
// server also keeps it on the space's row (spaces.icon, spaces.icon_small) and
// in memory, as the list of its sync states is, so that a list of spaces shows
// the icons with no file read and no space opened, and so that the icon of a
// space that is evicted or archived (whose clone is not on the disk) is still
// there. It is brought up to date when the icon is changed through the API
// (SetIcon), when a space is opened and when a pull of the remote has run
// (refreshIcon): each of them compares with what is kept first, so a space whose
// icon did not change writes nothing.

// iconKey is the icon as spaces.icon keeps it: "" for none, "e:" and the emoji,
// "n:" and the name of the icon, with "|" and the color after it when it has
// one ("n:heart|red"; a name has no "|"), "i:" and the version of the image.
func iconKey(ic space.Icon) string {
	switch {
	case ic.Emoji != "":
		return "e:" + ic.Emoji
	case ic.Name != "":
		if ic.Color != "" {
			return "n:" + ic.Name + "|" + ic.Color
		}
		return "n:" + ic.Name
	case ic.Image && ic.Version != "":
		return "i:" + ic.Version
	}
	return ""
}

// knownColor is color when it is one of the eight colors of an icon, else "".
func knownColor(color string) string {
	if slices.Contains(space.IconColors, color) {
		return color
	}
	return ""
}

// IconOfKey is the icon of what spaces.icon keeps (the string iconKey makes).
func IconOfKey(k string) space.Icon {
	switch {
	case strings.HasPrefix(k, "e:"):
		return space.Icon{Emoji: k[2:]}
	case strings.HasPrefix(k, "n:"):
		name, color, _ := strings.Cut(k[2:], "|")
		// A color that is none of the eight is no color: what the row kept may be from another version.
		return space.Icon{Name: name, Color: knownColor(color)}
	case strings.HasPrefix(k, "i:"):
		return space.Icon{Image: true, Version: k[2:]}
	}
	return space.Icon{}
}

// iconTable is the icon of every space that has one, read once; after that it
// is kept up to date by setIconKey.
func (m *Manager) iconTable(ctx context.Context) map[string]string {
	m.mu.Lock()
	t := m.icons
	m.mu.Unlock()
	if t != nil {
		return t
	}
	t, err := store.SpaceIcons(ctx, m.opt.Store.Q())
	if err != nil {
		m.log.Warn("could not read the icons of the spaces", "error", err)
		return map[string]string{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.icons == nil {
		m.icons = t
	}
	return m.icons
}

func (m *Manager) iconKeyOf(ctx context.Context, id string) string {
	t := m.iconTable(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	return t[id]
}

// IconOf is the icon of one space, from the same memory as the lists' (no query once it is filled, and no space opened).
// Whether the person can open the space is for the caller to know.
func (m *Manager) IconOf(ctx context.Context, id string) space.Icon {
	return IconOfKey(m.iconKeyOf(ctx, id))
}

// SetIcon keeps the icon of a space the API changed, with the small copy of its
// image (nil unless it is one).
func (m *Manager) SetIcon(ctx context.Context, id string, ic space.Icon, small []byte) error {
	if m.single != nil {
		return nil
	}
	return m.setIconKey(ctx, id, iconKey(ic), small)
}

func (m *Manager) setIconKey(ctx context.Context, id, key string, small []byte) error {
	m.iconTable(ctx)
	enc := ""
	if key != "" && len(small) > 0 {
		enc = base64.StdEncoding.EncodeToString(small)
	}
	ok, err := store.SetSpaceIcon(ctx, m.opt.Store.Q(), id, key, enc)
	if err != nil || !ok {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.icons == nil {
		return nil // read from the row, with this change, when first needed
	}
	if key == "" {
		delete(m.icons, id)
	} else {
		m.icons[id] = key
	}
	return nil
}

// refreshIcon brings what is kept of the icon of the open space sp in line with
// its files: after it was opened and after a pull of its remote, which may have
// brought a new image or a new space.yml. An index-only copy (evicted) has none
// to read and changes nothing.
func (m *Manager) refreshIcon(ctx context.Context, id string, sp *space.Space) {
	if m.single != nil || sp == nil || sp.Evicted() {
		return
	}
	ic := sp.Icon()

	key := iconKey(ic)
	if key == m.iconKeyOf(ctx, id) {
		return
	}
	var small []byte
	if ic.Image {
		img, _, err := sp.IconImage()
		if err == nil {
			small, err = images.Thumbnail(img)
		}
		if err != nil {
			// What cannot be made small can still be shown: the list has the
			// icon, and the image is served from the space while it is there.
			m.log.Warn("could not make the small copy of a space's icon", "space", id, "error", err)
		}
	}
	if err := m.setIconKey(ctx, id, key, small); err != nil && !errors.Is(err, context.Canceled) {
		m.log.Warn("could not keep the icon of a space", "space", id, "error", err)
	}
}

// IconSmall is the small copy of the image that is a space's icon, with the
// version of the image it was made from: what is served for a space whose clone
// is not on the disk. ok is false when the icon is not an image or has no
// small copy.
func (m *Manager) IconSmall(ctx context.Context, id string) (version string, png []byte, ok bool, err error) {
	if m.single != nil {
		return "", nil, false, nil
	}
	key, small, err := store.SpaceIconSmall(ctx, m.opt.Store.Q(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil, false, nil
		}
		return "", nil, false, err
	}
	ic := IconOfKey(key)
	if !ic.Image || small == "" {
		return "", nil, false, nil
	}
	b, err := base64.StdEncoding.DecodeString(small)
	if err != nil || len(b) == 0 {
		return "", nil, false, nil
	}
	return ic.Version, b, true, nil
}
