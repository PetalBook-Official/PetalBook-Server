package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	authsaml "github.com/KazuhaHub/authcore/saml"
	"github.com/beevik/etree"
	crewjamsaml "github.com/crewjam/saml"
	xrv "github.com/mattermost/xml-roundtrip-validator"
	dsig "github.com/russellhaering/goxmldsig"

	"petalbook.app/server/internal/store"
)

// SAML single logout (5.10). Signing out of PetalBook sends the identity
// provider a signed LogoutRequest (the redirect binding; the browser carries it).
// The identity provider's own LogoutRequest, at /api/auth/saml/{slug}/slo, ends
// the sessions that sign-in made, found by the NameID and SessionIndex recorded
// when they began. An unsigned or wrongly signed request ends nothing; a
// request is used once.

const (
	// sloWindow is how old a LogoutRequest may be (its IssueInstant); the
	// future is allowed sloSkew, for clocks that differ.
	sloWindow = 5 * time.Minute
	sloSkew   = time.Minute
	// sloMaxBytes bounds a LogoutRequest, as sent and as inflated.
	sloMaxBytes = 64 << 10
	// sloRequestLife is the validity of the LogoutRequest PetalBook sends.
	sloRequestLife = 5 * time.Minute
	// endIdP is the reason kept for a session the identity provider ended. The
	// sign-in page says the same as for being signed out elsewhere.
	endIdP = store.EndProvider
)

// samlSLOURL is the address of the provider's logout endpoint, on the host its
// ACS is on.
func (s *Service) samlSLOURL(row store.ProviderRow) string {
	return s.providerBase(row) + "/api/auth/saml/" + row.Slug + "/slo"
}

// samlSessionOf is what a SAML sign-in recorded of the assertion.
func samlSessionOf(a *authsaml.Assertion) *store.SAMLSession {
	return &store.SAMLSession{NameID: a.NameID, NameFormat: clip(a.NameIDFormat, 256), NameQualifier: clip(a.NameQualifier, 512),
		SPNameQualifier: clip(a.SPNameQualifier, 512), SessionIndex: clip(a.SessionIndex, 1024)}
}

// rsaKey is the provider's current signing key and certificate.
func (s *Service) samlSigner(rt *providerRT) (*rsaKeyPair, error) {
	k, c, err := parseSAMLKey(rt.secret, rt.cfg.Certificate)
	if err != nil {
		return nil, err
	}
	return &rsaKeyPair{k, c}, nil
}

type rsaKeyPair struct {
	key  *rsa.PrivateKey
	cert *x509.Certificate
}

func (s *Service) samlEntityID(rt *providerRT) string {
	if rt.cfg.EntityID != "" {
		return rt.cfg.EntityID
	}
	e, _, _ := s.samlURLs(rt.row)
	return e
}

func newMessageID() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return "id-" + hex.EncodeToString(b)
}

func etreeBytes(el *etree.Element) ([]byte, error) {
	d := etree.NewDocument()
	d.SetRoot(el)
	return d.WriteToBytes()
}

// signedRedirect is the address of a message by the redirect binding, signed
// with the key (SAML Bindings 3.4.4.1): the signature covers the parameters as
// they are written, in this order, and not the address's own query.
func signedRedirect(location, param string, doc []byte, relay string, key *rsa.PrivateKey) (string, error) {
	u, err := url.Parse(location)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("the address is not usable")
	}
	for k := range u.Query() {
		switch k {
		case "SAMLRequest", "SAMLResponse", "RelayState", "SigAlg", "Signature":
			return "", errors.New("the address has a reserved parameter")
		}
	}
	deflated, err := deflateBase64(doc)
	if err != nil {
		return "", err
	}
	q := param + "=" + url.QueryEscape(deflated)
	if relay != "" {
		q += "&RelayState=" + url.QueryEscape(relay)
	}
	q += "&SigAlg=" + url.QueryEscape(dsig.RSASHA256SignatureMethod)
	sum := sha256.Sum256([]byte(q))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	q += "&Signature=" + url.QueryEscape(base64.StdEncoding.EncodeToString(sig))
	if u.RawQuery != "" {
		q = u.RawQuery + "&" + q
	}
	u.RawQuery = q
	return u.String(), nil
}

