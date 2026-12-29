package controller

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlisters "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestVirtualVipPortsSplitsDualStackAddresses(t *testing.T) {
	vip := &kubeovnv1.Vip{
		Name: "keepalived-vip",
		Status: kubeovnv1.VipStatus{
			V4ip: "192.168.255.100",
			V6ip: "2001:db8:1203:9::f",
		},
	}

	ports := virtualVipPorts(vip)
	require.Equal(t, []virtualVipPort{
		{name: "vip:keepalived-vip:ipv4", ip: "192.168.255.100"},
		{name: "vip:keepalived-vip:ipv6", ip: "2001:db8:1203:9::f"},
	}, ports)
}

func TestVirtualVipPortsUsesAddressFamilyNames(t *testing.T) {
	vip := &kubeovnv1.Vip{
		Name:   "foo",
		Status: kubeovnv1.VipStatus{V4ip: "192.168.255.100", V6ip: "2001:db8::f"},
	}

	ports := virtualVipPorts(vip)
	require.Equal(t, "vip:foo:ipv6", ports[1].name)
}

func TestVirtualVipPortsUsesAddressFamilyNameForIPv6Only(t *testing.T) {
	vip := &kubeovnv1.Vip{
		Name: "keepalived-vip",
		Status: kubeovnv1.VipStatus{
			V6ip: "2001:db8:1203:9::f",
		},
	}

	require.Equal(t, []virtualVipPort{
		{name: "vip:keepalived-vip:ipv6", ip: "2001:db8:1203:9::f"},
	}, virtualVipPorts(vip))
}

func TestDeleteVirtualVipPortsFindsSecondaryPortWithoutIPStatus(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	vip := &kubeovnv1.Vip{Name: "foo", Spec: kubeovnv1.VipSpec{Subnet: "public-subnet"}}

	fakeController.mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: vip.Spec.Subnet}, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{
		{Name: vip.Name, Type: "virtual"},
		{Name: "vip:foo:ipv6", Type: "virtual"},
	}, nil)
	fakeController.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(vip.Name).Return(nil)
	fakeController.mockOvnClient.EXPECT().DeleteLogicalSwitchPort("vip:foo:ipv6").Return(nil)

	require.NoError(t, fakeController.fakeController.deleteVirtualVipPorts(vip))
}

func TestEnqueueUpdateVirtualIPOnStatusChange(t *testing.T) {
	queue := newTypedRateLimitingQueue[string]("UpdateVirtualParents", nil)
	defer queue.ShutDown()

	ctrl := &Controller{updateVirtualParentsQueue: queue}
	oldVip := &kubeovnv1.Vip{Name: "keepalived-vip"}
	newVip := oldVip.DeepCopy()
	newVip.Status.V4ip = "192.168.255.100"

	ctrl.enqueueUpdateVirtualIP(oldVip, newVip)
	key, shutdown := queue.Get()
	require.False(t, shutdown)
	require.Equal(t, "keepalived-vip", key)
	queue.Done(key)
}

func newVipParentsTestController(t *testing.T, subnet *kubeovnv1.Subnet, vip *kubeovnv1.Vip, pods ...*corev1.Pod) *fakeController {
	t.Helper()
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Pods:    pods,
	})
	require.NoError(t, err)
	fakeController.fakeController.updatePodSecurityQueue = newTypedRateLimitingQueue[string]("UpdatePodSecurity", nil)
	vipIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, vipIndexer.Add(vip))
	fakeController.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(vipIndexer)
	return fakeController
}

func distributedAAPSubnet(name string) *kubeovnv1.Subnet {
	return &kubeovnv1.Subnet{
		Name: name,
		Spec: kubeovnv1.SubnetSpec{
			Provider:    util.OvnProvider,
			Vpc:         util.DefaultVpc,
			GatewayType: kubeovnv1.GWDistributedType,
		},
	}
}

func keepalivedAAPPod(subnetName, vipName, nodeName string) *corev1.Pod {
	return &corev1.Pod{
		Name:      "keepalived-0",
		Namespace: metav1.NamespaceDefault,
		Labels:    map[string]string{"app": "keepalived"},
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation: subnetName,
			util.AAPsAnnotation:          vipName,
		},
		Spec: corev1.PodSpec{NodeName: nodeName},
	}
}

