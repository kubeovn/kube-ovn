package egress

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestSourceFallback(t *testing.T) {
	d := testDomain()
	v6 := netip.MustParseAddr("2001:db8::20")
	d.addresses["wan-c"] = append(d.addresses["wan-c"], v6)
	d.addresses["wan-b"] = []netip.Addr{netip.MustParseAddr("192.0.2.10")}
	p := d.routes[0]
	rule := api.SNATRule{
		Action: "SNAT", Source: &api.SNATSource{Type: "Fixed", Address: "192.0.2.10"},
		FallbackSources: []api.SNATSource{{Type: "RoutePreferredSource"}, {Type: "Masquerade"}},
	}
	got, err := d.translation(rule, p)
	want := []netip.Addr{netip.MustParseAddr("203.0.113.31"), netip.MustParseAddr("203.0.113.130")}
	if err != nil || got.action != "Masquerade" || !slices.Equal(got.ips, want) {
		t.Fatal(got, err)
	}
	for _, iface := range []string{"wan-b", "AnyAllowed"} {
		rule.Source = &api.SNATSource{Type: "InterfaceAddress", Interface: iface, Selection: "LowestIP"}
		if got, err := d.translation(rule, p); err != nil || got.action != "SNAT" || !slices.Equal(got.ips, d.addresses["wan-b"]) {
			t.Fatal(got, err)
		}
	}
	p.prefix = netip.MustParsePrefix("::/0")
	if got, err := d.translation(rule, p); err != nil || !slices.Equal(got.ips, []netip.Addr{v6}) {
		t.Fatal(got, err)
	}
	for _, source := range []api.SNATSource{
		{Type: "Fixed", Address: "bad"},
		{Type: "InterfaceAddress", AddressCIDR: "bad"},
		{Type: "InterfaceAddress", Selection: "random"},
		{Type: "Masquerade"},
		{Type: "Unknown"},
	} {
		rule.Source = &source
		if _, err := d.translation(rule, p); err == nil {
			t.Errorf("invalid source fell through to fallback: %+v", source)
		}
	}
	for _, r := range []api.SNATRule{
		{Action: "SNAT"}, {Action: "Drop", Source: rule.Source}, {Action: "NoSNAT", FallbackSources: rule.FallbackSources},
	} {
		if _, err := d.translation(r, p); err == nil {
			t.Errorf("invalid rule accepted: %+v", r)
		}
	}
}

