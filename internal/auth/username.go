package auth

import (
	"crypto/rand"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"petalbook.app/server/internal/spaces"
)

// madeUsernameTries is how often a username that is taken is drawn again
// before its number grows, and maxMadeUsernameTries before it is given up.
const (
	madeUsernameTries    = 3
	maxMadeUsernameTries = 20
)

// UsernameChangeEvery is how long a person waits between two changes of their
// username (users.username_changed; the first one is free).
const UsernameChangeEvery = 30 * 24 * time.Hour

// MakeUsername makes the username of an account from its display name: the
// name's Latin letters and digits joined with "-" ("user" when there are not
// two of them), and a number nobody of that name has. The number is always there
// and is drawn, not counted, so a username tells nothing of how many others
// exist and nobody gets a short name by coming first. It is never made from the address or from what a provider
// calls the person: the part before the @ often is the address, once the
// domain is known. try counts the draws that were taken.
func MakeUsername(name string, try int) string {
	n := 5
	if try >= madeUsernameTries {
		n = 8
	}
	return usernameStem(name) + "-" + randomDigits(n)
}

// usernameStem is the part of a made username that comes from the name.
func usernameStem(name string) string {
	if spaces.HoldsAddress(name) {
		name = ""
	}
	var b strings.Builder
	gap := false
	for _, r := range norm.NFD.String(name) {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue // the accent of the letter before it
		case r >= 'A' && r <= 'Z':
			r += 'a' - 'A'
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		default:
			gap = true
			continue
		}
		if gap && b.Len() > 0 {
			b.WriteByte('-')
		}
		gap = false
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) > 20 {
		out = strings.TrimRight(out[:20], "-")
	}
	if len(out) < 2 || UsernameReserved(out+"-") {
		return "user"
	}
	return out
}

// randomDigits is a number of n digits that does not begin with 0.
func randomDigits(n int) string {
	low := int64(1)
	for range n - 1 {
		low *= 10
	}
	d, err := rand.Int(rand.Reader, big.NewInt(9*low))
	if err != nil {
		panic("auth: no randomness: " + err.Error())
	}
	return strconv.FormatInt(low+d.Int64(), 10)
}

// UsernameReserved says whether a username (as NormalizeUsername gives it) may
// not be chosen or made: it would pass for the server or its staff, or for a
// purged account (store.TombstoneName). It is asked where a username is chosen
// in the app, and is no part of NormalizeUsername: an account that has such a
// name signs in with it as ever, and the command line may give one.
func UsernameReserved(username string) bool {
	switch username {
	case "admin", "administrator", "guest", "local", "petalbook", "root", "security", "support", "system":
		return true
	}
	return strings.HasPrefix(username, "deleted-")
}

// chosenUsername checks a username somebody chooses in the app.
func chosenUsername(in string) (string, error) {
	un, err := NormalizeUsername(in)
	if err == nil && UsernameReserved(un) {
		err = errUsernameReserved()
	}
	return un, err
}

func errUsernameReserved() *Error {
	return coded(400, "username_reserved", "This username is not available.")
}

// errUsernameChange is a change of one's username within UsernameChangeEvery of the last.
func errUsernameChange(next time.Time) *Error {
	e := coded(409, "username_change_limit", "You can change your username again on %s.", next.UTC().Format("2006-01-02"))
	e.NextAt = next
	return e
}

// GivenName is the display name an identity provider sends with an update, by
// the rule of madeName; "" leaves the name as it is.
func GivenName(name string) string { return madeName(name) }

// madeName is the display name an identity provider gave, or "" when it gave
// none or an address: the account then has its username for a name.
func madeName(name string) string {
	name = strings.TrimSpace(clip(name, 100))
	if spaces.HoldsAddress(name) {
		return ""
	}
	return name
}
