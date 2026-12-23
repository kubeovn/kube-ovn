package util

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"
)

const (
	kubeOVNTLSOrganization = "kube-ovn"

	// KubeOVNTLSCommonName is the OVN database certificate identity. New
	// certificates carry it as a DNS SAN; the common name is retained for
	// compatibility with existing certificates that have no SAN.
	KubeOVNTLSCommonName = "ovn"
)

// KubeOVNTLSServiceDNSNames returns the stable service identities for Kube-OVN
// metrics, OVN database services, and their in-cluster DNS names. The short
// names retain compatibility with clients that run in the same namespace.
func KubeOVNTLSServiceDNSNames(namespace, clusterDomain string) []string {
	if clusterDomain == "" {
		clusterDomain = "cluster.local"
	}
	services := []string{
		"ovn-central",
		"ovn-nb",
		"ovn-sb",
		"ovn-northd",
		"kube-ovn-controller",
		"kube-ovn-monitor",
		"kube-ovn-cni",
		"kube-ovn-pinger",
	}
	names := make([]string, 0, 1+len(services)*4)
	seen := map[string]struct{}{KubeOVNTLSCommonName: {}}
	names = append(names, KubeOVNTLSCommonName)
	addName := func(name string) {
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, service := range services {
		addName(service)
		if namespace == "" {
			continue
		}
		qualified := service + "." + namespace
		addName(qualified)
		addName(qualified + ".svc")
		addName(qualified + ".svc." + clusterDomain)
	}
	return names
}

// GenerateKubeOVNTLSSecretData returns the legacy cacert/cert/key Secret data
// used by OVN components.
func GenerateKubeOVNTLSSecretData(now time.Time, caDuration, certDuration time.Duration, commonName string, dnsNames ...string) (map[string][]byte, error) {
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate kube-ovn-tls CA key: %w", err)
	}
	caSerial, err := newCertificateSerialNumber()
	if err != nil {
		return nil, err
	}
	caTemplate := &x509.Certificate{
		SerialNumber: caSerial,
		Subject: pkix.Name{
			CommonName:   commonName + "-ca",
			Organization: []string{kubeOVNTLSOrganization},
		},
		NotBefore:             now.Add(-time.Second),
		NotAfter:              now.Add(caDuration),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caCert, err := createCertificate(caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create kube-ovn-tls CA certificate: %w", err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generate kube-ovn-tls key: %w", err)
	}
	serial, err := newCertificateSerialNumber()
	if err != nil {
		return nil, err
	}
	sanNames := make([]string, 0, 1+len(dnsNames))
	seen := map[string]struct{}{}
	for _, name := range append([]string{commonName}, dnsNames...) {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		sanNames = append(sanNames, name)
	}

	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{kubeOVNTLSOrganization},
		},
		NotBefore:             now.Add(-time.Second),
		NotAfter:              now.Add(certDuration),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:              sanNames,
		BasicConstraintsValid: true,
	}
	cert, err := createCertificate(template, caCert, &key.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create kube-ovn-tls certificate: %w", err)
	}

	caCertPEM, err := encodeCertificates(caCert)
	if err != nil {
		return nil, fmt.Errorf("encode kube-ovn-tls CA certificate: %w", err)
	}
	certPEM, err := encodeCertificates(cert)
	if err != nil {
		return nil, fmt.Errorf("encode kube-ovn-tls certificate: %w", err)
	}

	return map[string][]byte{
		"cacert": caCertPEM,
		"cert":   certPEM,
		"key":    encodeRSAPrivateKeyPEM(key),
	}, nil
}

func newCertificateSerialNumber() (*big.Int, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	return serial, nil
}

func createCertificate(template, issuer *x509.Certificate, publicKey, issuerKey any) (*x509.Certificate, error) {
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, publicKey, issuerKey)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse generated certificate: %w", err)
	}
	return cert, nil
}

func encodeCertificates(certs ...*x509.Certificate) ([]byte, error) {
	b := bytes.Buffer{}
	for _, cert := range certs {
		if err := pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

func encodeRSAPrivateKeyPEM(key *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}
