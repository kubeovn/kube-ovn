package ovn

import (
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func routedSegment() model.Segment {
	return model.Segment{
		Name: "app", UID: "app-uid", Switch: "ls-app", Router: "lr", Table: 1001, VRF: "blue", MTU: 1400,
		Spec:       api.SubnetSpec{Type: "L3"},
		GatewayMAC: "02:00:00:00:00:01", Gateways: []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("fd00::1")},
		Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("fd00::/64")},
		HostName: "kh1", HostMAC: "02:00:00:00:00:02", Hosts: []netip.Addr{netip.MustParseAddr("10.0.0.2")},
	}
}

func TestNativeIngress(t *testing.T) {
	seg := routedSegment()
	seg.NativeSources = []netip.Prefix{
		netip.MustParsePrefix("10.0.1.0/24"),
		netip.MustParsePrefix("fd00:1::/64"),
		netip.MustParsePrefix("10.1.0.0/24"),
	}
	topology, err := switches(model.Snapshot{Segments: []model.Segment{seg}})
	if err != nil {
		t.Fatal(err)
	}
	var matches []string
	for _, acl := range topology.Switches[seg.Switch].ACLs {
		if acl.Priority != nativeIngressPriority {
			continue
		}
		if acl.Direction != nb.ACLDirectionFromLport || acl.Action != nb.ACLActionAllowStateless || len(acl.Options) != 0 {
			t.Fatalf("unexpected native rule %+v", acl)
		}
		matches = append(matches, acl.Match)
	}
	if !slices.Equal(matches, []string{
		`inport == "host-ls-app" && ip4.src == {10.0.1.0/24, 10.1.0.0/24} && ip4.dst == 10.0.0.0/24`,
		`inport == "host-ls-app" && ip6.src == {fd00:1::/64} && ip6.dst == fd00::/64`,
	}) {
		t.Fatal(matches)
	}
}

func TestEVPNRedistribution(t *testing.T) {
	seg := model.Segment{Switch: "lan", VNI: 11001, Spec: api.SubnetSpec{Type: api.SubnetTypeL2}}
	for backend, want := range map[string]string{routing.BackendGoBGP: "", routing.BackendFRRK8s: "fdb,ip"} {
		topology, err := switches(model.Snapshot{Backend: backend, Segments: []model.Segment{seg}})
		if err != nil {
			t.Fatal(err)
		}
		config := topology.Switches[seg.Switch].Config
		if config[dynamicRedistribute] != want || config[dynamicVXLAN] != model.VXLANPrefix+"11001" {
			t.Errorf("%s EVPN configuration: %v", backend, config)
		}
	}
}

func TestReturnRouteIsolation(t *testing.T) {
	seg := routedSegment()
	seg.Routes = []model.Route{
		{Dst: "10.8.0.0/24", Via: "10.2.0.1"},
		{Dst: "10.8.0.0/24", Via: "10.2.0.2"},
		{Dst: "fd01::/64", Via: "fd02::1"},
		{Dst: "10.20.0.0/24", BGP: true},
		{Dst: "10.21.0.0/24", Via: "discard"},
		{Dst: "0.0.0.0/0"},
		{Dst: "10.96.0.0/16", Service: true},
		{Dst: "invalid"},
	}
	paths := returnRoutes(model.Snapshot{Segments: []model.Segment{seg}})
	if len(paths) != 6 {
		t.Fatal(paths)
	}
	for _, p := range paths {
		if p.Table != 1001 || p.Protocol != 196 {
			t.Error(p)
		}
		switch p.Dst.String() {
		case "10.8.0.0/24", "fd01::/64":
			if p.Priority != 427 || p.Gw.String() != "10.0.0.1" && p.Gw.String() != "fd00::1" {
				t.Error(p)
			}
		case "0.0.0.0/0", "::/0", "10.20.0.0/24", "10.21.0.0/24":
			if p.Type != syscall.RTN_UNREACHABLE || p.Priority <= 427 || p.Gw != nil {
				t.Error(p)
			}
		default:
			t.Error("unexpected route", p)
		}
	}
	seg.Table, seg.VRF, seg.Routes = 254, "", nil
	if paths := returnRoutes(model.Snapshot{Segments: []model.Segment{seg}}); len(paths) != 0 {
		t.Fatalf("main table blocked: %v", paths)
	}
}

