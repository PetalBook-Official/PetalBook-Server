package mail

import (
	"fmt"
	"strings"
)

// Everything the messages say in Chinese.

var weekdaysZH = [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}

func zh(kind string, v Vars) body {
	switch {
	case isAccountDeletionKind(kind):
		return accountDeletionZH(kind, v)
	case kind == KindTodoReminder:
		return todoZH(v)
	case kind == KindReportReceived || kind == KindModerationNotice:
		return reportZH(kind, v)
	}
	const ignore = "如果不是你本人操作，请忽略这封邮件，不会有任何改动。"
	linked := func(subject, title, button, para string) body {
		return body{subject: subject, title: title, paras: []string{para}, link: v.Link, button: button, foot: ignore}
	}
	note := func(subject, title string, paras ...string) body {
		return body{subject: subject, title: title, paras: paras}
	}
	code := func(subject, title, para, foot string) body {
		b := body{subject: subject, title: title, preheader: fmt.Sprintf("验证码 %s，%d 分钟内有效", v.Code, v.Minutes),
			paras: []string{para}, code: v.Code, foot: foot}
		if v.From != "" {
			b.facts = []string{fmt.Sprintf("请求来自 %s，时间 %s。", v.From, v.At)}
		}
		return b
	}
	hours := func() string { return fmt.Sprintf("链接 %d 小时内有效，只能使用一次。", v.Hours) }
	switch kind {
	case KindVerify:
		para := fmt.Sprintf("请确认 %s 是你在 %s 上的邮箱。", v.Email, v.Site)
		if a := account(v); a != "" {
			para = fmt.Sprintf("请确认 %s 是你在 %s 上的邮箱，对应账号 %s。", v.Email, v.Site, a)
		}
		return linked("确认你的邮箱地址", "确认邮箱地址", "确认邮箱", para+hours())
	case KindEmailClaim:
		b := linked("确认把这个邮箱加到账号", "添加邮箱到账号", "确认邮箱",
			fmt.Sprintf("有人要把 %s 添加到 %s 上的账号 %s。仅当这是你的邮箱时确认。%s", v.Email, v.Site, account(v), hours()))
		b.paras = append(b.paras, "如果另一个账号持有此邮箱但未确认过，它会从那个账号移走。")
		return b
	case KindEmailClaimPrimary:
		what := "它会成为你登录用的主邮箱，通知也发到这里"
		if v.Replaces {
			what = "它会取代该账号现在的邮箱，成为登录用的主邮箱，通知也发到这里"
		}
		b := linked("确认这个邮箱作为账号的主邮箱", "确认主邮箱", "确认邮箱",
			fmt.Sprintf("有人要把 %s 设为 %s 上账号 %s 的主邮箱。确认后，%s。%s", v.Email, v.Site, account(v), what, hours()))
		b.paras = append(b.paras, "如果另一个账号持有此邮箱但未确认过，它会从那个账号移走。")
		return b
	case KindEmailHeld:
		b := note("这个邮箱已被使用", "这个邮箱已被使用",
			fmt.Sprintf("有人要把 %s 添加到 %s 上的一个账号。该邮箱已经属于那里的一个账号，因此没有任何改动，也没有生成链接。", v.Email, v.Site))
		b.foot = "如果是你本人操作，请登录持有该邮箱的账号，或先从该账号删除它。否则请忽略这封邮件。"
		return b
	case KindRegister:
		return linked("确认你的注册", "确认注册", "创建账号", fmt.Sprintf("请完成在 %s 上创建账号。%s", v.Site, hours()))
	case KindRegisterOrg:
		return linked("确认你的注册", "确认注册", "创建账号和组织",
			fmt.Sprintf("请完成在 %s 上创建账号和组织「%s」，你将是这个组织的管理员。%s", v.Site, v.Org, hours()))
	case KindRegisterOrgRefused:
		b := note("你的组织没有创建", "组织没有创建",
			fmt.Sprintf("有人要用此邮箱在 %s 上注册并创建组织「%s」。目前无法创建组织，因此什么都没有创建。请稍后再试。", v.Site, v.Org))
		b.foot = ignore
		return b
	case KindRegisterJoin:
		return linked("确认你的注册", "确认注册", "创建账号",
			fmt.Sprintf("请完成在 %s 上创建账号。你的邮箱属于组织「%s」的域名，账号会加入该组织。%s", v.Site, v.Org, hours()))
	case KindRegisterJoinRequest:
		if v.Org == "" {
			return linked("确认你的注册", "确认注册", "确认注册",
				fmt.Sprintf("请确认你的邮箱和在 %s 上的注册。站点管理员批准或拒绝后，会发邮件告诉你；批准前不会创建账号。%s", v.Site, hours()))
		}
		return linked("确认申请加入"+v.Org, "确认加入申请", "确认申请",
			fmt.Sprintf("请确认你的邮箱，并申请加入 %s 上的组织「%s」。组织管理员批准或拒绝后，会发邮件告诉你。%s", v.Site, v.Org, hours()))
	case KindJoinApproved:
		b := linked("你已加入"+v.Org, "你已加入"+v.Org, "登录",
			fmt.Sprintf("你加入 %s 上组织「%s」的申请已获批准。请用账号「%s」和注册时设置的密码登录。", v.Site, v.Org, v.Username))
		b.foot = ""
		return b
	case KindJoinDenied:
		b := note("你加入"+v.Org+"的申请没有通过", "申请没有通过",
			fmt.Sprintf("你加入 %s 上组织「%s」的申请没有获得批准，因此没有创建账号。", v.Site, v.Org))
		b.foot = "如果你认为有误，请联系该组织。"
		return b
	case KindRegisterDup:
		return linked("你已经有账号了", "你已经有账号了", "重设密码",
			fmt.Sprintf("有人要用此邮箱在 %s 上注册，但它已经有账号了。如果是你，可以重设密码。%s", v.Site, hours()))
	case KindReset:
		b := linked("重设你的密码", "重设密码", "重设密码",
			fmt.Sprintf("请在 %s 上设置新密码。%s再次申请后，之前的链接失效。", v.Site, hours()))
		b.foot = "如果不是你本人操作，请忽略这封邮件，密码不会改变。"
		if len(v.Links) > 0 {
			b.paras = []string{fmt.Sprintf("%s 上有多个账号使用此邮箱。每个链接 %d 小时内有效，只能使用一次；再次申请后，之前的链接失效。", v.Site, v.Hours)}
			b.link, b.button = "", ""
			for _, l := range v.Links {
				b.rows = append(b.rows, row{title: l.Username, link: l.URL, button: "重设密码"})
			}
		}
		return b
	case KindResetSSO:
		b := note("请用 "+v.Provider+" 登录", "请用 "+v.Provider+" 登录",
			fmt.Sprintf("有人要重设你在 %s 上的账号密码。你的账号通过 %s 登录，没有可重设的密码，请直接用 %s 登录。", v.Site, v.Provider, v.Provider))
		b.foot = ignore
		return b
	case KindInvite:
		b := linked("邀请你加入 "+v.Site, "邀请你加入 "+v.Site, "接受邀请",
			fmt.Sprintf("你被邀请加入 %s。已有账号请登录，没有账号可以创建。链接 %d 天内有效，只能使用一次。", v.Site, v.Hours/24))
		b.foot = "如果你没有预期这封邀请，请忽略；接受之前不会有任何改动。"
		return b
	case KindInviteCode:
		return code("你的邀请验证码："+v.Code, "邀请验证码",
			fmt.Sprintf("请输入此验证码，为 %s 上的一份邀请确认此邮箱。验证码 %d 分钟内有效，只能使用一次。", v.Site, v.Minutes),
			"如果不是你本人请求的，请忽略这封邮件：没有验证码的人不能以你的地址使用该邀请。请勿将验证码告诉任何人。")
	case KindWelcome:
		b := linked("管理员在 "+v.Site+" 上为你创建了账号", "你的账号已创建", "设置密码",
			fmt.Sprintf("管理员在 %s 上为你创建了账号 %s。请设置密码。链接 %d 天内有效，只能使用一次。", v.Site, account(v), v.Hours/24))
		b.foot = "如果你没有预期这封邮件，请忽略；设置密码之前账号无法登录。"
		return b
	case KindEmergencySignin:
		b := note("紧急账号进入了 "+v.Org, "紧急账号已使用",
			fmt.Sprintf("%s（%s）用紧急账号代替单点登录，进入了 %s（%s）。本次进入只能使用组织的管理功能，%d 小时后结束。", v.Name, v.Username, v.Org, v.Site, v.Hours))
		b.foot = "如果这未经同意，请通过单点登录进入，并检查组织的成员和设置。"
		return b
	case KindEmergencyUnready:
		b := note(v.Org+" 的紧急账号不能用了", "没有可用的紧急账号",
			fmt.Sprintf("%s（%s）原本是 %s（%s）唯一可用的紧急账号，现在不能用了：其最后一个通行密钥已删除，或账号已停用。", v.Name, v.Username, v.Org, v.Site))
		b.foot = "该组织要求单点登录，身份提供方出问题时，没有管理员能进入。请指定另一个紧急账号，或请对方重新添加通行密钥。"
		return b
	case KindEmergencyAction:
		what := map[string]string{"sso_only_off": "关闭了「只许单点登录」", "provider_disabled": "停用了一个登录方式", "provider_deleted": "删除了一个登录方式", "sign_in_off": "做了一项改动，使单点登录无法再登录任何人"}[v.What]
		b := note("紧急进入改变了 "+v.Org+" 的进入方式", "登录设置已改动",
			fmt.Sprintf("%s（%s）用紧急账号进入 %s（%s）后，%s。", v.Name, v.Username, v.Org, v.Site, what),
			"要求单点登录时，紧急进入只能使用管理功能且只有一小时；此改动使这一限制不再生效。")
		b.foot = "如果这未经同意，请检查组织的登录设置和成员。"
		return b
	case KindReverifyCode:
		return code("你的验证码："+v.Code, "身份验证码",
			fmt.Sprintf("请输入此验证码，在 %s 上再次验证身份。验证码 %d 分钟内有效。", v.Site, v.Minutes),
			"请勿将验证码告诉任何人：它只用于你自己发起操作的页面。如果不是你本人请求的，请忽略这封邮件，不会有任何改动。如果反复收到，请修改密码。")
	case KindSignInCode:
		return code("你的登录验证码："+v.Code, "登录验证码",
			fmt.Sprintf("请输入此验证码，登录 %s 上的账号 %s。验证码 %d 分钟内有效，只能使用一次。", v.Site, account(v), v.Minutes),
			"如果不是你本人请求的，请忽略这封邮件：无法访问此邮箱的人不能用它登录。请勿将验证码告诉任何人。")
	case KindSignUpCode:
		return code("你的注册验证码："+v.Code, "注册验证码",
			fmt.Sprintf("请输入此验证码，在 %s 上用此邮箱创建账号。验证码 %d 分钟内有效，只能使用一次。", v.Site, v.Minutes),
			"如果不是你本人请求的，请忽略这封邮件：没有验证码不会创建账号。请勿将验证码告诉任何人。")
	case KindAccountNotice:
		n := map[string]struct{ title, what string }{
			NoticePasswordChanged: {"密码已修改", "你账号的密码已修改，其他登录会话已结束。"},
			NoticePasskeyAdded:    {"已添加通行密钥", "你的账号添加了一个通行密钥。"},
			NoticePasskeyRemoved:  {"已删除通行密钥", "你的账号删除了一个通行密钥。"},
			NoticeSignInLinked:    {"已关联登录方式", "你的账号关联了一个登录方式。"},
			NoticeSignInUnlinked:  {"已解除登录方式", "你的账号解除了一个登录方式。"},
			NoticeTokenCreated:    {"已创建 API 令牌", "你的账号创建了一个 API 令牌。"},
			NoticeGrantApproved:   {"已授权应用", "一个应用获得了访问你账号的授权。"},
		}[v.What]
		if v.What == NoticeSignInLinked && v.Email != "" {
			n.what = fmt.Sprintf("你的账号关联了一个登录方式，它的邮箱 %s 已成为账号的已验证邮箱。解除关联后，该邮箱仍会保留，直到将其删除。", v.Email)
		}
		if n.title == "" {
			n.title = "账号安全改动"
		}
		b := note("你的账号有安全相关的改动", n.title, fmt.Sprintf("%s操作发生在 %s。", n.what, v.Site))
		b.foot = "如果不是你本人操作，请修改密码并告知管理员。"
		return b
	case KindStorageAlert:
		b := note(v.Site+" 的存储快满了", "存储快满了",
			fmt.Sprintf("%s 的存储已用 %d%%。降下来之前，新附件和新空间暂停；保存文字不受影响。", v.Site, v.Percent),
			"请调高站点的存储预算或增加磁盘。管理后台的「存储与同步」页列出占用最多的组织和空间。")
		b.foot = "这封邮件一天最多发送一次。"
		return b
	case KindStorageWaitsAlert:
		b := note(v.Site+" 上有人在等空间恢复", "有人在等空间恢复",
			fmt.Sprintf("在 %s 上，最近 30 天打开的空间里有 %d%% 需要先恢复，其中最慢的 5%% 等了 %d 秒或更久。", v.Site, v.Percent, v.Seconds),
			"服务器已放慢回收，等待时间降下来后恢复。请调高站点的存储预算或增加磁盘。管理后台的「存储与同步」页显示等待情况。")
		b.foot = "这封邮件一天最多发送一次。"
		return b
	case KindQuotaNear, KindQuotaOver:
		return quotaZH(kind, v)
	case KindTermsChanged:
		of := v.Site + " 的服务条款"
		if v.Org != "" {
			of = v.Site + " 上组织「" + v.Org + "」的服务条款"
		}
		return note(v.Site+" 的条款有变更", "条款有变更",
			fmt.Sprintf("%s有变更。下次打开 %s 时，需要先阅读并重新同意才能继续使用。现在无需其他操作。", of, v.Site))
	case KindSpaceInvite, KindPageInvite:
		return invitationZH(kind, v)
	case KindEmailChanged:
		b := note("你账号的邮箱地址被改了", "邮箱地址已更改", fmt.Sprintf("你在 %s 上的账号的邮箱地址已更改。", v.Site))
		b.foot = "如果不是你本人操作，请告知管理员。"
		return b
	case KindEmailAdded:
		b := note("有一个邮箱正在添加到你的账号", "正在添加邮箱",
			fmt.Sprintf("有请求要把 %s 添加到你在 %s 上的账号。打开发给该邮箱的链接后才会添加。", v.Email, v.Site))
		b.foot = "如果不是你本人操作，请在个人资料页撤销该请求并修改密码。"
		return b
	case KindEmailRemoved:
		b := note("你的账号删掉了一个邮箱", "邮箱已删除", fmt.Sprintf("%s 已从你在 %s 上的账号删除。", v.Email, v.Site))
		b.foot = "如果不是你本人操作，请告知管理员。"
		return b
	case KindEmailPrimary:
		b := note("你账号的主邮箱改了", "主邮箱已更改",
			fmt.Sprintf("%s 现在是你在 %s 上账号的主邮箱：用它登录，通知也发到这里。", v.Email, v.Site))
		b.foot = "如果不是你本人操作，请告知管理员。"
		return b
	case KindTest:
		return note("测试邮件", "发信正常", fmt.Sprintf("这是来自 %s 的测试邮件。", v.Site))
	}
	return body{} // a kind without words: the test of the templates fails
}

