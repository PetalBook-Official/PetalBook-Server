package spaces

// The site's bucket for attachments (docs/api.md "Attachments in an S3-compatible
// bucket"): the administrator's setup of it, and what the manager keeps of the
// client, the spaces placed in it and the deletes it owes. The space's side of it
// (reading, writing and cleaning up attachments) is bucket_backend.go, moving
// attachments in and out bucket_move.go.
//
// Where the bytes are: an attachment is one object, <prefix><space id>/<path
// under assets/>. A row of bucket_objects is written once the object is in the
// bucket (checked by its digest), so a space only ever sees objects that are
// whole, and the bucket is never listed to find out what a space has. Deleting
// (a cleanup, a purge, a move back) removes the rows and queues the delete in
// one transaction; the queue (bucket_deletes) is worked off until the bucket has
// done every one. An object that a row names when its delete comes to be made is
// left (deleteUnneeded).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// ErrBucketInUse: the bucket cannot be removed or moved while spaces keep
// attachments in it, or deletes are owed (409 in_use).
var ErrBucketInUse = errors.New("spaces keep attachments in the bucket")

// ErrNoBucket: the site has no bucket (404 not_found on the administrator's
// routes; the space-side answers are those of settings).
var ErrNoBucket = errors.New("the site has no bucket for attachments")

// BucketCheckError: the bucket failed its check (422 bucket_check_failed).
type BucketCheckError struct{ Reason string }

func (e *BucketCheckError) Error() string { return "the bucket failed its check: " + e.Reason }

// BucketRequest is what an administrator sets.
type BucketRequest struct {
	Endpoint, Region, Bucket, Prefix string
	PathStyle                        bool
	AccessKey, SecretKey             string
}

// BucketView is the bucket as the administrator is shown it: never a key.
type BucketView struct {
	Endpoint, Region, Bucket, Prefix string
	PathStyle                        bool
	State, Reason                    string
	CheckedAt                        time.Time
	Spaces                           int
	Bytes                            int64
}

// bucketState is what the manager keeps for the bucket.
type bucketState struct {
	admin sync.Mutex // one change of the bucket at a time

	mu        sync.Mutex
	client    *assetbucket.Client
	clientFor string // what the client was made from
	has       int8   // 0 unknown, 1 yes, -1 no
	placed    map[string]bool
	placings  int // counts the changes of what placed holds
	tables    map[string]*bucketTable
	wake      chan struct{}
	started   bool
	noted     map[string]time.Time // when a change of state was last recorded, by state

	held     heldObjects
	sweeping sync.Mutex // one RunBucketDeletes at a time
}

var bucketNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var bucketRegionRe = regexp.MustCompile(`^[A-Za-z0-9._-]{0,64}$`)

const bucketKeyMax = 512

func bucketInvalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func validKey(k string) bool {
	if k == "" || len(k) > bucketKeyMax {
		return false
	}
	for _, r := range k {
		if r < 0x21 || r == 0x7f {
			return false
		}
	}
	return true
}

func (m *Manager) bucketOptions() assetbucket.Options { return m.opt.Bucket }

// --- the site's configuration ------------------------------------------------------

func (m *Manager) siteBucket(ctx context.Context) (*store.SiteBucket, error) {
	row, err := store.GetSiteBucket(ctx, m.opt.Store.Q())
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return row, err
}

// bucketClient is the client of the site's bucket, made from its row when the
// row changed; ErrNoBucket when there is none. The keys are opened from the
// secret box here and kept only in the client.
func (m *Manager) bucketClient(ctx context.Context) (*assetbucket.Client, error) {
	row, err := m.siteBucket(ctx)
	if err != nil {
		return nil, err
	}
	if row == nil {
		m.bk.setHas(false)
		return nil, ErrNoBucket
	}
	m.bk.setHas(true)
	from := strings.Join([]string{row.Endpoint, row.Region, row.Bucket, row.Prefix, fmt.Sprint(row.PathStyle), row.AccessEnc, row.SecretEnc}, "\x00")
	m.bk.mu.Lock()
	if m.bk.client != nil && m.bk.clientFor == from {
		c := m.bk.client
		m.bk.mu.Unlock()
		return c, nil
	}
	m.bk.mu.Unlock()
	c, err := m.buildBucketClient(row)
	if err != nil {
		return nil, err
	}
	m.bk.mu.Lock()
	m.bk.client, m.bk.clientFor = c, from
	m.bk.mu.Unlock()
	return c, nil
}

