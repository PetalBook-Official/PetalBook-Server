package announce

import "fmt"

func set(ids ...string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func sprint(v any) string { return fmt.Sprint(v) }
