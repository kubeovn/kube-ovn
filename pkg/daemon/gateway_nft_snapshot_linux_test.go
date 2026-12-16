package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/knftables"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestBuildNFTServiceSnapshot(t *testing.T) {
	service := &corev1.Service{
		Name: "web", Namespace: "default",
		Spec: corev1.ServiceSpec{
			ClusterIPs:            []string{"10.96.0.10", "fd00:10:96::10"},
			ExternalIPs:           []string{"192.0.2.10"},
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyLocal,
			Ports: []corev1.ServicePort{{
				Protocol: corev1.ProtocolSCTP,
				Port:     90,
				NodePort: 30090,
			}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{
			Ingress: []corev1.LoadBalancerIngress{{IP: "198.51.100.10"}},
		}},
	}

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol: kubeovnv1.ProtocolDual,
		Services: []*corev1.Service{service},
	})
	require.NoError(t, err)

	v4 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family)
	require.Contains(t, v4.ClusterIPPorts, nftAddressPort{Address: "10.96.0.10", Protocol: "sctp", Port: 90})
	require.Contains(t, v4.ServiceVIPPorts, nftAddressPort{Address: "192.0.2.10", Protocol: "sctp", Port: 90})
	require.Contains(t, v4.ServiceVIPPorts, nftAddressPort{Address: "198.51.100.10", Protocol: "sctp", Port: 90})
	require.Contains(t, v4.LocalNodePorts, nftProtocolPort{Protocol: "sctp", Port: 30090})

	v6 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv6Family)
	require.Contains(t, v6.ClusterIPPorts, nftAddressPort{Address: "fd00:10:96::10", Protocol: "sctp", Port: 90})
	require.Contains(t, v6.LocalNodePorts, nftProtocolPort{Protocol: "sctp", Port: 30090})
}

func TestBuildNFTGatewaySnapshot(t *testing.T) {
	distributed := &kubeovnv1.Subnet{
		Name: "distributed", UID: types.UID("uid-distributed"),
		Spec: kubeovnv1.SubnetSpec{
			Vpc:         util.DefaultVpc,
			Protocol:    kubeovnv1.ProtocolDual,
			CIDRBlock:   "10.16.0.0/24,fd00:10:16::/120",
			GatewayType: kubeovnv1.GWDistributedType,
			NatOutgoing: true,
		},
		Status: kubeovnv1.SubnetStatus{NatOutgoingPolicyRules: []kubeovnv1.NatOutgoingPolicyRuleStatus{{
			RuleID: "rule-1",
			Match:  kubeovnv1.NatOutGoingPolicyMatch{SrcIPs: "10.16.0.10,fd00:10:16::10", DstIPs: "0.0.0.0/0,::/0"},
			Action: "nat",
		}}},
	}
	centralized := &kubeovnv1.Subnet{
		Name: "centralized", UID: types.UID("uid-centralized"),
		Spec: kubeovnv1.SubnetSpec{
			Vpc:         util.DefaultVpc,
			Protocol:    kubeovnv1.ProtocolIPv4,
			CIDRBlock:   "10.17.0.0/24",
			GatewayType: kubeovnv1.GWCentralizedType,
			GatewayNode: "node-a:192.168.1.10",
			NatOutgoing: true,
		},
		Status: kubeovnv1.SubnetStatus{ActivateGateway: "node-a"},
	}
	nodes := []*corev1.Node{
		{
			Name: "node-a",
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.10"},
				{Type: corev1.NodeInternalIP, Address: "fd00::10"},
			}},
		},
		{
			Name: "node-b",
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.11"},
				{Type: corev1.NodeInternalIP, Address: "fd00::11"},
			}},
		},
	}
	tproxyPod := &corev1.Pod{
		Name: "probe", Namespace: "default", UID: "uid-probe",
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			StartupProbe: &corev1.Probe{
				HTTPGet: &corev1.HTTPGetAction{Port: intstr.FromInt32(8081)},
			},
			LivenessProbe: &corev1.Probe{
				TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)},
			},
		}}},
		Status: corev1.PodStatus{PodIPs: []corev1.PodIP{{IP: "10.30.0.2"}, {IP: "fd00:30::2"}}},
	}
	for _, ip := range []string{"10.30.0.2", "fd00:30::2"} {
		key := util.JoinHostPort(ip, 8080)
		customVPCPodTCPProbeIPPort.Store(key, tcpProbeResult{podUID: tproxyPod.UID, reachable: true})
		t.Cleanup(func() { customVPCPodTCPProbeIPPort.Delete(key) })
	}

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:       kubeovnv1.ProtocolDual,
		ClusterRouter:  util.DefaultVpc,
		NodeName:       "node-a",
		Subnets:        []*kubeovnv1.Subnet{centralized, distributed, distributed.DeepCopy()},
		Nodes:          nodes,
		TProxyPods:     []*corev1.Pod{tproxyPod},
		LocalAddresses: []string{"127.0.0.1", "192.168.1.10", "::1", "fd00::10"},
	})
	require.NoError(t, err)

	v4 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family)
	require.Equal(t, "192.168.1.10", v4.NodeInternalIP)
	require.Equal(t, []string{"192.168.1.10"}, v4.NodeIPs)
	require.Equal(t, []string{"192.168.1.11"}, v4.OtherNodeIPs)
	require.Equal(t, []string{"10.16.0.0/24", "10.17.0.0/24"}, v4.Subnets)
	require.Equal(t, []string{"10.16.0.0/24", "10.17.0.0/24"}, v4.NATSubnets)
	require.Equal(t, []string{"10.16.0.0/24"}, v4.DistributedGWSubnets)
	require.Contains(t, v4.NATPolicies, nftNATPolicy{
		SubnetCIDR: "10.16.0.0/24",
		RuleID:     "rule-1",
		SrcIPs:     []string{"10.16.0.10"},
		DstIPs:     []string{"0.0.0.0/0"},
		Action:     "nat",
	})
	require.Contains(t, v4.CentralizedSNATs, nftCentralizedSNAT{CIDR: "10.17.0.0/24", IP: "192.168.1.10"})
	require.Contains(t, v4.TProxyTargets, nftTProxyTarget{Address: "10.30.0.2", Port: 8080})
	require.Contains(t, v4.TProxyTargets, nftTProxyTarget{Address: "10.30.0.2", Port: 8081})
	require.Len(t, v4.SubnetCounters, 2)

	v6 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv6Family)
	require.Equal(t, "fd00::10", v6.NodeInternalIP)
	require.Equal(t, []string{"fd00::10"}, v6.NodeIPs)
	require.Equal(t, []string{"fd00::11"}, v6.OtherNodeIPs)
	require.Equal(t, []string{"fd00:10:16::/120"}, v6.Subnets)
	require.Contains(t, v6.TProxyTargets, nftTProxyTarget{Address: "fd00:30::2", Port: 8080})
	require.Contains(t, v6.TProxyTargets, nftTProxyTarget{Address: "fd00:30::2", Port: 8081})
}

