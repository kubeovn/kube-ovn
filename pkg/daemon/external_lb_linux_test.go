package daemon

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientfake "k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlisters "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestExternalLBKernelProtection(t *testing.T) {
	require.ErrorContains(t, protectExternalLBInterface(nil, kubeovnv1.ProtocolIPv4), "no link index")
	for _, tt := range []struct {
		name string
		ipv4 bool
		ipv6 bool
	}{
		{name: "IPv4", ipv4: true},
		{name: "IPv6", ipv6: true},
		{name: "dual stack", ipv4: true, ipv6: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			protocol := kubeovnv1.ProtocolIPv4
			if tt.ipv6 && !tt.ipv4 {
				protocol = kubeovnv1.ProtocolIPv6
			} else if tt.ipv6 {
				protocol = kubeovnv1.ProtocolDual
			}
			require.Equal(t, tt.ipv4, externalLBUsesIPv4(protocol))
			require.Equal(t, tt.ipv6, externalLBUsesIPv6(protocol))
		})
	}

	request := externalLBInterfaceSysctlRequest(17)
	require.Len(t, request.Data, 2)
	require.Equal(t, uint16(unix.RTM_SETLINK), request.Type)
	require.NotEmpty(t, request.Serialize())
	attrs, err := nl.ParseRouteAttr(request.Serialize()[unix.SizeofNlMsghdr+unix.SizeofIfInfomsg:])
	require.NoError(t, err)
	require.Len(t, attrs, 1)
	require.Equal(t, uint16(unix.IFLA_AF_SPEC), attrs[0].Attr.Type)
	families, err := nl.ParseRouteAttr(attrs[0].Value)
	require.NoError(t, err)
	require.Len(t, families, 1)
	require.Equal(t, uint16(unix.AF_INET), families[0].Attr.Type)
	ipv4, err := nl.ParseRouteAttr(families[0].Value)
	require.NoError(t, err)
	require.Len(t, ipv4, 1)
	require.Equal(t, uint16(unix.IFLA_INET_CONF),
		ipv4[0].Attr.Type&^(unix.NLA_F_NESTED|unix.NLA_F_NET_BYTEORDER))
	settings, err := nl.ParseRouteAttr(ipv4[0].Value)
	require.NoError(t, err)
	require.Len(t, settings, 4)
}

func TestExternalLBAddressRemoval(t *testing.T) {
	link := &netlink.Dummy{Name: "mlb0"}
	mac := util.ExternalLBInterfaceMAC("node1", "uid")
	var calls []string
	ops := externalLBLinkOperations{
		setMAC: func(_ netlink.Link, actual net.HardwareAddr) error {
			require.Equal(t, mac, actual)
			calls = append(calls, "mac")
			return nil
		},
		listAddresses: func(_ netlink.Link, family int) ([]netlink.Addr, error) {
			require.Equal(t, netlink.FAMILY_ALL, family)
			return []netlink.Addr{{IPNet: &net.IPNet{IP: net.ParseIP("192.0.2.1"), Mask: net.CIDRMask(24, 32)}}, {IPNet: &net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}}}, nil
		},
		deleteAddress: func(_ netlink.Link, address *netlink.Addr) error {
			calls = append(calls, address.IP.String())
			return nil
		},
		setUp: func(netlink.Link) error { calls = append(calls, "up"); return nil },
	}
	require.NoError(t, reconcileExternalLBLink(link, mac, kubeovnv1.ProtocolIPv4, ops))
	require.Equal(t, []string{"mac", "192.0.2.1", "fe80::1", "up"}, calls)
	calls = nil
	denied := errors.New("address deletion denied")
	ops.deleteAddress = func(netlink.Link, *netlink.Addr) error { return denied }
	require.ErrorIs(t, reconcileExternalLBLink(link, mac, kubeovnv1.ProtocolIPv4, ops), denied)
	require.Equal(t, []string{"mac"}, calls, "never mark up after failing to remove an address")
}

