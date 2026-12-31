package api

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/spaces"
)

// The site's bucket for attachments (docs/api.md "Attachments in an S3-compatible
// bucket"): the one S3-compatible bucket the site's administrators set up, where
// a space's attachments may be kept (storage.assets "bucket"). Its keys go to the
// secret box and are never answered back.

var siteBucketRoutes = []route{
	{"GET", "/api/admin/storage/bucket", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteGetBucket},
	{"PUT", "/api/admin/storage/bucket", needs(authz.SiteStorageManage).always(), true, false, false, (*server).sitePutBucket},
	{"DELETE", "/api/admin/storage/bucket", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteDeleteBucket},
	{"POST", "/api/admin/storage/bucket/check", needs(authz.SiteStorageManage).always(), true, false, false, (*server).siteCheckBucket},
}

func init() { routeTable = append(routeTable, siteBucketRoutes...) }

type bucketResp struct {
	Endpoint  string  `json:"endpoint"`
	Region    string  `json:"region"`
	Bucket    string  `json:"bucket"`
	Prefix    string  `json:"prefix"`
	PathStyle bool    `json:"pathStyle"`
	KeySet    bool    `json:"keySet"`
	State     string  `json:"state"`
	Reason    string  `json:"reason"`
	CheckedAt *string `json:"checkedAt"`
	Spaces    int     `json:"spaces"`
	Bytes     int64   `json:"bytes"`
}

func toBucket(v *spaces.BucketView) *bucketResp {
	if v == nil {
		return nil
	}
	r := &bucketResp{Endpoint: v.Endpoint, Region: v.Region, Bucket: v.Bucket, Prefix: v.Prefix, PathStyle: v.PathStyle, KeySet: true,
		State: v.State, Reason: v.Reason, Spaces: v.Spaces, Bytes: v.Bytes}
	if !v.CheckedAt.IsZero() {
		c := rfc3339(v.CheckedAt)
		r.CheckedAt = &c
	}
	return r
}

func (s *server) answerBucket(c *call, status int, v *spaces.BucketView) {
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, status, struct {
		Bucket *bucketResp `json:"bucket"`
	}{toBucket(v)})
}

func (s *server) auditBucket(c *call, detail map[string]any) {
	s.audit(c, auth.AuditEvent{Kind: "storage_bucket_changed", Actor: c.user().ID, Detail: detail})
}

// bucketFail answers the failures of the bucket's routes that have a shape of
// their own.
func (s *server) bucketFail(c *call, err error) {
	var ce *spaces.BucketCheckError
	switch {
	case errors.As(err, &ce):
		writeJSON(c.w, http.StatusUnprocessableEntity, errorBody{Error: "bucket_check_failed", Message: "The bucket did not pass its check: " + ce.Reason, Reason: ce.Reason})
	case errors.Is(err, spaces.ErrBucketInUse):
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "in_use", Message: "Spaces keep attachments in the bucket or are to, or deletes in it are still owed: the bucket stays while that is so."})
	case errors.Is(err, spaces.ErrNoBucket):
		writeError(c.w, http.StatusNotFound, "not_found", "The site has no bucket for attachments.")
	default:
		s.fail(c.w, err)
	}
}

func (s *server) siteGetBucket(c *call) {
	v, err := s.spaces.Bucket(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerBucket(c, http.StatusOK, v)
}

func (s *server) sitePutBucket(c *call) {
	var req struct {
		Endpoint  string `json:"endpoint"`
		Region    string `json:"region"`
		Bucket    string `json:"bucket"`
		Prefix    string `json:"prefix"`
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
		PathStyle bool   `json:"pathStyle"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	v, err := s.spaces.SetBucket(c.r.Context(), spaces.BucketRequest{Endpoint: req.Endpoint, Region: req.Region, Bucket: req.Bucket, Prefix: req.Prefix,
		PathStyle: req.PathStyle, AccessKey: req.AccessKey, SecretKey: req.SecretKey}, c.user().ID)
	if err != nil {
		s.bucketFail(c, err)
		return
	}
	s.auditBucket(c, map[string]any{"action": "set", "endpoint": v.Endpoint, "bucket": v.Bucket, "prefix": v.Prefix, "pathStyle": v.PathStyle, "state": v.State})
	s.answerBucket(c, http.StatusOK, v)
}

func (s *server) siteDeleteBucket(c *call) {
	old, err := s.spaces.RemoveBucket(c.r.Context())
	if err != nil {
		s.bucketFail(c, err)
		return
	}
	s.auditBucket(c, map[string]any{"action": "removed", "endpoint": old.Endpoint, "bucket": old.Bucket, "prefix": old.Prefix})
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) siteCheckBucket(c *call) {
	v, err := s.spaces.CheckBucket(c.r.Context())
	if err != nil {
		s.bucketFail(c, err)
		return
	}
	s.auditBucket(c, map[string]any{"action": "checked", "endpoint": v.Endpoint, "bucket": v.Bucket, "prefix": v.Prefix, "state": v.State, "reason": v.Reason})
	s.answerBucket(c, http.StatusOK, v)
}
