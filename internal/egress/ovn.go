// Package egress compiles the local gateway portion of an egress policy.
package egress

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

const (
	insideHostBits   = 2 // /30 for IPv4, /126 for IPv6
	insideHostMask   = 1<<insideHostBits - 1
	insideIPv6Prefix = "fd00:"

	gatewayRouterPrefix = "egr-"
	insideSwitchPrefix  = "egi-"
	outsideSwitchPrefix = "ego-"
	gatewayPrefix       = "eg-"
	peerPrefix          = "peer-"
	insidePortPrefix    = "in-"
	outsidePortPrefix   = "out-"
	uplinkPrefix        = "uplink-"

	maxVLAN             = 4094
	uplinkGuardPriority = 31000
	egressRoutePriority = 15000
	apiRoutePriority    = 16000
)

func gateway(s model.Snapshot, seg model.Segment) bool {
	if seg.Transit || seg.Egress == nil || seg.GatewayIndex <= 0 {
		return false
	}
	p := seg.Egress
	if p.Mode == api.EgressModeCentralized {
		return p.GatewaySelector != nil && model.Match(p.GatewaySelector, s.Host.Labels)
	}
	return p.Mode == api.EgressModeLocal
}

type gatewayNames struct{ router, inside, outside, port string }

func names(s model.Snapshot, seg model.Segment) gatewayNames {
	u := seg.Egress.Uplink
	id := model.ID(seg.NetworkUID, seg.EgressUID, s.Host.UID)
	return gatewayNames{gatewayRouterPrefix + id, insideSwitchPrefix + id, outsideSwitchPrefix + model.ID(u.Physnet, u.VLAN), gatewayPrefix + id}
}

type family struct {
	field, defaultRoute         string
	external                    netip.Prefix
	next, snat, tenant, gateway netip.Addr
}

func uplinkFamily(seg model.Segment, g gatewayNames, cidr, hop, pool string) (family, error) {
	var f family
	network, err := netip.ParsePrefix(cidr)
	if err != nil {
		return f, err
	}
	network = network.Masked()
	f.next, err = netip.ParseAddr(hop)
	if err != nil || !network.Contains(f.next) {
		return f, fmt.Errorf("next hop %q outside %s", hop, network)
	}
	if seg.Egress.SNAT.Enabled && pool != "" {
		addresses, err := ipam.Parse(pool)
		if err != nil {
			return f, err
		}
		f.snat, err = addresses.At(seg.GatewayIndex - 1)
		if err != nil || f.snat.Is4() != f.next.Is4() || f.snat == f.next {
			return f, fmt.Errorf("unusable SNAT pool %s for gateway %d", pool, seg.GatewayIndex)
		}
	} else if seg.Egress.SNAT.Enabled && f.next.Is4() {
		return f, fmt.Errorf("missing IPv4 SNAT pool")
	}
	address := f.snat
	usable := ipam.RangeOf(network)
	if !network.Contains(address) {
		// Skip the upstream router without mapping two gateways to the same IP.
		address, err = usable.At(seg.GatewayIndex)
		if err == nil && address.Compare(f.next) >= 0 {
			address, err = usable.At(seg.GatewayIndex + 1)
		}
	}
	if err != nil || address == usable.First || address.Is4() && address == usable.Last {
		return f, fmt.Errorf("no usable uplink address in %s", network)
	}
	f.external = netip.PrefixFrom(address, network.Bits())
	// The inside switch is private to this router pair.
	token := model.ID(g.inside)
	index, _ := strconv.ParseUint(token[:4], 16, 16)
	if address.Is4() {
		f.field, f.defaultRoute = db.OVNIPv4, model.IPv4DefaultRoute
		f.tenant = netip.AddrFrom4([4]byte{169, 254, byte(index >> 8), byte(index&^insideHostMask) + 1})
	} else {
		f.field, f.defaultRoute = db.OVNIPv6, model.IPv6DefaultRoute
		f.tenant = netip.MustParseAddr(insideIPv6Prefix + token[:4] + ":" + token[4:8] + "::1")
	}
	f.gateway = f.tenant.Next()
	return f, nil
}

