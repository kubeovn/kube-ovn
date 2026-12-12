package frr

import (
	"bytes"
	"net/netip"
	"testing"
	"text/template"

	"github.com/stretchr/testify/require"
)

func TestVpcEgressGatewayBGPConfig(t *testing.T) {
	tmpl, err := template.New("frr").Parse(frrConfigTemplate)
	require.NoError(t, err)

	legacy := Config{LocalASN: "65000", PeerASN: "65001", RouterID: "10.0.0.2", Neighbours: []string{"192.0.2.1"}}
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, legacy))
	require.Contains(t, rendered.String(), "redistribute connected\n    redistribute kernel")

	routed := legacy
	routed.Neighbours = []string{"192.0.2.1", "2001:db8:1::1"}
	routed.ReturnPrefixesIPv4 = []string{"10.0.10.0/24"}
	routed.ReturnPrefixesIPv6 = []string{"fd00:10::/64"}
	rendered.Reset()
	require.NoError(t, tmpl.Execute(&rendered, routed))
	require.Contains(t, rendered.String(), "ip prefix-list VEG-RETURN-V4 permit 10.0.10.0/24")
	require.Contains(t, rendered.String(), "ipv6 prefix-list VEG-RETURN-V6 permit fd00:10::/64")
	require.Contains(t, rendered.String(), "address-family ipv4 unicast\n    network 10.0.10.0/24\n    neighbor 192.0.2.1 activate")
	require.Contains(t, rendered.String(), "address-family ipv6 unicast\n    network fd00:10::/64\n    neighbor 2001:db8:1::1 activate")
	require.NotContains(t, rendered.String(), "redistribute ")
}

func TestVpcEgressGatewayBGPRouterIDUsesIPv4PodIP(t *testing.T) {
	t.Setenv("POD_IPS", "fd00::2,10.0.0.2")
	require.Equal(t, "10.0.0.2", routerIDForPodIP(getFirstPodIP()))
}

func TestVpcEgressGatewayBGPRouterIDWithIPv6PodIP(t *testing.T) {
	t.Setenv("POD_IPS", "fd00::2")
	t.Setenv("POD_IP", "")
	routerID := routerIDForPodIP(getFirstPodIP())
	require.True(t, netip.MustParseAddr(routerID).Is4())
	require.Equal(t, routerID, routerIDForPodIP("fd00:0::2"))
	require.NotEqual(t, routerID, routerIDForPodIP("fd00::3"))
}
