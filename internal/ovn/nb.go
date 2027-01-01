package ovn

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

type Client struct {
	Run            string
	AuxMin, AuxMax int
}

func (c Client) ctl(ctx context.Context, db string, args ...string) (string, error) {
	exe := map[string]string{"ovs": "ovs-vsctl", "nb": "ovn-nbctl", "sb": "ovn-sbctl"}[db]
	cmd := exec.CommandContext(ctx, exe, append([]string{"--timeout=15", "--db=unix:" + filepath.Join(c.Run, db+".sock")}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", exe, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

type batch [][]string

func (b *batch) add(args ...string) { *b = append(*b, args) }
func (c Client) commit(ctx context.Context, b batch) error {
	if len(b) == 0 {
		return nil
	}
	args := []string{"--wait=hv"}
	for _, cmd := range b {
		args = append(args, "--")
		args = append(args, cmd...)
	}
	_, err := c.ctl(ctx, "nb", args...)
	return err
}

func switches(s model.Snapshot) (batch, error) {
	var b batch
	routers := map[string]bool{}
	for _, seg := range s.Segments {
		ls := seg.Switch
		b.add("--may-exist", "ls-add", ls)
		b.add("set", "Logical_Switch", ls, "external_ids:network="+seg.NetworkUID)
		b.add("clear", "Logical_Switch", ls, "acls", "other_config", "load_balancer")
		if seg.VNI > 0 {
			vni := strconv.Itoa(seg.VNI)
			b.add("set", "Logical_Switch", ls, "other_config:dynamic-routing-vni="+vni, "other_config:dynamic-routing-bridge-ifname=eb"+vni, "other_config:dynamic-routing-vxlan-ifname=ev"+vni, "other_config:dynamic-routing-advertise-ifname=ea"+vni, `other_config:dynamic-routing-redistribute="fdb,ip"`)
		}
		if seg.Spec.AddressMode == "MACOnly" {
			if len(seg.Spec.AllowedEtherTypes) == 0 {
				return nil, fmt.Errorf("missing EtherTypes for %s", ls)
			}
			for _, dir := range []string{"from-lport", "to-lport"} {
				b.add("acl-add", ls, dir, "32761", "eth.type == {"+strings.Join(seg.Spec.AllowedEtherTypes, ", ")+"}", "allow-stateless")
				b.add("acl-add", ls, dir, "32760", "1", "drop")
			}
		}
		// OVN nominal predicates cannot be negated. Handle control
		// traffic before the multicast data and workload policies.
		for _, dir := range []string{"from-lport", "to-lport"} {
			b.add("acl-add", ls, dir, "32750", "nd || igmp || mldv1 || mldv2", "allow-stateless")
		}
		if m := seg.Spec.Multicast; m != nil && seg.Spec.Type == "L2" {
			switch m.Mode {
			case "Snooping":
				b.add("set", "Logical_Switch", ls, "other_config:mcast_snoop=true")
				if m.QuerierAddress != "" {
					b.add("set", "Logical_Switch", ls, "other_config:mcast_querier=true", "other_config:mcast_ip4_src="+m.QuerierAddress, "other_config:mcast_eth_src="+strconv.Quote(m.QuerierMAC))
				}
			case "Disabled":
				b.add("acl-add", ls, "from-lport", "32000", multicastData, "drop")
			}
		}
		if seg.Spec.Type == "L3" || seg.Transit || len(seg.ServiceGateways) > 0 {
			if !routers[seg.Router] {
				routers[seg.Router] = true
				b.add("--may-exist", "lr-add", seg.Router)
				b.add("set", "Logical_Router", seg.Router, "options:chassis="+s.Host.UID, "options:mcast_relay=false")
				b.add("clear", "Logical_Router", seg.Router, "static_routes", "nat", "policies")
			}
			lrp, lsp := "rp-"+ls, "router-"+ls
			args := []string{"--may-exist", "lrp-add", seg.Router, lrp, seg.GatewayMAC}
			gateways := routerIPs(seg)
			if len(seg.ServiceGateways) > 0 {
				b.add("--apply-after-lb", "acl-add", ls, "from-lport", "31990", "eth.dst == "+seg.GatewayMAC+" && ip && !ct.dnat && !(ct.est && ct.rpl)", "drop")
			}
			for _, dst := range seg.L2Destinations {
				field := "ip4"
				if dst.Addr().Is6() {
					field = "ip6"
				}
				match := fmt.Sprintf("eth.dst == %s && %s.dst == %s && !ct.dnat && !(ct.est && ct.rpl)", seg.GatewayMAC, field, dst)
				b.add("--apply-after-lb", "acl-add", ls, "from-lport", "31989", match, "drop")
			}
			for _, gw := range gateways {
				ip, err := seg.Prefix(gw)
				if err != nil {
					return nil, err
				}
				args = append(args, ip.String())
			}
			b.add(args...)
			if !seg.Transit {
				b.add("set", "Logical_Router_Port", lrp, "options:route_table="+ls)
			}
			b.add("--may-exist", "lsp-add", ls, lsp)
			b.add("lsp-set-type", lsp, "router")
			b.add("lsp-set-addresses", lsp, "router")
			b.add("lsp-set-options", lsp, "router-port="+lrp)
		}
		if err := b.multicast(s, seg); err != nil {
			return nil, err
		}
		if seg.HostName != "" {
			var addrs []string
			for _, ip := range seg.Hosts {
				addrs = append(addrs, ip.String())
			}
			b.port(ls, "host-"+ls, seg.HostMAC, addrs)
			if seg.Spec.Type == "L3" || seg.Transit {
				// The trusted host port forwards packets with off-link source IPs.
				b.add("lsp-set-port-security", "host-"+ls, seg.HostMAC)
			}
		}
		if seg.BridgeActive || seg.VNI > 0 || seg.NativeTransit != nil {
			name := "ln-" + ls
			mapping := "anchor-" + ls
			var vlan int64
			if seg.NativeTransit != nil {
				mapping = seg.NativeTransit.Physnet
				vlan = seg.NativeTransit.VLAN
			} else if seg.BridgeActive {
				mapping = seg.Spec.Bridge.Physnet
				vlan = seg.Spec.Bridge.VLAN
			}
			b.add("--may-exist", "lsp-add", ls, name)
			b.add("lsp-set-type", name, "localnet")
			b.add("lsp-set-addresses", name, "unknown")
			b.add("lsp-set-options", name, "network_name="+mapping)
			if vlan > 0 {
				b.add("set", "Logical_Switch_Port", name, fmt.Sprint("tag_request=", vlan))
			} else {
				b.add("clear", "Logical_Switch_Port", name, "tag_request")
			}
		} else {
			b.add("--if-exists", "lsp-del", "ln-"+ls)
		}
	}
	returns := map[string]bool{}
	for _, seg := range s.Segments {
		for _, r := range seg.Routes {
			if dst, err := netip.ParsePrefix(r.Dst); err == nil && r.Via != "discard" && dst.Bits() != 0 && r.Table != "" && !returns[seg.Router+"/"+r.Dst] {
				// Transit and gateway replies enter through ports using the main LR table.
				b.add("lr-route-add", seg.Router, r.Dst, r.Via, r.Out)
				returns[seg.Router+"/"+r.Dst] = true
			}
			args := []string{"--route-table=" + r.Table}
			if r.ECMP {
				args = append(args, "--ecmp")
			}
			args = append(args, "lr-route-add", seg.Router, r.Dst, r.Via)
			if r.Out != "" {
				args = append(args, r.Out)
			}
			b.add(args...)
		}
	}
	for _, a := range s.Policies {
		args := []string{"--may-exist", fmt.Sprint("--tier=", a.Tier)}
		if a.Direction == "from-lport" && !a.BeforeLB {
			args = append(args, "--apply-after-lb")
		}
		b.add(append(args, "acl-add", a.Switch, a.Direction, strconv.Itoa(a.Priority), a.Match, a.Action)...)
	}
	for _, v := range s.Services {
		name := "lb-" + model.ID(v.Switch, v.Address, v.Protocol)
		b.add("--may-exist", "lb-add", name, v.Address, strings.Join(v.Backends, ","), v.Protocol)
		if v.AffinityTimeout > 0 {
			b.add("set", "Load_Balancer", name, fmt.Sprint("options:affinity_timeout=", v.AffinityTimeout))
		}
		b.add("--may-exist", "ls-lb-add", v.Switch, name)
	}
	return b, nil
}

func (b *batch) port(ls, name, mac string, addrs []string) {
	addresses := strings.Join(append([]string{mac}, addrs...), " ")
	b.add("--may-exist", "lsp-add", ls, name)
	b.add("lsp-set-addresses", name, addresses)
	b.add("lsp-set-port-security", name, addresses)
}

func (c Client) PutPort(ctx context.Context, p model.Port, seg model.Segment) error {
	var b batch
	var ips []string
	for _, ip := range p.Addresses {
		ips = append(ips, ip.Addr().String())
	}
	b.port(p.Switch, p.Name, p.MAC, ips)
	if len(ips) == 0 && (seg.Spec.AddressMode != "MACOnly" || len(seg.Spec.AllowedEtherTypes) == 0) {
		return fmt.Errorf("invalid MAC-only port %s", p.Name)
	}
	ids, err := c.ctl(ctx, "nb", "--bare", "--columns=_uuid", "find", "DHCP_Options", "external_ids:port="+p.Name)
	if err != nil {
		return err
	}
	b.add("clear", "Logical_Switch_Port", p.Name, "dhcpv4_options", "dhcpv6_options")
	for _, id := range strings.Fields(ids) {
		b.add("--if-exists", "destroy", "DHCP_Options", id)
	}
	configured := map[bool]bool{}
	for _, pfx := range p.Addresses {
		if configured[pfx.Addr().Is4()] {
			continue
		}
		configured[pfx.Addr().Is4()] = true
		if err := b.dhcp(seg, p.Name, pfx); err != nil {
			return err
		}
	}
	return c.commit(ctx, b)
}

func (b *batch) dhcp(seg model.Segment, port string, pfx netip.Prefix) error {
	d := seg.Spec.DHCP
	if d == nil {
		return nil
	}
	family := "v4"
	v6 := pfx.Addr().Is6()
	if v6 {
		family = "v6"
		if d.IPv6 == nil || d.IPv6.Mode != "OVNNative" {
			return nil
		}
	} else if d.IPv4 == nil || d.IPv4.Mode == "Disabled" {
		return nil
	} else if d.IPv4.Mode != "OVNNative" {
		return fmt.Errorf("external DHCP reservation adapter %s required", d.IPv4.ReservationRef)
	}
	id := "@dhcp" + family
	gw := seg.Gateway(model.Family(pfx.Addr()))
	mac := seg.GatewayMAC
	args := []string{"--id=" + id, "create", "DHCP_Options", "cidr=" + strconv.Quote(pfx.Masked().String()), "external_ids:port=" + port}
	if v6 {
		args = append(args, "options:server_id="+strconv.Quote(mac))
	} else {
		server := gw
		if seg.DHCPServer.IsValid() {
			server = seg.DHCPServer
		} else if val := d.IPv4.ServerAddressRange; val != "" {
			ip, err := netip.ParseAddr(strings.Split(val, "-")[0])
			if err != nil {
				return err
			}
			server = ip
		}
		if !server.IsValid() {
			return fmt.Errorf("DHCP server identity required on %s", seg.Name)
		}
		seconds := d.IPv4.LeaseSeconds
		if seconds == 0 {
			seconds = 3600
		}
		args = append(args, "options:server_id="+server.String(), "options:server_mac="+strconv.Quote(mac), fmt.Sprint("options:lease_time=", seconds), fmt.Sprint("options:mtu=", seg.MTU))
		if gw.IsValid() {
			args = append(args, "options:router="+gw.String())
		}
	}
	b.add(args...)
	b.add("set", "Logical_Switch_Port", port, "dhcp"+family+"_options="+id)
	return nil
}

func (c Client) DeletePort(ctx context.Context, name, host string) error {
	_, err := c.ctl(ctx, "ovs", "--if-exists", "del-port", "br-int", host)
	if err != nil {
		return err
	}
	ids, err := c.ctl(ctx, "nb", "--bare", "--columns=_uuid", "find", "DHCP_Options", "external_ids:port="+name)
	if err != nil {
		return err
	}
	b := batch{{"--if-exists", "lsp-del", name}}
	for _, id := range strings.Fields(ids) {
		b.add("--if-exists", "destroy", "DHCP_Options", id)
	}
	return c.commit(ctx, b)
}

func (c Client) Bind(ctx context.Context, host, port string) error {
	_, err := c.ctl(ctx, "ovs", "--may-exist", "add-port", "br-int", host, "--", "set", "Interface", host, "external_ids:iface-id="+port)
	if err != nil {
		return err
	}
	_, err = c.ctl(ctx, "nb", "wait-until", "Logical_Switch_Port", port, "up=true")
	return err
}

func (c Client) Check(ctx context.Context, host, port string) error {
	id, err := c.ctl(ctx, "ovs", "get", "Interface", host, "external_ids:iface-id")
	if err != nil {
		return err
	}
	if strings.Trim(id, "\"") != port {
		return fmt.Errorf("wrong OVS binding for %s", host)
	}
	up, err := c.ctl(ctx, "nb", "get", "Logical_Switch_Port", port, "up")
	if err != nil {
		return err
	}
	if !slices.Contains([]string{"true", "[true]"}, up) {
		return fmt.Errorf("port %s is down", port)
	}
	return nil
}