func (m *Manager) buildBucketClient(row *store.SiteBucket) (*assetbucket.Client, error) {
	box, err := m.box()
	if err != nil {
		return nil, err
	}
	ak, err := box.Open("site", "bucket.accessKey", row.AccessEnc)
	if err != nil {
		return nil, err
	}
	sk, err := box.Open("site", "bucket.secretKey", row.SecretEnc)
	if err != nil {
		return nil, err
	}
	return assetbucket.New(assetbucket.Config{Endpoint: row.Endpoint, Region: row.Region, Bucket: row.Bucket, Prefix: row.Prefix, PathStyle: row.PathStyle,
		AccessKey: string(ak), SecretKey: string(sk)}, m.bucketOptions())
}

func (b *bucketState) setHas(has bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if has {
		b.has = 1
	} else {
		b.has = -1
	}
}

// HasBucket reports whether the site has a bucket: what makes "bucket" a
// choice of storage.assets. Read once, then kept up to date by the changes made
// here.
func (m *Manager) HasBucket(ctx context.Context) bool {
	m.bk.mu.Lock()
	h := m.bk.has
	m.bk.mu.Unlock()
	if h != 0 {
		return h > 0
	}
	row, err := m.siteBucket(ctx)
	if err != nil {
		return false
	}
	m.bk.setHas(row != nil)
	return row != nil
}

func (m *Manager) bucketView(ctx context.Context, row *store.SiteBucket) (*BucketView, error) {
	use, err := store.SiteBucketUse(ctx, m.opt.Store.Q())
	if err != nil {
		return nil, err
	}
	return &BucketView{Endpoint: row.Endpoint, Region: row.Region, Bucket: row.Bucket, Prefix: row.Prefix, PathStyle: row.PathStyle,
		State: row.State, Reason: row.StateError, CheckedAt: row.CheckedAt, Spaces: use.Spaces, Bytes: use.Bytes}, nil
}

// Bucket is the site's bucket, or nil when it has none.
func (m *Manager) Bucket(ctx context.Context) (*BucketView, error) {
	row, err := m.siteBucket(ctx)
	if err != nil || row == nil {
		return nil, err
	}
	return m.bucketView(ctx, row)
}

// checkTimeout bounds a check of the bucket (a probe object written, read and
// deleted, with the client's retries).
const checkTimeout = 45 * time.Second

func reasonOf(err error) string {
	var e *assetbucket.Error
	if errors.As(err, &e) {
		return e.Msg
	}
	return "The bucket could not be reached."
}

