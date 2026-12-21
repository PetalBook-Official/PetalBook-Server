package mail

import (
	"fmt"
	"strings"
	"time"

	"petalbook.app/core/engine/locale"
)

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

var (
	weekdaysZH = [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
)

// todoTime formats an instant for a person in the language: the date, the weekday and the minute, then the zone.
func todoTime(lang string, it TodoItem) string {
	var s string
	if lang == locale.ZhCN {
		s = fmt.Sprintf("%d年%d月%d日 %s %s", it.At.Year(), int(it.At.Month()), it.At.Day(), weekdaysZH[it.At.Weekday()], it.At.Format("15:04"))
		if it.Zone != "" {
			s += "（" + it.Zone + "）"
		}
		return s
	}
	s = it.At.Format("Mon, 2 Jan 2006, 15:04")
	if it.Zone != "" {
		s += " (" + it.Zone + ")"
	}
	return s
}

func todoBody(lang string, v Vars) body {
	zh := false
	for _, t := range locale.Fallback(lang, "") {
		if t == locale.ZhCN {
			zh = true
			break
		}
		if t == locale.EnUS {
			break
		}
	}
	tag := locale.EnUS
	if zh {
		tag = locale.ZhCN
	}
	t := v.Todo
	list := ""
	if t != nil {
		list = t.List
	}
	foot := "You receive this email because you set a reminder in PetalBook. Manage reminders: " + list
	if zh {
		foot = "你在 PetalBook 中设置了提醒，因此收到此邮件。管理提醒：" + list
	}
	if t == nil || len(t.Items) == 0 {
		if zh {
			return body{subject: "提醒", foot: foot}
		}
		return body{subject: "Reminder", foot: foot}
	}
	line := func(it TodoItem) string {
		parts := []string{todoTime(tag, it)}
		if it.Space != "" {
			parts = append([]string{it.Space}, parts...)
		}
		return strings.Join(parts, " · ")
	}
	if len(t.Items) == 1 && t.More == 0 {
		it := t.Items[0]
		paras := []string{it.Title, line(it)}
		b := body{paras: paras, link: it.Link, foot: foot}
		switch {
		case zh:
			b.subject, b.linkLabel = "提醒："+it.Title, "打开页面"
			if it.PageGone {
				b.paras = append(b.paras, "此页面已被删除。")
				b.linkLabel = "打开待办"
			} else if it.Link == list {
				b.linkLabel = "打开待办"
			}
		default:
			b.subject, b.linkLabel = "Reminder: "+it.Title, "Open the page"
			if it.PageGone {
				b.paras = append(b.paras, "This page was deleted.")
				b.linkLabel = "Open your to-dos"
			} else if it.Link == list {
				b.linkLabel = "Open your to-dos"
			}
		}
		return b
	}
	n := len(t.Items) + t.More
	b := body{link: list, foot: foot}
	if zh {
		b.subject, b.linkLabel = fmt.Sprintf("%d 条提醒", n), "打开待办"
		b.paras = append(b.paras, fmt.Sprintf("你有 %d 条提醒：", n))
	} else {
		b.subject, b.linkLabel = fmt.Sprintf("%d reminders", n), "Open your to-dos"
		b.paras = append(b.paras, fmt.Sprintf("You have %d reminders:", n))
	}
	for _, it := range t.Items {
		b.paras = append(b.paras, it.Title+"\n"+line(it))
	}
	if t.More > 0 {
		if zh {
			b.paras = append(b.paras, fmt.Sprintf("另有 %d 条。", t.More))
		} else {
			b.paras = append(b.paras, fmt.Sprintf("and %d more.", t.More))
		}
	}
	return b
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
