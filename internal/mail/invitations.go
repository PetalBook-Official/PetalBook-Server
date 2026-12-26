package mail

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// The mail of an invitation to a space or a page (Core's docs/api.md,
// "Invitations by mail") goes to an address that somebody typed. What they could
// write freely must not carry a message to a stranger: the subject has their
// username only, the text their name when it holds no link, and the name of the
// space or the title of the page is not a variable at all.

// linkForm is a scheme, a "www.", or a dot (the Chinese full stop too, which
// browsers take for one) with any sign before it and at least two letters or digits
// after it (vowel signs are marks, and count with them), or an address of numbers.
var linkForm = regexp.MustCompile(`(?i)://|www\.|[^\s.。][.。][\p{L}\p{M}\p{N}-]*[\p{L}\p{M}\p{N}]{2}|\d+([.。]\d+){3}`)

func holdsLink(name string) bool {
	seen := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) { // not seen by who reads it
			return -1
		}
		return r
	}, norm.NFKC.String(name))
	return linkForm.MatchString(seen)
}

// inviterEN and inviterZH are who invites: "Name (@username)", or the username
// (with the space that follows it in Chinese).
func inviterEN(v Vars) string {
	at := plainUsername(v.Username)
	if v.Name == "" || v.Name == v.Username || holdsLink(v.Name) {
		return at
	}
	return v.Name + " (" + at + ")"
}

func inviterZH(v Vars) string {
	at := plainUsername(v.Username)
	if v.Name == "" || v.Name == v.Username || holdsLink(v.Name) {
		return at + " "
	}
	return v.Name + "（" + at + "）"
}

// plainUsername keeps mail programs from making a link of a username with a dot
// in it: a word joiner, which is not seen, stands before the dot.
func plainUsername(u string) string { return "@" + strings.ReplaceAll(u, ".", "\u2060.") }

func invitationEN(kind string, v Vars) body {
	b := body{subject: "@" + v.Username + " invited you to a space", link: v.Link, linkLabel: "See the invitation",
		foot: "If you were not expecting this, you can ignore this message.", stop: v.Stop, stopLabel: "Stop invitations to this address"}
	what, find := "invited you to a space", "To see the invitation"
	if kind == KindPageInvite {
		b.subject, b.linkLabel = "@"+v.Username+" shared a page with you", "Open the page"
		what, find = "shared a page with you", "To open it"
	}
	or := ""
	if v.Register {
		or = ", or create one with this address"
	}
	b.paras = []string{fmt.Sprintf("%s %s on %s. %s, sign in with an account that has the address %s%s.", inviterEN(v), what, v.Site, find, v.Email, or)}
	return b
}

func invitationZH(kind string, v Vars) body {
	b := body{subject: "@" + v.Username + " 邀请你加入空间", link: v.Link, linkLabel: "查看邀请",
		foot: "如果你没有预期这封邮件，忽略即可。", stop: v.Stop, stopLabel: "不再接收发往此地址的邀请邮件"}
	what, find := fmt.Sprintf("邀请你加入 %s 上的一个空间", v.Site), "查看邀请"
	if kind == KindPageInvite {
		b.subject, b.linkLabel = "@"+v.Username+" 与你共享了一个页面", "打开页面"
		what, find = fmt.Sprintf("与你共享了 %s 上的一个页面", v.Site), "打开页面"
	}
	or := ""
	if v.Register {
		or = "；如果没有账号，请使用此地址注册"
	}
	b.paras = []string{fmt.Sprintf("%s%s。请使用邮箱地址为 %s 的账号登录%s%s。", inviterZH(v), what, v.Email, find, or)}
	return b
}
