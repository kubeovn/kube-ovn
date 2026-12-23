package controller

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestReconcileKubeOVNTLSAddsBaselineAnnotation(t *testing.T) {
	const namespace = "kube-system"
	data, hash, err := generateKubeOVNTLSData(time.Now(), kubeOVNTLSCADuration, kubeOVNTLSCertDuration)
	if err != nil {
		t.Fatalf("generateKubeOVNTLSData returned error: %v", err)
	}
	client := fake.NewSimpleClientset(
		testKubeOVNTLSSecret(namespace, data, nil),
	)
	c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}

	if _, err = c.reconcileKubeOVNTLSAt(context.Background(), time.Now()); err != nil {
		t.Fatalf("reconcileKubeOVNTLS returned error: %v", err)
	}

	secret, err := client.CoreV1().Secrets(namespace).Get(context.Background(), kubeOVNTLSSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get kube-ovn-tls secret: %v", err)
	}
	if got := secret.Annotations[kubeOVNTLSCertHashAnnotation]; got != hash {
		t.Fatalf("cert hash annotation = %q, want %q", got, hash)
	}
}

func TestReconcileKubeOVNTLSOnlyAdoptsExpiredLegacySecret(t *testing.T) {
	const namespace = "kube-system"
	expiredData, hash, err := generateKubeOVNTLSData(time.Now().Add(-20*24*time.Hour), 10*24*time.Hour, 10*24*time.Hour)
	if err != nil {
		t.Fatalf("generateKubeOVNTLSData returned error: %v", err)
	}
	client := fake.NewSimpleClientset(
		testKubeOVNTLSSecret(namespace, expiredData, nil),
	)
	c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}

	if _, err = c.reconcileKubeOVNTLSAt(context.Background(), time.Now()); err != nil {
		t.Fatalf("reconcileKubeOVNTLS returned error: %v", err)
	}

	secret, err := client.CoreV1().Secrets(namespace).Get(context.Background(), kubeOVNTLSSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get kube-ovn-tls secret: %v", err)
	}
	if got := secret.Annotations[kubeOVNTLSCertHashAnnotation]; got != hash {
		t.Fatalf("cert hash annotation = %q, want %q", got, hash)
	}
	assertSecretDataEqual(t, secret.Data, expiredData)
}

func TestReconcileKubeOVNTLSRotatesExpiredSecret(t *testing.T) {
	const namespace = "kube-system"
	expiredData, oldHash, err := generateKubeOVNTLSData(time.Now().Add(-20*24*time.Hour), 10*24*time.Hour, 10*24*time.Hour)
	if err != nil {
		t.Fatalf("generateKubeOVNTLSData returned error: %v", err)
	}
	client := fake.NewSimpleClientset(
		testKubeOVNTLSSecret(namespace, expiredData, map[string]string{
			kubeOVNTLSCertHashAnnotation: oldHash,
		}),
	)
	c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}

	if _, err = c.reconcileKubeOVNTLSAt(context.Background(), time.Now()); err != nil {
		t.Fatalf("reconcileKubeOVNTLS returned error: %v", err)
	}

	secret, err := client.CoreV1().Secrets(namespace).Get(context.Background(), kubeOVNTLSSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get kube-ovn-tls secret: %v", err)
	}
	if !bytes.Equal(secret.Data["cert"], expiredData["cert"]) {
		t.Fatal("rotation changed the active leaf before confirmation")
	}
	assertKubeOVNTLSRotationPhase(t, secret, kubeOVNTLSPhaseTrustLoaded)
	for _, key := range []string{kubeOVNTLSNextCAKey, kubeOVNTLSNextCertKey, kubeOVNTLSNextKeyKey} {
		if len(secret.Data[key]) == 0 {
			t.Fatalf("staged secret data %s is empty", key)
		}
	}
}