type gateways struct{ *db.Topology }

func (c gateways) connect(router, sw, port string, addresses []string) {
	c.Connect(router, sw, port, peerPrefix+port, model.MAC(port), addresses)
}

func (c gateways) attach(s model.Snapshot, seg model.Segment, g gatewayNames, families []family) {
	var tenant, inside, outside []string
	for _, f := range families {
		bits := f.next.BitLen() - insideHostBits
		tenant = append(tenant, netip.PrefixFrom(f.tenant, bits).String())
		inside = append(inside, netip.PrefixFrom(f.gateway, bits).String())
		outside = append(outside, f.external.String())
	}
	c.Router(g.router).Options[db.ChassisOption] = s.Host.UID
	c.connect(seg.Router, g.inside, g.port, tenant)
	c.connect(g.router, g.inside, insidePortPrefix+g.router, inside)
	c.connect(g.router, g.outside, outsidePortPrefix+g.router, outside)
	for _, f := range families {
		c.Router(g.router).Route("", f.defaultRoute, f.next.String(), outsidePortPrefix+g.router)
	}
}

func (c gateways) routes(s model.Snapshot, seg model.Segment, g gatewayNames, f family) error {
	var blocks []string
	for _, raw := range seg.Spec.CIDRs {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return err
		}
		if p.Addr().Is4() != f.next.Is4() {
			continue
		}
		if p.Contains(f.tenant) || p.Contains(f.gateway) {
			return fmt.Errorf("internal gateway link overlaps %s", p)
		}
		blocks = append(blocks, p.Masked().String())
	}
	if len(blocks) == 0 {
		return nil
	}
	c.Router(seg.Router).Route(seg.Switch, f.defaultRoute, f.gateway.String(), g.port)
	for _, block := range blocks {
		c.Router(g.router).Route("", block, f.tenant.String(), insidePortPrefix+g.router)
		if f.snat.IsValid() {
			c.Router(g.router).SNAT(f.snat.String(), block, outsidePortPrefix+g.router)
			// A packet aimed directly at an internal prefix did not traverse reverse NAT.
			c.Switch(g.outside).ACL(nb.ACLDirectionToLport, uplinkGuardPriority, fmt.Sprintf("outport == %q && %s.dst == %s", peerPrefix+outsidePortPrefix+g.router, f.field, block), nb.ACLActionDrop, 0, false)
		}
	}
	return c.forwardTransit(s, seg, f, g.port)
}

// Transit ports use the main table. OVN drops a route miss before it evaluates
// router policies, so give each family a default that only a reroute can use.
func transitDefault(s model.Snapshot, r *db.Router, seg model.Segment, f family, port string) error {
	defaultRoute := netip.PrefixFrom(f.gateway, 0).Masked().String()
	if slices.ContainsFunc(r.Routes, func(route nb.LogicalRouterStaticRoute) bool {
		return route.RouteTable == "" && route.IPPrefix == defaultRoute
	}) {
		return nil
	}

	// The gateway port also carries connected traffic and local workloads
	// with their own routing tables. Neither uses this default.
	link := netip.PrefixFrom(f.gateway, f.gateway.BitLen()-insideHostBits)
	if seg.Egress.SNAT.Backend == api.SNATBackendHost {
		var err error
		link, err = seg.Prefix(f.gateway)
		if err != nil {
			return err
		}
	}
	var inputs []string
	for _, other := range s.Segments {
		if other.NetworkUID != seg.NetworkUID {
			continue
		}
		switch {
		case other.Transit:
			inputs = append(inputs, strconv.Quote(model.RouterPortPrefix+other.Switch))
		case gateway(s, other) && other.Egress.SNAT.Backend != api.SNATBackendHost && other.Egress.Uplink != nil:
			inputs = append(inputs, strconv.Quote(names(s, other).port))
		}
	}
	slices.Sort(inputs)
	match := fmt.Sprintf("inport == {%s} && outport == %q && %s.dst != %s",
		strings.Join(slices.Compact(inputs), ", "), port, f.field, link.Masked())
	r.Route("", defaultRoute, f.gateway.String(), port)
	r.Policies = append(r.Policies, nb.LogicalRouterPolicy{
		Priority: egressRoutePriority - 1,
		Match:    match,
		Action:   nb.LogicalRouterPolicyActionDrop,
	})
	return nil
}