// SAMLLogoutURL is where the browser of a session goes on to sign out at the
// identity provider: a signed LogoutRequest by the redirect binding. "" for a
// session that was not made through SAML, a provider with single logout off or
// with no logout service, or a record that cannot be used.
func (s *Service) SAMLLogoutURL(ctx context.Context, token string) string {
	if token == "" || len(token) > 256 {
		return ""
	}
	rec, err := store.SAMLSessionOf(ctx, s.st.Q(), hashToken(token))
	if err != nil {
		s.log.Warn("could not read a session's SAML record", "error", err)
		return ""
	}
	if rec == nil {
		return ""
	}
	rt := s.provs.getID(rec.ProviderID)
	if rt == nil || rt.row.Kind != KindSAML || rt.cfg.NoSLO {
		return ""
	}
	if _, err := s.samlFor(rt); err != nil {
		return ""
	}
	loc := idpSLOLocation(rt.samlMeta, crewjamsaml.HTTPRedirectBinding)
	if loc == "" {
		return ""
	}
	signer, err := s.samlSigner(rt)
	if err != nil {
		s.log.Warn("could not sign a logout request", "provider", rt.row.Slug, "reason", providerReason(err))
		return ""
	}
	now := s.now().UTC()
	until := now.Add(sloRequestLife)
	entity := s.samlEntityID(rt)
	req := crewjamsaml.LogoutRequest{ID: newMessageID(), Version: "2.0", IssueInstant: now, NotOnOrAfter: &until, Destination: loc,
		Issuer: &crewjamsaml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: entity},
		NameID: &crewjamsaml.NameID{Format: rec.NameFormat, Value: rec.NameID, NameQualifier: rec.NameQualifier, SPNameQualifier: rec.SPNameQualifier}}
	if rec.SessionIndex != "" {
		req.SessionIndex = &crewjamsaml.SessionIndex{Value: rec.SessionIndex}
	}
	doc, err := etreeBytes(req.Element())
	if err != nil {
		return ""
	}
	to, err := signedRedirect(loc, "SAMLRequest", doc, "", signer.key)
	if err != nil {
		s.log.Warn("could not make a logout request", "provider", rt.row.Slug, "reason", providerReason(err))
		return ""
	}
	return to
}

// --- the identity provider's request -------------------------------------------------

// SLOForm is a message to post back to the identity provider by the POST binding.
type SLOForm struct {
	Action, Field, Value, Relay string
}

// SLOAnswer is what the logout endpoint answers: a redirect, a form to post,
// or a refusal (Err).
type SLOAnswer struct {
	Redirect string
	Form     *SLOForm
	Err      error
}

func sloRefused(why string) SLOAnswer {
	return SLOAnswer{Err: coded(http.StatusBadRequest, "saml_logout_refused", "The logout request was refused: %s.", why)}
}