func TestExternalLBIPv6NDPLinkLocalAddress(t *testing.T) {
	mac := net.HardwareAddr{0x02, 0x33, 0xad, 0x8d, 0x94, 0xbd}
	linkLocal := externalLBLinkLocalAddress(mac)
	require.Equal(t, "fe80::33:adff:fe8d:94bd/64", linkLocal.String())

	link := &netlink.Dummy{Name: "mlb0"}
	unrelated := netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP("198.51.100.1"), Mask: net.CIDRMask(32, 32)}}
	extraLinkLocal := netlink.Addr{IPNet: &net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}}
	expected := netlink.Addr{IPNet: linkLocal}
	addresses := []netlink.Addr{unrelated, expected, extraLinkLocal}
	var deleted []string
	var added []string
	var setup bool
	ops := externalLBLinkOperations{
		setMAC: func(netlink.Link, net.HardwareAddr) error { return nil },
		listAddresses: func(netlink.Link, int) ([]netlink.Addr, error) {
			return addresses, nil
		},
		deleteAddress: func(_ netlink.Link, address *netlink.Addr) error {
			deleted = append(deleted, address.IP.String())
			return nil
		},
		addAddress: func(_ netlink.Link, address *netlink.Addr) error {
			added = append(added, address.IPNet.String())
			return nil
		},
		setUp: func(netlink.Link) error { setup = true; return nil },
	}

	require.NoError(t, reconcileExternalLBLink(link, mac, kubeovnv1.ProtocolIPv6, ops))
	require.Equal(t, []string{"198.51.100.1", "fe80::1"}, deleted)
	require.Empty(t, added, "an existing Stable NDP link-local address should not be replaced")
	require.True(t, setup)

	addresses = nil
	deleted, setup = nil, false
	require.NoError(t, reconcileExternalLBLink(link, mac, kubeovnv1.ProtocolDual, ops))
	require.Empty(t, deleted)
	require.Equal(t, []string{"fe80::33:adff:fe8d:94bd/64"}, added)
	require.True(t, setup)
}

func TestExternalLBNodeEligibility(t *testing.T) {
	vlans := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	providers := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	pn := &kubeovnv1.ProviderNetwork{Name: "provider"}
	vlan := &kubeovnv1.Vlan{Name: "vlan", Spec: kubeovnv1.VlanSpec{Provider: pn.Name}}
	require.NoError(t, vlans.Add(vlan))
	require.NoError(t, providers.Add(pn))
	c := &Controller{config: &Configuration{ClusterRouter: "configured-default"}, vlansLister: kubeovnlisters.NewVlanLister(vlans), providerNetworksLister: kubeovnlisters.NewProviderNetworkLister(providers)}
	subnet := &kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{ExternalLBInterface: "mlb0", EnableExternalLBAddress: true, Vlan: "vlan", Vpc: "configured-default", CIDRBlock: "192.0.2.0/24"}}
	node := &v1.Node{Name: "node1", Labels: map[string]string{"provider.provider-network.kubernetes.io/ready": "true"}}
	subnet.Status.Ready("Reconciled", "")
	eligible, err := c.externalLBNodeEligible(node, subnet)
	require.NoError(t, err)
	require.False(t, eligible, "unprocessed VLAN cannot advertise")
	pn = pn.DeepCopy()
	pn.Status.Vlans = []string{vlan.Name}
	require.NoError(t, providers.Update(pn))
	subnet.Status.NotReady("ExternalLBDisabled", "externalLBInterface requires --enable-lb")
	eligible, err = c.externalLBNodeEligible(node, subnet)
	require.NoError(t, err)
	require.False(t, eligible, "a subnet that is not ready cannot advertise")
	subnet.Status.Ready("Reconciled", "")
	eligible, err = c.externalLBNodeEligible(node, subnet)
	require.NoError(t, err)
	require.True(t, eligible)
	vlan = vlan.DeepCopy()
	vlan.Status.Conflict = true
	require.NoError(t, vlans.Update(vlan))
	eligible, err = c.externalLBNodeEligible(node, subnet)
	require.NoError(t, err)
	require.False(t, eligible, "a conflict overrides a cached provider readiness label")
	vlan = vlan.DeepCopy()
	vlan.Status.Conflict = false
	require.NoError(t, vlans.Update(vlan))
	pn = pn.DeepCopy()
	pn.DeletionTimestamp = new(metav1.Now())
	require.NoError(t, providers.Update(pn))
	eligible, err = c.externalLBNodeEligible(node, subnet)
	require.NoError(t, err)
	require.False(t, eligible, "a terminating provider cannot advertise")
	pn = pn.DeepCopy()
	pn.DeletionTimestamp = nil
	pn.Spec.ExcludeNodes = []string{node.Name}
	require.NoError(t, providers.Update(pn))
	eligible, err = c.externalLBNodeEligible(node, subnet)
	require.NoError(t, err)
	require.False(t, eligible)
	pn = pn.DeepCopy()
	pn.Spec.ExcludeNodes = nil
	require.NoError(t, providers.Update(pn))
	node.Labels = nil
	eligible, err = c.externalLBNodeEligible(node, subnet)
	require.NoError(t, err)
	require.False(t, eligible)
}

