package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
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

func TestNormalizeIPSubnetLabelsRemovesStaleSubnetLabel(t *testing.T) {
	t.Parallel()

	ip := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-a.default",
			Labels: map[string]string{
				util.SubnetNameLabel: "subnet1",
				util.NodeNameLabel:   "node-a",
				util.IPReservedLabel: "false",
				"subnet1":            "",
				"custom":             "keep",
			},
		},
		Spec: kubeovnv1.IPSpec{Subnet: "subnet2", AttachSubnets: []string{"attach-a"}},
	}
	known := map[string]struct{}{"subnet1": {}, "subnet2": {}, "attach-a": {}}

	require.True(t, normalizeIPSubnetLabels(ip, known))
	_, hasOld := ip.Labels["subnet1"]
	require.False(t, hasOld)
	require.Equal(t, "", ip.Labels["subnet2"])
	require.Equal(t, "subnet2", ip.Labels[util.SubnetNameLabel])
	require.Equal(t, "node-a", ip.Labels[util.NodeNameLabel])
	require.Equal(t, "false", ip.Labels[util.IPReservedLabel])
	require.Equal(t, "keep", ip.Labels["custom"])
	require.False(t, normalizeIPSubnetLabels(ip, known))
}

func TestNormalizeIPSubnetLabelsKeepsUnknownLabels(t *testing.T) {
	t.Parallel()

	ip := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-a.default",
			Labels: map[string]string{
				util.SubnetNameLabel: "subnet2",
				"subnet2":            "",
				"not-a-subnet":       "",
			},
		},
		Spec: kubeovnv1.IPSpec{Subnet: "subnet2"},
	}

	require.False(t, normalizeIPSubnetLabels(ip, map[string]struct{}{"subnet2": {}}))
	require.Equal(t, "", ip.Labels["not-a-subnet"])
}

func TestReconcileIPSubnetLabels(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ip := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "pod-a.default",
			ResourceVersion: "1",
			Labels: map[string]string{
				util.SubnetNameLabel: "subnet1",
				util.IPReservedLabel: "false",
				"subnet1":            "",
			},
		},
		Spec: kubeovnv1.IPSpec{Subnet: "subnet2", PodName: "pod-a", Namespace: "default"},
	}
	unchanged := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "pod-b.default",
			ResourceVersion: "1",
			Labels: map[string]string{
				util.SubnetNameLabel: "subnet1",
				"subnet1":            "",
			},
		},
		Spec: kubeovnv1.IPSpec{Subnet: "subnet1"},
	}
	client := kubeovnfake.NewSimpleClientset(ip, unchanged)
	ipIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, ipIndexer.Add(ip))
	require.NoError(t, ipIndexer.Add(unchanged))
	subnetIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, subnetIndexer.Add(&kubeovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet1"}}))
	require.NoError(t, subnetIndexer.Add(&kubeovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet2"}}))
	queue := newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil)
	t.Cleanup(queue.ShutDown)
	controller := &Controller{
		ipsLister:               kubeovnlister.NewIPLister(ipIndexer),
		ipIndexer:               ipIndexer,
		subnetsLister:           kubeovnlister.NewSubnetLister(subnetIndexer),
		updateSubnetStatusQueue: queue,
		config:                  &Configuration{KubeOvnClient: client},
	}

	require.NoError(t, controller.reconcileIPSubnetLabels(ctx))

	updated, err := client.KubeovnV1().IPs().Get(ctx, ip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	_, hasOld := updated.Labels["subnet1"]
	require.False(t, hasOld)
	require.Equal(t, "", updated.Labels["subnet2"])
	require.Equal(t, "subnet2", updated.Labels[util.SubnetNameLabel])
	require.Equal(t, "false", updated.Labels[util.IPReservedLabel])
	cached, exists, err := ipIndexer.GetByKey(ip.Name)
	require.NoError(t, err)
	require.True(t, exists)
	_, hasCachedOld := cached.(*kubeovnv1.IP).Labels["subnet1"]
	require.False(t, hasCachedOld)

	untouched, err := client.KubeovnV1().IPs().Get(ctx, unchanged.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "1", untouched.ResourceVersion)
	got := make([]string, 0, queue.Len())
	for queue.Len() > 0 {
		key, shutdown := queue.Get()
		require.False(t, shutdown)
		got = append(got, key)
		queue.Done(key)
	}
	require.ElementsMatch(t, []string{"subnet1", "subnet2"}, got)
}

func TestReconcileIPSubnetLabelsRequiresIndexer(t *testing.T) {
	t.Parallel()

	err := (&Controller{}).reconcileIPSubnetLabels(t.Context())
	require.EqualError(t, err, "ip indexer is not initialized")
}

func TestReconcileIPSubnetLabelsConflictRetries(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ip := &kubeovnv1.IP{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "pod-a.default",
			ResourceVersion: "1",
			Labels: map[string]string{
				util.SubnetNameLabel: "subnet1",
				"subnet1":            "",
			},
		},
		Spec: kubeovnv1.IPSpec{Subnet: "subnet2"},
	}
	client := kubeovnfake.NewSimpleClientset(ip)
	conflicts := 0
	client.PrependReactor("update", "ips", func(action k8stesting.Action) (bool, runtime.Object, error) {
		conflicts++
		gvr := action.GetResource()
		return true, action.(k8stesting.UpdateAction).GetObject(), k8serrors.NewConflict(gvr.GroupResource(), ip.Name, nil)
	})
	ipIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, ipIndexer.Add(ip))
	subnetIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, subnetIndexer.Add(&kubeovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet1"}}))
	require.NoError(t, subnetIndexer.Add(&kubeovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet2"}}))
	controller := &Controller{
		ipsLister:     kubeovnlister.NewIPLister(ipIndexer),
		ipIndexer:     ipIndexer,
		subnetsLister: kubeovnlister.NewSubnetLister(subnetIndexer),
		config:        &Configuration{KubeOvnClient: client},
	}

	err := controller.reconcileIPSubnetLabels(ctx)
	require.EqualError(t, err, "reconcile subnet labels for IP pod-a.default after repeated conflicts")
	require.Equal(t, 3, conflicts)
	stored, getErr := client.KubeovnV1().IPs().Get(ctx, ip.Name, metav1.GetOptions{})
	require.NoError(t, getErr)
	require.Equal(t, "subnet1", stored.Labels[util.SubnetNameLabel])
	require.Contains(t, stored.Labels, "subnet1")
}
