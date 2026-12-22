package ipsec

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

type certificateKeyProfile string

const (
	certificateKeyProfileRSA2048   certificateKeyProfile = "RSA-2048"
	certificateKeyProfileRSA3072   certificateKeyProfile = "RSA-3072"
	certificateKeyProfileRSA4096   certificateKeyProfile = "RSA-4096"
	certificateKeyProfileECDSAP256 certificateKeyProfile = "ECDSA-P-256"
	certificateKeyProfileECDSAP384 certificateKeyProfile = "ECDSA-P-384"
	certificateKeyProfileECDSAP521 certificateKeyProfile = "ECDSA-P-521"
	defaultCertificateKeyProfile                         = certificateKeyProfileRSA2048
)

func parseCertificateKeyProfile(algorithm string, rsaKeySize int, ecdsaCurve string) (certificateKeyProfile, error) {
	if algorithm == "" {
		algorithm = "RSA"
	}
	if rsaKeySize == 0 {
		rsaKeySize = 2048
	}
	if ecdsaCurve == "" {
		ecdsaCurve = "P-256"
	}

	switch strings.ToUpper(strings.TrimSpace(algorithm)) {
	case "RSA":
		switch rsaKeySize {
		case 2048:
			return certificateKeyProfileRSA2048, nil
		case 3072:
			return certificateKeyProfileRSA3072, nil
		case 4096:
			return certificateKeyProfileRSA4096, nil
		default:
			return "", fmt.Errorf("unsupported IPsec certificate RSA key size %d; supported sizes are 2048, 3072 and 4096", rsaKeySize)
		}
	case "ECDSA":
		switch strings.ToUpper(strings.TrimSpace(ecdsaCurve)) {
		case "P-256", "P256":
			return certificateKeyProfileECDSAP256, nil
		case "P-384", "P384":
			return certificateKeyProfileECDSAP384, nil
		case "P-521", "P521":
			return certificateKeyProfileECDSAP521, nil
		default:
			return "", fmt.Errorf("unsupported IPsec certificate ECDSA curve %q; supported curves are P-256, P-384 and P-521", ecdsaCurve)
		}
	default:
		return "", fmt.Errorf("unsupported IPsec certificate key algorithm %q; supported algorithms are RSA and ECDSA", algorithm)
	}
}

// Certificates parses the entire bundle. Invalid blocks must not silently
// replace an already working trust configuration with a partial bundle.
func Certificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for len(bytes.TrimSpace(data)) != 0 {
		data = bytes.TrimSpace(data)
		if !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New("unexpected data in certificate PEM bundle")
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("invalid certificate PEM bundle")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse certificate: %w", err)
		}
		certs = append(certs, cert)
		data = rest
	}
	if len(certs) == 0 {
		return nil, errors.New("empty certificate bundle")
	}
	return certs, nil
}

func privateKey(data []byte) (crypto.Signer, error) {
	data = bytes.TrimSpace(data)
	if !bytes.HasPrefix(data, []byte("-----BEGIN RSA PRIVATE KEY-----")) && !bytes.HasPrefix(data, []byte("-----BEGIN PRIVATE KEY-----")) {
		return nil, errors.New("unexpected data in private key PEM")
	}
	block, rest := pem.Decode(data)
	if block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("invalid private key PEM")
	}
	var key crypto.Signer
	switch block.Type {
	case "RSA PRIVATE KEY":
		parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		key = parsed
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		switch parsedKey := parsed.(type) {
		case *rsa.PrivateKey:
			key = parsedKey
		case *ecdsa.PrivateKey:
			key = parsedKey
		default:
			return nil, errors.New("IPsec requires an RSA or ECDSA private key")
		}
	default:
		return nil, errors.New("unsupported private key format")
	}
	if rsaKey, ok := key.(*rsa.PrivateKey); ok {
		if err := rsaKey.Validate(); err != nil {
			return nil, err
		}
	}
	if err := validatePublicKey(key.Public()); err != nil {
		return nil, err
	}
	return key, nil
}

