package model

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

func TestSegmentAddresses(t *testing.T) {
	s := Segment{
		Spec: api.SubnetSpec{Type: "L3"}, Table: 254, HostName: "host",
		Hosts:    []netip.Addr{netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("fd00::2")},
		Gateways: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
		Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("fd00::/64")},
	}
	if s.Gateway("IPv4") != s.Gateways[0] || s.Gateway("IPv6").IsValid() {
		t.Fatal("wrong gateway family")
	}
	for i, server := range []string{"192.0.2.1:6443", "[2001:db8::1]:6443"} {
		addr := s.APIHost(netip.MustParseAddrPort(server))
		if addr != s.Hosts[i] {
			t.Fatalf("%s host: %v", server, addr)
		}
		if prefix, err := s.Prefix(addr); err != nil || prefix.Addr() != addr || prefix.Masked() != s.Prefixes[i] {
			t.Fatalf("host prefix: %s, %v", prefix, err)
		}
	}
	if _, err := s.Prefix(netip.MustParseAddr("10.1.0.2")); err == nil {
		t.Fatal("accepted address outside subnet")
	}
	for _, server := range []string{"127.0.0.1:6443", "192.0.2.1:0", "[ff02::1]:443"} {
		if s.APIHost(netip.MustParseAddrPort(server)).IsValid() {
			t.Errorf("accepted %s", server)
		}
	}
	for name, change := range map[string]func(*Segment){
		"VRF":          func(s *Segment) { s.VRF = "red" },
		"table":        func(s *Segment) { s.Table = 101 },
		"disabled":     func(s *Segment) { s.Spec.ServiceScope = "Disabled" },
		"no host":      func(s *Segment) { s.HostName = "" },
		"wrong family": func(s *Segment) { s.Hosts = s.Hosts[1:] },
		"layer two":    func(s *Segment) { s.Spec.Type = "L2" },
	} {
		other := s
		change(&other)
		if other.APIHost(netip.MustParseAddrPort("192.0.2.1:6443")).IsValid() {
			t.Errorf("API bypass for %s", name)
		}
	}
}

func TestOverlayNodeOverride(t *testing.T) {
	peer := api.Peer{
		Address: "192.0.2.11", RemoteASN: 65100, Families: []string{"evpn"},
		AuthSecretRef: &api.PeerAuthSecretRef{Namespace: "routing", Name: "peer", Key: "password"},
	}
	excluded := peer
	excluded.Address = "192.0.2.12"
	excluded.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"zone": "other"}}
	s := Snapshot{
		Backend: "gobgp", Host: Host{Name: "worker", Labels: map[string]string{"zone": "west"}},
		Profiles: map[string]api.FabricProfileSpec{"fabric": {
			LocalASN: 65000, RTAdmin: 65002,
			Overrides: []api.FabricProfileSpecOverride{
				{NodeName: "other", LocalASN: 65099},
				{NodeName: "worker", LocalASN: 65001, RouterID: "192.0.2.10", Peers: []api.Peer{peer, excluded}},
			},
		}},
		Segments: []Segment{
			{
				Switch: "lan", VNI: 42, UDP: 8472, Fabric: "fabric", Source: api.Source{Address: "198.51.100.3"},
				HostName: "host", HostMAC: MAC("host"), Hosts: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
			},
			{
				Switch: "transit", VNI: 43, UDP: 4789, Fabric: "fabric", Source: api.Source{Address: "198.51.100.4"},
				Transit: true, GatewayMAC: MAC("gateway"), Gateways: []netip.Addr{netip.MustParseAddr("10.20.0.1")},
			},
		},
	}
	s.WorkloadPorts = map[string]string{"primary": "lan", "extra": "lan"}
	pods := []Pod{{Ports: []Port{
		{Name: "primary", Switch: "lan", MAC: MAC("pod"), Addresses: []netip.Prefix{netip.MustParsePrefix("10.0.0.3/24"), netip.MustParsePrefix("fd00::3/64")}},
		{Name: "extra", Switch: "lan", MAC: MAC("mac-only")},
		{Name: "removed", Switch: "lan", MAC: MAC("stale")},
		{Switch: "unknown", MAC: MAC("other")},
	}}}
	plan, err := s.BGP(1179, pods)
	if err != nil || len(plan.Domains) != 1 {
		t.Fatal(plan, err)
	}
	d := plan.Domains[0]
	if d.ASN != 65001 || d.RouterID != "192.0.2.10" || len(d.Peers) != 1 || len(d.VNIs) != 2 {
		t.Fatal(d)
	}
	p := d.Peers[0]
	if p.Address != peer.Address || p.RemotePort != 1179 || p.SourceAddress != d.RouterID || p.AuthSecretRef == nil || p.AuthSecretRef.Name != "peer" {
		t.Fatal(p)
	}
	v := d.VNIs[0]
	if v.RT != "65002:42" || v.VTEP != "198.51.100.3" || v.Port != 8472 || len(v.MACs) != 3 || len(d.VNIs[1].MACs) != 1 {
		t.Fatal(d.VNIs)
	}
	got := map[string][]string{}
	for _, m := range v.MACs {
		got[m.Address] = m.IPs
	}
	want := map[string][]string{MAC("host"): {"10.0.0.1"}, MAC("pod"): {"10.0.0.3", "fd00::3"}, MAC("mac-only"): nil}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("advertisements: %v", got)
	}
}

