package controller

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/keymutex"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/controller/distributed"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func distributedController(t *testing.T, opts *FakeControllerOptions, zone string) *fakeController {
	t.Helper()
	fc, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)
	clusterNS := &corev1.Namespace{Name: metav1.NamespaceSystem, UID: "cluster-uid"}
	require.NoError(t, fc.fakeInformers.namespaceInformer.Informer().GetStore().Add(clusterNS))
	fc.fakeController.syncSgPortsQueue = newTypedRateLimitingQueue[string]("SyncSgPorts", nil)
	t.Cleanup(fc.fakeController.syncSgPortsQueue.ShutDown)
	fc.fakeController.config.EnableDistributedSharedSubnet = true
	fc.fakeController.config.DistributedZone = zone
	fc.fakeController.config.DistributedGatewayOwner = "owner"
	return fc
}

func TestDistributedRemotePodNeverTouchesLocalPorts(t *testing.T) {
	for _, zone := range []string{"owner", "follower"} {
		t.Run(zone, func(t *testing.T) {
			pod := &corev1.Pod{Name: "pod", Namespace: "default", Spec: corev1.PodSpec{NodeName: "remote"}, Annotations: map[string]string{
				util.AllocatedAnnotation: "true", util.IPAddressAnnotation: "10.0.0.2", util.MacAddressAnnotation: "02:00:00:00:00:02",
				fmt.Sprintf(util.Layer2ForwardAnnotationTemplate, util.OvnProvider): "true",
			}}
			nets := []*kubeovnNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Mtu: 1500}}}}
			fc := distributedController(t, nil, zone)
			c := fc.fakeController
			require.NoError(t, c.reconcileDistributedExistingPodPorts(pod, nets))
			require.NoError(t, c.reconcilePodDHCPOptions(pod, nets))
			require.NoError(t, c.reconcilePodLayer2Forward(pod, nets, nil))
			got, details, err := c.syncKubeOvnNet(pod, nets)
			require.NoError(t, err)
			require.Same(t, pod, got)
			require.Empty(t, details)
		})
	}
}

func TestDistributedLocalPodRestartRebuildsPortsInEveryZone(t *testing.T) {
	for _, zone := range []string{"owner", "follower"} {
		for _, prior := range []string{"missing", "normal", "remote"} {
			t.Run(zone+"/"+prior, func(t *testing.T) {
				subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Mtu: 1500}}
				pod := &corev1.Pod{Name: "pod", Namespace: "default", Spec: corev1.PodSpec{NodeName: zone}, Annotations: map[string]string{
					util.AllocatedAnnotation: "true", util.RoutedAnnotation: "true", util.IPAddressAnnotation: "10.0.0.2", util.MacAddressAnnotation: "02:00:00:00:00:02",
				}}
				fc := distributedController(t, nil, zone)
				c := fc.fakeController
				need, err := c.podNeedSync(pod)
				require.NoError(t, err)
				require.True(t, need)
				port := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
				var existing *ovnnb.LogicalSwitchPort
				if prior != "missing" {
					existing = &ovnnb.LogicalSwitchPort{Name: port}
					if prior == "remote" {
						existing.Type = "remote"
						fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(port).Return(nil)
					}
				}
				fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(port, true).Return(existing, nil)
				options := &ovs.DHCPOptionsUUIDs{}
				fc.mockOvnClient.EXPECT().UpdateDHCPOptions(subnet, 1500).Return(options, nil)
				fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions("subnet", port, options, "", "", "", "", 0).Return(options, false, nil)
				fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort("subnet", port, "10.0.0.2", "02:00:00:00:00:02", "pod", "default", false, "", "", false, options, "").Return(nil)
				require.NoError(t, c.reconcileDistributedExistingPodPorts(pod, []*kubeovnNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet}}))
			})
		}
	}
}

