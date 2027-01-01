// Package egress compiles the local gateway portion of an egress policy.
package egress

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func gateway(s model.Snapshot, seg model.Segment) bool {
	if seg.Transit || seg.Egress == nil || seg.GatewayIndex <= 0 {
		return false
	}
	p := seg.Egress
	if p.Mode == "Centralized" {
		return p.GatewaySelector != nil && model.Match(p.GatewaySelector, s.Host.Labels)
	}
	return p.Mode == "Local"
}

type gatewayNames struct{ router, inside, outside, port string }

func names(s model.Snapshot, seg model.Segment) gatewayNames {
	u := seg.Egress.Uplink
	id := model.ID(seg.NetworkUID, seg.EgressUID, s.Host.UID)
	return gatewayNames{"egr-" + id, "egi-" + id, "ego-" + model.ID(u.Physnet, u.VLAN), "eg-" + id}
}

func objects(s model.Snapshot, keys func(gatewayNames) []string) []string {
	var out []string
	for _, seg := range s.Segments {
		if gateway(s, seg) && seg.Egress.SNAT.Backend != "Host" && seg.Egress.Uplink != nil {
			out = append(out, keys(names(s, seg))...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func Switches(s model.Snapshot) []string {
	return objects(s, func(g gatewayNames) []string { return []string{g.inside, g.outside} })
}

func Routers(s model.Snapshot) []string {
	return objects(s, func(g gatewayNames) []string { return []string{g.router} })
}

func Ports(s model.Snapshot) []string {
	return objects(s, func(g gatewayNames) []string { return []string{g.port} })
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
		f.field, f.defaultRoute = "ip4", "0.0.0.0/0"
		f.tenant = netip.AddrFrom4([4]byte{169, 254, byte(index >> 8), byte(index&252) + 1})
	} else {
		f.field, f.defaultRoute = "ip6", "::/0"
		f.tenant = netip.MustParseAddr("fd00:" + token[:4] + ":" + token[4:8] + "::1")
	}
	f.gateway = f.tenant.Next()
	return f, nil
}

type commands [][]string

func (c *commands) add(args ...string) { *c = append(*c, args) }

func (c *commands) connect(router, sw, port string, addresses []string) {
	lsp := "peer-" + port
	c.add("--if-exists", "lrp-del", port)
	c.add(append([]string{"lrp-add", router, port, model.MAC(port)}, addresses...)...)
	c.add("--may-exist", "lsp-add", sw, lsp)
	c.add("lsp-set-type", lsp, "router")
	c.add("lsp-set-addresses", lsp, "router")
	c.add("lsp-set-options", lsp, "router-port="+port)
}

func (c *commands) attach(s model.Snapshot, seg model.Segment, g gatewayNames, families []family) {
	var tenant, inside, outside []string
	for _, f := range families {
		bits := f.next.BitLen() - 2
		tenant = append(tenant, netip.PrefixFrom(f.tenant, bits).String())
		inside = append(inside, netip.PrefixFrom(f.gateway, bits).String())
		outside = append(outside, f.external.String())
	}
	c.add("--may-exist", "lr-add", g.router)
	c.add("set", "Logical_Router", g.router, "options:chassis="+s.Host.UID)
	c.add("--may-exist", "ls-add", g.inside)
	c.connect(seg.Router, g.inside, g.port, tenant)
	c.connect(g.router, g.inside, "in-"+g.router, inside)
	c.connect(g.router, g.outside, "out-"+g.router, outside)
	for _, f := range families {
		c.add("lr-route-add", g.router, f.defaultRoute, f.next.String(), "out-"+g.router)
	}
}

func (c *commands) routes(s model.Snapshot, seg model.Segment, g gatewayNames, f family) error {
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
	args := []string{"--route-table=" + seg.Switch}
	if seg.Egress.ECMP {
		args = append(args, "--ecmp")
	}
	c.add(append(args, "lr-route-add", seg.Router, f.defaultRoute, f.gateway.String(), g.port)...)
	for _, block := range blocks {
		c.add("lr-route-add", g.router, block, f.tenant.String(), "in-"+g.router)
		if f.snat.IsValid() {
			c.add("--match=outport == \"out-"+g.router+"\"", "--priority=100", "lr-nat-add", g.router, "snat", f.snat.String(), block)
			// A packet aimed directly at an internal prefix did not traverse reverse NAT.
			c.add("--may-exist", "acl-add", g.outside, "to-lport", "31000", fmt.Sprintf("outport == %q && %s.dst == %s", "peer-out-"+g.router, f.field, block), "drop")
		}
	}
	return c.forwardTransit(s, seg, f)
}

func (c *commands) forwardTransit(s model.Snapshot, seg model.Segment, f family) error {
	if seg.Egress.Mode == "Centralized" {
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
				c.add("--may-exist", "lr-policy-add", seg.Router, "15000", fmt.Sprintf("inport == %q && %s", "rp-"+tr.Switch, match), "reroute", f.gateway.String())
			}
		}
	}
	return nil
}

// OVN returns commands for the caller's single NB transaction. The caller
// reconciles stale routers, switches and routes before applying these commands.
func OVN(s model.Snapshot) ([][]string, error) {
	var c commands
	c.controlPlane(s)
	used := map[string]bool{}
	owners := map[string]string{}
	for _, seg := range s.Segments {
		if !gateway(s, seg) {
			continue
		}
		if seg.Egress.SNAT.Backend == "Host" {
			for _, host := range seg.Hosts {
				f := family{field: "ip4", next: host, gateway: host}
				if host.Is6() {
					f.field = "ip6"
				}
				if err := c.forwardTransit(s, seg, f); err != nil {
					return nil, err
				}
			}
			continue
		}
		u := seg.Egress.Uplink
		if u == nil || u.Physnet == "" || u.VLAN < 0 || u.VLAN > 4094 {
			return nil, fmt.Errorf("invalid uplink on %s", seg.Name)
		}
		g := names(s, seg)
		f, err := uplinkFamily(seg, g, u.CIDR, u.NextHop, seg.Egress.SNAT.Pool)
		if err != nil {
			return nil, err
		}
		families := []family{f}
		if u.SecondaryCIDR != "" {
			second, err := uplinkFamily(seg, g, u.SecondaryCIDR, u.SecondaryNextHop, seg.Egress.SNAT.SecondaryPool)
			if err != nil {
				return nil, err
			}
			if second.field == f.field {
				return nil, fmt.Errorf("duplicate uplink family on %s", seg.Name)
			}
			families = append(families, second)
		}
		if !used[g.outside] {
			localnet := "uplink-" + g.outside
			c.add("--may-exist", "ls-add", g.outside)
			c.add("--may-exist", "lsp-add", g.outside, localnet)
			c.add("lsp-set-type", localnet, "localnet")
			c.add("lsp-set-addresses", localnet, "unknown")
			c.add("lsp-set-options", localnet, "network_name="+u.Physnet)
			if u.VLAN != 0 {
				c.add("set", "Logical_Switch_Port", localnet, "tag_request="+strconv.FormatInt(u.VLAN, 10))
			}
			used[g.outside] = true
		}
		if !used[g.router] {
			c.attach(s, seg, g, families)
			used[g.router] = true
		}
		for _, f := range families {
			for _, key := range []string{seg.Router + "/" + f.tenant.String(), g.outside + "/" + f.external.Addr().String()} {
				if owner := owners[key]; owner != "" && owner != g.router {
					return nil, fmt.Errorf("gateway address conflict %s", key)
				}
				owners[key] = g.router
			}
			if err := c.routes(s, seg, g, f); err != nil {
				return nil, err
			}
		}
	}
	return c, nil
}