func TestBuildNFTGatewaySnapshotForNonPrimaryCNI(t *testing.T) {
	service := &corev1.Service{
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.96.0.10",
			Ports:     []corev1.ServicePort{{Port: 80}},
		},
	}
	service.Name = "service"
	service.Namespace = "default"
	subnet := &kubeovnv1.Subnet{
		Spec: kubeovnv1.SubnetSpec{
			Vpc:         util.DefaultVpc,
			CIDRBlock:   "10.16.0.0/16",
			NatOutgoing: true,
		},
	}
	subnet.Name = "nat-outgoing"
	subnet.UID = "nat-outgoing-uid"

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:        kubeovnv1.ProtocolIPv4,
		ClusterRouter:   util.DefaultVpc,
		Services:        []*corev1.Service{service},
		Subnets:         []*kubeovnv1.Subnet{subnet},
		DisableServices: true,
	})
	require.NoError(t, err)
	require.Len(t, snapshot.Families, 1)

	family := snapshot.Families[0]
	require.Empty(t, family.ClusterIPPorts)
	require.Empty(t, family.HostServiceVIPPorts)
	require.Empty(t, family.ServiceVIPPorts)
	require.Equal(t, []string{"10.16.0.0/16"}, family.NATSubnets)
}

func TestBuildNFTGatewaySnapshotOmitsUnreachableTCPProbe(t *testing.T) {
	pod := &corev1.Pod{
		Name: "probe", Namespace: "default", UID: "uid-probe",
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			ReadinessProbe: &corev1.Probe{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}},
		}}},
		Status: corev1.PodStatus{PodIPs: []corev1.PodIP{{IP: "10.30.0.2"}, {IP: "fd00:30::2"}}},
	}
	for _, ip := range []string{"10.30.0.2", "fd00:30::2"} {
		key := util.JoinHostPort(ip, 8080)
		customVPCPodTCPProbeIPPort.Store(key, tcpProbeResult{podUID: pod.UID})
		t.Cleanup(func() { customVPCPodTCPProbeIPPort.Delete(key) })
	}

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:   kubeovnv1.ProtocolDual,
		TProxyPods: []*corev1.Pod{pod},
	})
	require.NoError(t, err)
	require.Empty(t, nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family).TProxyTargets)
	require.Empty(t, nftFamilySnapshotForTest(t, snapshot, knftables.IPv6Family).TProxyTargets)
}

