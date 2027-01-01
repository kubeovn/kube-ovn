package egress

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"golang.org/x/sys/unix"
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
	match, ok, err := trafficMatch(m, seg, p)
	if err != nil || !ok || match != "ip saddr { 10.40.2.10 } ip daddr { 198.18.1.0/24 } meta l4proto sctp sctp dport { 443 }" {
		t.Fatal(match, ok, err)
	}
	m.DestinationCIDRs = []string{"192.0.2.0/24"}
	if _, ok, err := trafficMatch(m, seg, p); err != nil || ok {
		t.Fatal(ok, err)
	}
	for _, bad := range []api.FlowMatch{
		{SourceCIDRs: []string{"bad"}},
		{DestinationCIDRs: []string{"bad"}},
		{Protocol: "ICMP", DestinationPorts: []int64{53}},
		{Protocol: "unknown"},
		{Protocol: "TCP", DestinationPorts: []int64{0}},
		{Protocol: "UDP", DestinationPorts: []int64{65536}},
	} {
		if _, _, err := trafficMatch(&bad, seg, p); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	seg.EgressSources = []model.EgressSource{{IP: netip.MustParseAddr("fd00::4")}}
	p.prefix = netip.MustParsePrefix("::/0")
	match, ok, err = trafficMatch(&api.FlowMatch{Protocol: "ICMPv6"}, seg, p)
	if err != nil || !ok || match != "ip6 saddr { fd00::4 } meta l4proto ipv6-icmp" {
		t.Fatal(match, ok, err)
	}
}

func TestReplyZoneIsolation(t *testing.T) {
	b := startBatch()
	zone, err := b.zone("blue")
	if err != nil || zone < 0x8000 {
		t.Fatal(zone, err)
	}
	addr := netip.MustParseAddr("192.0.2.5")
	for range 2 {
		if err := b.mapReply(zone, "wan", addr); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Count(b.String(), "ct zone set") != 2 {
		t.Fatalf("duplicate reply rules: %s", b.String())
	}
	if err := b.mapReply(zone+1, "wan", addr); err == nil {
		t.Fatal("shared reply address across zones")
	}
	if err := b.mapReply(zone+1, "other", addr); err != nil {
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
	for _, want := range []string{"ip daddr 10.96.0.1 counter drop", "ip daddr 10.40.0.0/16 counter drop", "ct status != snat ip saddr { 10.40.2.10 } accept"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(b.String(), "snat ip to") || strings.Contains(b.String(), "masquerade") {
		t.Fatal("translated NoSNAT traffic")
	}
}