// inviterZH is who invites: "Name（@username）", or the username with the space that follows it.
func inviterZH(v Vars) string {
	at := plainUsername(v.Username)
	if v.Name == "" || v.Name == v.Username || holdsLink(v.Name) {
		return at + " "
	}
	return v.Name + "（" + at + "）"
}

func invitationZH(kind string, v Vars) body {
	b := body{subject: "@" + v.Username + " 邀请你加入空间", link: v.Link, button: "查看邀请", strong: v.Email,
		foot: "如果你没有预期这封邮件，请忽略。", stop: v.Stop, stopLabel: "不再接收邀请邮件"}
	// The title has the username only, like the subject: a free name is not the largest words a stranger reads.
	who := plainUsername(v.Username) + " "
	b.title = who + "邀请你加入空间"
	what, find := fmt.Sprintf("邀请你加入 %s 上的一个空间", v.Site), "查看邀请"
	if kind == KindPageInvite {
		b.subject, b.button = "@"+v.Username+" 与你共享了一个页面", "打开页面"
		b.title = who + "与你共享了一个页面"
		what, find = fmt.Sprintf("与你共享了 %s 上的一个页面", v.Site), "打开页面"
	}
	or := ""
	if v.Register {
		or = "；如果没有账号，请使用此地址注册"
	}
	b.paras = []string{fmt.Sprintf("%s%s。请使用邮箱地址为 %s 的账号登录%s%s。", inviterZH(v), what, v.Email, find, or)}
	return b
}