// SAMLSLO answers a request at a provider's logout endpoint. r has its body limited.
func (s *Service) SAMLSLO(ctx context.Context, slug string, r *http.Request, ip string) SLOAnswer {
	if err := s.allow(ctx, ip); err != nil {
		return SLOAnswer{Err: err}
	}
	rt := s.provs.get(slug)
	if rt == nil || rt.row.Kind != KindSAML {
		return SLOAnswer{Err: errf(NotFound, "No such provider.")}
	}
	var post bool
	var form url.Values
	switch r.Method {
	case http.MethodGet:
		var err error
		if form, err = url.ParseQuery(r.URL.RawQuery); err != nil {
			return sloRefused("the query is not readable")
		}
	case http.MethodPost:
		post = true
		if err := r.ParseForm(); err != nil {
			return sloRefused("the form is not readable")
		}
		form = r.PostForm
	default:
		return SLOAnswer{Err: errf(Invalid, "Not a method of this address.")}
	}
	one := func(k string) (string, bool) {
		v := form[k]
		return strings.TrimSpace(strings.Join(v, "")), len(v) <= 1
	}
	req, okReq := one("SAMLRequest")
	resp, okResp := one("SAMLResponse")
	relay, okRelay := one("RelayState")
	if !okReq || !okResp || !okRelay {
		return sloRefused("a parameter is repeated")
	}
	if resp != "" && req == "" {
		// The identity provider's answer to a logout PetalBook asked for. The
		// session ended before the request left, so there is nothing for it
		// to change: the browser goes to the sign-in page.
		return SLOAnswer{Redirect: "/login"}
	}
	if req == "" || resp != "" || len(req) > 4*sloMaxBytes || len(relay) > 512 {
		return sloRefused("there is no logout request")
	}
	prov, err := s.samlFor(rt)
	if err != nil {
		s.log.Error("SAML provider unavailable", "provider", slug, "reason", providerReason(err))
		return SLOAnswer{Err: errf(Unavailable, "The provider is not available.")}
	}
	_ = prov
	certs, err := idpSigningCerts(rt.samlMeta)
	if err != nil || len(certs) == 0 {
		return sloRefused("the provider has no signing certificate")
	}
	now := s.now()
	var doc []byte
	if post {
		raw, err := base64.StdEncoding.DecodeString(req)
		if err != nil || len(raw) > sloMaxBytes {
			return sloRefused("the request is not readable")
		}
		if xrv.Validate(strings.NewReader(string(raw))) != nil {
			return sloRefused("the request is not well-formed XML")
		}
		if doc, err = verifyEnveloped(raw, certs, now); err != nil {
			s.log.Warn("logout request refused", "provider", slug, "reason", sanitizeLog(err.Error()))
			return sloRefused("its signature does not verify")
		}
	} else {
		if len(r.URL.RawQuery) > 4*sloMaxBytes {
			return sloRefused("the request is too large")
		}
		if err := verifyQuery(r.URL.RawQuery, "SAMLRequest", certs); err != nil {
			s.log.Warn("logout request refused", "provider", slug, "reason", sanitizeLog(err.Error()))
			return sloRefused("its signature does not verify")
		}
		raw, err := authsaml.DecodeRedirectMessage(req, sloMaxBytes)
		if err != nil {
			return sloRefused("the request is not readable")
		}
		if xrv.Validate(strings.NewReader(string(raw))) != nil {
			return sloRefused("the request is not well-formed XML")
		}
		doc = raw
	}
	lr, err := parseLogoutRequest(doc)
	if err != nil {
		return sloRefused(err.Error())
	}
	if lr.Destination != s.samlSLOURL(rt.row) {
		return sloRefused("it is not addressed to this endpoint")
	}
	if lr.Issuer == "" || lr.Issuer != rt.cfg.IDPEntityID {
		return sloRefused("it is not from the provider's identity provider")
	}
	if lr.Issued.Before(now.Add(-sloWindow)) || lr.Issued.After(now.Add(sloSkew)) {
		return sloRefused("it is too old, or from the future")
	}
	if lr.NotOnOrAfter != nil && !now.Before(*lr.NotOnOrAfter) {
		return sloRefused("it has run out")
	}
	// Used once: a replay is refused, whatever it asks.
	seen, err := s.replay.SeenOrAdd(ctx, "slo:"+rt.row.ID+":"+lr.ID, lr.Issued.Add(sloWindow+time.Minute), now)
	if err != nil {
		return SLOAnswer{Err: errf(Unavailable, "Try again in a moment.")}
	}
	if seen {
		return sloRefused("it was used before")
	}
	var users []string
	var n int
	var apps []store.AppDevice
	var changed []string
	err = s.st.Tx(ctx, func(q store.Q) error {
		var e error
		if apps, changed, e = store.EndSAMLDevices(ctx, q, rt.row.ID, lr.NameID, lr.SessionIndexes, now); e != nil {
			return e
		}
		users, n, e = store.EndSAMLSessions(ctx, q, rt.row.ID, lr.NameID, lr.SessionIndexes, endIdP, now)
		return e
	})
	if err != nil {
		s.log.Error("could not end the sessions of a logout request", "provider", slug, "error", err)
		return SLOAnswer{Err: errf(Unavailable, "Try again in a moment.")}
	}
	s.devicesEnded(apps)
	for _, id := range changed {
		s.appChanged("", id)
	}
	// An organisation's provider is audited in that organisation's log.
	tenant := store.DefaultTenantID
	if rt.row.Owner != store.ProviderSite {
		tenant = rt.row.Owner
	}
	for _, u := range users {
		s.evictUser(u, "")
		s.Audit(AuditEvent{Kind: "saml_logout", Tenant: tenant, User: u, IP: ip, Detail: map[string]any{"provider": rt.row.Slug, "sessions": n, "by": "identity_provider"}})
	}
	if len(users) == 0 {
		s.Audit(AuditEvent{Kind: "saml_logout", Tenant: tenant, IP: ip, Detail: map[string]any{"provider": rt.row.Slug, "sessions": 0, "by": "identity_provider"}})
	}
	return s.sloResponse(rt, lr.ID, relay, post)
}