func TestDistributedRemotePortReplacementKeepsPerPortDHCP(t *testing.T) {
	pod, subnet := podEventFixture()
	subnet.Spec.Mtu = 1500
	const override = "router=10.0.0.1"
	pod.Annotations[fmt.Sprintf(util.DHCPv4OptionsAnnotationTemplate, util.OvnProvider)] = override
	fc := distributedController(t, nil, "follower")
	port := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	base := &ovs.DHCPOptionsUUIDs{DHCPv4OptionsUUID: "subnet-dhcp"}
	custom := &ovs.DHCPOptionsUUIDs{DHCPv4OptionsUUID: "port-dhcp"}
	gomock.InOrder(
		fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(port, true).Return(&ovnnb.LogicalSwitchPort{Name: port, Type: "remote"}, nil),
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(port).Return(nil),
		fc.mockOvnClient.EXPECT().UpdateDHCPOptions(subnet, 1500).Return(base, nil),
		fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(subnet.Name, port, base, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, override, "", 1500).Return(custom, true, nil),
		fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnet.Name, port, "10.0.0.2", "02:00:00:00:00:02", pod.Name, pod.Namespace, false, "", "", true, custom, subnet.Spec.Vpc).Return(nil),
	)
	network := &kubeovnNet{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet}
	require.NoError(t, fc.fakeController.reconcileLocalPodPort(pod, network, pod.Name, "10.0.0.2", "02:00:00:00:00:02"))
}

func TestDistributedFollowerWaitsForNodeAllocation(t *testing.T) {
	subnet := &kubeovnv1.Subnet{Name: "join", Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}}, "follower")
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("join", subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	_, err := c.ensureNodeJoinNetwork(&corev1.Node{Name: "follower"})
	require.ErrorContains(t, err, "waiting for gateway owner")
	require.Empty(t, c.ipam.GetPodAddress(util.NodeLspName("follower")))
}

func TestDistributedOwnerAllocatesRemoteNodeWithoutLocalPort(t *testing.T) {
	subnet := &kubeovnv1.Subnet{Name: "join", Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}}, "owner")
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet("join", subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	join, err := c.ensureNodeJoinNetwork(&corev1.Node{Name: "remote"})
	require.NoError(t, err)
	require.NotEmpty(t, join.ip)
	require.Len(t, c.ipam.GetPodAddress(util.NodeLspName("remote")), 1)
}

func TestDistributedLocalGCLeavesTransitMirrorsToOVNIC(t *testing.T) {
	subnet := &kubeovnv1.Subnet{Name: "subnet", UID: "subnet-uid", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", CIDRBlock: "10.0.0.0/24"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}}, "owner")
	fc.mockOvnClient.EXPECT().ListLogicalSwitchNames(false, gomock.Any()).DoAndReturn(func(_ bool, filter func(*ovnnb.LogicalSwitch) bool) ([]string, error) {
		testSwitch := &ovnnb.LogicalSwitch{Name: "dist-ts-existing", OtherConfig: map[string]string{"interconn-ts": "dist-ts-existing"}}
		require.False(t, filter(testSwitch))
		require.True(t, filter(&ovnnb.LogicalSwitch{Name: "stale-leaf"}))
		return []string{"subnet", "stale-leaf"}, nil
	})
	fc.mockOvnClient.EXPECT().LogicalSwitchExists("stale-leaf").Return(false, nil)
	require.NoError(t, fc.fakeController.gcLogicalSwitch())
}

func TestDistributedTransitSwitchGCUsesLiveSubnetIdentity(t *testing.T) {
	const (
		oldRow = "93f6ff50-6ef0-4f99-80f8-ad87476a3a68"
		newRow = "f3d774a1-5d47-42a4-bd1d-95b52584feb7"
	)
	old := &kubeovnv1.Subnet{Name: "subnet", UID: "old-uid", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", CIDRBlock: "10.0.0.0/24"}}
	vpc := &kubeovnv1.Vpc{Name: "vpc", UID: "vpc-uid"}
	unresolved := &kubeovnv1.Subnet{Name: "unresolved", UID: "unresolved-uid", Spec: kubeovnv1.SubnetSpec{Vpc: "missing", CIDRBlock: "10.0.1.0/24"}}
	c := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{old, unresolved}, Vpcs: []*kubeovnv1.Vpc{vpc}}, "owner").fakeController
	api := c.config.KubeOvnClient.KubeovnV1().Subnets()
	require.NoError(t, api.Delete(t.Context(), old.Name, metav1.DeleteOptions{}))
	live := old.DeepCopy()
	live.UID = "new-uid"
	_, err := api.Create(t.Context(), live, metav1.CreateOptions{})
	require.NoError(t, err)

	fixture := t.TempDir()
	script := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  *find*'external_ids:vendor="kube-ovn-distributed"'*'external_ids:distributed-cluster="cluster-uid"')
    printf '%%s\n' '%s,%s' '%s,%s' ;;
  *'--if-exists ts-del '*) printf '%%s\n' "${@: -1}" >> "$DIST_IC_DELETED" ;;
  *) exit 1 ;;
