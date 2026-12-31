package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// AppDevice is an app that a person signed in to on a device, with the sign-in it
// holds (see app_devices in schema.sql).
type AppDevice struct {
	ID, UserID                     string
	Platform, OS, Name, AppVersion string
	Created, SignedIn, LastSeen    time.Time
	Proofs                         map[string]Proof
	// CurrentTenant is the organization its page last chose.
	CurrentTenant            string
	RefreshHash, RefreshPrev string
	RefreshGen, RefreshFloor int64
	// Ended is zero while the sign-in holds. EndedBy is device, self, admin, provider (a logout its identity provider asked for) or system.
	Ended                      time.Time
	EndedBy, EndReason, Copies string
	// Dropped are the offline copies, as they were, that the device's own sign-out took
	// off the list. Only what ends a sign-in sets it.
	Dropped []OfflineCopy
	// LeftAt is set by SignInAppDevice on a new device whose app had been one of the person's before: when that sign-in
	// ended. Only one that ended on the device itself, by its age or by the identity provider is told so.
	LeftAt time.Time
}

// Holds says that a refresh token is good, by its hash: it is the live one, or the one
// that took its place has not been presented yet.
func (d *AppDevice) Holds(hash string) bool {
	is := func(h string) bool { return h != "" && subtle.ConstantTimeCompare([]byte(h), []byte(hash)) == 1 }
	return is(d.RefreshHash) || is(d.RefreshPrev)
}

// Why the sign-in of an app ended, in the words the app is told.
const (
	AppSignedOut      = "device_signed_out"
	AppExpired        = "expired"
	AppReuse          = "reuse_detected"
	AppAccountDeleted = "account_deleted"
)

const (
	// MaxAppDevices is how many devices a person may be signed in on, and
	// MaxNewAppDevices how many they may add in 24 hours.
	MaxAppDevices    = 20
	MaxNewAppDevices = 10
)

// ErrDeviceLimit: the person is signed in on as many devices as they may.
var ErrDeviceLimit = errors.New("too many devices")

const appDeviceCols = `id, user_id, platform, os, name, app_version, created, signed_in, last_seen, proofs, refresh_hash, refresh_prev, refresh_gen, refresh_floor, ended, ended_by, end_reason, end_copies, current_tenant`

