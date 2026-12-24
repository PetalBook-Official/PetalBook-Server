package auth

import (
	"context"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// Address is an e-mail address as it is stored, and its key; ok is false for
// what is none, or none this site takes.
func (s *Service) Address(ctx context.Context, in string) (email, key string, ok bool) {
	email, err := cleanEmail(in)
	if err != nil || !s.mailable(ctx, email) {
		return "", "", false
	}
	key, ok = store.EmailKey(email)
	return email, key, ok
}

// PageInvite mails an address that a page was shared with it, by the tenant's
// sender: in the language of the one who shares, the same whether an account
// holds the address or not. path is the page's. A caller that needs to know asks
// MailReadyFor first.
func (s *Service) PageInvite(ctx context.Context, tenant string, by store.User, to, path, title string, edit bool, lang string) error {
	if !s.mailable(ctx, to) {
		return errf(Invalid, "Mail cannot be sent to that address.")
	}
	if wait, ok := s.mailSlot(to, ""); !ok {
		return &Error{Kind: RateLimited, Msg: "This address was sent many messages; try again later.", RetryAfter: wait}
	}
	return s.sendMail(tenant, mail.KindPageInvite, s.mailLang(ctx, tenant, &by, lang), to,
		mail.Vars{Name: by.Name, Username: by.Username, Email: to, Title: title, Edit: edit, Link: s.cfg.PublicURL + path})
}
