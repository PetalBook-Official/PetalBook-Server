package space

import (
	"crypto/sha1"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
)

// Problems is what is wrong in one space, as the notification centre shows it.
type Problems struct {
	ID     string
	Name   string
	Counts map[string]int // by kind, only the kinds with problems
	Total  int
	// Sig changes when the problems do (it is what a person's "read" is kept against).
	Sig string
}

// ProblemsOf is the problems a space with the given counts (by kind, as
// CheckCounts gives them) has: nil when there are none.
func ProblemsOf(id, name string, counts map[string]int) *Problems {
	total := 0
	kinds := make([]string, 0, len(counts))
	for k, n := range counts {
		if n > 0 {
			total += n
			kinds = append(kinds, k)
		}
	}
	if total == 0 {
		return nil
	}
	sort.Strings(kinds)
	h := sha1.New()
	only := map[string]int{}
	for _, k := range kinds {
		only[k] = counts[k]
		h.Write([]byte(k + "=" + strconv.Itoa(counts[k]) + ";"))
	}
	return &Problems{ID: id, Name: name, Counts: only, Total: total, Sig: strings.TrimSpace(hex.EncodeToString(h.Sum(nil))[:12])}
}