func TestKubeOVNTLSRotationPublishesTrustBeforeLeaf(t *testing.T) {
	const namespace = "kube-system"
	now := time.Now()
	oldData, oldHash, err := generateKubeOVNTLSData(now.Add(-20*24*time.Hour), kubeOVNTLSCADuration, kubeOVNTLSCertDuration)
	if err != nil {
		t.Fatalf("generate old kube-ovn TLS data: %v", err)
	}
	client := fake.NewSimpleClientset(testKubeOVNTLSSecret(namespace, oldData, map[string]string{kubeOVNTLSCertHashAnnotation: oldHash}))
	c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}

	if _, err = c.reconcileKubeOVNTLSAt(context.Background(), now); err != nil {
		t.Fatalf("start rotation: %v", err)
	}
	secret := getKubeOVNTLSSecret(t, client, namespace)
	oldCert := append([]byte(nil), secret.Data["cert"]...)
	oldKey := append([]byte(nil), secret.Data["key"]...)
	nextCert := append([]byte(nil), secret.Data[kubeOVNTLSNextCertKey]...)
	nextCA := append([]byte(nil), secret.Data[kubeOVNTLSNextCAKey]...)
	assertKubeOVNTLSRotationPhase(t, secret, kubeOVNTLSPhaseTrustLoaded)
	if !bytes.Equal(secret.Data["cert"], oldCert) || !bytes.Equal(secret.Data["key"], oldKey) {
		t.Fatal("rotation changed the active leaf before the trust bundle was distributed")
	}
	if got := countPEMCertificates(t, secret.Data["cacert"]); got != 2 {
		t.Fatalf("trust bundle certificate count = %d, want 2", got)
	}

	if _, err = c.reconcileKubeOVNTLSAt(t.Context(), now.Add(time.Hour)); err != nil {
		t.Fatalf("reconcile unconfirmed rotation: %v", err)
	}
	assertKubeOVNTLSRotationPhase(t, getKubeOVNTLSSecret(t, client, namespace), kubeOVNTLSPhaseTrustLoaded)

	advanceKubeOVNTLSRotation(t, c, client, namespace)
	secret = getKubeOVNTLSSecret(t, client, namespace)
	assertKubeOVNTLSRotationPhase(t, secret, kubeOVNTLSPhaseLeafLoaded)
	if !bytes.Equal(secret.Data["cert"], nextCert) {
		t.Fatal("rotation did not switch to the staged leaf")
	}
	if got := countPEMCertificates(t, secret.Data["cacert"]); got != 2 {
		t.Fatalf("trust bundle certificate count after leaf switch = %d, want 2", got)
	}
	if _, err = c.reconcileKubeOVNTLSAt(t.Context(), now.Add(time.Hour)); err != nil {
		t.Fatalf("reconcile unconfirmed leaf switch: %v", err)
	}
	assertKubeOVNTLSRotationPhase(t, getKubeOVNTLSSecret(t, client, namespace), kubeOVNTLSPhaseLeafLoaded)

	advanceKubeOVNTLSRotation(t, c, client, namespace)
	secret = getKubeOVNTLSSecret(t, client, namespace)
	if got := secret.Annotations[kubeOVNTLSRotationPhaseAnnotation]; got != "" {
		t.Fatalf("rotation phase was not cleared: %q", got)
	}
	if !bytes.Equal(secret.Data["cacert"], nextCA) {
		t.Fatal("retired CA remained after the overlapping trust phase")
	}
	for _, key := range []string{kubeOVNTLSNextCAKey, kubeOVNTLSNextCertKey, kubeOVNTLSNextKeyKey} {
		if len(secret.Data[key]) != 0 {
			t.Fatalf("staged secret data %s was not removed", key)
		}
	}
	hash, err := kubeOVNTLSHash(secret.Data)
	if err != nil {
		t.Fatalf("hash rotated secret: %v", err)
	}
	if got := secret.Annotations[kubeOVNTLSCertHashAnnotation]; got != hash {
		t.Fatalf("cert hash annotation = %q, want %q", got, hash)
	}
}