func TestBuildNFTGatewaySnapshotPreservesNATPolicyOrder(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "ordered", UID: types.UID("uid-ordered"),
		Spec: kubeovnv1.SubnetSpec{
			Vpc:         util.DefaultVpc,
			CIDRBlock:   "10.18.0.0/24",
			GatewayType: kubeovnv1.GWDistributedType,
			NatOutgoing: true,
		},
		Status: kubeovnv1.SubnetStatus{NatOutgoingPolicyRules: []kubeovnv1.NatOutgoingPolicyRuleStatus{
			{
				RuleID: "z-rule",
				Match:  kubeovnv1.NatOutGoingPolicyMatch{DstIPs: "192.0.2.0/24"},
				Action: "forward",
			},
			{
				RuleID: "a-rule",
				Match:  kubeovnv1.NatOutGoingPolicyMatch{DstIPs: "0.0.0.0/0"},
				Action: "nat",
			},
		}},
	}

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:      kubeovnv1.ProtocolIPv4,
		ClusterRouter: util.DefaultVpc,
		Subnets:       []*kubeovnv1.Subnet{subnet},
	})
	require.NoError(t, err)

	v4 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family)
	require.Equal(t, []string{"z-rule", "a-rule"}, []string{v4.NATPolicies[0].RuleID, v4.NATPolicies[1].RuleID})
}

func TestBuildNFTGatewaySnapshotSkipsEmptyNATPolicyMatch(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "empty-match", UID: types.UID("uid-empty-match"),
		Spec: kubeovnv1.SubnetSpec{
			Vpc:         util.DefaultVpc,
			CIDRBlock:   "10.19.0.0/24",
			GatewayType: kubeovnv1.GWDistributedType,
			NatOutgoing: true,
		},
		Status: kubeovnv1.SubnetStatus{NatOutgoingPolicyRules: []kubeovnv1.NatOutgoingPolicyRuleStatus{{
			RuleID: "empty",
			Action: "nat",
		}}},
	}

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:      kubeovnv1.ProtocolIPv4,
		ClusterRouter: util.DefaultVpc,
		Subnets:       []*kubeovnv1.Subnet{subnet},
	})
	require.NoError(t, err)

	v4 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family)
	require.Empty(t, v4.NATPolicies)
}

func TestBuildNFTGatewaySnapshotCompactsOverlappingNATPolicyAddresses(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "overlap", UID: types.UID("uid-overlap"),
		Spec: kubeovnv1.SubnetSpec{
			Vpc:         util.DefaultVpc,
			CIDRBlock:   "10.18.0.0/24",
			GatewayType: kubeovnv1.GWDistributedType,
			NatOutgoing: true,
		},
		Status: kubeovnv1.SubnetStatus{NatOutgoingPolicyRules: []kubeovnv1.NatOutgoingPolicyRuleStatus{{
			RuleID: "rule-overlap",
			Match: kubeovnv1.NatOutGoingPolicyMatch{
				SrcIPs: "10.0.0.0/8,10.1.0.0/16,10.1.2.3",
			},
			Action: util.NatPolicyRuleActionNat,
		}}},
	}

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:      kubeovnv1.ProtocolIPv4,
		ClusterRouter: util.DefaultVpc,
		Subnets:       []*kubeovnv1.Subnet{subnet},
	})
	require.NoError(t, err)
	v4 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family)
	require.Equal(t, []string{"10.0.0.0/8"}, v4.NATPolicies[0].SrcIPs)
}

func nftFamilySnapshotForTest(t *testing.T, snapshot gatewayNFTSnapshot, family knftables.Family) nftFamilySnapshot {
	t.Helper()
	for _, item := range snapshot.Families {
		if item.Family == family {
			return item
		}
	}
	require.FailNow(t, "nftables family not found", string(family))
	return nftFamilySnapshot{}
}

