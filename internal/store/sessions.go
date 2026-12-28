package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/clientinfo"
)

// Session is a sign-in. Its id is the SHA-256 of the cookie value, never the value.
type Session struct {
	ID       string
	UserID   string
	Created  time.Time
	LastUsed time.Time
	// Held: the session may only register a passkey and sign out.
	Held bool
	// UserAgent and Method are what the administrator's list of a person's
	// sessions shows (see the schema); empty when not known.
	UserAgent, Method string
	// 3.7 (see the schema): the client ("web", "signin" or "app", "" is "web"), the
	// organisation the session last chose ("" is none) and its proofs by tenant
	// id: the personal home's is the sign-in itself, an organisation's a
	// verification made for it afterwards.
	Client        string
	CurrentTenant string
	Proofs        map[string]Proof
	// Device is the app_devices row of a page's session in an app, and Platform that
	// app's (LookupSession); both "" for any other session.
	Device, Platform string
	// Info is what the client said it is (the zero value when it did not), and ClientDay the last UTC day the
	// session was counted (clientusage.go). Neither decides anything about the session.
	Info      clientinfo.Client
	ClientDay string
}

// Proof is how a session proved itself to one tenant. The personal home's
// (DefaultTenantID) is the sign-in: its Method is password, passkey, sso or
// social, with the provider of the last two, and Passkey is when a passkey was
// last presented in the session (0: never). An organisation's is a
// verification made for it after the sign-in: sso (with the provider), passkey,
// or expired, which is no proof at all (the organisation's idle time passed).
// At is when it was made, in epoch milliseconds; Seen is kept equal to it.
// After, on an organisation's, is when it last went idle: only what was proved
// after that counts for it, the sign-in included, and a verification made
// later keeps the mark.
type Proof struct {
	Method string `json:"method"`
	// Provider is the provider's slug, as people read it; ProviderID its id,
	// which is what is checked.
	Provider   string `json:"provider,omitempty"`
	ProviderID string `json:"pid,omitempty"`
	At         int64  `json:"at"`
	Seen       int64  `json:"seen"`
	Passkey    int64  `json:"passkey,omitempty"`
	After      int64  `json:"after,omitempty"`
	// Only, on the personal home's proof, is the one organisation the session
	// is for: it came from that organization's own single sign-on by the
	// domain rule (a scoped link), so it proves the person to that
	// organization and to nothing else: not their personal home, not another
	// organization (auth.GateOf, the routes' scope check).
	Only string `json:"only,omitempty"`
	// Reverified, on the personal home's proof, is when the person last verified
	// themselves again in this session (epoch milliseconds, 0 for never) and
	// ReverifiedBy how: password, passkey, email or signin. It is the account's own, not an
	// organisation's; it never slides and ends with the session (auth.Fresh).
	Reverified   int64  `json:"rv,omitempty"`
	ReverifiedBy string `json:"rvby,omitempty"`
	// For, on the personal home's proof, is the one act the person last verified
	// themselves for, ForAt when and ForBy how. It counts for that act and nothing
	// else, and the act takes it away (auth.FreshFor).
	For   string `json:"for,omitempty"`
	ForAt int64  `json:"forAt,omitempty"`
	ForBy string `json:"forBy,omitempty"`
	// First, on the personal home's proof: when the session began nobody had used the account yet.
	First bool `json:"first,omitempty"`
}

// The methods of a proof.
const (
	ProofPassword = "password"
	ProofPasskey  = "passkey"
	ProofSSO      = "sso"
	ProofSocial   = "social"
	ProofExpired  = "expired"
	// ProofEmergency is the proof of an emergency account's entry to the organisation it
	// is one of: one hour, never extended, administration routes only.
	ProofEmergency = "emergency"
)

func encodeProofs(p map[string]Proof) string {
	if len(p) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(p) // a map of plain values cannot fail
	return string(b)
}

func decodeProofs(s string) map[string]Proof {
	p := map[string]Proof{}
	if s != "" {
		_ = json.Unmarshal([]byte(s), &p) // a damaged value is no proof
	}
	if p == nil {
		p = map[string]Proof{}
	}
	return p
}