// SetBucket sets the site's bucket: the address and the keys are checked with a
// probe object before anything is stored, and a bucket that fails is refused
// (*BucketCheckError). Keys left out keep the ones the bucket has (both or
// neither). The place of the bucket (endpoint, bucket, prefix) cannot change
// while spaces keep attachments in it (ErrBucketInUse).
func (m *Manager) SetBucket(ctx context.Context, req BucketRequest, by string) (*BucketView, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	box, err := m.box()
	if err != nil {
		return nil, err
	}
	req.Endpoint, req.Region, req.Bucket = strings.TrimSpace(req.Endpoint), strings.TrimSpace(req.Region), strings.TrimSpace(req.Bucket)
	u, err := assetbucket.ParseEndpoint(req.Endpoint)
	if err != nil {
		return nil, bucketInvalid("%s", err.Error())
	}
	req.Endpoint = u.String()
	switch {
	case !bucketNameRe.MatchString(req.Bucket):
		return nil, bucketInvalid("bucket is the bucket's name: 3 to 63 lowercase letters, digits, dots and hyphens")
	case !bucketRegionRe.MatchString(req.Region):
		return nil, bucketInvalid("region is not usable")
	case !assetbucket.ValidPrefix(req.Prefix):
		return nil, bucketInvalid("prefix is folders that end in /, like pb/")
	case (req.AccessKey == "") != (req.SecretKey == ""):
		return nil, bucketInvalid("accessKey and secretKey are given together")
	case req.AccessKey != "" && (!validKey(req.AccessKey) || !validKey(req.SecretKey)):
		return nil, bucketInvalid("the keys are not usable")
	}
	m.bk.admin.Lock()
	defer m.bk.admin.Unlock()
	old, err := m.siteBucket(ctx)
	if err != nil {
		return nil, err
	}
	now := m.opt.Now()
	row := store.SiteBucket{Endpoint: req.Endpoint, Region: req.Region, Bucket: req.Bucket, Prefix: req.Prefix, PathStyle: req.PathStyle, UpdatedBy: by, Created: now, Updated: now}
	switch {
	case req.AccessKey != "":
		if row.AccessEnc, err = box.Seal("site", "bucket.accessKey", []byte(req.AccessKey)); err != nil {
			return nil, err
		}
		if row.SecretEnc, err = box.Seal("site", "bucket.secretKey", []byte(req.SecretKey)); err != nil {
			return nil, err
		}
	case old != nil:
		row.AccessEnc, row.SecretEnc = old.AccessEnc, old.SecretEnc
	default:
		return nil, bucketInvalid("accessKey and secretKey are required")
	}
	if old != nil {
		row.Created = old.Created
		if old.Endpoint != row.Endpoint || old.Bucket != row.Bucket || old.Prefix != row.Prefix {
			if held, err := store.BucketHeld(ctx, m.opt.Store.Q()); err != nil {
				return nil, err
			} else if held > 0 {
				return nil, ErrBucketInUse
			}
		}
	}
	client, err := m.buildBucketClient(&row)
	if err != nil {
		return nil, bucketInvalid("%s", err.Error())
	}
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if err := client.Check(cctx); err != nil {
		return nil, &BucketCheckError{Reason: reasonOf(err)}
	}
	row.State, row.CheckedAt = store.BucketOK, m.opt.Now()
	if err := store.PutSiteBucket(ctx, m.opt.Store.Q(), row); err != nil {
		return nil, err
	}
	m.bk.setHas(true)
	m.kickBucketDeletes()
	return m.bucketView(ctx, &row)
}

// RemoveBucket removes the site's bucket; ErrBucketInUse while a space keeps
// attachments in it or deletes are owed, ErrNoBucket when there is none.
func (m *Manager) RemoveBucket(ctx context.Context) (*store.SiteBucket, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	m.bk.admin.Lock()
	defer m.bk.admin.Unlock()
	row, err := m.siteBucket(ctx)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrNoBucket
	}
	held, err := store.BucketHeld(ctx, m.opt.Store.Q())
	if err != nil {
		return nil, err
	}
	if held > 0 {
		return nil, ErrBucketInUse
	}
	if err := store.DeleteSiteBucket(ctx, m.opt.Store.Q()); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	m.bk.setHas(false)
	m.bk.mu.Lock()
	m.bk.client, m.bk.clientFor = nil, ""
	m.bk.mu.Unlock()
	return row, nil
}

// CheckBucket writes, reads and deletes a probe object and records what it
// found (state and reason); a failing bucket is answered, not an error.
func (m *Manager) CheckBucket(ctx context.Context) (*BucketView, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	client, err := m.bucketClient(ctx)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	state, reason := store.BucketOK, ""
	if err := client.Check(cctx); err != nil {
		state, reason = store.BucketFailing, reasonOf(err)
	}
	if err := store.RecordBucketCheck(ctx, m.opt.Store.Q(), state, reason, m.opt.Now()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrNoBucket
		}
		return nil, err
	}
	row, err := m.siteBucket(ctx)
	if err != nil || row == nil {
		return nil, errors.Join(err, ErrNoBucket)
	}
	return m.bucketView(ctx, row)
}

