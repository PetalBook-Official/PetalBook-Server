package store

import (
	"crypto/rand"
	"time"
)

// Job ids use the alphabet of page ids (Crockford base32) but are longer: six
// characters of creation time (seconds since 2020, so ids sort by age) and
// twelve random ones (60 bits). A page id has only 20 random bits, which
// is too few for jobs: a batch of invitations makes hundreds of jobs in one
// second, and two of them met on jobs.id.
//
// The time prefix is 30 bits and wraps after 2^30 seconds (around 2054); the
// job lists sort by the created column and use the id only to break a tie, so
// nothing depends on the prefix. The id is the name of an export's file
// (<id>.zip), so its alphabet must stay letters and digits.
const (
	jobIDAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	jobIDTimeLen  = 6
	jobIDRandLen  = 12
)

var jobIDEpoch = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// NewJobID makes the id of a job. Nothing reads a job id's shape: it is an
// opaque string to the API and the web app.
func NewJobID(now time.Time) string {
	secs := int64(now.Sub(jobIDEpoch) / time.Second)
	if secs < 0 {
		secs = 0
	}
	var b [jobIDTimeLen + jobIDRandLen]byte
	for i := jobIDTimeLen - 1; i >= 0; i-- {
		b[i] = jobIDAlphabet[secs&31]
		secs >>= 5
	}
	var r [jobIDRandLen]byte
	if _, err := rand.Read(r[:]); err != nil {
		panic("store: no randomness: " + err.Error())
	}
	for i, v := range r {
		b[jobIDTimeLen+i] = jobIDAlphabet[v&31]
	}
	return string(b[:])
}