func TestHandleUpdateVirtualParentsSyncsDistributedVipPortGroup(t *testing.T) {
	const (
		subnetName = "public-subnet"
		vipName    = "keepalived-vip"
	)

	subnet := distributedAAPSubnet(subnetName)
	vip := &kubeovnv1.Vip{
		Name: vipName,
		Spec: kubeovnv1.VipSpec{
			Namespace: metav1.NamespaceDefault,
			Subnet:    subnetName,
			Selector:  []string{"app: keepalived"},
		},
		Status: kubeovnv1.VipStatus{
			V4ip: "192.168.255.100",
			Mac:  "2e:a5:9b:20:42:d2",
		},
	}
	fakeController := newVipParentsTestController(t, subnet, vip, keepalivedAAPPod(subnetName, vipName, "node-1"))
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	primaryPort := "vip:" + vipName + ":ipv4"
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPort(primaryPort, subnetName, vip.Status.V4ip).Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortAddresses(primaryPort, vip.Status.Mac+" "+vip.Status.V4ip).Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortVirtualParents(primaryPort, "keepalived-0.default").Return(nil)
	mockOvnClient.EXPECT().ListPortGroups(map[string]string{
		"subnet":         subnetName,
		"node":           "",
		networkPolicyKey: "",
	}).Return([]ovnnb.PortGroup{
		{Name: "public.subnet.node.1", ExternalIDs: map[string]string{"node": "node-1"}},
		{Name: "public.subnet.node.2", ExternalIDs: map[string]string{"node": "node-2"}},
	}, nil)
	mockOvnClient.EXPECT().PortGroupAddPorts("public.subnet.node.1", primaryPort).Return(nil)
	mockOvnClient.EXPECT().RemovePortFromPortGroups(primaryPort, "public.subnet.node.2").Return(nil)

	require.NoError(t, ctrl.handleUpdateVirtualParents(vipName))
}

func TestHandleUpdateVirtualParentsSplitsDualStackVipPorts(t *testing.T) {
	const (
		subnetName = "public-subnet-dual"
		vipName    = "keepalived-vip-dual"
	)

	subnet := distributedAAPSubnet(subnetName)
	vip := &kubeovnv1.Vip{
		Name: vipName,
		Spec: kubeovnv1.VipSpec{
			Namespace: metav1.NamespaceDefault,
			Subnet:    subnetName,
			Selector:  []string{"app: keepalived"},
		},
		Status: kubeovnv1.VipStatus{
			V4ip: "192.168.255.100",
			V6ip: "2001:db8:1203:9::f",
			Mac:  "2e:a5:9b:20:42:d2",
		},
	}
	fakeController := newVipParentsTestController(t, subnet, vip, keepalivedAAPPod(subnetName, vipName, "node-1"))
	ctrl := fakeController.fakeController
	primaryPort := "vip:" + vipName + ":ipv4"
	secondaryPort := "vip:" + vipName + ":ipv6"
	mockOvnClient := fakeController.mockOvnClient
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPort(primaryPort, subnetName, "192.168.255.100").Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortAddresses(primaryPort, "2e:a5:9b:20:42:d2 192.168.255.100").Return(nil)
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPort(secondaryPort, subnetName, "2001:db8:1203:9::f").Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortAddresses(secondaryPort, "2e:a5:9b:20:42:d2 2001:db8:1203:9::f").Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortVirtualParents(primaryPort, "keepalived-0.default").Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortVirtualParents(secondaryPort, "keepalived-0.default").Return(nil)
	mockOvnClient.EXPECT().ListPortGroups(map[string]string{
		"subnet":         subnetName,
		"node":           "",
		networkPolicyKey: "",
	}).Return([]ovnnb.PortGroup{
		{Name: "public.subnet.dual.node.1", ExternalIDs: map[string]string{"node": "node-1"}},
		{Name: "public.subnet.dual.node.2", ExternalIDs: map[string]string{"node": "node-2"}},
	}, nil)
	mockOvnClient.EXPECT().PortGroupAddPorts("public.subnet.dual.node.1", primaryPort).Return(nil)
	mockOvnClient.EXPECT().PortGroupAddPorts("public.subnet.dual.node.1", secondaryPort).Return(nil)
	mockOvnClient.EXPECT().RemovePortFromPortGroups(primaryPort, "public.subnet.dual.node.2").Return(nil)
	mockOvnClient.EXPECT().RemovePortFromPortGroups(secondaryPort, "public.subnet.dual.node.2").Return(nil)

	require.NoError(t, ctrl.handleUpdateVirtualParents(vipName))
}

