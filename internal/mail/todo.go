package mail

import "time"

// KindTodoReminder is the email of one or more to-do reminders of a person (docs/design/milestones/todo-reminders.md,
// sections 4 and 6). It carries no token or code: the link is the page's (or the to-do list's) plain address, so the
// notice is kept across a restart like the others with no token.
const KindTodoReminder = "todo_reminder"

func init() { Kinds = append(Kinds, KindTodoReminder) }

// TodoMail is what KindTodoReminder says: up to ten reminders and how many more there were.
type TodoMail struct {
	Items []TodoItem
	// More is how many reminders fell due together beyond the ones listed.
	More int
	// List is the address of the person's to-do list: the link of an email of several reminders, and the footer's.
	List string
}

// TodoItem is one reminder: its title, the space it is in ("" for a to-do with no page), the time in the zone the
// person chose it in, and where it leads (the page, or the list when the page is gone or there is none).
type TodoItem struct {
	Title, Space string
	At           time.Time
	// Zone is the IANA name of the zone At is in, shown after the time.
	Zone     string
	Link     string
	PageGone bool
}

// todoLine is where and when of a reminder: "space · time", the time as the language writes it.
func todoLine(it TodoItem, when string) string {
	if it.Space == "" {
		return when
	}
	return it.Space + " · " + when
}

// Busy says whether ordinary mail by the route (see EnqueueVia) should wait: the queue it goes into is more than half
// full, or the owner's share of it is at MaxPerSender. A caller that can try again later (the to-do scheduler) leaves
// what it would send until then, so that ordinary notices never crowd out the mail people ask for.
func (s *Service) Busy(route, owner string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if route != "" {
		return s.held["tenants"] > MaxTenantQueued/2 || s.held["r:"+route] >= MaxPerSender
	}
	return s.held["site"] > MaxQueue/2 || owner != "" && s.held["o:"+owner] >= MaxPerSender
}
