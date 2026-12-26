package security

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	k8sframework "k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2epodoutput "k8s.io/kubernetes/test/e2e/framework/pod/output"

	"github.com/onsi/ginkgo/v2"

	"github.com/kubeovn/kube-ovn/pkg/util"
	"github.com/kubeovn/kube-ovn/test/e2e/framework"
)

const (
	kubeOVNTLSSecretName        = "kube-ovn-tls"
	kubeOVNSSLEnabled           = "ENABLE_SSL"
	kubeOVNControllerDeployment = "kube-ovn-controller"
	kubeOVNControllerContainer  = "kube-ovn-controller"
	kubeOVNMonitorDeployment    = "kube-ovn-monitor"
	kubeOVNMonitorContainer     = "kube-ovn-monitor"
	kubeOVNPingerDaemonSet      = "kube-ovn-pinger"
	kubeOVNPingerContainer      = "pinger"
	ovnCentralDeployment        = "ovn-central"
	ovnCentralContainer         = "ovn-central"
	ovsOVNDaemonSet             = "ovs-ovn"
	ovnCentralTLSHashFile       = "/tmp/kube-ovn-central-tls.hash"
	ovsOVNTLSHashFile           = "/tmp/kube-ovn-tls.hash"
	tlsCommandTimeout           = 30 * time.Second

	kubeOVNTLSCertHashAnnotation = "kube-ovn.io/kube-ovn-tls-cert-hash"
)

var kubeOVNTLSDataKeys = []string{"cacert", "cert", "key"}

