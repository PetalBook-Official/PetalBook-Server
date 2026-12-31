package mail

import (
	"slices"
	"strings"
)

// What each kind says: which keys of the catalogue, with which variables. Here is every choice a condition makes,
// once for all languages; no text is written here.

// composer makes the body of one message.
type composer struct {
	c    *catalogue
	v    Vars
	vals values
}

func (m *composer) t(key string) string { return m.c.text(key, m.vals) }

// message is the body of the keys under prefix: subject, title, preheader, paragraph (then paragraph2 …), button and
// footer, each where the catalogue has it. A message with a button leads to Vars.Link.
func (m *composer) message(prefix string) body {
	b := body{subject: m.t(prefix + ".subject"), title: m.t(prefix + ".title"), preheader: m.t(prefix + ".preheader"),
		button: m.t(prefix + ".button"), foot: m.t(prefix + ".footer")}
	for _, k := range []string{".paragraph", ".paragraph2", ".paragraph3", ".paragraph4"} {
		if p := m.t(prefix + k); p != "" {
			b.paras = append(b.paras, p)
		}
	}
	if b.button != "" {
		b.link = m.v.Link
	}
	return b
}

// with is message with the text of another key as its first paragraph.
func (m *composer) with(prefix, paragraph string) body {
	b := m.message(prefix)
	p := m.t(prefix + "." + paragraph)
	if m.c.has(prefix + ".paragraph") {
		b.paras[0] = p
	} else {
		b.paras = append([]string{p}, b.paras...)
	}
	return b
}

func compose(c *catalogue, kind string, v Vars) body {
	m := &composer{c: c, v: v}
	m.vals = values{"site": v.Site, "name": v.Name, "username": v.Username, "handle": plainUsername(v.Username), "org": v.Org,
		"email": v.Email, "code": v.Code, "minutes": v.Minutes, "hours": v.Hours, "days": v.Days, "percent": v.Percent,
		"seconds": v.Seconds, "provider": v.Provider, "from": v.From}
	if v.From == "" {
		m.vals["from"] = m.t("common.unknownAddress")
	}
	m.vals["account"] = m.account()
	m.vals["linkOnce"] = m.t("common.linkOnce")
	m.vals["ignore"] = m.t("common.ignore")

	switch kind {
	case KindVerify:
		if m.vals["account"] != "" {
			return m.with(kind, "paragraphAccount")
		}
	case KindEmailClaimPrimary:
		if v.Replaces {
			return m.with(kind, "paragraphReplaces")
		}
	case KindRegisterJoinRequest:
		if v.Org == "" { // the site's own registration, held for its administrators' approval (5.14)
			return m.message(kind + ".site")
		}
	case KindReset:
		if len(v.Links) > 0 {
			b := m.message(kind)
			b.paras, b.link, b.button = []string{m.t("reset.accounts.paragraph")}, "", ""
			for _, l := range v.Links {
				b.rows = append(b.rows, row{title: l.Username, link: l.URL, button: m.t("reset.accounts.button")})
			}
			return b
		}
	case KindResetSSO:
		if v.Provider == "" { // no provider has a name
			return m.message(kind + ".generic")
		}
	case KindInvite, KindWelcome:
		m.vals["days"] = v.Hours / 24
	case KindInviteCode, KindReverifyCode, KindSignInCode, KindSignUpCode:
		b := m.message(kind)
		b.preheader, b.code = m.t("common.codePreheader"), v.Code
		if !v.At.IsZero() {
			m.vals["at"] = c.time("format.codeTime", v.At.UTC())
			b.facts = []string{m.t("common.requestedFrom")}
		}
		return b
	case KindEmergencyAction:
		b := m.message(kind)
		b.paras = append([]string{m.t(kind + "." + oneOf(c, kind, v.What, ".paragraph") + ".paragraph")}, b.paras...)
		return b
	case KindAccountNotice:
		what := v.What
		if what == NoticeSignInLinked && v.Email != "" {
			what = "signin_linked_email"
		}
		of := m.message(kind + "." + oneOf(c, kind, what, ".title"))
		b := m.message(kind)
		b.title, b.paras = of.title, of.paras
		return b
	case KindNewDevice:
		return m.device()
	case KindQuotaNear, KindQuotaOver:
		return m.quota(kind)
	case KindTermsChanged:
		if v.Org != "" {
			return m.with(kind, "paragraphOrg")
		}
	case KindSpaceInvite, KindPageInvite:
		return m.invitation(kind)
	case KindTodoReminder:
		return m.todo()
	case KindStorageDue:
		return m.storageDue()
	case KindReportReceived, KindModerationNotice:
		return m.report(kind)
	case KindAccountDeletionScheduled, KindAccountDeletionCanceled, KindAccountDeleted:
		m.vals["when"] = c.time("format.deletionTime", v.Due.UTC())
		if v.Cause == "apple" && kind == KindAccountDeletionCanceled {
			return m.message(kind + ".apple")
		}
	case KindAccountDeletionBlocked:
		m.vals["when"] = c.time("format.deletionTime", v.Due.UTC())
		return m.with(kind, oneOf(c, kind, v.What, ".paragraph")+".paragraph")
	}
	return m.message(kind)
}

