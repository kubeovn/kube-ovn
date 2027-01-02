package egress

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func testGateway() model.Snapshot {
	p := &api.EgressPolicySpec{
		Mode: "Centralized", ECMP: true,
		GatewaySelector: &metav1.LabelSelector{MatchLabels: map[string]string{"zone": "c"}},
		SNAT:            api.EgressPolicySpecSNAT{Enabled: true, Backend: "OVN", Pool: "203.0.113.20-203.0.113.40"},
		Uplink:          &api.EgressPolicySpecUplink{Physnet: "internet", VLAN: 330, CIDR: "203.0.113.0/24", NextHop: "203.0.113.1"},
	}
	seg := model.Segment{
		UID: "sub", Name: "app", NetworkUID: "blue", Switch: "app-c", Router: "lr-c", HostName: "eg-c", GatewayIndex: 2,
		EgressUID: "policy", Egress: p, EgressSources: []model.EgressSource{{IP: netip.MustParseAddr("10.40.2.10"), Labels: map[string]string{"role": "web"}}},
		Spec: api.SubnetSpec{CIDRs: []string{"10.40.0.0/16"}},
	}
	return model.Snapshot{Host: model.Host{UID: "gateway", Name: "node-c", Labels: map[string]string{"zone": "c"}}, Segments: []model.Segment{seg}}
}

func TestOVN(t *testing.T) {
	s := testGateway()
	second := s.Segments[0]
	second.UID, second.Switch = "db", "db-c"
	second.Spec.CIDRs = []string{"10.41.0.0/16"}
	second.EgressSources = []model.EgressSource{{IP: netip.MustParseAddr("10.41.2.11")}}
	s.Segments = append(s.Segments, second, model.Segment{Transit: true, NetworkUID: "blue", Switch: "tr-fast"})
	topo := db.NewTopology()
	if err := OVN(s, topo); err != nil {
		t.Fatal(err)
	}
	g := names(s, s.Segments[0])
	gateway, tenant := topo.Routers[g.router], topo.Routers["lr-c"]
	if len(topo.Routers) != 2 || len(topo.Switches) != 2 || gateway == nil || tenant == nil || len(tenant.Ports) != 1 || gateway.Options["chassis"] != "gateway" {
		t.Fatal("policy should reuse its gateway")
	}
	outside := topo.Switches[g.outside]
	uplink := outside.Ports["uplink-"+g.outside]
	if len(outside.Ports) != 2 || uplink == nil || uplink.Options["network_name"] != "internet" || uplink.TagRequest == nil || *uplink.TagRequest != 330 {
		t.Fatalf("bad uplink: %+v", outside)
	}
	if len(gateway.NAT) != 2 || len(tenant.Routes) != 3 || len(tenant.Policies) != 3 {
		t.Fatal(gateway, tenant)
	}
	fallback, guard := tenant.Routes[1], tenant.Policies[0]
	if fallback.RouteTable != "" || fallback.IPPrefix != model.IPv4DefaultRoute || fallback.Nexthop != tenant.Routes[0].Nexthop ||
		fallback.OutputPort == nil || *fallback.OutputPort != g.port {
		t.Fatal(fallback)
	}
	link := netip.PrefixFrom(netip.MustParseAddr(fallback.Nexthop), 30).Masked()
	wantGuard := `inport == {"` + g.port + `", "rp-tr-fast"} && outport == "` + g.port + `" && ip4.dst != ` + link.String()
	if guard.Action != "drop" || guard.Priority >= egressRoutePriority || guard.Match != wantGuard {
		t.Fatal(guard)
	}
	for i, seg := range s.Segments[:2] {
		nat, route, policy := gateway.NAT[i], tenant.Routes[2*i], tenant.Policies[i+1]
		if nat.Type != "snat" || nat.ExternalIP != "203.0.113.21" || nat.LogicalIP != seg.Spec.CIDRs[0] || route.RouteTable != seg.Switch || route.OutputPort == nil || *route.OutputPort != g.port || !strings.Contains(policy.Match, `inport == "rp-tr-fast"`) {
			t.Fatal(nat, route, policy)
		}
	}
	s.Segments[0].GatewayIndex = 100
	if err := OVN(s, db.NewTopology()); err == nil {
		t.Error("pool exhaustion")
	}
	s.Host.Labels = nil
	topo = db.NewTopology()
	if err := OVN(s, topo); err != nil || len(topo.Routers) != 0 || len(topo.Switches) != 0 {
		t.Fatal("unselected gateway", topo, err)
	}
}