var _ = framework.Describe("[group:security] kube-ovn TLS rotation", func() {
	f := framework.NewDefaultFramework("security-kube-ovn-tls-rotation")
	f.SkipNamespaceCreation = true

	// Certificate rotation restarts ovn-controller and changes shared TLS state.
	framework.ConformanceIt("should reload components without restarting pods when kube-ovn-tls secret is updated", k8sframework.WithSerial(), func() {
		f.SkipVersionPriorTo(1, 15, "kube-ovn TLS rotation was introduced in v1.15")

		cs := f.ClientSet
		deployClient := f.DeploymentClientNS(framework.KubeOvnNamespace)
		deploy := deployClient.Get(kubeOVNControllerDeployment)
		if !deploymentEnvEnabled(deploy, kubeOVNSSLEnabled) {
			ginkgo.Skip("kube-ovn TLS is disabled")
		}

		ginkgo.By("Saving current kube-ovn-tls secret")
		originalSecret, err := cs.CoreV1().Secrets(framework.KubeOvnNamespace).Get(context.Background(), kubeOVNTLSSecretName, metav1.GetOptions{})
		framework.ExpectNoError(err)
		originalData := copySecretData(originalSecret.Data)
		originalHash := kubeOVNTLSDataHash(originalData)
		originalSerial := kubeOVNTLSCertSerial(originalData)

		ginkgo.By("Recording kube-ovn-controller restart counts")
		restartCounts := deploymentContainerRestartCounts(cs, deploy, kubeOVNControllerContainer)

		ginkgo.By("Recording kube-ovn-monitor restart counts")
		monitorDeploy := deployClient.Get(kubeOVNMonitorDeployment)
		monitorRestartCounts := deploymentContainerRestartCounts(cs, monitorDeploy, kubeOVNMonitorContainer)

		ginkgo.By("Recording kube-ovn-pinger restart counts")
		daemonSetClient := f.DaemonSetClientNS(framework.KubeOvnNamespace)
		pingerDS := daemonSetClient.Get(kubeOVNPingerDaemonSet)
		pingerRestartCounts := daemonSetContainerRestartCounts(daemonSetClient, pingerDS, kubeOVNPingerContainer)

		ginkgo.By("Recording ovn-central restart counts")
		centralDeploy := deployClient.Get(ovnCentralDeployment)
		centralRestartCounts := deploymentContainerRestartCounts(cs, centralDeploy, ovnCentralContainer)
		seedOVNCentralTLSHash(cs, centralDeploy)
		centralTLSHashes := deploymentTLSHashes(cs, centralDeploy)

		ginkgo.By("Recording ovn-controller pid")
		ovsPods := ovsOVNPods(f)
		initialOVSContainers := ovsContainerRestartCounts(ovsPods)
		initialOVSNodes := ovsPodNodes(ovsPods)
		activeOVSPods, err := activeOVNControllerPods(ovsPods)
		framework.ExpectNoError(err)
		framework.ExpectNotEmpty(activeOVSPods, "no active ovn-controller owner found")
		seedOVSTLSHashes(activeOVSPods)
		initialOVNControllerPIDs := ovnControllerPIDs(activeOVSPods)

		projectionPods := deploymentPods(cs, deploy)
		projectionPods.Items = append(projectionPods.Items, deploymentPods(cs, monitorDeploy).Items...)
		pingerPods, err := daemonSetClient.GetPods(pingerDS)
		framework.ExpectNoError(err)
		projectionPods.Items = append(projectionPods.Items, pingerPods.Items...)
		projectionPods.Items = append(projectionPods.Items, deploymentPods(cs, centralDeploy).Items...)

		projectionTimeout := e2epod.GetPodSecretUpdateTimeout(context.Background(), cs)
		secretUpdated := false
		ginkgo.DeferCleanup(func() {
			if !secretUpdated {
				return
			}

			var projectionDeadline time.Time
			restoreKubeOVNTLSState(
				func() {
					ginkgo.By("Restoring kube-ovn-tls secret")
					updateKubeOVNTLSSecretData(cs, originalData)
					projectionDeadline = time.Now().Add(projectionTimeout)
				},
				func() {
					ginkgo.By("Waiting for restored kube-ovn-tls files to be projected")
					waitPodListTLSFilesProjected(projectionPods, kubeOVNTLSFileHashes(originalData), projectionDeadline, "kube-ovn components")
					waitActiveOVNControllerTLSProjection(f, initialOVSNodes, kubeOVNTLSFileHashes(originalData), projectionDeadline)
				},
				func() {
					ginkgo.By("Waiting for ovn-central to reload the restored TLS files")
					waitDeploymentTLSHashFiles(cs, centralDeploy, ovnCentralTLSHashFile, "ovn-central")
				},
				func() {
					ginkgo.By("Waiting for ovn-controller to reload the restored TLS files")
					waitActiveOVNControllerTLSHashes(f, initialOVSNodes, nil)
				},
				func() {
					ginkgo.By("Ensuring restored TLS files can connect to OVN databases")
					assertDeploymentOVNDBSSLConnectivity(cs, deploy)
					waitActiveOVNControllerOVNDBSSLConnectivity(f, initialOVSNodes, "ovs-ovn")
				},
			)
		})

		ginkgo.By("Installing updated kube-ovn-tls secret")
		updatedData, err := generateUpdatedKubeOVNTLSSecretData()
		framework.ExpectNoError(err)
		updatedHash := kubeOVNTLSDataHash(updatedData)
		framework.ExpectNotEqual(updatedHash, originalHash)
		framework.ExpectNotEqual(kubeOVNTLSCertSerial(updatedData), originalSerial)
		updateKubeOVNTLSSecretData(cs, updatedData)
		secretUpdated = true
		projectionDeadline := time.Now().Add(projectionTimeout)

		ginkgo.By("Waiting for kube-ovn-tls files to be projected")
		expectedFileHashes := kubeOVNTLSFileHashes(updatedData)
		waitPodListTLSFilesProjected(projectionPods, expectedFileHashes, projectionDeadline, "kube-ovn components")
		waitActiveOVNControllerTLSProjection(f, initialOVSNodes, expectedFileHashes, projectionDeadline)

		ginkgo.By("Waiting for ovn-central to reload TLS")
		waitOVNCentralTLSReloaded(cs, centralDeploy, centralTLSHashes)
		waitDeploymentTLSHashFiles(cs, centralDeploy, ovnCentralTLSHashFile, "ovn-central")

		ginkgo.By("Waiting for ovn-controller to restart from TLS file change")
		waitActiveOVNControllerTLSHashes(f, initialOVSNodes, initialOVNControllerPIDs)

		ginkgo.By("Ensuring new TLS files can connect to OVN databases")
		assertDeploymentOVNDBSSLConnectivity(cs, deploy)
		waitActiveOVNControllerOVNDBSSLConnectivity(f, initialOVSNodes, "ovs-ovn")

		ginkgo.By("Ensuring Go components do not restart from TLS file change")
		time.Sleep(35 * time.Second)
		assertDeploymentContainerNotRestarted(cs, deploy, kubeOVNControllerContainer, restartCounts, "kube-ovn-controller")
		assertDeploymentContainerNotRestarted(cs, monitorDeploy, kubeOVNMonitorContainer, monitorRestartCounts, "kube-ovn-monitor")
		assertDaemonSetContainerNotRestarted(daemonSetClient, pingerDS, kubeOVNPingerContainer, pingerRestartCounts, "kube-ovn-pinger")
		assertDeploymentContainerNotRestarted(cs, centralDeploy, ovnCentralContainer, centralRestartCounts, "ovn-central")
		assertActiveOVSControllerContinuity(f, initialOVSContainers)
		assertExistingOVSPodsNotRestarted(f, initialOVSContainers)
	})
})

