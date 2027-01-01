package control

import (
	"os"
	"strings"
	"testing"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Run before webhook registration so that a rejection can only come from the API server.
func TestCRDValidations(t *testing.T) {
	path := os.Getenv("FABRIC_TEST_KUBECONFIG")
	if path == "" {
		t.Skip("requires a disposable Kubernetes API server")
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		t.Fatal(err)
	}
	config.QPS, config.Burst = 100, 200
	scheme := runtime.NewScheme()
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	k, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	check := func(t *testing.T, obj client.Object, want string) {
		t.Helper()
		// Keep server defaults and generated fields out of subsequent cases.
		copy := obj.DeepCopyObject().(client.Object)
		copy.SetName("validation")
		err := k.Create(t.Context(), copy, client.DryRunAll)
		if want == "" {
			if err != nil {
				t.Errorf("%T should be valid: %v", obj, err)
			}
			return
		}
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("%T: expected Invalid containing %q, got %v", obj, want, err)
		}
	}
	t.Run("BGP", func(t *testing.T) {
		peer := api.Peer{Address: "192.0.2.2", RemoteASN: 65002, Families: []string{"evpn"}, KeepaliveSeconds: 179}
		fabric := &api.FabricProfile{Spec: api.FabricProfileSpec{LocalASN: 65001, RouterID: "192.0.2.1", Peers: []api.Peer{peer}}}
		fabric.Spec.Peers[0].ImportRTs = []string{"64512:70000", "192.0.2.2:10", "1.2:3"}
		check(t, fabric, "")
		fabric.Spec.Peers[0].ImportRTs = []string{"65000:"}
		check(t, fabric, "importRTs")
		fabric.Spec.Peers[0].ImportRTs = nil
		fabric.Spec.Peers[0].KeepaliveSeconds = 180
		check(t, fabric, "keepaliveSeconds 必须小于")
		fabric.Spec.Peers[0] = peer
		fabric.Spec.Overrides = []api.FabricProfileSpecOverride{{NodeName: "node-a", RouterID: "2001:db8::1"}}
		check(t, fabric, "routerID 必须为 IPv4")
		fabric.Spec.Overrides[0].RouterID = "192.0.2.3"
		fabric.Spec.Peers[0].SourceAddress = peer.Address
		check(t, fabric, "BGP 源地址和对端")
	})
	t.Run("Network", func(t *testing.T) {
		source := api.Source{Interface: "eth0", Address: "192.0.2.10", Family: "IPv4"}
		network := &api.Network{Spec: api.NetworkSpec{
			HostRouting: api.NetworkSpecHostRouting{Mode: "Main"}, FabricRef: "fabric",
			Transports: []api.Transport{{Name: "vx", Source: source, Transit: &api.Transit{VNI: 100, CIDR: "172.20.0.0/24", SecondaryCIDR: "fd00::/64"}}},
			Boundary:   &api.NetworkSpecBoundary{NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "edge"}}, VRF: "edge", Table: 1000, VNI: 101, TransportRef: "vx"},
		}}
		check(t, network, "")
		network.Spec.Boundary.TransportRef = "missing"
		check(t, network, "boundary.transportRef")
		network.Spec.Boundary.TransportRef = "vx"
		network.Spec.Boundary.VNI = 100
		check(t, network, "边界 VNI")
		network.Spec.Boundary = nil
		network.Spec.Transports[0].Source.Family = "IPv6"
		check(t, network, "与 family")
		network.Spec.Transports[0].Source = source
		network.Spec.Transports[0].Transit.SecondaryCIDR = "172.21.0.0/24"
		check(t, network, "必须分属")
		network.Spec.Transports = nil
		network.Spec.RouteProfiles = []api.RouteProfile{{Name: "native", LinkPool: "172.16.0.0/30", Nodes: []api.RouteNode{{
			Node: "node-a", LocalASN: 65001, Source: source, Peers: []api.Peer{{Address: "192.0.2.2", RemoteASN: 65002}},
		}}}}
		check(t, network, "")
		network.Spec.RouteProfiles[0].LinkPool = "172.16.0.0/31"
		check(t, network, "前缀长度不得超过")
	})
	t.Run("Subnet", func(t *testing.T) {
		sub := &api.Subnet{Spec: api.SubnetSpec{
			NetworkRef: "tenant", Type: "L2", TransportRef: "vx", VNI: 10,
			CIDRs:        []string{"10.4.0.0/24", "fd00::/64"},
			DHCP:         &api.DHCP{IPv4: &api.DHCPIPv4{Mode: "OVNNative"}},
			ServiceRange: "10.4.0.16-10.4.0.19", SecondaryServiceRange: "fd00::10/126",
			Gateway: &api.SubnetSpecGateway{Mode: "External", Address: "fd00::1", SecondaryAddress: "10.4.0.1"},
			IPAM:    &api.IPAM{Reserved: []string{"10.4.0.7", "fd00::7"}, Excluded: []string{"10.4.0.8/30"}},
		}}
		check(t, sub, "")
		sub.Spec.IPAM.Excluded = []string{"10.4.0.242-10.4.1.1"}
		check(t, sub, "ipam.excluded 地址范围必须位于子网内")
		sub.Spec.IPAM.Excluded = []string{"fd00::/63"}
		check(t, sub, "ipam.excluded 地址范围必须位于子网内")
		sub.Spec.IPAM.Excluded = nil
		sub.Spec.SecondaryServiceRange = ""
		check(t, sub, "Service 地址池")
		sub.Spec.ServiceRange = ""
		sub.Spec.Gateway.SecondaryAddress = "10.5.0.1"
		check(t, sub, "外部网关 secondaryAddress")
		sub.Spec.Gateway = nil
		check(t, sub, "L2 原生 DHCPv4")
		sub.Spec.DHCP.IPv4.ServerAddressRange = "fd00::3"
		check(t, sub, "DHCPv4 服务地址池")
		sub.Spec.DHCP.IPv4.ServerAddressRange = "10.4.0.3"
		sub.Spec.HostAccess = &api.SubnetSpecHostAccess{Enabled: true}
		check(t, sub, "必须提供 range")
		sub.Spec.HostAccess.Range = "10.4.0.20-fd00::30"
		check(t, sub, "地址池须为")
		sub.Spec.HostAccess.Range = "10.4.0.20-10.4.0.30"
		sub.Spec.Multicast = &api.SubnetSpecMulticast{Mode: "Snooping", QuerierAddress: "10.4.0.2"}
		check(t, sub, "querierMAC")
		sub.Spec.Multicast.QuerierMAC = "02:00:00:00:00:01"
		sub.Spec.Multicast.GroupCIDRs = []string{"239.0.0.0/8", "ff02::/16"}
		check(t, sub, "")
		sub.Spec.Multicast.GroupCIDRs = []string{"192.0.2.0/24"}
		check(t, sub, "组播前缀")
		sub.Spec.Multicast = nil
		sub.Spec.CIDRs[0] = "10.4.0.1/24"
		check(t, sub, "主机位须为零")
		sub.Spec = api.SubnetSpec{Type: "L2", AddressMode: "MACOnly", NetworkRef: "tenant", TransportRef: "vx", VNI: 10, AllowedEtherTypes: []string{"0x88b5"}}
		check(t, sub, "")
	})
	t.Run("EgressPolicy", func(t *testing.T) {
		egress := &api.EgressPolicy{Spec: api.EgressPolicySpec{
			NetworkRef: "tenant", Mode: "Local",
			SNAT:   api.EgressPolicySpecSNAT{Enabled: true, Backend: "OVN", Ownership: "PerGateway", Pool: "203.0.113.20-203.0.113.30"},
			Uplink: &api.EgressPolicySpecUplink{Physnet: "wan", CIDR: "192.0.2.0/24", NextHop: "192.0.2.1", SecondaryCIDR: "2001:db8::/64", SecondaryNextHop: "2001:db8::1"},
		}}
		check(t, egress, "")
		egress.Spec.SNAT.SecondaryPool = "192.0.2.3"
		check(t, egress, "SNAT secondaryPool")
		egress.Spec.SNAT.SecondaryPool = ""
		egress.Spec.Uplink.SecondaryNextHop = ""
		check(t, egress, "必须同时指定")
		egress.Spec.Uplink.SecondaryCIDR = ""
		egress.Spec.Uplink.NextHop = "198.51.100.1"
		check(t, egress, "nextHop 必须位于")
	})
	t.Run("Attachments", func(t *testing.T) {
		ns := metav1.ObjectMeta{Namespace: "research"}
		requests := []api.AddressRequest{
			{Family: "IPv6", Mode: "Static", Primary: true, Address: "fd00::a"},
			{Family: "IPv6", Mode: "Auto", Count: 30},
		}
		binding := &api.NetworkBinding{ObjectMeta: ns, Spec: api.NetworkBindingSpec{
			WorkloadRef: &api.WorkloadRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "app"},
			Attachments: []api.Attachment{{InterfaceName: "eth0", Primary: true, SubnetRef: "shared", AddressRequests: requests}, {InterfaceName: "net1", SubnetRef: "lan"}},
		}}
		check(t, binding, "")
		binding.Spec.Attachments[1].InterfaceName = "lo"
		check(t, binding, "回环接口名")
		binding.Spec.Attachments[1].InterfaceName = "net1"
		binding.Spec.WorkloadRef.Kind = "Job"
		check(t, binding, "工作负载 kind")
		binding.Spec.WorkloadRef = nil
		requests[1].Count = 31
		check(t, binding, "合计最多请求 32")
		requests[1] = api.AddressRequest{Family: "IPv6", Mode: "Static", Address: "fd00:0::a"}
		check(t, binding, "静态 IP 不得重复")
		attachment := &api.PodAttachment{ObjectMeta: ns, Spec: api.PodAttachmentSpec{
			NetworkUID: "net", SubnetUID: "sub", PodUID: "pod", ClaimUID: "claim", InterfaceName: "eth0", AddressMode: "Managed",
		}}
		check(t, attachment, "已解析的地址请求")
		attachment.Spec.AddressMode = "MACOnly"
		check(t, attachment, "")
	})
	t.Run("PodRoutes", func(t *testing.T) {
		ns := metav1.ObjectMeta{Namespace: "research"}
		routes := []api.RouteRule{{Action: "Replace", Dst: "::/0", Via: "SubnetGateway"}, {Action: "Add", Dst: "2001:db8::/64", Via: "fd00::1"}}
		tenant := &api.PodRoutePolicy{ObjectMeta: ns, Spec: api.PodRoutePolicySpec{Routes: routes}}
		cluster := &api.ClusterPodRoutePolicy{Spec: api.ClusterPodRoutePolicySpec{Target: api.RouteTarget{SubnetRef: "shared"}, Routes: routes}}
		for _, policy := range []client.Object{tenant, cluster} {
			check(t, policy, "")
			routes[1].Dst = "fe80::/64"
			check(t, policy, "链路本地路由")
			routes[1].Dst = "0::/0"
			check(t, policy, "目的网段必须唯一")
			routes[1].Dst = "2001:db8::/64"
		}
	})
	t.Run("Allocations", func(t *testing.T) {
		allocation := &api.FabricAllocation{Spec: api.FabricAllocationSpec{Domain: "Table", Key: "1000", Epoch: 1, OwnerUID: "net", Purpose: "vrf"}}
		check(t, allocation, "")
		allocation.Spec.Key = "254"
		check(t, allocation, "路由表编号")
		block := &api.NodeSubnetBlock{Spec: api.NodeSubnetBlockSpec{NetworkUID: "net", SubnetUID: "sub", NodeUID: "node", Epoch: 1, CIDRs: []string{"10.4.0.0/30"}}}
		check(t, block, "前缀长度不得超过")
		state := &api.NodeNetworkState{Spec: api.NodeNetworkStateSpec{
			NetworkUID: "net", NodeUID: "node", Revision: 1, Roles: []string{"Access"}, Dependencies: []api.Revision{{UID: "net", Revision: 1}},
			Subnets:    []api.NodeNetworkStateSpecSubnets{{SubnetUID: "sub", Roles: []string{"Access"}, HostAddresses: []string{"10.4.0.2", "fd00::2"}}},
			Transports: []api.NodeTransport{{Name: "vx", Source: api.Source{Interface: "eth0", Address: "192.0.2.10"}}},
		}}
		check(t, state, "")
		state.Spec.Subnets[0].HostAddresses[1] = "10.4.0.3"
		check(t, state, "每个地址族最多")

		lease := &api.AddressLease{Spec: api.AddressLeaseSpec{
			NetworkUID: "net", SubnetUID: "sub", PodUID: "pod", ClaimUID: "claim", Namespace: "research", AttachmentUID: "nic", NodeUID: "node",
			Epoch: 1, Pool: "pool", Device: "device", SlotEpoch: 1, Address: "10.4.0.6", Family: "IPv4", PrimaryInterface: true,
		}}
		check(t, lease, "")
		lease.Spec.Address = "224.0.0.1"
		check(t, lease, "必须使用单播地址")
		mac := &api.MACLease{Spec: api.MACLeaseSpec{
			NetworkUID: "net", SubnetUID: "sub", PodUID: "pod", ClaimUID: "claim", Namespace: "research", AttachmentUID: "nic", NodeUID: "node",
			Epoch: 1, Pool: "pool", Device: "device", SlotEpoch: 1, BroadcastDomainUID: "sub", MAC: "02:00:00:00:00:07",
		}}
		check(t, mac, "")
		mac.Spec.MAC = "00:00:00:00:00:00"
		check(t, mac, "禁止全零 MAC")
	})
}