func TestHandleUpdateVirtualParentsRemovesStalePortGroups(t *testing.T) {
	const (
		subnetName = "public-subnet"
		vipName    = "keepalived-vip"
	)

	subnet := distributedAAPSubnet(subnetName)
	vip := &kubeovnv1.Vip{
		Name: vipName,
		Spec: kubeovnv1.VipSpec{
			Namespace: metav1.NamespaceDefault,
			Subnet:    subnetName,
			Selector:  []string{"app: keepalived"},
		},
		Status: kubeovnv1.VipStatus{
			V4ip: "192.168.255.100",
			Mac:  "2e:a5:9b:20:42:d2",
		},
	}
	fakeController := newVipParentsTestController(t, subnet, vip)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	primaryPort := "vip:" + vipName + ":ipv4"
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPort(primaryPort, subnetName, vip.Status.V4ip).Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortAddresses(primaryPort, vip.Status.Mac+" "+vip.Status.V4ip).Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortVirtualParents(primaryPort, "").Return(nil)
	mockOvnClient.EXPECT().ListPortGroups(map[string]string{
		"subnet":         subnetName,
		"node":           "",
		networkPolicyKey: "",
	}).Return([]ovnnb.PortGroup{
		{Name: "public.subnet.node.1", ExternalIDs: map[string]string{"node": "node-1"}},
		{Name: "public.subnet.node.2", ExternalIDs: map[string]string{"node": "node-2"}},
	}, nil)
	mockOvnClient.EXPECT().RemovePortFromPortGroups(primaryPort, "public.subnet.node.1", "public.subnet.node.2").Return(nil)

	require.NoError(t, ctrl.handleUpdateVirtualParents(vipName))
}

func TestHandleUpdateVirtualParentsSkipsAddressesWithoutMAC(t *testing.T) {
	const (
		subnetName = "public-subnet"
		vipName    = "keepalived-vip"
	)

	subnet := distributedAAPSubnet(subnetName)
	vip := &kubeovnv1.Vip{
		Name: vipName,
		Spec: kubeovnv1.VipSpec{
			Namespace: metav1.NamespaceDefault,
			Subnet:    subnetName,
			Selector:  []string{"app: keepalived"},
		},
		Status: kubeovnv1.VipStatus{
			V4ip: "192.168.255.100",
		},
	}
	fakeController := newVipParentsTestController(t, subnet, vip, keepalivedAAPPod(subnetName, vipName, "node-1"))
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	primaryPort := "vip:" + vipName + ":ipv4"
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPort(primaryPort, subnetName, vip.Status.V4ip).Return(nil)
	mockOvnClient.EXPECT().SetVirtualLogicalSwitchPortVirtualParents(primaryPort, "keepalived-0.default").Return(nil)
	mockOvnClient.EXPECT().ListPortGroups(map[string]string{
		"subnet":         subnetName,
		"node":           "",
		networkPolicyKey: "",
	}).Return([]ovnnb.PortGroup{
		{Name: "public.subnet.node.1", ExternalIDs: map[string]string{"node": "node-1"}},
	}, nil)
	mockOvnClient.EXPECT().PortGroupAddPorts("public.subnet.node.1", primaryPort).Return(nil)

	require.NoError(t, ctrl.handleUpdateVirtualParents(vipName))
}

func TestHandleAddVirtualIP_SwitchLBRuleCreatesNoLsp(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "test-subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Gateway:   "10.0.0.1",
			Protocol:  kubeovnv1.ProtocolIPv4,
			Provider:  util.OvnProvider,
			Vpc:       "test-vpc",
		},
	}
	vip := &kubeovnv1.Vip{
		Name: "test-switch-lb-vip",
		Spec: kubeovnv1.VipSpec{
			Namespace: "default",
			Subnet:    subnet.Name,
			Type:      util.SwitchLBRuleVip,
			V4ip:      "10.0.0.50",
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{vip},
		Vpcs:    []*kubeovnv1.Vpc{{Name: subnet.Spec.Vpc, Status: kubeovnv1.VpcStatus{Router: "test-router"}}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	const gatewayMac = "00:00:00:00:00:01"
	require.NoError(t, ctrl.ipam.RecordGatewayMAC(subnet.Name, gatewayMac))

	// The vip gets no lsp and its IPAM-assigned mac is only recorded in the CR. The subnet
	// router port answers ARP for it, see syncSwitchLBVipArpProxy, and must do so before the
	// vip turns ready: the proxy is set from the address that is not in the lister yet.
	// the legacy lsp is only removed after the proxy is in place
	gomock.InOrder(
		fc.mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy("test-subnet-test-router", []string{"10.0.0.50"}).Return(nil),
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)).Return(nil),
	)
	require.NoError(t, ctrl.handleAddVirtualIP(vip.Name))

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, got.Status.Mac)
	require.NotEqual(t, gatewayMac, got.Status.Mac)
}