func TestRouterAndServicePlan(t *testing.T) {
	seg := routedSegment()
	seg.Routes = []model.Route{{Table: seg.Switch, Dst: "10.1.0.0/24", Via: "10.0.0.2"}, {Table: seg.Switch, Dst: "0.0.0.0/0", Via: "10.0.0.2"}}
	seg.L2Destinations = []netip.Prefix{netip.MustParsePrefix("fd02::/64")}
	vip := model.VIP{Switch: seg.Switch, Address: "10.96.0.1:80", Protocol: "tcp", Backends: []string{"10.0.0.4:8080", "10.0.0.5:8080"}, AffinityTimeout: 120}
	plan := model.Snapshot{
		Host: model.Host{UID: "node"}, Segments: []model.Segment{seg}, Services: []model.VIP{vip},
		Policies: []model.ACL{{Switch: seg.Switch, Direction: "from-lport", Priority: 1234, Action: "drop", Match: "ip4", Tier: 1}},
	}
	topo, err := transaction(plan)
	if err != nil {
		t.Fatal(err)
	}
	r := topo.Routers["lr"]
	p := r.Ports["rp-ls-app"]
	if r.Options["chassis"] != "node" || p.Options["route_table"] != seg.Switch || !slices.Equal(p.Networks, []string{"10.0.0.1/24", "fd00::1/64"}) {
		t.Fatal(r, p)
	}
	if len(r.Routes) != 3 || r.Routes[0].RouteTable != "" || r.Routes[0].IPPrefix != "10.1.0.0/24" || r.Routes[2].RouteTable != seg.Switch {
		t.Fatal(r.Routes)
	}
	sw := topo.Switches[seg.Switch]
	if !slices.Equal(sw.Ports["host-ls-app"].PortSecurity, []string{seg.HostMAC}) {
		t.Fatal(sw.Ports)
	}
	lb := sw.Balancers[lbName(vip)]
	if lb.Options["affinity_timeout"] != "120" || lb.Vips[vip.Address] != "10.0.0.4:8080,10.0.0.5:8080" || *lb.Protocol != "tcp" {
		t.Fatal(lb)
	}
	for _, part := range []string{"ip6.dst == fd02::/64", "ip4"} {
		if !slices.ContainsFunc(sw.ACLs, func(a nb.ACL) bool {
			return a.Action == "drop" && a.Options["apply-after-lb"] == "true" && strings.Contains(a.Match, part)
		}) {
			t.Errorf("missing post-LB ACL for %s", part)
		}
	}
}

func TestLayerTwoModes(t *testing.T) {
	seg := model.Segment{
		Switch: "lan", VNI: 4000, BridgeActive: true,
		Spec: api.SubnetSpec{
			Type: "L2", Bridge: &api.SubnetSpecBridge{Physnet: "provider", VLAN: 101},
			Multicast: &api.SubnetSpecMulticast{Mode: "Snooping", QuerierAddress: "192.0.2.1", QuerierMAC: "02:00:00:00:00:01"},
		},
	}
	topo, err := switches(model.Snapshot{Segments: []model.Segment{seg}})
	if err != nil {
		t.Fatal(err)
	}
	sw := topo.Switches["lan"]
	port := sw.Ports["ln-lan"]
	if len(topo.Routers) != 0 || port == nil || port.Type != "localnet" ||
		port.TagRequest == nil || *port.TagRequest != 101 ||
		port.Options["network_name"] != "provider" || sw.Config["mcast_ip4_src"] != "192.0.2.1" || sw.Config["dynamic-routing-vxlan-ifname"] != "ev4000" {
		t.Fatal(sw)
	}
	seg.BridgeActive = false
	seg.Spec.AddressMode = "MACOnly"
	seg.Spec.AllowedEtherTypes = []string{"0x88b5"}
	topo, err = switches(model.Snapshot{Segments: []model.Segment{seg}})
	if err != nil {
		t.Fatal(err)
	}
	sw = topo.Switches["lan"]
	if sw.WorkloadPorts == nil || len(sw.WorkloadPorts) != 0 {
		t.Fatal("empty MAC-only switch must disable stale workload ports")
	}
	if sw.Ports["ln-lan"].Options["network_name"] != "anchor-lan" {
		t.Fatal(sw.Ports)
	}
	for _, dir := range []string{"from-lport", "to-lport"} {
		if !slices.ContainsFunc(sw.ACLs, func(a nb.ACL) bool {
			return a.Direction == dir && a.Priority == 32761 && a.Action == "allow-stateless" && a.Match == "eth.type == {0x88b5}"
		}) ||
			!slices.ContainsFunc(sw.ACLs, func(a nb.ACL) bool {
				return a.Direction == dir && a.Priority == 32760 && a.Action == "drop" && a.Match == "1"
			}) {
			t.Fatal(sw.ACLs)
		}
	}
}