func (c gateways) forwardTransit(s model.Snapshot, seg model.Segment, f family, port string) error {
	if seg.Egress.Mode != api.EgressModeCentralized {
		return nil
	}
	var sources []string
	for _, src := range seg.EgressSources {
		if src.IP.Is4() == f.next.Is4() {
			sources = append(sources, src.IP.String())
		}
	}
	if len(sources) == 0 {
		return nil
	}
	slices.Sort(sources)
	match := fmt.Sprintf("%s.src == {%s}", f.field, strings.Join(sources, ", "))
	for _, other := range s.Segments {
		if other.NetworkUID != seg.NetworkUID {
			continue
		}
		for _, raw := range other.Spec.CIDRs {
			prefix, err := netip.ParsePrefix(raw)
			if err != nil {
				return err
			}
			if prefix.Addr().Is4() == f.next.Is4() {
				match += " && " + f.field + ".dst != " + prefix.Masked().String()
			}
		}
	}
	for _, tr := range s.Segments {
		if tr.Transit && tr.HostName == "" && tr.NetworkUID == seg.NetworkUID {
			r := c.Router(seg.Router)
			if err := transitDefault(s, r, seg, f, port); err != nil {
				return err
			}
			r.Reroute(egressRoutePriority, fmt.Sprintf("inport == %q && %s", model.RouterPortPrefix+tr.Switch, match), f.gateway.String())
		}
	}
	return nil
}

// OVN adds the selected gateway paths to the node's northbound transaction.
func OVN(s model.Snapshot, t *db.Topology) error {
	c := gateways{t}
	c.controlPlane(s)
	used := map[string]bool{}
	owners := map[string]string{}
	for _, seg := range s.Segments {
		if !gateway(s, seg) {
			continue
		}
		if seg.Egress.SNAT.Backend == api.SNATBackendHost {
			for _, host := range seg.Hosts {
				f := family{field: db.OVNIPv4, next: host, gateway: host}
				if host.Is6() {
					f.field = db.OVNIPv6
				}
				if err := c.forwardTransit(s, seg, f, model.RouterPortPrefix+seg.Switch); err != nil {
					return err
				}
			}
			continue
		}
		u := seg.Egress.Uplink
		if u == nil || u.Physnet == "" || u.VLAN < 0 || u.VLAN > maxVLAN {
			return fmt.Errorf("invalid uplink on %s", seg.Name)
		}
		g := names(s, seg)
		f, err := uplinkFamily(seg, g, u.CIDR, u.NextHop, seg.Egress.SNAT.Pool)
		if err != nil {
			return err
		}
		families := []family{f}
		if u.SecondaryCIDR != "" {
			second, err := uplinkFamily(seg, g, u.SecondaryCIDR, u.SecondaryNextHop, seg.Egress.SNAT.SecondaryPool)
			if err != nil {
				return err
			}
			if second.field == f.field {
				return fmt.Errorf("duplicate uplink family on %s", seg.Name)
			}
			families = append(families, second)
		}
		if !used[g.outside] {
			c.Switch(g.outside).Localnet(uplinkPrefix+g.outside, u.Physnet, u.VLAN)
			used[g.outside] = true
		}
		if !used[g.router] {
			c.attach(s, seg, g, families)
			used[g.router] = true
		}
		for _, f := range families {
			for _, key := range []string{seg.Router + "/" + f.tenant.String(), g.outside + "/" + f.external.Addr().String()} {
				if owner := owners[key]; owner != "" && owner != g.router {
					return fmt.Errorf("gateway address conflict %s", key)
				}
				owners[key] = g.router
			}
			if err := c.routes(s, seg, g, f); err != nil {
				return err
			}
		}
	}
	return nil
}