// TestHandleAddVirtualIP_SwitchLBRuleRepairsStaleGatewayMac covers vips created before
// the own-mac fix: their Status.Mac and lsp mac were left equal to the subnet gateway
// mac. On the next reconcile they must be repaired with a freshly allocated mac,
// keeping the same IP.
func TestHandleAddVirtualIP_SwitchLBRuleRepairsStaleGatewayMac(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "test-subnet-repair",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.1.0/24",
			Gateway:   "10.0.1.1",
			Protocol:  kubeovnv1.ProtocolIPv4,
			Provider:  util.OvnProvider,
			Vpc:       "test-vpc",
		},
	}
	const gatewayMac = "00:00:00:00:00:02"
	vip := &kubeovnv1.Vip{
		Name: "test-switch-lb-vip-repair",
		Spec: kubeovnv1.VipSpec{
			Namespace: "default",
			Subnet:    subnet.Name,
			Type:      util.SwitchLBRuleVip,
			V4ip:      "10.0.1.50",
			// A real pre-fix vip has Spec.MacAddress set to the gateway mac too, since
			// the old createOrUpdateVipCR wrote it there; the repair must not let this
			// stale value leak back into the reallocation.
			MacAddress: gatewayMac,
		},
		Status: kubeovnv1.VipStatus{
			V4ip: "10.0.1.50",
			Mac:  gatewayMac,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{vip},
		Vpcs:    []*kubeovnv1.Vpc{{Name: subnet.Spec.Vpc, Status: kubeovnv1.VpcStatus{Router: "test-router"}}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))

	portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
	// Simulate the pre-fix state: on a controller restart, init.go re-registers the vip's
	// nic in ipam using its (stale) Status.Mac before the subnet controller has recorded
	// the real gateway mac, so the registration itself does not see a conflict.
	_, _, _, err = ctrl.ipam.GetStaticAddress(vip.Name, portName, vip.Status.V4ip, &vip.Status.Mac, subnet.Name, false)
	require.NoError(t, err)
	require.NoError(t, ctrl.ipam.RecordGatewayMAC(subnet.Name, gatewayMac))

	// the repaired vip keeps its legacy lsp with the colliding mac until it is removed here
	gomock.InOrder(
		fc.mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy("test-subnet-repair-test-router", []string{"10.0.1.50"}).Return(nil),
		fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)).Return(nil),
	)
	require.NoError(t, ctrl.handleAddVirtualIP(vip.Name))

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, vip.Status.V4ip, got.Status.V4ip)
	require.NotEqual(t, gatewayMac, got.Status.Mac)
	// Virtual parent (re)creation for the repaired vip is deferred to the dedicated queue.
	require.Equal(t, 1, ctrl.updateVirtualParentsQueue.Len())
}

// TestHandleAddVirtualIP_SwitchLBRuleRepairRetriesUntilGatewayMacKnown covers a
// controller restart where this vip's queue entry is processed before subnet
// reconciliation has called RecordGatewayMAC. The repair must not be silently
// skipped (RecordGatewayMAC never re-enqueues vips), so it must return an error
// so the caller retries.
func TestHandleAddVirtualIP_SwitchLBRuleRepairRetriesUntilGatewayMacKnown(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "test-subnet-repair-no-gw-mac",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.2.0/24",
			Gateway:   "10.0.2.1",
			Protocol:  kubeovnv1.ProtocolIPv4,
			Provider:  util.OvnProvider,
			Vpc:       "test-vpc",
		},
	}
	const staleMac = "00:00:00:00:00:03"
	vip := &kubeovnv1.Vip{
		Name: "test-switch-lb-vip-repair-no-gw-mac",
		Spec: kubeovnv1.VipSpec{
			Namespace:  "default",
			Subnet:     subnet.Name,
			Type:       util.SwitchLBRuleVip,
			V4ip:       "10.0.2.50",
			MacAddress: staleMac,
		},
		Status: kubeovnv1.VipStatus{
			V4ip: "10.0.2.50",
			Mac:  staleMac,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{vip},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))
	// Deliberately do not call RecordGatewayMAC, simulating subnet reconciliation
	// not having run yet.

	require.Error(t, ctrl.handleAddVirtualIP(vip.Name))

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, staleMac, got.Status.Mac)
}

