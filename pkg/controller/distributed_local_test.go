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
				fc.mockOvnClient.EXPECT().ReconcilePortDHCPOptions("subnet", port, options, "", "", "", "", 1500).Return(options, false, nil)
				fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort("subnet", port, "10.0.0.2", "02:00:00:00:00:02", "pod", "default", false, "", "", false, options, "").Return(nil)
				require.NoError(t, c.reconcileDistributedExistingPodPorts(pod, []*kubeovnNet{{Type: providerTypeOriginal, ProviderName: util.OvnProvider, Subnet: subnet}}))
			})
		}
	}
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
	subnet := &kubeovnv1.Subnet{Name: "subnet", UID: "subnet-uid", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1", Mtu: 1500, Routed: true, EnableIPv6RA: true}}
	vpc := &kubeovnv1.Vpc{Name: "vpc", UID: "vpc-uid", Status: kubeovnv1.VpcStatus{Router: "vpc"}}
	fc := distributedController(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, Vpcs: []*kubeovnv1.Vpc{vpc}}, "follower")
	c := fc.fakeController
	c.subnetKeyMutex = keymutex.NewHashed(0)
	fixture := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(fixture, ovs.OVNIcNbCtl), []byte("#!/usr/bin/env bash\nset -euo pipefail\nexit 0\n"), 0o700))
	t.Setenv("PATH", fixture+string(os.PathListSeparator)+os.Getenv("PATH"))
	c.distributedICClient = &ovs.LegacyClient{OvnTimeout: 1, OvnICNbAddress: "tcp:127.0.0.1:16641"}
	fc.mockOvnClient.EXPECT().CreateBareLogicalSwitch("subnet").Return(nil).Times(2)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPeerPort(gomock.Any(), gomock.Any(), gomock.Any(), "").Return(nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPeerPort(gomock.Any(), gomock.Any(), gomock.Any(), "follower").Return(nil)
	fc.mockOvnClient.EXPECT().UpdateDHCPOptions(gomock.Any(), 1500).Return(&ovs.DHCPOptionsUUIDs{DHCPv4OptionsUUID: "local-row"}, nil)
	fc.mockOvnClient.EXPECT().UpdateLogicalSwitchACL("subnet", "10.0.0.0/24", nil, false).Return(nil)
	require.NoError(t, c.handleAddOrUpdateSubnet("subnet"))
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
	fixture := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(fixture, ovs.OVNIcNbCtl), []byte("#!/usr/bin/env bash\nset -euo pipefail\nexit 0\n"), 0o700))
	t.Setenv("PATH", fixture+string(os.PathListSeparator)+os.Getenv("PATH"))
	c.distributedICClient = &ovs.LegacyClient{OvnTimeout: 1, OvnICNbAddress: "tcp:127.0.0.1:16641"}
	require.Empty(t, c.ipam.Subnets)
	node := &corev1.Node{Name: "follower", Annotations: map[string]string{util.AllocatedAnnotation: "true", util.LogicalSwitchAnnotation: "join", util.IPAddressAnnotation: "10.0.0.2", util.MacAddressAnnotation: "02:00:00:00:00:02"}}
	_, err := c.ensureNodeJoinNetwork(node)
	require.ErrorContains(t, err, "NoSubnet")
	fc.mockOvnClient.EXPECT().CreateBareLogicalSwitch("join").Return(nil).Times(2)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPeerPort(gomock.Any(), gomock.Any(), gomock.Any(), "").Return(nil)
	fc.mockOvnClient.EXPECT().CreateLogicalSwitchPeerPort(gomock.Any(), gomock.Any(), gomock.Any(), "follower").Return(nil)
	fc.mockOvnClient.EXPECT().UpdateDHCPOptions(gomock.Any(), 1500).Return(&ovs.DHCPOptionsUUIDs{}, nil)
	fc.mockOvnClient.EXPECT().UpdateLogicalSwitchACL("join", "10.0.0.0/24", nil, false).Return(nil)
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
