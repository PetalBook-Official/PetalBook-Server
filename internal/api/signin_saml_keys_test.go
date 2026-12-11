package api_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	crewjamsaml "github.com/crewjam/saml"
)

// startSignature is the signature of the AuthnRequest a start makes, and what it covers.
func startSignature(t *testing.T, c *client) (signed string, sig []byte) {
	t.Helper()
	r := c.do("POST", "/api/auth/saml/campus/start", map[string]any{}).want(t, 200, "")
	u, err := url.Parse(r.body["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	parts := map[string]string{}
	for _, kv := range strings.Split(u.RawQuery, "&") {
		k, v, _ := strings.Cut(kv, "=")
		parts[k] = v
	}
	if parts["Signature"] == "" {
		t.Fatalf("the request is not signed: %s", u.RawQuery)
	}
	signed = "SAMLRequest=" + parts["SAMLRequest"]
	if v, ok := parts["RelayState"]; ok {
		signed += "&RelayState=" + v
	}
	signed += "&SigAlg=" + parts["SigAlg"]
	sig, _ = base64.StdEncoding.DecodeString(mustUnescape(t, parts["Signature"]))
	return signed, sig
}

func verifiesWith(cert *x509.Certificate, signed string, sig []byte) bool {
	h := sha256.Sum256([]byte(signed))
	return rsa.VerifyPKCS1v15(cert.PublicKey.(*rsa.PublicKey), crypto.SHA256, h[:], sig) == nil
}

func pemOf(t *testing.T, s any) *x509.Certificate {
	t.Helper()
	b, _ := pem.Decode([]byte(s.(string)))
	if b == nil {
		t.Fatalf("not a certificate: %v", s)
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSAMLOurSigningKeyRotates(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := samlFixture(t, a, idp, nil)
		admin.do("PATCH", "/api/admin/providers/campus", map[string]any{"saml": map[string]any{"signRequests": true}}).want(t, 200, "")
		member := a.addUser("tang", pw, "member")
		base := "/api/admin/providers/campus/saml/rotate"
		member.do("POST", base, nil).want(t, 403, "forbidden")

		v := admin.do("GET", "/api/admin/providers/campus", nil).want(t, 200, "").body["saml"].(map[string]any)
		if v["nextCertificate"] != "" || v["rotationStarted"] != nil && v["rotationStarted"] != "" {
			t.Fatal(v)
		}
		old := pemOf(t, v["certificate"])
		before := spSigningCerts(t, a, "campus")
		if len(before) != 1 || !before[0].Equal(old) {
			t.Fatalf("%d certificates", len(before))
		}
		signed, sig := startSignature(t, a.newClient(""))
		if !verifiesWith(old, signed, sig) {
			t.Fatal("the request is not signed by the key in use")
		}

		// Start: a next key; both are published, the current one still signs.
		r := admin.do("POST", base, nil).want(t, 200, "")
		if strings.Contains(r.raw, "PRIVATE KEY") {
			t.Fatal("a private key in the answer")
		}
		s := r.body["saml"].(map[string]any)
		next := pemOf(t, s["nextCertificate"])
		if next.Equal(old) || s["nextCertificateExpires"] == "" || s["rotationStarted"] == "" || !pemOf(t, s["certificate"]).Equal(old) {
			t.Fatal(s)
		}
		both := spSigningCerts(t, a, "campus")
		if len(both) != 2 || !both[0].Equal(old) || !both[1].Equal(next) {
			t.Fatalf("metadata offers %d certificates", len(both))
		}
		signed, sig = startSignature(t, a.newClient(""))
		if !verifiesWith(old, signed, sig) || verifiesWith(next, signed, sig) {
			t.Fatal("the overlap signs with the next key")
		}
		var enc string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT secret_enc FROM providers WHERE id = 'campus'`).Scan(&enc); err != nil || enc == "" || strings.Contains(enc, "PRIVATE") {
			t.Fatalf("%q %v", enc, err)
		}
		admin.do("POST", base, nil).want(t, 409, "rotation_in_progress")
		admin.do("POST", base+"/finish", nil).want(t, 409, "rotation_too_early")

		// Cancel drops the next key.
		admin.do("DELETE", base, nil).want(t, 200, "")
		if got := spSigningCerts(t, a, "campus"); len(got) != 1 || !got[0].Equal(old) {
			t.Fatal("cancel left the next certificate")
		}
		admin.do("DELETE", base, nil).want(t, 409, "no_rotation")
		admin.do("POST", base+"/finish", nil).want(t, 409, "no_rotation")

		// Finish after a day: the next key signs, the old one is gone.
		admin.do("POST", base, nil).want(t, 200, "")
		both = spSigningCerts(t, a, "campus")
		a.clock.Advance(25 * time.Hour)
		// A key that signs is changed by a fresh session only.
		wantReverify(t, admin.do("POST", base+"/finish", nil))
		wantReverify(t, admin.do("POST", base, nil))
		wantReverify(t, admin.do("DELETE", base, nil))
		admin.reverify(t)
		f := admin.do("POST", base+"/finish", nil).want(t, 200, "").body["saml"].(map[string]any)
		if !pemOf(t, f["certificate"]).Equal(both[1]) || f["nextCertificate"] != "" {
			t.Fatal(f)
		}
		if got := spSigningCerts(t, a, "campus"); len(got) != 1 || !got[0].Equal(both[1]) {
			t.Fatalf("metadata offers %d certificates after the switch", len(got))
		}
		signed, sig = startSignature(t, a.newClient(""))
		if !verifiesWith(both[1], signed, sig) || verifiesWith(old, signed, sig) {
			t.Fatal("not signed by the new key")
		}
		// Sign-in goes on working through the change (the identity provider learns the certificate from the metadata).
		idp.learn(t, admin, samlSlug)

		// A second rotation, finished at once by force.
		admin.do("POST", base, nil).want(t, 200, "")
		admin.do("POST", base+"/finish", map[string]any{"force": true}).want(t, 200, "")
		admin.do("POST", base+"/finish", map[string]any{"force": "yes"}).want(t, 400, "invalid")
		for _, step := range []string{"started", "finished", "cancelled"} {
			found := false
			for _, row := range admin.audit(t, "provider_saml_key") {
				d := row["detail"].(map[string]any)
				found = found || d["step"] == step && d["slug"] == "campus"
			}
			if !found {
				t.Errorf("no audit row of step %s", step)
			}
		}
		// Only a SAML provider rotates.
		o := newIDPFor(t, "one")
		admin.do("POST", "/api/admin/providers", o.providerBody("one", nil)).want(t, 201, "")
		admin.do("POST", "/api/admin/providers/one/saml/rotate", nil).want(t, 400, "invalid")
		admin.do("POST", "/api/admin/providers/nope/saml/rotate", nil).want(t, 404, "not_found")
	})
}

func TestSAMLKeyRotationOfAnOrganisationsProvider(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, ssoIDP(t))
		b := idp.body("acme-campus", map[string]any{"enabled": false})
		id := f.admB.do("POST", providersPath(f.tenB), b).want(t, 201, "").body["id"].(string)
		path := providersPath(f.tenB) + "/" + id + "/saml/rotate"
		m := f.member(t, f.admB, "tang")
		m.do("POST", path, nil).want(t, 403, "forbidden")
		// Another organisation's administrator does not see it.
		f.admC.do("POST", path, nil).want(t, 404, "not_found")
		r := f.admB.do("POST", path, nil).want(t, 200, "")
		if r.body["saml"].(map[string]any)["nextCertificate"] == "" {
			t.Fatal(r.raw)
		}
		f.admB.do("POST", path, nil).want(t, 409, "rotation_in_progress")
		f.admB.do("POST", path+"/finish", map[string]any{"force": true}).want(t, 200, "")
		f.admB.do("POST", path, nil).want(t, 200, "")
		f.admB.do("DELETE", path, nil).want(t, 200, "")
		// The site's routes are the site's: an organisation's administrator has no key for them.
		f.admB.do("POST", "/api/admin/providers/"+id+"/saml/rotate", nil).want(t, 403, "forbidden")
		if rows := f.admB.audit(t, "tenant_provider_saml_key"); len(rows) != 4 {
			t.Fatalf("%d audit rows", len(rows))
		}
	})
}

// --- the identity provider's keys -------------------------------------------------------

func newCert(t *testing.T, cn string) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 100))
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return key, cert
}

func keyDescriptor(c *x509.Certificate) crewjamsaml.KeyDescriptor {
	return crewjamsaml.KeyDescriptor{Use: "signing", KeyInfo: crewjamsaml.KeyInfo{X509Data: crewjamsaml.X509Data{X509Certificates: []crewjamsaml.X509Certificate{{Data: base64.StdEncoding.EncodeToString(c.Raw)}}}}}
}

// rotate has the identity provider sign with a new key from now on, and say so in its metadata
// (keeping the old certificate listed as well when keep is set).
func (s *fakeSAML) rotate(t *testing.T, keep bool) {
	t.Helper()
	key, cert := newCert(t, "idp.example.test")
	old := s.idp.Certificate
	s.idp.Key, s.idp.Certificate = key, cert
	s.setMetadata(t, func(md *crewjamsaml.EntityDescriptor) {
		d := &md.IDPSSODescriptors[0]
		d.KeyDescriptors = []crewjamsaml.KeyDescriptor{keyDescriptor(cert)}
		if keep {
			d.KeyDescriptors = append(d.KeyDescriptors, keyDescriptor(old))
		}
	})
}

func TestSAMLAcceptsSeveralIdentityProviderCertificates(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	_, stale := newCert(t, "an old certificate")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		// The real one is the second of several: a response is checked against each.
		idp.setMetadata(t, func(md *crewjamsaml.EntityDescriptor) {
			md.IDPSSODescriptors[0].KeyDescriptors = []crewjamsaml.KeyDescriptor{keyDescriptor(stale), keyDescriptor(idp.idp.Certificate)}
		})
		admin := samlFixture(t, a, idp, nil)
		p := admin.do("GET", "/api/admin/providers/campus", nil).want(t, 200, "").body["saml"].(map[string]any)
		certs := p["idpCertificates"].([]any)
		if len(certs) != 2 {
			t.Fatal(p)
		}
		for _, c := range certs {
			m := c.(map[string]any)
			if len(m["fingerprint"].(string)) != 64 || m["expires"] == "" {
				t.Fatal(m)
			}
		}
		samlSignedIn(t, a, idp, "ann", "idx-1")

		// More than five at once is refused, and so is a list with none the response is signed with.
		many := idp.body("many", nil)
		var ds []crewjamsaml.KeyDescriptor
		for i := 0; i < 6; i++ {
			_, c := newCert(t, "c")
			ds = append(ds, keyDescriptor(c))
		}
		idp.setMetadata(t, func(md *crewjamsaml.EntityDescriptor) { md.IDPSSODescriptors[0].KeyDescriptors = ds })
		many["saml"] = map[string]any{"metadataXml": idp.metadata}
		admin.do("POST", "/api/admin/providers", many).want(t, 400, "saml_metadata_invalid")
	})
}

func TestSAMLReadsItsMetadataAgainWhenTheSignatureFails(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		a.clock.Advance(time.Since(a.clock.Now()))
		admin := a.setup("kazuha", pw)
		b := idp.body("campus", nil)
		b["saml"] = map[string]any{"metadataUrl": idp.srv.URL + "/metadata", "attributes": map[string]any{"email": "mail", "name": "displayName", "username": "uid"}}
		admin.do("POST", "/api/admin/providers", b).want(t, 201, "")
		idp.learn(t, admin, samlSlug)
		samlSignedIn(t, a, idp, "ann", "idx-1")

		// The identity provider changes its key and says so in its metadata only: the sign-in reads it again, once.
		idp.rotate(t, false)
		c := samlSignedIn(t, a, idp, "bob", "idx-2")
		_ = c
		// A second change within the minute is not read again; after the minute it is.
		idp.rotate(t, false)
		idp.reset()
		cl := a.newClient("")
		at := idp.begin(t, cl, samlSlug, map[string]any{})
		if r := cl.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") != "/login?sso_error=saml_assertion_rejected" {
			t.Fatalf("%s", r.resp.Header.Get("Location"))
		}
		a.clock.Advance(61 * time.Second)
		idp.reset()
		cl = a.newClient("")
		at = idp.begin(t, cl, samlSlug, map[string]any{})
		if r := cl.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") != "/" {
			t.Fatalf("%s", r.resp.Header.Get("Location"))
		}
	})
}