func TestLocalRelayRequiresMutualConsent(t *testing.T) {
	from, to := routedSegment(), routedSegment()
	to.Name, to.Switch = "db", "ls-db"
	from.Spec.Multicast = &api.SubnetSpecMulticast{Mode: "LocalRelay", DestinationSubnets: []string{"db"}, GroupCIDRs: []string{"239.0.0.0/8", "ff3e::/32"}}
	to.Spec.Multicast = &api.SubnetSpecMulticast{Mode: "LocalRelay", DestinationSubnets: []string{"app"}, GroupCIDRs: []string{"239.2.0.0/16", "ff00::/8"}}
	plan := model.Snapshot{Segments: []model.Segment{from, to}}
	matches, err := relayMatches(plan, to)
	if err != nil || !slices.Equal(matches, []string{"(ip4.src == 10.0.0.0/24 && ip4.dst == 239.2.0.0/16)", "(ip6.src == fd00::/64 && ip6.dst == ff3e::/32)"}) {
		t.Fatal(matches, err)
	}
	topo, err := switches(plan)
	if err != nil || topo.Routers["lr"].Options["mcast_relay"] != "true" || topo.Switches["ls-db"].Config["mcast_ip6_src"] != "fe80::ff:fe00:1" {
		t.Fatal(topo, err)
	}
	to.Spec.Multicast.GroupCIDRs = []string{"10.0.0.0/8"}
	if _, err := relayMatches(plan, to); err == nil {
		t.Fatal("unicast group accepted")
	}
	to.Spec.Multicast.DestinationSubnets = nil
	if got, err := relayMatches(plan, to); err != nil || len(got) > 0 {
		t.Fatal(got, err)
	}
}

func TestRejectInvalidTopology(t *testing.T) {
	for name, plan := range map[string]model.Snapshot{
		"orphan VIP":         {Services: []model.VIP{{Switch: "gone"}}},
		"orphan ACL":         {Policies: []model.ACL{{Switch: "gone"}}},
		"missing router":     {Segments: []model.Segment{{Routes: []model.Route{{Dst: "10.0.0.0/24"}}}}},
		"missing EtherTypes": {Segments: []model.Segment{{Spec: api.SubnetSpec{AddressMode: "MACOnly"}}}},
		"orphan gateway":     {Segments: []model.Segment{{Spec: api.SubnetSpec{Type: "L3"}, Gateways: []netip.Addr{netip.MustParseAddr("10.0.0.1")}}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := transaction(plan); err == nil {
				t.Error("accepted invalid plan")
			}
		})
	}
}