func TestHandleAddVirtualIP_SwitchLBRuleRepairNotSilentlySkippedWhenIPAMSubnetUnregistered(t *testing.T) {
	t.Parallel()

	const staleMac = "00:00:00:00:00:04"
	subnet := &kubeovnv1.Subnet{
		Name: "test-subnet-repair-ipam-unregistered",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.3.0/24",
			Gateway:   "10.0.3.1",
			Protocol:  kubeovnv1.ProtocolIPv4,
			Provider:  util.OvnProvider,
			Vpc:       "test-vpc",
		},
		Status: kubeovnv1.SubnetStatus{GatewayMAC: staleMac},
	}
	vip := &kubeovnv1.Vip{
		Name: "test-switch-lb-vip-repair-ipam-unregistered",
		Spec: kubeovnv1.VipSpec{
			Namespace:  "default",
			Subnet:     subnet.Name,
			Type:       util.SwitchLBRuleVip,
			V4ip:       "10.0.3.50",
			MacAddress: staleMac,
		},
		Status: kubeovnv1.VipStatus{
			V4ip: "10.0.3.50",
			Mac:  staleMac,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{vip},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	// no ctrl.ipam.AddOrUpdateSubnet call: ipam hasn't registered this subnet yet.

	require.Error(t, ctrl.handleAddVirtualIP(vip.Name))

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, staleMac, got.Status.Mac)
}

func newSwitchLBVipTestController(t *testing.T, subnet *kubeovnv1.Subnet, vips ...*kubeovnv1.Vip) *fakeController {
	t.Helper()
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		// the router name differs from the vpc name on purpose: the router port is named after the router
		Vpcs: []*kubeovnv1.Vpc{{Name: subnet.Spec.Vpc, Status: kubeovnv1.VpcStatus{Router: "foo-router"}}},
	})
	require.NoError(t, err)
	vipIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, vip := range vips {
		require.NoError(t, vipIndexer.Add(vip))
	}
	fakeController.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(vipIndexer)
	return fakeController
}

func switchLBVip(name, subnet, v4ip, v6ip string) *kubeovnv1.Vip {
	return &kubeovnv1.Vip{
		Name:   name,
		Spec:   kubeovnv1.VipSpec{Namespace: "ns", Subnet: subnet, Type: util.SwitchLBRuleVip},
		Status: kubeovnv1.VipStatus{V4ip: v4ip, V6ip: v6ip, Mac: "00:00:00:00:00:01"},
	}
}

func TestSyncSwitchLBVipArpProxyCollectsSwitchLBVipsOfSubnet(t *testing.T) {
	const subnetName = "foo-subnet"
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Vpc: "foo-vpc"},
	}
	deleting := switchLBVip("deleting", subnetName, "10.0.1.9", "")
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	otherType := switchLBVip("other-type", subnetName, "10.0.1.8", "")
	otherType.Spec.Type = ""

	fakeController := newSwitchLBVipTestController(t, subnet,
		switchLBVip("b", subnetName, "10.0.1.3", "fd00::3"),
		switchLBVip("a", subnetName, "10.0.1.2", ""),
		switchLBVip("other-subnet", "bar-subnet", "10.0.2.2", ""),
		deleting,
		otherType,
	)
	fakeController.mockOvnClient.EXPECT().
		SetLogicalSwitchPortArpProxy("foo-subnet-foo-router", []string{"10.0.1.2", "10.0.1.3", "fd00::3"}).
		Return(nil)

	require.NoError(t, fakeController.fakeController.syncSwitchLBVipArpProxy(subnetName))
}