func deploymentEnvEnabled(deploy *appsv1.Deployment, name string) bool {
	ginkgo.GinkgoHelper()

	value, ok := deploymentEnvValue(deploy, name)
	return ok && value == "true"
}

func deploymentEnvValue(deploy *appsv1.Deployment, name string) (string, bool) {
	ginkgo.GinkgoHelper()

	for _, container := range deploy.Spec.Template.Spec.Containers {
		if container.Name != kubeOVNControllerContainer {
			continue
		}
		for _, env := range container.Env {
			if env.Name == name {
				return env.Value, true
			}
		}
	}
	return "", false
}

func copySecretData(data map[string][]byte) map[string][]byte {
	ginkgo.GinkgoHelper()

	copied := make(map[string][]byte, len(data))
	for key, value := range data {
		copied[key] = bytes.Clone(value)
	}
	return copied
}

func restoreKubeOVNTLSState(restoreSecret, waitForProjection, waitForOVNCentral, waitForOVS, verifyConnectivity func()) {
	restoreSecret()
	waitForProjection()
	waitForOVNCentral()
	waitForOVS()
	verifyConnectivity()
}

func updateKubeOVNTLSSecretData(cs kubernetes.Interface, data map[string][]byte) *corev1.Secret {
	ginkgo.GinkgoHelper()

	hash := kubeOVNTLSDataHash(data)
	var updated *corev1.Secret
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := cs.CoreV1().Secrets(framework.KubeOvnNamespace).Get(context.Background(), kubeOVNTLSSecretName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		secret = secret.DeepCopy()
		secret.Data = copySecretData(data)
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		secret.Annotations[kubeOVNTLSCertHashAnnotation] = hash
		updated, err = cs.CoreV1().Secrets(framework.KubeOvnNamespace).Update(context.Background(), secret, metav1.UpdateOptions{})
		return err
	})
	framework.ExpectNoError(err)
	return updated
}

