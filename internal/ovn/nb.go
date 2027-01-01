package ovn

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

type Client struct {
	Run            string
	AuxMin, AuxMax int
	DB             *db.Databases
}

func switches(s model.Snapshot) (*db.Topology, error) {
	t := db.NewTopology()
	for _, seg := range s.Segments {
		ls := seg.Switch
		sw := t.Switch(ls)
		sw.Network = seg.NetworkUID
		if seg.VNI > 0 {
			vni := strconv.Itoa(seg.VNI)
			sw.Config["dynamic-routing-vni"] = vni
			sw.Config["dynamic-routing-bridge-ifname"] = "eb" + vni
			sw.Config["dynamic-routing-vxlan-ifname"] = "ev" + vni
			sw.Config["dynamic-routing-advertise-ifname"] = "ea" + vni
			sw.Config["dynamic-routing-redistribute"] = "fdb,ip"
		}
		if seg.Spec.AddressMode == "MACOnly" {
			if len(seg.Spec.AllowedEtherTypes) == 0 {
				return nil, fmt.Errorf("missing EtherTypes for %s", ls)
			}
			for _, dir := range []string{"from-lport", "to-lport"} {
				sw.ACL(dir, 32761, "eth.type == {"+strings.Join(seg.Spec.AllowedEtherTypes, ", ")+"}", "allow-stateless", 0, false)
				sw.ACL(dir, 32760, "1", "drop", 0, false)
			}
		}
		for _, dir := range []string{"from-lport", "to-lport"} {
			sw.ACL(dir, 32750, "nd || igmp || mldv1 || mldv2", "allow-stateless", 0, false)
		}
		if m := seg.Spec.Multicast; m != nil && seg.Spec.Type == "L2" {
			switch m.Mode {
			case "Snooping":
				sw.Config["mcast_snoop"] = "true"
				if m.QuerierAddress != "" {
					sw.Config["mcast_querier"] = "true"
					sw.Config["mcast_ip4_src"] = m.QuerierAddress
					sw.Config["mcast_eth_src"] = m.QuerierMAC
				}
			case "Disabled":
				sw.ACL("from-lport", 32000, multicastData, "drop", 0, false)
			}
		}
		if seg.Spec.Type == "L3" || seg.Transit || len(seg.ServiceGateways) > 0 {
			if err := connectRouter(t, s.Host.UID, seg); err != nil {
				return nil, err
			}
		}
		if err := multicast(t, s, seg); err != nil {
			return nil, err
		}
		if seg.HostName != "" {
			addrs := []string{seg.HostMAC}
			for _, ip := range seg.Hosts {
				addrs = append(addrs, ip.String())
			}
			addresses := strings.Join(addrs, " ")
			host := &nb.LogicalSwitchPort{Addresses: []string{addresses}, PortSecurity: []string{addresses}}
			if seg.Spec.Type == "L3" || seg.Transit {
				// The trusted host port forwards packets with off-link source IPs.
				host.PortSecurity = []string{seg.HostMAC}
			}
			sw.Ports["host-"+ls] = host
		}
		switch {
		case seg.NativeTransit != nil:
			sw.Localnet("ln-"+ls, seg.NativeTransit.Physnet, seg.NativeTransit.VLAN)
		case seg.BridgeActive:
			sw.Localnet("ln-"+ls, seg.Spec.Bridge.Physnet, seg.Spec.Bridge.VLAN)
		case seg.VNI > 0:
			sw.Localnet("ln-"+ls, "anchor-"+ls, 0)
		}
	}
	returns := map[string]bool{}
	for _, seg := range s.Segments {
		for _, r := range seg.Routes {
			router := t.Routers[seg.Router]
			if router == nil {
				return nil, fmt.Errorf("route %s has no router %s", r.Dst, seg.Router)
			}
			if dst, err := netip.ParsePrefix(r.Dst); err == nil && r.Via != "discard" && dst.Bits() != 0 && r.Table != "" && !returns[seg.Router+"/"+r.Dst] {
				// Transit and gateway replies enter through ports using the main LR table.
				router.Route("", r.Dst, r.Via, r.Out)
				returns[seg.Router+"/"+r.Dst] = true
			}
			router.Route(r.Table, r.Dst, r.Via, r.Out)
		}
	}
	for _, a := range s.Policies {
		sw := t.Switches[a.Switch]
		if sw == nil {
			return nil, fmt.Errorf("ACL has no switch %s", a.Switch)
		}
		sw.ACL(a.Direction, a.Priority, a.Match, a.Action, a.Tier, a.Direction == "from-lport" && !a.BeforeLB)
	}
	for _, v := range s.Services {
		sw := t.Switches[v.Switch]
		if sw == nil {
			return nil, fmt.Errorf("VIP %s has no switch %s", v.Address, v.Switch)
		}
		options := map[string]string{}
		if v.AffinityTimeout > 0 {
			options["affinity_timeout"] = strconv.Itoa(v.AffinityTimeout)
		}
		sw.Balancers[lbName(v)] = nb.LoadBalancer{
			Protocol: &v.Protocol,
			Vips:     map[string]string{v.Address: strings.Join(v.Backends, ",")},
			Options:  options,
		}
	}
	return t, nil
}

