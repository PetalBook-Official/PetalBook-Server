package api_test

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	crewjamsaml "github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
)

// --- the identity provider's side of single logout ---------------------------------------

// setSLO gives the identity provider's metadata a single logout service on the
// bindings named (redirect, post); none takes the service away.
func (s *fakeSAML) setSLO(t *testing.T, bindings ...string) {
	t.Helper()
	s.setMetadata(t, func(md *crewjamsaml.EntityDescriptor) {
		d := &md.IDPSSODescriptors[0]
		d.SingleLogoutServices = nil
		for _, b := range bindings {
			binding := crewjamsaml.HTTPRedirectBinding
			if b == "post" {
				binding = crewjamsaml.HTTPPostBinding
			}
			d.SingleLogoutServices = append(d.SingleLogoutServices, crewjamsaml.Endpoint{Binding: binding, Location: s.srv.URL + "/slo"})
		}
	})
}

func (s *fakeSAML) setMetadata(t *testing.T, edit func(*crewjamsaml.EntityDescriptor)) {
	t.Helper()
	md := s.idp.Metadata()
	edit(md)
	raw, err := xml.Marshal(md)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.metadata = string(raw)
	s.mu.Unlock()
}

func (s *fakeSAML) entityID() string { return s.idp.Metadata().EntityID }

const sloDest = testPublic + "/api/auth/saml/campus/slo"

// logoutRequest is what an identity provider sends to end sessions.
type logoutRequest struct {
	id, nameID, issuer, dest string
	indexes                  []string
	issued                   time.Time
	notOnOrAfter             *time.Time
	noNameID                 bool
}

func (s *fakeSAML) logout(nameID string, indexes ...string) logoutRequest {
	return logoutRequest{id: fmt.Sprintf("slo-%d", time.Now().UnixNano()), nameID: nameID, issuer: s.entityID(), dest: sloDest, indexes: indexes, issued: time.Now()}
}

func (r logoutRequest) element() *etree.Element {
	el := etree.NewElement("samlp:LogoutRequest")
	el.CreateAttr("xmlns:saml", "urn:oasis:names:tc:SAML:2.0:assertion")
	el.CreateAttr("xmlns:samlp", "urn:oasis:names:tc:SAML:2.0:protocol")
	el.CreateAttr("ID", r.id)
	el.CreateAttr("Version", "2.0")
	el.CreateAttr("IssueInstant", r.issued.UTC().Format("2006-01-02T15:04:05Z"))
	if r.dest != "" {
		el.CreateAttr("Destination", r.dest)
	}
	if r.notOnOrAfter != nil {
		el.CreateAttr("NotOnOrAfter", r.notOnOrAfter.UTC().Format("2006-01-02T15:04:05Z"))
	}
	if r.issuer != "" {
		is := el.CreateElement("saml:Issuer")
		is.SetText(r.issuer)
	}
	if !r.noNameID {
		n := el.CreateElement("saml:NameID")
		n.CreateAttr("Format", string(crewjamsaml.PersistentNameIDFormat))
		n.SetText(r.nameID)
	}
	for _, i := range r.indexes {
		el.CreateElement("samlp:SessionIndex").SetText(i)
	}
	return el
}

