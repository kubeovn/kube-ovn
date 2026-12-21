package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestVerifyKubeOVNTLSServer(t *testing.T) {
	t.Parallel()

	caCert, caKey := newTestCertificateAuthority(t)
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(caCert)

	tests := []struct {
		name       string
		issueCert  func(*testing.T) []*x509.Certificate
		errMessage string
	}{
		{
			name: "SAN identity",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.Subject.CommonName = "legacy-name-is-ignored-with-san"
					template.DNSNames = []string{util.KubeOVNTLSCommonName}
				})
				return []*x509.Certificate{cert}
			},
		},
		{
			name: "legacy common name without SAN",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.DNSNames = nil
				})
				return []*x509.Certificate{cert}
			},
		},
		{
			name: "wrong SAN does not fall back to common name",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.DNSNames = []string{"other"}
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "not ovn",
		},
		{
			name: "IP SAN does not match DNS identity",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.DNSNames = nil
					template.IPAddresses = []net.IP{net.ParseIP("192.0.2.1")}
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "certificate is not valid for any names, but wanted to match ovn",
		},
		{
			name: "wrong common name without SAN",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.Subject.CommonName = "other"
					template.DNSNames = nil
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "does not match",
		},
		{
			name: "suffixed identity from a non-legacy issuer",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.DNSNames = []string{"ovn id:not-legacy"}
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "not ovn",
		},
		{
			name:       "missing peer certificate",
			issueCert:  func(*testing.T) []*x509.Certificate { return nil },
			errMessage: "did not provide a certificate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertKubeOVNTLSVerification(t, tt.issueCert(t), rootCAs, tt.errMessage)
		})
	}
}

func TestVerifyKubeOVNTLSServerEKUs(t *testing.T) {
	t.Parallel()

	caCert, caKey := newTestCertificateAuthority(t)
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(caCert)

	tests := []struct {
		name       string
		eku        []x509.ExtKeyUsage
		errMessage string
	}{
		{name: "client-only EKU", eku: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, errMessage: "does not permit server authentication"},
		{name: "missing EKU", errMessage: "does not permit server authentication"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
				template.ExtKeyUsage = tt.eku
			})
			assertKubeOVNTLSVerification(t, []*x509.Certificate{cert}, rootCAs, tt.errMessage)
		})
	}
}

func TestVerifyKubeOVNTLSServerTrust(t *testing.T) {
	t.Parallel()

	caCert, caKey := newTestCertificateAuthority(t)
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(caCert)

	tests := []struct {
		name      string
		issueCert func(*testing.T) []*x509.Certificate
	}{
		{
			name: "untrusted CA",
			issueCert: func(t *testing.T) []*x509.Certificate {
				otherCA, otherKey := newTestCertificateAuthority(t)
				cert, _ := newTestServerCertificate(t, otherCA, otherKey, nil)
				return []*x509.Certificate{cert}
			},
		},
		{
			name: "expired certificate",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.NotBefore = time.Now().Add(-2 * time.Hour)
					template.NotAfter = time.Now().Add(-time.Hour)
				})
				return []*x509.Certificate{cert}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertKubeOVNTLSVerification(t, tt.issueCert(t), rootCAs, "failed to verify OVN DB server certificate")
		})
	}
}

func TestVerifyKubeOVNTLSServerLegacyOVSPKI(t *testing.T) {
	t.Parallel()

	caCert, caKey := newTestCertificateAuthorityWithSubject(t, pkix.Name{
		CommonName:         "OVS switchca CA Certificate (test)",
		Organization:       []string{"Open vSwitch"},
		OrganizationalUnit: []string{"switchca"},
	})
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(caCert)

	tests := []struct {
		name       string
		issueCert  func(*testing.T) []*x509.Certificate
		errMessage string
	}{
		{
			name: "suffixed SAN identity without EKU",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.Subject.CommonName = "ovn id:test"
					template.DNSNames = []string{"ovn id:test"}
					template.ExtKeyUsage = nil
				})
				return []*x509.Certificate{cert}
			},
		},
		{
			name: "suffixed common name without SAN or EKU",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.Subject.CommonName = "ovn id:test"
					template.DNSNames = nil
					template.ExtKeyUsage = nil
				})
				return []*x509.Certificate{cert}
			},
		},
		{
			name: "explicit incompatible EKU",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.Subject.CommonName = "ovn id:test"
					template.DNSNames = []string{"ovn id:test"}
					template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "does not permit server authentication",
		},
		{
			name: "wrong SAN does not fall back to legacy common name",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.Subject.CommonName = "ovn id:test"
					template.DNSNames = []string{"other"}
					template.ExtKeyUsage = nil
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "not ovn",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertKubeOVNTLSVerification(t, tt.issueCert(t), rootCAs, tt.errMessage)
		})
	}
}

