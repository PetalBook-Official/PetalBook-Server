package auth

import (
	"context"
	"errors"
	"maps"

	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/store"
)

// Unattended is who a sign-in stands for when nobody asks with it, for what the server
// sends by itself (internal/push): the device of an app, or the session of a browser. The
// principal is nil when that sign-in would not be let in now. Nothing is recorded as used,
// and no sign-in is ended here; the next request with it does that.
func (s *Service) Unattended(ctx context.Context, userID, deviceID, sessionID string) (*Principal, clientinfo.Client, error) {
	none := clientinfo.Client{}
	u, access, err := s.cachedEntry(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, none, nil
	}
	if err != nil || u.Disabled {
		return nil, none, err
	}
	now := s.now()
	if deviceID != "" {
		d, err := store.GetAppDevice(ctx, s.st.Q(), deviceID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, none, nil
		}
		if err != nil {
			return nil, none, err
		}
		idle, max := s.AppLifetimes(ctx, "")
		gap := now.Sub(d.LastSeen)
		if d.UserID != userID || !d.Ended.IsZero() || gap > idle || max > 0 && now.Sub(d.SignedIn) > max || s.AppRefused(ctx, "", d.Platform) {
			return nil, none, nil
		}
		marks, err := s.IdleAppProofs(ctx, userID, gap)
		if err != nil {
			return nil, none, err
		}
		proofs := maps.Clone(d.Proofs)
		if proofs == nil {
			proofs = map[string]store.Proof{}
		}
		maps.Copy(proofs, marks)
		return &Principal{User: *u, Access: access, Grant: AppGrant(d.ID, d.Name, d.Platform, d.RefreshFloor), Proofs: proofs},
			clientinfo.Client{Platform: d.Platform, OS: d.OS, Version: d.AppVersion}, nil
	}
	row, _, err := store.LookupSession(ctx, s.st.Q(), sessionID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, none, nil
	}
	if err != nil {
		return nil, none, err
	}
	// Only a browser's own session: not a held or restricted one, a sign-in under way, or
	// the session of a page in an app.
	if row.UserID != userID || row.Held || restrictedMethod(row.Method) || row.Client == ClientSignIn || row.Device != "" {
		return nil, none, nil
	}
	st := s.sec(ctx)
	idle, max := s.lifetimesOfPerson(ctx, st, u)
	gap := now.Sub(row.LastUsed)
	if gap > idle || now.Sub(row.Created) > max {
		return nil, none, nil
	}
	proofs := maps.Clone(row.Proofs)
	if proofs == nil {
		proofs = map[string]store.Proof{}
	}
	if gap > minProofIdle && !u.IsSiteAdmin() {
		at := now.UnixMilli()
		for t := range access.Members {
			if t == store.DefaultTenantID {
				continue
			}
			if tenantIdle, _ := s.lifetimesOf(ctx, st, t); gap > tenantIdle {
				proofs[t] = store.Proof{Method: store.ProofExpired, At: at, Seen: at, After: at}
			}
		}
	}
	return &Principal{User: *u, Access: access, SessionID: row.ID, SessionCreated: row.Created, Proofs: proofs}, row.Info, nil
}
