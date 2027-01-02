package control

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestVTEPSelection(t *testing.T) {
	host := model.Host{Name: "west", Labels: map[string]string{"site": "a"}, Addresses: map[string][]netip.Addr{
		"wan": {netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11"), netip.MustParseAddr("fe80::1"), netip.MustParseAddr("2001:db8::10")},
	}}
	v4 := api.Source{Interface: "wan", AddressCIDR: "192.0.2.10/32"}
	v6 := api.Source{Interface: "wan", Family: "IPv6"}
	tr := api.Transport{Name: "tr", Source: v6, Overrides: []api.TransportOverride{
		{NodeName: "east", Priority: 100, Source: v6},
		{NodeSelector: selector("site", "b"), Priority: 100, Source: v6},
		{NodeSelector: selector("site", "a"), Priority: 10, Source: v6},
		{NodeName: "west", Priority: 15, Source: v4},
	}}
	got, err := source(tr, host)
	requireSuccess(t, err)
	if got.Address != "192.0.2.10" || got.AddressCIDR != "" {
		t.Fatalf("selected source: %+v", got)
	}
	tr.Overrides[3].Priority = 10
	if _, err := source(tr, host); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("priority tie: %v", err)
	}
	tr.Overrides = nil
	got, err = source(tr, host)
	requireSuccess(t, err)
	if got.Address != "2001:db8::10" {
		t.Fatalf("selected source: %+v", got)
	}
	tr.Source.Address = "2001:0DB8:0:0::10"
	got, err = source(tr, host)
	requireSuccess(t, err)
	if got.Address != "2001:db8::10" {
		t.Fatalf("did not canonicalize IPv6 address: %s", got.Address)
	}
	for _, s := range []api.Source{
		{Interface: "missing"},
		{Interface: "wan", Family: "IPv4"},
		{Interface: "wan", AddressCIDR: "bad"},
		{Interface: "wan", Address: "192.0.2.12"},
		{Interface: "wan", Address: "fe80::1"},
	} {
		if _, err := source(api.Transport{Source: s}, host); err == nil {
			t.Errorf("accepted ambiguous or missing source %+v", s)
		}
	}
}