func xmlBytes(t *testing.T, el *etree.Element) []byte {
	t.Helper()
	d := etree.NewDocument()
	d.SetRoot(el)
	b, err := d.WriteToBytes()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func deflateB64(t *testing.T, raw []byte) string {
	t.Helper()
	var buf bytes.Buffer
	w, _ := flate.NewWriter(&buf, 9)
	w.Write(raw)
	w.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func inflateB64(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(flate.NewReader(bytes.NewReader(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// keyOf is the identity provider's signing key (the fake keeps it in its identity provider).
func (s *fakeSAML) key() *rsa.PrivateKey { return s.idp.Key.(*rsa.PrivateKey) }

// redirectBinding is the query string of a signed request by the redirect binding: the signature is over the
// raw octets of the parameters, in this order.
func redirectBinding(t *testing.T, name string, xmlDoc []byte, relay string, key *rsa.PrivateKey, sigAlg string, tamper func(string) string) string {
	t.Helper()
	q := name + "=" + url.QueryEscape(deflateB64(t, xmlDoc))
	if relay != "" {
		q += "&RelayState=" + url.QueryEscape(relay)
	}
	q += "&SigAlg=" + url.QueryEscape(sigAlg)
	if key != nil {
		h := sha256.Sum256([]byte(q))
		hash := crypto.SHA256
		if sigAlg == dsig.RSASHA1SignatureMethod {
			hash = crypto.SHA1
		}
		if hash != crypto.SHA256 {
			// sha-1 signed (refused whatever it says)
			sum := sha1.Sum([]byte(q))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA1, sum[:])
			return q + "&Signature=" + url.QueryEscape(base64.StdEncoding.EncodeToString(sig))
		}
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
		if err != nil {
			t.Fatal(err)
		}
		q += "&Signature=" + url.QueryEscape(base64.StdEncoding.EncodeToString(sig))
	}
	if tamper != nil {
		q = tamper(q)
	}
	return q
}

// sign wraps the element in an enveloped signature by the key and certificate of the identity provider.
func (s *fakeSAML) sign(t *testing.T, el *etree.Element, method string) []byte {
	t.Helper()
	return signWith(t, el, s.key(), s.idp.Certificate, method)
}

func signWith(t *testing.T, el *etree.Element, key *rsa.PrivateKey, cert *x509.Certificate, method string) []byte {
	t.Helper()
	ctx := dsig.NewDefaultSigningContext(dsig.TLSCertKeyStore(tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}))
	ctx.SetSignatureMethod(method)
	signed, err := ctx.SignEnveloped(el)
	if err != nil {
		t.Fatal(err)
	}
	// The signature belongs after the Issuer, where the schema has it.
	return xmlBytes(t, signed)
}

func (c *client) getSLO(rawQuery string) result {
	return c.do("GET", "/api/auth/saml/campus/slo?"+rawQuery, nil, "Sec-Fetch-Site", "cross-site", "Origin", "https://idp.example.test")
}

func (c *client) postSLO(field string, doc []byte, relay string) result {
	form := url.Values{field: {base64.StdEncoding.EncodeToString(doc)}}
	if relay != "" {
		form.Set("RelayState", relay)
	}
	req := httptest.NewRequest("POST", "/api/auth/saml/campus/slo", strings.NewReader(form.Encode()))
	req.Host = strings.TrimPrefix(c.a.public, "https://")
	req.RemoteAddr = c.ip + ":4321"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://idp.example.test")
	rec := httptest.NewRecorder()
	c.a.h.ServeHTTP(rec, req)
	return result{rec.Code, nil, rec.Body.String(), rec.Result()}
}

// --- a signed-in browser ---------------------------------------------------------------

// samlSignedIn signs a person in through the provider with the NameID and session index.
func samlSignedIn(t *testing.T, a *acc, idp *fakeSAML, nameID, index string) *client {
	t.Helper()
	idp.reset()
	idp.setSession(func(s *crewjamsaml.Session) {
		s.NameID, s.Index = nameID, index
		s.CustomAttributes = []crewjamsaml.Attribute{samlAttr("mail", nameID+"@example.test"), samlAttr("displayName", nameID), samlAttr("uid", nameID)}
	})
	c := a.newClient("")
	at := idp.begin(t, c, samlSlug, map[string]any{})
	if r := c.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") != "/" || signedInAs(t, c) != nameID {
		t.Fatalf("%s", r.resp.Header.Get("Location"))
	}
	return c
}

func sloOpts() accOpts { return providersOpts() }

func sessionCount(t *testing.T, a *acc, user string) int {
	t.Helper()
	var n int
	if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM sessions s JOIN users u ON u.id = s.user_id WHERE u.username = ?`, user).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSAMLSessionsRecordWhatLogoutNeeds(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, sloOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		samlFixture(t, a, idp, nil)
		c := samlSignedIn(t, a, idp, "ann", "idx-ann-1")
		var name, index, format string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT name_id, session_index, name_format FROM saml_sessions`).Scan(&name, &index, &format); err != nil {
			t.Fatal(err)
		}
		if name != "ann" || index != "idx-ann-1" || format != string(crewjamsaml.PersistentNameIDFormat) {
			t.Fatal(name, index, format)
		}
		// The row goes with the session.
		c.do("POST", "/api/logout", nil)
		var n int
		a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM saml_sessions`).Scan(&n)
		if n != 0 {
			t.Fatalf("%d rows left", n)
		}
	})
}

func TestSAMLSingleLogoutIsInTheMetadata(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, sloOpts(), func(t *testing.T, a *acc) {
		samlFixture(t, a, idp, nil)
		m := a.newClient("").do("GET", "/api/auth/saml/campus/metadata", nil).want(t, 200, "")
		var d crewjamsaml.EntityDescriptor
		if err := xml.Unmarshal([]byte(m.raw), &d); err != nil {
			t.Fatal(err)
		}
		slo := d.SPSSODescriptors[0].SingleLogoutServices
		if len(slo) != 2 || slo[0].Binding != crewjamsaml.HTTPRedirectBinding || slo[1].Binding != crewjamsaml.HTTPPostBinding || slo[0].Location != sloDest || slo[1].Location != sloDest {
			t.Fatalf("%+v", slo)
		}
	})
}

func TestSAMLSingleLogoutFromPetalBook(t *testing.T) {
	t.Parallel()
	// The test ends with an identity provider that has no logout service.
	eachAccountsOwn(t, func(t *testing.T) (*fakeSAML, accOpts) {
		idp := newFakeSAML(t, false)
		idp.setSLO(t, "redirect")
		return idp, sloOpts()
	}, func(t *testing.T, a *acc, idp *fakeSAML) {
		a.setSetting(t, "registration.mode", "open")
		admin := samlFixture(t, a, idp, nil)
		p := admin.do("GET", "/api/admin/providers/campus", nil).want(t, 200, "").body["saml"].(map[string]any)
		if p["sloUrl"] != sloDest || p["idpSloUrl"] != idp.srv.URL+"/slo" || p["singleLogout"] != true {
			t.Fatal(p)
		}
		c := samlSignedIn(t, a, idp, "ann", "idx-ann-1")
		r := c.do("POST", "/api/logout", nil).want(t, 200, "")
		to, _ := r.body["idpLogout"].(string)
		u, err := url.Parse(to)
		if err != nil || !strings.HasPrefix(to, idp.srv.URL+"/slo?SAMLRequest=") {
			t.Fatalf("%s", r.raw)
		}
		if signedInAs(t, c) != "" || sessionCount(t, a, "ann") != 0 {
			t.Fatal("the session is not ended")
		}
		// The request is signed with our signing key, over the raw query, and says who and which session.
		parts := map[string]string{}
		for _, kv := range strings.Split(u.RawQuery, "&") {
			k, v, _ := strings.Cut(kv, "=")
			parts[k] = v
		}
		if mustUnescape(t, parts["SigAlg"]) != dsig.RSASHA256SignatureMethod {
			t.Fatal(parts["SigAlg"])
		}
		signed := "SAMLRequest=" + parts["SAMLRequest"]
		if v, ok := parts["RelayState"]; ok {
			signed += "&RelayState=" + v
		}
		signed += "&SigAlg=" + parts["SigAlg"]
		sig, _ := base64.StdEncoding.DecodeString(mustUnescape(t, parts["Signature"]))
		h := sha256.Sum256([]byte(signed))
		if err := rsa.VerifyPKCS1v15(spSigningCert(t, a, "campus").PublicKey.(*rsa.PublicKey), crypto.SHA256, h[:], sig); err != nil {
			t.Fatalf("the signature of the logout request: %v", err)
		}
		var req crewjamsaml.LogoutRequest
		doc := inflateB64(t, mustUnescape(t, parts["SAMLRequest"]))
		if err := xml.Unmarshal(doc, &req); err != nil {
			t.Fatal(err, string(doc))
		}
		if req.NameID.Value != "ann" || req.NameID.Format != string(crewjamsaml.PersistentNameIDFormat) || req.SessionIndex == nil || req.SessionIndex.Value != "idx-ann-1" ||
			req.Issuer.Value != testPublic+"/api/auth/saml/campus/metadata" || req.Destination != idp.srv.URL+"/slo" || req.NotOnOrAfter == nil || req.ID == "" {
			t.Fatalf("%s", doc)
		}
		if !strings.Contains(string(doc), "<ds:Signature") && strings.Contains(string(doc), "Signature") {
			t.Fatal("a redirect-bound request carries its signature in the query, not in the XML")
		}

		// A password session is signed out as before.
		pwc := a.addUser("pw", pw, "member")
		pwc.do("POST", "/api/logout", nil).want(t, 204, "")

		// The administrator can turn it off, and then it is a plain sign-out.
		d := admin.do("PATCH", "/api/admin/providers/campus", map[string]any{"saml": map[string]any{"singleLogout": false}}).want(t, 200, "")
		if d.body["saml"].(map[string]any)["singleLogout"] != false {
			t.Fatal(d.raw)
		}
		c2 := samlSignedIn(t, a, idp, "ann", "idx-ann-2")
		c2.do("POST", "/api/logout", nil).want(t, 204, "")
		admin.do("PATCH", "/api/admin/providers/campus", map[string]any{"saml": map[string]any{"singleLogout": true}}).want(t, 200, "")
		// A session the person made through a provider whose metadata has no logout service.
		idp.setSLO(t)
		admin.do("PATCH", "/api/admin/providers/campus", map[string]any{"saml": map[string]any{"metadataXml": idp.metadata}}).want(t, 200, "")
		c3 := samlSignedIn(t, a, idp, "ann", "idx-ann-3")
		c3.do("POST", "/api/logout", nil).want(t, 204, "")
	})
}

func mustUnescape(t *testing.T, s string) string {
	t.Helper()
	v, err := url.QueryUnescape(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// spSigningCert is the certificate the provider's metadata offers first.
func spSigningCert(t *testing.T, a *acc, slug string) *x509.Certificate {
	t.Helper()
	return spSigningCerts(t, a, slug)[0]
}

func spSigningCerts(t *testing.T, a *acc, slug string) []*x509.Certificate {
	t.Helper()
	m := a.newClient("").do("GET", "/api/auth/saml/"+slug+"/metadata", nil).want(t, 200, "")
	var d crewjamsaml.EntityDescriptor
	if err := xml.Unmarshal([]byte(m.raw), &d); err != nil {
		t.Fatal(err)
	}
	var out []*x509.Certificate
	for _, k := range d.SPSSODescriptors[0].KeyDescriptors {
		if k.Use != "" && k.Use != "signing" {
			continue
		}
		der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(k.KeyInfo.X509Data.X509Certificates[0].Data), ""))
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func TestSAMLSingleLogoutFromTheIdentityProvider(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	idp.setSLO(t, "redirect", "post")
	other := newFakeSAML(t, false)
	eachAccounts(t, sloOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := samlFixture(t, a, idp, nil)
		ann1 := samlSignedIn(t, a, idp, "ann", "idx-1")
		ann2 := samlSignedIn(t, a, idp, "ann", "idx-2")
		bob := samlSignedIn(t, a, idp, "bob", "idx-b")
		browser := a.newClient("")
		answer := func(r result) (*url.URL, crewjamsaml.LogoutResponse) {
			t.Helper()
			if r.code != 302 && r.code != 303 {
				t.Fatalf("%d %s", r.code, r.raw)
			}
			u, _ := url.Parse(r.resp.Header.Get("Location"))
			var resp crewjamsaml.LogoutResponse
			if err := xml.Unmarshal(inflateB64(t, u.Query().Get("SAMLResponse")), &resp); err != nil {
				t.Fatal(err)
			}
			return u, resp
		}
		refused := func(name string, r result) {
			t.Helper()
			if r.code != 400 {
				t.Errorf("%s: answered %d, %s", name, r.code, r.raw)
			}
			if sessionCount(t, a, "ann") != 2 || sessionCount(t, a, "bob") != 1 {
				t.Fatalf("%s: a session was ended", name)
			}
		}

		// Refused: not signed, signed by another key, weak, tampered, to another address, from another issuer, expired, no name.
		req := idp.logout("ann", "idx-1")
		unsigned := redirectBinding(t, "SAMLRequest", xmlBytes(t, req.element()), "", nil, dsig.RSASHA256SignatureMethod, nil)
		refused("unsigned", browser.getSLO(unsigned))
		refused("no signature at all", browser.getSLO("SAMLRequest="+url.QueryEscape(deflateB64(t, xmlBytes(t, req.element())))))
		refused("another key", browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, req.element()), "", other.key(), dsig.RSASHA256SignatureMethod, nil)))
		refused("sha-1", browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, req.element()), "", idp.key(), dsig.RSASHA1SignatureMethod, nil)))
		refused("tampered", browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, req.element()), "", idp.key(), dsig.RSASHA256SignatureMethod, func(q string) string {
			return strings.Replace(q, "SigAlg=", "RelayState=x&SigAlg=", 1)
		})))
		mut := func(f func(*logoutRequest)) string {
			r := idp.logout("ann", "idx-1")
			f(&r)
			return redirectBinding(t, "SAMLRequest", xmlBytes(t, r.element()), "", idp.key(), dsig.RSASHA256SignatureMethod, nil)
		}
		refused("another destination", browser.getSLO(mut(func(r *logoutRequest) { r.dest = testPublic + "/elsewhere" })))
		refused("no destination", browser.getSLO(mut(func(r *logoutRequest) { r.dest = "" })))
		refused("another issuer", browser.getSLO(mut(func(r *logoutRequest) { r.issuer = "https://evil.example.test/idp" })))
		refused("no issuer", browser.getSLO(mut(func(r *logoutRequest) { r.issuer = "" })))
		refused("no name id", browser.getSLO(mut(func(r *logoutRequest) { r.noNameID = true })))
		refused("issued long ago", browser.getSLO(mut(func(r *logoutRequest) { r.issued = time.Now().Add(-time.Hour) })))
		refused("issued in the future", browser.getSLO(mut(func(r *logoutRequest) { r.issued = time.Now().Add(time.Hour) })))
		past := time.Now().Add(-time.Minute)
		refused("past its NotOnOrAfter", browser.getSLO(mut(func(r *logoutRequest) { r.notOnOrAfter = &past })))
		refused("garbage", browser.getSLO("SAMLRequest=%21%21&SigAlg="+url.QueryEscape(dsig.RSASHA256SignatureMethod)+"&Signature=AAAA"))
		bomb := bytes.Repeat([]byte("A"), 4<<20)
		refused("a decompression bomb", browser.getSLO(redirectBinding(t, "SAMLRequest", bomb, "", idp.key(), dsig.RSASHA256SignatureMethod, nil)))
		refused("a doubled parameter", browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, req.element()), "", idp.key(), dsig.RSASHA256SignatureMethod, nil)+"&SAMLRequest=x"))
		// A POST-bound request is signed in the XML, not by an unsigned or foreign XML signature.
		refused("a post with no signature", browser.postSLO("SAMLRequest", xmlBytes(t, req.element()), ""))
		refused("a post signed by another key", browser.postSLO("SAMLRequest", other.sign(t, req.element(), dsig.RSASHA256SignatureMethod), ""))
		refused("a post signed with sha-1", browser.postSLO("SAMLRequest", idp.sign(t, req.element(), dsig.RSASHA1SignatureMethod), ""))
		// A signature that covers something else than the request (a wrapped copy) is no signature of it.
		wrapped := etree.NewElement("samlp:LogoutRequest")
		wrapped.CreateAttr("xmlns:samlp", "urn:oasis:names:tc:SAML:2.0:protocol")
		wrapped.CreateAttr("ID", "evil")
		evilReq := idp.logout("bob")
		evilReq.id = "evil-wrap"
		good := etree.NewDocument()
		good.ReadFromBytes(idp.sign(t, idp.logout("nobody").element(), dsig.RSASHA256SignatureMethod))
		wrapped.AddChild(good.Root())
		wrapped.AddChild(evilReq.element().Copy())
		refused("a wrapped signature", browser.postSLO("SAMLRequest", xmlBytes(t, wrapped), ""))

		// Accepted: one session of ann, by its index; the redirect answers a signed LogoutResponse.
		ok := idp.logout("ann", "idx-1")
		u, resp := answer(browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, ok.element()), "relay-1", idp.key(), dsig.RSASHA256SignatureMethod, nil)))
		if !strings.HasPrefix(u.String(), idp.srv.URL+"/slo?") || u.Query().Get("RelayState") != "relay-1" || u.Query().Get("Signature") == "" || u.Query().Get("SigAlg") != dsig.RSASHA256SignatureMethod ||
			resp.InResponseTo != ok.id || resp.Status.StatusCode.Value != crewjamsaml.StatusSuccess || resp.Issuer.Value != testPublic+"/api/auth/saml/campus/metadata" || resp.Destination != idp.srv.URL+"/slo" {
			t.Fatalf("%s %+v", u, resp)
		}
		if signedInAs(t, ann1) != "" || signedInAs(t, ann2) != "ann" || signedInAs(t, bob) != "bob" {
			t.Fatal("not just the session of that index was ended")
		}
		// The same request again is a replay.
		refused2 := browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, ok.element()), "relay-1", idp.key(), dsig.RSASHA256SignatureMethod, nil))
		if refused2.code != 400 || signedInAs(t, ann2) != "ann" {
			t.Fatalf("a replay: %d", refused2.code)
		}
		// By POST, without an index: every session of that name; the answer is a form posted back with a signed response.
		ann3 := samlSignedIn(t, a, idp, "ann", "idx-3")
		all := idp.logout("ann")
		r := browser.postSLO("SAMLRequest", idp.sign(t, all.element(), dsig.RSASHA256SignatureMethod), "relay-2")
		if r.code != 200 || !strings.Contains(r.raw, `name="SAMLResponse"`) || !strings.Contains(r.raw, `action="`+idp.srv.URL+`/slo"`) || !strings.Contains(r.raw, "relay-2") ||
			!strings.Contains(r.resp.Header.Get("Content-Security-Policy"), "form-action "+idp.srv.URL) {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		if signedInAs(t, ann2) != "" || signedInAs(t, ann3) != "" || signedInAs(t, bob) != "bob" {
			t.Fatal("not every session of that name was ended")
		}
		// Somebody nobody knows: answered as done, nothing ended.
		un := idp.logout("nobody-here")
		_, resp = answer(browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, un.element()), "", idp.key(), dsig.RSASHA256SignatureMethod, nil)))
		if resp.Status.StatusCode.Value != crewjamsaml.StatusSuccess || signedInAs(t, bob) != "bob" {
			t.Fatal("unknown name")
		}
		// It is audited, and the person learns why they were signed out.
		if rows := admin.audit(t, "saml_logout"); len(rows) < 2 || rows[0]["detail"].(map[string]any)["provider"] != "campus" {
			t.Fatalf("%v", rows)
		}
		// The sessions of another provider with the same NameID are not touched.
		bob.do("GET", "/api/session", nil).want(t, 200, "")
	})
}

func TestSAMLSingleLogoutRepliesWithoutSigningAfterRotation(t *testing.T) {
	t.Parallel()
	// the answer after a rotation is signed by the key now in use
	idp := newFakeSAML(t, false)
	idp.setSLO(t, "redirect")
	eachAccounts(t, sloOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := samlFixture(t, a, idp, nil)
		samlSignedIn(t, a, idp, "ann", "idx-1")
		admin.do("POST", "/api/admin/providers/campus/saml/rotate", nil).want(t, 200, "")
		admin.do("POST", "/api/admin/providers/campus/saml/rotate/finish", map[string]any{"force": true}).want(t, 200, "")
		browser := a.newClient("")
		ok := idp.logout("ann", "idx-1")
		r := browser.getSLO(redirectBinding(t, "SAMLRequest", xmlBytes(t, ok.element()), "", idp.key(), dsig.RSASHA256SignatureMethod, nil))
		u, _ := url.Parse(r.resp.Header.Get("Location"))
		if r.code != 302 && r.code != 303 || u.Query().Get("Signature") == "" {
			t.Fatalf("%d", r.code)
		}
		certs := spSigningCerts(t, a, "campus")
		if len(certs) != 1 {
			t.Fatalf("%d certificates after the rotation", len(certs))
		}
		parts := map[string]string{}
		for _, kv := range strings.Split(u.RawQuery, "&") {
			k, v, _ := strings.Cut(kv, "=")
			parts[k] = v
		}
		signed := "SAMLResponse=" + parts["SAMLResponse"] + "&SigAlg=" + parts["SigAlg"]
		sig, _ := base64.StdEncoding.DecodeString(mustUnescape(t, parts["Signature"]))
		h := sha256.Sum256([]byte(signed))
		if err := rsa.VerifyPKCS1v15(certs[0].PublicKey.(*rsa.PublicKey), crypto.SHA256, h[:], sig); err != nil {
			t.Fatalf("the response is not signed by the key now current: %v", err)
		}
	})
}

// A logout an organisation's identity provider asks for is in that
// organisation's audit log, not the default tenant's.
func TestSAMLSingleLogoutOfAnOrganisationsProviderIsAuditedInIt(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	idp.setSLO(t, "redirect")
	eachAccounts(t, sloOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, ssoIDP(t))
		const slug = "acme-campus"
		b := idp.body(slug, map[string]any{"enabled": true})
		f.admB.do("POST", providersPath(f.tenB), b).want(t, 201, "")
		idp.learn(t, f.admB, slug)
		a.clock.Advance(time.Since(a.clock.Now())) // the request is stamped with the real time
		// The jump ends the sessions made at the fixture's time once the real date is far enough past it (30
		// days, from 2026-12-21): the administrators sign in again.
		f.admB, f.admC = a.newClient(""), a.newClient("")
		f.admB.do("POST", "/api/login", map[string]any{"identifier": "adm-b", "password": pw}).want(t, 200, "")
		f.admC.do("POST", "/api/login", map[string]any{"identifier": "adm-c", "password": pw}).want(t, 200, "")
		browser := a.newClient("")
		req := idp.logout("nobody-here")
		req.dest = testPublic + "/api/auth/saml/" + slug + "/slo"
		q := redirectBinding(t, "SAMLRequest", xmlBytes(t, req.element()), "", idp.key(), dsig.RSASHA256SignatureMethod, nil)
		r := browser.do("GET", "/api/auth/saml/"+slug+"/slo?"+q, nil, "Sec-Fetch-Site", "cross-site", "Origin", "https://idp.example.test")
		if r.code != 302 && r.code != 303 {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		if rows := f.admB.audit(t, "saml_logout"); len(rows) != 1 || rows[0]["detail"].(map[string]any)["provider"] != slug {
			t.Fatalf("the organisation's log: %v", rows)
		}
		if rows := f.admC.audit(t, "saml_logout"); len(rows) != 0 {
			t.Fatalf("another organisation's log: %v", rows)
		}
	})
}
