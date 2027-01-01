package egress

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const (
	protocolTCP    = "tcp"
	protocolUDP    = "udp"
	protocolSCTP   = "sctp"
	protocolICMP   = "icmp"
	protocolICMPv6 = "icmpv6"
	nftICMPv6      = "ipv6-icmp"
)

type path struct {
	prefix             netip.Prefix
	gateway, preferred netip.Addr
	iface              string
	protocol           netlink.RouteProtocol
	table, metric      int
}

type domain struct {
	addresses map[string][]netip.Addr
	routes    []path
}

func address(raw net.IP) netip.Addr {
	ip, _ := netip.AddrFromSlice(raw)
	return ip.Unmap()
}

// Only inspect the selected routing domain. Route.Src comes from RTA_PREFSRC
// on the dumped route. A lookup for a synthetic packet could choose another IP.
func inspect(seg model.Segment, excluded map[string]bool) (domain, error) {
	d := domain{addresses: map[string][]netip.Addr{}}
	table, master := unix.RT_TABLE_MAIN, 0
	if seg.VRF != "" {
		link, err := netlink.LinkByName(seg.VRF)
		if err != nil {
			return d, err
		}
		vrf, ok := link.(*netlink.Vrf)
		if !ok || int(vrf.Table) != seg.Table {
			return d, fmt.Errorf("VRF %q does not own table %d", seg.VRF, seg.Table)
		}
		table, master = seg.Table, link.Attrs().Index
	}
	links, err := netlink.LinkList()
	if err != nil {
		return d, err
	}
	interfaces := map[int]string{}
	for _, link := range links {
		attrs := link.Attrs()
		if attrs.MasterIndex != master || attrs.Flags&net.FlagUp == 0 || attrs.Flags&net.FlagLoopback != 0 || excluded[attrs.Name] || link.Type() == "vrf" {
			continue
		}
		interfaces[attrs.Index] = attrs.Name
		addrs, err := netlink.AddrList(link, netlink.FAMILY_ALL)
		if err != nil {
			return d, err
		}
		for _, a := range addrs {
			ip := address(a.IP)
			invalid := unix.IFA_F_TENTATIVE | unix.IFA_F_DADFAILED | unix.IFA_F_DEPRECATED
			if ip.Is6() {
				invalid |= unix.IFA_F_TEMPORARY
			}
			if ip.IsGlobalUnicast() && a.Flags&invalid == 0 {
				d.addresses[attrs.Name] = append(d.addresses[attrs.Name], ip)
			}
		}
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_ALL, &netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return d, err
	}
	for _, r := range routes {
		prefix := netip.MustParsePrefix(model.IPv4DefaultRoute)
		if r.Family == netlink.FAMILY_V6 {
			prefix = netip.MustParsePrefix(model.IPv6DefaultRoute)
		}
		if r.Dst != nil {
			prefix, err = netip.ParsePrefix(r.Dst.String())
			if err != nil {
				return d, err
			}
		}
		p := path{table: table, prefix: prefix.Masked(), protocol: r.Protocol, metric: r.Priority, preferred: address(r.Src)}
		if r.Type != unix.RTN_UNICAST || r.NHID != 0 || r.Tos != 0 {
			// Retain the prefix as a terminal deny. Never fall through to a
			// less specific route when this nexthop cannot be classified.
			d.routes = append(d.routes, p)
			continue
		}
		if len(r.MultiPath) == 0 {
			p.iface, p.gateway = interfaces[r.LinkIndex], address(r.Gw)
			d.routes = append(d.routes, p)
		}
		for _, hop := range r.MultiPath {
			p.iface, p.gateway = interfaces[hop.LinkIndex], address(hop.Gw)
			d.routes = append(d.routes, p)
		}
	}
	return d, nil
}

func comparePath(a, b path) int {
	return cmp.Or(cmp.Compare(b.prefix.Bits(), a.prefix.Bits()), a.prefix.Addr().Compare(b.prefix.Addr()), cmp.Compare(a.metric, b.metric),
		cmp.Compare(a.iface, b.iface), a.gateway.Compare(b.gateway))
}

func selectPolicy(h model.Host, policies []api.NodePolicy) (api.NodePolicy, error) {
	var best api.NodePolicy
	count := 0
	for _, p := range policies {
		if p.NodeName != "" && p.NodeName != h.Name || !model.Match(p.NodeSelector, h.Labels) {
			continue
		}
		if count == 0 || p.Priority > best.Priority {
			best, count = p, 1
		} else if p.Priority == best.Priority {
			count++
		}
	}
	if count == 0 {
		return best, errors.New("NoNodePolicy")
	}
	if count > 1 {
		return best, errors.New("AmbiguousNodePolicy")
	}
	return best, nil
}

func matchesRoute(m *api.FlowMatch, p path) bool {
	if m == nil {
		return true
	}
	if m.OutputInterface != "" && m.OutputInterface != p.iface {
		return false
	}
	r := m.Route
	if r == nil {
		return true
	}
	if r.Table != 0 && r.Table != int64(p.table) {
		return false
	}
	if r.Protocol != "" && r.Protocol != p.protocol.String() && r.Protocol != strconv.Itoa(int(p.protocol)) {
		return false
	}
	if r.Prefix != "" {
		prefix, err := netip.ParsePrefix(r.Prefix)
		if err != nil || prefix.Masked() != p.prefix {
			return false
		}
	}
	if r.NextHop != "" {
		hop, err := netip.ParseAddr(r.NextHop)
		if err != nil || hop != p.gateway {
			return false
		}
	}
	return true
}