func TestMatchRouteAndTraffic(t *testing.T) {
	p := testDomain().routes[1]
	p.protocol = unix.RTPROT_BGP
	m := &api.FlowMatch{
		OutputInterface: p.iface, Protocol: "SCTP", DestinationPorts: []int64{443, 443},
		SourceCIDRs: []string{"10.40.2.0/24"}, DestinationCIDRs: []string{"198.18.1.0/24", "192.0.2.0/24"},
		Route: &api.FlowMatchRoute{Protocol: "186", Table: 10010, NextHop: "203.0.113.1", Prefix: "198.18.0.0/16"},
	}
	if !matchesRoute(m, p) {
		t.Fatal("numeric protocol mismatch")
	}
	m.Route.Protocol = p.protocol.String()
	if !matchesRoute(m, p) {
		t.Fatal("named protocol mismatch")
	}
	for _, change := range []func(*path){
		func(p *path) { p.iface = "other" },
		func(p *path) { p.protocol = unix.RTPROT_STATIC },
		func(p *path) { p.table = 254 },
		func(p *path) { p.gateway = netip.MustParseAddr("192.0.2.1") },
		func(p *path) { p.prefix = netip.MustParsePrefix("0.0.0.0/0") },
	} {
		other := p
		change(&other)
		if matchesRoute(m, other) {
			t.Errorf("matched wrong path %+v", other)
		}
	}
	seg := testGateway().Segments[0]
	sources, err := trafficSources(m, seg, unix.NFPROTO_IPV4)
	if err != nil || !slices.Equal(sources, []netip.Addr{netip.MustParseAddr("10.40.2.10")}) {
		t.Fatal(sources, err)
	}
	if _, err := trafficSources(&api.FlowMatch{SourceCIDRs: []string{"bad"}}, seg, unix.NFPROTO_IPV4); err == nil {
		t.Fatal("invalid source CIDR")
	}
	match, ok, err := trafficMatch(m, p)
	if err != nil || !ok || match.protocol != unix.IPPROTO_SCTP || !slices.Equal(match.ports, []uint16{443, 443}) || !slices.Equal(match.destinations, []netip.Prefix{netip.MustParsePrefix("198.18.1.0/24")}) {
		t.Fatal(match, ok, err)
	}
	m.DestinationCIDRs = []string{"192.0.2.0/24"}
	if _, ok, err := trafficMatch(m, p); err != nil || ok {
		t.Fatal(ok, err)
	}
	for _, bad := range []api.FlowMatch{
		{DestinationCIDRs: []string{"bad"}},
		{Protocol: "ICMP", DestinationPorts: []int64{53}},
		{Protocol: "unknown"},
		{Protocol: "TCP", DestinationPorts: []int64{0}},
		{Protocol: "UDP", DestinationPorts: []int64{65536}},
	} {
		if _, _, err := trafficMatch(&bad, p); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, ok, err := trafficMatch(&api.FlowMatch{Protocol: "ICMPv6"}, p); err != nil || ok {
		t.Fatalf("ICMPv6 matched IPv4 route: %v", err)
	}
	seg.EgressSources = []model.EgressSource{{IP: netip.MustParseAddr("fd00::4")}}
	p.prefix = netip.MustParsePrefix("::/0")
	if _, ok, err := trafficMatch(&api.FlowMatch{Protocol: "ICMP"}, p); err != nil || ok {
		t.Fatalf("ICMP matched IPv6 route: %v", err)
	}
	sources, err = trafficSources(nil, seg, unix.NFPROTO_IPV6)
	if err != nil || !slices.Equal(sources, []netip.Addr{netip.MustParseAddr("fd00::4")}) {
		t.Fatal(sources, err)
	}
	match, ok, err = trafficMatch(&api.FlowMatch{Protocol: "ICMPv6"}, p)
	if err != nil || !ok || match.protocol != unix.IPPROTO_ICMPV6 {
		t.Fatal(match, ok, err)
	}
}

func TestReplyZoneIsolation(t *testing.T) {
	b := startBatch()
	zone, err := b.zone("blue")
	if err != nil || zone < 0x8000 {
		t.Fatal(zone, err)
	}
	addrs := []netip.Addr{netip.MustParseAddr("192.0.2.5"), netip.MustParseAddr("192.0.2.6")}
	for range 2 {
		if err := b.mapReplies(zone, "wan", addrs); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.rules[ingressZoneChain]) != 1 || len(b.rules[localZoneChain]) != 1 || len(b.sets) != 1 {
		t.Fatal("duplicate reply rules")
	}
	checkRule(t, b, ingressZoneChain, input("wan"), b.addresses(destinationAddress, addrs), setZone(zone))
	checkRule(t, b, localZoneChain, output("wan"), b.addresses(sourceAddress, addrs), setZone(zone))
	if err := b.mapReplies(zone+1, "wan", addrs[1:]); err == nil {
		t.Fatal("shared reply address across zones")
	}
	if err := b.mapReplies(zone+1, "other", addrs); err != nil {
		t.Fatal(err)
	}
	b.zones[zone] = "red"
	if _, err := b.zone("blue"); err == nil {
		t.Fatal("zone collision ignored")
	}
}

func TestNoSNATGuards(t *testing.T) {
	s := testGateway()
	seg := s.Segments[0]
	seg.Egress.SNAT.Enabled = false
	s.Services = []model.VIP{{Switch: seg.Switch, Address: "10.96.0.1:443"}}
	b := startBatch()
	if err := b.segment(s, seg, testDomain()); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []netip.Prefix{netip.MustParsePrefix("10.96.0.1/32"), netip.MustParsePrefix("10.40.0.0/16")} {
		checkRule(t, b, classifyChain, matchPrefix(destinationAddress, dst), deny())
	}
	checkRule(t, b, verifyChain, expressions{ct(expr.CtKeySTATUS), bitwise(ctSourceNAT, 0), equal(native32(0))}, matchAddress(sourceAddress, netip.MustParseAddr("10.40.2.10")), accept())
	if len(b.rules[translateChain]) != 0 {
		t.Fatal("translated NoSNAT traffic")
	}
}

func TestNoSNATSourceSelection(t *testing.T) {
	s := testGateway()
	seg := s.Segments[0]
	seg.Egress.SNAT.NodePolicies = []api.NodePolicy{{Rules: []api.SNATRule{
		{Match: &api.FlowMatch{SourceCIDRs: []string{"10.40.2.10/32", "fd00::a/128"}}, Action: api.SNATActionNoSNAT},
		{Action: api.SNATActionDrop},
	}}}
	for _, raw := range []string{"10.40.2.11", "fd00::a", "fd00::b"} {
		seg.EgressSources = append(seg.EgressSources, model.EgressSource{IP: netip.MustParseAddr(raw)})
	}
	d := testDomain()
	d.routes = append(d.routes, path{iface: "wan-c", prefix: netip.MustParsePrefix("::/0")})
	b := startBatch()
	if err := b.segment(s, seg, d); err != nil {
		t.Fatal(err)
	}
	if len(b.marks) != 2 || len(b.sets) != 2 || len(b.rules[localZoneChain]) != 2 {
		t.Fatal("expected one mark, set and local zone rule per family")
	}
	for _, raw := range []string{"10.40.2.10", "fd00::a"} {
		ip := netip.MustParseAddr(raw)
		checkRule(t, b, classifyChain, matchAddress(sourceAddress, ip), expressions{ct(expr.CtKeyMARK)})
		ips := []netip.Addr{ip, ip.Next()}
		checkRule(t, b, classifyChain, b.addresses(sourceAddress, ips), deny())
		checkRule(t, b, verifyChain, b.addresses(sourceAddress, ips), accept())
	}
}

func TestIntervalSets(t *testing.T) {
	for _, tc := range []struct{ cidrs, keys []string }{
		{[]string{"10.0.1.0/24", "10.0.0.0/24", "10.0.0.0/28", "10.0.4.0/24"}, []string{"10.0.0.0", "10.0.2.0", "10.0.4.0", "10.0.5.0"}},
		{[]string{"128.0.0.0/1", "0.0.0.0/1"}, []string{"0.0.0.0"}},
		{[]string{"ffff::/16", "2001:db8::/32", "2001:db8::/64"}, []string{"2001:db8::", "2001:db9::", "ffff::"}},
	} {
		b := startBatch()
		var prefixes []netip.Prefix
		for _, cidr := range tc.cidrs {
			prefixes = append(prefixes, netip.MustParsePrefix(cidr))
		}
		b.prefixes(sourceAddress, prefixes)
		slices.Reverse(prefixes)
		b.prefixes(destinationAddress, prefixes)
		if len(b.sets) != 1 {
			t.Fatal("identical interval sets were not shared")
		}
		for _, set := range b.sets {
			if len(set.elements) != len(tc.keys) || !set.set.Interval {
				t.Fatalf("bad intervals %v", set.elements)
			}
			for i, e := range set.elements {
				addr, ok := netip.AddrFromSlice(e.Key)
				open := i == len(tc.keys)-1 && len(tc.keys)%2 == 1
				if !ok || addr.String() != tc.keys[i] || e.IntervalEnd != (i%2 == 1) || e.IntervalOpen != open {
					t.Fatalf("boundary %d: %v %+v", i, addr, e)
				}
			}
		}
	}
}