func lbName(v model.VIP) string { return "lb-" + model.ID(v.Switch, v.Address, v.Protocol) }

func connectRouter(t *db.Topology, uid string, seg model.Segment) error {
	sw := t.Switches[seg.Switch]
	r := t.Router(seg.Router)
	r.Options["chassis"] = uid
	if r.Options["mcast_relay"] == "" {
		r.Options["mcast_relay"] = "false"
	}
	if len(seg.ServiceGateways) > 0 {
		sw.ACL("from-lport", 31990, "eth.dst == "+seg.GatewayMAC+" && ip && !ct.dnat && !(ct.est && ct.rpl)", "drop", 0, true)
	}
	for _, dst := range seg.L2Destinations {
		field := "ip4"
		if dst.Addr().Is6() {
			field = "ip6"
		}
		match := fmt.Sprintf("eth.dst == %s && %s.dst == %s && !ct.dnat && !(ct.est && ct.rpl)", seg.GatewayMAC, field, dst)
		sw.ACL("from-lport", 31989, match, "drop", 0, true)
	}
	var networks []string
	for _, gw := range routerIPs(seg) {
		ip, err := seg.Prefix(gw)
		if err != nil {
			return err
		}
		networks = append(networks, ip.String())
	}
	lrp := "rp-" + seg.Switch
	t.Connect(seg.Router, seg.Switch, lrp, "router-"+seg.Switch, seg.GatewayMAC, networks)
	if !seg.Transit {
		r.Ports[lrp].Options["route_table"] = seg.Switch
	}
	return nil
}

func (c Client) PutPort(ctx context.Context, p model.Port, seg model.Segment) error {
	if len(p.Addresses) == 0 && (seg.Spec.AddressMode != "MACOnly" || len(seg.Spec.AllowedEtherTypes) == 0) {
		return fmt.Errorf("invalid MAC-only port %s", p.Name)
	}
	port := db.Workload{Switch: p.Switch, Name: p.Name}
	addresses := []string{p.MAC}
	configured := map[bool]bool{}
	for _, pfx := range p.Addresses {
		addresses = append(addresses, pfx.Addr().String())
		v4 := pfx.Addr().Is4()
		if configured[v4] {
			continue
		}
		configured[v4] = true
		opts, err := lease(seg, pfx)
		if err != nil {
			return err
		}
		if v4 {
			port.DHCPv4 = opts
		} else {
			port.DHCPv6 = opts
		}
	}
	port.Addresses = strings.Join(addresses, " ")
	return c.DB.PutWorkload(ctx, port)
}

func lease(seg model.Segment, pfx netip.Prefix) (*nb.DHCPOptions, error) {
	d := seg.Spec.DHCP
	if d == nil {
		return nil, nil
	}
	row := &nb.DHCPOptions{Cidr: pfx.Masked().String()}
	if pfx.Addr().Is6() {
		if d.IPv6 == nil || d.IPv6.Mode != "OVNNative" {
			return nil, nil
		}
		row.Options = map[string]string{"server_id": seg.GatewayMAC}
		return row, nil
	}
	if d.IPv4 == nil || d.IPv4.Mode == "Disabled" {
		return nil, nil
	}
	if d.IPv4.Mode != "OVNNative" {
		return nil, fmt.Errorf("external DHCP reservation adapter %s required", d.IPv4.ReservationRef)
	}
	gw := seg.Gateway(model.Family(pfx.Addr()))
	server := gw
	if seg.DHCPServer.IsValid() {
		server = seg.DHCPServer
	} else if val := d.IPv4.ServerAddressRange; val != "" {
		ip, err := netip.ParseAddr(strings.Split(val, "-")[0])
		if err != nil {
			return nil, err
		}
		server = ip
	}
	if !server.IsValid() {
		return nil, fmt.Errorf("DHCP server identity required on %s", seg.Name)
	}
	seconds := d.IPv4.LeaseSeconds
	if seconds == 0 {
		seconds = 3600
	}
	options := map[string]string{"server_id": server.String(), "server_mac": seg.GatewayMAC, "lease_time": fmt.Sprint(seconds), "mtu": strconv.Itoa(seg.MTU)}
	if gw.IsValid() {
		options["router"] = gw.String()
	}
	row.Options = options
	return row, nil
}

func (c Client) DeletePort(ctx context.Context, name, host string) error {
	if err := c.DB.DeletePort(ctx, "br-int", host, name); err != nil {
		return err
	}
	return c.DB.DeleteWorkload(ctx, name)
}

func (c Client) Bind(ctx context.Context, host, port string) error {
	if err := c.DB.EnsurePort(ctx, db.Port{Bridge: "br-int", Name: host, IfaceID: port}); err != nil {
		return err
	}
	return c.DB.PortUp(ctx, port, true)
}

func (c Client) Check(ctx context.Context, host, port string) error {
	if err := c.DB.CheckPort(ctx, host, port); err != nil {
		return err
	}
	return c.DB.PortUp(ctx, port, false)
}