func TestKubeOVNTLSRotationAdoptsExternalReplacement(t *testing.T) {
	const namespace = "kube-system"
	now := time.Now()
	oldData, oldHash, err := generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration)
	if err != nil {
		t.Fatal(err)
	}
	client := fake.NewSimpleClientset(testKubeOVNTLSSecret(namespace, oldData, map[string]string{kubeOVNTLSCertHashAnnotation: oldHash}))
	c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}
	if _, err = c.reconcileKubeOVNTLSAt(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	secret := getKubeOVNTLSSecret(t, client, namespace)
	assertKubeOVNTLSRotationPhase(t, secret, kubeOVNTLSPhaseTrustLoaded)

	secret.Data, _, err = generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration, namespace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.CoreV1().Secrets(namespace).Update(t.Context(), secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.reconcileKubeOVNTLSAt(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	got := getKubeOVNTLSSecret(t, client, namespace)
	assertKubeOVNTLSRotationPhase(t, got, "")
	assertSecretDataEqual(t, got.Data, secret.Data)
}

func TestGenerateKubeOVNTLSDataAddsServingAndClientIdentity(t *testing.T) {
	data, _, err := generateKubeOVNTLSData(time.Now(), kubeOVNTLSCADuration, kubeOVNTLSCertDuration, "kube-system")
	if err != nil {
		t.Fatalf("generateKubeOVNTLSData returned error: %v", err)
	}

	cert, err := parseKubeOVNTLSCert(data)
	if err != nil {
		t.Fatalf("parseKubeOVNTLSCert returned error: %v", err)
	}

	if !containsExtKeyUsage(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		t.Fatalf("leaf certificate ExtKeyUsage = %v, want ServerAuth", cert.ExtKeyUsage)
	}
	if !containsExtKeyUsage(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		t.Fatalf("leaf certificate ExtKeyUsage = %v, want ClientAuth", cert.ExtKeyUsage)
	}
	if !containsString(cert.DNSNames, util.KubeOVNTLSCommonName) {
		t.Fatalf("leaf certificate DNSNames = %v, want %q", cert.DNSNames, util.KubeOVNTLSCommonName)
	}
	for _, want := range []string{"ovn-nb", "ovn-nb.kube-system.svc", "kube-ovn-controller.kube-system.svc.cluster.local"} {
		if !containsString(cert.DNSNames, want) {
			t.Fatalf("leaf certificate DNSNames = %v, want %q", cert.DNSNames, want)
		}
	}
}

func TestStartKubeOVNTLSManagerPeriodicallyRotatesExpiredSecret(t *testing.T) {
	const namespace = "kube-system"
	expiredData, oldHash, err := generateKubeOVNTLSData(time.Now().Add(-20*24*time.Hour), 10*24*time.Hour, 10*24*time.Hour)
	if err != nil {
		t.Fatalf("generateKubeOVNTLSData returned error: %v", err)
	}
	client := fake.NewSimpleClientset(
		testKubeOVNTLSSecret(namespace, expiredData, map[string]string{
			kubeOVNTLSCertHashAnnotation: oldHash,
		}),
	)
	c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}
	t.Setenv(util.EnvSSLEnabled, "true")
	t.Setenv(util.EnvKubeOVNTLSRotationInterval, "10ms")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.startKubeOVNTLSManager(ctx)

	err = wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		secret, err := client.CoreV1().Secrets(namespace).Get(ctx, kubeOVNTLSSecretName, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		newHash, err := kubeOVNTLSHash(secret.Data)
		if err != nil {
			return false, err
		}
		return newHash != oldHash && secret.Annotations[kubeOVNTLSCertHashAnnotation] == newHash, nil
	})
	if err != nil {
		t.Fatalf("startKubeOVNTLSManager did not rotate expired kube-ovn-tls secret: %v", err)
	}
}

func TestKubeOVNTLSManagerKeepsIdleCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const namespace = "kube-system"
		const interval = time.Hour
		now := time.Now()
		data, _, err := generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration)
		if err != nil {
			t.Fatal(err)
		}
		client := fake.NewSimpleClientset(testKubeOVNTLSSecret(namespace, data, nil))
		c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go c.runKubeOVNTLSManager(ctx, interval, kubeOVNTLSStageReconcileInterval)
		synctest.Wait()

		time.Sleep(interval - time.Second)
		synctest.Wait()
		assertKubeOVNTLSRotationPhase(t, getKubeOVNTLSSecret(t, client, namespace), "")

		time.Sleep(time.Second)
		synctest.Wait()
		secret := getKubeOVNTLSSecret(t, client, namespace)
		assertKubeOVNTLSRotationPhase(t, secret, kubeOVNTLSPhaseTrustLoaded)
		secret.Annotations[kubeOVNTLSRotationAckAnnotation] = kubeOVNTLSPhaseTrustLoaded + ":" + secret.Annotations[kubeOVNTLSCertHashAnnotation]
		if _, err = client.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(kubeOVNTLSStageReconcileInterval)
		synctest.Wait()
		assertKubeOVNTLSRotationPhase(t, getKubeOVNTLSSecret(t, client, namespace), kubeOVNTLSPhaseLeafLoaded)
	})
}