func todoZH(v Vars) body {
	t := v.Todo
	if t == nil {
		t = &TodoMail{}
	}
	b := body{subject: "提醒", title: "提醒", why: "你在 PetalBook 中设置了提醒，因此收到此邮件。"}
	if t.List != "" {
		b.stop, b.stopLabel = t.List, "管理提醒"
	}
	for _, it := range t.Items {
		when := fmt.Sprintf("%d年%d月%d日 %s %s", it.At.Year(), int(it.At.Month()), it.At.Day(), weekdaysZH[it.At.Weekday()], it.At.Format("15:04"))
		if it.Zone != "" {
			when += "（" + it.Zone + "）"
		}
		b.rows = append(b.rows, row{title: it.Title, detail: todoLine(it, when)})
	}
	if len(t.Items) == 1 && t.More == 0 {
		it := t.Items[0]
		b.subject, b.link, b.button = "提醒："+it.Title, it.Link, "打开页面"
		if it.PageGone {
			b.after, b.button = []string{"此页面已被删除。"}, "打开待办"
		} else if it.Link == t.List {
			b.button = "打开待办"
		}
	} else if len(t.Items) > 0 {
		b.subject = fmt.Sprintf("%d 条提醒", len(t.Items)+t.More)
		b.title, b.link, b.button = b.subject, t.List, "打开待办"
		if t.More > 0 {
			b.after = []string{fmt.Sprintf("另有 %d 条。", t.More)}
		}
	}
	return b
}

