package auth

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"regexp"
	"strings"
	"time"

	authsaml "github.com/KazuhaHub/authcore/saml"
	crewjamsaml "github.com/crewjam/saml"

	"petalbook.app/server/internal/store"
)

// The keys of a SAML provider (5.10). Ours rotate in two steps: a next key is
// made and published in the metadata beside the current one (the identity
// provider learns it), then the next becomes the current one and the old one is
// dropped. The identity provider's rotate on its side: its metadata lists every
// signing certificate a response may be signed with.

const (
	// maxIDPCerts is how many signing certificates of the identity provider are
	// accepted at once: the one in use, and what a rollover adds.
	maxIDPCerts = 5
	// minRotation is how long a rotation waits before it can be finished
	// without force: the identity provider reads the metadata at its own pace.
	minRotation = 24 * time.Hour
	// metadataRefetch is the least time between two readings of a provider's
	// metadata that a response with a signature that does not verify asks for.
	metadataRefetch = time.Minute
)

var certWhitespace = regexp.MustCompile(`\s+`)

// idpSigningCerts are the signing certificates of the identity provider (a key
// descriptor with no use, or for signing), each once.
func idpSigningCerts(ent *crewjamsaml.EntityDescriptor) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	seen := map[string]bool{}
	for _, d := range ent.IDPSSODescriptors {
		for _, k := range d.KeyDescriptors {
			if k.Use != "" && k.Use != "signing" {
				continue
			}
			for _, c := range k.KeyInfo.X509Data.X509Certificates {
				der, err := base64.StdEncoding.DecodeString(certWhitespace.ReplaceAllString(c.Data, ""))
				if err != nil {
					return nil, errors.New("a signing certificate is not readable")
				}
				cert, err := x509.ParseCertificate(der)
				if err != nil {
					return nil, errors.New("a signing certificate is not readable")
				}
				if !seen[string(cert.Raw)] {
					seen[string(cert.Raw)] = true
					out = append(out, cert)
				}
			}
		}
	}
	return out, nil
}

func certFingerprint(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:])
}

// idpCertificates lists the identity provider's signing certificates of the
// stored metadata (once per provider as the server runs it).
func (rt *providerRT) idpCertificates() []IDPCertificate {
	rt.idpCertsOnce.Do(func() {
		rt.idpCerts = []IDPCertificate{}
		if rt.row.Kind != KindSAML || rt.row.Cache == "" {
			return
		}
		meta, err := decodeEntity([]byte(rt.row.Cache))
		if err != nil {
			return
		}
		certs, _ := idpSigningCerts(meta)
		for _, c := range certs {
			rt.idpCerts = append(rt.idpCerts, IDPCertificate{Fingerprint: certFingerprint(c), Expires: rfc3339(c.NotAfter), Subject: clip(c.Subject.String(), 200)})
		}
	})
	return rt.idpCerts
}

// idpSLOLocation is where the identity provider takes a logout request or
// response by the binding ("" when it has no such service, or the address is not
// https).
func idpSLOLocation(meta *crewjamsaml.EntityDescriptor, binding string) string {
	for _, d := range meta.IDPSSODescriptors {
		for _, e := range d.SingleLogoutServices {
			if e.Binding == binding && httpsAddress(e.Location) {
				return e.Location
			}
		}
	}
	return ""
}

// idpSLOResponseLocation is where responses go: the service's ResponseLocation
// when it has one, else its Location.
func idpSLOResponseLocation(meta *crewjamsaml.EntityDescriptor, binding string) string {
	for _, d := range meta.IDPSSODescriptors {
		for _, e := range d.SingleLogoutServices {
			if e.Binding == binding && httpsAddress(e.Location) {
				if httpsAddress(e.ResponseLocation) {
					return e.ResponseLocation
				}
				return e.Location
			}
		}
	}
	return ""
}

func httpsAddress(v string) bool {
	return len(v) <= 2048 && strings.HasPrefix(v, "https://") && !strings.ContainsAny(v, " \t\r\n#")
}

// keyBundle holds the sealed secret of a SAML provider: the current private key
// (PEM), and the next one while a rotation is under way.
func splitKeyBundle(secret string) (current, next string) {
	var blocks []string
	rest := []byte(secret)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		blocks = append(blocks, string(pem.EncodeToMemory(b)))
	}
	if len(blocks) > 0 {
		current = blocks[0]
	}
	if len(blocks) > 1 {
		next = blocks[1]
	}
	return current, next
}

func (s *Service) samlKeyAudit(ctx context.Context, rt *providerRT, actorID, ip, step string) {
	kind := "provider_saml_key"
	if rt.row.Owner != store.ProviderSite {
		kind = "tenant_provider_saml_key"
	}
	s.AuditIn(ctx, AuditEvent{Kind: kind, Actor: actorID, IP: ip, Tenant: auditTenant(rt.row.Owner), Detail: map[string]any{"slug": rt.row.Slug, "step": step}})
}

// samlRotation reads the provider a rotation is asked of.
func (s *Service) samlRotation(id string) (*providerRT, error) {
	cur := s.provs.getID(id)
	if cur == nil {
		return nil, errf(NotFound, "No such provider.")
	}
	if cur.row.Kind != KindSAML {
		return nil, providerInvalid("Only a SAML provider has a signing key to rotate.")
	}
	if cur.secretErr != nil || cur.secret == "" {
		return nil, coded(409, "secret_unreadable", "The provider's signing key cannot be read.")
	}
	return cur, nil
}

// writeKeys stores the provider with a new key bundle and configuration.
func (s *Service) writeKeys(ctx context.Context, cur *providerRT, cfg provCfg, bundle string) error {
	enc, err := s.seal("provider:"+cur.row.ID+":key", bundle)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	row := cur.row
	row.SecretEnc, row.Config, row.Updated = enc, string(raw), s.now().UTC()
	if err := store.UpdateProvider(ctx, s.st.Q(), row); err != nil {
		return err
	}
	return s.reloadProviders(ctx, cur.row.ID)
}

