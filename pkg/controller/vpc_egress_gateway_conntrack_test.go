package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
)

func TestReconcileVpcEgressGatewayBGPConntrackWorkload(t *testing.T) {
	c, internal, external := newVpcEgressGatewayWorkloadTestController(t, nil)
	gw := newVpcEgressGatewayForWorkloadTest(internal, external)
	gw.Spec.Replicas = 2
	gw.Spec.BgpConf = "bgp"
	gw.Spec.ConntrackSync = &kubeovnv1.VpcEgressGatewayConntrackSyncConfig{Enabled: true, MulticastGroup: "239.1.2.3", Port: 3781}
	gw.Spec.Policies = []kubeovnv1.VpcEgressGatewayPolicy{{IPBlocks: []string{internal.Spec.CIDRBlock}}}
	gatewayIndex := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	c.vpcEgressGatewayLister = kubeovnlister.NewVpcEgressGatewayLister(gatewayIndex)
	bgpIndex := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, bgpIndex.Add(&kubeovnv1.BgpConf{
		Name: gw.Spec.BgpConf,
		Spec: kubeovnv1.BgpConfSpec{LocalASN: 65000, PeerASN: 65001, Neighbours: []string{"172.20.0.2"}},
	}))
	c.bgpConfLister.Store(new(kubeovnlister.NewBgpConfLister(bgpIndex)))

	_, ipv4, _, deployment, err := c.reconcileVpcEgressGatewayWorkload(gw, &kubeovnv1.Vpc{Name: "vpc"}, "", "", "")
	require.NoError(t, err)
	require.True(t, ipv4.Contains(internal.Spec.CIDRBlock))
	spec := deployment.Spec.Template.Spec
	require.Equal(t, gw.Spec.Replicas, *deployment.Spec.Replicas)
	require.Len(t, spec.Containers, 3)
	require.Equal(t, gatewayConntrackdContainerName, spec.Containers[1].Name)
	require.Equal(t, gw.Spec.Image, spec.Containers[1].Image)
	require.Contains(t, spec.Containers[1].Env, corev1.EnvVar{Name: "CONNTRACK_SYNC_ROUTED", Value: "true"})
	require.Contains(t, spec.Containers[1].Env, corev1.EnvVar{Name: "CONNTRACK_SYNC_GROUP", Value: "239.1.2.3"})
	require.Contains(t, spec.InitContainers[1].Env, corev1.EnvVar{Name: "BGP_RETURN_PREFIXES_IPV4", Value: internal.Spec.CIDRBlock})

	conflict := gw.DeepCopy()
	conflict.Name = "other"
	require.NoError(t, gatewayIndex.Add(conflict))
	_, _, _, _, err = c.reconcileVpcEgressGatewayWorkload(gw, &kubeovnv1.Vpc{Name: "vpc"}, "", "", "")
	require.ErrorContains(t, err, "uses conntrack sync channel 239.1.2.3:3781")

	natGW := &kubeovnv1.VpcNatGateway{
		Spec: kubeovnv1.VpcNatGatewaySpec{
			Subnet:        internal.Name,
			Replicas:      2,
			ConntrackSync: kubeovnv1.VpcNatGatewayConntrackSyncConfig{Enabled: true, MulticastGroup: "239.1.2.3", Port: 3781},
		},
	}
	_, err = c.genNatGwDeployment(natGW)
	require.ErrorContains(t, err, "other uses conntrack sync channel 239.1.2.3:3781")
}

func TestVpcEgressGatewayBGPReturnPrefixes(t *testing.T) {
	prefixes, err := vpcEgressGatewayBGPReturnPrefixes(set.Of("fd00:1::2/64", "fd00:2::2"), "fd00::1", "2001:db8::1", []string{"2001:db8::2"}, 6)
	require.NoError(t, err)
	require.Equal(t, []string{"fd00:1::/64", "fd00:2::2/128"}, prefixes)

	_, err = vpcEgressGatewayBGPReturnPrefixes(set.Of("fd00:1::/64"), "fd00::1", "2001:db8::1", []string{"192.0.2.2"}, 6)
	require.ErrorContains(t, err, "IPv6 BGP neighbour")
	_, err = vpcEgressGatewayBGPReturnPrefixes(set.Of("0.0.0.0/0"), "10.0.0.1", "192.0.2.1", []string{"192.0.2.2"}, 4)
	require.ErrorContains(t, err, "default route")
}

func TestVpcEgressGatewayConntrackStatus(t *testing.T) {
	first := &corev1.Pod{Name: "first", Status: corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{Name: gatewayConntrackdContainerName, Ready: true}},
	}}
	second := first.DeepCopy()
	second.Name = "second"
	terminating := first.DeepCopy()
	terminating.DeletionTimestamp = new(metav1.Now())
	pods := []*corev1.Pod{first, second, terminating}

	peerReady := func(pod *corev1.Pod) bool { return pod.Name == "first" }
	status, reason, _ := vpcEgressGatewayConntrackStatus(2, pods, peerReady)
	require.Equal(t, corev1.ConditionFalse, status)
	require.Equal(t, "WaitingForPeerTraffic", reason)

	status, reason, _ = vpcEgressGatewayConntrackStatus(2, pods, func(*corev1.Pod) bool { return true })
	require.Equal(t, corev1.ConditionTrue, status)
	require.Equal(t, "ReceivingPeerTraffic", reason)

	status, reason, _ = vpcEgressGatewayConntrackStatus(2, pods[1:], peerReady)
	require.Equal(t, corev1.ConditionFalse, status)
	require.Equal(t, "WaitingForReplicas", reason)
}