func overlayTopology(t *testing.T) (*topology, model.Host) {
	t.Helper()
	network := &api.Network{ObjectMeta: metav1.ObjectMeta{Name: "blue", UID: "network"}, Spec: api.NetworkSpec{
		FabricRef: "dc", ServiceScope: "Network", HostRouting: api.NetworkSpecHostRouting{Mode: "VRF"}, NodeSelector: selector("site", "east"),
		Transports: []api.Transport{{Name: "uplink", Source: api.Source{Interface: "wan"}, Transit: &api.Transit{VNI: 8100, CIDR: "172.31.0.0/24", SecondaryCIDR: "fd03::/64"}}},
	}}
	fabric := &api.FabricProfile{ObjectMeta: metav1.ObjectMeta{Name: "dc"}, Spec: api.FabricProfileSpec{AllowedInterfaces: []string{"wan"}, VXLANPort: 8472}}
	lan := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "lan", UID: "lan"}, Spec: api.SubnetSpec{
		NetworkRef: "blue", Type: "L2", NodeSelector: selector("lan", "yes"), VNI: 8101, TransportRef: "uplink", MTU: 1420,
		CIDRs:        []string{"10.1.0.0/24", "fd01::/64"},
		Gateway:      &api.SubnetSpecGateway{Mode: "External", Address: "10.1.0.1", SecondaryAddress: "fd01::1"},
		ServiceRange: "10.1.0.10-10.1.0.19", SecondaryServiceRange: "fd01::10-fd01::19",
		HostAccess: &api.SubnetSpecHostAccess{Enabled: true, Range: "10.1.0.20-10.1.0.29", SecondaryRange: "fd01::20-fd01::29"},
		DHCP:       &api.DHCP{IPv4: &api.DHCPIPv4{Mode: "OVNNative", ServerAddressRange: "10.1.0.30-10.1.0.39"}},
		Bridge:     &api.SubnetSpecBridge{Interface: "external", Physnet: "lan", NodeSelector: selector("gateway", "yes")},
	}}
	app := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "app", UID: "app"}, Spec: api.SubnetSpec{
		NetworkRef: "blue", Type: "L3", EgressRef: "wan", TransportRef: "uplink",
		CIDRs: []string{"10.2.0.0/16", "fd02::/48"}, NodePrefixLength: &api.NodePrefixLength{IPv4: 24, IPv6: 64},
	}}
	egress := &api.EgressPolicy{ObjectMeta: metav1.ObjectMeta{Name: "wan", UID: "wan"}, Spec: api.EgressPolicySpec{
		NetworkRef: "blue", Mode: "Centralized", GatewaySelector: selector("gateway", "yes"), ECMP: true, SNAT: api.EgressPolicySpecSNAT{Backend: "Host"},
	}}
	service := &networking.ServiceCIDR{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes"}, Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.96.0.0/12", "fd04::/112"}}}
	attachment := &api.PodAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "ns"}, Spec: api.PodAttachmentSpec{SubnetUID: "lan"},
		Status: api.PodAttachmentStatus{Phase: "Bound", NodeUID: "b", Addresses: []api.PodAttachmentStatusAddresses{{Address: "10.1.0.70"}, {Address: "fd01::70"}}},
	}
	objs := []client.Object{network, fabric, lan, app, egress, service, attachment}
	var local model.Host
	for _, name := range []string{"a", "b", "c", "d"} {
		labels := map[string]string{model.Key + "runtime": "worker", "site": "east", "lan": "yes", "gateway": "yes"}
		switch name {
		case "a":
			delete(labels, "gateway")
			local = model.Host{Name: name, UID: name, Labels: labels, Addresses: map[string][]netip.Addr{"wan": {netip.MustParseAddr("192.0.2.1")}}}
		case "c":
			delete(labels, "lan")
		case "d":
			labels["site"] = "west"
		}
		objs = append(objs, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: labels}})
	}
	top := &topology{Client: controlClient(t, objs...)}
	requireSuccess(t, top.load(t.Context()))
	return top, local
}

func segmentNamed(t *testing.T, plan model.Snapshot, name string) model.Segment {
	t.Helper()
	for _, seg := range plan.Segments {
		if seg.Name == name {
			return seg
		}
	}
	t.Fatalf("missing segment %s", name)
	return model.Segment{}
}

func TestSystemRangeConflictWithLiveLease(t *testing.T) {
	ctx := t.Context()
	for _, phase := range []string{api.PhasePrepared, api.PhaseBound} {
		top, _ := overlayTopology(t)
		lease := &api.AddressLease{
			ObjectMeta: metav1.ObjectMeta{Name: "active"},
			Spec:       api.AddressLeaseSpec{SubnetUID: "lan", Address: "10.1.0.10"},
		}
		requireSuccess(t, top.Create(ctx, lease))
		lease.Status.Phase = phase
		requireSuccess(t, top.Status().Update(ctx, lease))
		if err := top.load(ctx); err == nil || !strings.Contains(err.Error(), "active Pod address") {
			t.Fatalf("system address overlaps %s lease: %v", phase, err)
		}
		requireSuccess(t, top.Delete(ctx, lease))
		requireSuccess(t, top.load(ctx))
	}
}

