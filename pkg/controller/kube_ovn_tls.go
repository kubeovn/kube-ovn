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
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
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
	kubeOVNTLSRotationReadyAnnotation = "kube-ovn.io/kube-ovn-tls-rotation-ready-at"

	kubeOVNTLSPhaseTrustPending = "trust-pending"
	kubeOVNTLSPhaseTrustLoaded  = "trust-loaded"
	kubeOVNTLSPhaseLeafLoaded   = "leaf-loaded"

	kubeOVNTLSNextCAKey   = "next-cacert"
	kubeOVNTLSNextCertKey = "next-cert"
	kubeOVNTLSNextKeyKey  = "next-key"
)

// The Secret is mounted by kubelet and consumed by the in-pod reloaders. Keep
// the union of old and new trust in place long enough for both paths to load it
// before the leaf, and then the retired CA, are changed.
var kubeOVNTLSPropagationDelay = 2 * time.Minute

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
	reconcileInterval := min(interval, kubeOVNTLSStageReconcileInterval)

	go wait.UntilWithContext(ctx, func(ctx context.Context) {
		if err := c.reconcileKubeOVNTLS(ctx); err != nil {
			klog.Errorf("failed to reconcile kube-ovn TLS secret: %v", err)
		}
	}, reconcileInterval)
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

func (c *Controller) reconcileKubeOVNTLS(ctx context.Context) error {
	return c.reconcileKubeOVNTLSAt(ctx, time.Now())
}

func (c *Controller) reconcileKubeOVNTLSAt(ctx context.Context, now time.Time) error {
	secret, err := c.config.KubeClient.CoreV1().Secrets(c.config.PodNamespace).Get(ctx, kubeOVNTLSSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		data, hash, genErr := generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration, c.config.PodNamespace)
		if genErr != nil {
			return genErr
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
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}

	if phase := secret.Annotations[kubeOVNTLSRotationPhaseAnnotation]; phase != "" {
		return c.advanceKubeOVNTLSRotation(ctx, now, phase)
	}

	// kube-ovn-tls keeps the legacy cacert/cert/key schema. The manager only
	// adds metadata on first adoption so upgrades do not restart OVN workloads.
	hash, err := kubeOVNTLSHash(secret.Data)
	if err != nil {
		return err
	}

	if secret.Annotations[kubeOVNTLSCertHashAnnotation] != hash {
		return c.updateKubeOVNTLSSecret(ctx, func(secret *corev1.Secret) error {
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSCertHashAnnotation, hash)
			return nil
		})
	}

	renew, err := kubeOVNTLSNeedsRenewal(now, secret.Data, c.config.PodNamespace)
	if err != nil {
		return err
	}
	if renew {
		data, _, genErr := generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration, c.config.PodNamespace)
		if genErr != nil {
			return genErr
		}
		return c.updateKubeOVNTLSSecret(ctx, func(secret *corev1.Secret) error {
			secret.Data[kubeOVNTLSNextCAKey] = data["cacert"]
			secret.Data[kubeOVNTLSNextCertKey] = data["cert"]
			secret.Data[kubeOVNTLSNextKeyKey] = data["key"]
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationPhaseAnnotation, kubeOVNTLSPhaseTrustPending)
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationReadyAnnotation, now.Add(kubeOVNTLSPropagationDelay).Format(time.RFC3339Nano))
			return nil
		})
	}

	return nil
}

func (c *Controller) advanceKubeOVNTLSRotation(ctx context.Context, now time.Time, phase string) error {
	secret, err := c.config.KubeClient.CoreV1().Secrets(c.config.PodNamespace).Get(ctx, kubeOVNTLSSecretName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	readyAt, err := time.Parse(time.RFC3339Nano, secret.Annotations[kubeOVNTLSRotationReadyAnnotation])
	if err != nil {
		return fmt.Errorf("parse kube-ovn TLS rotation ready time: %w", err)
	}
	if now.Before(readyAt) {
		return nil
	}
	if err = validateStagedKubeOVNTLSData(secret.Data); err != nil {
		return err
	}

	return c.updateKubeOVNTLSSecret(ctx, func(secret *corev1.Secret) error {
		ready := now.Add(kubeOVNTLSPropagationDelay).Format(time.RFC3339Nano)
		switch phase {
		case kubeOVNTLSPhaseTrustPending:
			secret.Data["cacert"] = appendPEMCertificates(secret.Data["cacert"], secret.Data[kubeOVNTLSNextCAKey])
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationPhaseAnnotation, kubeOVNTLSPhaseTrustLoaded)
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationReadyAnnotation, ready)
		case kubeOVNTLSPhaseTrustLoaded:
			secret.Data["cert"] = secret.Data[kubeOVNTLSNextCertKey]
			secret.Data["key"] = secret.Data[kubeOVNTLSNextKeyKey]
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationPhaseAnnotation, kubeOVNTLSPhaseLeafLoaded)
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSRotationReadyAnnotation, ready)
		case kubeOVNTLSPhaseLeafLoaded:
			secret.Data["cacert"] = secret.Data[kubeOVNTLSNextCAKey]
			delete(secret.Data, kubeOVNTLSNextCAKey)
			delete(secret.Data, kubeOVNTLSNextCertKey)
			delete(secret.Data, kubeOVNTLSNextKeyKey)
			delete(secret.Annotations, kubeOVNTLSRotationPhaseAnnotation)
			delete(secret.Annotations, kubeOVNTLSRotationReadyAnnotation)
			hash, err := kubeOVNTLSHash(secret.Data)
			if err != nil {
				return err
			}
			setKubeOVNTLSAnnotation(secret, kubeOVNTLSCertHashAnnotation, hash)
		default:
			return fmt.Errorf("unsupported kube-ovn TLS rotation phase %q", phase)
		}
		return nil
	})
}

func appendPEMCertificates(first, second []byte) []byte {
	bundle := bytes.TrimSpace(first)
	bundle = append(bundle, '\n')
	bundle = append(bundle, bytes.TrimSpace(second)...)
	bundle = append(bundle, '\n')
	return bundle
}

func validateStagedKubeOVNTLSData(data map[string][]byte) error {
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
	if _, err = tls.X509KeyPair(data[kubeOVNTLSNextCertKey], data[kubeOVNTLSNextKeyKey]); err != nil {
		return fmt.Errorf("parse staged kube-ovn TLS key pair: %w", err)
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
	for _, name := range util.KubeOVNTLSServiceDNSNames(namespace) {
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
		dnsNames = append(dnsNames, util.KubeOVNTLSServiceDNSNames(namespace)...)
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

func (c *Controller) updateKubeOVNTLSSecret(ctx context.Context, mutate func(*corev1.Secret) error) error {
	secrets := c.config.KubeClient.CoreV1().Secrets(c.config.PodNamespace)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := secrets.Get(ctx, kubeOVNTLSSecretName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		secret = secret.DeepCopy()
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		if err = mutate(secret); err != nil {
			return err
		}
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		return err
	})
}

func setKubeOVNTLSAnnotation(secret *corev1.Secret, key, value string) {
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[key] = value
}