func TestNativeDHCPOptions(t *testing.T) {
	seg := routedSegment()
	seg.Spec.DHCP = &api.DHCP{IPv4: &api.DHCPIPv4{Mode: "OVNNative"}, IPv6: &api.DHCPIPv6{Mode: "OVNNative"}}
	prefix := netip.MustParsePrefix("10.0.0.9/24")
	v4, err := lease(seg, prefix)
	if err != nil || v4.Cidr != "10.0.0.0/24" || v4.Options["lease_time"] != "3600" || v4.Options["router"] != "10.0.0.1" || v4.Options["mtu"] != "1400" {
		t.Fatal(v4, err)
	}
	seg.Gateways = nil
	if _, err := lease(seg, prefix); err == nil {
		t.Fatal("missing DHCP identity accepted")
	}
	cfg := seg.Spec.DHCP.IPv4
	cfg.ServerAddressRange = "10.0.0.10-10.0.0.12"
	cfg.LeaseSeconds = 900
	v4, err = lease(seg, prefix)
	if err != nil || v4.Options["server_id"] != "10.0.0.10" || v4.Options["router"] != "" || v4.Options["lease_time"] != "900" {
		t.Fatal(v4, err)
	}
	seg.DHCPServer = netip.MustParseAddr("10.0.0.11")
	v4, err = lease(seg, prefix)
	if err != nil || v4.Options["server_id"] != "10.0.0.11" {
		t.Fatal(v4, err)
	}
	cfg.Mode = "External"
	if _, err := lease(seg, prefix); err == nil {
		t.Fatal("missing adapter accepted")
	}
	cfg.Mode = "Disabled"
	if row, err := lease(seg, prefix); err != nil || row != nil {
		t.Fatal(row, err)
	}
	v6, err := lease(seg, seg.Prefixes[1])
	if err != nil || v6.Options["server_id"] != seg.GatewayMAC {
		t.Fatal(v6, err)
	}
}

func TestWorkloadPortSecurity(t *testing.T) {
	_, d := test.Databases(t)
	c := Client{DB: d}
	ctx := t.Context()
	seg := routedSegment()
	plan, err := transaction(model.Snapshot{Segments: []model.Segment{seg}})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Reconcile(ctx, plan); err != nil {
		t.Fatal(err)
	}
	p := model.Port{Name: "pod", Switch: seg.Switch, MAC: "02:00:00:00:00:04"}
	if err := c.PutPort(ctx, p, seg); err == nil {
		t.Fatal("missing addresses")
	}
	p.Addresses = []netip.Prefix{netip.MustParsePrefix("10.0.0.4/24"), netip.MustParsePrefix("10.0.0.5/24"), netip.MustParsePrefix("fd00::4/64")}
	if err := c.PutPort(ctx, p, seg); err != nil {
		t.Fatal(err)
	}
	row := oneNB[nb.LogicalSwitchPort](t, d, func(port *nb.LogicalSwitchPort) bool { return port.Name == "pod" })
	if !slices.Equal(row.Addresses, []string{p.MAC + " 10.0.0.4 10.0.0.5 fd00::4"}) || !slices.Equal(row.Addresses, row.PortSecurity) {
		t.Fatal(row)
	}
	if err := c.DeletePort(ctx, p.Name, "absent"); err != nil {
		t.Fatal(err)
	}
}

func TestMLDQuerier(t *testing.T) {
	seg := routedSegment()
	seg.Spec.Type = api.SubnetTypeL2
	seg.Spec.Multicast = &api.SubnetSpecMulticast{Mode: api.MulticastModeSnooping, QuerierMAC: "00:11:22:33:44:55", QuerierAddress: "10.0.0.20"}
	check := func(wantIPv4 string) {
		t.Helper()
		topo, err := switches(model.Snapshot{Segments: []model.Segment{seg}})
		if err != nil {
			t.Fatal(err)
		}
		cfg := topo.Switches[seg.Switch].Config
		if cfg[mcastIPv6Source] != "fe80::211:22ff:fe33:4455" || cfg[mcastIPv4Source] != wantIPv4 || cfg[mcastQuerier] != optionEnabled {
			t.Fatal(cfg)
		}
	}
	check("10.0.0.20")
	seg.Spec.Multicast.QuerierAddress = ""
	seg.Prefixes = seg.Prefixes[1:]
	check("")
	seg.Spec.Multicast.QuerierMAC = "ff:ff:ff:ff:ff:ff"
	if _, err := switches(model.Snapshot{Segments: []model.Segment{seg}}); err == nil {
		t.Fatal("accepted multicast querier MAC")
	}
}