func appDevices(ctx context.Context, q Q, query string, args ...any) ([]AppDevice, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppDevice
	for rows.Next() {
		var d AppDevice
		var proofs string
		var created, signedIn, seen, ended int64
		if err := rows.Scan(&d.ID, &d.UserID, &d.Platform, &d.OS, &d.Name, &d.AppVersion, &created, &signedIn, &seen, &proofs,
			&d.RefreshHash, &d.RefreshPrev, &d.RefreshGen, &d.RefreshFloor, &ended, &d.EndedBy, &d.EndReason, &d.Copies, &d.CurrentTenant); err != nil {
			return nil, err
		}
		d.Created, d.SignedIn, d.LastSeen, d.Proofs = fromMS(created), fromMS(signedIn), fromMS(seen), decodeProofs(proofs)
		if ended > 0 {
			d.Ended = fromMS(ended)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetAppDevice finds a device, ended or not; ErrNotFound when there is none.
func GetAppDevice(ctx context.Context, q Q, id string) (*AppDevice, error) {
	l, err := appDevices(ctx, q, `SELECT `+appDeviceCols+` FROM app_devices WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, ErrNotFound
	}
	return &l[0], nil
}

// AppDevicesOf lists the devices of a person, those that ended lately as well.
func AppDevicesOf(ctx context.Context, q Q, user string) ([]AppDevice, error) {
	return appDevices(ctx, q, `SELECT `+appDeviceCols+` FROM app_devices WHERE user_id = ? ORDER BY created, id`, user)
}

// SignInAppDevice stores a sign-in that was finished. With was, the id the app had, and
// a device of the person's that is signed in under it, that device goes on with the new
// sign-in, and the tokens of the one before are void, as are its page's sessions (again). Else d is a new device:
// ErrDeviceLimit when the person has too many. from is the session the sign-in was made
// in ("" for none): what it keeps for a logout by its identity provider goes to the device.
func SignInAppDevice(ctx context.Context, q Q, d *AppDevice, was, from string) (again bool, err error) {
	provider := d.Proofs[DefaultTenantID].ProviderID
	logout := func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM app_device_saml WHERE device_id = ?`, d.ID); err != nil || from == "" {
			return err
		}
		_, err := q.Exec(ctx, `INSERT INTO app_device_saml(device_id, tenant_id, provider_id, name_id, session_index)
			SELECT CAST(? AS TEXT), '`+DefaultTenantID+`', provider_id, name_id, session_index FROM saml_sessions WHERE session_id = ?`, d.ID, from)
		return err
	}
	err = atomically(ctx, q, func(q Q) error {
		// Two at once must not both find room.
		var one int
		if err := q.QueryRow(ctx, `SELECT 1 FROM users WHERE id = ? AND deleted_at IS NULL AND disabled = 0`+forUpdate(q), d.UserID).Scan(&one); err != nil {
			return mapNoRows(err)
		}
		again, d.LeftAt = false, time.Time{}
		if was != "" {
			l, err := appDevices(ctx, q, `SELECT `+appDeviceCols+` FROM app_devices WHERE id = ? AND user_id = ? AND platform = ? AND ended = 0`+forUpdate(q), was, d.UserID, d.Platform)
			if err != nil {
				return err
			}
			if len(l) == 1 {
				again = true
				d.ID, d.Created, d.RefreshGen = l[0].ID, l[0].Created, l[0].RefreshGen+1
				d.RefreshFloor = d.RefreshGen
				_, err := q.Exec(ctx, `UPDATE app_devices SET os = ?, name = ?, app_version = ?, signed_in = ?, last_seen = ?, provider_id = ?, proofs = ?,
					refresh_hash = ?, refresh_prev = '', refresh_gen = ?, refresh_floor = ? WHERE id = ?`,
					d.OS, d.Name, d.AppVersion, ms(d.SignedIn), ms(d.LastSeen), provider, encodeProofs(d.Proofs), d.RefreshHash, d.RefreshGen, d.RefreshFloor, d.ID)
				if err != nil {
					return err
				}
				if err := logout(q); err != nil {
					return err
				}
				// The app has new keys at each sign-in and gives its address again.
				if err := DeleteDevicePushTarget(ctx, q, d.ID); err != nil {
					return err
				}
				return endDeviceSessions(ctx, q, d.ID, EndDevice, d.SignedIn)
			}
			var left int64
			err = q.QueryRow(ctx, `SELECT ended FROM app_devices WHERE id = ? AND user_id = ? AND platform = ? AND ended > 0
				AND (ended_by IN ('device', 'provider') OR end_reason = '`+AppExpired+`')`, was, d.UserID, d.Platform).Scan(&left)
			if err == nil {
				d.LeftAt = fromMS(left)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var active, fresh int
		if err := q.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN ended = 0 THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN created > ? THEN 1 ELSE 0 END), 0)
			FROM app_devices WHERE user_id = ?`, ms(d.Created.Add(-24*time.Hour)), d.UserID).Scan(&active, &fresh); err != nil {
			return err
		}
		if active >= MaxAppDevices || fresh >= MaxNewAppDevices {
			return ErrDeviceLimit
		}
		_, err := q.Exec(ctx, `INSERT INTO app_devices(id, user_id, platform, os, name, app_version, created, signed_in, last_seen, provider_id, proofs, refresh_hash)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, d.ID, d.UserID, d.Platform, d.OS, d.Name, d.AppVersion, ms(d.Created), ms(d.SignedIn), ms(d.LastSeen), provider, encodeProofs(d.Proofs), d.RefreshHash)
		if err != nil {
			return err
		}
		return logout(q)
	})
	return again, err
}

// MaxPageSessions is how many sessions the page of one device has at once: the one in
// use, and the one before it, with which requests may still be on their way.
const MaxPageSessions = 2

// StartAppSession stores x, the session of the page in an app, whose device, proofs and
// organization it takes from the device's row. ErrNotFound when the device's sign-in has
// ended, its person is gone or disabled, or it signed in again since floor. The rows are
// locked in the order of SignInAppDevice, so a session is never made beside an ending.
func StartAppSession(ctx context.Context, q Q, x Session, floor int64, method func(home Proof) string) error {
	return atomically(ctx, q, func(q Q) error {
		share := ""
		if isPostgres(q) {
			share = " FOR SHARE"
		}
		var one int
		if err := q.QueryRow(ctx, `SELECT 1 FROM users WHERE id = ? AND deleted_at IS NULL AND disabled = 0`+share, x.UserID).Scan(&one); err != nil {
			return mapNoRows(err)
		}
		l, err := appDevices(ctx, q, `SELECT `+appDeviceCols+` FROM app_devices WHERE id = ? AND user_id = ? AND ended = 0 AND refresh_floor = ?`+forUpdate(q), x.Device, x.UserID, floor)
		if err != nil {
			return err
		}
		if len(l) == 0 {
			return ErrNotFound
		}
		d := &l[0]
		x.Client, x.Proofs, x.CurrentTenant, x.Method = "app", d.Proofs, d.CurrentTenant, method(d.Proofs[DefaultTenantID])
		if only := d.Proofs[DefaultTenantID].Only; only != "" {
			x.CurrentTenant = only
		}
		if _, err := q.Exec(ctx, `UPDATE app_devices SET last_seen = ? WHERE id = ? AND last_seen < ?`, ms(x.Created), d.ID, ms(x.Created)); err != nil {
			return err
		}
		if err := InsertSession(ctx, q, x); err != nil {
			return err
		}
		_, err = q.Exec(ctx, `DELETE FROM sessions WHERE device_id = ? AND id <> ? AND id NOT IN
			(SELECT id FROM sessions WHERE device_id = ? AND id <> ? ORDER BY created DESC, id LIMIT ?)`, d.ID, x.ID, d.ID, x.ID, MaxPageSessions-1)
		return err
	})
}

// endDeviceSessions ends the sessions of the page of a device, recording why.
func endDeviceSessions(ctx context.Context, q Q, device, reason string, at time.Time) error {
	if _, err := q.Exec(ctx, `INSERT INTO session_ends(id, user_id, reason, ended) SELECT id, user_id, ?, ? FROM sessions WHERE device_id = ?
		ON CONFLICT(id) DO UPDATE SET reason = excluded.reason, ended = excluded.ended`, reason, ms(at), device); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM sessions WHERE device_id = ?`, device)
	return err
}

// RotateAppRefresh gives a device its next refresh token, whose hash is hash: d is the
// row as it was read, and prev the hash of the token that asked, which stays good until
// the new one is presented. false when the row has changed since: of two requests at
// once one wins. What d has as version and LastSeen is written with it, and gone: the
// organizations whose idle time has passed. Of the proofs that is all that is written,
// and not over what was proved to one of them since d was read.
func RotateAppRefresh(ctx context.Context, q Q, d *AppDevice, prev, hash string, gone map[string]Proof) (won bool, err error) {
	err = atomically(ctx, q, func(q Q) error {
		won = false
		var raw string
		err := q.QueryRow(ctx, `SELECT proofs FROM app_devices WHERE id = ? AND refresh_gen = ? AND refresh_hash = ? AND ended = 0`+forUpdate(q), d.ID, d.RefreshGen, d.RefreshHash).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(gone) > 0 {
			p := decodeProofs(raw)
			for t, mark := range gone {
				if p[t] == d.Proofs[t] {
					p[t] = mark
				}
			}
			raw = encodeProofs(p)
		}
		_, err = q.Exec(ctx, `UPDATE app_devices SET refresh_hash = ?, refresh_prev = ?, refresh_gen = refresh_gen + 1, app_version = ?, proofs = ?, last_seen = ? WHERE id = ?`,
			hash, prev, d.AppVersion, raw, ms(d.LastSeen), d.ID)
		won = err == nil
		return err
	})
	return won, err
}

// EndAppDevices ends sign-ins of a person, those of the devices ids or (nil) all of
// them, and gives the ones that held until now. by says who did it: device, self,
// admin or system.
func EndAppDevices(ctx context.Context, q Q, user string, ids []string, by, reason string, now time.Time) ([]AppDevice, error) {
	cond, args := `user_id = ? AND ended = 0`, []any{user}
	if ids != nil {
		if len(ids) == 0 {
			return nil, nil
		}
		cond, args = cond+` AND id IN (`+placeholders(len(ids))+`)`, withStrings(args, ids)
	}
	return endAppDevices(ctx, q, by, reason, now, cond, args...)
}

// endAppDevices is the one place where the sign-in of a device ends. The sessions of its
// page end with it, in the same transaction, and by "device" its offline copies too.
func endAppDevices(ctx context.Context, q Q, by, reason string, now time.Time, cond string, args ...any) (out []AppDevice, err error) {
	err = atomically(ctx, q, func(q Q) error {
		if out, err = appDevices(ctx, q, `SELECT `+appDeviceCols+` FROM app_devices WHERE `+cond+` ORDER BY id`+forUpdate(q), args...); err != nil || len(out) == 0 {
			return err
		}
		for i, d := range out {
			// The app removes its copies before it signs out. Ended from elsewhere, they
			// may still be on the device.
			if by == "device" {
				if out[i].Dropped, err = dropSignedOutCopies(ctx, q, d.ID, now); err != nil {
					return err
				}
			}
			if _, err := q.Exec(ctx, `UPDATE app_devices SET ended = ?, ended_by = ?, end_reason = ?, end_copies = '`+CopiesKeep+`', proofs = '{}' WHERE id = ? AND ended = 0`, ms(now), by, reason, d.ID); err != nil {
				return err
			}
			why := EndDevice // who ended it is in the device's row
			if reason == AppExpired {
				why = EndExpired
			}
			if err := endDeviceSessions(ctx, q, d.ID, why, now); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `DELETE FROM app_device_saml WHERE device_id = ?`, d.ID); err != nil {
				return err
			}
			if err := DeleteDevicePushTarget(ctx, q, d.ID); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// EndProviderDevices ends the sign-ins that were made through a provider.
func EndProviderDevices(ctx context.Context, q Q, provider string, now time.Time) ([]AppDevice, error) {
	return endAppDevices(ctx, q, "system", AppSignedOut, now, `ended = 0 AND provider_id = ?`, provider)
}

// EndUserProviderDevices ends those of one person.
func EndUserProviderDevices(ctx context.Context, q Q, userID, provider string, now time.Time) ([]AppDevice, error) {
	return endAppDevices(ctx, q, "system", AppSignedOut, now, `user_id = ? AND ended = 0 AND provider_id = ?`, userID, provider)
}

// KeepDeviceSAML notes with what a device proved something to an organization: x, of a SAML
// provider, or (nil) nothing that a logout could name.
func KeepDeviceSAML(ctx context.Context, q Q, device, tenant string, x *SAMLSession) error {
	if _, err := q.Exec(ctx, `DELETE FROM app_device_saml WHERE device_id = ? AND tenant_id = ?`, device, tenant); err != nil || x == nil {
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO app_device_saml(device_id, tenant_id, provider_id, name_id, session_index) VALUES (?, ?, ?, ?, ?)`,
		device, tenant, x.ProviderID, x.NameID, x.SessionIndex)
	return err
}