var (
	reportCategoriesZH = map[string]string{
		"spam": "垃圾信息、欺诈或恶意软件", "harassment": "骚扰、欺凌或威胁", "hate": "针对特定群体的仇恨内容", "sexual": "色情内容",
		"child_safety": "涉及未成年人的性内容", "violence": "暴力或自我伤害", "privacy": "泄露隐私或冒充他人", "copyright": "未经许可使用", "other": "其他问题或违法内容",
	}
	reportActionsZH = map[string]string{
		"warn": "警告", "unpublish_space": "已下线该空间的公开页面", "disable_space": "已停用该空间", "suspend_member": "已暂停你在该组织的成员身份",
		"clear_profile": "已清除你的头像、姓名和用户名", "disable_account": "已停用你的账号",
	}
)

func reportZH(kind string, v Vars) body {
	r := v.Report
	if r == nil {
		r = &ReportMail{}
	}
	if kind == KindReportReceived {
		to := "你所在组织"
		if r.Site {
			to = "站点管理员"
		}
		return body{subject: v.Site + " 上有新的举报", title: "新的举报", paras: []string{fmt.Sprintf("%s 上有一条发给%s的新举报。请在管理后台查看并处理。", v.Site, to)}, link: r.Link, button: "查看举报"}
	}
	var b body
	if r.Overturned {
		b = body{subject: "关于「" + r.Title + "」的处理决定已撤销", title: "处理决定已撤销", paras: []string{fmt.Sprintf("%s 的管理员已撤销关于「%s」的处理决定。", v.Site, r.Title)}}
	} else {
		done, category := reportDone(r, reportCategoriesZH, reportActionsZH)
		b = body{subject: "管理员对「" + r.Title + "」采取了措施", title: "管理员采取了措施", paras: []string{fmt.Sprintf("%s 的管理员对「%s」采取了措施：%s。原因：%s。", v.Site, r.Title, strings.Join(done, "；"), category)}}
	}
	if r.Note != "" {
		b.paras = append(b.paras, r.Note)
	}
	if r.Overturned {
		return b
	}
	if r.Username != "" {
		b.paras = append(b.paras, fmt.Sprintf("你的新用户名为 %s，请用它或你的邮箱登录。", r.Username))
	}
	b.foot = "如有异议，请通过「反馈」提出。"
	if r.Contact != "" {
		b.foot = fmt.Sprintf("如有异议，请联系 %s。", r.Contact)
	}
	return b
}

