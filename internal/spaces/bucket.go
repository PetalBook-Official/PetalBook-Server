package spaces

// The site's bucket for attachments (docs/api.md "Attachments in an S3-compatible
// bucket"): the administrator's setup of it, and what the manager keeps of the
// client, the spaces placed in it and the deletes it owes. The space's side of it
// (reading, writing and cleaning up attachments) is bucket_backend.go, moving
// attachments in and out bucket_move.go.
//
// Where the bytes are: an attachment is one object, <prefix><space id>/<object id>,
// with a row of the table attachments that is there before the object and goes after
// it (internal/store/attachments.go). A space only sees objects whose row says live,
// which are whole and checked by their digest, and the bucket is never listed. An
// object id is never used again, so a delete can only take what it was meant for.
// Deleting is the sweeper's (sweep.go).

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
	clientFor string                      // what the client was made from
	has       int8                        // 0 unknown, 1 yes, -1 no
	places    map[string]string           // where spaces keep their attachments, as read (store.AttachmentsGit and the others)
	placings  int                         // counts the changes of what places holds
	tables    map[string]*keptTable       // of the spaces with attachments in the bucket or on the disk (kept.go)
	held      map[*space.Space]*keptTable // the table each open space has
	working   map[string]bool             // the objects an upload is at: the sweeper passes over them
	started   bool
	noted     map[string]time.Time // when a change of state was last recorded, by state

	sweepers [2]sweeper // by sweptPlaces (sweep.go)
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
// here. An error is no answer: it is not the same as no bucket.
func (m *Manager) HasBucket(ctx context.Context) (bool, error) {
	m.bk.mu.Lock()
	h := m.bk.has
	m.bk.mu.Unlock()
	if h != 0 {
		return h > 0, nil
	}
	row, err := m.siteBucket(ctx)
	if err != nil {
		return false, &space.UnavailableError{Msg: "Whether the site has a bucket for attachments could not be read; try again in a moment.", Err: err}
	}
	m.bk.setHas(row != nil)
	return row != nil, nil
}