func TestNativeDualStack(t *testing.T) {
	node := api.RouteNode{
		LocalASN: 65000, Source: api.Source{Address: "192.0.2.10", Interface: "uplink"},
		Peers: []api.Peer{{Address: "192.0.2.11", RemotePort: 2179, RemoteASN: 65001}},
	}
	s := Snapshot{
		Backend: "frr-k8s", Native: map[string]api.RouteNode{"app": node},
		Host: Host{Addresses: map[string][]netip.Addr{"uplink": {netip.MustParseAddr("fe80::1"), netip.MustParseAddr("2001:db8::10")}}},
		Segments: []Segment{
			{UID: "app", VRF: "blue", Table: 1001, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/24"), netip.MustParsePrefix("fd00:1::/64")}},
			{Transit: true, VRF: "blue", NativeCIDRs: []string{"10.1.0.0/16", "fd00::/8"}},
			{Transit: true, VRF: "red", NativeCIDRs: []string{"10.2.0.0/16"}},
		},
	}
	plan, err := s.BGP(179, nil)
	if err != nil || len(plan.Domains) != 1 {
		t.Fatal(plan, err)
	}
	d := plan.Domains[0]
	routes := []routing.Prefix{{CIDR: "10.1.0.0/24", NextHop: "192.0.2.10"}, {CIDR: "fd00:1::/64", NextHop: "2001:db8::10"}}
	if d.Table != 1001 || d.VRF != "blue" || len(d.VNIs) != 0 || !slices.Equal(d.Prefixes, routes) || len(d.Peers) != 1 {
		t.Fatal(d)
	}
	p := d.Peers[0]
	if !slices.Equal(p.Families, []string{"unicast"}) || p.RemotePort != 2179 ||
		!slices.Equal(p.ExportPrefixes, []string{"10.1.0.0/24", "fd00:1::/64"}) || !slices.Equal(p.ImportPrefixes, s.Segments[1].NativeCIDRs) {
		t.Fatal(p)
	}
	for _, ips := range [][]netip.Addr{nil, {netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::2")}} {
		s.Host.Addresses["uplink"] = ips
		if _, err := s.BGP(179, nil); err == nil || !strings.Contains(err.Error(), "one IPv6 address") {
			t.Fatalf("ambiguous next hop: %v", err)
		}
	}
}

func TestIPv6PeerSource(t *testing.T) {
	const local = "2001:db8::1"
	for _, backend := range []string{"gobgp", "frr-k8s"} {
		profile := api.FabricProfileSpec{LocalASN: 65000, RouterID: "192.0.2.1", Peers: []api.Peer{
			{Address: "2001:db8::2", RemoteASN: 65000, Families: []string{"evpn"}},
		}}
		s := Snapshot{
			Backend: backend, Profiles: map[string]api.FabricProfileSpec{"fabric": profile},
			Segments: []Segment{{Fabric: "fabric", VNI: 42, Source: api.Source{Address: local, Interface: "wan"}}},
		}
		check := func(want string) {
			t.Helper()
			plan, err := s.BGP(179, nil)
			if err != nil || plan.Domains[0].Peers[0].SourceAddress != want || plan.Domains[0].RouterID != profile.RouterID {
				t.Fatalf("%s: %v, %v", backend, plan, err)
			}
		}
		check(local)
		s.Segments[0].Source.Address = "192.0.2.1"
		s.Host.Addresses = map[string][]netip.Addr{"wan": {netip.MustParseAddr(local)}}
		check(local)
		s.Host.Addresses["wan"] = append(s.Host.Addresses["wan"], netip.MustParseAddr("2001:db8::3"))
		if _, err := s.BGP(179, nil); err == nil {
			t.Fatal("accepted ambiguous IPv6 source")
		}
		profile.Peers[0].SourceAddress = "2001:db8::3"
		check("2001:db8::3")
	}
}