// sloResponse is the signed LogoutResponse (success: the sessions it named are
// gone, or there were none) by the binding the request came by when the
// identity provider has a service for it, else the other.
func (s *Service) sloResponse(rt *providerRT, requestID, relay string, post bool) SLOAnswer {
	redirectTo := idpSLOResponseLocation(rt.samlMeta, crewjamsaml.HTTPRedirectBinding)
	postTo := idpSLOResponseLocation(rt.samlMeta, crewjamsaml.HTTPPostBinding)
	usePost := post && postTo != "" || redirectTo == "" && postTo != ""
	loc := redirectTo
	if usePost {
		loc = postTo
	}
	if loc == "" {
		return SLOAnswer{Redirect: "/login"}
	}
	signer, err := s.samlSigner(rt)
	if err != nil {
		s.log.Error("could not sign a logout response", "provider", rt.row.Slug, "reason", providerReason(err))
		return SLOAnswer{Err: errf(Unavailable, "The provider is not available.")}
	}
	if len(relay) > 80 {
		relay = "" // the binding allows 80 bytes
	}
	resp := crewjamsaml.LogoutResponse{ID: newMessageID(), InResponseTo: requestID, Version: "2.0", IssueInstant: s.now().UTC(), Destination: loc,
		Issuer: &crewjamsaml.Issuer{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:entity", Value: s.samlEntityID(rt)},
		Status: crewjamsaml.Status{StatusCode: crewjamsaml.StatusCode{Value: crewjamsaml.StatusSuccess}}}
	el := resp.Element()
	if usePost {
		ctx := dsig.NewDefaultSigningContext(dsig.TLSCertKeyStore(tls.Certificate{Certificate: [][]byte{signer.cert.Raw}, PrivateKey: signer.key, Leaf: signer.cert}))
		ctx.SetSignatureMethod(dsig.RSASHA256SignatureMethod)
		signed, err := ctx.SignEnveloped(el)
		if err != nil {
			return SLOAnswer{Err: errf(Unavailable, "The provider is not available.")}
		}
		doc, err := etreeBytes(signed)
		if err != nil {
			return SLOAnswer{Err: errf(Unavailable, "The provider is not available.")}
		}
		return SLOAnswer{Form: &SLOForm{Action: loc, Field: "SAMLResponse", Value: base64.StdEncoding.EncodeToString(doc), Relay: relay}}
	}
	doc, err := etreeBytes(el)
	if err != nil {
		return SLOAnswer{Err: errf(Unavailable, "The provider is not available.")}
	}
	to, err := signedRedirect(loc, "SAMLResponse", doc, relay, signer.key)
	if err != nil {
		return SLOAnswer{Err: errf(Unavailable, "The provider is not available.")}
	}
	return SLOAnswer{Redirect: to}
}

// logoutRequest is what a verified LogoutRequest says.
type logoutRequest struct {
	ID, Destination, Issuer, NameID string
	Issued                          time.Time
	NotOnOrAfter                    *time.Time
	SessionIndexes                  []string
}

type xmlLogoutRequest struct {
	XMLName      xml.Name
	ID           string   `xml:"ID,attr"`
	Version      string   `xml:"Version,attr"`
	IssueInstant string   `xml:"IssueInstant,attr"`
	NotOnOrAfter string   `xml:"NotOnOrAfter,attr"`
	Destination  string   `xml:"Destination,attr"`
	Issuer       []string `xml:"urn:oasis:names:tc:SAML:2.0:assertion Issuer"`
	NameID       []struct {
		Value string `xml:",chardata"`
	} `xml:"urn:oasis:names:tc:SAML:2.0:assertion NameID"`
	Other        []struct{} `xml:"urn:oasis:names:tc:SAML:2.0:assertion EncryptedID"`
	SessionIndex []string   `xml:"urn:oasis:names:tc:SAML:2.0:protocol SessionIndex"`
}

func parseLogoutRequest(doc []byte) (*logoutRequest, error) {
	var x xmlLogoutRequest
	if err := xml.Unmarshal(doc, &x); err != nil {
		return nil, errors.New("it is not readable")
	}
	if x.XMLName.Space != "urn:oasis:names:tc:SAML:2.0:protocol" || x.XMLName.Local != "LogoutRequest" || x.Version != "2.0" {
		return nil, errors.New("it is not a SAML 2.0 logout request")
	}
	if x.ID == "" || len(x.ID) > 256 || len(x.Issuer) != 1 || len(x.NameID) != 1 || len(x.Other) != 0 || len(x.SessionIndex) > 100 {
		return nil, errors.New("it is not shaped as a logout request is")
	}
	nameID := strings.TrimSpace(x.NameID[0].Value)
	if nameID == "" || len(nameID) > 255 || !utf8.ValidString(nameID) || strings.ContainsFunc(nameID, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, errors.New("its NameID is not usable")
	}
	issued, err := time.Parse(time.RFC3339Nano, x.IssueInstant)
	if err != nil {
		return nil, errors.New("its IssueInstant is not usable")
	}
	lr := &logoutRequest{ID: x.ID, Destination: x.Destination, Issuer: strings.TrimSpace(x.Issuer[0]), NameID: nameID, Issued: issued}
	if x.NotOnOrAfter != "" {
		t, err := time.Parse(time.RFC3339Nano, x.NotOnOrAfter)
		if err != nil {
			return nil, errors.New("its NotOnOrAfter is not usable")
		}
		lr.NotOnOrAfter = &t
	}
	for _, i := range x.SessionIndex {
		if i = strings.TrimSpace(i); i != "" && len(i) <= 1024 {
			lr.SessionIndexes = append(lr.SessionIndexes, i)
		}
	}
	if len(x.SessionIndex) > 0 && len(lr.SessionIndexes) == 0 {
		return nil, errors.New("its SessionIndex is not usable")
	}
	return lr, nil
}

// --- signatures ---------------------------------------------------------------------

var sloSigAlgs = map[string]crypto.Hash{
	dsig.RSASHA256SignatureMethod:   crypto.SHA256,
	dsig.RSASHA384SignatureMethod:   crypto.SHA384,
	dsig.RSASHA512SignatureMethod:   crypto.SHA512,
	dsig.ECDSASHA256SignatureMethod: crypto.SHA256,
	dsig.ECDSASHA384SignatureMethod: crypto.SHA384,
	dsig.ECDSASHA512SignatureMethod: crypto.SHA512,
}

// verifyQuery checks the signature of a message by the redirect binding against
// each certificate: over the parameters as they were written (the raw query),
// SHA-256 or stronger, never SHA-1.
func verifyQuery(rawQuery, param string, certs []*x509.Certificate) error {
	segs := map[string]string{}
	for _, part := range strings.Split(rawQuery, "&") {
		k, v, _ := strings.Cut(part, "=")
		if _, dup := segs[k]; dup {
			return errors.New("a parameter is repeated")
		}
		segs[k] = v
	}
	alg, err := url.QueryUnescape(segs["SigAlg"])
	hash, known := sloSigAlgs[alg]
	if err != nil || !known || segs["SigAlg"] == "" {
		return errors.New("the signature algorithm is missing or not accepted")
	}
	sigText, err := url.QueryUnescape(segs["Signature"])
	if err != nil || segs["Signature"] == "" {
		return errors.New("the message is not signed")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(sigText), ""))
	if err != nil {
		return errors.New("the signature is not readable")
	}
	signed := param + "=" + segs[param]
	if v, ok := segs["RelayState"]; ok {
		signed += "&RelayState=" + v
	}
	signed += "&SigAlg=" + segs["SigAlg"]
	h := hash.New()
	h.Write([]byte(signed))
	sum := h.Sum(nil)
	for _, c := range certs {
		switch pub := c.PublicKey.(type) {
		case *rsa.PublicKey:
			if strings.Contains(alg, "rsa-") && rsa.VerifyPKCS1v15(pub, hash, sum, sig) == nil {
				return nil
			}
		case *ecdsa.PublicKey:
			if !strings.Contains(alg, "ecdsa-") {
				continue
			}
			n := (pub.Curve.Params().N.BitLen() + 7) / 8
			if len(sig) == 2*n {
				r, s := new(big.Int).SetBytes(sig[:n]), new(big.Int).SetBytes(sig[n:])
				if ecdsa.Verify(pub, sum, r, s) {
					return nil
				}
			}
		}
	}
	return errors.New("no certificate of the identity provider verifies the signature")
}

