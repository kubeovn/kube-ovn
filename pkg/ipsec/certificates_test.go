package ipsec

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseCertificateKeyProfile(t *testing.T) {
	tests := []struct {
		name       string
		algorithm  string
		rsaKeySize int
		ecdsaCurve string
		want       certificateKeyProfile
		wantErr    string
	}{
		{name: "defaults", want: certificateKeyProfileRSA2048},
		{name: "RSA 3072", algorithm: "rsa", rsaKeySize: 3072, want: certificateKeyProfileRSA3072},
		{name: "RSA 4096", algorithm: "RSA", rsaKeySize: 4096, want: certificateKeyProfileRSA4096},
		{name: "ECDSA P256 without hyphen", algorithm: "ECDSA", ecdsaCurve: "p256", want: certificateKeyProfileECDSAP256},
		{name: "ECDSA P384", algorithm: "ECDSA", ecdsaCurve: "P-384", want: certificateKeyProfileECDSAP384},
		{name: "ECDSA P521", algorithm: "ecdsa", ecdsaCurve: "P521", want: certificateKeyProfileECDSAP521},
		{name: "unsupported algorithm", algorithm: "Ed25519", wantErr: "unsupported IPsec certificate key algorithm"},
		{name: "unsupported RSA size", algorithm: "RSA", rsaKeySize: 1024, wantErr: "unsupported IPsec certificate RSA key size"},
		{name: "unsupported ECDSA curve", algorithm: "ECDSA", ecdsaCurve: "P224", wantErr: "unsupported IPsec certificate ECDSA curve"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseCertificateKeyProfile(tt.algorithm, tt.rsaKeySize, tt.ecdsaCurve)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestNewPrivateKeyProfiles(t *testing.T) {
	for _, profile := range []certificateKeyProfile{
		certificateKeyProfileRSA2048,
		certificateKeyProfileRSA3072,
		certificateKeyProfileRSA4096,
		certificateKeyProfileECDSAP256,
		certificateKeyProfileECDSAP384,
		certificateKeyProfileECDSAP521,
	} {
		t.Run(string(profile), func(t *testing.T) {
			keyPEM, err := newPrivateKeyWithProfile(profile)
			require.NoError(t, err)
			key, err := privateKey(keyPEM)
			require.NoError(t, err)
			actual, ok := certificateKeyProfileFor(key.Public())
			require.True(t, ok)
			require.Equal(t, profile, actual)
		})
	}
}

func TestECDSAIdentityAndCSR(t *testing.T) {
	keyPEM, err := newPrivateKeyWithProfile(certificateKeyProfileECDSAP384)
	require.NoError(t, err)
	csrPEM, err := newCSR(keyPEM, "chassis-a")
	require.NoError(t, err)
	block, _ := pem.Decode(csrPEM)
	require.NotNil(t, block)
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	require.NoError(t, err)
	require.NoError(t, ValidateRequestProfile(csr, "chassis-a"))

	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	trust := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: csr.Subject, DNSNames: csr.DNSNames, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, csr.PublicKey, caKey)
	require.NoError(t, err)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	_, err = validateIdentity(cert, keyPEM, trust, "chassis-a", now)
	require.NoError(t, err)
}

func TestReceiptSignaturesSupportECDSA(t *testing.T) {
	keyPEM, err := newPrivateKeyWithProfile(certificateKeyProfileECDSAP256)
	require.NoError(t, err)
	key, err := privateKey(keyPEM)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("receipt"))
	signature, err := signSignature(key, hash[:])
	require.NoError(t, err)
	require.NoError(t, verifySignature(key.Public(), hash[:], signature))
	signature[0] ^= 1
	require.Error(t, verifySignature(key.Public(), hash[:], signature))
}

func testIdentity(t *testing.T, chassis string) (cert, key, trust []byte) {
	t.Helper()
	key, err := newPrivateKey()
	require.NoError(t, err)
	parsed, err := privateKey(key)
	require.NoError(t, err)
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	trust = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	ca, err = x509.ParseCertificate(der)
	require.NoError(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: chassis}, DNSNames: []string{chassis}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), BasicConstraintsValid: true}
	der, err = x509.CreateCertificate(rand.Reader, leaf, ca, parsed.Public(), caKey)
	require.NoError(t, err)
	cert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return cert, key, trust
}

func TestValidateIdentityBeforeActivation(t *testing.T) {
	cert, key, trust := testIdentity(t, "chassis-a")
	_, err := validateIdentity(cert, key, trust, "chassis-a", time.Now())
	require.NoError(t, err)
	_, err = validateIdentity(cert, key, trust, "chassis-b", time.Now())
	require.ErrorContains(t, err, "chassis identity")
	otherKey, err := newPrivateKey()
	require.NoError(t, err)
	_, err = validateIdentity(cert, otherKey, trust, "chassis-a", time.Now())
	require.ErrorContains(t, err, "does not match the private key")
	_, err = validateIdentity(cert, key, trust, "chassis-a", time.Now().Add(2*time.Hour))
	require.Error(t, err)
	_, _, otherTrust := testIdentity(t, "chassis-a")
	_, err = validateIdentity(cert, key, otherTrust, "chassis-a", time.Now())
	require.Error(t, err)
}

