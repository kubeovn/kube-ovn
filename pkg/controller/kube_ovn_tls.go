package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	kubeOVNTLSSecretName              = "kube-ovn-tls" // #nosec G101 -- Kubernetes Secret resource name, not a credential.
	kubeOVNTLSDefaultRotationInterval = 365 * 24 * time.Hour
	kubeOVNTLSCADuration              = 10 * 365 * 24 * time.Hour
	kubeOVNTLSCertDuration            = 10 * 365 * 24 * time.Hour
	kubeOVNTLSStageReconcileInterval  = 30 * time.Second

	kubeOVNTLSCertHashAnnotation      = "kube-ovn.io/kube-ovn-tls-cert-hash"
	kubeOVNTLSRotationPhaseAnnotation = "kube-ovn.io/kube-ovn-tls-rotation-phase"
	kubeOVNTLSRotationAckAnnotation   = "kube-ovn.io/kube-ovn-tls-rotation-ack"
	kubeOVNTLSRotationReadyAnnotation = "kube-ovn.io/kube-ovn-tls-rotation-ready-at"

	kubeOVNTLSPhaseTrustPending = "trust-pending"
	kubeOVNTLSPhaseTrustLoaded  = "trust-loaded"
	kubeOVNTLSPhaseLeafLoaded   = "leaf-loaded"

	kubeOVNTLSNextCAKey   = "next-cacert"
	kubeOVNTLSNextCertKey = "next-cert"
	kubeOVNTLSNextKeyKey  = "next-key"
)

func (c *Controller) startKubeOVNTLSManager(ctx context.Context) {
	if os.Getenv(util.EnvSSLEnabled) != "true" {
		return
	}
	interval, err := kubeOVNTLSRotationInterval()
	if err != nil {
		klog.Errorf("failed to parse kube-ovn TLS rotation interval: %v", err)
		return
	}
	if interval <= 0 {
		return
	}
	go c.runKubeOVNTLSManager(ctx, interval, min(interval, kubeOVNTLSStageReconcileInterval))
}

func (c *Controller) runKubeOVNTLSManager(ctx context.Context, interval, stageInterval time.Duration) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	rotating := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			active, err := c.reconcileKubeOVNTLSAt(ctx, time.Now())
			if err != nil {
				klog.Errorf("failed to reconcile kube-ovn TLS secret: %v", err)
				rotating = rotating || active
			} else {
				rotating = active
			}
			delay := interval
			if rotating {
				delay = stageInterval
			}
			timer.Reset(delay)
		}
	}
}

func kubeOVNTLSRotationInterval() (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(util.EnvKubeOVNTLSRotationInterval))
	if value == "" {
		return kubeOVNTLSDefaultRotationInterval, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("parse %s=%q: %w", util.EnvKubeOVNTLSRotationInterval, value, err)
	}
	return interval, nil
}

func (c *Controller) reconcileKubeOVNTLSAt(ctx context.Context, now time.Time) (bool, error) {
	secret, err := c.config.KubeClient.CoreV1().Secrets(c.config.PodNamespace).Get(ctx, kubeOVNTLSSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		data, hash, genErr := generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration, c.config.PodNamespace)
		if genErr != nil {
			return false, genErr
		}
		secret = &corev1.Secret{
			Name:      kubeOVNTLSSecretName,
			Namespace: c.config.PodNamespace,
			Annotations: map[string]string{
				kubeOVNTLSCertHashAnnotation: hash,
			},
			Data: data,
		}
		if _, err = c.config.KubeClient.CoreV1().Secrets(c.config.PodNamespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}

	hash, err := kubeOVNTLSHash(secret.Data)
	if err != nil {
		return false, err
	}

	if secret.Annotations[kubeOVNTLSCertHashAnnotation] != hash {
		// An external replacement supersedes the staged material.
		clearKubeOVNTLSRotation(secret)
		return false, c.updateKubeOVNTLSSecret(ctx, secret)
	}

	if phase := secret.Annotations[kubeOVNTLSRotationPhaseAnnotation]; phase != "" {
		if len(secret.Data[kubeOVNTLSNextCAKey]) == 0 && len(secret.Data[kubeOVNTLSNextCertKey]) == 0 && len(secret.Data[kubeOVNTLSNextKeyKey]) == 0 {
			clearKubeOVNTLSRotation(secret)
			return false, c.updateKubeOVNTLSSecret(ctx, secret)
		}
		err = c.advanceKubeOVNTLSRotation(ctx, now, secret, phase, hash)
		return err != nil || secret.Annotations[kubeOVNTLSRotationPhaseAnnotation] != "", err
	}

	renew, err := kubeOVNTLSNeedsRenewal(now, secret.Data, c.config.PodNamespace)
	if err != nil {
		return false, err
	}
	if renew {
		data, _, genErr := generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration, c.config.PodNamespace)
		if genErr != nil {
			return false, genErr
		}
		secret.Data[kubeOVNTLSNextCAKey] = data["cacert"]
		secret.Data[kubeOVNTLSNextCertKey] = data["cert"]
		secret.Data[kubeOVNTLSNextKeyKey] = data["key"]
		err = c.advanceKubeOVNTLSRotation(ctx, now, secret, kubeOVNTLSPhaseTrustPending, hash)
		return err == nil, err
	}

	return false, nil
}

