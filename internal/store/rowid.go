package store

import (
	"crypto/rand"
	"time"
)

// Row ids use the alphabet of page ids (Crockford base32) but are longer: six
// characters of creation time (seconds since 2020, so ids sort by age) and
// twelve random ones (60 bits). A page id has only 20 random bits, which is
// too few for rows made in bursts: a batch of invitations makes hundreds of
// jobs, mails and invitations in one second, and two of them met on a primary
// key (#308 for jobs).
//
// The time prefix is 30 bits and wraps after 2^30 seconds (around 2054); the
// lists sort by their created column and use the id only to break a tie, so
// nothing depends on the prefix. A job id is the name of an export's file
// (<id>.zip) and a feedback upload's id the name of its file, so the alphabet
// must stay letters and digits.
//
// Page, space, group and role ids keep the page id's shape: page.ValidID reads
// them (a space member's role is a built-in role's name or a role's id), and
// their writers try a new id when one is taken.
const (
	rowIDAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	rowIDTimeLen  = 6
	rowIDRandLen  = 12
)

var rowIDEpoch = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// NewRowID makes the id of a row whose id nothing reads the shape of (an
// opaque string to the API and the web app), for tables where many rows may
// be made in one second.
func NewRowID(now time.Time) string {
	secs := int64(now.Sub(rowIDEpoch) / time.Second)
	if secs < 0 {
		secs = 0
	}
	var b [rowIDTimeLen + rowIDRandLen]byte
	for i := rowIDTimeLen - 1; i >= 0; i-- {
		b[i] = rowIDAlphabet[secs&31]
		secs >>= 5
	}
	var r [rowIDRandLen]byte
	if _, err := rand.Read(r[:]); err != nil {
		panic("store: no randomness: " + err.Error())
	}
	for i, v := range r {
		b[rowIDTimeLen+i] = rowIDAlphabet[v&31]
	}
	return string(b[:])
}

// NewJobID makes the id of a job: a row id (NewRowID).
func NewJobID(now time.Time) string { return NewRowID(now) }
