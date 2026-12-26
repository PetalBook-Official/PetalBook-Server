package api

import (
	"net/http"

	"petalbook.app/server/internal/auth"
)

// Sign-in by a mailed code (docs/api.md, "Signing in with a mailed code"):
// the address, then the code, then the account's name for an address no
// account has.
var emailCodeRoutes = []route{
	{"POST", "/api/auth/email/begin", public.always(), true, false, false, (*server).emailCodeBegin},
	{"POST", "/api/auth/email/finish", public.always(), true, false, false, (*server).emailCodeFinish},
	{"POST", "/api/auth/email/signup", public.always(), true, false, false, (*server).emailSignup},
}

func init() { routeTable = append(routeTable, emailCodeRoutes...) }

// emailCodeTenant is the tenant a code's form names (?tenant= of the sign-in
// page, or the organisation's own host), as POST /api/login takes it: "" for
// the site's page.
func (s *server) emailCodeTenant(c *call, slug string) (string, bool) {
	if slug == "" {
		slug = s.hostSlug(c.r.Context())
	}
	if slug == "" {
		return "", true
	}
	return s.scopedTenant(c, slug)
}

func (s *server) emailCodeBegin(c *call) {
	var req struct {
		Email   string              `json:"email"`
		Tenant  string              `json:"tenant"`
		Lang    string              `json:"lang"`
		Captcha *auth.CaptchaAnswer `json:"captcha"`
		Route   bool                `json:"route"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	tenant, ok := s.emailCodeTenant(c, req.Tenant)
	if !ok {
		return
	}
	expires, sso, err := s.auth.EmailCodeBegin(c.r.Context(), auth.EmailCodeParams{Email: req.Email, TenantID: tenant, Captcha: req.Captcha,
		Lang: langOf(c, req.Lang), IP: s.auth.ClientAddr(c.r), Route: req.Route})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if sso != nil {
		// The page's Continue, for a domain routed to a single sign-on: where, and no code.
		writeJSON(c.w, http.StatusOK, struct {
			SSO *auth.Discovered `json:"sso"`
		}{sso})
		return
	}
	writeJSON(c.w, http.StatusAccepted, codeSentResp{true, rfc3339(expires), 60})
}

// codeSentResp is the answer to a request for a code, whatever was sent for it.
type codeSentResp struct {
	Sent        bool   `json:"sent"`
	Expires     string `json:"expires"`
	ResendAfter int    `json:"resendAfter"`
}

func (s *server) emailCodeFinish(c *call) {
	var req struct {
		Email  string `json:"email"`
		Code   string `json:"code"`
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	tenant, ok := s.emailCodeTenant(c, req.Tenant)
	if !ok {
		return
	}
	res, err := s.auth.EmailCodeFinish(c.r.Context(), req.Email, req.Code, tenant, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if st := res.Signup; st != nil {
		// No account has the address: no session yet; the page asks for the account's name.
		writeJSON(c.w, http.StatusOK, struct {
			Signup signupStepResp `json:"signup"`
		}{signupStepResp{Ticket: st.Ticket, Email: st.Email, Expires: rfc3339(st.Expires), TermsURL: st.TermsURL, PrivacyURL: st.PrivacyURL, Org: st.Org}})
		return
	}
	s.startSession(c, res.Login.Token)
	user, hold, ok := s.signedIn(c, *res.Login.User, res.Login.Held, res.Login.HeldBy)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, signInAnswer{User: user, Hold: hold, Restricted: res.Login.Restricted})
}

// signupStepResp is the step that names a new account after a right code.
type signupStepResp struct {
	Ticket     string `json:"ticket"`
	Email      string `json:"email"`
	Expires    string `json:"expires"`
	TermsURL   string `json:"termsUrl"`
	PrivacyURL string `json:"privacyUrl"`
	// Org is the organisation the account joins by the domain of its address ("" for none).
	Org string `json:"org"`
}

func (s *server) emailSignup(c *call) {
	var req struct {
		Ticket      string `json:"ticket"`
		Name        string `json:"name"`
		AcceptTerms bool   `json:"acceptTerms"`
		Lang        string `json:"lang"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	res, err := s.auth.EmailSignup(c.r.Context(), auth.EmailSignupParams{Ticket: req.Ticket, Name: req.Name,
		AcceptTerms: req.AcceptTerms, Lang: langOf(c, req.Lang), IP: s.auth.ClientAddr(c.r)})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if res.Request != nil {
		// A request to join: no account yet, and nobody is signed in.
		writeJSON(c.w, http.StatusAccepted, struct {
			Request joinStatusResp `json:"request"`
		}{joinStatusOf(res.Request)})
		return
	}
	s.flagPersonNames(*res.User, "", res.User.Username)
	s.startSession(c, res.Token)
	user, hold, ok := s.signedIn(c, *res.User, res.Held, res.HeldBy)
	if !ok {
		return
	}
	out := struct {
		signInAnswer
		Joined *tenantNameResp `json:"joined,omitempty"`
	}{signInAnswer: signInAnswer{User: user, Hold: hold}}
	if res.Joined != nil {
		out.Joined = &tenantNameResp{res.Joined.Slug, res.Joined.Name}
	}
	writeJSON(c.w, http.StatusCreated, out)
}