func TestL3ServiceRoutesStayOnPrimary(t *testing.T) {
	top, host := overlayTopology(t)
	ctx := t.Context()
	plan, err := top.plan(ctx, host, "gobgp")
	requireSuccess(t, err)
	app := segmentNamed(t, plan, "app")
	lan := segmentNamed(t, plan, "lan")
	c := Controller{Client: top.Client}
	requireSuccess(t, c.Create(ctx, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}))
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "demo"}}
	for _, cidr := range []string{"10.96.0.4/24", "fd04::4/120"} {
		ports := []model.Port{
			{Switch: app.Switch, Interface: "eth0", Primary: true, Addresses: app.Prefixes},
			{Switch: lan.Switch, Interface: "net1", Addresses: []netip.Prefix{netip.MustParsePrefix(cidr)}},
		}
		if err := c.routesForPod(ctx, pod, plan, ports); err == nil || !strings.Contains(err.Error(), "overlaps ServiceCIDR") {
			t.Fatalf("secondary subnet %s intercepted Service traffic: %v", cidr, err)
		}
	}
	for _, rule := range []api.RouteRule{
		{Action: "Add", Dst: "10.96.0.1/32", Via: "10.1.0.1"},
		{Action: "Add", Dst: "fd04::1/128", Via: "fd01::1"},
	} {
		policy := &api.PodRoutePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "redirect", Namespace: "ns"},
			Spec:       api.PodRoutePolicySpec{Target: &api.RouteTarget{InterfaceName: "net1"}, Routes: []api.RouteRule{rule}},
		}
		requireSuccess(t, c.Create(ctx, policy))
		ports := []model.Port{
			{Switch: app.Switch, Interface: "eth0", Primary: true, Addresses: app.Prefixes},
			{Switch: lan.Switch, Interface: "net1", Addresses: lan.Prefixes},
		}
		if err := c.routesForPod(ctx, pod, plan, ports); err == nil || !strings.Contains(err.Error(), "protected route") {
			t.Fatalf("redirect %s: %v", rule.Dst, err)
		}
		requireSuccess(t, c.Delete(ctx, policy))
	}
}

func TestRecoverTopologyStatus(t *testing.T) {
	top, host := overlayTopology(t)
	ctx := t.Context()
	_, err := top.plan(ctx, host, "gobgp")
	requireSuccess(t, err)
	if len(top.allocations) == 0 || len(top.blocks) == 0 {
		t.Fatal("missing reservations")
	}
	// Reproduce a restart between Create and the status subresource update.
	for _, a := range top.allocations {
		a.Status.Phase = ""
		requireSuccess(t, top.Status().Update(ctx, &a))
	}
	for _, b := range top.blocks {
		b.Status.Phase = ""
		requireSuccess(t, top.Status().Update(ctx, &b))
	}
	requireSuccess(t, top.load(ctx))
	_, err = top.plan(ctx, host, "gobgp")
	requireSuccess(t, err)
	requireSuccess(t, top.load(ctx))
	for _, a := range top.allocations {
		if a.Status.Phase != api.PhaseCommitted {
			t.Fatalf("uncommitted reservation: %+v", a.Spec)
		}
	}
	for _, b := range top.blocks {
		if b.Status.Phase != api.PhaseCommitted {
			t.Fatalf("uncommitted block: %+v", b.Spec)
		}
	}
}

