package ovn

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

const (
	mcastSnoop          = "mcast_snoop"
	mcastQuerier        = "mcast_querier"
	mcastIPv4Source     = "mcast_ip4_src"
	mcastIPv6Source     = "mcast_ip6_src"
	mcastEthernetSource = "mcast_eth_src"
	mcastRelay          = "mcast_relay"
	mcastFlood          = "mcast_flood"
	mcastFloodReports   = "mcast_flood_reports"

	multicastGuardPriority    = 32600
	multicastDisabledPriority = 32000
)

const multicastData = db.OVNIPv4 + ".mcast || " + db.OVNIPv6 + ".mcast"

// MLD queries use the link-local address of the querier, including
// when the Pod prefix is a ULA or a globally routed IPv6 network.
func configureQuerier(sw *db.Switch, seg model.Segment, sourceMAC, ipv4 string) error {
	mac, err := net.ParseMAC(sourceMAC)
	if err != nil || !routing.ValidUnicastMAC(mac) {
		return fmt.Errorf("invalid querier MAC %q", sourceMAC)
	}
	sw.Config[mcastQuerier] = optionEnabled
	sw.Config[mcastEthernetSource] = mac.String()
	if ipv4 != "" {
		sw.Config[mcastIPv4Source] = ipv4
	}
	if seg.HasFamily(netip.IPv6Unspecified()) {
		// Modified EUI-64, matching the logical router's interface ID.
		const localBit = 0x02
		ip := netip.AddrFrom16([16]byte{
			0xfe, 0x80, 0, 0, 0, 0, 0, 0,
			mac[0] ^ localBit, mac[1], mac[2], 0xff, 0xfe, mac[3], mac[4], mac[5],
		})
		sw.Config[mcastIPv6Source] = ip.String()
	}
	return nil
}

func localRelay(seg model.Segment) bool {
	m := seg.Spec.Multicast
	return seg.Spec.Type == api.SubnetTypeL3 && m != nil && m.Mode == api.MulticastModeLocalRelay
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
			field := db.OVNIPv4
			if block.Addr().Is6() {
				field = db.OVNIPv6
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
		sw.ACL(nb.ACLDirectionFromLport, multicastGuardPriority, multicastData, nb.ACLActionDrop, 0, false)
		return nil
	}
	if seg.Spec.Type != api.SubnetTypeL3 {
		return nil
	}
	lrp, lsp := model.RouterPortPrefix+seg.Switch, routerPeerPrefix+seg.Switch
	r := t.Routers[seg.Router]
	if !localRelay(seg) {
		if m := seg.Spec.Multicast; m != nil && m.Mode != api.MulticastModeDisabled {
			return fmt.Errorf("multicast %s requires an external multicast transport", m.Mode)
		}
		r.Ports[lrp].Options[mcastFlood] = optionDisabled
		sw.ACL(nb.ACLDirectionFromLport, multicastGuardPriority, multicastData, nb.ACLActionDrop, 0, false)
		return nil
	}
	sw.Config[mcastSnoop] = optionEnabled
	r.Options[mcastRelay] = optionEnabled
	r.Ports[lrp].Options[mcastFlood] = optionEnabled
	sw.Ports[lsp].Options[mcastFlood] = optionEnabled
	sw.Ports[lsp].Options[mcastFloodReports] = optionEnabled
	var ipv4 string
	if gw := seg.Gateway(api.FamilyIPv4); gw.IsValid() {
		ipv4 = gw.String()
	}
	if err := configureQuerier(sw, seg, seg.GatewayMAC, ipv4); err != nil {
		return err
	}
	allowed, err := relayMatches(plan, seg)
	if err != nil {
		return err
	}
	match := fmt.Sprintf("inport == %q && (%s)", lsp, multicastData)
	if len(allowed) > 0 {
		match += " && !(" + strings.Join(allowed, " || ") + ")"
	}
	sw.ACL(nb.ACLDirectionFromLport, multicastGuardPriority, match, nb.ACLActionDrop, 0, false)
	return nil
}
