package ovn

import (
	"context"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/test"
	"github.com/vishvananda/netlink"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func nbRows[T any](t *testing.T, d *db.Databases) []*T {
	t.Helper()
	rows, err := db.List[T](t.Context(), d, db.NB)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func oneNB[T any](t *testing.T, d *db.Databases, match func(*T) bool) *T {
	t.Helper()
	var result *T
	for _, m := range nbRows[T](t, d) {
		if match != nil && !match(m) {
			continue
		}
		if result != nil {
			t.Fatalf("multiple matching %T rows", m)
		}
		result = m
	}
	if result == nil {
		t.Fatalf("no matching %T row", result)
	}
	return result
}

func emptyNB[T any](t *testing.T, d *db.Databases) {
	t.Helper()
	if rows := nbRows[T](t, d); len(rows) != 0 {
		t.Fatalf("stale %T: %+v", rows[0], *rows[0])
	}
}

// FABRIC_OVN_TEST requires ovn-controller, northd, OVS, schemas, and a
// private network namespace. Use dummy switches exclusively.
func TestNorthbound(t *testing.T) {
	if os.Getenv("FABRIC_OVN_TEST") != "1" {
		t.Skip("requires isolated OVN binaries")
	}
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "fabric-rpf"}}
	if err := netlink.LinkAdd(link); err != nil {
		t.Fatal(err)
	}
	defer netlink.LinkDel(link)
	if err := disableRPFilter(link.Index); err != nil {
		t.Fatal(err)
	}
	if value, err := os.ReadFile("/proc/sys/net/ipv4/conf/fabric-rpf/rp_filter"); err != nil || string(value) != "0\n" {
		t.Fatalf("rp_filter = %q, err = %v", value, err)
	}
	const uid = "8a95b05e-a107-4576-9725-f88543d35147"
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	run := test.StartDatapath(t, ctx, uid)
	c := Client{DB: db.New(run)}
	defer c.DB.Close()
	database := c.DB
	seg := model.Segment{UID: "sub1", Switch: "ls-x", GatewayMAC: "02:00:00:00:01:01", HostMAC: "02:00:00:00:01:02", NetworkUID: "test", HostName: "kh0", Router: "lr-x", Prefixes: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")}, Gateways: []netip.Addr{netip.MustParseAddr("10.20.0.1")}, Hosts: []netip.Addr{netip.MustParseAddr("10.20.0.2")}, MTU: 1400, Spec: api.SubnetSpec{Type: "L3", DHCP: &api.DHCP{IPv4: &api.DHCPIPv4{Mode: "OVNNative"}}}, Routes: []model.Route{{Dst: "0.0.0.0/0", Via: "10.20.0.2", Out: "rp-ls-x", Table: "ls-x"}}}
	plan := model.Snapshot{Host: model.Host{UID: uid}, Segments: []model.Segment{seg, {Switch: "ls-y", VNI: 11001, NetworkUID: "test", Spec: api.SubnetSpec{Type: "L2", AddressMode: "MACOnly", AllowedEtherTypes: []string{"0x88b5"}}}}, Services: []model.VIP{{Address: "172.16.1.1:80", Backends: []string{"10.20.0.3:80"}, Protocol: "tcp", Switch: "ls-x"}}, Policies: []model.ACL{{Switch: "ls-x", Direction: "from-lport", Match: "ip4", Action: "allow-related", Priority: 2000, Tier: 1}}}
	var previous model.Snapshot
	for range 2 {
		b, err := transaction(plan)
		if err != nil {
			t.Fatal(err)
		}
		if err = c.commit(ctx, b, previous); err != nil {
			t.Fatal(err)
		}
		previous = plan
	}
	plan.Segments[0].Table = 254
	plan.APIServer = netip.MustParseAddrPort("192.0.2.20:6443")
	plan.Services[0].APIServer = true
	plan.Services[0].Backends = []string{plan.APIServer.String()}
	plan.Segments[0].Routes = append(plan.Segments[0].Routes, model.Route{Table: seg.Switch, Dst: "10.20.0.0/16", Via: "discard"})
	b, err := transaction(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.commit(ctx, b, previous); err != nil {
		t.Fatal(err)
	}
	previous = plan
	policyACL := func(m *nb.ACL) bool { return m.Priority == 2000 }
	vip := oneNB[nb.LoadBalancer](t, database, nil)
	if vip.Vips["172.16.1.1:80"] != plan.APIServer.String() {
		t.Fatal(vip)
	}
	acl := oneNB(t, database, policyACL)
	if acl.Tier != 1 || acl.Options["apply-after-lb"] != "true" {
		t.Fatal(acl)
	}
	discard := oneNB(t, database, func(m *nb.LogicalRouterStaticRoute) bool { return m.Nexthop == "discard" })
	if discard.RouteTable != seg.Switch {
		t.Fatal(discard)
	}
	// Force a server-side constraint error after planning a VIP removal.
	// The previous ACLs, VIP and generation must survive the failed commit.
	before := oneNB[nb.NBGlobal](t, database, nil).NbCfg
	bad := plan
	bad.Services = nil
	bad.Policies = []model.ACL{{Switch: seg.Switch, Direction: "from-lport", Priority: -1, Match: "ip4", Action: "drop"}}
	invalid, err := transaction(bad)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.commit(ctx, invalid, previous); err == nil {
		t.Fatal("accepted invalid priority")
	}
	if oneNB[nb.NBGlobal](t, database, nil).NbCfg != before || oneNB[nb.LoadBalancer](t, database, nil).UUID != vip.UUID || oneNB(t, database, policyACL).UUID != acl.UUID {
		t.Fatal("partial northbound commit")
	}
	port := model.Port{Name: "p1", Switch: "ls-x", MAC: "02:00:00:00:01:03", Addresses: []netip.Prefix{
		netip.MustParsePrefix("10.20.0.3/24"), netip.MustParsePrefix("10.20.0.4/24"), netip.MustParsePrefix("fd00::3/64"),
	}}
	dual := seg
	dual.Spec.DHCP = &api.DHCP{IPv4: seg.Spec.DHCP.IPv4, IPv6: &api.DHCPIPv6{Mode: "OVNNative"}}
	for range 2 {
		if err := c.PutPort(ctx, port, dual); err != nil {
			t.Fatal(err)
		}
		if err := c.Bind(ctx, "veth1", port.Name); err != nil {
			t.Fatal(err)
		}
	}
	if len(nbRows[nb.DHCPOptions](t, database)) != 2 {
		t.Fatal("expected one lease per family")
	}
	portNamed := func(m *nb.LogicalSwitchPort) bool { return m.Name == port.Name }
	p := oneNB(t, database, portNamed)
	for cidr, ref := range map[string]*string{"10.20.0.0/24": p.Dhcpv4Options, "fd00::/64": p.Dhcpv6Options} {
		lease := oneNB(t, database, func(m *nb.DHCPOptions) bool { return m.Cidr == cidr })
		if ref == nil || *ref != lease.UUID || lease.ExternalIDs["port"] != port.Name {
			t.Fatal(p, lease)
		}
	}
	wrong := port
	wrong.Switch = "ls-y"
	if err := c.PutPort(ctx, wrong, dual); err == nil {
		t.Fatal("moved existing port across switches")
	}
	if err := c.PutPort(ctx, port, seg); err != nil {
		t.Fatal(err)
	}
	if err := c.commit(ctx, b, previous); err != nil {
		t.Fatal(err)
	}
	after := oneNB(t, database, portNamed)
	if after.Enabled == nil || *after.Enabled {
		t.Fatal("workload still enabled after losing its policy")
	}
	plan.WorkloadPorts = map[string]string{port.Name: port.Switch}
	restored, err := transaction(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.commit(ctx, restored, previous); err != nil {
		t.Fatal(err)
	}
	after = oneNB(t, database, portNamed)
	if after.Enabled == nil || !*after.Enabled {
		t.Fatal("workload stayed disabled after policy recovery")
	}
	if after.UUID != p.UUID || after.Dhcpv6Options != nil || len(nbRows[nb.DHCPOptions](t, database)) != 1 {
		t.Fatal(after)
	}
	if err := c.Check(ctx, "veth1", port.Name); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.DeletePort(ctx, port.Name, "veth1"); err != nil {
			t.Fatal(err)
		}
	}
	if len(nbRows[nb.DHCPOptions](t, database)) != 0 || slices.ContainsFunc(nbRows[nb.LogicalSwitchPort](t, database), portNamed) {
		t.Fatal("workload rows survived DEL")
	}
	// Simulate the subnet being withdrawn before the DEL request.
	if err := c.PutPort(ctx, port, dual); err != nil {
		t.Fatal(err)
	}
	seg.Spec.CIDRs = []string{"10.20.0.0/16"}
	seg.Name = "application"
	seg.Routes = []model.Route{{Dst: "10.20.1.0/24", Via: "172.20.0.2", Out: "rp-tr-0", Table: seg.Switch}}
	seg.EgressUID = "wan"
	seg.GatewayIndex = 1
	seg.Egress = &api.EgressPolicySpec{Mode: "Local", Uplink: &api.EgressPolicySpecUplink{Physnet: "external", CIDR: "203.0.113.0/24", NextHop: "203.0.113.1"}, SNAT: api.EgressPolicySpecSNAT{Enabled: true, Pool: "203.0.113.20-203.0.113.30"}}
	seg.Spec.Multicast = &api.SubnetSpecMulticast{Mode: "LocalRelay", GroupCIDRs: []string{"239.0.0.0/8"}, DestinationSubnets: []string{"db"}}
	peer := model.Segment{UID: "peer", Name: "db", Spec: api.SubnetSpec{Type: "L3", Multicast: &api.SubnetSpecMulticast{Mode: "LocalRelay", GroupCIDRs: []string{"239.0.0.0/16"}, DestinationSubnets: []string{"application"}}}, Router: seg.Router, Switch: "ls-peer", NetworkUID: "test", GatewayMAC: model.MAC("db"), Gateways: []netip.Addr{netip.MustParseAddr("10.21.0.1")}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.21.0.0/24")}}
	transit := model.Segment{UID: "transit", Transit: true, Switch: "tr-0", NetworkUID: "test", Router: seg.Router, GatewayMAC: model.MAC("tr"), Gateways: []netip.Addr{netip.MustParseAddr("172.20.0.1")}, Prefixes: []netip.Prefix{netip.MustParsePrefix("172.20.0.0/24")}}
	lan := model.Segment{
		UID: "lan", Name: "lan", Switch: "ls-lan", Router: seg.Router, NetworkUID: "test", VNI: 2200,
		Spec:       api.SubnetSpec{Type: "L2", ServiceScope: "Network"},
		GatewayMAC: model.MAC("lan"), ServiceGateways: []netip.Addr{netip.MustParseAddr("10.60.0.200")},
		Prefixes: []netip.Prefix{netip.MustParsePrefix("10.60.0.0/24")},
	}
	seg.L2Destinations = lan.Prefixes
	plan.Segments = []model.Segment{seg, peer, transit, lan}
	host := plan
	host.Segments = append([]model.Segment(nil), plan.Segments...)
	host.Segments[0].Egress = &api.EgressPolicySpec{Mode: "Centralized", GatewaySelector: &metav1.LabelSelector{}, SNAT: api.EgressPolicySpecSNAT{Backend: "Host"}}
	host.Segments[0].EgressSources = []model.EgressSource{{IP: netip.MustParseAddr("10.20.1.3")}}

	isolated := lan
	isolated.Router = "svc-" + lan.Switch
	isolated.ServiceGateways = []netip.Addr{netip.MustParseAddr("10.60.0.201")}
	isolated.HostName = "kh7"
	isolated.HostMAC = model.MAC("kh7")
	isolated.Hosts = []netip.Addr{netip.MustParseAddr("10.60.0.160")}
	bare := lan
	bare.ServiceGateways = nil
	for _, next := range []model.Snapshot{plan, plan, host, host, {Host: plan.Host, Segments: []model.Segment{isolated}}, {Host: plan.Host, Segments: []model.Segment{bare}}, {}} {
		b, err := transaction(next)
		if err != nil {
			t.Fatal(err)
		}
		if err = c.commit(ctx, b, previous); err != nil {
			t.Fatal(err)
		}
		if len(next.Segments) > 0 && next.Segments[0].Egress == seg.Egress {
			nat := oneNB[nb.NAT](t, database, nil)
			if nat.ExternalIP != "203.0.113.20" || nat.LogicalIP != "10.20.0.0/16" || nat.Type != "snat" {
				t.Fatal(nat)
			}
		}
		previous = next
	}
	emptyNB[nb.LogicalSwitch](t, database)
	emptyNB[nb.LogicalRouter](t, database)
	emptyNB[nb.LogicalSwitchPort](t, database)
	emptyNB[nb.LogicalRouterPort](t, database)
	emptyNB[nb.ACL](t, database)
	emptyNB[nb.LogicalRouterStaticRoute](t, database)
	emptyNB[nb.LogicalRouterPolicy](t, database)
	emptyNB[nb.NAT](t, database)
	emptyNB[nb.LoadBalancer](t, database)
	emptyNB[nb.DHCPOptions](t, database)
}