// forUpdate locks the rows a SELECT reads until the transaction ends, where
// the database has row locks (SQLite has one writer).
func forUpdate(q Q) string {
	if isPostgres(q) {
		return " FOR UPDATE"
	}
	return ""
}

// MaxUserAgent is the longest user agent a session keeps (bytes).
const MaxUserAgent = 200

func InsertSession(ctx context.Context, q Q, s Session) error {
	// The browser's name for itself is any bytes; what is kept is text.
	ua := strings.ReplaceAll(strings.ToValidUTF8(s.UserAgent, ""), "\x00", "")
	if len(ua) > MaxUserAgent {
		ua = strings.ToValidUTF8(ua[:MaxUserAgent], "")
	}
	client := s.Client
	if client == "" {
		client = "web"
	}
	i := s.Info
	_, err := q.Exec(ctx, `INSERT INTO sessions(id, user_id, created, last_used, held, user_agent, method, current_tenant, proofs, client, device_id,
		platform, os, browser, app_version, web_build, client_day) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ID, s.UserID, ms(s.Created), ms(s.LastUsed), b2i(s.Held), ua, s.Method, s.CurrentTenant, encodeProofs(s.Proofs), client, s.Device,
		i.Platform, i.OS, i.Browser, i.Version, i.Build, s.ClientDay)
	return err
}

// ListUserSessions is a person's sessions, the one used last first, but those of the
// pages in their apps, which are their devices'. A person has at most a few
// (TrimSessions), so the list is not paged.
func ListUserSessions(ctx context.Context, q Q, userID string) ([]Session, error) {
	rows, err := q.Query(ctx, `SELECT id, user_id, created, last_used, held, user_agent, method, platform, os, browser, app_version, web_build
		FROM sessions WHERE user_id = ? AND client <> 'app' ORDER BY last_used DESC, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var s Session
		var created, used, held int64
		if err := rows.Scan(&s.ID, &s.UserID, &created, &used, &held, &s.UserAgent, &s.Method,
			&s.Info.Platform, &s.Info.OS, &s.Info.Browser, &s.Info.Version, &s.Info.Build); err != nil {
			return nil, err
		}
		s.Created, s.LastUsed, s.Held = fromMS(created), fromMS(used), held != 0
		out = append(out, s)
	}
	return out, rows.Err()
}

// EndUserSession ends one session of the user, recording reason ("" records
// nothing, as a logout does); ErrNotFound when the user has no such session.
func EndUserSession(ctx context.Context, q Q, id, userID, reason string, at time.Time) error {
	res, err := q.Exec(ctx, `DELETE FROM sessions WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return err
	}
	if err := oneRow(res, nil); err != nil || reason == "" {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO session_ends(id, user_id, reason, ended) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET reason = excluded.reason, ended = excluded.ended`, id, userID, reason, ms(at))
	return err
}

// LookupSession is the session of a cookie hash or, when there is none, why it
// ended ("" when no record is kept) with ErrNotFound: one query either way, so a
// cookie that is not a session costs one round trip, not two.
func LookupSession(ctx context.Context, q Q, id string) (*Session, string, error) {
	var userID, reason, cur, proofs, client, method, platform, os, browser, version, build, day, device, app sql.NullString
	var created, used, held sql.NullInt64
	err := q.QueryRow(ctx, `SELECT s.user_id, s.created, s.last_used, s.held, e.reason, s.current_tenant, s.proofs, s.client, s.method,
			s.platform, s.os, s.browser, s.app_version, s.web_build, s.client_day, s.device_id, d.platform
		FROM (SELECT CAST(? AS TEXT) AS id) k
		LEFT JOIN sessions s ON s.id = k.id
		LEFT JOIN app_devices d ON d.id = s.device_id
		LEFT JOIN session_ends e ON e.id = k.id`, id).Scan(&userID, &created, &used, &held, &reason, &cur, &proofs, &client, &method,
		&platform, &os, &browser, &version, &build, &day, &device, &app)
	if err != nil {
		return nil, "", err
	}
	if !userID.Valid {
		if reason.String == EndProvider || reason.String == EndDevice {
			reason.String = EndElsewhere
		}
		return nil, reason.String, ErrNotFound
	}
	return &Session{ID: id, UserID: userID.String, Created: fromMS(created.Int64), LastUsed: fromMS(used.Int64), Held: held.Int64 != 0,
		Client: client.String, Device: device.String, Platform: app.String, Method: method.String, CurrentTenant: cur.String, Proofs: decodeProofs(proofs.String),
		Info: clientinfo.Client{Platform: platform.String, OS: os.String, Browser: browser.String, Version: version.String, Build: build.String}, ClientDay: day.String}, "", nil
}