func TestCentralizedHostTransit(t *testing.T) {
	s := testGateway()
	seg := &s.Segments[0]
	seg.Egress.SNAT.Backend = api.SNATBackendHost
	seg.Hosts = []netip.Addr{netip.MustParseAddr("10.40.3.2"), netip.MustParseAddr("fd40:3::2")}
	seg.Prefixes = []netip.Prefix{netip.MustParsePrefix("10.40.3.0/24"), netip.MustParsePrefix("fd40:3::/64")}
	seg.Spec.CIDRs = append(seg.Spec.CIDRs, "fd40::/16")
	seg.EgressSources = append(seg.EgressSources, model.EgressSource{IP: netip.MustParseAddr("fd40:2::10")})
	s.Segments = append(s.Segments,
		model.Segment{Transit: true, NetworkUID: "blue", Switch: "tr-fast"},
		model.Segment{Transit: true, NetworkUID: "blue", Switch: "native", HostName: "kr1"},
		model.Segment{Transit: true, NetworkUID: "red", Switch: "tr-other"},
	)
	topo := db.NewTopology()
	router := topo.Router(seg.Router)
	router.Route("", "10.40.2.0/24", "172.30.10.2", "rp-tr-fast")
	if err := OVN(s, topo); err != nil {
		t.Fatal(err)
	}
	if len(router.Routes) != 3 || len(router.Policies) != 4 || router.Routes[0].IPPrefix != "10.40.2.0/24" {
		t.Fatal(router)
	}
	for i, want := range []struct{ prefix, guard, match string }{
		{model.IPv4DefaultRoute, "ip4.dst != 10.40.3.0/24", "ip4.src == {10.40.2.10} && ip4.dst != 10.40.0.0/16"},
		{model.IPv6DefaultRoute, "ip6.dst != fd40:3::/64", "ip6.src == {fd40:2::10} && ip6.dst != fd40::/16"},
	} {
		route := router.Routes[i+1]
		if route.RouteTable != "" || route.IPPrefix != want.prefix || route.Nexthop != seg.Hosts[i].String() ||
			route.OutputPort == nil || *route.OutputPort != "rp-app-c" {
			t.Fatal(route)
		}
		guard, reroute := router.Policies[2*i], router.Policies[2*i+1]
		if guard.Action != "drop" || guard.Priority >= reroute.Priority ||
			guard.Match != `inport == {"rp-native", "rp-tr-fast"} && outport == "rp-app-c" && `+want.guard {
			t.Fatal(guard)
		}
		if reroute.Action != "reroute" || !slices.Equal(reroute.Nexthops, []string{route.Nexthop}) ||
			reroute.Match != `inport == "rp-tr-fast" && `+want.match {
			t.Fatal(reroute)
		}
	}
	s.Segments[0].EgressSources = nil
	topo = db.NewTopology()
	if err := OVN(s, topo); err != nil || len(topo.Routers) != 0 {
		t.Fatal("empty source set opened a route", topo, err)
	}
}

func TestNodePolicyAndAddressSelection(t *testing.T) {
	h := testGateway().Host
	policies := []api.NodePolicy{{Name: "default"}, {Name: "chosen", NodeName: "node-c", Priority: 100}, {Name: "another", NodeName: "node-a", Priority: 200}}
	if got, err := selectPolicy(h, policies); err != nil || got.Name != "chosen" {
		t.Fatal(got, err)
	}
	if _, err := selectPolicy(h, append(policies, policies[1])); err == nil {
		t.Fatal("ambiguous policy accepted")
	}
	d := testDomain()
	p := d.routes[0]
	r := api.SNATRule{Action: "SNAT", Source: &api.SNATSource{Type: "RoutePreferredSource"}, FallbackSources: []api.SNATSource{{Type: "InterfaceAddress", AddressCIDR: "203.0.113.128/25"}}}
	got, err := d.translation(r, p)
	if err != nil || got.ips[0].String() != "203.0.113.130" {
		t.Fatal(got, err)
	}
	r.Source = &api.SNATSource{Type: "InterfaceAddress"}
	if _, err := d.translation(r, p); err == nil {
		t.Fatal("ambiguous address fell through to fallback")
	}
	r.Source.Selection = "LowestIP"
	got, err = d.translation(r, p)
	if err != nil || got.ips[0].String() != "203.0.113.31" {
		t.Fatal(got, err)
	}
	r.Source = &api.SNATSource{Type: "Fixed", Address: "203.0.113.31"}
	got, err = d.translation(r, p)
	if err != nil || got.ips[0].String() != "203.0.113.31" {
		t.Fatal(got, err)
	}
}