// RotateSAMLKey makes a next signing key for the provider and publishes its
// certificate in the metadata beside the current one. The current key still
// signs until FinishSAMLRotation.
func (s *Service) RotateSAMLKey(ctx context.Context, actorID, ip, id string) (*ProviderView, error) {
	providerMu.Lock()
	defer providerMu.Unlock()
	cur, err := s.samlRotation(id)
	if err != nil {
		return nil, err
	}
	if cur.cfg.NextCertificate != "" {
		return nil, coded(409, "rotation_in_progress", "A rotation is under way: finish it or cancel it first.")
	}
	keyPEM, certPEM, expires, err := s.genSAMLKey(cur.row.Slug)
	if err != nil {
		return nil, err
	}
	current, _ := splitKeyBundle(cur.secret)
	cfg := cur.cfg
	cfg.NextCertificate, cfg.NextCertificateExpires, cfg.RotationStarted = certPEM, expires, s.now().UTC()
	if err := s.writeKeys(ctx, cur, cfg, current+keyPEM); err != nil {
		return nil, err
	}
	s.samlKeyAudit(ctx, cur, actorID, ip, "started")
	return s.Provider(ctx, id)
}

// FinishSAMLRotation makes the next key the current one and drops the old one.
// Before a day has passed since the rotation began it needs force: the
// identity provider may not have read the new certificate yet.
func (s *Service) FinishSAMLRotation(ctx context.Context, actorID, ip, id string, force bool) (*ProviderView, error) {
	providerMu.Lock()
	defer providerMu.Unlock()
	cur, err := s.samlRotation(id)
	if err != nil {
		return nil, err
	}
	_, next := splitKeyBundle(cur.secret)
	if cur.cfg.NextCertificate == "" || next == "" {
		return nil, coded(409, "no_rotation", "No rotation is under way.")
	}
	if !force && s.now().Sub(cur.cfg.RotationStarted) < minRotation {
		return nil, coded(409, "rotation_too_early", "The identity provider needs time to read the next certificate: finish after a day, or with force.")
	}
	cfg := cur.cfg
	cfg.Certificate, cfg.CertificateExpires = cfg.NextCertificate, cfg.NextCertificateExpires
	cfg.NextCertificate, cfg.NextCertificateExpires, cfg.RotationStarted = "", time.Time{}, time.Time{}
	if err := s.writeKeys(ctx, cur, cfg, next); err != nil {
		return nil, err
	}
	s.samlKeyAudit(ctx, cur, actorID, ip, "finished")
	return s.Provider(ctx, id)
}

// CancelSAMLRotation drops the next key and goes on with the current one.
func (s *Service) CancelSAMLRotation(ctx context.Context, actorID, ip, id string) (*ProviderView, error) {
	providerMu.Lock()
	defer providerMu.Unlock()
	cur, err := s.samlRotation(id)
	if err != nil {
		return nil, err
	}
	if cur.cfg.NextCertificate == "" {
		return nil, coded(409, "no_rotation", "No rotation is under way.")
	}
	current, _ := splitKeyBundle(cur.secret)
	cfg := cur.cfg
	cfg.NextCertificate, cfg.NextCertificateExpires, cfg.RotationStarted = "", time.Time{}, time.Time{}
	if err := s.writeKeys(ctx, cur, cfg, current); err != nil {
		return nil, err
	}
	s.samlKeyAudit(ctx, cur, actorID, ip, "cancelled")
	return s.Provider(ctx, id)
}

// nextKeyDescriptor is the metadata entry of the next certificate.
func nextKeyDescriptor(certPEM string) (crewjamsaml.KeyDescriptor, bool) {
	b, _ := pem.Decode([]byte(certPEM))
	if b == nil {
		return crewjamsaml.KeyDescriptor{}, false
	}
	return crewjamsaml.KeyDescriptor{Use: "signing", KeyInfo: crewjamsaml.KeyInfo{X509Data: crewjamsaml.X509Data{
		X509Certificates: []crewjamsaml.X509Certificate{{Data: base64.StdEncoding.EncodeToString(b.Bytes)}}}}}, true
}

// deflateBase64 is a message as the redirect binding carries it: raw DEFLATE,
// then base64.
func deflateBase64(doc []byte) (string, error) {
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := w.Write(doc); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// refetchedSAML reads the metadata of a provider set up from an address again,
// when one was not read in the last minute, and returns the provider as it now
// is when the metadata changed (nil, nil otherwise).
func (s *Service) refetchedSAML(ctx context.Context, rt *providerRT) (*providerRT, *authsaml.Provider) {
	if rt.cfg.MetadataURL == "" {
		return nil, nil
	}
	now := s.now()
	s.refetchMu.Lock()
	if last, ok := s.refetched[rt.row.ID]; ok && now.Sub(last) < metadataRefetch {
		s.refetchMu.Unlock()
		return nil, nil
	}
	if s.refetched == nil || len(s.refetched) > 10000 {
		s.refetched = map[string]time.Time{}
	}
	s.refetched[rt.row.ID] = now
	s.refetchMu.Unlock()
	before := rt.row.Cache // refresh writes the new document into the provider it was given
	if _, err := s.RefreshProvider(ctx, rt.row.ID); err != nil {
		return nil, nil
	}
	cur := s.provs.getID(rt.row.ID)
	if cur == nil || cur.row.Cache == before {
		return nil, nil
	}
	prov, err := s.samlFor(cur)
	if err != nil {
		return nil, nil
	}
	return cur, prov
}
