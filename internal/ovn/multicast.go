package ovn

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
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

func multicast(t *db.Topology, plan model.Snapshot, seg model.Segment) error {
	sw := t.Switches[seg.Switch]
	if seg.Transit {
		sw.ACL("from-lport", 32600, multicastData, "drop", 0, false)
		return nil
	}
	if seg.Spec.Type != "L3" {
		return nil
	}
	lrp, lsp := "rp-"+seg.Switch, "router-"+seg.Switch
	r := t.Routers[seg.Router]
	if !localRelay(seg) {
		if m := seg.Spec.Multicast; m != nil && m.Mode != "Disabled" {
			return fmt.Errorf("multicast %s requires an external multicast transport", m.Mode)
		}
		r.Ports[lrp].Options["mcast_flood"] = "false"
		sw.ACL("from-lport", 32600, multicastData, "drop", 0, false)
		return nil
	}
	sw.Config["mcast_snoop"] = "true"
	r.Options["mcast_relay"] = "true"
	r.Ports[lrp].Options["mcast_flood"] = "true"
	sw.Ports[lsp].Options["mcast_flood"] = "true"
	sw.Ports[lsp].Options["mcast_flood_reports"] = "true"
	for _, ip := range seg.Gateways {
		field := "mcast_ip4_src"
		if ip.Is6() {
			field = "mcast_ip6_src"
		}
		sw.Config["mcast_querier"] = "true"
		sw.Config["mcast_eth_src"] = seg.GatewayMAC
		sw.Config[field] = ip.String()
	}
	allowed, err := relayMatches(plan, seg)
	if err != nil {
		return err
	}
	match := fmt.Sprintf("inport == %q && (%s)", lsp, multicastData)
	if len(allowed) > 0 {
		match += " && !(" + strings.Join(allowed, " || ") + ")"
	}
	sw.ACL("from-lport", 32600, match, "drop", 0, false)
	return nil
}
