package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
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
			name: "untrusted CA",
			issueCert: func(t *testing.T) []*x509.Certificate {
				otherCA, otherKey := newTestCertificateAuthority(t)
				cert, _ := newTestServerCertificate(t, otherCA, otherKey, nil)
				return []*x509.Certificate{cert}
			},
			errMessage: "failed to verify OVN DB server certificate",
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
			errMessage: "failed to verify OVN DB server certificate",
		},
		{
			name: "client-only EKU",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "does not permit server authentication",
		},
		{
			name: "missing EKU",
			issueCert: func(t *testing.T) []*x509.Certificate {
				cert, _ := newTestServerCertificate(t, caCert, caKey, func(template *x509.Certificate) {
					template.ExtKeyUsage = nil
				})
				return []*x509.Certificate{cert}
			},
			errMessage: "does not permit server authentication",
		},
		{
			name:       "missing peer certificate",
			issueCert:  func(*testing.T) []*x509.Certificate { return nil },
			errMessage: "did not provide a certificate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyKubeOVNTLSServer(tt.issueCert(t), rootCAs, util.KubeOVNTLSCommonName)
			if tt.errMessage == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.errMessage)
		})
	}
}

func TestKubeOVNTLSConfigVerifiesHandshake(t *testing.T) {
	t.Parallel()

	caCert, caKey := newTestCertificateAuthority(t)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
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
			listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
				MinVersion: tls.VersionTLS13,
				Certificates: []tls.Certificate{{
					Certificate: [][]byte{serverCert.Raw},
					PrivateKey:  serverKey,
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

			clientConfig, err := newKubeOVNTLSConfigFromCA(caPEM)
			require.NoError(t, err)
			conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", listener.Addr().String(), clientConfig)
			if tt.errMessage == "" {
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			} else {
				require.ErrorContains(t, err, tt.errMessage)
			}
			<-serverDone
		})
	}
}

func newTestCertificateAuthority(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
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
