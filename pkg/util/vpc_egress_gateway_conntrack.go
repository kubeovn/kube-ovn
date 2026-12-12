package util

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

// VpcEgressGatewayConntrackEnabled reports whether the gateway opts into conntrack synchronization.
func VpcEgressGatewayConntrackEnabled(gw *kubeovnv1.VpcEgressGateway) bool {
	return gw.Spec.ConntrackSync != nil && gw.Spec.ConntrackSync.Enabled
}

// VpcEgressGatewayConntrackChannel returns the multicast group and UDP port for an opted-in gateway.
func VpcEgressGatewayConntrackChannel(gw *kubeovnv1.VpcEgressGateway) (string, int32) {
	group := gw.Spec.ConntrackSync.MulticastGroup
	if group == "" {
		group = GenNatGwConntrackSyncGroup(string(gw.UID))
	}
	return group, cmp.Or(gw.Spec.ConntrackSync.Port, NatGwConntrackSyncDefaultPort)
}

// ValidateVpcEgressGatewayConntrack checks whether an opted-in gateway can synchronize state.
func ValidateVpcEgressGatewayConntrack(gw *kubeovnv1.VpcEgressGateway, subnet *kubeovnv1.Subnet) error {
	if !VpcEgressGatewayConntrackEnabled(gw) {
		return nil
	}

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
	if subnet != nil {
		if err := ValidateVpcEgressGatewayConntrackSubnet(subnet); err != nil {
			return err
		}
	}
	group, port := VpcEgressGatewayConntrackChannel(gw)
	addr, err := netip.ParseAddr(group)
	if err != nil || !addr.Is4() || !addr.IsMulticast() || addr.IsLinkLocalMulticast() {
		return fmt.Errorf("conntrackSync.multicastGroup %q must be a usable IPv4 multicast address", group)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("conntrackSync.port %d must be between 1 and 65535", port)
	}
	return nil
}

// ValidateVpcEgressGatewayConntrackSubnet checks whether the internal subnet supports IPv4 multicast transport.
func ValidateVpcEgressGatewayConntrackSubnet(subnet *kubeovnv1.Subnet) error {
	if ipv4, _ := SplitStringIP(subnet.Spec.CIDRBlock); ipv4 == "" {
		return fmt.Errorf("conntrackSync requires IPv4 on internal subnet %q", subnet.Name)
	}
	return nil
}