func quotaZH(kind string, v Vars) body {
	what := map[string]string{"bytes": "存储", "pages": "页数", "spaces": "空间数"}[v.Quota]
	used, limit := quotaAmount(v.Quota, v.Used, true), quotaAmount(v.Quota, v.Limit, true)
	who := "你"
	if v.Scope == "tenant" {
		who = "组织 " + v.Org
	}
	var next string
	switch {
	case v.Quota == "spaces":
		next = "删除一些空间或调高上限之前，不能再新建空间。"
	case kind == KindQuotaNear:
		next = "超过上限后，计入它的空间会变成只读：可以阅读，也可以删除页面和附件，但不能保存或添加。请腾出一些空间，或请管理员调高。"
	default:
		next = "回到上限以内之前，计入它的空间都是只读：可以阅读，也可以删除页面和附件，但不能保存或添加。请删除不需要的内容，把空间移到自己的存储，或请管理员增加额度。"
	}
	if kind == KindQuotaNear {
		title := what + "快到上限了"
		return body{subject: v.Site + " 上的" + title, title: title, paras: []string{fmt.Sprintf("在 %s 上，%s已用 %s，上限是 %s（已到 80%% 以上）。", v.Site, who, used, limit), next}}
	}
	title := what + "超过上限了"
	return body{subject: v.Site + " 上的" + title, title: title, paras: []string{fmt.Sprintf("在 %s 上，%s已用 %s，超过了上限 %s。", v.Site, who, used, limit), next}}
}