// EndSAMLDevices is EndSAMLSessions for devices. One that signed in through the provider
// has ended. One that only proved an organization's sign-in there (changed, by id) stays
// signed in without that proof, and the sessions of its page, which have it too, end.
func EndSAMLDevices(ctx context.Context, q Q, provider, nameID string, indexes []string, now time.Time) (ended []AppDevice, changed []string, err error) {
	named, args := `FROM app_device_saml WHERE provider_id = ? AND name_id = ?`, []any{provider, nameID}
	if len(indexes) > 0 {
		named, args = named+` AND session_index IN (`+placeholders(len(indexes))+`)`, withStrings(args, indexes)
	}
	err = atomically(ctx, q, func(q Q) error {
		ended, changed = nil, nil
		// All are locked at once, in the order of every other lock of devices.
		l, err := appDevices(ctx, q, `SELECT `+appDeviceCols+` FROM app_devices WHERE ended = 0 AND id IN (SELECT device_id `+named+` ORDER BY device_id LIMIT `+itoa(maxLogoutSessions)+`) ORDER BY id`+forUpdate(q), args...)
		if err != nil {
			return err
		}
		for _, d := range l {
			tenants, err := strCol(ctx, q, `SELECT tenant_id `+named+` AND device_id = ?`, append(args[:len(args):len(args)], d.ID)...)
			if err != nil {
				return err
			}
			if slices.Contains(tenants, DefaultTenantID) {
				gone, err := endAppDevices(ctx, q, "provider", AppSignedOut, now, `ended = 0 AND id = ?`, d.ID)
				if err != nil {
					return err
				}
				ended = append(ended, gone...)
				continue
			}
			had := false
			for _, t := range tenants {
				// Proved in another way since, it is not the provider's to take back.
				if p := d.Proofs[t]; p.Method == ProofSSO && p.ProviderID == provider {
					had = true
					delete(d.Proofs, t)
					if p.After > 0 {
						// Nor does what the organization's idle time ended count again.
						d.Proofs[t] = Proof{Method: ProofExpired, At: p.After, Seen: p.After, After: p.After}
					}
				}
				if err := KeepDeviceSAML(ctx, q, d.ID, t, nil); err != nil {
					return err
				}
			}
			if !had {
				continue
			}
			if _, err := q.Exec(ctx, `UPDATE app_devices SET proofs = ? WHERE id = ?`, encodeProofs(d.Proofs), d.ID); err != nil {
				return err
			}
			if err := endDeviceSessions(ctx, q, d.ID, EndDevice, now); err != nil {
				return err
			}
			changed = append(changed, d.ID)
		}
		return nil
	})
	return ended, changed, err
}