func kubeOVNTLSDataHash(data map[string][]byte) string {
	ginkgo.GinkgoHelper()

	h := sha256.New()
	for _, key := range kubeOVNTLSDataKeys {
		if len(data[key]) == 0 {
			framework.Failf("kube-ovn-tls missing %s", key)
		}
		h.Write([]byte(key))
		h.Write([]byte{0})
		h.Write(data[key])
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func kubeOVNTLSFileHashes(data map[string][]byte) map[string]string {
	ginkgo.GinkgoHelper()

	hashes := make(map[string]string, len(kubeOVNTLSDataKeys))
	for _, key := range kubeOVNTLSDataKeys {
		if len(data[key]) == 0 {
			framework.Failf("kube-ovn-tls missing %s", key)
		}
		sum := sha256.Sum256(data[key])
		hashes[key] = hex.EncodeToString(sum[:])
	}
	return hashes
}

func kubeOVNTLSCertSerial(data map[string][]byte) string {
	ginkgo.GinkgoHelper()

	cert := parseKubeOVNTLSCert(data)
	return cert.SerialNumber.String()
}

func parseKubeOVNTLSCert(data map[string][]byte) *x509.Certificate {
	ginkgo.GinkgoHelper()

	cert, err := parseKubeOVNTLSCertWithError(data)
	framework.ExpectNoError(err)
	return cert
}

func parseKubeOVNTLSCertWithError(data map[string][]byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data["cert"])
	if block == nil {
		return nil, errors.New("failed to decode kube-ovn-tls cert")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	return cert, nil
}

func generateUpdatedKubeOVNTLSSecretData() (map[string][]byte, error) {
	return generateKubeOVNTLSSecretDataAt(time.Now(), 10*365*24*time.Hour, 10*365*24*time.Hour)
}

func generateKubeOVNTLSSecretDataAt(now time.Time, caDuration, certDuration time.Duration) (map[string][]byte, error) {
	return util.GenerateKubeOVNTLSSecretData(now, caDuration, certDuration, util.KubeOVNTLSCommonName)
}

func deploymentContainerRestartCounts(cs kubernetes.Interface, deploy *appsv1.Deployment, containerName string) map[string]int32 {
	ginkgo.GinkgoHelper()

	pods := deploymentPods(cs, deploy)
	framework.ExpectNotEmpty(pods.Items, "no %s pod found", deploy.Name)

	counts := make(map[string]int32, len(pods.Items))
	for _, pod := range pods.Items {
		counts[pod.Name] = containerRestartCount(pod, containerName)
	}
	return counts
}

func daemonSetContainerRestartCounts(client *framework.DaemonSetClient, ds *appsv1.DaemonSet, containerName string) map[string]int32 {
	ginkgo.GinkgoHelper()

	pods, err := client.GetPods(ds)
	framework.ExpectNoError(err)
	framework.ExpectNotEmpty(pods.Items, "no %s pod found", ds.Name)

	counts := make(map[string]int32, len(pods.Items))
	for _, pod := range pods.Items {
		counts[pod.Name] = containerRestartCount(pod, containerName)
	}
	return counts
}

func assertDeploymentContainerNotRestarted(cs kubernetes.Interface, deploy *appsv1.Deployment, containerName string, previous map[string]int32, name string) {
	ginkgo.GinkgoHelper()

	assertPodsContainerNotRestarted(deploymentPods(cs, deploy), containerName, previous, name)
}

func assertDaemonSetContainerNotRestarted(client *framework.DaemonSetClient, ds *appsv1.DaemonSet, containerName string, previous map[string]int32, name string) {
	ginkgo.GinkgoHelper()

	pods, err := client.GetPods(ds)
	framework.ExpectNoError(err)
	assertPodsContainerNotRestarted(pods, containerName, previous, name)
}

func assertPodsContainerNotRestarted(pods *corev1.PodList, containerName string, previous map[string]int32, name string) {
	ginkgo.GinkgoHelper()

	framework.ExpectNotEmpty(pods.Items, "no %s pod found", name)
	for _, pod := range pods.Items {
		oldCount, ok := previous[pod.Name]
		if !ok {
			framework.Failf("%s pod %s/%s was replaced after TLS Secret update", name, pod.Namespace, pod.Name)
		}
		if got := containerRestartCount(pod, containerName); got != oldCount {
			framework.Failf("%s container in pod %s/%s restarted after TLS Secret update: got %d, want %d", name, pod.Namespace, pod.Name, got, oldCount)
		}
	}
}

func deploymentPods(cs kubernetes.Interface, deploy *appsv1.Deployment) *corev1.PodList {
	ginkgo.GinkgoHelper()

	selector, err := metav1.LabelSelectorAsSelector(deploy.Spec.Selector)
	framework.ExpectNoError(err)
	pods, err := cs.CoreV1().Pods(deploy.Namespace).List(context.Background(), metav1.ListOptions{LabelSelector: selector.String()})
	framework.ExpectNoError(err)
	return pods
}

func containerRestartCount(pod corev1.Pod, containerName string) int32 {
	ginkgo.GinkgoHelper()

	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == containerName {
			return status.RestartCount
		}
	}
	framework.Failf("container %s not found in pod %s/%s", containerName, pod.Namespace, pod.Name)
	return 0
}

func seedOVNCentralTLSHash(cs kubernetes.Interface, deploy *appsv1.Deployment) {
	ginkgo.GinkgoHelper()

	pods := deploymentPods(cs, deploy)
	framework.ExpectNotEmpty(pods.Items, "no ovn-central pod found")
	for _, pod := range pods.Items {
		_, err := e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, "bash /kube-ovn/kube-ovn-tls-reload.sh ovn-central once")
		framework.ExpectNoError(err)
	}
}

func deploymentTLSHashes(cs kubernetes.Interface, deploy *appsv1.Deployment) map[string]string {
	ginkgo.GinkgoHelper()

	pods := deploymentPods(cs, deploy)
	framework.ExpectNotEmpty(pods.Items, "no %s pod found", deploy.Name)
	hashes := make(map[string]string, len(pods.Items))
	for _, pod := range pods.Items {
		hashes[pod.Name] = podTLSHash(pod)
	}
	return hashes
}

