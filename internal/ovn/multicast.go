package ovn

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const multicastData = "ip4.mcast || ip6.mcast"

func localRelay(seg model.Segment) bool {
	m := seg.Spec.Multicast
	return seg.Spec.Type == "L3" && m != nil && m.Mode == "LocalRelay"
}

// Ingress from an LR is admitted only if both subnets selected each other.
// The source match uses node blocks, preventing replication of remote traffic.
func relayMatches(s model.Snapshot, dst model.Segment) ([]string, error) {
	var allowed []string
	to := dst.Spec.Multicast
	for _, src := range s.Segments {
		if !localRelay(src) || src.Router != dst.Router || src.Switch == dst.Switch {
			continue
		}
		from := src.Spec.Multicast
		if !slices.Contains(from.DestinationSubnets, dst.Name) || !slices.Contains(to.DestinationSubnets, src.Name) {
			continue
		}
		for _, block := range src.Prefixes {
			field := "ip4"
			if block.Addr().Is6() {
				field = "ip6"
			}
			for _, a := range from.GroupCIDRs {
				group, err := netip.ParsePrefix(a)
				if err != nil || !group.Addr().IsMulticast() {
					return nil, fmt.Errorf("invalid multicast group %s", a)
				}
				if group.Addr().Is4() != block.Addr().Is4() {
					continue
				}
				for _, b := range to.GroupCIDRs {
					target, err := netip.ParsePrefix(b)
					if err != nil || !target.Addr().IsMulticast() {
						return nil, fmt.Errorf("invalid multicast group %s", b)
					}
					if !target.Overlaps(group) {
						continue
					}
					if target.Bits() < group.Bits() {
						target = group
					}
					allowed = append(allowed, fmt.Sprintf("(%s.src == %s && %s.dst == %s)", field, block, field, target.Masked()))
				}
			}
		}
	}
	return allowed, nil
}

func (b *batch) multicast(plan model.Snapshot, seg model.Segment) error {
	if seg.Transit {
		b.add("acl-add", seg.Switch, "from-lport", "32600", multicastData, "drop")
		return nil
	}
	if seg.Spec.Type != "L3" {
		return nil
	}
	lrp, lsp := "rp-"+seg.Switch, "router-"+seg.Switch
	if !localRelay(seg) {
		if m := seg.Spec.Multicast; m != nil && m.Mode != "Disabled" {
			return fmt.Errorf("multicast %s requires an external multicast transport", m.Mode)
		}
		b.add("set", "Logical_Router_Port", lrp, "options:mcast_flood=false")
		b.add("acl-add", seg.Switch, "from-lport", "32600", multicastData, "drop")
		return nil
	}
	b.add("set", "Logical_Switch", seg.Switch, "other_config:mcast_snoop=true")
	b.add("set", "Logical_Router", seg.Router, "options:mcast_relay=true")
	b.add("set", "Logical_Router_Port", lrp, "options:mcast_flood=true")
	b.add("set", "Logical_Switch_Port", lsp, "options:mcast_flood=true", "options:mcast_flood_reports=true")
	for _, ip := range seg.Gateways {
		field := "mcast_ip4_src"
		if ip.Is6() {
			field = "mcast_ip6_src"
		}
		b.add("set", "Logical_Switch", seg.Switch, "other_config:mcast_querier=true", "other_config:mcast_eth_src="+fmt.Sprintf("%q", seg.GatewayMAC), fmt.Sprintf("other_config:%s=%q", field, ip.String()))
	}
	allowed, err := relayMatches(plan, seg)
	if err != nil {
		return err
	}
	match := fmt.Sprintf("inport == %q && (%s)", lsp, multicastData)
	if len(allowed) > 0 {
		match += " && !(" + strings.Join(allowed, " || ") + ")"
	}
	b.add("acl-add", seg.Switch, "from-lport", "32600", match, "drop")
	return nil
}