func TestKubeOVNTLSManagerRetriesAfterSecretReadError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const namespace = "kube-system"
		now := time.Now()
		data, hash, err := generateKubeOVNTLSData(now, kubeOVNTLSCADuration, kubeOVNTLSCertDuration)
		if err != nil {
			t.Fatal(err)
		}
		client := fake.NewSimpleClientset(testKubeOVNTLSSecret(namespace, data, map[string]string{kubeOVNTLSCertHashAnnotation: hash}))
		failRead := true
		client.PrependReactor("get", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
			if failRead {
				failRead = false
				return true, nil, errors.New("transient API error")
			}
			return false, nil, nil
		})
		c := &Controller{config: &Configuration{KubeClient: client, PodNamespace: namespace}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go c.runKubeOVNTLSManager(ctx, time.Hour, kubeOVNTLSStageReconcileInterval)
		synctest.Wait()

		time.Sleep(kubeOVNTLSStageReconcileInterval)
		synctest.Wait()
		assertKubeOVNTLSRotationPhase(t, getKubeOVNTLSSecret(t, client, namespace), kubeOVNTLSPhaseTrustLoaded)
	})
}

func TestKubeOVNTLSRotationInterval(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    time.Duration
		wantErr bool
	}{
		{name: "empty uses default", value: "", want: 365 * 24 * time.Hour},
		{name: "zero disables rotation", value: "0", want: 0},
		{name: "custom interval", value: "12h", want: 12 * time.Hour},
		{name: "invalid interval", value: "bad", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KUBE_OVN_TLS_ROTATION_INTERVAL", tt.value)
			got, err := kubeOVNTLSRotationInterval()
			if tt.wantErr {
				if err == nil {
					t.Fatal("kubeOVNTLSRotationInterval returned nil error, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("kubeOVNTLSRotationInterval returned error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("interval = %v, want %v", got, tt.want)
			}
		})
	}
}

func advanceKubeOVNTLSRotation(t *testing.T, c *Controller, client *fake.Clientset, namespace string) {
	t.Helper()
	secret := getKubeOVNTLSSecret(t, client, namespace)
	secret.Annotations[kubeOVNTLSRotationAckAnnotation] = secret.Annotations[kubeOVNTLSRotationPhaseAnnotation] + ":" + secret.Annotations[kubeOVNTLSCertHashAnnotation]
	if _, err := client.CoreV1().Secrets(namespace).Update(t.Context(), secret, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("confirm rotation phase: %v", err)
	}
	if _, err := c.reconcileKubeOVNTLSAt(t.Context(), time.Now()); err != nil {
		t.Fatalf("advance rotation: %v", err)
	}
}

func getKubeOVNTLSSecret(t *testing.T, client *fake.Clientset, namespace string) *corev1.Secret {
	t.Helper()
	secret, err := client.CoreV1().Secrets(namespace).Get(context.Background(), kubeOVNTLSSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get kube-ovn TLS secret: %v", err)
	}
	return secret
}

func assertKubeOVNTLSRotationPhase(t *testing.T, secret *corev1.Secret, want string) {
	t.Helper()
	if got := secret.Annotations[kubeOVNTLSRotationPhaseAnnotation]; got != want {
		t.Fatalf("rotation phase = %q, want %q", got, want)
	}
}

func countPEMCertificates(t *testing.T, data []byte) int {
	t.Helper()
	count := 0
	for len(data) > 0 {
		block, rest := pem.Decode(data)
		if block == nil {
			t.Fatal("failed to decode certificate bundle")
		}
		if block.Type != "CERTIFICATE" {
			t.Fatalf("unexpected PEM block type %q", block.Type)
		}
		count++
		data = rest
	}
	return count
}

func assertSecretDataEqual(t *testing.T, got, want map[string][]byte) {
	t.Helper()
	for _, key := range []string{"cacert", "cert", "key"} {
		if !bytes.Equal(got[key], want[key]) {
			t.Fatalf("secret data %s changed during adoption", key)
		}
	}
}

func containsExtKeyUsage(usages []x509.ExtKeyUsage, want x509.ExtKeyUsage) bool {
	return slices.Contains(usages, want)
}

func containsString(values []string, want string) bool {
	return slices.Contains(values, want)
}

func testKubeOVNTLSSecret(namespace string, data map[string][]byte, annotations map[string]string) *corev1.Secret {
	return &corev1.Secret{
		Name:        kubeOVNTLSSecretName,
		Namespace:   namespace,
		Annotations: annotations,
		Data:        data,
	}
}
