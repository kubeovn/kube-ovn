package controller

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"
)

func TestVpcEgressGatewayPodMonitorsMatchWorkload(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	require.True(t, ok)
	monitorDir := filepath.Join(filepath.Dir(filename), "..", "..", "dist", "monitoring")

	gw := observabilityTestGateway()
	podSpec := &corev1.PodSpec{}
	addVpcEgressGatewayObserver(podSpec, "kubeovn/kube-ovn:test", gw.Spec.Observability, vpcEgressObserverState{
		enabled: true, configName: vpcEgressObserverResourceName(gw),
	})
	require.Len(t, podSpec.InitContainers, 1)
	bfdd := genVpcEgressGatewayBFDDContainer("kubeovn/kube-ovn:test", "", 1000, 1000, 3, true)

	for _, tt := range []struct {
		file      string
		container corev1.Container
	}{
		{file: "bfdd-monitor.yaml", container: bfdd},
		{file: "vpc-egress-gateway-monitor.yaml", container: podSpec.InitContainers[0]},
	} {
		t.Run(tt.file, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join(monitorDir, tt.file))
			require.NoError(t, err)
			var monitor struct {
				Spec struct {
					Selector  metav1.LabelSelector `json:"selector"`
					Endpoints []struct {
						Port string `json:"port"`
						Path string `json:"path"`
					} `json:"podMetricsEndpoints"`
				} `json:"spec"`
			}
			require.NoError(t, yaml.Unmarshal(content, &monitor))
			selector, err := metav1.LabelSelectorAsSelector(&monitor.Spec.Selector)
			require.NoError(t, err)
			require.False(t, selector.Empty())
			require.True(t, selector.Matches(labels.Set(vegWorkloadLabels(gw.Name))))
			require.Len(t, tt.container.Ports, 1)
			require.Len(t, monitor.Spec.Endpoints, 1)
			require.Equal(t, tt.container.Ports[0].Name, monitor.Spec.Endpoints[0].Port)
			require.Equal(t, "/metrics", monitor.Spec.Endpoints[0].Path)
		})
	}
}