func TestExternalLBPrunesLegacyFlows(t *testing.T) {
	c := &Controller{flowCache: map[string]map[string]LbServiceRules{"br-provider": {
		"legacy": {SubnetName: "legacy"}, "localport": {SubnetName: "localport"}, "deleted": {SubnetName: "deleted"},
	}}, flowChan: make(chan struct{}, 1)}
	c.pruneExternalLBFlows([]*kubeovnv1.Subnet{
		{Name: "legacy", Spec: kubeovnv1.SubnetSpec{EnableExternalLBAddress: true}},
		{Name: "localport", Spec: kubeovnv1.SubnetSpec{EnableExternalLBAddress: true, ExternalLBInterface: "mlb0"}},
	})
	require.Len(t, c.flowCache["br-provider"], 1)
	require.Contains(t, c.flowCache["br-provider"], "legacy")
	require.Len(t, c.flowChan, 1)
}

func TestExternalLBRemovesServiceFlowsAfterSubnetDeletion(t *testing.T) {
	service := &v1.Service{Annotations: map[string]string{util.ServiceExternalIPFromSubnetAnnotation: "deleted"}, Spec: v1.ServiceSpec{Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}}, Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "192.0.2.100"}}}}}
	rule := genLBServiceRules(service, "br-provider", "eth1", "02:00:00:00:00:01", "deleted")[0]
	c := &Controller{flowCache: map[string]map[string]LbServiceRules{"br-provider": {buildFlowKey(flowKindUnderlayService, rule.IP, rule.Port, rule.Protocol, ""): rule}}}
	add, remove, err := c.diffExternalLBServiceRules(service, service, false)
	require.NoError(t, err)
	require.Empty(t, add)
	require.Equal(t, []LbServiceRules{rule}, remove)
}

func TestExternalLBRejectsForeignOVSInterface(t *testing.T) {
	c := &Controller{vswitchTables: flowInterfaceProvider{"mlb0": &vswitch.Interface{Name: "mlb0", Type: "internal"}}}
	subnet := &kubeovnv1.Subnet{Name: "underlay", Spec: kubeovnv1.SubnetSpec{ExternalLBInterface: "mlb0"}}
	require.ErrorContains(t, c.ensureExternalLBInterface(subnet), "not owned")
}

func TestExternalLBPreservesForeignOVSPort(t *testing.T) {
	c := &Controller{vswitchTables: &bridgePortProvider{ports: []vswitch.Port{{Name: "mlb0"}}}}
	require.ErrorContains(t, c.deleteExternalLBInterface("mlb0"), "refusing to delete foreign")
}