func GetSession(ctx context.Context, q Q, id string) (*Session, error) {
	var s Session
	var created, used, held int64
	err := q.QueryRow(ctx, `SELECT id, user_id, created, last_used, held FROM sessions WHERE id = ?`, id).Scan(&s.ID, &s.UserID, &created, &used, &held)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	s.Created, s.LastUsed, s.Held = fromMS(created), fromMS(used), held != 0
	return &s, err
}

// GetSessionState is a session with the fields reserved for 3.7 (client,
// current context, proofs).
func GetSessionState(ctx context.Context, q Q, id string) (*Session, error) {
	s, err := GetSession(ctx, q, id)
	if err != nil {
		return nil, err
	}
	var proofs string
	if err := q.QueryRow(ctx, `SELECT current_tenant, proofs, client FROM sessions WHERE id = ?`, id).Scan(&s.CurrentTenant, &proofs, &s.Client); err != nil {
		return nil, err
	}
	s.Proofs = decodeProofs(proofs)
	return s, nil
}

// UpdateSessionState sets the context a session is in and its proofs. ErrNotFound
// when there is no such session.
func UpdateSessionState(ctx context.Context, q Q, id, currentTenant string, proofs map[string]Proof) error {
	res, err := q.Exec(ctx, `UPDATE sessions SET current_tenant = ?, proofs = ? WHERE id = ?`, currentTenant, encodeProofs(proofs), id)
	if err != nil {
		return err
	}
	return oneRow(res, nil)
}

// TouchSession records use. Callers do it at most once an hour per session.
// It writes last_used only: the context and proofs change through
// UpdateSessionState, never from a copy that may be old.
func TouchSession(ctx context.Context, q Q, id string, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE sessions SET last_used = ? WHERE id = ?`, ms(at), id)
	return err
}

func DeleteSession(ctx context.Context, q Q, id string) error {
	_, err := q.Exec(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

// SessionsEndedDisabled says whether disabling the user, at since or later, ended a session of theirs.
func SessionsEndedDisabled(ctx context.Context, q Q, userID string, since time.Time) (bool, error) {
	var ended bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM session_ends WHERE user_id = ? AND reason = ? AND ended >= ?)`, userID, EndDisabled, ms(since)).Scan(&ended)
	return ended, err
}

// DeleteUserSessions ends every session of the user except keep ("" keeps none).
//
// reason says why (one of the End* constants, never ""): a row of session_ends is
// kept for each, so the sign-in page can say so when the browser comes back.
func DeleteUserSessions(ctx context.Context, q Q, userID, keep, reason string, at time.Time) error {
	return deleteSessions(ctx, q, userID, `id`, keep, reason, at)
}

// DeleteSessionsBesideDevice ends every session of the user but those of the page in the
// app on device.
func DeleteSessionsBesideDevice(ctx context.Context, q Q, userID, device, reason string, at time.Time) error {
	return deleteSessions(ctx, q, userID, `device_id`, device, reason, at)
}

