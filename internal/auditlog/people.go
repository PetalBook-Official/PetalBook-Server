package auditlog

// MaxPeople is how many people one row names: a change of more people than that
// writes the first MaxPeople and the whole number as "count".
const MaxPeople = 500

// People puts the people a row is about into its detail as "users" (at most
// MaxPeople ids), and the whole number as "count" when there are more. It
// returns d.
func People(d map[string]any, users []string) map[string]any {
	if users == nil {
		users = []string{}
	}
	if len(users) > MaxPeople {
		d["count"] = len(users)
		users = users[:MaxPeople]
	}
	d["users"] = users
	return d
}

// PeopleOf is People for a list already cut to MaxPeople, of total people.
func PeopleOf(d map[string]any, users []string, total int) map[string]any {
	if users == nil {
		users = []string{}
	}
	if total > len(users) {
		d["count"] = total
	}
	d["users"] = users
	return d
}