func TestSyncSwitchLBVipArpProxyClearsOptionWithoutVips(t *testing.T) {
	const subnetName = "foo-subnet"
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Vpc: "foo-vpc"},
	}
	fakeController := newSwitchLBVipTestController(t, subnet)
	mockOvnClient := fakeController.mockOvnClient

	t.Run("router port exists", func(t *testing.T) {
		mockOvnClient.EXPECT().LogicalSwitchPortExists("foo-subnet-foo-router").Return(true, nil)
		mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy("foo-subnet-foo-router", []string(nil)).Return(nil)
		require.NoError(t, fakeController.fakeController.syncSwitchLBVipArpProxy(subnetName))
	})

	t.Run("router port does not exist", func(t *testing.T) {
		mockOvnClient.EXPECT().LogicalSwitchPortExists("foo-subnet-foo-router").Return(false, nil)
		require.NoError(t, fakeController.fakeController.syncSwitchLBVipArpProxy(subnetName))
	})
}

func TestReconcileSwitchLBVipPortSetsProxyBeforeDeletingStalePort(t *testing.T) {
	const subnetName = "foo-subnet"
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Vpc: "foo-vpc"},
	}
	vip := switchLBVip("a", subnetName, "10.0.1.2", "")
	fakeController := newSwitchLBVipTestController(t, subnet, vip)
	mockOvnClient := fakeController.mockOvnClient

	gomock.InOrder(
		mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy("foo-subnet-foo-router", []string{"10.0.1.2"}).Return(nil),
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)).Return(nil),
	)

	require.NoError(t, fakeController.fakeController.reconcileSwitchLBVipPort(vip))
}

func TestSyncSwitchLBVipArpProxyFailsOnMissingVpc(t *testing.T) {
	const subnetName = "foo-subnet"
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Vpc: "gone-vpc"},
	}
	vip := switchLBVip("a", subnetName, "10.0.1.2", "")
	fakeController := newSwitchLBVipTestController(t, subnet, vip)
	fakeController.fakeController.vpcsLister = kubeovnlisters.NewVpcLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))

	require.Error(t, fakeController.fakeController.syncSwitchLBVipArpProxy(subnetName))
	// the stale lsp must stay: DeleteLogicalSwitchPort has no expectation, so a call fails the test
	require.Error(t, fakeController.fakeController.reconcileSwitchLBVipPort(vip))
}

func TestSyncSwitchLBVipArpProxyIncludesExtraIPs(t *testing.T) {
	const subnetName = "foo-subnet"
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Vpc: "foo-vpc"},
	}
	fakeController := newSwitchLBVipTestController(t, subnet, switchLBVip("a", subnetName, "10.0.1.2", ""))
	// 10.0.1.2 is already known by the lister and must not be listed twice
	fakeController.mockOvnClient.EXPECT().
		SetLogicalSwitchPortArpProxy("foo-subnet-foo-router", []string{"10.0.1.2", "10.0.1.3", "fd00::3"}).
		Return(nil)

	require.NoError(t, fakeController.fakeController.syncSwitchLBVipArpProxy(subnetName, "fd00::3", "10.0.1.3", "", "10.0.1.2"))
}

func TestHandleDeletingVipSyncsArpProxyBeforeRemovingFinalizer(t *testing.T) {
	const subnetName = "foo-subnet"
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Vpc: "foo-vpc"},
	}
	vip := switchLBVip("a", subnetName, "10.0.1.2", "")
	vip.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	vip.Finalizers = []string{util.KubeOVNControllerFinalizer}
	fakeController := newSwitchLBVipTestController(t, subnet, vip)
	ctrl := fakeController.fakeController
	ctrl.updateSubnetStatusQueue = newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil)
	defer ctrl.updateSubnetStatusQueue.ShutDown()
	_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Create(t.Context(), vip.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	mockOvnClient := fakeController.mockOvnClient

	// the deleting vip is not collected any more, so its address is dropped from the router port
	mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Return(nil).AnyTimes()
	gomock.InOrder(
		mockOvnClient.EXPECT().LogicalSwitchPortExists("foo-subnet-foo-router").Return(true, nil),
		mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy("foo-subnet-foo-router", []string(nil)).Return(nil),
	)
	mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	require.NoError(t, ctrl.handleDeletingVip(vip.Name, vip))

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, got.Finalizers)
}