func TestCertificateRejectsAdditionalIdentityAndWrongUsages(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	now := time.Now()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &key.PublicKey, key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	san, err := asn1.Marshal([]asn1.RawValue{
		{Class: asn1.ClassContextSpecific, Tag: 2, Bytes: []byte("chassis-a")},
		{Class: asn1.ClassContextSpecific, Tag: 8, Bytes: []byte("unparsed-identity")},
	})
	require.NoError(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "chassis-a"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(30 * time.Minute), ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 17}, Value: san}}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	require.NoError(t, err)
	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	require.Equal(t, []string{"chassis-a"}, parsed.DNSNames, "the extra identity is invisible in x509 DNSNames")
	_, err = ValidateCertificate(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), &key.PublicKey, "chassis-a", now)
	require.ErrorContains(t, err, "exactly one chassis DNS name")
	leaf.ExtraExtensions = nil
	leaf.DNSNames = []string{"chassis-a"}
	leaf.KeyUsage = x509.KeyUsageDigitalSignature
	leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err = x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, key)
	require.NoError(t, err)
	_, err = ValidateCertificate(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), &key.PublicKey, "chassis-a", now)
	require.ErrorContains(t, err, "non-IPsec extended key usage")
}

func TestTrustRejectsPartialAndEmptyBundles(t *testing.T) {
	_, _, trust := testIdentity(t, "chassis")
	for _, invalid := range [][]byte{nil, []byte("invalid"), append(append([]byte{}, trust...), []byte("invalid tail")...), append(append([]byte{}, trust...), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("invalid DER")})...)} {
		_, err := Certificates(invalid)
		require.Error(t, err)
	}
	_, err := Certificates(append([]byte("discarded prefix\n"), trust...))
	require.Error(t, err)
}

func TestLegacyIdentityIsImportedWithoutReissuing(t *testing.T) {
	cert, key, trust := testIdentity(t, "chassis")
	s := store{dir: t.TempDir()}
	keyPath := filepath.Join(s.dir, "ipsec-privkey-123.pem")
	certPath := filepath.Join(s.dir, "ipsec-cert-123.pem")
	require.NoError(t, os.WriteFile(keyPath, key, 0o600))
	require.NoError(t, os.WriteFile(certPath, cert, 0o600))
	paths := map[string]string{"private_key": keyPath, "certificate": certPath}
	require.NoError(t, s.importLegacy("node-uid", "chassis", trust, paths))
	g, err := s.load("pending")
	require.NoError(t, err)
	require.NotNil(t, g)
	imported, err := s.read(g, "private-key")
	require.NoError(t, err)
	require.Equal(t, key, imported)
	imported, err = s.read(g, "certificate")
	require.NoError(t, err)
	require.Equal(t, cert, imported)
	require.FileExists(t, keyPath)
	require.FileExists(t, certPath)
	require.NoError(t, s.importLegacy("node-uid", "chassis", trust, paths))

	outside := store{dir: t.TempDir()}
	require.ErrorContains(t, outside.importLegacy("node-uid", "chassis", trust, paths), "outside the legacy key layout")
}

func TestStoreRejectsSymlinks(t *testing.T) {
	for _, entry := range []string{"owner.lock", "current.json", "generations"} {
		t.Run(entry, func(t *testing.T) {
			s := store{dir: t.TempDir()}
			target := filepath.Join(t.TempDir(), "target")
			require.NoError(t, os.WriteFile(target, []byte("unrelated data"), 0o600))
			require.NoError(t, os.Symlink(target, filepath.Join(s.dir, entry)))
			switch entry {
			case "owner.lock":
				_, err := s.lock()
				require.Error(t, err)
			case "current.json":
				_, err := s.load("current")
				require.Error(t, err)
			case "generations":
				_, _, err := s.pending("uid", "chassis", defaultCertificateKeyProfile)
				require.Error(t, err)
			}
			data, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "unrelated data", string(data))
		})
	}
}