func TestExternalLBDuplicateInterfaceWithdrawsReadiness(t *testing.T) {
	nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	subnets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	vlans := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	providers := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	node := &v1.Node{Name: "node1", Labels: map[string]string{
		"provider.provider-network.kubernetes.io/ready": "true", util.ExternalLBReadyLabel("mlb0"): "true",
	}}
	require.NoError(t, nodes.Add(node))
	require.NoError(t, vlans.Add(&kubeovnv1.Vlan{Name: "vlan", Spec: kubeovnv1.VlanSpec{Provider: "provider"}}))
	require.NoError(t, providers.Add(&kubeovnv1.ProviderNetwork{Name: "provider"}))
	for _, name := range []string{"subnet1", "subnet2"} {
		require.NoError(t, subnets.Add(&kubeovnv1.Subnet{Name: name, Spec: kubeovnv1.SubnetSpec{
			ExternalLBInterface: "mlb0", EnableExternalLBAddress: true, Vlan: "vlan", CIDRBlock: "192.0.2.0/24",
		}}))
	}
	client := clientfake.NewClientset(node)
	c := &Controller{
		config:      &Configuration{NodeName: node.Name, KubeClient: client},
		nodesLister: corelisters.NewNodeLister(nodes), subnetsLister: kubeovnlisters.NewSubnetLister(subnets),
		vlansLister: kubeovnlisters.NewVlanLister(vlans), providerNetworksLister: kubeovnlisters.NewProviderNetworkLister(providers),
		vswitchTables: flowInterfaceProvider{},
	}
	require.ErrorContains(t, c.reconcileExternalLBInterfaces(), "multiple subnets")
	updated, err := client.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, updated.Labels[util.ExternalLBReadyLabel("mlb0")])
	require.Equal(t, "true", updated.Labels["provider.provider-network.kubernetes.io/ready"])
}

func TestExternalLBUpdatesServiceFlowInPlace(t *testing.T) {
	subnets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	vlans := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	providers := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	const subnetName, providerName, nic = "underlay", "provider", "eth1"
	const newMAC = "02:00:00:00:00:02"
	require.NoError(t, subnets.Add(&kubeovnv1.Subnet{
		Name: subnetName, Spec: kubeovnv1.SubnetSpec{Vlan: "vlan", EnableExternalLBAddress: true},
		Status: kubeovnv1.SubnetStatus{U2OInterconnectionMAC: newMAC},
	}))
	require.NoError(t, vlans.Add(&kubeovnv1.Vlan{Name: "vlan", Spec: kubeovnv1.VlanSpec{Provider: providerName}}))
	require.NoError(t, providers.Add(&kubeovnv1.ProviderNetwork{
		Name: providerName, Spec: kubeovnv1.ProviderNetworkSpec{DefaultInterface: nic},
	}))
	service := &v1.Service{
		Annotations: map[string]string{util.ServiceExternalIPFromSubnetAnnotation: subnetName},
		Spec:        v1.ServiceSpec{Ports: []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}}},
		Status:      v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "192.0.2.100"}}}},
	}
	bridge := util.ExternalBridgeName(providerName)
	oldFlow := genLBServiceRules(service, bridge, nic, "02:00:00:00:00:01", subnetName)[0]
	key := buildFlowKey(flowKindUnderlayService, oldFlow.IP, oldFlow.Port, oldFlow.Protocol, "")
	c := &Controller{
		config:        &Configuration{NodeName: "node1"},
		subnetsLister: kubeovnlisters.NewSubnetLister(subnets), vlansLister: kubeovnlisters.NewVlanLister(vlans),
		providerNetworksLister: kubeovnlisters.NewProviderNetworkLister(providers),
		vswitchTables: flowInterfaceProvider{
			nic:                                 {Name: nic, Ofport: new(1)},
			"patch-localnet.underlay-to-br-int": {Name: "patch-localnet.underlay-to-br-int", Ofport: new(2)},
		},
		flowCache: map[string]map[string]LbServiceRules{bridge: {key: oldFlow}},
		flowChan:  make(chan struct{}, 1),
	}
	require.NoError(t, c.reconcileServices(&serviceEvent{oldObj: service, newObj: service}))
	require.Equal(t, newMAC, c.flowCache[bridge][key].DstMac)
}
