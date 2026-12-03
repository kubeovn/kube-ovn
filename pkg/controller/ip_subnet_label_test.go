package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestEnqueueUpdateIPSubnetChangeRefreshesStatus(t *testing.T) {
	t.Parallel()

	queue := newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil)
	t.Cleanup(queue.ShutDown)
	controller := &Controller{updateSubnetStatusQueue: queue}
	oldIP := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{Name: "pod-a.default"},
		Spec:       kubeovnv1.IPSpec{Subnet: "subnet1"},
	}
	newIP := oldIP.DeepCopy()
	newIP.Spec.Subnet = "subnet2"

	controller.enqueueUpdateIP(oldIP, newIP)

	require.Equal(t, 2, queue.Len())
	got := make([]string, 0, 2)
	for range 2 {
		key, shutdown := queue.Get()
		require.False(t, shutdown)
		got = append(got, key)
		queue.Done(key)
	}
	require.ElementsMatch(t, []string{"subnet1", "subnet2"}, got)
}

func TestCreateOrUpdateIPCRRemovesOldSubnetLabel(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ip := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "pod-a.default",
			ResourceVersion: "1",
			Labels: map[string]string{
				util.SubnetNameLabel: "subnet1",
				util.NodeNameLabel:   "node-a",
				util.IPReservedLabel: "false",
				"subnet1":            "",
				"custom":             "keep",
			},
		},
		Spec: kubeovnv1.IPSpec{
			PodName:     "pod-a",
			Namespace:   "default",
			NodeName:    "node-a",
			Subnet:      "subnet1",
			IPAddress:   "10.0.0.8",
			V4IPAddress: "10.0.0.8",
			MacAddress:  "00:00:00:00:00:01",
		},
	}
	kubeovnClient := kubeovnfake.NewSimpleClientset(ip)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(ip))
	controller := &Controller{
		ipsLister: kubeovnlister.NewIPLister(indexer),
		config:    &Configuration{KubeOvnClient: kubeovnClient},
	}

	err := controller.createOrUpdateIPCR(ip.Name, "pod-a", "10.0.0.9", "00:00:00:00:00:02", "subnet2", "default", "node-b", "StatefulSet")
	require.NoError(t, err)

	updated, err := kubeovnClient.KubeovnV1().IPs().Get(ctx, ip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	_, hasOldLabel := updated.Labels["subnet1"]
	require.False(t, hasOldLabel)
	require.Equal(t, "", updated.Labels["subnet2"])
	require.Equal(t, "subnet2", updated.Labels[util.SubnetNameLabel])
	require.Equal(t, "node-b", updated.Labels[util.NodeNameLabel])
	require.Equal(t, "false", updated.Labels[util.IPReservedLabel])
	require.Equal(t, "keep", updated.Labels["custom"])
	require.Equal(t, "subnet2", updated.Spec.Subnet)
}