func TestBuildNFTGatewaySnapshot_MultiEncapNodes(t *testing.T) {
	nodeSelf := &corev1.Node{
		Name: "node-self",
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.100"},
			},
		},
	}
	nodePeer := &corev1.Node{
		Name: "node-peer",
		Annotations: map[string]string{
			util.NodeNetworksAnnotation: `{"storage": "10.0.1.200", "v6net": "fd00::200"}`,
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.200"},
			},
		},
	}

	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:        kubeovnv1.ProtocolDual,
		NodeName:        "node-self",
		Nodes:           []*corev1.Node{nodeSelf, nodePeer},
		TunnelPort:      6081,
		TunnelRemoteIPs: []string{"10.0.1.200", "fd00::200"},
	})
	require.NoError(t, err)

	v4 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family)
	require.Equal(t, "192.168.1.100", v4.NodeInternalIP)
	require.Equal(t, 6081, v4.TunnelPort)
	require.NotContains(t, v4.OtherNodeIPs, "192.168.1.100")
	require.Equal(t, []string{"192.168.1.200"}, v4.OtherNodeIPs)
	require.Contains(t, v4.TunnelRemoteIPs, "10.0.1.200")

	v6 := nftFamilySnapshotForTest(t, snapshot, knftables.IPv6Family)
	require.Equal(t, 6081, v6.TunnelPort)
	require.Empty(t, v6.OtherNodeIPs)
	require.Equal(t, []string{"fd00::200"}, v6.TunnelRemoteIPs)
}

func TestNFTSnapshotTunnelRemoteAddresses(t *testing.T) {
	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:        kubeovnv1.ProtocolDual,
		TunnelRemoteIPs: []string{"172.18.0.2", "fd00::2", "172.18.0.2"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"172.18.0.2"}, nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family).TunnelRemoteIPs)
	require.Equal(t, []string{"fd00::2"}, nftFamilySnapshotForTest(t, snapshot, knftables.IPv6Family).TunnelRemoteIPs)
}

func TestNFTSnapshotLocalEncapAddresses(t *testing.T) {
	snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
		Protocol:       kubeovnv1.ProtocolDual,
		LocalAddresses: []string{"192.0.2.99", "2001:db8::99"}, // Service VIPs are not tunnel addresses.
		LocalEncapIPs:  []string{"192.0.2.10", "2001:db8::10", "192.0.2.10"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"192.0.2.10"}, nftFamilySnapshotForTest(t, snapshot, knftables.IPv4Family).LocalEncapIPs)
	require.Equal(t, []string{"2001:db8::10"}, nftFamilySnapshotForTest(t, snapshot, knftables.IPv6Family).LocalEncapIPs)
	clone := cloneGatewayNFTSnapshot(snapshot)
	snapshot.Families[0].LocalEncapIPs[0] = "192.0.2.20"
	require.Equal(t, []string{"192.0.2.10"}, clone.Families[0].LocalEncapIPs)
}

func TestNFTSnapshotMixedOverlayAndTunnelFamilies(t *testing.T) {
	for _, tc := range []struct {
		overlay string
		local   string
		peer    string
		outer   knftables.Family
	}{
		{kubeovnv1.ProtocolIPv6, "192.0.2.10", "192.0.2.20", knftables.IPv4Family},
		{kubeovnv1.ProtocolIPv4, "2001:db8::10", "2001:db8::20", knftables.IPv6Family},
	} {
		t.Run(tc.overlay+"-overlay-"+string(tc.outer)+"-tunnel", func(t *testing.T) {
			snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
				Protocol: tc.overlay, TunnelPort: 6081,
				LocalEncapIPs: []string{tc.local}, TunnelRemoteIPs: []string{tc.peer},
			})
			require.NoError(t, err)
			outer := nftFamilySnapshotForTest(t, snapshot, tc.outer)
			require.True(t, outer.TunnelOnly)
			require.Equal(t, []string{tc.local}, outer.LocalEncapIPs)
			require.Equal(t, []string{tc.peer}, outer.TunnelRemoteIPs)
			dump := newNFTGatewayBackendForTest(knftables.NewFake("", "")).renderFull(snapshot).String()
			require.Contains(t, dump, "add rule "+string(tc.outer)+" kube-ovn raw-prerouting udp dport 6081")
			require.NotContains(t, dump, "add rule "+string(tc.outer)+" kube-ovn nat-postrouting")
		})
	}

	// When TunnelPort == 0 (e.g. VLAN, STT or NOTRACK disabled), TunnelOnly families must not be added
	t.Run("tunnel-disabled-skips-tunnel-only-families", func(t *testing.T) {
		snapshot, err := buildNFTGatewaySnapshot(nftSnapshotInput{
			Protocol:      kubeovnv1.ProtocolIPv4,
			TunnelPort:    0,
			LocalEncapIPs: []string{"2001:db8::10"},
		})
		require.NoError(t, err)
		require.Len(t, snapshot.Families, 1)
		require.Equal(t, knftables.IPv4Family, snapshot.Families[0].Family)
		require.False(t, snapshot.Families[0].TunnelOnly)
	})
}