func deleteSessions(ctx context.Context, q Q, userID, col, keep, reason string, at time.Time) error {
	if _, err := q.Exec(ctx, `INSERT INTO session_ends(id, user_id, reason, ended) SELECT id, user_id, ?, ? FROM sessions WHERE user_id = ? AND `+col+` <> ?
		ON CONFLICT(id) DO UPDATE SET reason = excluded.reason, ended = excluded.ended`, reason, ms(at), userID, keep); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM sessions WHERE user_id = ? AND `+col+` <> ?`, userID, keep)
	return err
}

// EndSessionsByMethod ends every session that started with method (such as
// "sso:<slug>"), recording reason for each. A restricted session of a disabled
// account ("restricted:" and the method) ends with it.
func EndSessionsByMethod(ctx context.Context, q Q, method, reason string, at time.Time) error {
	restricted := "restricted:" + method
	if _, err := q.Exec(ctx, `INSERT INTO session_ends(id, user_id, reason, ended) SELECT id, user_id, ?, ? FROM sessions WHERE method = ? OR method = ?
		ON CONFLICT(id) DO UPDATE SET reason = excluded.reason, ended = excluded.ended`, reason, ms(at), method, restricted); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM sessions WHERE method = ? OR method = ?`, method, restricted)
	return err
}

// EndUserSessionsByMethod is EndSessionsByMethod for one person; it says how many ended.
func EndUserSessionsByMethod(ctx context.Context, q Q, userID, method, reason string, at time.Time) (int64, error) {
	restricted := "restricted:" + method
	if _, err := q.Exec(ctx, `INSERT INTO session_ends(id, user_id, reason, ended) SELECT id, user_id, ?, ? FROM sessions WHERE user_id = ? AND (method = ? OR method = ?)
		ON CONFLICT(id) DO UPDATE SET reason = excluded.reason, ended = excluded.ended`, reason, ms(at), userID, method, restricted); err != nil {
		return 0, err
	}
	res, err := q.Exec(ctx, `DELETE FROM sessions WHERE user_id = ? AND (method = ? OR method = ?)`, userID, method, restricted)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Why a session ended without the person signing out.
const (
	EndExpired   = "expired"              // idle or past its absolute lifetime
	EndElsewhere = "signed_out_elsewhere" // signed out everywhere, or revoked by an administrator
	EndPassword  = "password_changed"
	EndDisabled  = "disabled"
	// EndProvider is a logout that the person's identity provider asked for. LookupSession says EndElsewhere for it:
	// only what asks whether a browser is still known (auth's newdevice.go) tells the two apart.
	EndProvider = "signed_out_by_provider"
	// EndDevice is the end of a session of the page in an app, with the app's sign-in or before its next one. LookupSession
	// says EndElsewhere for it too: it is no reason to take a browser of the person for a new one.
	EndDevice = "signed_out_with_app"
)

// SessionEndedByProvider says whether a session was ended with EndProvider.
func SessionEndedByProvider(ctx context.Context, q Q, id string) (bool, error) {
	var by bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM session_ends WHERE id = ? AND reason = ?)`, id, EndProvider).Scan(&by)
	return by, err
}

// SignedOutElsewhere says whether a browser or an app of the user was signed out from elsewhere after the time: a session
// ended with EndElsewhere, or a device by the person or an administrator.
func SignedOutElsewhere(ctx context.Context, q Q, userID string, after time.Time) (bool, error) {
	var ended bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM session_ends WHERE user_id = ? AND reason = ? AND ended > ?)
		OR EXISTS (SELECT 1 FROM app_devices WHERE user_id = ? AND ended > ? AND ended_by IN ('self', 'admin'))`, userID, EndElsewhere, ms(after), userID, ms(after)).Scan(&ended)
	return ended, err
}

// EndSession records why a session of the user ended and deletes it.
func EndSession(ctx context.Context, q Q, id, userID, reason string, at time.Time) error {
	if _, err := q.Exec(ctx, `INSERT INTO session_ends(id, user_id, reason, ended) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET reason = excluded.reason, ended = excluded.ended`, id, userID, reason, ms(at)); err != nil {
		return err
	}
	return DeleteSession(ctx, q, id)
}

// DeleteUserSessionEnds forgets the records of a user's sessions that ended for
// reason (enabling a person again forgets `disabled`).
func DeleteUserSessionEnds(ctx context.Context, q Q, userID, reason string) error {
	_, err := q.Exec(ctx, `DELETE FROM session_ends WHERE user_id = ? AND reason = ?`, userID, reason)
	return err
}