func TestHandleDeletingVipKeepsAddressUntilCleanupSucceeds(t *testing.T) {
	const (
		subnetName = "foo-subnet"
		vipIP      = "10.0.1.2"
		vipMac     = "00:00:00:00:00:01"
		routerPort = "foo-subnet-foo-router"
	)
	// the vip holds the only allocatable address, so any other allocation fails until it is released
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock:  "10.0.1.0/30",
			Gateway:    "10.0.1.1",
			ExcludeIps: []string{"10.0.1.1"},
			Provider:   util.OvnProvider,
			Vpc:        "foo-vpc",
		},
	}
	vip := switchLBVip("a", subnetName, vipIP, "")
	vip.Spec.AttachSubnets = []string{"attached-subnet"}
	vip.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	vip.Finalizers = []string{util.KubeOVNControllerFinalizer}
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{vip},
		Vpcs: []*kubeovnv1.Vpc{{
			Name:   subnet.Spec.Vpc,
			Status: kubeovnv1.VpcStatus{Router: "foo-router", TCPLoadBalancer: "foo-tcp-lb"},
		}},
	})
	require.NoError(t, err)
	ctrl := fakeController.fakeController
	ctrl.updateSubnetStatusQueue = newTypedRateLimitingQueue[string]("UpdateSubnetStatus", nil)
	defer ctrl.updateSubnetStatusQueue.ShutDown()
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnetName, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, subnet.Spec.ExcludeIps))
	mac := vipMac
	portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
	_, _, _, err = ctrl.ipam.GetStaticAddress(vip.Name, portName, vipIP, &mac, subnetName, true)
	require.NoError(t, err)

	mockOvnClient := fakeController.mockOvnClient
	mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Return(nil).AnyTimes()
	mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	detach := func(err error) *gomock.Call {
		return mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("attached-subnet", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"foo-tcp-lb"}).
			Return(err)
	}
	clearProxy := func(err error) *gomock.Call {
		return mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy(routerPort, []string(nil)).Return(err)
	}
	mockOvnClient.EXPECT().LogicalSwitchPortExists(routerPort).Return(true, nil).Times(2)
	errDetach, errProxy := errors.New("detach failed"), errors.New("arp proxy failed")
	gomock.InOrder(
		detach(errDetach),
		detach(nil), clearProxy(errProxy),
		detach(nil), clearProxy(nil),
	)

	for _, cleanupErr := range []error{errDetach, errProxy} {
		require.ErrorIs(t, ctrl.handleDeletingVip(vip.Name, vip), cleanupErr)
		_, _, _, err = ctrl.ipam.GetRandomAddress("other", "other", nil, subnetName, "", nil, true)
		require.ErrorIs(t, err, ipam.ErrNoAvailable, "address of the vip must stay allocated after: %v", cleanupErr)
	}

	require.NoError(t, ctrl.handleDeletingVip(vip.Name, vip))
	v4ip, _, _, err := ctrl.ipam.GetRandomAddress("other", "other", nil, subnetName, "", nil, true)
	require.NoError(t, err)
	require.Equal(t, vipIP, v4ip)
}

func TestSyncSwitchLBVipArpProxyKeepsVipsMissingFromStaleLister(t *testing.T) {
	const subnetName = "foo-subnet"
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Vpc: "foo-vpc"},
	}
	// vip a has been written to the api server, but its status has not reached the lister yet
	staleA := switchLBVip("a", subnetName, "", "")
	fakeController := newSwitchLBVipTestController(t, subnet, staleA)
	fakeController.mockOvnClient.EXPECT().
		SetLogicalSwitchPortArpProxy("foo-subnet-foo-router", []string{"10.0.1.3"}).
		Return(nil)
	require.NoError(t, fakeController.fakeController.syncSwitchLBVipArpProxy(subnetName, "10.0.1.3"))

	// the status event of a reaches the lister: the rebuilt list holds both addresses again
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(switchLBVip("a", subnetName, "10.0.1.2", "")))
	require.NoError(t, indexer.Add(switchLBVip("b", subnetName, "10.0.1.3", "")))
	fakeController.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
	fakeController.mockOvnClient.EXPECT().
		SetLogicalSwitchPortArpProxy("foo-subnet-foo-router", []string{"10.0.1.2", "10.0.1.3"}).
		Return(nil)
	require.NoError(t, fakeController.fakeController.syncSwitchLBVipArpProxy(subnetName))
}