type translation struct {
	action string
	ips    []netip.Addr
}

var (
	errAddressUnavailable = errors.New("AddressUnavailable")
	errMissingSource      = errors.New("NoPreferredSource")
)

func (d domain) resolve(source api.SNATSource, p path) (translation, error) {
	var want netip.Addr
	var within netip.Prefix
	iface := p.iface
	var err error
	switch source.Type {
	case api.SNATSourceFixed:
		want, err = netip.ParseAddr(source.Address)
	case api.SNATSourceRoutePreferred:
		want = p.preferred
		if !want.IsValid() {
			return translation{}, errMissingSource
		}
	case api.SNATSourceInterfaceAddress:
		if source.Interface != "" {
			iface = source.Interface
		}
		if source.AddressCIDR != "" {
			within, err = netip.ParsePrefix(source.AddressCIDR)
		}
		if source.Selection != "" && source.Selection != api.SNATSelectionLowestIP {
			return translation{}, fmt.Errorf("unknown selection %q", source.Selection)
		}
	case api.SNATSourceMasquerade:
	default:
		return translation{}, fmt.Errorf("unknown source type %q", source.Type)
	}
	if err != nil {
		return translation{}, err
	}
	var choices []netip.Addr
	for name, addrs := range d.addresses {
		if iface != api.SNATInterfaceAnyAllowed && name != iface {
			continue
		}
		for _, ip := range addrs {
			if ip.Is4() != p.prefix.Addr().Is4() || want.IsValid() && want != ip || within.IsValid() && !within.Contains(ip) {
				continue
			}
			choices = append(choices, ip)
		}
	}
	if len(choices) == 0 {
		return translation{}, errAddressUnavailable
	}
	slices.SortFunc(choices, netip.Addr.Compare)
	if source.Type == api.SNATSourceMasquerade {
		return translation{api.SNATSourceMasquerade, choices}, nil
	}
	if len(choices) > 1 && source.Selection != api.SNATSelectionLowestIP {
		return translation{}, fmt.Errorf("ambiguous %s address on %s", source.Type, iface)
	}
	return translation{api.SNATActionSNAT, choices[:1]}, nil
}

func (d domain) translation(r api.SNATRule, p path) (translation, error) {
	if r.Action == api.SNATActionDrop || r.Action == api.SNATActionNoSNAT {
		if r.Source != nil || len(r.FallbackSources) != 0 {
			return translation{}, fmt.Errorf("invalid source on %s", r.Action)
		}
		return translation{action: r.Action}, nil
	}
	if r.Action != api.SNATActionSNAT || r.Source == nil {
		return translation{}, fmt.Errorf("invalid action or missing source")
	}
	var err error
	for i, source := range append([]api.SNATSource{*r.Source}, r.FallbackSources...) {
		if source.Type == api.SNATSourceMasquerade && i != len(r.FallbackSources) {
			return translation{}, errors.New("masquerade must be last")
		}
		var t translation
		t, err = d.resolve(source, p)
		if err == nil || err != errAddressUnavailable && err != errMissingSource {
			return t, err
		}
	}
	return translation{}, err
}

func trafficMatch(m *api.FlowMatch, seg model.Segment, p path) (string, bool, error) {
	if m == nil {
		m = &api.FlowMatch{}
	}
	ip := field(p.prefix.Addr())
	var sourcePrefixes []netip.Prefix
	for _, raw := range m.SourceCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return "", false, err
		}
		sourcePrefixes = append(sourcePrefixes, prefix)
	}
	var sources, dests []string
	for _, source := range seg.EgressSources {
		if field(source.IP) != ip || !model.Match(m.SourceNodeSelector, source.Labels) {
			continue
		}
		if len(sourcePrefixes) == 0 || slices.ContainsFunc(sourcePrefixes, func(prefix netip.Prefix) bool { return prefix.Contains(source.IP) }) {
			sources = append(sources, source.IP.String())
		}
	}
	if len(sources) == 0 {
		return "", false, nil
	}
	match := ip + " saddr " + set(sources)
	for _, raw := range m.DestinationCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return "", false, err
		}
		if prefix.Overlaps(p.prefix) {
			dests = append(dests, prefix.Masked().String())
		}
	}
	if len(m.DestinationCIDRs) > 0 {
		if len(dests) == 0 {
			return "", false, nil
		}
		match += " " + ip + " daddr " + set(dests)
	}
	proto := strings.ToLower(m.Protocol)
	switch proto {
	case protocolTCP, protocolUDP, protocolSCTP:
	case protocolICMP, protocolICMPv6, nftICMPv6, "":
		if len(m.DestinationPorts) != 0 {
			return "", false, errors.New("ports require TCP, UDP or SCTP")
		}
		if proto == protocolICMPv6 {
			proto = nftICMPv6
		}
	default:
		return "", false, fmt.Errorf("unsupported transport %q", m.Protocol)
	}
	if proto != "" {
		match += " meta l4proto " + proto
	}
	if len(m.DestinationPorts) > 0 {
		var ports []string
		for _, n := range m.DestinationPorts {
			if n < 1 || n > math.MaxUint16 {
				return "", false, fmt.Errorf("bad destination port %d", n)
			}
			ports = append(ports, strconv.FormatInt(n, 10))
		}
		match += " " + proto + " dport " + set(ports)
	}
	return match, true, nil
}