func TestOverlayTopology(t *testing.T) {
	top, host := overlayTopology(t)
	ctx := t.Context()
	snapshot := func(name string) model.Snapshot {
		t.Helper()
		for _, n := range top.nodes {
			if n.Name == name {
				host.Name, host.UID, host.Labels = n.Name, string(n.UID), n.Labels
			}
		}
		requireSuccess(t, top.load(ctx))
		plan, err := top.plan(ctx, host, "gobgp")
		requireSuccess(t, err)
		requireSuccess(t, top.l2Destinations(ctx, &plan))
		return plan
	}
	if len(snapshot("d").Segments) > 0 {
		t.Fatal("network selector bypassed")
	}
	plan := snapshot("a")
	app, lan, transit := segmentNamed(t, plan, "app"), segmentNamed(t, plan, "lan"), segmentNamed(t, plan, "uplink")
	if len(plan.Segments) != 3 || !transit.Transit || transit.VNI != 8100 || transit.UDP != 8472 || transit.Source.Address != "192.0.2.1" {
		t.Fatalf("wrong overlay: %+v", transit)
	}
	if lan.VRF == "" || lan.Table != 10000 || lan.VRF != app.VRF || app.Router != lan.Router || lan.MTU != 1420 || lan.BridgeActive {
		t.Fatalf("L2 isolation or bridge selection: %+v", lan)
	}
	if lan.HostName == "" || lan.DHCPServer.String() != "10.1.0.30" ||
		!slices.Equal(lan.Gateways, []netip.Addr{netip.MustParseAddr("10.1.0.1"), netip.MustParseAddr("fd01::1")}) ||
		!slices.Equal(lan.Hosts, []netip.Addr{netip.MustParseAddr("10.1.0.20"), netip.MustParseAddr("fd01::20")}) ||
		!slices.Equal(lan.ServiceGateways, []netip.Addr{netip.MustParseAddr("10.1.0.10"), netip.MustParseAddr("fd01::10")}) {
		t.Fatalf("L2 system allocations: %+v", lan)
	}
	for _, prefix := range []string{"10.96.0.0/12", "fd04::/112", "10.2.0.0/16", "fd02::/48"} {
		if !slices.Contains(lan.ServiceRoutes, netip.MustParsePrefix(prefix)) {
			t.Errorf("missing service route to %s", prefix)
		}
	}
	if app.GatewayIndex != 0 || app.Gateway("IPv4").String() != "10.2.0.1" || app.Hosts[0].String() != "10.2.0.2" {
		t.Fatalf("app addresses: %+v", app)
	}
	for _, route := range []model.Route{
		{Dst: "10.1.0.70/32", Via: "172.31.0.2", Service: true},
		{Dst: "fd01::70/128", Via: "fd03::2", Service: true},
		{Dst: "10.2.1.0/24", Via: "172.31.0.2"},
		{Dst: "10.2.2.0/24", Via: "172.31.0.3"},
		{Dst: "0.0.0.0/0", Via: "172.31.0.2", ECMP: true},
		{Dst: "0.0.0.0/0", Via: "172.31.0.3", ECMP: true},
		{Dst: "::/0", Via: "fd03::2", ECMP: true},
		{Dst: "::/0", Via: "fd03::3", ECMP: true},
	} {
		route.Table, route.Out = app.Switch, "rp-"+transit.Switch
		if !slices.Contains(app.Routes, route) {
			t.Errorf("missing route %+v in %+v", route, app.Routes)
		}
	}
	peer := snapshot("b")
	peerLAN := segmentNamed(t, peer, "lan")
	if !peerLAN.BridgeActive || peerLAN.DHCPServer.String() != "10.1.0.31" ||
		peerLAN.Hosts[0].String() != "10.1.0.21" || peerLAN.ServiceGateways[0].String() != "10.1.0.11" {
		t.Fatalf("second node LAN: %+v", peerLAN)
	}
	gateway := segmentNamed(t, peer, "app")
	if gateway.GatewayIndex != 1 || !slices.Contains(gateway.Routes, model.Route{Dst: "0.0.0.0/0", Via: "10.2.1.2", Out: "rp-" + gateway.Switch, Table: gateway.Switch}) {
		t.Fatalf("host egress: %+v", gateway)
	}
	if got := snapshot("c"); len(got.Segments) != 2 || slices.ContainsFunc(got.Segments, func(s model.Segment) bool { return s.Name == "lan" }) {
		t.Fatal("subnet selector bypassed")
	}
	if retry := snapshot("a"); model.ID(plan) != model.ID(retry) {
		t.Fatal("plan changed after reloading reservations")
	}
}

