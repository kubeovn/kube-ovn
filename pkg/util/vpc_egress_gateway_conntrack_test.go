package util

import (
	"testing"

	"github.com/stretchr/testify/require"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestValidateVpcEgressGatewayConntrack(t *testing.T) {
	subnet := &kubeovnv1.Subnet{Name: "internal", Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24,fd00::/64"}}
	gw := &kubeovnv1.VpcEgressGateway{
		Spec: kubeovnv1.VpcEgressGatewaySpec{
			Replicas:      2,
			BgpConf:       "bgp",
			Policies:      []kubeovnv1.VpcEgressGatewayPolicy{{Subnets: []string{"workloads"}}},
			ConntrackSync: &kubeovnv1.VpcEgressGatewayConntrackSyncConfig{Enabled: true},
		},
	}
	require.NoError(t, ValidateVpcEgressGatewayConntrack(gw, subnet))

	for _, tc := range []struct {
		name, want string
		mutate     func(*kubeovnv1.VpcEgressGatewaySpec)
	}{
		{"one replica", "two replicas", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.Replicas = 1 }},
		{"zero replicas", "two replicas", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.Replicas = 0 }},
		{"no BGP", "L3 BGP", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.BgpConf = "" }},
		{"EVPN", "L3 BGP", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.EvpnConf = "evpn" }},
		{"SNAT", "SNAT policies", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.Policies[0].SNAT = true }},
		{"selectors", "selectors", func(s *kubeovnv1.VpcEgressGatewaySpec) {
			s.Selectors = []kubeovnv1.VpcEgressGatewaySelector{{}}
		}},
		{"IPv6 group", "IPv4 multicast", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.ConntrackSync.MulticastGroup = "ff02::1" }},
		{"link-local group", "IPv4 multicast", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.ConntrackSync.MulticastGroup = "224.0.0.10" }},
		{"invalid port", "between 1 and 65535", func(s *kubeovnv1.VpcEgressGatewaySpec) { s.ConntrackSync.Port = 65536 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := gw.DeepCopy()
			tc.mutate(&candidate.Spec)
			require.ErrorContains(t, ValidateVpcEgressGatewayConntrack(candidate, subnet), tc.want)
		})
	}
	subnet.Spec.CIDRBlock = "fd00::/64"
	require.ErrorContains(t, ValidateVpcEgressGatewayConntrack(gw, subnet), "requires IPv4")
	gw.Spec.ConntrackSync = nil
	require.NoError(t, ValidateVpcEgressGatewayConntrack(gw, subnet))
}
