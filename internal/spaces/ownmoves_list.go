package spaces

// How far a person's moves are, the same on every device.

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/store"
)

// The states of a move, in the order they are listed.
const (
	OwnFailed    = "failed"
	OwnRunning   = "running"
	OwnWaiting   = "waiting"
	OwnDone      = "done"
	OwnCancelled = "cancelled"
)

// OwnStates are the states, in the order the list has them.
var OwnStates = []string{OwnFailed, OwnRunning, OwnWaiting, OwnDone, OwnCancelled}

// OwnRepoView is a repository a move made.
type OwnRepoView struct {
	FullName string `json:"fullName"`
	HTMLURL  string `json:"htmlUrl"`
}

// OwnMove is the latest move of one space.
type OwnMove struct {
	Space, Name, State, Step string
	What                     []string
	// BytesTotal is nil until it is measured.
	BytesDone        int64
	BytesTotal       *int64
	Repo, AssetsRepo *OwnRepoView
	// Of a failed one.
	Code      string
	Retryable bool
	Limit     int64
	Count     int
	Files     []TooLargeFile
	Path      string
	PathBytes int64
}

// OwnSummary is the moves of a person taken together.
type OwnSummary struct {
	Total, Done, Failed, Cancelled, Running, Waiting int
	BytesDone                                        int64
	BytesTotal, SecondsLeft                          *int64
	LimitedUntil                                     *time.Time
}

// OwnMoves are the person's moves, in no order, and their summary; both nil when
// there are none.
func (m *Manager) OwnMoves(ctx context.Context, userID string) ([]OwnMove, *OwnSummary, error) {
	if m.single != nil {
		return nil, nil, ErrNotFound
	}
	q := m.opt.Store.Q()
	all, err := store.JobsBy(ctx, q, store.JobStorageOwn, userID)
	if err != nil {
		return nil, nil, err
	}
	now := m.opt.Now()
	var out []OwnMove
	sum := &OwnSummary{}
	var total int64
	unmeasured, repos := false, 0
	seen := map[string]bool{}
	var latest []*store.Job
	// The spaces the person still manages, whose names are those of now.
	var managed []string
	for _, j := range all {
		if seen[j.Subject] {
			continue
		}
		seen[j.Subject] = true
		latest = append(latest, j)
		ok, err := m.manages(ctx, userID, j.Subject)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			managed = append(managed, j.Subject)
		}
	}
	names, err := store.GetAdminSpaces(ctx, q, store.AllTenants(), managed) // spaces the person manages, by id
	if err != nil {
		return nil, nil, err
	}
	for _, j := range latest {
		if j.State == store.JobRunning {
			// The progress in memory is ahead of the row.
			if j, err = m.runner().Get(ctx, store.AllTenants(), j.ID); err != nil {
				return nil, nil, err
			}
		}
		p, r := ownOf(j)
		o := OwnMove{Space: j.Subject, Name: p.SpaceName, BytesDone: j.BytesDone}
		if p.Notes {
			o.What = append(o.What, "notes")
		}
		if p.Assets {
			o.What = append(o.What, "assets")
		}
		// A name the person can no longer see is the one they asked with.
		if row, ok := names[j.Subject]; ok {
			o.Name = row.Name
		}
		if r.Repo != nil {
			o.Repo = &OwnRepoView{r.Repo.FullName, r.Repo.HTMLURL}
		}
		if r.AssetsRepo != nil {
			o.AssetsRepo = &OwnRepoView{r.AssetsRepo.FullName, r.AssetsRepo.HTMLURL}
		}
		if r.Measured {
			t := r.NotesBytes + r.AssetsBytes
			o.BytesTotal = &t
		}
		sum.Total++
		switch j.State {
		case store.JobQueued:
			o.State = OwnWaiting
			sum.Waiting++
			if t := time.Unix(r.LimitedUntil, 0); r.LimitedUntil != 0 && t.After(now) && (sum.LimitedUntil == nil || t.After(*sum.LimitedUntil)) {
				sum.LimitedUntil = &t
			}
		case store.JobRunning:
			o.State, o.Step = OwnRunning, j.Step
			sum.Running++
		case store.JobDone:
			o.State = OwnDone
			sum.Done++
			if o.BytesTotal != nil {
				o.BytesDone = *o.BytesTotal
			}
		case store.JobCancelled:
			o.State = OwnCancelled
			sum.Cancelled++
		default:
			o.State = OwnFailed
			sum.Failed++
			if n := len(j.Failed); n > 0 {
				f := j.Failed[n-1]
				o.Code, o.Retryable, o.Path, o.PathBytes = f.Code, ConnectRetryable(f.Code), f.Path, f.Bytes
			} else {
				o.Code, o.Retryable = codeInternalFailure, true
			}
			if o.Code == SkipTooLarge {
				o.Limit, o.Count, o.Files = r.Limit, r.TooLargeAll, r.TooLarge
			}
		}
		if o.State != OwnCancelled {
			sum.BytesDone += o.BytesDone
			if o.BytesTotal == nil {
				unmeasured = unmeasured || o.State != OwnFailed
			} else {
				total += *o.BytesTotal
			}
		}
		if o.State == OwnWaiting || o.State == OwnRunning {
			if p.Notes && r.Repo == nil {
				repos++
			}
			if p.Assets && r.AssetsRepo == nil {
				repos++
			}
		}
		out = append(out, o)
	}
	if len(out) == 0 {
		return nil, nil, nil
	}
	if !unmeasured {
		sum.BytesTotal = &total
	}
	sum.SecondsLeft = m.ownSecondsLeft(userID, now, sum, repos)
	return out, sum, nil
}

// repoTakes is about how long a repository takes to make and look at.
const repoTakes = 5 * time.Second

func (m *Manager) ownSecondsLeft(userID string, now time.Time, sum *OwnSummary, repos int) *int64 {
	m.own.etaM.Lock()
	defer m.own.etaM.Unlock()
	if sum.Running+sum.Waiting == 0 || sum.BytesTotal == nil {
		delete(m.own.eta, userID)
		return nil
	}
	if m.own.eta == nil {
		m.own.eta = map[string]*etaTracker{}
	}
	e := m.own.eta[userID]
	if e == nil {
		e = &etaTracker{}
		m.own.eta[userID] = e
	}
	// Two repositories are made at once, as two moves run at once.
	extra := time.Duration(repos) * repoTakes / 2
	if sum.LimitedUntil != nil {
		extra += sum.LimitedUntil.Sub(now)
	}
	if s, ok := e.estimate(now, sum.BytesDone, max(*sum.BytesTotal-sum.BytesDone, 0), extra); ok {
		return &s
	}
	return nil
}

// SortOwnMoves puts them as they are listed: by state, and by name within one.
func SortOwnMoves(l []OwnMove) {
	slices.SortFunc(l, func(a, b OwnMove) int { return strings.Compare(OwnMoveKey(a), OwnMoveKey(b)) })
}

// OwnMoveKey orders a move in the list, and marks a place in it.
func OwnMoveKey(o OwnMove) string {
	rank, _ := json.Marshal(slices.Index(OwnStates, o.State))
	return string(rank) + "\x00" + store.FoldName(o.Name) + "\x00" + o.Space
}
