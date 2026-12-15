package util

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestValidateVpcEgressGatewayConntrack(t *testing.T) {
	gw := &kubeovnv1.VpcEgressGateway{
		Spec: kubeovnv1.VpcEgressGatewaySpec{
			Replicas:      2,
			BgpConf:       "bgp",
			ExternalVIPs:  []string{"192.0.2.10"},
			Policies:      []kubeovnv1.VpcEgressGatewayPolicy{{SNAT: true, Subnets: []string{"workloads"}}},
			ConntrackSync: &kubeovnv1.VpcEgressGatewayConntrackSyncConfig{Enabled: true},
		},
	}
	require.NoError(t, ValidateVpcEgressGatewayConntrack(gw))

	for _, tc := range []struct {
		name, want string
		mutate     func(*kubeovnv1.VpcEgressGatewaySpec)
	}{
		{"one replica", "two replicas", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.Replicas = 1 }},
		{"zero replicas", "two replicas", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.Replicas = 0 }},
		{"no BGP", "BGP in Attachment", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.BgpConf = "" }},
		{"non-SNAT", "requires every policy to enable SNAT", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.Policies[0].SNAT = false }},
		{"no VIP", "explicit external VIP", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.ExternalVIPs = nil }},
		{"two IPv4 VIPs", "one IPv4 external VIP", func(s *kubeovnv1.VpcEgressGatewaySpec) {
			s.ExternalVIPs = []string{"192.0.2.10", "192.0.2.11"}
		}},
		{"VIP overlaps per-replica address", "overlaps a per-replica external IP", func(s *kubeovnv1.VpcEgressGatewaySpec) {
			s.ExternalIPs = []string{"192.0.2.10"}
		}},
		{"selectors", "selectors", func(s *kubeovnv1.VpcEgressGatewaySpec) {
			s.Selectors = []kubeovnv1.VpcEgressGatewaySelector{{}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := gw.DeepCopy()
			tc.mutate(&candidate.Spec)
			require.ErrorContains(t, ValidateVpcEgressGatewayConntrack(candidate), tc.want)
		})
	}
	evpn := gw.DeepCopy()
	evpn.Spec.EvpnConf = "evpn"
	require.NoError(t, ValidateVpcEgressGatewayConntrack(evpn))
}

func TestVpcEgressGatewayConntrackChannel(t *testing.T) {
	const uid = "gateway-uid"
	for _, tc := range []struct {
		name, cidr, group, want, wantErr string
	}{
		{name: "dual-stack default stays on IPv4", cidr: "10.0.0.0/24,fd00::/64", want: GenNatGwConntrackSyncGroup(uid)},
		{name: "IPv6-only default", cidr: "fd00::/64"},
		{name: "IPv6 address is canonicalized", cidr: "fd00::/64", group: "FF15:0000::42", want: "ff15::42"},
		{name: "explicit IPv6 on dual stack", cidr: "10.0.0.0/24,fd00::/64", group: "ff15::42", want: "ff15::42"},
		{name: "IPv4 is required for IPv4 group", cidr: "fd00::/64", group: "239.1.2.3", wantErr: "requires IPv4"},
		{name: "IPv6 is required for IPv6 group", cidr: "10.0.0.0/24", group: "ff15::42", wantErr: "requires IPv6"},
		{name: "IPv6 control group is reserved", cidr: "fd00::/64", group: "ff02::1", wantErr: "non-link-local transient IPv6"},
		{name: "IPv6 link-local group requires a scope ID", cidr: "fd00::/64", group: "ff12::42", wantErr: "non-link-local transient IPv6"},
		{name: "IPv4 control group is reserved", cidr: "10.0.0.0/24", group: "224.0.0.10", wantErr: "non-link-local transient IPv6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subnet := &kubeovnv1.Subnet{Name: "internal", Spec: kubeovnv1.SubnetSpec{CIDRBlock: tc.cidr}}
			gw := &kubeovnv1.VpcEgressGateway{UID: uid, Spec: kubeovnv1.VpcEgressGatewaySpec{
				ConntrackSync: &kubeovnv1.VpcEgressGatewayConntrackSyncConfig{Enabled: true, MulticastGroup: tc.group},
			}}
			channel, err := VpcEgressGatewayConntrackChannel(gw, subnet)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 3780, channel.Port())
			if tc.want == "" {
				require.True(t, netip.MustParsePrefix("ff15::/16").Contains(channel.Addr()))
				same, err := VpcEgressGatewayConntrackChannel(gw, subnet)
				require.NoError(t, err)
				require.Equal(t, channel, same)
				gw.UID = "another-gateway"
				other, err := VpcEgressGatewayConntrackChannel(gw, subnet)
				require.NoError(t, err)
				require.NotEqual(t, channel, other)
			} else {
				require.Equal(t, tc.want, channel.Addr().String())
			}
		})
	}
}

func TestIPPoolContainsAddress(t *testing.T) {
	entries := []string{"192.0.2.1", "198.51.100.0/24", "203.0.113.10..203.0.113.20"}
	for _, address := range []string{"192.0.2.1", "198.51.100.42", "203.0.113.10", "203.0.113.20"} {
		require.True(t, IPPoolContainsAddress(entries, netip.MustParseAddr(address)), address)
	}
	for _, address := range []string{"192.0.2.2", "198.51.101.1", "203.0.113.9", "203.0.113.21"} {
		require.False(t, IPPoolContainsAddress(entries, netip.MustParseAddr(address)), address)
	}
}