func TestPendingSurvivesRestartAndNodeRecreation(t *testing.T) {
	dir := t.TempDir()
	s := store{dir: dir}
	lock, err := s.lock()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lock.Close()) })
	_, err = s.lock()
	require.ErrorContains(t, err, "another IPsec owner")
	g, key, err := s.pending("node-uid-a", "chassis", defaultCertificateKeyProfile)
	require.NoError(t, err)
	restarted := store{dir: dir}
	g2, key2, err := restarted.pending("node-uid-a", "chassis", defaultCertificateKeyProfile)
	require.NoError(t, err)
	require.Equal(t, g, g2)
	require.Equal(t, key, key2)
	g3, key3, err := restarted.pending("node-uid-b", "chassis", defaultCertificateKeyProfile)
	require.NoError(t, err)
	require.NotEqual(t, g.ID, g3.ID)
	require.NotEqual(t, key, key3)
	info, err := os.Stat(s.path(g, "private-key"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.NoError(t, os.WriteFile(filepath.Join(dir, "current.json"), []byte(`{"id":"../../outside"}`), 0o600))
	_, err = s.load("current")
	require.Error(t, err)
}

func TestPendingReplacesKeyWhenProfileChanges(t *testing.T) {
	dir := t.TempDir()
	s := store{dir: dir}
	first, firstKey, err := s.pending("node-uid", "chassis", certificateKeyProfileRSA2048)
	require.NoError(t, err)
	firstSigner, err := privateKey(firstKey)
	require.NoError(t, err)
	require.NoError(t, validatePublicKey(firstSigner.Public()))

	second, secondKey, err := s.pending("node-uid", "chassis", certificateKeyProfileECDSAP384)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
	secondSigner, err := privateKey(secondKey)
	require.NoError(t, err)
	profile, ok := certificateKeyProfileFor(secondSigner.Public())
	require.True(t, ok)
	require.Equal(t, certificateKeyProfileECDSAP384, profile)

	restarted := store{dir: dir}
	reused, reusedKey, err := restarted.pending("node-uid", "chassis", certificateKeyProfileECDSAP384)
	require.NoError(t, err)
	require.Equal(t, second, reused)
	require.Equal(t, secondKey, reusedKey)
}

func TestKeyMatchesCertificateKeyProfile(t *testing.T) {
	rsaKey, err := newPrivateKeyWithProfile(certificateKeyProfileRSA2048)
	require.NoError(t, err)
	ecdsaKey, err := newPrivateKeyWithProfile(certificateKeyProfileECDSAP256)
	require.NoError(t, err)

	require.True(t, keyMatchesCertificateKeyProfile(rsaKey, certificateKeyProfileRSA2048))
	require.False(t, keyMatchesCertificateKeyProfile(rsaKey, certificateKeyProfileECDSAP256))
	require.True(t, keyMatchesCertificateKeyProfile(ecdsaKey, certificateKeyProfileECDSAP256))
	require.False(t, keyMatchesCertificateKeyProfile(ecdsaKey, certificateKeyProfileRSA2048))
}

func TestCSRUsesThePersistedPrivateKeyAndSingleIdentity(t *testing.T) {
	key, err := newPrivateKey()
	require.NoError(t, err)
	csr, err := newCSR(key, "chassis-a")
	require.NoError(t, err)
	block, _ := pem.Decode(csr)
	parsed, err := x509.ParseCertificateRequest(block.Bytes)
	require.NoError(t, err)
	require.NoError(t, parsed.CheckSignature())
	require.Equal(t, "chassis-a", parsed.Subject.CommonName)
	require.Equal(t, []string{"chassis-a"}, parsed.DNSNames)
	parsedKey, err := privateKey(key)
	require.NoError(t, err)
	require.True(t, equalPublicKeys(parsed.PublicKey, parsedKey.Public()))
	csr2, err := newCSR(key, "chassis-a")
	require.NoError(t, err)
	require.Equal(t, requestName("uid-a", csr), requestName("uid-a", csr2))
	require.NotEqual(t, requestName("uid-a", csr), requestName("uid-b", csr))
}

func TestCertManagerGeneratedCA(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("requires OpenSSL")
	}
	directory := t.TempDir()
	script := "../../dist/images/generate-ipsec-ca.sh"
	require.NoError(t, exec.CommandContext(t.Context(), "bash", script, directory).Run())
	trust, err := os.ReadFile(filepath.Join(directory, "ipsec-cacert.pem"))
	require.NoError(t, err)
	authorities, err := Certificates(trust)
	require.NoError(t, err)
	require.Len(t, authorities, 1)
	authority := authorities[0]
	require.True(t, authority.IsCA && authority.BasicConstraintsValid)
	require.Equal(t, x509.KeyUsageCertSign|x509.KeyUsageCRLSign, authority.KeyUsage)
	keyPEM, err := os.ReadFile(filepath.Join(directory, "ipsec-cakey.pem"))
	require.NoError(t, err)
	authorityKey, err := privateKey(keyPEM)
	require.NoError(t, err)
	require.True(t, equalPublicKeys(authority.PublicKey, authorityKey.Public()))
	info, err := os.Stat(filepath.Join(directory, "ipsec-cakey.pem"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	require.Error(t, exec.CommandContext(t.Context(), "bash", script, directory).Run(), "fixture generation must not replace an existing CA")
	retained, err := os.ReadFile(filepath.Join(directory, "ipsec-cacert.pem"))
	require.NoError(t, err)
	require.Equal(t, trust, retained)
	nodeKeyPEM, err := newPrivateKey()
	require.NoError(t, err)
	nodeKey, err := privateKey(nodeKeyPEM)
	require.NoError(t, err)
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "chassis"}, DNSNames: []string{"chassis"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageIPSECTunnel}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, authority, nodeKey.Public(), authorityKey)
	require.NoError(t, err)
	_, err = ValidateCertificate(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), trust, nodeKey.Public(), "chassis", now)
	require.NoError(t, err, "the external issuer's CA must satisfy the same strict node identity profile")
}
