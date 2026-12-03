package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestGetTProxyRulePorts(t *testing.T) {
	pod := &corev1.Pod{
		Name: "probe", Namespace: "default", UID: "uid-probe",
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{
				Ports: []corev1.ContainerPort{
					{Name: "tcp-port", ContainerPort: 8080},
					{Name: "startup-port", ContainerPort: 8085},
				},
				StartupProbe: &corev1.Probe{
					HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromString("startup-port")},
				},
				ReadinessProbe: &corev1.Probe{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("tcp-port")},
				},
				LivenessProbe: &corev1.Probe{
					HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8081)},
				},
			},
			{
				StartupProbe: &corev1.Probe{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8086)},
				},
				ReadinessProbe: &corev1.Probe{
					GRPC: &corev1.GRPCAction{Port: 8082},
				},
				LivenessProbe: &corev1.Probe{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8083)},
				},
			},
			{
				StartupProbe: &corev1.Probe{
					GRPC: &corev1.GRPCAction{Port: 8087},
				},
				ReadinessProbe: &corev1.Probe{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8081)},
				},
				LivenessProbe: &corev1.Probe{
					HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8084)},
				},
			},
		}},
	}
	const podIP = "10.30.0.2"
	t.Cleanup(func() { customVPCPodIPToNs.Delete(podIP) })
	for _, port := range []int32{8080, 8081, 8083, 8086} {
		key := util.JoinHostPort(podIP, port)
		t.Cleanup(func() { customVPCPodTCPProbeIPPort.Delete(key) })
	}

	allPorts, tcpPorts := getProbePorts(pod)
	require.Equal(t, []int32{8080, 8081, 8082, 8083, 8084, 8085, 8086, 8087}, func() []int32 {
		items := make([]int32, 0, allPorts.Len())
		for item := range allPorts.All() {
			items = append(items, item)
		}
		return items
	}())
	require.Equal(t, []int32{8080, 8081, 8083, 8086}, func() []int32 {
		items := make([]int32, 0, tcpPorts.Len())
		for item := range tcpPorts.All() {
			items = append(items, item)
		}
		return items
	}())
	require.Equal(t, []int32{8082, 8084, 8085, 8087}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, podIP).Len())
		for item := range getTProxyRulePorts(pod, podIP).All() {
			items = append(items, item)
		}
		return items
	}())

	customVPCPodIPToNs.Store(podIP, podNetworkNamespace{podUID: "uid-old", namespace: "old-ns"})
	require.Empty(t, getTProxyRulePorts(pod, podIP))
	customVPCPodIPToNs.Store(podIP, podNetworkNamespace{podUID: pod.UID, namespace: "pod-ns"})
	require.Equal(t, []int32{8082, 8084, 8085, 8087}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, podIP).Len())
		for item := range getTProxyRulePorts(pod, podIP).All() {
			items = append(items, item)
		}
		return items
	}())

	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8080), tcpProbeResult{podUID: pod.UID, reachable: true})
	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8081), tcpProbeResult{podUID: pod.UID, reachable: true})
	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8083), tcpProbeResult{podUID: pod.UID})
	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8086), tcpProbeResult{podUID: pod.UID, reachable: true})
	require.Equal(t, []int32{8080, 8081, 8082, 8084, 8085, 8086, 8087}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, podIP).Len())
		for item := range getTProxyRulePorts(pod, podIP).All() {
			items = append(items, item)
		}
		return items
	}())

	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8080), tcpProbeResult{podUID: pod.UID})
	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8081), tcpProbeResult{podUID: pod.UID})
	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8083), tcpProbeResult{podUID: pod.UID, reachable: true})
	customVPCPodTCPProbeIPPort.Store(util.JoinHostPort(podIP, 8086), tcpProbeResult{podUID: pod.UID, reachable: true})
	require.Equal(t, []int32{8082, 8083, 8084, 8085, 8086, 8087}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, podIP).Len())
		for item := range getTProxyRulePorts(pod, podIP).All() {
			items = append(items, item)
		}
		return items
	}())
	require.Equal(t, []int32{8082, 8084, 8085, 8087}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, "10.30.0.3").Len())
		for item := range getTProxyRulePorts(pod, "10.30.0.3").All() {
			items = append(items, item)
		}
		return items
	}())

	oldUID := pod.UID
	pod.UID = "uid-recreated"
	require.Empty(t, getTProxyRulePorts(pod, podIP))
	pod.UID = oldUID
}

func TestGetTProxyRulePortsForNativeSidecar(t *testing.T) {
	const podIP = "10.30.0.42"
	sidecarTCP := util.JoinHostPort(podIP, 9101)
	t.Cleanup(func() { customVPCPodTCPProbeIPPort.Delete(sidecarTCP) })
	pod := &corev1.Pod{
		Name: "native-sidecar", Namespace: "default", UID: "uid-native-sidecar",
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					ReadinessProbe: &corev1.Probe{
						HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8080)},
					},
				},
			},
			InitContainers: []corev1.Container{
				{
					Name:  "setup",
					Ports: []corev1.ContainerPort{{Name: "setup-port", ContainerPort: 9000}},
				},
				{
					Name: "proxy", RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
					Ports: []corev1.ContainerPort{{Name: "health", ContainerPort: 9100}},
					StartupProbe: &corev1.Probe{
						HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromString("health")},
					},
					LivenessProbe: &corev1.Probe{
						TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(9101)},
					},
					ReadinessProbe: &corev1.Probe{
						GRPC: &corev1.GRPCAction{Port: 9102},
					},
				},
			},
		},
	}

	require.Equal(t, []int32{8080, 9100, 9102}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, podIP).Len())
		for item := range getTProxyRulePorts(pod, podIP).All() {
			items = append(items, item)
		}
		return items
	}())
	_, tcpPorts := getProbePorts(pod)
	require.Equal(t, []int32{9101}, func() []int32 {
		items := make([]int32, 0, tcpPorts.Len())
		for item := range tcpPorts.All() {
			items = append(items, item)
		}
		return items
	}())

	customVPCPodTCPProbeIPPort.Store(sidecarTCP, tcpProbeResult{podUID: pod.UID, reachable: true})
	require.Equal(t, []int32{8080, 9100, 9101, 9102}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, podIP).Len())
		for item := range getTProxyRulePorts(pod, podIP).All() {
			items = append(items, item)
		}
		return items
	}())
	require.Equal(t, []int32{8080, 9100, 9102}, func() []int32 {
		items := make([]int32, 0, getTProxyRulePorts(pod, "fd00::42").Len())
		for item := range getTProxyRulePorts(pod, "fd00::42").All() {
			items = append(items, item)
		}
		return items
	}())
}