// DeleteOldSessionEnds forgets the records made before the given time.
func DeleteOldSessionEnds(ctx context.Context, q Q, before time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM session_ends WHERE ended < ?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// TrimSessions keeps only the newest n sessions of a user, so signing in over
// and over cannot grow the table without bound. Those of the pages in apps are
// counted by StartAppSession.
func TrimSessions(ctx context.Context, q Q, userID string, n int) error {
	_, err := q.Exec(ctx, `DELETE FROM sessions WHERE user_id = ? AND client <> 'app' AND id NOT IN
		(SELECT id FROM sessions WHERE user_id = ? AND client <> 'app' ORDER BY last_used DESC, id LIMIT ?)`, userID, userID, n)
	return err
}

// ChangeSessionProofs changes the proofs of one session: change is given what
// is stored, in the transaction of the write, so that two changes never lose
// one another and nothing is written from a copy that may be old. It returns
// what was written. ErrNotFound when there is no such session.
func ChangeSessionProofs(ctx context.Context, q Q, id string, change func(map[string]Proof)) (map[string]Proof, error) {
	out, _, err := ChangeMemberProofs(ctx, q, id, "", change)
	return out, err
}

// ChangeMemberProofs is ChangeSessionProofs for a change that proves the
// session to a tenant: it is written only while the session's person is an
// active member of the tenant, read after the session's row is locked
// (ErrNotMember otherwise, and nothing is written). A removal or a suspension
// drops the tenant's proofs under the same lock (dropProofs), so whichever
// commits second sees the other: no proof outlives the membership it was made
// for. tenant "" or the personal home asks nothing of a membership.
//
// What the session of a page in an app proves is proved by the device, so it is
// written to the device and to its other sessions too, but for what is the session's
// alone (lasting). device is that device, "" for any other session.
func ChangeMemberProofs(ctx context.Context, q Q, id, tenant string, change func(map[string]Proof)) (out map[string]Proof, device string, err error) {
	err = atomically(ctx, q, func(q Q) error {
		var user string
		err := q.QueryRow(ctx, `SELECT device_id, user_id FROM sessions WHERE id = ?`, id).Scan(&device, &user)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// A device is locked before its sessions, as everywhere.
		var kept string
		cond, args := `id = ?`, []any{id}
		if device != "" {
			if err := q.QueryRow(ctx, `SELECT proofs FROM app_devices WHERE id = ? AND ended = 0`+forUpdate(q), device).Scan(&kept); err != nil {
				return mapNoRows(err)
			}
			cond, args = `device_id = ?`, []any{device}
		}
		rows, err := sessionProofs(ctx, q, cond, args...)
		if err != nil {
			return err
		}
		is := slices.IndexFunc(rows, func(r proofRow) bool { return r.id == id })
		if is < 0 {
			return ErrNotFound
		}
		if err := provesAsMember(ctx, q, tenant, user); err != nil {
			return err
		}
		was := rows[is].proofs
		out = maps.Clone(was)
		change(out)
		if err := setSessionProofs(ctx, q, id, out); err != nil || device == "" {
			return err
		}
		for i, r := range rows {
			if i != is && lasting(was, out, r.proofs) {
				if err := setSessionProofs(ctx, q, r.id, r.proofs); err != nil {
					return err
				}
			}
		}
		if p := decodeProofs(kept); lasting(was, out, p) {
			_, err = q.Exec(ctx, `UPDATE app_devices SET proofs = ? WHERE id = ?`, encodeProofs(p), device)
		}
		return err
	})
	return out, device, err
}

// ChangeDeviceProofs is ChangeMemberProofs for what the device itself proves, with no
// session of its page: its sessions get it too. ErrNotFound when the sign-in is not the
// person's or has ended.
func ChangeDeviceProofs(ctx context.Context, q Q, device, user, tenant string, change func(map[string]Proof)) error {
	return atomically(ctx, q, func(q Q) error {
		var raw string
		if err := q.QueryRow(ctx, `SELECT proofs FROM app_devices WHERE id = ? AND user_id = ? AND ended = 0`+forUpdate(q), device, user).Scan(&raw); err != nil {
			return mapNoRows(err)
		}
		rows, err := sessionProofs(ctx, q, `device_id = ?`, device)
		if err != nil {
			return err
		}
		if err := provesAsMember(ctx, q, tenant, user); err != nil {
			return err
		}
		was := decodeProofs(raw)
		is := maps.Clone(was)
		change(is)
		for _, r := range rows {
			if lasting(was, is, r.proofs) {
				if err := setSessionProofs(ctx, q, r.id, r.proofs); err != nil {
					return err
				}
			}
		}
		_, err = q.Exec(ctx, `UPDATE app_devices SET proofs = ? WHERE id = ?`, encodeProofs(is), device)
		return err
	})
}

// provesAsMember is ErrNotMember unless the person is an active member of the tenant, or
// it is none or the home.
func provesAsMember(ctx context.Context, q Q, tenant, user string) error {
	if tenant == "" || tenant == DefaultTenantID {
		return nil
	}
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ? AND state = 'active'`, tenant, user).Scan(&n)
	if err == nil && n == 0 {
		return ErrNotMember
	}
	return err
}

// lasting puts in p what of a change from was to is holds for the whole of a device,
// and says whether there was any: what was proved to an organization, and that a passkey
// was presented. An emergency entry and a step-up (Reverified, For) are one session's.
func lasting(was, is, p map[string]Proof) (any bool) {
	for t, v := range is {
		if t != DefaultTenantID && v != was[t] && v.Method != ProofEmergency {
			p[t], any = v, true
		}
	}
	if home, now := p[DefaultTenantID], is[DefaultTenantID].Passkey; now > home.Passkey {
		home.Passkey = now
		p[DefaultTenantID], any = home, true
	}
	return any
}

type proofRow struct {
	id     string
	proofs map[string]Proof
}

// sessionProofs locks and reads the proofs of sessions, in one order for all.
func sessionProofs(ctx context.Context, q Q, cond string, args ...any) ([]proofRow, error) {
	return proofRows(ctx, q, `SELECT id, proofs FROM sessions WHERE `+cond+` ORDER BY id`+forUpdate(q), args...)
}

func proofRows(ctx context.Context, q Q, query string, args ...any) ([]proofRow, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proofRow
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		out = append(out, proofRow{id, decodeProofs(raw)})
	}
	return out, rows.Err()
}

func setSessionProofs(ctx context.Context, q Q, id string, p map[string]Proof) error {
	_, err := q.Exec(ctx, `UPDATE sessions SET proofs = ? WHERE id = ?`, encodeProofs(p), id)
	return err
}

// dropProofs removes the proofs one tenant holds on every device and in every
// session of a person (their membership of it ended): a membership made again
// starts with none. A person has a few of either at most (MaxAppDevices, TrimSessions).
func dropProofs(ctx context.Context, q Q, userID, tenant string) error {
	devices, err := proofRows(ctx, q, `SELECT id, proofs FROM app_devices WHERE user_id = ? AND ended = 0 ORDER BY id`+forUpdate(q), userID)
	if err != nil {
		return err
	}
	for _, d := range devices {
		if _, has := d.proofs[tenant]; has {
			delete(d.proofs, tenant)
			if _, err := q.Exec(ctx, `UPDATE app_devices SET proofs = ? WHERE id = ?`, encodeProofs(d.proofs), d.id); err != nil {
				return err
			}
			if err := KeepDeviceSAML(ctx, q, d.id, tenant, nil); err != nil {
				return err
			}
		}
	}
	rows, err := sessionProofs(ctx, q, `user_id = ?`, userID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, has := r.proofs[tenant]; has {
			delete(r.proofs, tenant)
			if err := setSessionProofs(ctx, q, r.id, r.proofs); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteExpiredSessions removes sessions idle since idleBefore or older than
// createdBefore (recording each as ended at `at` for want of use), and reports
// how many. A session lives by its account's own lifetimes, which are the
// personal home's: the site's cutoffs, or home's when the personal home has its
// own, which everyone but a site administrator then goes by. An organisation's
// lifetimes cap its proof in a session (3.7), never the session, so no
// membership is looked at here.
func DeleteExpiredSessions(ctx context.Context, q Q, idleBefore, createdBefore, at time.Time, home *SessionCutoff) (int64, error) {
	var total int64
	type cut struct {
		col string
		at  time.Time
	}
	const people = `user_id IN (SELECT id FROM users WHERE site_admin = 0)`
	rest := ""
	if home != nil {
		for _, c := range []cut{{"last_used", home.IdleBefore}, {"created", home.CreatedBefore}} {
			n, err := deleteExpired(ctx, q, c.col, c.at, at, ` AND `+people)
			total += n
			if err != nil {
				return total, err
			}
		}
		rest = ` AND NOT ` + people
	}
	for _, c := range []cut{{"last_used", idleBefore}, {"created", createdBefore}} {
		n, err := deleteExpired(ctx, q, c.col, c.at, at, rest)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// SessionCutoff is when the sessions expire of those whose lifetimes differ
// from the site's: the personal home's people.
type SessionCutoff struct {
	IdleBefore, CreatedBefore time.Time
}

// deleteExpired removes the sessions whose col is before cutoff and which match
// the extra condition, recording each as ended at `at`.
func deleteExpired(ctx context.Context, q Q, col string, cutoff, at time.Time, extra string, args ...any) (int64, error) {
	if _, err := q.Exec(ctx, `INSERT INTO session_ends(id, user_id, reason, ended) SELECT id, user_id, ?, ? FROM sessions WHERE `+col+` < ?`+extra+`
		ON CONFLICT(id) DO NOTHING`, append([]any{EndExpired, ms(at), ms(cutoff)}, args...)...); err != nil {
		return 0, err
	}
	res, err := q.Exec(ctx, `DELETE FROM sessions WHERE `+col+` < ?`+extra, append([]any{ms(cutoff)}, args...)...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ReleaseSession lifts the hold of one session. It says whether this call
// lifted it: false when the session was not held (or is gone), so two requests
// that race to lift one hold are told apart.
func ReleaseSession(ctx context.Context, q Q, id string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE sessions SET held = 0 WHERE id = ? AND held = 1`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SessionHold says whether a session is held, and by the method of what (sessions.method): asked in a
// transaction that has the session's row locked, it holds for the rest of it.
func SessionHold(ctx context.Context, q Q, id string) (held bool, method string, err error) {
	var n int64
	err = q.QueryRow(ctx, `SELECT held, method FROM sessions WHERE id = ?`, id).Scan(&n, &method)
	return n != 0, method, mapNoRows(err)
}

// HoldSessionForPasskey keeps a session held, now for a passkey: its method
// becomes "password" (the sign-in it was), which is no hold for a new password.
func HoldSessionForPasskey(ctx context.Context, q Q, id string) error {
	_, err := q.Exec(ctx, `UPDATE sessions SET held = 1, method = 'password' WHERE id = ?`, id)
	return err
}

// ReleaseUserSessions lifts the hold of every session of the user.
func ReleaseUserSessions(ctx context.Context, q Q, userID string) error {
	_, err := q.Exec(ctx, `UPDATE sessions SET held = 0 WHERE user_id = ?`, userID)
	return err
}

// SetSessionTenant sets the organisation a session is in (3.7), leaving its
// proofs as they are; in an app the page's next session starts there too.
// ErrNotFound when there is no such session.
func SetSessionTenant(ctx context.Context, q Q, id, tenant string) error {
	return atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `UPDATE app_devices SET current_tenant = ? WHERE id = (SELECT device_id FROM sessions WHERE id = ?)`, tenant, id); err != nil {
			return err
		}
		return oneRow(q.Exec(ctx, `UPDATE sessions SET current_tenant = ? WHERE id = ?`, tenant, id))
	})
}