func TestOverlayPlanConflicts(t *testing.T) {
	for _, tt := range []struct {
		name, problem string
		change        func(*topology)
	}{
		{"fabric", "missing fabric", func(top *topology) { delete(top.profiles, "dc") }},
		{"uplink", "no permitted VTEP", func(top *topology) { top.profiles["dc"] = api.FabricProfileSpec{AllowedInterfaces: []string{"other"}} }},
		{"transit", "missing transit", func(top *topology) { top.networks[0].Spec.Transports[0].Transit = nil }},
		{"missing IPv6", "IPv6 transit CIDR", func(top *topology) { top.networks[0].Spec.Transports[0].Transit.SecondaryCIDR = "" }},
		{"exhaustion", "transit exhausted", func(top *topology) { top.networks[0].Spec.Transports[0].Transit.CIDR = "172.31.0.0/30" }},
		{"duplicate VNI", "owned by", func(top *topology) { top.networks[0].Spec.Transports[0].Transit.VNI = 8101 }},
		{"policy", "missing egress policy", func(top *topology) { delete(top.egress, "wan") }},
		{"gateway", "no gateway", func(top *topology) {
			e := top.egress["wan"]
			e.GatewaySelector = selector("site", "west")
			top.egress["wan"] = e
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			top, host := overlayTopology(t)
			tt.change(top)
			if _, err := top.plan(t.Context(), host, "gobgp"); err == nil || !strings.Contains(err.Error(), tt.problem) {
				t.Fatalf("expected %q, got %v", tt.problem, err)
			}
		})
	}
}

func TestAddressDomainIsolation(t *testing.T) {
	top := topology{networks: []api.Network{{ObjectMeta: metav1.ObjectMeta{Name: "blue"}}, {ObjectMeta: metav1.ObjectMeta{Name: "red"}}}}
	for i := range top.networks {
		top.networks[i].Spec.HostRouting.Mode = "Main"
	}
	if err := top.validate(); err == nil {
		t.Fatal("duplicate main table accepted")
	}
	for i := range top.networks {
		top.networks[i].Spec.HostRouting = api.NetworkSpecHostRouting{Mode: "VRF", Table: 1234}
	}
	if err := top.validate(); err == nil {
		t.Fatal("duplicate VRF table accepted")
	}
	top.networks[1].Spec.HostRouting.Table = 5678
	for _, n := range top.networks {
		top.subnets = append(top.subnets, api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: n.Name}, Spec: api.SubnetSpec{
			NetworkRef: n.Name, Type: "L2", CIDRs: []string{"10.0.0.0/24"},
		}})
	}
	if err := top.validate(); err == nil {
		t.Fatal("duplicate primary pool accepted")
	}
	top.subnets[1].Spec.IPAM = &api.IPAM{PrimaryEligible: ptr.To(false)}
	requireSuccess(t, top.validate())
	top.subnets[1].Spec.NetworkRef = "blue"
	if err := top.validate(); err == nil {
		t.Fatal("duplicate pool in same network accepted")
	}
}

func TestCentralizedNativeTransit(t *testing.T) {
	top, host := overlayTopology(t)
	ctx := t.Context()
	network := &top.networks[0]
	network.Status.Table = 10000
	network.Spec.RouteProfiles = []api.RouteProfile{{
		Name: "native", LinkPool: "172.16.0.0/16", SecondaryLinkPool: "fd10::/64",
		Nodes: []api.RouteNode{{Node: host.Name, Source: api.Source{Interface: "wan"}}},
	}}
	top.subnets = slices.DeleteFunc(top.subnets, func(sub api.Subnet) bool { return sub.Name != "app" })
	app := &top.subnets[0].Spec
	app.L3Mode, app.RouteRef, app.TransportRef = "Route", "native", ""
	if _, err := top.plan(ctx, host, "gobgp"); err == nil || !strings.Contains(err.Error(), "nativeTransit") {
		t.Fatalf("missing native transit: %v", err)
	}
	policy := top.egress["wan"]
	policy.NativeTransit = &api.EgressPolicySpecNativeTransit{Physnet: "gateway", CIDR: "172.18.0.0/24", SecondaryCIDR: "fd11::/64"}
	policy.ECMP = false
	top.egress["wan"] = policy
	plan, err := top.plan(ctx, host, "gobgp")
	requireSuccess(t, err)
	if len(plan.Segments) != 3 || len(plan.Profiles) != 0 {
		t.Fatalf("unexpected native plan: %+v", plan)
	}
	var transit model.Segment
	for _, seg := range plan.Segments {
		if seg.VNI != 0 {
			t.Fatalf("native segment assigned VNI: %+v", seg)
		}
		if seg.NativeTransit != nil {
			transit = seg
		}
	}
	if !transit.Transit || transit.NativeTransit.Physnet != "gateway" {
		t.Fatalf("missing external transit: %+v", transit)
	}
	access := segmentNamed(t, plan, "app")
	var defaults []model.Route
	for _, r := range access.Routes {
		if r.Dst == "0.0.0.0/0" || r.Dst == "::/0" {
			defaults = append(defaults, r)
		}
	}
	if !slices.Equal(defaults, []model.Route{
		{Table: access.Switch, Out: "rp-" + transit.Switch, Dst: "0.0.0.0/0", Via: "172.18.0.2"},
		{Table: access.Switch, Out: "rp-" + transit.Switch, Dst: "::/0", Via: "fd11::2"},
	}) {
		t.Fatalf("expected one gateway per family: %+v", defaults)
	}
}