func newPrivateKey() ([]byte, error) {
	return newPrivateKeyWithProfile(defaultCertificateKeyProfile)
}

func newPrivateKeyWithProfile(profile certificateKeyProfile) ([]byte, error) {
	var key crypto.Signer
	var err error
	switch profile {
	case certificateKeyProfileRSA2048:
		key, err = rsa.GenerateKey(rand.Reader, 2048)
	case certificateKeyProfileRSA3072:
		key, err = rsa.GenerateKey(rand.Reader, 3072)
	case certificateKeyProfileRSA4096:
		key, err = rsa.GenerateKey(rand.Reader, 4096)
	case certificateKeyProfileECDSAP256:
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case certificateKeyProfileECDSAP384:
		key, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	case certificateKeyProfileECDSAP521:
		key, err = ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	default:
		return nil, fmt.Errorf("unsupported IPsec certificate key profile %q", profile)
	}
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func validatePublicKey(publicKey crypto.PublicKey) error {
	switch key := publicKey.(type) {
	case *rsa.PublicKey:
		if key.N.BitLen() < 2048 {
			return errors.New("IPsec RSA key must be at least 2048 bits")
		}
	case *ecdsa.PublicKey:
		if _, ok := ecdsaCurveName(key); !ok {
			return errors.New("IPsec ECDSA key must use P-256, P-384 or P-521")
		}
	default:
		return errors.New("IPsec requires an RSA or ECDSA public key")
	}
	return nil
}

func ecdsaCurveName(key *ecdsa.PublicKey) (string, bool) {
	switch key.Curve.Params().Name {
	case elliptic.P256().Params().Name:
		return "P-256", true
	case elliptic.P384().Params().Name:
		return "P-384", true
	case elliptic.P521().Params().Name:
		return "P-521", true
	default:
		return "", false
	}
}

func certificateKeyProfileFor(publicKey crypto.PublicKey) (certificateKeyProfile, bool) {
	switch key := publicKey.(type) {
	case *rsa.PublicKey:
		switch key.N.BitLen() {
		case 2048:
			return certificateKeyProfileRSA2048, true
		case 3072:
			return certificateKeyProfileRSA3072, true
		case 4096:
			return certificateKeyProfileRSA4096, true
		default:
			return "", false
		}
	case *ecdsa.PublicKey:
		curve, ok := ecdsaCurveName(key)
		if !ok {
			return "", false
		}
		return certificateKeyProfile("ECDSA-" + curve), true
	default:
		return "", false
	}
}

func keyMatchesCertificateKeyProfile(keyPEM []byte, expected certificateKeyProfile) bool {
	key, err := privateKey(keyPEM)
	if err != nil {
		return false
	}
	profile, ok := certificateKeyProfileFor(key.Public())
	return ok && profile == expected
}

func newCSR(keyPEM []byte, chassis string) ([]byte, error) {
	key, err := privateKey(keyPEM)
	if err != nil {
		return nil, err
	}
	template := &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: chassis, Country: []string{"CN"}, Organization: []string{"kubeovn"}, OrganizationalUnit: []string{"kube-ovn"}},
		DNSNames: []string{chassis},
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

func validateIdentity(certPEM, keyPEM, trustPEM []byte, chassis string, now time.Time) (*x509.Certificate, error) {
	key, err := privateKey(keyPEM)
	if err != nil {
		return nil, err
	}
	return ValidateCertificate(certPEM, trustPEM, key.Public(), chassis, now)
}

// ValidateCertificate checks an issuer result before the controller publishes
// it or the node activates it. The controller never needs a node private key.
func ValidateCertificate(certPEM, trustPEM []byte, publicKey crypto.PublicKey, chassis string, now time.Time) (*x509.Certificate, error) {
	certs, err := Certificates(certPEM)
	if err != nil {
		return nil, err
	}
	leaf := certs[0]
	if publicKey == nil || !equalPublicKeys(leaf.PublicKey, publicKey) {
		return nil, errors.New("certificate does not match the private key")
	}
	if leaf.IsCA || leaf.Subject.CommonName != chassis || !slices.Equal(leaf.DNSNames, []string{chassis}) || len(leaf.IPAddresses)+len(leaf.URIs)+len(leaf.EmailAddresses) != 0 {
		return nil, errors.New("certificate does not match the IPsec chassis identity")
	}
	if err := validateChassisNames(leaf.Subject, leaf.Extensions, chassis); err != nil {
		return nil, err
	}
	if leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return nil, errors.New("IPsec certificate does not allow digital signatures")
	}
	if leaf.KeyUsage&(x509.KeyUsageCertSign|x509.KeyUsageCRLSign) != 0 {
		return nil, errors.New("IPsec leaf certificate must not allow CA signing")
	}
	for _, usage := range leaf.ExtKeyUsage {
		if usage != x509.ExtKeyUsageIPSECTunnel {
			return nil, errors.New("certificate has a non-IPsec extended key usage")
		}
	}
	for _, usage := range leaf.UnknownExtKeyUsage {
		if usage.String() != "1.3.6.1.5.5.7.3.17" && usage.String() != "1.3.6.1.5.5.8.2.2" {
			return nil, errors.New("certificate has an unsupported extended key usage")
		}
	}
	trust, err := Certificates(trustPEM)
	if err != nil {
		return nil, err
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	for _, ca := range trust {
		if !ca.IsCA || ca.KeyUsage&x509.KeyUsageCertSign == 0 {
			return nil, errors.New("trust bundle contains a non-CA certificate")
		}
		roots.AddCert(ca)
	}
	for _, cert := range certs[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return nil, fmt.Errorf("verify IPsec identity: %w", err)
	}
	return leaf, nil
}

func equalPublicKeys(left, right crypto.PublicKey) bool {
	leftDER, leftErr := x509.MarshalPKIXPublicKey(left)
	rightDER, rightErr := x509.MarshalPKIXPublicKey(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftDER, rightDER)
}

// ValidateRequestProfile is shared by both signing backends. Go's parsed SAN
// fields alone cannot reject unsupported GeneralName types in the raw CSR.
func ValidateRequestProfile(req *x509.CertificateRequest, chassis string) error {
	if err := req.CheckSignature(); err != nil {
		return err
	}
	if chassis == "" || req.Subject.CommonName != chassis || !slices.Equal(req.DNSNames, []string{chassis}) || len(req.IPAddresses)+len(req.URIs)+len(req.EmailAddresses) != 0 {
		return errors.New("IPsec CSR must request only its bound node chassis")
	}
	if err := validatePublicKey(req.PublicKey); err != nil {
		return fmt.Errorf("invalid IPsec CSR public key: %w", err)
	}
	for _, ext := range req.Extensions {
		if ext.Id.String() != "2.5.29.17" {
			return errors.New("unexpected IPsec CSR extension")
		}
	}
	return validateChassisNames(req.Subject, req.Extensions, chassis)
}

func validateChassisNames(subject pkix.Name, extensions []pkix.Extension, chassis string) error {
	cnCount := 0
	for _, name := range subject.Names {
		if name.Type.String() == "2.5.4.3" {
			cnCount++
		}
	}
	if cnCount > 1 {
		return errors.New("IPsec identity must not contain multiple common names")
	}
	sanCount := 0
	for _, ext := range extensions {
		if ext.Id.String() != "2.5.29.17" {
			continue
		}
		sanCount++
		var names []asn1.RawValue
		rest, err := asn1.Unmarshal(ext.Value, &names)
		if err != nil || len(rest) != 0 || len(names) != 1 || names[0].Class != asn1.ClassContextSpecific || names[0].Tag != 2 || names[0].IsCompound || string(names[0].Bytes) != chassis {
			return errors.New("IPsec SAN must contain exactly one chassis DNS name")
		}
	}
	if sanCount != 1 {
		return errors.New("IPsec identity must contain exactly one SAN extension")
	}
	return nil
}
