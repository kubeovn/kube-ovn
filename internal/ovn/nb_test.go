package ovn

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FABRIC_OVN_TEST requires ovn-controller, northd, OVS, schemas, and a
// private network namespace. Use dummy switches exclusively.
func TestNorthbound(t *testing.T) {
	if os.Getenv("FABRIC_OVN_TEST") != "1" {
		t.Skip("requires isolated OVN binaries")
	}
	run := t.TempDir()
	uid := "8a95b05e-a107-4576-9725-f88543d35147"
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)

	stop := make(chan error, 1)
	sup := datapath.Supervisor{Run: run, Data: run, OVNSchemaDir: os.Getenv("OVN_SCHEMA_DIR"), OVSSchemaDir: os.Getenv("OVS_SCHEMA_DIR"), Dummy: true}
	if err := os.WriteFile(filepath.Join(run, "node-id"), []byte(uid), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() { defer close(stop); stop <- sup.Start(ctx) }()
	defer func() { cancel(); <-stop }()
	c := Client{Run: run}
	for {
		select {
		case err := <-stop:
			t.Fatalf("supervisor: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
		if got, err := c.ctl(ctx, "sb", "--bare", "--columns=name", "list", "Chassis"); err == nil && got == uid {
			break
		}
	}
	seg := model.Segment{UID: "sub1", Switch: "ls-x", GatewayMAC: "02:00:00:00:01:01", HostMAC: "02:00:00:00:01:02", NetworkUID: "test", HostName: "kh0", Router: "lr-x", Prefixes: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")}, Gateways: []netip.Addr{netip.MustParseAddr("10.20.0.1")}, Hosts: []netip.Addr{netip.MustParseAddr("10.20.0.2")}, MTU: 1400, Spec: api.SubnetSpec{Type: "L3", DHCP: &api.DHCP{IPv4: &api.DHCPIPv4{Mode: "OVNNative"}}}, Routes: []model.Route{{Dst: "0.0.0.0/0", Via: "10.20.0.2", Out: "rp-ls-x", Table: "ls-x"}}}
	plan := model.Snapshot{Host: model.Host{UID: uid}, Segments: []model.Segment{seg, {Switch: "ls-y", VNI: 11001, NetworkUID: "test", Spec: api.SubnetSpec{Type: "L2", AddressMode: "MACOnly", AllowedEtherTypes: []string{"0x88b5"}}}}, Services: []model.VIP{{Address: "172.16.1.1:80", Backends: []string{"10.20.0.3:80"}, Protocol: "tcp", Switch: "ls-x"}}, Policies: []model.ACL{{Switch: "ls-x", Direction: "from-lport", Match: "ip4", Action: "allow-related", Priority: 2000, Tier: 1}}}
	var previous model.Snapshot
	for range 2 {
		b, err := transaction(plan, previous)
		previous = plan
		if err != nil {
			t.Fatal(err)
		}
		if err = c.commit(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	plan.Segments[0].Table = 254
	plan.APIServer = netip.MustParseAddrPort("192.0.2.20:6443")
	plan.Services[0].APIServer = true
	plan.Services[0].Backends = []string{plan.APIServer.String()}
	plan.Segments[0].Routes = append(plan.Segments[0].Routes, model.Route{Table: seg.Switch, Dst: "10.20.0.0/16", Via: "discard"})
	b, err := transaction(plan, previous)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.commit(ctx, b); err != nil {
		t.Fatal(err)
	}
	previous = plan
	port := model.Port{Name: "p1", Switch: "ls-x", MAC: "02:00:00:00:01:03", Addresses: []netip.Prefix{netip.MustParsePrefix("10.20.0.3/24")}}
	if err := c.PutPort(ctx, port, seg); err != nil {
		t.Fatal(err)
	}
	if err := c.PutPort(ctx, port, seg); err != nil {
		t.Fatal(err)
	}
	if err := c.Bind(ctx, "veth1", port.Name); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(ctx, "veth1", port.Name); err != nil {
		t.Fatal(err)
	}
	if err := c.DeletePort(ctx, port.Name, "veth1"); err != nil {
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
		b, err := transaction(next, previous)
		if err != nil {
			t.Fatal(err)
		}
		if err = c.commit(ctx, b); err != nil {
			t.Fatal(err)
		}
		previous = next
	}
	cancel()
	if err := <-stop; err != nil {
		t.Fatal(err)
	}
}