// noteBucketState records a change in how the bucket answers, seen by an
// upload, a read or a delete: at most one write a minute for each state, so a
// bucket that is down is not written about on every request.
func (m *Manager) noteBucketState(ok bool, err error) {
	state, reason := store.BucketOK, ""
	if !ok {
		state, reason = store.BucketFailing, reasonOf(err)
	}
	now := m.opt.Now()
	m.bk.mu.Lock()
	if m.bk.noted == nil {
		m.bk.noted = map[string]time.Time{}
	}
	if last, seen := m.bk.noted[state]; seen && now.Sub(last) < time.Minute {
		m.bk.mu.Unlock()
		return
	}
	if ok && m.bk.noted[store.BucketFailing].IsZero() {
		m.bk.mu.Unlock()
		return // it was never seen failing since the start: nothing to put right
	}
	m.bk.noted[state] = now
	if ok {
		delete(m.bk.noted, store.BucketFailing)
	}
	m.bk.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := store.RecordBucketCheck(ctx, m.opt.Store.Q(), state, reason, now); err != nil && !errors.Is(err, store.ErrNotFound) {
		m.log.Warn("could not record how the bucket answers", "error", err)
	}
}

// --- the spaces placed in it -------------------------------------------------------

// bucketPlacement is the space's row when its attachments are in the bucket
// (or were, and the last move is still shown); nil for none.
func (m *Manager) bucketPlacement(ctx context.Context, id string) (*store.SpaceBucket, error) {
	if m.single != nil {
		return nil, nil
	}
	sb, err := store.GetSpaceBucket(ctx, m.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, errPlaceUnknown(err)
	}
	return sb, nil
}

// errPlaceUnknown is the answer while the database does not say where a space
// keeps its attachments (503): taken for one that keeps them itself, the space
// would commit an upload to the repository of its pages.
func errPlaceUnknown(err error) error {
	return &space.UnavailableError{Msg: "Where the attachments of this space are kept could not be read; try again in a moment.", Err: err}
}

// bucketActive is the space's row when its attachments are in the bucket now, nil
// when they are not; *space.UnavailableError when that cannot be read.
func (m *Manager) bucketActive(ctx context.Context, id string) (*store.SpaceBucket, error) {
	if placed, err := m.bucketPlaced(ctx, id); err != nil || !placed {
		return nil, err
	}
	sb, err := m.bucketPlacement(ctx, id)
	if err != nil || sb == nil || !sb.Active() {
		return nil, err
	}
	return sb, nil
}

// refuseInBucket refuses what a space cannot do while its attachments are in the
// bucket.
func (m *Manager) refuseInBucket(ctx context.Context, id string) error {
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return err
	} else if sb != nil {
		return assetsConflict("The attachments are in the bucket; move them back into the space first (POST …/remote/assets/move-back).")
	}
	return nil
}

// testHookPlacesRead is called between reading the spaces placed and keeping them.
var testHookPlacesRead func(*Manager)

// bucketPlaced reports whether the space's attachments are in the bucket: from
// memory, read from the database once (the spaces placed are few and the check
// is made on every list of spaces). *space.UnavailableError when it cannot be read.
func (m *Manager) bucketPlaced(ctx context.Context, id string) (bool, error) {
	if m.single != nil {
		return false, nil
	}
	m.bk.mu.Lock()
	if p := m.bk.placed; p != nil {
		defer m.bk.mu.Unlock()
		return p[id], nil
	}
	placings := m.bk.placings
	m.bk.mu.Unlock()
	set, err := store.BucketSpaces(ctx, m.opt.Store.Q())
	if err != nil {
		return false, errPlaceUnknown(err)
	}
	if testHookPlacesRead != nil {
		testHookPlacesRead(m)
	}
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	if m.bk.placed == nil && m.bk.placings == placings {
		m.bk.placed = set // else a space was placed or taken out meanwhile: read again the next time
	}
	return set[id], nil
}

func (m *Manager) noteBucketPlaced(id string, on bool) {
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	m.bk.placings++
	if m.bk.placed == nil {
		return // read from the database when first needed
	}
	if on {
		m.bk.placed[id] = true
	} else {
		delete(m.bk.placed, id)
	}
}

// forgetBucketPlaced drops what is remembered of the spaces placed (a space
// went to the recycle bin or came back from it).
func (m *Manager) forgetBucketPlaced(id string) {
	m.bk.mu.Lock()
	m.bk.placed = nil
	m.bk.placings++
	delete(m.bk.tables, id)
	m.bk.mu.Unlock()
}