func TestVerifyKubeOVNTLSServerNonDNSSAN(t *testing.T) {
	t.Parallel()

	caCert, caKey := newTestCertificateAuthority(t)
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(caCert)
	cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
		template.DNSNames = nil
		template.ExtraExtensions = []pkix.Extension{newDirectoryNameSANExtension(t)}
	})

	require.Empty(t, cert.DNSNames)
	require.True(t, certificateHasSAN(cert))
	err := verifyKubeOVNTLSServer([]*x509.Certificate{cert}, rootCAs, util.KubeOVNTLSCommonName)
	require.ErrorContains(t, err, "certificate is not valid for any names, but wanted to match ovn")
}

func TestKubeOVNTLSConfigVerifiesHandshake(t *testing.T) {
	t.Parallel()

	caCert, caKey := newTestCertificateAuthority(t)
	caPath := writeTestCACertificate(t, caCert)

	tests := []struct {
		name       string
		dnsNames   []string
		errMessage string
	}{
		{name: "trusted server", dnsNames: []string{util.KubeOVNTLSCommonName}},
		{name: "wrong server identity", dnsNames: []string{"other"}, errMessage: "not ovn"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serverCert, serverKey := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
				template.DNSNames = tt.dnsNames
			})
			clientConfig, err := newVerifiedKubeOVNTLSConfig(caPath)
			require.NoError(t, err)
			err = dialTestTLSServer(t, clientConfig, serverCert, serverKey)
			if tt.errMessage == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.errMessage)
			}
		})
	}
}

func TestKubeOVNTLSConfigReloadsCA(t *testing.T) {
	t.Parallel()

	firstCA, firstKey := newTestCertificateAuthority(t)
	secondCA, secondKey := newTestCertificateAuthority(t)
	caPath := writeTestCACertificate(t, firstCA)
	clientConfig, err := newVerifiedKubeOVNTLSConfig(caPath)
	require.NoError(t, err)

	firstCert, firstServerKey := newTestServerCertificate(t, firstCA, firstKey, nil)
	require.NoError(t, dialTestTLSServer(t, clientConfig, firstCert, firstServerKey))

	writeTestCACertificateAt(t, caPath, secondCA)
	secondCert, secondServerKey := newTestServerCertificate(t, secondCA, secondKey, nil)
	require.NoError(t, dialTestTLSServer(t, clientConfig, secondCert, secondServerKey))
	require.ErrorContains(t, dialTestTLSServer(t, clientConfig, firstCert, firstServerKey), "failed to verify OVN DB server certificate")
}

func assertKubeOVNTLSVerification(t *testing.T, certs []*x509.Certificate, roots *x509.CertPool, errMessage string) {
	t.Helper()

	err := verifyKubeOVNTLSServer(certs, roots, util.KubeOVNTLSCommonName)
	if errMessage == "" {
		require.NoError(t, err)
		return
	}
	require.ErrorContains(t, err, errMessage)
}

func dialTestTLSServer(t *testing.T, clientConfig *tls.Config, cert *x509.Certificate, key *ecdsa.PrivateKey) error {
	t.Helper()

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion: tls.VersionTLS13,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{cert.Raw},
			PrivateKey:  key,
		}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			_ = conn.(*tls.Conn).Handshake()
			_ = conn.Close()
		}
	}()

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", listener.Addr().String(), clientConfig)
	if err == nil {
		_ = conn.Close()
	}
	<-serverDone
	return err
}

func newDirectoryNameSANExtension(t *testing.T) pkix.Extension {
	t.Helper()

	value, err := asn1.Marshal([]asn1.RawValue{{
		Class:      asn1.ClassContextSpecific,
		Tag:        4,
		IsCompound: true,
		Bytes:      []byte{0x30, 0x00},
	}})
	require.NoError(t, err)
	return pkix.Extension{Id: asn1.ObjectIdentifier{2, 5, 29, 17}, Value: value}
}

func writeTestCACertificate(t *testing.T, cert *x509.Certificate) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "cacert")
	writeTestCACertificateAt(t, path, cert)
	return path
}

func writeTestCACertificateAt(t *testing.T, path string, cert *x509.Certificate) {
	t.Helper()

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	require.NoError(t, os.WriteFile(path, caPEM, 0o600))
}

func newTestCertificateAuthority(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	return newTestCertificateAuthorityWithSubject(t, pkix.Name{CommonName: "test-ca"})
}

func newTestCertificateAuthorityWithSubject(t *testing.T, subject pkix.Name) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               subject,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

func newTestServerCertificate(
	t *testing.T,
	caCert *x509.Certificate,
	caKey *ecdsa.PrivateKey,
	update func(*x509.Certificate),
) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: util.KubeOVNTLSCommonName},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              []string{util.KubeOVNTLSCommonName},
		BasicConstraintsValid: true,
	}
	if update != nil {
		update(template)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}