func waitPodListTLSFilesProjected(pods *corev1.PodList, expectedHashes map[string]string, deadline time.Time, name string) {
	ginkgo.GinkgoHelper()

	framework.ExpectNotEmpty(pods.Items, "no %s pod found", name)
	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, time.Until(deadline), true, func(_ context.Context) (bool, error) {
		for _, pod := range pods.Items {
			hashes, err := podTLSFileHashes(pod, deadline)
			if err != nil {
				return false, nil
			}
			if !stringMapEqual(hashes, expectedHashes) {
				return false, nil
			}
		}
		return true, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		framework.Failf("timed out while waiting for %s projected kube-ovn-tls files", name)
	}
	framework.ExpectNoError(err)
}

func podTLSFileHashes(pod corev1.Pod, deadline time.Time) (map[string]string, error) {
	ginkgo.GinkgoHelper()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	detectTimer := time.NewTimer(remaining)
	container, err := tlsRuntimeCommandContainer(pod, detectTimer.C)
	detectTimer.Stop()
	if err != nil {
		return nil, err
	}
	remaining = time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	output, err := e2ekubectl.NewKubectlCommand(
		pod.Namespace,
		tlsExecArgsForContainer(pod, container, "/bin/sh", "-x", "-c", `set -eu
for file in cacert cert key; do
  test -s "/var/run/tls/${file}"
  printf "%s %s\n" "${file}" "$(sha256sum "/var/run/tls/${file}" | awk '{print $1}')"
done`)...,
	).WithTimeout(timer.C).Exec()
	if err != nil {
		return nil, err
	}
	hashes := make(map[string]string, len(kubeOVNTLSDataKeys))
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("unexpected TLS file hash output from pod %s/%s: %q", pod.Namespace, pod.Name, output)
		}
		hashes[fields[0]] = fields[1]
	}
	return hashes, nil
}

func stringMapEqual(actual, expected map[string]string) bool {
	for _, key := range kubeOVNTLSDataKeys {
		if actual[key] != expected[key] {
			return false
		}
	}
	return true
}

func waitOVNCentralTLSReloaded(cs kubernetes.Interface, deploy *appsv1.Deployment, previousHashes map[string]string) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(5*time.Second, time.Minute, func(_ context.Context) (bool, error) {
		pods := deploymentPods(cs, deploy)
		if len(pods.Items) == 0 {
			return false, nil
		}
		for _, pod := range pods.Items {
			oldHash, ok := previousHashes[pod.Name]
			if !ok {
				return false, nil
			}
			if podTLSHash(pod) == oldHash {
				return false, nil
			}
			if _, err := e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, "/kube-ovn/ovn-healthcheck.sh"); err != nil {
				return false, nil
			}
		}
		return true, nil
	}, "ovn-central reloaded TLS after TLS Secret update")
}

func waitDeploymentTLSHashFiles(cs kubernetes.Interface, deploy *appsv1.Deployment, hashFile, name string) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(5*time.Second, time.Minute, func(_ context.Context) (bool, error) {
		return podListTLSHashFilesMatch(deploymentPods(cs, deploy), hashFile, name)
	}, fmt.Sprintf("%s TLS hash files match mounted TLS files", name))
}

func podListTLSHashFilesMatch(pods *corev1.PodList, hashFile, name string) (bool, error) {
	ginkgo.GinkgoHelper()

	framework.ExpectNotEmpty(pods.Items, "no %s pod found", name)
	for _, pod := range pods.Items {
		expected := podTLSHash(pod)
		actual, err := runTLSCommand(pod, "cat "+hashFile)
		if err != nil || actual != expected {
			return false, nil
		}
	}
	return true, nil
}

func runTLSCommand(pod corev1.Pod, command string) (string, error) {
	deadline := time.Now().Add(tlsCommandTimeout)
	timer := time.NewTimer(time.Until(deadline))
	container, err := tlsRuntimeCommandContainer(pod, timer.C)
	timer.Stop()
	if err != nil {
		return "", err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return "", context.DeadlineExceeded
	}
	timer = time.NewTimer(remaining)
	defer timer.Stop()
	output, err := e2ekubectl.NewKubectlCommand(
		pod.Namespace,
		tlsExecArgsForContainer(pod, container, "/bin/sh", "-c", command)...,
	).WithTimeout(timer.C).Exec()
	return strings.TrimSpace(output), err
}

func tlsCommandContainer(pod corev1.Pod) string {
	if slices.ContainsFunc(pod.Spec.Containers, func(container corev1.Container) bool {
		return container.Name == "ovn-controller"
	}) {
		return "ovn-controller"
	}
	return ""
}