// needBucket is an error unless the site has a bucket: settings' setting_restricted
// when it has none.
func (m *Manager) needBucket(ctx context.Context) error {
	has, err := m.HasBucket(ctx)
	if err == nil && !has {
		err = &settings.Error{Code: settings.CodeRestricted, Msg: "The site has no bucket for attachments."}
	}
	return err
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
			} else if held {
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
	m.kickSweeper()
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
	if held || m.attachmentsBelongInBucket() {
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

// refuseHalfInBucket refuses an attachment repository to a space whose attachments are
// not all in one place yet: a move into the bucket or out of it is under way or did not
// end. One that has them all in the bucket takes it, and they go there.
func (m *Manager) refuseHalfInBucket(ctx context.Context, h *Handle) error {
	sb, err := m.bucketActive(ctx, h.Info.ID)
	if err != nil || sb == nil {
		return err
	}
	if m.moveActive(ctx, bucketRow(sb)) {
		return assetsConflict("The attachments are being moved.")
	}
	files, err := h.Space.AssetsAtHead(ctx)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		return assetsConflict("Not all attachments are in the bucket yet; finish that move, or move them back into the space.")
	}
	return nil
}

// testHookPlacesRead is called between reading where a space keeps its attachments and keeping it.
var testHookPlacesRead func(*Manager)

// placeOf is where the space keeps its attachments (store.AttachmentsGit,
// AttachmentsDisk or AttachmentsBucket): from memory, read from the database once. A space that has
// no row has nothing anywhere else. *space.UnavailableError when it cannot be
// read, or is a place this version does not know.
func (m *Manager) placeOf(ctx context.Context, id string) (string, error) {
	if m.single != nil {
		return store.AttachmentsGit, nil
	}
	if err := m.readPlaces(ctx, []string{id}); err != nil {
		return "", err
	}
	m.bk.mu.Lock()
	place, ok := m.bk.places[id]
	m.bk.mu.Unlock()
	if !ok { // not there, or it changed while it was read
		var err error
		if place, err = store.SpaceAttachments(ctx, m.opt.Store.Q(), id); errors.Is(err, store.ErrNotFound) {
			return store.AttachmentsGit, nil
		} else if err != nil {
			return "", errPlaceUnknown(err)
		}
	}
	switch place {
	case store.AttachmentsGit, store.AttachmentsDisk, store.AttachmentsBucket:
		return place, nil
	}
	return "", errPlaceUnknown(fmt.Errorf("%w (%q)", store.ErrPlaceUnknown, place))
}

// readPlaces reads where these spaces keep their attachments, those that are not
// known, in one query.
func (m *Manager) readPlaces(ctx context.Context, ids []string) error {
	if m.single != nil {
		return nil
	}
	var ask []string
	m.bk.mu.Lock()
	for _, id := range ids {
		if _, ok := m.bk.places[id]; !ok {
			ask = append(ask, id)
		}
	}
	placings := m.bk.placings
	m.bk.mu.Unlock()
	if len(ask) == 0 {
		return nil
	}
	read, err := store.SpacesAttachments(ctx, m.opt.Store.Q(), ask)
	if err != nil {
		return errPlaceUnknown(err)
	}
	if testHookPlacesRead != nil {
		testHookPlacesRead(m)
	}
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	if m.bk.placings != placings {
		return nil // a space changed its place meanwhile: read again the next time
	}
	if m.bk.places == nil {
		m.bk.places = map[string]string{}
	}
	for id, place := range read {
		switch place { // another is asked again
		case store.AttachmentsGit, store.AttachmentsDisk, store.AttachmentsBucket:
			m.bk.places[id] = place
		}
	}
	return nil
}

// bucketPlaced reports whether the space's attachments are in the bucket.
func (m *Manager) bucketPlaced(ctx context.Context, id string) (bool, error) {
	place, err := m.placeOf(ctx, id)
	return place == store.AttachmentsBucket, err
}

// notePlace is told that a space changed its place (after the database was).
func (m *Manager) notePlace(id, place string) {
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	m.bk.placings++
	if m.bk.places == nil {
		m.bk.places = map[string]string{}
	}
	m.bk.places[id] = place
}

// doubtPlace has the database asked again where the space keeps its attachments: a change of
// that may have been made, or not.
func (m *Manager) doubtPlace(id string) {
	m.bk.mu.Lock()
	defer m.bk.mu.Unlock()
	m.bk.placings++
	delete(m.bk.places, id)
}

// forgetPlace drops what is remembered of where the space keeps its attachments,
// and of what it has there (it went to the recycle bin or came back).
func (m *Manager) forgetPlace(id string) {
	m.bk.mu.Lock()
	m.bk.placings++
	delete(m.bk.places, id)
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
	return store.SpaceAttachmentBytes(ctx, m.opt.Store.Q(), id)
}

// placeInBucket records that a space's new attachments go to the bucket. Before it
// the caller reads what the space has there (bucketBackendOf) and after it gives it
// to the space (give): one that is open and could not be given the bucket would go
// on committing its uploads.
func (m *Manager) placeInBucket(ctx context.Context, id string) error {
	if err := store.PlaceSpaceBucket(ctx, m.opt.Store.Q(), id); err != nil {
		return err
	}
	m.AssetCache()
	m.notePlace(id, store.AttachmentsBucket)
	return nil
}

// newInBucket prepares a space that is being made to have its attachments in the
// bucket from the start: the place its row names, and what the space is given once
// that row is there (nil: it keeps them itself). Asked before anything is made that
// would stay.
func (m *Manager) newInBucket(ctx context.Context, id string, bucket bool) (string, *bucketBackend, error) {
	if !bucket {
		return store.AttachmentsGit, nil, nil
	}
	if err := m.needBucket(ctx); err != nil {
		return "", nil, err
	}
	bk, err := m.bucketBackendOf(ctx, id)
	if err != nil {
		return "", nil, err
	}
	return store.AttachmentsBucket, &bk, nil
}

// madeInBucket gives a space whose row was just made the bucket, before anybody can
// use it.
func (m *Manager) madeInBucket(sp *space.Space, bk *bucketBackend) {
	if bk == nil {
		return
	}
	m.AssetCache()
	m.notePlace(bk.id, store.AttachmentsBucket)
	bk.give(sp)
}
