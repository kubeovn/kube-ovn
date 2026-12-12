package util

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

// VpcEgressGatewayConntrackEnabled reports whether the gateway opts into conntrack synchronization.
func VpcEgressGatewayConntrackEnabled(gw *kubeovnv1.VpcEgressGateway) bool {
	return gw.Spec.ConntrackSync != nil && gw.Spec.ConntrackSync.Enabled
}

// ValidateVpcEgressGatewayConntrack checks the forwarding configuration of an opted-in gateway.
func ValidateVpcEgressGatewayConntrack(gw *kubeovnv1.VpcEgressGateway) error {
	if gw.Spec.Replicas < 2 {
		return errors.New("conntrackSync requires at least two replicas")
	}
	if gw.Spec.BgpConf == "" || gw.Spec.EvpnConf != "" || gw.Spec.ExternalNetworkMode == kubeovnv1.ExternalNetworkModePrimaryCNI {
		return errors.New("conntrackSync requires L3 BGP in Attachment mode")
	}
	if len(gw.Spec.Selectors) != 0 || len(gw.Spec.Policies) == 0 {
		return errors.New("conntrackSync requires explicit non-SNAT policies and does not support selectors")
	}
	for _, policy := range gw.Spec.Policies {
		if policy.SNAT {
			return errors.New("conntrackSync with L3 BGP does not support SNAT policies")
		}
	}
	return nil
}

// VpcEgressGatewayConntrackChannel resolves and validates the multicast endpoint on the internal subnet.
func VpcEgressGatewayConntrackChannel(gw *kubeovnv1.VpcEgressGateway, subnet *kubeovnv1.Subnet) (netip.AddrPort, error) {
	ipv4, ipv6 := SplitStringIP(subnet.Spec.CIDRBlock)
	group := gw.Spec.ConntrackSync.MulticastGroup
	if group == "" {
		switch {
		case ipv4 != "":
			group = GenNatGwConntrackSyncGroup(string(gw.UID))
		case ipv6 != "":
			sum := sha256.Sum256([]byte(gw.UID))
			// conntrackd binds the group without a scope ID, so use site scope.
			addr := [16]byte{0xff, 0x15}
			copy(addr[2:], sum[:])
			group = netip.AddrFrom16(addr).String()
		default:
			return netip.AddrPort{}, fmt.Errorf("conntrackSync requires an IP subnet, got %q", subnet.Name)
		}
	}
	addr, err := netip.ParseAddr(group)
	if err != nil || addr.Zone() != "" || !addr.IsMulticast() ||
		(addr.Is4() && addr.IsLinkLocalMulticast()) || (addr.Is6() && !isTransientIPv6Multicast(addr)) {
		return netip.AddrPort{}, fmt.Errorf("conntrackSync.multicastGroup %q must be a usable IPv4 or non-link-local transient IPv6 multicast address", group)
	}
	if addr.Is4() && ipv4 == "" {
		return netip.AddrPort{}, fmt.Errorf("conntrackSync multicast group %q requires IPv4 on internal subnet %q", group, subnet.Name)
	}
	if addr.Is6() && ipv6 == "" {
		return netip.AddrPort{}, fmt.Errorf("conntrackSync multicast group %q requires IPv6 on internal subnet %q", group, subnet.Name)
	}
	port := cmp.Or(gw.Spec.ConntrackSync.Port, NatGwConntrackSyncDefaultPort)
	if port < 1 || port > 65535 {
		return netip.AddrPort{}, fmt.Errorf("conntrackSync.port %d must be between 1 and 65535", port)
	}
	return netip.AddrPortFrom(addr, uint16(port)), nil
}

func isTransientIPv6Multicast(addr netip.Addr) bool {
	switch addr.As16()[1] {
	case 0x13, 0x14, 0x15, 0x18, 0x1e:
		return true
	default:
		return false
	}
}
