package mail

import (
	"fmt"
	"strings"

	"petalbook.app/core/engine/locale"
)

// The mail of reports (Core's docs/api.md, "Reports and content rules"): a new report to who handles it, and what
// an administrator decided to whom it concerns. Neither carries a token, so both are kept across a restart.
const (
	KindReportReceived   = "report_received"
	KindModerationNotice = "moderation_notice"
)

func init() { Kinds = append(Kinds, KindReportReceived, KindModerationNotice) }

// ReportMail is what the two kinds say.
type ReportMail struct {
	// Site: the report is for the site's administrators (report_received).
	Site bool
	// Link is where the reports are read (report_received).
	Link string
	// The notice: what was reported and why, what was done, the handler's note, the new username after the profile
	// was cleared, and where to object ("" for Feedback). Overturned: the decision was withdrawn.
	Title, Category         string
	Actions                 []string
	Note, Username, Contact string
	Overturned              bool
}

var reportWords = map[string]struct {
	categories, actions map[string]string
}{
	locale.EnUS: {
		categories: map[string]string{
			"spam": "Spam, fraud, or malware", "harassment": "Harassment, bullying, or threats", "hate": "Hatred against a group of people",
			"sexual": "Sexual content", "child_safety": "Sexual content involving minors", "violence": "Violence or self-harm",
			"privacy": "Private information or impersonation", "copyright": "Used without permission", "other": "Something else, or against the law",
		},
		actions: map[string]string{
			"warn": "Warning", "unpublish_space": "The public pages of the space were taken down", "disable_space": "The space was disabled",
			"suspend_member":  "Your membership of the organization was suspended",
			"clear_profile":   "Your picture, name, and username were removed",
			"disable_account": "Your account was disabled",
		},
	},
	locale.ZhCN: {
		categories: map[string]string{
			"spam": "垃圾信息、欺诈或恶意软件", "harassment": "骚扰、欺凌或威胁", "hate": "针对特定群体的仇恨内容", "sexual": "色情内容",
			"child_safety": "涉及未成年人的性内容", "violence": "暴力或自我伤害", "privacy": "泄露隐私或冒充他人", "copyright": "未经许可使用", "other": "其他问题或违法内容",
		},
		actions: map[string]string{
			"warn": "警告", "unpublish_space": "已下线该空间的公开页面", "disable_space": "已停用该空间", "suspend_member": "已暂停你在该组织的成员身份",
			"clear_profile": "已清除你的头像、姓名和用户名", "disable_account": "已停用你的账号",
		},
	},
}

func reportBody(kind, lang string, v Vars) body {
	tag := locale.EnUS
	for _, t := range locale.Fallback(lang, "") {
		if t == locale.ZhCN || t == locale.EnUS {
			tag = t
			break
		}
	}
	zh := tag == locale.ZhCN
	r := v.Report
	if r == nil {
		r = &ReportMail{}
	}
	if kind == KindReportReceived {
		if zh {
			to := "你所在组织"
			if r.Site {
				to = "站点管理员"
			}
			return body{subject: v.Site + " 上有新的举报", paras: []string{fmt.Sprintf("%s 上有一条发给%s的新举报。请在管理后台查看并处理。", v.Site, to)}, link: r.Link, linkLabel: "查看举报"}
		}
		to := "your organization"
		if r.Site {
			to = "the site administrators"
		}
		return body{subject: "New report on " + v.Site, paras: []string{fmt.Sprintf("There is a new report for %s on %s. Review it in the administration.", to, v.Site)}, link: r.Link, linkLabel: "View reports"}
	}
	words := reportWords[tag]
	category := words.categories[r.Category]
	if category == "" {
		category = words.categories["other"]
	}
	var done []string
	for _, a := range r.Actions {
		if w := words.actions[a]; w != "" {
			done = append(done, w)
		}
	}
	var b body
	switch {
	case zh && r.Overturned:
		b = body{subject: "关于「" + r.Title + "」的处理决定已撤销", paras: []string{fmt.Sprintf("%s 的管理员已撤销关于「%s」的处理决定。", v.Site, r.Title)}}
	case zh:
		b = body{subject: "管理员对「" + r.Title + "」采取了措施", paras: []string{fmt.Sprintf("%s 的管理员对「%s」采取了措施：%s。原因：%s。", v.Site, r.Title, strings.Join(done, "；"), category)}}
	case r.Overturned:
		b = body{subject: "The decision on “" + r.Title + "” was withdrawn", paras: []string{fmt.Sprintf("An administrator of %s withdrew the decision on “%s”.", v.Site, r.Title)}}
	default:
		b = body{subject: "An administrator took action on “" + r.Title + "”", paras: []string{fmt.Sprintf("An administrator of %s took action on “%s”: %s. Reason: %s.", v.Site, r.Title, strings.Join(done, "; "), category)}}
	}
	if r.Note != "" {
		b.paras = append(b.paras, r.Note)
	}
	if r.Overturned {
		return b
	}
	if r.Username != "" {
		if zh {
			b.paras = append(b.paras, fmt.Sprintf("你的新用户名为 %s，请使用它或你的邮箱登录。", r.Username))
		} else {
			b.paras = append(b.paras, fmt.Sprintf("Your new username is %s. Sign in with it or with your email address.", r.Username))
		}
	}
	switch {
	case zh && r.Contact != "":
		b.paras = append(b.paras, fmt.Sprintf("如有异议，请联系 %s。", r.Contact))
	case zh:
		b.paras = append(b.paras, "如有异议，请通过「反馈」提出。")
	case r.Contact != "":
		b.paras = append(b.paras, fmt.Sprintf("To object, write to %s.", r.Contact))
	default:
		b.paras = append(b.paras, "To object, use Feedback.")
	}
	return b
}
