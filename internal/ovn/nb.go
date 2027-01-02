package ovn

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

const (
	optionEnabled       = "true"
	optionDisabled      = "false"
	dhcpServerID        = "server_id"
	dhcpServerMAC       = "server_mac"
	dhcpLeaseTime       = "lease_time"
	dhcpMTU             = "mtu"
	dhcpRouter          = "router"
	routeTableOption    = "route_table"
	dynamicVNI          = "dynamic-routing-vni"
	dynamicBridge       = "dynamic-routing-bridge-ifname"
	dynamicVXLAN        = "dynamic-routing-vxlan-ifname"
	dynamicAdvertise    = "dynamic-routing-advertise-ifname"
	dynamicRedistribute = "dynamic-routing-redistribute"

	routerPeerPrefix = "router-"
	anchorPrefix     = "anchor-"
	localnetPrefix   = "ln-"
	lbPrefix         = "lb-"

	defaultLeaseSeconds         = 3600
	etherTypeAllowPriority      = 32761
	etherTypeDropPriority       = 32760
	controlTrafficPriority      = 32750
	nativeIngressPriority       = 32740
	serviceGatewayGuardPriority = 31990
	l2DestinationGuardPriority  = 31989
)

type Client struct {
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
			sw.Config[dynamicVNI] = vni
			sw.Config[dynamicBridge] = model.EVPNBridgePrefix + vni
			sw.Config[dynamicVXLAN] = model.VXLANPrefix + vni
			sw.Config[dynamicAdvertise] = model.AdvertisePrefix + vni
			// GoBGP publishes local bindings directly from the node snapshot.
			// Only FRR needs ovn-controller to export them through netlink.
			if s.Backend == routing.BackendFRRK8s {
				sw.Config[dynamicRedistribute] = "fdb,ip"
			}
		}
		if seg.Spec.AddressMode == api.AddressModeMACOnly {
			if len(seg.Spec.AllowedEtherTypes) == 0 {
				return nil, fmt.Errorf("missing EtherTypes for %s", ls)
			}
			for _, dir := range []string{nb.ACLDirectionFromLport, nb.ACLDirectionToLport} {
				sw.ACL(dir, etherTypeAllowPriority, "eth.type == {"+strings.Join(seg.Spec.AllowedEtherTypes, ", ")+"}", nb.ACLActionAllowStateless, 0, false)
				sw.ACL(dir, etherTypeDropPriority, "1", nb.ACLActionDrop, 0, false)
			}
		}
		if !seg.Transit {
			sw.WorkloadPorts = map[string]bool{}
		}
		for _, dir := range []string{nb.ACLDirectionFromLport, nb.ACLDirectionToLport} {
			sw.ACL(dir, controlTrafficPriority, "nd || igmp || mldv1 || mldv2", nb.ACLActionAllowStateless, 0, false)
		}
		if m := seg.Spec.Multicast; m != nil && seg.Spec.Type == api.SubnetTypeL2 {
			switch m.Mode {
			case api.MulticastModeSnooping:
				sw.Config[mcastSnoop] = optionEnabled
				if m.QuerierMAC != "" {
					if err := configureQuerier(sw, seg, m.QuerierMAC, m.QuerierAddress); err != nil {
						return nil, err
					}
				}
			case api.MulticastModeDisabled:
				sw.ACL(nb.ACLDirectionFromLport, multicastDisabledPriority, multicastData, nb.ACLActionDrop, 0, false)
			}
		}
		if seg.Spec.Type == api.SubnetTypeL3 || seg.Transit || len(seg.ServiceGateways) > 0 {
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
			if seg.Spec.Type == api.SubnetTypeL3 || seg.Transit {
				// The trusted host port forwards packets with off-link source IPs.
				host.PortSecurity = []string{seg.HostMAC}
			}
			sw.Ports[db.HostPortPrefix+ls] = host
			nativeIngress(sw, seg)
		}
		switch {
		case seg.NativeTransit != nil:
			sw.Localnet(localnetPrefix+ls, seg.NativeTransit.Physnet, seg.NativeTransit.VLAN)
		case seg.BridgeActive:
			sw.Localnet(localnetPrefix+ls, seg.Spec.Bridge.Physnet, seg.Spec.Bridge.VLAN)
		case seg.VNI > 0:
			sw.Localnet(localnetPrefix+ls, anchorPrefix+ls, 0)
		}
	}
	for port, name := range s.WorkloadPorts {
		if sw := t.Switches[name]; sw != nil && sw.WorkloadPorts != nil {
			sw.WorkloadPorts[port] = true
		}
	}
	returns := map[string]bool{}
	for _, seg := range s.Segments {
		for _, r := range seg.Routes {
			router := t.Routers[seg.Router]
			if router == nil {
				return nil, fmt.Errorf("route %s has no router %s", r.Dst, seg.Router)
			}
			if dst, err := netip.ParsePrefix(r.Dst); err == nil && r.Via != model.DiscardNextHop && dst.Bits() != 0 && r.Table != "" && !returns[seg.Router+"/"+r.Dst] {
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
		sw.ACL(a.Direction, a.Priority, a.Match, a.Action, a.Tier, a.Direction == nb.ACLDirectionFromLport && !a.BeforeLB)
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

func lbName(v model.VIP) string { return lbPrefix + model.ID(v.Switch, v.Address, v.Protocol) }

func connectRouter(t *db.Topology, uid string, seg model.Segment) error {
	sw := t.Switches[seg.Switch]
	r := t.Router(seg.Router)
	r.Options[db.ChassisOption] = uid
	if r.Options[mcastRelay] == "" {
		r.Options[mcastRelay] = optionDisabled
	}
	if len(seg.ServiceGateways) > 0 {
		sw.ACL(nb.ACLDirectionFromLport, serviceGatewayGuardPriority, "eth.dst == "+seg.GatewayMAC+" && ip && !ct.dnat && !(ct.est && ct.rpl)", nb.ACLActionDrop, 0, true)
	}
	for _, dst := range seg.L2Destinations {
		field := db.OVNIPv4
		if dst.Addr().Is6() {
			field = db.OVNIPv6
		}
		match := fmt.Sprintf("eth.dst == %s && %s.dst == %s && !ct.dnat && !(ct.est && ct.rpl)", seg.GatewayMAC, field, dst)
		sw.ACL(nb.ACLDirectionFromLport, l2DestinationGuardPriority, match, nb.ACLActionDrop, 0, true)
	}
	var networks []string
	for _, gw := range routerIPs(seg) {
		ip, err := seg.Prefix(gw)
		if err != nil {
			return err
		}
		networks = append(networks, ip.String())
	}
	lrp := model.RouterPortPrefix + seg.Switch
	t.Connect(seg.Router, seg.Switch, lrp, routerPeerPrefix+seg.Switch, seg.GatewayMAC, networks)
	if !seg.Transit {
		r.Ports[lrp].Options[routeTableOption] = seg.Switch
	}
	return nil
}

// Native packets leave through the routing link but enter via the connected
// host port. Its conntrack zone never saw the SYN. Skip tracking at that
// ingress only, keeping the destination workload's stateful to-lport ACLs.
func nativeIngress(sw *db.Switch, seg model.Segment) {
	for _, local := range seg.Prefixes {
		var sources []string
		for _, remote := range seg.NativeSources {
			if remote.Addr().BitLen() == local.Addr().BitLen() {
				sources = append(sources, remote.Masked().String())
			}
		}
		if len(sources) == 0 {
			continue
		}
		field := db.OVNIPv4
		if local.Addr().Is6() {
			field = db.OVNIPv6
		}
		match := fmt.Sprintf("inport == %q && %s.src == {%s} && %s.dst == %s",
			db.HostPortPrefix+seg.Switch, field, strings.Join(sources, ", "), field, local.Masked())
		sw.ACL(nb.ACLDirectionFromLport, nativeIngressPriority, match, nb.ACLActionAllowStateless, 0, false)
	}
}

func (c Client) PutPort(ctx context.Context, p model.Port, seg model.Segment) error {
	if len(p.Addresses) == 0 && (seg.Spec.AddressMode != api.AddressModeMACOnly || len(seg.Spec.AllowedEtherTypes) == 0) {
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
		if d.IPv6 == nil || d.IPv6.Mode != api.DHCPModeOVNNative {
			return nil, nil
		}
		row.Options = map[string]string{dhcpServerID: seg.GatewayMAC}
		return row, nil
	}
	if d.IPv4 == nil || d.IPv4.Mode == api.DHCPModeDisabled {
		return nil, nil
	}
	if d.IPv4.Mode != api.DHCPModeOVNNative {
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
		seconds = defaultLeaseSeconds
	}
	options := map[string]string{dhcpServerID: server.String(), dhcpServerMAC: seg.GatewayMAC, dhcpLeaseTime: fmt.Sprint(seconds), dhcpMTU: strconv.Itoa(seg.MTU)}
	if gw.IsValid() {
		options[dhcpRouter] = gw.String()
	}
	row.Options = options
	return row, nil
}

func (c Client) DeletePort(ctx context.Context, name, host string) error {
	if err := c.DB.DeletePort(ctx, db.IntegrationBridge, host, name); err != nil {
		return err
	}
	return c.DB.DeleteWorkload(ctx, name)
}

func (c Client) Bind(ctx context.Context, host, port string) error {
	if err := c.DB.EnsurePort(ctx, db.Port{Bridge: db.IntegrationBridge, Name: host, IfaceID: port}); err != nil {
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