func testDomain() domain {
	wan := []netip.Addr{netip.MustParseAddr("203.0.113.130"), netip.MustParseAddr("203.0.113.31")}
	d := domain{addresses: map[string][]netip.Addr{"wan-c": wan}}
	for _, raw := range []string{"0.0.0.0/0", "198.18.0.0/16", "198.18.4.0/24"} {
		p := path{prefix: netip.MustParsePrefix(raw), gateway: netip.MustParseAddr("203.0.113.1"), iface: "wan-c", table: 10010}
		if p.prefix.Bits() == 16 {
			p.preferred = wan[1]
		}
		d.routes = append(d.routes, p)
	}
	return d
}

func TestHostRoutes(t *testing.T) {
	s := testGateway()
	s.Native = map[string]api.RouteNode{"sub": {Source: api.Source{Interface: "uplink"}}}
	s.Segments[0].Prefixes = []netip.Prefix{netip.MustParsePrefix("10.40.2.0/24")}
	s.Segments[0].NativeSources = []netip.Prefix{netip.MustParsePrefix("10.42.0.0/24")}
	snat := &s.Segments[0].Egress.SNAT
	snat.Backend = "Host"
	snat.Pool = ""
	snat.NodePolicies = []api.NodePolicy{{Name: "local", Rules: []api.SNATRule{
		{
			Match: &api.FlowMatch{
				Route: &api.FlowMatchRoute{Table: 10010, Prefix: "198.18.0.0/16", NextHop: "203.0.113.1"}, Protocol: "TCP", DestinationPorts: []int64{443},
				SourceNodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "web"}},
			},
			Action: "SNAT", Source: &api.SNATSource{Type: "RoutePreferredSource"},
		},
		{Match: &api.FlowMatch{DestinationCIDRs: []string{"198.18.0.0/16"}}, Action: "Drop"},
		{Action: "SNAT", Source: &api.SNATSource{Type: "Masquerade"}},
	}}}
	lookup := func(model.Segment, map[string]bool) (domain, error) { return testDomain(), nil }
	b, err := compile(s, lookup)
	if err != nil || len(b.errors) > 0 {
		t.Fatal(err, b)
	}
	checkRule(t, b, classifyChain, input("uplink"), output("eg-c"), matchPrefix(sourceAddress, netip.MustParsePrefix("10.42.0.0/24")), matchPrefix(destinationAddress, s.Segments[0].Prefixes[0]), accept())
	checkRule(t, b, ingressZoneChain, setZone(b.external[replyKey{"wan-c", netip.MustParseAddr("203.0.113.31")}]))
	checkRule(t, b, restoreChain, expressions{bitwise(^replyMark, replyMark), &expr.Meta{Key: expr.MetaKeyMARK, Register: register, SourceRegister: true}})
	checkRule(t, b, translateChain, expressions{&expr.Immediate{Register: register, Data: netip.MustParseAddr("203.0.113.31").AsSlice()}, &expr.NAT{Type: expr.NATTypeSourceNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: register}})
	checkRule(t, b, translateChain, expressions{&expr.Masq{}})
	checkRule(t, b, verifyChain, expressions{ct(expr.CtKeySTATUS), bitwise(ctSourceNAT, 0), different(native32(0))})
	denyMoreSpecific := checkRule(t, b, classifyChain, matchPrefix(destinationAddress, netip.MustParsePrefix("198.18.4.0/24")), deny())
	fixed := checkRule(t, b, classifyChain, output("wan-c"), nextHop(netip.MustParseAddr("203.0.113.1")), matchAddress(sourceAddress, netip.MustParseAddr("10.40.2.10")), b.transport(unix.IPPROTO_TCP, []uint16{443}))
	if denyMoreSpecific >= fixed {
		t.Fatal("longest prefix handling")
	}
	topo := db.NewTopology()
	if err := OVN(s, topo); err != nil || len(topo.Routers) != 0 || len(topo.Switches) != 0 {
		t.Fatal("duplicate NAT backend")
	}
	snat.NodePolicies = slices.Concat(snat.NodePolicies, snat.NodePolicies)
	b, err = compile(s, lookup)
	if err != nil || len(b.errors) == 0 {
		t.Fatal("failed to block ambiguity", err, b)
	}
	checkRule(t, b, classifyChain, input("eg-c"), deny())
}