func accountDeletionZH(kind string, v Vars) body {
	acct := account(v)
	when := v.Due.UTC().Format("2006 年 1 月 2 日 15:04（UTC）")
	switch kind {
	case KindAccountDeletionScheduled:
		return body{subject: "你的账号已计划删除", title: "账号将被删除", paras: []string{
			fmt.Sprintf("你已申请删除在 %s 上的账号 %s。账号将于 %s 删除，即申请后 %d 天。", v.Site, acct, when, v.Days),
			fmt.Sprintf("如需取消，请在此之前登录 %s，无需其他操作。", v.Site),
			"你已在所有设备上退出登录，API 令牌和已连接应用的访问权限均已撤销。",
			"账号删除后，你的个人空间、草稿和账号相关数据无法恢复。你在共享空间中编写的页面保留在这些空间中。",
		}, foot: "如果这不是你本人的申请，请登录以取消删除，并修改密码。"}
	case KindAccountDeletionCanceled:
		return body{subject: "你的账号删除已取消", title: "删除已取消", paras: []string{
			fmt.Sprintf("由于你已登录，你在 %s 上账号 %s 的计划删除已取消，账号保持不变。", v.Site, acct),
			"申请删除时撤销的 API 令牌和应用访问权限仍处于撤销状态。如有需要，请重新创建。",
		}, foot: "如果登录的不是你本人，请修改密码。"}
	case KindAccountDeletionBlocked:
		why := map[string]string{
			"last_admin":     "你是最后一位站点管理员，站点必须至少保留一位",
			"last_org_admin": "你是某个组织唯一的组织管理员，而该组织还有其他成员",
			"needs_heir":     "你是某个共享空间唯一的所有者，且没有其他成员可以接管",
		}[v.What]
		return body{subject: "你的账号未能删除", title: "账号未能删除", paras: []string{
			fmt.Sprintf("你在 %s 上的账号 %s 原定于 %s 删除，但未能执行：%s。系统每天重试一次。", v.Site, acct, when, why),
			"如需解决，请登录（登录会取消计划删除），在账号设置中完成相应调整，然后重新申请删除。",
		}}
	default: // KindAccountDeleted
		return body{subject: "你的账号已删除", title: "账号已删除", paras: []string{
			fmt.Sprintf("你在 %s 上的账号 %s 已按你的申请删除。个人空间、草稿和账号相关数据已移除，此邮箱在 %s 上不再关联任何账号。", v.Site, acct, v.Site),
		}, foot: "这是关于此账号的最后一封邮件。"}
	}
}