func TestServiceGatewayConstraints(t *testing.T) {
	top, host := overlayTopology(t)
	ctx := t.Context()
	network := top.networks[0]
	network.Spec.ServiceScope = "Subnet"
	seg := model.Segment{Name: "lan", UID: "lan", Switch: "sw", Spec: api.SubnetSpec{
		Type: "L2", ServiceRange: "10.1.0.9", SecondaryServiceRange: "fd01::9",
	}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/24"), netip.MustParsePrefix("fd01::/64")}}
	requireSuccess(t, top.serviceGateways(ctx, &seg, network, host))
	if seg.Router != "svc-sw" || len(seg.ServiceGateways) != 2 {
		t.Fatalf("isolated service router: %+v", seg)
	}
	for _, raw := range []string{"", "10.1.0.8", "fd02::9", "fd01::"} {
		seg.ServiceGateways = nil
		seg.Spec.SecondaryServiceRange = raw
		if err := top.serviceGateways(ctx, &seg, network, host); err == nil {
			t.Errorf("accepted invalid secondary service range %q", raw)
		}
	}
	seg.Spec.ServiceScope = "Disabled"
	seg.ServiceGateways = nil
	requireSuccess(t, top.serviceGateways(ctx, &seg, network, host))
	if len(seg.ServiceGateways) > 0 {
		t.Fatal("disabled service scope allocated gateways")
	}
	plan := model.Snapshot{Segments: []model.Segment{{
		Name: "overlap", Spec: api.SubnetSpec{Type: "L3"}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.96.0.0/24")},
	}}}
	if err := top.servicePaths(ctx, &plan); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("overlapping ServiceCIDR: %v", err)
	}
}

func TestIPv6OnlyOnDualStackTransport(t *testing.T) {
	top, host := overlayTopology(t)
	top.subnets = slices.DeleteFunc(top.subnets, func(s api.Subnet) bool { return s.Name == "lan" })
	spec := &top.subnets[0].Spec
	spec.CIDRs = []string{"fd02::/48"}
	spec.NodePrefixLength.IPv4 = 0
	top.networks[0].Spec.Transports[0].Transit.SecondaryCIDR = "fd03::/126"
	plan, err := top.plan(t.Context(), host, "gobgp")
	requireSuccess(t, err)
	app := segmentNamed(t, plan, "app")
	var hops []string
	for _, route := range app.Routes {
		if !netip.MustParsePrefix(route.Dst).Addr().Is6() {
			t.Fatalf("IPv4 route leaked into IPv6 subnet: %+v", route)
		}
		if route.Dst == model.IPv6DefaultRoute {
			hops = append(hops, route.Via)
		}
	}
	if !slices.Equal(hops, []string{"fd03::2", "fd03::3"}) {
		t.Fatalf("IPv6 ECMP next hops: %v", hops)
	}
}