// oneOf is the case what of a kind where the catalogue has it, else its "other".
func oneOf(c *catalogue, kind, what, field string) string {
	if what != "" && !strings.Contains(what, ".") && c.has(kind+"."+what+field) {
		return what
	}
	return "other"
}

// account names the account a message is about: "Name (username)", or what of the two there is.
func (m *composer) account() string {
	v := m.v
	switch {
	case v.Name != "" && v.Name != v.Username && v.Username != "":
		return m.t("common.account")
	case v.Username != "":
		return v.Username
	}
	return v.Name
}

func (m *composer) invitation(kind string) body {
	v := m.v
	inviter := "common.inviter"
	if v.Name != "" && v.Name != v.Username && !holdsLink(v.Name) {
		inviter = "common.inviterNamed"
	}
	m.vals["inviter"] = m.t(inviter)
	b := m.message(kind)
	paragraph := ".paragraph"
	if v.Register {
		paragraph = ".paragraphRegister"
	}
	b.paras, b.strong = []string{m.t(kind + paragraph)}, v.Email
	b.stop, b.stopLabel = v.Stop, m.t(kind+".stop")
	return b
}

func (m *composer) todo() body {
	t := m.v.Todo
	if t == nil {
		t = &TodoMail{}
	}
	const k = KindTodoReminder
	b := body{subject: m.t(k + ".subject"), title: m.t(k + ".title"), why: m.t(k + ".why")}
	if t.List != "" {
		b.stop, b.stopLabel = t.List, m.t(k+".stop")
	}
	for _, it := range t.Items {
		m.vals["when"] = m.c.time("format.reminderTime", it.At)
		if it.Zone != "" {
			m.vals["zone"] = it.Zone
			m.vals["when"] = m.t("format.reminderZone")
		}
		if it.Space != "" {
			m.vals["space"] = it.Space
			m.vals["when"] = m.t("format.reminderSpace")
		}
		b.rows = append(b.rows, row{title: it.Title, detail: m.vals["when"].(string)})
	}
	if len(t.Items) == 1 && t.More == 0 {
		it := t.Items[0]
		m.vals["title"] = it.Title
		b.subject, b.link, b.button = m.t(k+".single"), it.Link, m.t(k+".openPage")
		if it.PageGone {
			b.after, b.button = []string{m.t(k + ".pageGone")}, m.t(k+".openTodos")
		} else if it.Link == t.List {
			b.button = m.t(k + ".openTodos")
		}
	} else if len(t.Items) > 0 {
		m.vals["count"] = len(t.Items) + t.More
		b.subject = m.t(k + ".several")
		b.title, b.link, b.button = b.subject, t.List, m.t(k+".openTodos")
		if t.More > 0 {
			m.vals["count"] = t.More
			b.after = []string{m.t(k + ".more")}
		}
	}
	return b
}

func (m *composer) report(kind string) body {
	r := m.v.Report
	if r == nil {
		r = &ReportMail{}
	}
	if kind == KindReportReceived {
		to := ".org"
		if r.Site {
			to = ".site"
		}
		b := m.message(kind)
		b.paras, b.link = []string{m.t(kind + to + ".paragraph")}, r.Link
		return b
	}
	m.vals["title"] = r.Title
	what := ".taken"
	if r.Overturned {
		what = ".withdrawn"
	} else {
		var done []string
		for _, a := range r.Actions {
			if key := kind + ".action." + a; !strings.Contains(a, ".") && m.c.has(key) {
				done = append(done, m.t(key))
			}
		}
		category := r.Category
		if strings.Contains(category, ".") || !m.c.has(kind+".category."+category) {
			category = "other"
		}
		m.vals["actions"] = strings.Join(done, m.t(kind+".actionSeparator"))
		m.vals["category"] = m.t(kind + ".category." + category)
	}
	b := m.message(kind + what)
	if r.Note != "" {
		b.paras = append(b.paras, r.Note)
	}
	if r.Overturned {
		return b
	}
	if r.Username != "" {
		m.vals["username"] = r.Username
		b.paras = append(b.paras, m.t(kind+".newUsername"))
	}
	b.foot = m.t(kind + ".objectFeedback")
	if r.Contact != "" {
		m.vals["contact"] = r.Contact
		b.foot = m.t(kind + ".objectContact")
	}
	return b
}

// quotas are the limits a message can be about.
var quotas = []string{"bytes", "pages", "spaces"}

func (m *composer) quota(kind string) body {
	v := m.v
	quota := v.Quota
	if !slices.Contains(quotas, quota) {
		quota = "spaces"
	}
	amount := func(n int64) string {
		switch quota {
		case "bytes":
			return m.c.size(n)
		case "pages":
			m.vals["count"] = int(n)
			return m.t("common.pageCount")
		}
		m.vals["count"] = int(n)
		return m.t("common.spaceCount")
	}
	m.vals["used"], m.vals["limit"] = amount(v.Used), amount(v.Limit)
	who, paragraph := ".person", ".paragraphPerson"
	if v.Scope == "tenant" {
		who, paragraph = ".tenant", ".paragraphTenant"
	}
	next := kind + who + ".next"
	switch {
	case quota == "spaces":
		next = kind + ".spaces.next"
	case kind == KindQuotaOver:
		next = kind + ".next"
	}
	b := m.message(kind + "." + quota)
	b.paras = []string{m.t(kind + "." + quota + paragraph), m.t(next)}
	return b
}