// endScopedDevices ends the sign-ins of a person that are for one organization only
// (Proof.Only).
func endScopedDevices(ctx context.Context, q Q, user, tenant string, now time.Time) ([]AppDevice, error) {
	l, err := appDevices(ctx, q, `SELECT `+appDeviceCols+` FROM app_devices WHERE user_id = ? AND ended = 0`, user)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, d := range l {
		if d.Proofs[DefaultTenantID].Only == tenant {
			ids = append(ids, d.ID)
		}
	}
	return EndAppDevices(ctx, q, user, ids, "admin", AppSignedOut, now)
}

// ExpireAppDevices ends the sign-ins that were not used since idle, or that were made
// before old (zero: at any time), a batch at a time.
func ExpireAppDevices(ctx context.Context, q Q, idle, old, now time.Time) ([]AppDevice, error) {
	const some = `id IN (SELECT id FROM app_devices WHERE ended = 0 AND `
	out, err := endAppDevices(ctx, q, "system", AppExpired, now, some+`last_seen < ? ORDER BY last_seen LIMIT 500)`, ms(idle))
	if err != nil || old.IsZero() {
		return out, err
	}
	more, err := endAppDevices(ctx, q, "system", AppExpired, now, some+`signed_in < ? ORDER BY signed_in LIMIT 500)`, ms(old))
	return append(out, more...), err
}