// bucketRow is the space's row as the move code, written for an attachment
// repository's row, reads it.
func bucketRow(sb *store.SpaceBucket) *store.Remote {
	return &store.Remote{SpaceID: sb.SpaceID, Role: store.RoleAssets, URL: "bucket", Provider: ViaBucket, Used: sb.Used, JobID: sb.JobID}
}

// bucketBytes is what the space's objects weigh, from the rows (0 for a space
// that is not in the bucket).
func (m *Manager) bucketBytes(ctx context.Context, id string) (int64, error) {
	if placed, err := m.bucketPlaced(ctx, id); err != nil || !placed {
		return 0, err
	}
	return store.SpaceBucketBytes(ctx, m.opt.Store.Q(), id)
}

// UseBucket places the attachments of a space in the site's bucket, as a new
// space whose settings say "bucket" is: nothing is moved (the space has no
// attachments yet), new uploads go to the bucket. A site without a bucket
// answers settings' setting_restricted.
func (m *Manager) UseBucket(ctx context.Context, h *Handle) error {
	return m.PlaceInBucket(ctx, h.Info.ID)
}

// PlaceInBucket is UseBucket for a space by its id (one just made, which follows a remote): when the
// space is open it takes the bucket for its attachments at once, else the next
// open does.
func (m *Manager) PlaceInBucket(ctx context.Context, id string) error {
	if m.single != nil {
		return ErrNotFound
	}
	if !m.HasBucket(ctx) {
		return &settings.Error{Code: settings.CodeRestricted, Msg: "The site has no bucket for attachments."}
	}
	// As for an attachment repository: a space with no remote keeps its
	// attachments in the space (the engine does not hand its uploads to a backend).
	if _, err := m.needSpaceRemote(ctx, id); err != nil {
		return err
	}
	// Read before the space is placed: one that is open and could not be given the
	// bucket would go on committing its uploads.
	b, err := m.bucketBackendOf(ctx, id)
	if err != nil {
		return errPlaceUnknown(err)
	}
	if err := m.placeInBucket(ctx, id); err != nil {
		return err
	}
	var sp *space.Space
	m.mu.Lock()
	if e := m.open[id]; e != nil {
		select {
		case <-e.done:
			sp = e.sp
		default:
		}
	}
	m.mu.Unlock()
	if sp != nil {
		sp.SetAssets(b)
	}
	return nil
}

func (m *Manager) placeInBucket(ctx context.Context, id string) error {
	if err := store.PlaceSpaceBucket(ctx, m.opt.Store.Q(), id, m.opt.Now()); err != nil {
		return err
	}
	m.AssetCache()
	m.noteBucketPlaced(id, true)
	return nil
}

// bucketPurge is what the purge of a space (the recycle item itemID) does for its
// objects: its rows go and everything under its folder is queued to be deleted,
// when the space had an object recorded or was placed in the bucket (the item
// keeps that row) whether or not one was.
func (m *Manager) bucketPurge(ctx context.Context, id, itemID string) error {
	if m.single != nil {
		return nil
	}
	var rows int64
	if err := m.opt.Store.Q().QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM bucket_objects WHERE space_id = ? LIMIT 1) o`, id).Scan(&rows); err != nil {
		return err
	}
	if rows == 0 {
		if !m.HasBucket(ctx) {
			return nil
		}
		had, err := store.RecycledHadBucket(ctx, m.opt.Store.Q(), itemID)
		if err != nil || !had {
			return err
		}
	}
	client, err := m.bucketClient(ctx)
	if errors.Is(err, ErrNoBucket) {
		return nil // nothing can be there: the bucket cannot be removed while rows are
	}
	if err != nil {
		return err
	}
	prefix := client.SpacePrefix(id)
	if err := m.opt.Store.Tx(ctx, func(q store.Q) error { return store.ForgetBucketObjects(ctx, q, id, prefix, m.opt.Now()) }); err != nil {
		return err
	}
	m.forgetBucketPlaced(id)
	m.kickBucketDeletes()
	return nil
}