func TestVRFForwardingInterfaces(t *testing.T) {
	s := testGateway()
	seg := &s.Segments[0]
	seg.VRF = "blue"
	seg.Table = 10010
	seg.Prefixes = []netip.Prefix{netip.MustParsePrefix("10.40.2.0/24")}
	seg.NativeSources = []netip.Prefix{netip.MustParsePrefix("10.42.0.0/24")}
	s.Native = map[string]api.RouteNode{seg.UID: {Source: api.Source{Interface: "uplink"}}}
	seg.Egress.SNAT = api.EgressPolicySpecSNAT{Backend: "Host"}
	b, err := compile(s, func(model.Segment, map[string]bool) (domain, error) { return testDomain(), nil })
	if err != nil || len(b.errors) != 0 {
		t.Fatal(err, b)
	}
	checkRule(t, b, ingressZoneChain, input("eg-c"))
	checkRule(t, b, restoreChain, direction(ctReply), input("wan-c"))
	checkRule(t, b, classifyChain, input("blue"), meta(metaSDIFName, []byte("eg-c\x00")), expressions{ct(expr.CtKeyZONE)})
	checkRule(t, b, classifyChain, direction(ctReply), input("blue"), meta(metaSDIFName, []byte("wan-c\x00")), output("eg-c"))
	checkRule(t, b, classifyChain, input("blue"), meta(metaSDIFName, []byte("uplink\x00")), output("eg-c"))
	checkRule(t, b, classifyChain, meta(metaSDIFName, []byte("eg-c\x00")), deny())
	checkRule(t, b, classifyChain, input("eg-c"), deny())
}

func TestAPIServerForwarding(t *testing.T) {
	server := netip.MustParseAddrPort("192.0.2.240:17443")
	seg := model.Segment{
		Spec: api.SubnetSpec{Type: "L3"}, Table: 254, Switch: "ls-client", Router: "lr-main",
		HostName: "kh0", Hosts: []netip.Addr{netip.MustParseAddr("10.40.2.2")},
		Prefixes: []netip.Prefix{netip.MustParsePrefix("10.40.2.0/24")},
	}
	s := model.Snapshot{APIServer: server, Services: []model.VIP{{Switch: seg.Switch, APIServer: true, Backends: []string{server.String()}}}, Segments: []model.Segment{seg}}
	topo := db.NewTopology()
	if err := OVN(s, topo); err != nil {
		t.Fatal(err)
	}
	router := topo.Routers[seg.Router]
	if len(router.Routes) != 1 || router.Routes[0].RouteTable != seg.Switch || router.Routes[0].IPPrefix != "192.0.2.240/32" || router.Routes[0].Nexthop != "10.40.2.2" {
		t.Fatal(router.Routes)
	}
	const endpoint = `inport == "rp-ls-client" && ip4.dst == 192.0.2.240`
	if len(router.Policies) != 2 || router.Policies[0].Action != "allow" || router.Policies[0].Match != endpoint+" && tcp.dst == 17443" ||
		router.Policies[1].Action != "drop" || router.Policies[1].Match != endpoint || router.Policies[0].Priority <= router.Policies[1].Priority {
		t.Fatal(router.Policies)
	}
	s.Segments[0].Egress = &api.EgressPolicySpec{}
	topo = db.NewTopology()
	topo.Router(seg.Router).Route(seg.Switch, "::/0", "fd00::2", "uplink")
	topo.Router(seg.Router).Route("other", "0.0.0.0/0", "10.40.3.2", "other")
	if err := OVN(s, topo); err != nil {
		t.Fatal(err)
	}
	if routes := topo.Routers[seg.Router].Routes; len(routes) != 3 || routes[2].IPPrefix != "192.0.2.240/32" || routes[2].RouteTable != seg.Switch {
		t.Fatalf("unrelated defaults suppressed API route: %+v", routes)
	}
	topo = db.NewTopology()
	topo.Router(seg.Router).Route(seg.Switch, "0.0.0.0/0", "10.40.2.2", "rp-ls-client")
	if err := OVN(s, topo); err != nil {
		t.Fatal(err)
	}
	s.Segments[0].Egress = nil
	policies := topo.Routers[seg.Router].Policies
	if len(policies) != 1 || policies[0].Priority != 16000 || policies[0].Match != `inport == "rp-ls-client" && ip4.dst == 192.0.2.240 && tcp.dst == 17443` || policies[0].Action != "reroute" || !slices.Equal(policies[0].Nexthops, []string{"10.40.2.2"}) {
		t.Fatal(policies)
	}
	b, err := compile(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRule(t, b, translateChain, input("kh0"), matchPrefix(sourceAddress, seg.Prefixes[0]), matchAddress(destinationAddress, server.Addr()), b.transport(unix.IPPROTO_TCP, []uint16{17443}), expressions{&expr.Masq{}})
	s.Segments[0].VRF = "tenant"
	topo = db.NewTopology()
	if err = OVN(s, topo); err != nil || len(topo.Routers) != 0 {
		t.Fatal(topo, err)
	}
	if b, err = compile(s, nil); err != nil || len(b.rules) != 0 {
		t.Fatal(b, err)
	}
}