func TestEnqueueUpdateVirtualIPOnSwitchLBVipStatusChange(t *testing.T) {
	queue := newTypedRateLimitingQueue[string]("UpdateVirtualIP", nil)
	defer queue.ShutDown()
	parentsQueue := newTypedRateLimitingQueue[string]("UpdateVirtualParents", nil)
	defer parentsQueue.ShutDown()
	ctrl := &Controller{updateVirtualIPQueue: queue, updateVirtualParentsQueue: parentsQueue}

	t.Run("switch lb vip", func(t *testing.T) {
		oldVip := &kubeovnv1.Vip{Name: "lb-vip", Spec: kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, V4ip: "10.0.1.2"}}
		newVip := oldVip.DeepCopy()
		newVip.Status.V4ip = "10.0.1.2"

		ctrl.enqueueUpdateVirtualIP(oldVip, newVip)
		require.Equal(t, 1, queue.Len())
		key, _ := queue.Get()
		require.Equal(t, "lb-vip", key)
		queue.Done(key)
	})

	t.Run("other vip", func(t *testing.T) {
		oldVip := &kubeovnv1.Vip{Name: "plain-vip", Spec: kubeovnv1.VipSpec{V4ip: "10.0.1.3"}}
		newVip := oldVip.DeepCopy()
		newVip.Status.V4ip = "10.0.1.3"

		ctrl.enqueueUpdateVirtualIP(oldVip, newVip)
		require.Zero(t, queue.Len())
	})
}

func newStaticSwitchLBVipUpdateTest(t *testing.T) (*fakeController, *kubeovnv1.Vip) {
	t.Helper()
	subnet := &kubeovnv1.Subnet{
		Name: "test-subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Gateway:   "10.0.0.1",
			Protocol:  kubeovnv1.ProtocolIPv4,
			Provider:  util.OvnProvider,
			Vpc:       "test-vpc",
		},
	}
	// a static vip allowed by the webhook: its ip is only in the spec, nothing is assigned yet
	vip := &kubeovnv1.Vip{
		Name: "static-switch-lb-vip",
		Spec: kubeovnv1.VipSpec{
			Namespace: "default",
			Subnet:    subnet.Name,
			Type:      util.SwitchLBRuleVip,
			V4ip:      "10.0.0.60",
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{vip},
		Vpcs:    []*kubeovnv1.Vpc{{Name: subnet.Spec.Vpc, Status: kubeovnv1.VpcStatus{Router: "test-router"}}},
	})
	require.NoError(t, err)
	return fc, vip
}

func TestHandleUpdateVirtualIP_StaticSwitchLBVipSetsProxyBeforeStatus(t *testing.T) {
	fc, vip := newStaticSwitchLBVipUpdateTest(t)
	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient

	// The lister keeps the snapshot without status for the whole handler, as an informer that has
	// not caught up does. Every write of the proxy has to hold the address of the vip.
	var proxies [][]string
	statusEmptyAtFirstWrite := false
	mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy("test-subnet-test-router", gomock.Any()).
		DoAndReturn(func(_ string, ips []string) error {
			if len(proxies) == 0 {
				got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
				require.NoError(t, err)
				statusEmptyAtFirstWrite = got.Status.V4ip == ""
			}
			proxies = append(proxies, slices.Clone(ips))
			return nil
		}).MinTimes(1)
	mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Return(nil).AnyTimes()

	require.NoError(t, ctrl.handleUpdateVirtualIP(vip.Name))

	// the proxy is set while the vip is not ready yet: its status has no address
	require.True(t, statusEmptyAtFirstWrite)
	for _, proxy := range proxies {
		require.Equal(t, []string{"10.0.0.60"}, proxy)
	}
	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, vip.Spec.V4ip, got.Status.V4ip)
}

func TestHandleUpdateVirtualIP_StaticSwitchLBVipStaysNotReadyWhenProxyFails(t *testing.T) {
	fc, vip := newStaticSwitchLBVipUpdateTest(t)
	ctrl := fc.fakeController

	fc.mockOvnClient.EXPECT().SetLogicalSwitchPortArpProxy("test-subnet-test-router", []string{"10.0.0.60"}).
		Return(errors.New("ovn failure"))

	require.Error(t, ctrl.handleUpdateVirtualIP(vip.Name))

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, got.Status.V4ip, "a vip must not turn ready while its router port proxy is missing")
	require.Empty(t, got.Finalizers)
}