// verifyEnveloped checks the XML signature of a message by the POST binding
// against each certificate and returns the signed element as the library
// verified it: nothing outside what the signature covers is read.
func verifyEnveloped(raw []byte, certs []*x509.Certificate, now time.Time) ([]byte, error) {
	d := etree.NewDocument()
	if err := d.ReadFromBytes(raw); err != nil || d.Root() == nil {
		return nil, errors.New("the XML is not readable")
	}
	for _, el := range d.Root().FindElements("//*") {
		if el.Tag == "SignatureMethod" || el.Tag == "DigestMethod" {
			a := strings.ToLower(el.SelectAttrValue("Algorithm", ""))
			if strings.Contains(a, "sha1") || strings.Contains(a, "md5") || strings.Contains(a, "ripemd") {
				return nil, errors.New("a signature or digest algorithm is too weak")
			}
		}
	}
	var last error = errors.New("no certificate")
	for _, c := range certs {
		vc := dsig.NewDefaultValidationContext(&dsig.MemoryX509CertificateStore{Roots: []*x509.Certificate{c}})
		vc.IdAttribute = "ID"
		vc.Clock = dsig.NewFakeClockAt(now)
		signed, err := vc.Validate(d.Root())
		if err != nil {
			last = err
			continue
		}
		if signed.Tag != "LogoutRequest" {
			return nil, errors.New("the signed element is not the request")
		}
		return etreeBytes(signed)
	}
	return nil, last
}