func tlsCommandContainerForLegacy(pod corev1.Pod, legacy bool) string {
	container := tlsCommandContainer(pod)
	if container != "ovn-controller" || !legacy {
		return container
	}
	for _, candidate := range []string{"ovs-vswitchd", "openvswitch"} {
		if slices.ContainsFunc(pod.Spec.Containers, func(container corev1.Container) bool {
			return container.Name == candidate
		}) {
			return candidate
		}
	}
	return container
}

func tlsCommandContainerFromProbe(pod corev1.Pod, output string) (string, error) {
	switch strings.TrimSpace(output) {
	case "present":
		return tlsCommandContainerForLegacy(pod, false), nil
	case "absent":
		return tlsCommandContainerForLegacy(pod, true), nil
	default:
		return "", fmt.Errorf("unexpected legacy-entrypoint probe output %q for pod %s/%s", output, pod.Namespace, pod.Name)
	}
}

func tlsRuntimeCommandContainer(pod corev1.Pod, timeout <-chan time.Time) (string, error) {
	container := tlsCommandContainer(pod)
	if container != "ovn-controller" {
		return container, nil
	}
	output, err := e2ekubectl.NewKubectlCommand(pod.Namespace,
		"exec", pod.Name, "-c", container, "--", "/bin/sh", "-c",
		"if test -f /kube-ovn/start-ovs-legacy.sh; then echo present; else echo absent; fi",
	).WithTimeout(timeout).Exec()
	if err != nil {
		return "", fmt.Errorf("detect OVS compatibility image in pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return tlsCommandContainerFromProbe(pod, output)
}

func tlsExecArgs(pod corev1.Pod, command ...string) []string {
	return tlsExecArgsForContainer(pod, tlsCommandContainer(pod), command...)
}

func tlsExecArgsForContainer(pod corev1.Pod, container string, command ...string) []string {
	args := []string{"exec", pod.Name}
	if container != "" {
		args = append(args, "-c", container)
	}
	args = append(args, "--")
	return append(args, command...)
}

func ovsOVNPods(f *framework.Framework) []corev1.Pod {
	ginkgo.GinkgoHelper()

	pods, err := listOVSPods(f)
	framework.ExpectNoError(err)
	framework.ExpectNotEmpty(pods, "no ovs-ovn pod found")
	return pods
}

func listOVSPods(f *framework.Framework) ([]corev1.Pod, error) {
	daemonSetClient := f.DaemonSetClientNS(framework.KubeOvnNamespace)
	ds := daemonSetClient.Get(ovsOVNDaemonSet)
	pods, err := daemonSetClient.GetPods(ds)
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

func seedOVSTLSHashes(pods []corev1.Pod) {
	ginkgo.GinkgoHelper()

	for _, pod := range pods {
		_, err := runTLSCommand(pod, "bash /kube-ovn/kube-ovn-tls-reload.sh ovs once")
		framework.ExpectNoError(err)
	}
}

func podTLSHash(pod corev1.Pod) string {
	ginkgo.GinkgoHelper()

	hash, err := podTLSHashValue(pod)
	framework.ExpectNoError(err)
	return hash
}

func podTLSHashValue(pod corev1.Pod) (string, error) {
	output, err := runTLSCommand(
		pod,
		"sha256sum /var/run/tls/cacert /var/run/tls/cert /var/run/tls/key | sha256sum | awk '{print $1}'",
	)
	return strings.TrimSpace(output), err
}

func ovnControllerPIDs(pods []corev1.Pod) map[string]string {
	ginkgo.GinkgoHelper()

	pids := make(map[string]string, len(pods))
	for _, pod := range pods {
		output, err := runTLSCommand(pod, "cat /var/run/ovn/ovn-controller.pid")
		framework.ExpectNoError(err)
		pids[pod.Name] = strings.TrimSpace(output)
	}
	return pids
}

func ovsPodNodes(pods []corev1.Pod) map[string]struct{} {
	nodes := make(map[string]struct{}, len(pods))
	for _, pod := range pods {
		if pod.Spec.NodeName != "" {
			nodes[pod.Spec.NodeName] = struct{}{}
		}
	}
	return nodes
}

func ovsContainerRestartCounts(pods []corev1.Pod) map[string]map[string]int32 {
	counts := make(map[string]map[string]int32, len(pods))
	for _, pod := range pods {
		containerCounts := make(map[string]int32, len(pod.Status.ContainerStatuses))
		for _, status := range pod.Status.ContainerStatuses {
			containerCounts[status.Name] = status.RestartCount
		}
		counts[pod.Name] = containerCounts
	}
	return counts
}

func assertExistingOVSPodsNotRestarted(f *framework.Framework, previous map[string]map[string]int32) {
	ginkgo.GinkgoHelper()

	pods, err := listOVSPods(f)
	framework.ExpectNoError(err)
	for _, pod := range pods {
		containerCounts, ok := previous[pod.Name]
		if !ok {
			continue
		}
		for container, oldCount := range containerCounts {
			if got := containerRestartCount(pod, container); got != oldCount {
				framework.Failf("ovs-ovn container %s in pod %s/%s restarted after TLS Secret update: got %d, want %d", container, pod.Namespace, pod.Name, got, oldCount)
			}
		}
	}
}

func activeOVSControllerContinuity(active []corev1.Pod, initial map[string]map[string]int32) bool {
	for _, pod := range active {
		if _, ok := initial[pod.Name]; ok {
			return true
		}
	}
	return false
}

func assertActiveOVSControllerContinuity(f *framework.Framework, initial map[string]map[string]int32) {
	ginkgo.GinkgoHelper()

	pods, err := listOVSPods(f)
	framework.ExpectNoError(err)
	active, err := activeOVNControllerPods(pods)
	framework.ExpectNoError(err)
	framework.ExpectTrue(activeOVSControllerContinuity(active, initial),
		"all active ovn-controller owners were replaced; live TLS reload was not exercised")
}

func activeOVNControllerPods(pods []corev1.Pod) ([]corev1.Pod, error) {
	return selectActiveOVNControllerPods(pods, ovnControllerOwnedByPod)
}

func selectActiveOVNControllerPods(pods []corev1.Pod, owned func(corev1.Pod) (bool, error)) ([]corev1.Pod, error) {
	ownersByNode := make(map[string][]corev1.Pod)
	for _, pod := range pods {
		isOwner, err := owned(pod)
		if err != nil || !isOwner {
			continue
		}
		if pod.Spec.NodeName == "" {
			return nil, fmt.Errorf("active ovs-ovn pod %s/%s has no node name", pod.Namespace, pod.Name)
		}
		ownersByNode[pod.Spec.NodeName] = append(ownersByNode[pod.Spec.NodeName], pod)
	}
	if len(ownersByNode) == 0 {
		return nil, errors.New("no active ovn-controller owner found")
	}
	active := make([]corev1.Pod, 0, len(ownersByNode))
	for node, owners := range ownersByNode {
		if len(owners) != 1 {
			return nil, fmt.Errorf("node %s has %d active ovn-controller owners", node, len(owners))
		}
		active = append(active, owners[0])
	}
	return active, nil
}

func ovnControllerOwnedByPod(pod corev1.Pod) (bool, error) {
	output, err := runTLSCommand(pod, `set -eu
pid=$(cat /var/run/ovn/ovn-controller.pid)
[ "$(cat "/proc/$pid/cgroup" 2>/dev/null)" = "$(cat /proc/self/cgroup)" ] && echo owned || echo foreign`)
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(output) {
	case "owned":
		return true, nil
	case "foreign":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected controller ownership result %q for pod %s/%s", output, pod.Namespace, pod.Name)
	}
}

func waitActiveOVNControllerTLSHashes(f *framework.Framework, expectedNodes map[string]struct{}, initialPIDs map[string]string) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(5*time.Second, time.Minute, func(_ context.Context) (bool, error) {
		pods, err := listOVSPods(f)
		if err != nil {
			return false, nil
		}
		active, err := activeOVNControllerPods(pods)
		if err != nil {
			return false, nil
		}
		activeNodes := make(map[string]struct{}, len(active))
		for _, pod := range active {
			if _, ok := expectedNodes[pod.Spec.NodeName]; !ok {
				return false, nil
			}
			activeNodes[pod.Spec.NodeName] = struct{}{}
			pid, err := runTLSCommand(pod, "cat /var/run/ovn/ovn-controller.pid")
			if err != nil {
				return false, nil
			}
			if initialPIDs != nil {
				if initialPID, ok := initialPIDs[pod.Name]; ok && strings.TrimSpace(pid) == initialPID {
					return false, nil
				}
			}
			actual, err := runTLSCommand(pod, "cat "+ovsOVNTLSHashFile)
			if err != nil {
				return false, nil
			}
			expected, err := podTLSHashValue(pod)
			if err != nil || strings.TrimSpace(actual) != expected {
				return false, nil
			}
		}
		return len(activeNodes) == len(expectedNodes), nil
	}, "active ovn-controller owners reloaded TLS after Secret update")
}

func activeOVNControllerNodesCovered(active []corev1.Pod, expectedNodes map[string]struct{}) bool {
	nodes := make(map[string]struct{}, len(active))
	for _, pod := range active {
		if _, ok := expectedNodes[pod.Spec.NodeName]; !ok {
			return false
		}
		nodes[pod.Spec.NodeName] = struct{}{}
	}
	return len(nodes) == len(expectedNodes)
}

func waitActiveOVNControllerTLSProjection(f *framework.Framework, expectedNodes map[string]struct{}, expectedHashes map[string]string, deadline time.Time) {
	ginkgo.GinkgoHelper()

	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, time.Until(deadline), true, func(_ context.Context) (bool, error) {
		pods, err := listOVSPods(f)
		if err != nil {
			return false, nil
		}
		active, err := activeOVNControllerPods(pods)
		if err != nil || !activeOVNControllerNodesCovered(active, expectedNodes) {
			return false, nil
		}
		for _, pod := range active {
			actual, err := podTLSFileHashes(pod, deadline)
			if err != nil || !stringMapEqual(actual, expectedHashes) {
				return false, nil
			}
		}
		return true, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		framework.Failf("timed out while waiting for active ovs-ovn TLS owners to project files")
	}
	framework.ExpectNoError(err)
}

func waitActiveOVNControllerOVNDBSSLConnectivity(f *framework.Framework, expectedNodes map[string]struct{}, name string) {
	ginkgo.GinkgoHelper()

	framework.WaitUntil(5*time.Second, time.Minute, func(_ context.Context) (bool, error) {
		pods, err := listOVSPods(f)
		if err != nil {
			return false, nil
		}
		active, err := activeOVNControllerPods(pods)
		if err != nil || !activeOVNControllerNodesCovered(active, expectedNodes) {
			return false, nil
		}
		for _, pod := range active {
			if _, err := runTLSCommand(pod, ovnDBSSLConnectivityCommand(false)); err != nil {
				return false, nil
			}
		}
		return true, nil
	}, fmt.Sprintf("active %s owners connected to OVN SB over SSL", name))
}

func assertDeploymentOVNDBSSLConnectivity(cs kubernetes.Interface, deploy *appsv1.Deployment) {
	ginkgo.GinkgoHelper()

	pods := deploymentPods(cs, deploy)
	framework.ExpectNotEmpty(pods.Items, "no %s pod found", deploy.Name)
	for _, pod := range pods.Items {
		output, err := e2epodoutput.RunHostCmd(pod.Namespace, pod.Name, ovnDBSSLConnectivityCommand(true))
		framework.ExpectNoError(err, "failed to connect to OVN DBs over SSL from pod %s/%s: %s", pod.Namespace, pod.Name, output)
	}
}

func ovnDBSSLConnectivityCommand(includeNB bool) string {
	command := `set -eu
gen_conn_str() {
  db="$1"
  if [ "${db}" = "nb" ]; then
    port="${KUBE_OVN_NB_PORT:-6641}"
  else
    port="${KUBE_OVN_SB_PORT:-6642}"
  fi
  if [ -z "${OVN_DB_IPS:-}" ]; then
    if [ "${db}" = "nb" ]; then
      echo "ssl:[${OVN_NB_SERVICE_HOST}]:${OVN_NB_SERVICE_PORT}"
    else
      echo "ssl:[${OVN_SB_SERVICE_HOST}]:${OVN_SB_SERVICE_PORT}"
    fi
    return
  fi
  endpoints=""
  for ip in $(printf "%s" "${OVN_DB_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g'); do
    endpoints="${endpoints}ssl:[${ip}]:${port},"
  done
  echo "${endpoints%,}"
}
ssl_options="-p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert"
`
	if includeNB {
		command += `ovn-nbctl ${ssl_options} --db="$(gen_conn_str nb)" --timeout=10 get NB_Global . _uuid >/dev/null
`
	}
	command += `ovn-sbctl ${ssl_options} --db="$(gen_conn_str sb)" --timeout=10 get SB_Global . _uuid >/dev/null
`
	return command
}