esac
`, distributed.TransitSwitchName(string(vpc.UID), string(old.UID)), oldRow,
		distributed.TransitSwitchName(string(vpc.UID), string(live.UID)), newRow)
	require.NoError(t, os.WriteFile(filepath.Join(fixture, ovs.OVNIcNbCtl), []byte(script), 0o700))
	t.Setenv("PATH", fixture+string(os.PathListSeparator)+os.Getenv("PATH"))
	deleted := filepath.Join(fixture, "deleted")
	t.Setenv("DIST_IC_DELETED", deleted)
	c.distributedICClient = &ovs.LegacyClient{OvnTimeout: 1, OvnICNbAddress: "tcp:127.0.0.1:16641"}
	require.NoError(t, c.gcDistributedTransitSwitches())
	contents, err := os.ReadFile(deleted)
	require.NoError(t, err)
	require.Equal(t, oldRow+"\n", string(contents))
}

func TestDistributedRejectsForeignNBIdentityBeforeWrites(t *testing.T) {
	fc := distributedController(t, nil, "follower")
	fc.mockOvnClient.EXPECT().GetNbGlobal().Return(&ovnnb.NBGlobal{Name: "central"}, nil)
	require.ErrorContains(t, fc.fakeController.validateDistributedNB(), "must equal distributed zone")
}

func TestDistributedNodeKeepSetContainsOnlyLocalPorts(t *testing.T) {
	fc := distributedController(t, nil, "follower")
	nodes := []*corev1.Node{{Name: "follower", Annotations: map[string]string{util.AllocatedAnnotation: "true"}}, {Name: "remote", Annotations: map[string]string{util.AllocatedAnnotation: "true"}}}
	kept := fc.fakeController.keepNodeLSPs(nodes, set.Of[string]())
	require.Equal(t, map[string]string{util.NodeLspName("follower"): "follower"}, kept)
}

func TestDistributedOwnerDeletesRemotePodGlobalAllocationWithoutLocalPort(t *testing.T) {
	subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", CIDRBlock: "10.0.0.0/24", Provider: util.OvnProvider}}
	pod := &corev1.Pod{Name: "pod", Namespace: "default", Spec: corev1.PodSpec{NodeName: "remote"}, Annotations: map[string]string{util.LogicalSwitchAnnotation: "subnet", util.AllocatedAnnotation: "true", util.IPAddressAnnotation: "10.0.0.2", util.MacAddressAnnotation: "02:00:00:00:00:02"}}
	port := ovs.PodNameToPortName("pod", "default", util.OvnProvider)
	ip := &kubeovnv1.IP{Name: port, Spec: kubeovnv1.IPSpec{PodName: "pod", Namespace: "default", NodeName: "remote", Subnet: "subnet", IPAddress: "10.0.0.2"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, IPs: []*kubeovnv1.IP{ip}}, "owner")
	c := fc.fakeController
	c.podKeyMutex = keymutex.NewHashed(0)
	c.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()
	require.NoError(t, c.ipam.AddOrUpdateSubnet("subnet", subnet.Spec.CIDRBlock, "10.0.0.1", nil))
	mac := pod.Annotations[util.MacAddressAnnotation]
	_, _, _, err := c.ipam.GetStaticAddress("default/pod", port, "10.0.0.2", &mac, "subnet", true)
	require.NoError(t, err)
	c.deletingPodObjMap.Store("default/pod", pod)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(nil, nil)
	require.NoError(t, c.handleDeletePod("default/pod"))
	require.Empty(t, c.ipam.GetPodAddress("default/pod"))
	_, err = c.config.KubeOvnClient.KubeovnV1().IPs().Get(context.Background(), port, metav1.GetOptions{})
	require.Error(t, err)
}

func TestDistributedOwnerAllocatesRemotePodWithoutLocalPort(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Spec.NodeName = "remote"
	fc := distributedController(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*kubeovnv1.Subnet{subnet}}, "owner")
	c := fc.fakeController
	require.NoError(t, c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	allocated, err := c.reconcileAllocateSubnets(pod, []*kubeovnNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet, IsDefault: true}})
	require.NoError(t, err)
	require.Equal(t, "true", allocated.Annotations[util.AllocatedAnnotation])
	require.NotEmpty(t, allocated.Annotations[util.IPAddressAnnotation])
	port := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	ip, err := c.config.KubeOvnClient.KubeovnV1().IPs().Get(context.Background(), port, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, allocated.Annotations[util.IPAddressAnnotation], ip.Spec.IPAddress)
}

func TestDistributedFollowerSubnetHandlerOnlyRendersLocalState(t *testing.T) {
	subnet := &kubeovnv1.Subnet{Name: "subnet", UID: "subnet-uid", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1", Mtu: 1500, Routed: true, EnableIPv6RA: true, Vips: []string{"10.0.0.3"}}}
	vpc := &kubeovnv1.Vpc{Name: "vpc", UID: "vpc-uid", Status: kubeovnv1.VpcStatus{Router: "vpc"}}
	unconfigured := &kubeovnv1.Subnet{Name: "pending", UID: "pending-uid", Spec: kubeovnv1.SubnetSpec{Vpc: vpc.Name, CIDRBlock: "10.0.1.0/24"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet, unconfigured}, Vpcs: []*kubeovnv1.Vpc{vpc}}, "follower")
	c := fc.fakeController
	c.subnetKeyMutex = keymutex.NewHashed(0)
	nb := newInMemoryOVNNbClient(t)
	c.OVNNbClient = nb
	transit := distributed.TransitSwitchName(string(vpc.UID), string(subnet.UID))
	require.NoError(t, nb.CreateBareLogicalSwitch(transit))
	require.NoError(t, c.handleAddOrUpdateSubnet(subnet.Name))
	portName := subnet.Name + "-vip-10.0.0.3"
	port, err := nb.GetLogicalSwitchPort(portName, false)
	require.NoError(t, err)
	require.Equal(t, "virtual", port.Type)
	require.Equal(t, "10.0.0.3", port.Options["virtual-ip"])

	require.NoError(t, nb.SetLogicalSwitchPortVirtualParents(subnet.Name, "stale-parent", "10.0.0.3"))
	require.NoError(t, c.syncVirtualPort(subnet.Name))
	port, err = nb.GetLogicalSwitchPort(portName, false)
	require.NoError(t, err)
	require.NotContains(t, port.Options, "virtual-parents")

	updated := subnet.DeepCopy()
	updated.Spec.Vips = nil
	require.NoError(t, fc.fakeInformers.subnetInformer.Informer().GetStore().Update(updated))
	require.NoError(t, c.handleAddOrUpdateSubnet(subnet.Name))
	port, err = nb.GetLogicalSwitchPort(portName, true)
	require.NoError(t, err)
	require.Nil(t, port)
}

func TestDistributedPodInspectionPreservesGlobalAllocation(t *testing.T) {
	for _, tc := range []struct {
		zone, node, portType string
		local                bool
	}{
		{zone: "owner", node: "remote"},
		{zone: "follower", node: "follower", local: true},
		{zone: "owner", node: "owner", local: true},
		{zone: "follower", node: "follower", portType: "remote", local: true},
	} {
		t.Run(tc.zone+"/"+tc.node+"/"+tc.portType, func(t *testing.T) {
			subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider}}
			pod := &corev1.Pod{Name: "pod", Namespace: "default", Spec: corev1.PodSpec{NodeName: tc.node}, Annotations: map[string]string{
				util.LogicalSwitchAnnotation: "subnet", util.AllocatedAnnotation: "true", util.RoutedAnnotation: "true", util.IPAddressAnnotation: "10.0.0.2", util.MacAddressAnnotation: "02:00:00:00:00:02",
			}}
			fc := distributedController(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*kubeovnv1.Subnet{subnet}}, tc.zone)
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
			fc.fakeController.addOrUpdatePodQueue = queue
			t.Cleanup(queue.ShutDown)
			if tc.local {
				var port *ovnnb.LogicalSwitchPort
				if tc.portType != "" {
					port = &ovnnb.LogicalSwitchPort{Type: tc.portType}
				}
				fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(ovs.PodNameToPortName("pod", "default", util.OvnProvider), true).Return(port, nil)
			}
			require.NoError(t, fc.fakeController.inspectPod())
			require.Equal(t, map[bool]int{false: 0, true: 1}[tc.local], fc.fakeController.addOrUpdatePodQueue.Len())
			current, err := fc.kubeClient.CoreV1().Pods("default").Get(t.Context(), "pod", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, pod.Annotations, current.Annotations)
			for _, action := range fc.kubeClient.Actions() {
				require.NotEqual(t, "patch", action.GetVerb())
			}
		})
	}
}

func TestDistributedFollowerLearnsJoinSubnetBeforeStaticNodeRestore(t *testing.T) {
	subnet := &kubeovnv1.Subnet{Name: "join", UID: "join-uid", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1", ExcludeIps: []string{"10.0.0.1"}, Mtu: 1500, Routed: true}}
	vpc := &kubeovnv1.Vpc{Name: "vpc", UID: "vpc-uid", Status: kubeovnv1.VpcStatus{Router: "vpc"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, Vpcs: []*kubeovnv1.Vpc{vpc}}, "follower")
	c := fc.fakeController
	c.subnetKeyMutex = keymutex.NewHashed(0)
	require.Empty(t, c.ipam.Subnets)
	node := &corev1.Node{Name: "follower", Annotations: map[string]string{util.AllocatedAnnotation: "true", util.LogicalSwitchAnnotation: "join", util.IPAddressAnnotation: "10.0.0.2", util.MacAddressAnnotation: "02:00:00:00:00:02"}}
	_, err := c.ensureNodeJoinNetwork(node)
	require.ErrorContains(t, err, "NoSubnet")
	fc.mockOvnClient.EXPECT().CreateBareLogicalSwitch("join").Return(nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPeerPort(gomock.Any(), gomock.Any(), gomock.Any(), "").Return(nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPeerPort(gomock.Any(), gomock.Any(), gomock.Any(), "follower").Return(nil)
	fc.mockOvnClient.EXPECT().UpdateDHCPOptions(gomock.Any(), 1500).Return(&ovs.DHCPOptionsUUIDs{}, nil)
	fc.mockOvnClient.EXPECT().UpdateLogicalSwitchACL("join", "10.0.0.0/24", nil, false).Return(nil)
	fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: "join"}, gomock.Any()).Return(nil, nil)
	fc.mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts("join").Return(nil)
	require.NoError(t, c.handleAddOrUpdateSubnet("join"))
	fc.mockOvnClient.EXPECT().CreateBareLogicalSwitchPort("join", util.NodeLspName("follower"), "10.0.0.2", "02:00:00:00:00:02").Return(nil)
	network, err := c.ensureNodeJoinNetwork(node)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.2", network.ip)
	require.Equal(t, "02:00:00:00:00:02", network.mac)
	require.Len(t, c.ipam.GetPodAddress(util.NodeLspName("follower")), 1)
}

func TestDistributedFollowerDoesNotAllocateVIPOrIPPool(t *testing.T) {
	// A follower must skip these entrypoints before consulting any shared client.
	c := &Controller{config: &Configuration{
		EnableDistributedSharedSubnet: true,
		DistributedZone:               "follower",
		DistributedGatewayOwner:       "owner",
	}}
	require.NoError(t, c.handleAddVirtualIP("vip"))
	require.NoError(t, c.handleAddOrUpdateIPPool("pool"))
	require.NoError(t, c.ReconcileIPPool(t.Context(), IPPoolRequest{Name: "pool", Operation: IPPoolReconcile}))
	c.patchSgStatus(&kubeovnv1.SecurityGroup{})
}

func TestDistributedZonesReplayAllocatedVIP(t *testing.T) {
	for _, zone := range []string{"owner", "follower"} {
		t.Run(zone, func(t *testing.T) {
			c := distributedController(t, nil, zone).fakeController
			parents := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
			allocations := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
			t.Cleanup(parents.ShutDown)
			t.Cleanup(allocations.ShutDown)
			c.updateVirtualParentsQueue = parents
			c.addVirtualIPQueue = allocations
			c.enqueueAddVirtualIP(&kubeovnv1.Vip{Name: "pending"})
			c.enqueueAddVirtualIP(&kubeovnv1.Vip{Name: "switch-lb", Spec: kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip}, Status: kubeovnv1.VipStatus{V4ip: "10.0.0.3"}})
			require.Zero(t, parents.Len())
			c.enqueueAddVirtualIP(&kubeovnv1.Vip{Name: "ready", Spec: kubeovnv1.VipSpec{Namespace: "default"}, Status: kubeovnv1.VipStatus{V4ip: "10.0.0.2"}})
			require.Equal(t, 1, parents.Len())
			key, shutdown := parents.Get()
			defer parents.Done(key)
			require.False(t, shutdown)
			require.Equal(t, "ready", key)
			if zone == "owner" {
				require.Equal(t, 2, allocations.Len())
			} else {
				require.Zero(t, allocations.Len())
			}
		})
	}
}

func TestDistributedFollowerCleansObsoleteVIPPortsWithoutDeletingReplacement(t *testing.T) {
	for _, namespace := range []string{"default", ""} {
		t.Run(cmp.Or(namespace, "no-namespace"), func(t *testing.T) {
			vip := &kubeovnv1.Vip{
				Name: "vip", UID: "new",
				Spec:   kubeovnv1.VipSpec{Namespace: namespace, Subnet: "new-subnet"},
				Status: kubeovnv1.VipStatus{V6ip: "fd00::3"},
			}
			old := &kubeovnv1.Vip{Name: "vip", UID: "old", Spec: kubeovnv1.VipSpec{Subnet: "old-subnet", V4ip: "10.0.0.2", V6ip: "fd00::2"}}
			fc := distributedController(t, &FakeControllerOptions{Vips: []*kubeovnv1.Vip{vip}}, "follower")
			fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: "old-subnet"}, gomock.Any()).Return(nil, nil)
			fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort("vip:vip:ipv4").Return(nil)
			if namespace == "" {
				fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort("vip:vip:ipv6").Return(nil)
			}
			require.NoError(t, fc.fakeController.handleDelVirtualIP(old))
		})
	}
}

func TestDistributedFollowerRendersAllocatedMigrationTarget(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Spec.NodeName = "follower"
	pod.Labels = map[string]string{kubevirtv1.MigrationJobLabel: "migration"}
	pod.Annotations = map[string]string{
		kubevirtv1.MigrationJobNameAnnotation: "migration",
		util.AllocatedAnnotation:              "true", util.IPAddressAnnotation: "10.0.0.2",
		util.MacAddressAnnotation: "02:00:00:00:00:02", util.LogicalSwitchAnnotation: subnet.Name,
		fmt.Sprintf(util.SecurityGroupAnnotationTemplate, util.OvnProvider): "new-group",
	}
	subnet.Spec.Mtu = 1500
	fc := distributedController(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*kubeovnv1.Subnet{subnet}}, "follower")
	port := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	options := &ovs.DHCPOptionsUUIDs{}
	fc.mockOvnClient.EXPECT().UpdateDHCPOptions(gomock.Any(), 1500).Return(options, nil)
	fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions(subnet.Name, port, options, subnet.Spec.CIDRBlock, "", "", "", 0).Return(options, false, nil)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(port, true).Return(&ovnnb.LogicalSwitchPort{ExternalIDs: map[string]string{"associated_sg_old-group": "true"}}, nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnet.Name, port, "10.0.0.2", "02:00:00:00:00:02", pod.Name, pod.Namespace, false, "new-group", "", false, options, subnet.Spec.Vpc).Return(nil)
	c := fc.fakeController
	require.NoError(t, c.handleAddOrUpdatePod(pod.Namespace+"/"+pod.Name))
	require.Empty(t, c.ipam.GetPodAddress(pod.Namespace+"/"+pod.Name))
	require.Equal(t, 2, c.syncSgPortsQueue.Len())
	groups := make([]string, 0, 2)
	for range 2 {
		group, _ := c.syncSgPortsQueue.Get()
		groups = append(groups, group)
		c.syncSgPortsQueue.Done(group)
	}
	require.ElementsMatch(t, []string{"old-group", "new-group"}, groups)
}

func TestDistributedFollowerRefreshesLocalGroupsAfterPodDeletion(t *testing.T) {
	pod := &corev1.Pod{Name: "pod", Namespace: "default", Annotations: map[string]string{util.AAPsAnnotation: "vip"}}
	vip := &kubeovnv1.Vip{Name: "vip", Spec: kubeovnv1.VipSpec{Namespace: pod.Namespace}}
	fc := distributedController(t, &FakeControllerOptions{Vips: []*kubeovnv1.Vip{vip}}, "follower")
	c := fc.fakeController
	c.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()
	key := pod.Namespace + "/" + pod.Name
	c.deletingPodObjMap.Store(key, pod)
	ports := []ovnnb.LogicalSwitchPort{{Name: "pod.default", ExternalIDs: map[string]string{logicalSwitchKey: "subnet", "associated_sg_group": "true"}}}
	gomock.InOrder(
		fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": key}).Return(ports, nil),
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort("pod.default").Return(nil),
	)
	require.NoError(t, c.handleDeletePod(key))
	for queue, expected := range map[workqueue.TypedRateLimitingInterface[string]]string{
		c.syncSgPortsQueue: "group", c.syncVirtualPortsQueue: "subnet", c.updateVirtualParentsQueue: "vip",
	} {
		require.Equal(t, 1, queue.Len())
		item, _ := queue.Get()
		queue.Done(item)
		require.Equal(t, expected, item)
	}
}

func TestDistributedPodPortGarbageCollectionRefreshesLocalGroups(t *testing.T) {
	lastPorts := lastNoPodLSP
	lastNoPodLSP = set.Of[string]()
	t.Cleanup(func() { lastNoPodLSP = lastPorts })
	subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24", Vips: []string{"10.0.0.3"}}}
	vip := &kubeovnv1.Vip{Name: "vip", Spec: kubeovnv1.VipSpec{Namespace: "default", Subnet: subnet.Name}, Status: kubeovnv1.VipStatus{V4ip: "10.0.0.4"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, Vips: []*kubeovnv1.Vip{vip}}, "follower")
	c := fc.fakeController
	port := ovnnb.LogicalSwitchPort{Name: "pod.default", ExternalIDs: map[string]string{
		"pod": "default/pod", logicalSwitchKey: subnet.Name, "associated_sg_group": "true", "vips": "10.0.0.3,10.0.0.4",
	}}
	gomock.InOrder(
		fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{port}, nil).Times(2),
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(port.Name).Return(nil),
		fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: subnet.Name, "attach-vips": "true"}).Return(nil, nil),
		fc.mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, "", "10.0.0.3").Return(nil),
	)
	require.NoError(t, c.markAndCleanLSP())
	require.Zero(t, c.syncVirtualPortsQueue.Len())
	require.NoError(t, c.markAndCleanLSP())
	for queue, expected := range map[workqueue.TypedRateLimitingInterface[string]]string{
		c.syncSgPortsQueue: "group", c.syncVirtualPortsQueue: subnet.Name, c.updateVirtualParentsQueue: vip.Name,
	} {
		require.Equal(t, 1, queue.Len())
		item, _ := queue.Get()
		queue.Done(item)
		require.Equal(t, expected, item)
	}
	require.NoError(t, c.syncVirtualPort(subnet.Name))
}

func TestDistributedVIPGarbageCollectionPreservesLivePorts(t *testing.T) {
	vip := &kubeovnv1.Vip{Name: "live", Spec: kubeovnv1.VipSpec{Namespace: "default", Subnet: "subnet"}, Status: kubeovnv1.VipStatus{V4ip: "10.0.0.2"}}
	fc := distributedController(t, &FakeControllerOptions{Vips: []*kubeovnv1.Vip{vip}}, "follower")
	externalIDs := map[string]string{logicalSwitchKey: "subnet"}
	fc.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, nil, gomock.Any()).DoAndReturn(func(_ bool, _ map[string]string, filter func(*ovnnb.LogicalSwitchPort) bool) ([]ovnnb.LogicalSwitchPort, error) {
		ports := []ovnnb.LogicalSwitchPort{
			{Name: "vip:gone:ipv4", UUID: "deleted-row", Type: "virtual", ExternalIDs: externalIDs},
			{Name: "vip:live:ipv4", UUID: "kept-row", Type: "virtual", ExternalIDs: externalIDs},
			{Name: "vip:live:ipv6", UUID: "old-family", Type: "virtual", ExternalIDs: externalIDs},
		}
		require.False(t, filter(&ovnnb.LogicalSwitchPort{Name: "subnet-vip-10.0.0.3", Type: "virtual", ExternalIDs: externalIDs}))
		for i := range ports {
			require.True(t, filter(&ports[i]))
		}
		return ports, nil
	})
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPortByUUID("subnet", "deleted-row").Return(nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPortByUUID("subnet", "old-family").Return(nil)
	require.NoError(t, fc.fakeController.gcDistributedVirtualVipPorts())
}