func (c *Controller) advanceKubeOVNTLSRotation(ctx context.Context, now time.Time, secret *corev1.Secret, phase, hash string) error {
	// A mounted Secret and a successful reload are separate events. Bind the
	// operator's confirmation to the phase and exact published material.
	if phase != kubeOVNTLSPhaseTrustPending && secret.Annotations[kubeOVNTLSRotationAckAnnotation] != phase+":"+hash {
		return nil
	}
	if err := validateStagedKubeOVNTLSData(now, secret.Data); err != nil {
		return err
	}
	if phase != kubeOVNTLSPhaseTrustPending && !bytes.Contains(secret.Data["cacert"], bytes.TrimSpace(secret.Data[kubeOVNTLSNextCAKey])) {
		return errors.New("staged kube-ovn TLS CA is missing from the active trust bundle")
	}

	switch phase {
	case kubeOVNTLSPhaseTrustPending:
		secret.Data["cacert"] = appendPEMCertificates(secret.Data["cacert"], secret.Data[kubeOVNTLSNextCAKey])
		setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationPhaseAnnotation, kubeOVNTLSPhaseTrustLoaded)
	case kubeOVNTLSPhaseTrustLoaded:
		secret.Data["cert"] = secret.Data[kubeOVNTLSNextCertKey]
		secret.Data["key"] = secret.Data[kubeOVNTLSNextKeyKey]
		setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationPhaseAnnotation, kubeOVNTLSPhaseLeafLoaded)
	case kubeOVNTLSPhaseLeafLoaded:
		if !bytes.Equal(secret.Data["cert"], secret.Data[kubeOVNTLSNextCertKey]) || !bytes.Equal(secret.Data["key"], secret.Data[kubeOVNTLSNextKeyKey]) {
			return errors.New("staged kube-ovn TLS key pair does not match the active key pair")
		}
		secret.Data["cacert"] = secret.Data[kubeOVNTLSNextCAKey]
		clearKubeOVNTLSRotation(secret)
	default:
		return fmt.Errorf("unsupported kube-ovn TLS rotation phase %q", phase)
	}
	delete(secret.Annotations, kubeOVNTLSRotationAckAnnotation)
	delete(secret.Annotations, kubeOVNTLSRotationReadyAnnotation)
	return c.updateKubeOVNTLSSecret(ctx, secret)
}

func clearKubeOVNTLSRotation(secret *corev1.Secret) {
	delete(secret.Data, kubeOVNTLSNextCAKey)
	delete(secret.Data, kubeOVNTLSNextCertKey)
	delete(secret.Data, kubeOVNTLSNextKeyKey)
	delete(secret.Annotations, kubeOVNTLSRotationPhaseAnnotation)
	delete(secret.Annotations, kubeOVNTLSRotationReadyAnnotation)
	delete(secret.Annotations, kubeOVNTLSRotationAckAnnotation)
}

func appendPEMCertificates(first, second []byte) []byte {
	bundle := bytes.TrimSpace(first)
	bundle = append(bundle, '\n')
	bundle = append(bundle, bytes.TrimSpace(second)...)
	bundle = append(bundle, '\n')
	return bundle
}