// purgeAppDevices is what the purge of a person does here: what their devices keep is
// to be removed, whenever their sign-ins ended, and nothing says any more what they were.
func purgeAppDevices(ctx context.Context, q Q, user string, now time.Time) error {
	if _, err := q.Exec(ctx, `DELETE FROM push_targets WHERE user_id = ?`, user); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE app_devices SET name = '', os = '', proofs = '{}', ended = ?, ended_by = 'system', end_reason = '`+AppAccountDeleted+`', end_copies = '`+CopiesRemove+`' WHERE user_id = ?`, ms(now), user)
	return err
}

// SweepAppDevices forgets the sign-ins that ended 90 days ago, and those whose copies
// are to be removed after 400. Those of an account that may be restored or purged yet
// stay: a purge has something to tell their devices.
func SweepAppDevices(ctx context.Context, q Q, now time.Time) error {
	_, err := q.Exec(ctx, `DELETE FROM app_devices WHERE id IN (SELECT d.id FROM app_devices d WHERE d.ended > 0 AND d.ended < ?
		AND (d.ended < ? OR d.end_copies <> '`+CopiesRemove+`'
			AND NOT EXISTS (SELECT 1 FROM offline_copies c WHERE c.credential_kind = 'app' AND c.credential = d.id AND c.removal_asked > 0 AND c.removal_done = 0))
		AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = d.user_id AND u.deleted_at IS NOT NULL AND u.recycle_item <> '')
		ORDER BY d.ended LIMIT 1000)`, ms(now.Add(-endsKept)), ms(now.Add(-removalsKept)))
	return err
}