func validateStagedKubeOVNTLSData(now time.Time, data map[string][]byte) error {
	for _, key := range []string{kubeOVNTLSNextCAKey, kubeOVNTLSNextCertKey, kubeOVNTLSNextKeyKey} {
		if len(data[key]) == 0 {
			return fmt.Errorf("staged kube-ovn TLS data %s is missing", key)
		}
	}
	ca, err := decodeCertificate(data[kubeOVNTLSNextCAKey])
	if err != nil {
		return fmt.Errorf("parse staged kube-ovn TLS CA: %w", err)
	}
	if !ca.IsCA {
		return errors.New("staged kube-ovn TLS trust certificate is not a CA")
	}
	pair, err := tls.X509KeyPair(data[kubeOVNTLSNextCertKey], data[kubeOVNTLSNextKeyKey])
	if err != nil {
		return fmt.Errorf("parse staged kube-ovn TLS key pair: %w", err)
	}
	if err = pair.Leaf.CheckSignatureFrom(ca); err != nil {
		return fmt.Errorf("verify staged kube-ovn TLS certificate: %w", err)
	}
	if now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) || now.Before(pair.Leaf.NotBefore) || !now.Before(pair.Leaf.NotAfter) {
		return errors.New("staged kube-ovn TLS material is outside its validity period")
	}
	return nil
}

func kubeOVNTLSNeedsRenewal(now time.Time, data map[string][]byte, namespace string) (bool, error) {
	cert, err := parseKubeOVNTLSCert(data)
	if err != nil {
		return false, err
	}
	refreshTime := cert.NotBefore.Add(cert.NotAfter.Sub(cert.NotBefore) / 2)
	if !now.Before(refreshTime) {
		return true, nil
	}
	for _, name := range kubeOVNTLSServiceDNSNames(namespace) {
		if !slices.Contains(cert.DNSNames, name) {
			return true, nil
		}
	}
	return false, nil
}

func parseKubeOVNTLSCert(data map[string][]byte) (*x509.Certificate, error) {
	cert, err := decodeCertificate(data["cert"])
	if err != nil {
		return nil, fmt.Errorf("parse kube-ovn-tls cert: %w", err)
	}
	return cert, nil
}

func generateKubeOVNTLSData(now time.Time, caDuration, certDuration time.Duration, namespaces ...string) (map[string][]byte, string, error) {
	var dnsNames []string
	for _, namespace := range namespaces {
		dnsNames = append(dnsNames, kubeOVNTLSServiceDNSNames(namespace)...)
	}
	data, err := util.GenerateKubeOVNTLSSecretData(now, caDuration, certDuration, util.KubeOVNTLSCommonName, dnsNames...)
	if err != nil {
		return nil, "", err
	}
	hash, err := kubeOVNTLSHash(data)
	if err != nil {
		return nil, "", err
	}
	return data, hash, nil
}

func kubeOVNTLSServiceDNSNames(namespace string) []string {
	return util.KubeOVNTLSServiceDNSNames(namespace, os.Getenv(util.EnvKubeOVNTLSCentralNamespace), os.Getenv(util.EnvKubeOVNTLSClusterDomain))
}

func kubeOVNTLSHash(data map[string][]byte) (string, error) {
	for _, key := range []string{"cacert", "cert", "key"} {
		if len(data[key]) == 0 {
			return "", fmt.Errorf("kube-ovn-tls missing %s", key)
		}
	}
	h := sha256.New()
	for _, key := range []string{"cacert", "cert", "key"} {
		h.Write([]byte(key))
		h.Write([]byte{0})
		h.Write(data[key])
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c *Controller) updateKubeOVNTLSSecret(ctx context.Context, secret *corev1.Secret) error {
	hash, err := kubeOVNTLSHash(secret.Data)
	if err != nil {
		return err
	}
	setKubeOVNTLSAnnotation(secret, kubeOVNTLSCertHashAnnotation, hash)
	// Update uses the resource version validated by this reconcile. On conflict
	// the next reconcile reads and validates the replacement before any write.
	_, err = c.config.KubeClient.CoreV1().Secrets(c.config.PodNamespace).Update(ctx, secret, metav1.UpdateOptions{})
	return err
}

func setKubeOVNTLSAnnotation(secret *corev1.Secret, key, value string) {
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[key] = value
}
