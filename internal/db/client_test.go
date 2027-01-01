package db_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/db/ovs"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestSwitchConfiguration(t *testing.T) {
	_, d := test.Databases(t)
	ctx := t.Context()
	for range 2 {
		if err := d.Init(ctx); err != nil {
			t.Fatal(err)
		}
		// With no vswitchd the bridge is committed but remains unready.
		if err := d.InitSwitch(ctx, "node-1", "unix:/sb.sock"); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
			t.Fatal(err)
		}
	}
	if err := d.EnsureBridge(ctx, "kb1234567890", "", 0); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
		t.Fatal(err)
	}
	if err := d.ConfigureEVPN(ctx, []string{"8472", "4789"}, []string{"500-192.0.2.1"}, []string{"edge:br-ex", "lan:kb1234567890"}); err != nil {
		t.Fatal(err)
	}
	roots, err := db.List[ovs.OpenvSwitch](ctx, d, db.OVS)
	if err != nil || len(roots) != 1 || len(roots[0].Bridges) != 2 {
		t.Fatalf("roots %v: %v", roots, err)
	}
	ids := roots[0].ExternalIDs
	if ids["system-id"] != "node-1" || ids["ovn-evpn-vxlan-ports"] != "4789,8472" || ids["ovn-bridge-mappings"] != "edge:br-ex,lan:kb1234567890" {
		t.Fatal(ids)
	}
	if err := d.ConfigureEVPN(ctx, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	roots, err = db.List[ovs.OpenvSwitch](ctx, d, db.OVS)
	if err != nil || roots[0].ExternalIDs["ovn-bridge-mappings"] != "edge:br-ex" {
		t.Fatalf("lost provider bridge: %v %v", roots, err)
	}
	if err := d.DeleteBridge(ctx, "kb1234567890"); err != nil {
		t.Fatal(err)
	}
	if err := d.CheckChassis(ctx, "node-1"); err == nil {
		t.Fatal("accepted empty southbound DB")
	}
	d.Close()
	if err := d.Probe(ctx); err == nil {
		t.Fatal("closed connection reused")
	}
}

func TestTopologyAndWorkloadLifetime(t *testing.T) {
	_, d := test.Databases(t)
	ctx := t.Context()
	plan := db.NewTopology()
	plan.Connect("lr", "lan", "rp", "router", "02:00:00:00:00:01", []string{"10.0.0.1/24"})
	sw := plan.Switch("lan")
	sw.Network = "blue"
	sw.Localnet("uplink", "physnet", 42)
	sw.ACL("from-lport", 2000, "ip4", "drop", 1, true)
	sw.Balancers["svc"] = nb.LoadBalancer{Vips: map[string]string{"10.96.0.1:80": "10.0.0.3:8080"}}
	router := plan.Router("lr")
	router.Route("lan", "0.0.0.0/0", "10.0.0.2", "rp")
	router.Reroute(100, "ip4", "10.0.0.2")
	router.SNAT("192.0.2.2", "10.0.0.0/24", "rp")
	plan.Switch("other")
	if err := d.Reconcile(ctx, plan); err != nil {
		t.Fatal(err)
	}
	pod := db.Workload{Switch: "lan", Name: "pod", Addresses: "02:00:00:00:00:02 10.0.0.3", DHCPv4: &nb.DHCPOptions{Cidr: "10.0.0.0/24"}}
	if err := d.PutWorkload(ctx, pod); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := d.Reconcile(ctx, plan); err != nil {
			t.Fatal(err)
		}
	}
	leases, err := db.List[nb.DHCPOptions](ctx, d, db.NB)
	if err != nil || len(leases) != 1 || leases[0].ExternalIDs["port"] != "pod" {
		t.Fatalf("leases %v: %v", leases, err)
	}
	ports, err := db.List[nb.LogicalSwitchPort](ctx, d, db.NB)
	if err != nil || len(ports) != 3 {
		t.Fatalf("ports %v: %v", ports, err)
	}
	for _, p := range ports {
		if p.Name == "pod" && (p.Dhcpv4Options == nil || *p.Dhcpv4Options != leases[0].UUID || !slices.Equal(p.PortSecurity, []string{pod.Addresses})) {
			t.Fatal(p)
		}
	}
	if err := d.PortUp(ctx, "pod", false); err == nil {
		t.Error("unbound port reported up")
	}
	pod.Switch = "other"
	if err := d.PutWorkload(ctx, pod); err == nil {
		t.Error("moved a workload across switches")
	}
	if err := d.DeleteWorkload(ctx, "uplink"); err == nil {
		t.Error("deleted infrastructure port")
	}
	for range 2 {
		if err := d.DeleteWorkload(ctx, "pod"); err != nil {
			t.Fatal(err)
		}
	}
	leases, err = db.List[nb.DHCPOptions](ctx, d, db.NB)
	if err != nil || len(leases) != 0 {
		t.Fatalf("leaked leases %v: %v", leases, err)
	}
	if err := d.Reconcile(ctx, db.NewTopology()); err != nil {
		t.Fatal(err)
	}
	switches, err := db.List[nb.LogicalSwitch](ctx, d, db.NB)
	if err != nil || len(switches) != 0 {
		t.Fatalf("leaked switches %v: %v", switches, err)
	}
}

func TestTopologyPortOwnership(t *testing.T) {
	_, d := test.Databases(t)
	ctx := t.Context()
	plan := db.NewTopology()
	sw := plan.Switch("lan")
	if err := d.Reconcile(ctx, plan); err != nil {
		t.Fatal(err)
	}
	// A name alone cannot identify a host port.
	pod := db.Workload{Switch: "lan", Name: "host-lan", Addresses: "02:00:00:00:00:02"}
	if err := d.PutWorkload(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := d.Reconcile(ctx, plan); err != nil {
		t.Fatal(err)
	}
	sw.Ports[pod.Name] = &nb.LogicalSwitchPort{Addresses: []string{"02:00:00:00:00:03"}}
	if err := d.Reconcile(ctx, plan); err == nil || !strings.Contains(err.Error(), "unmanaged OVN row") {
		t.Fatalf("workload collision: %v", err)
	}
	ports, err := db.List[nb.LogicalSwitchPort](ctx, d, db.NB)
	if err != nil || len(ports) != 1 || !slices.Equal(ports[0].Addresses, []string{pod.Addresses}) {
		t.Fatalf("workload changed: %v, %v", ports, err)
	}
}

func TestInternalPortOwnership(t *testing.T) {
	_, d := test.Databases(t)
	ctx := t.Context()
	p := db.Port{Bridge: "br-int", Name: "host1", IfaceID: "host-lsp", MAC: "02:00:00:00:00:10", MTU: 1400}
	if err := d.EnsurePort(ctx, p); err == nil || !strings.Contains(err.Error(), "missing bridge") {
		t.Fatalf("orphan port: %v", err)
	}
	if err := d.InitSwitch(ctx, "node-1", "unix:/sb.sock"); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
		t.Fatal(err)
	}
	for _, mtu := range []int{1400, 1450} {
		p.MTU = mtu
		if err := d.EnsurePort(ctx, p); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
			t.Fatal(err)
		}
	}
	if err := d.CheckPort(ctx, p.Name, p.IfaceID); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
		t.Fatal(err)
	}
	stale := p
	stale.IfaceID = "stale"
	for _, err := range []error{
		d.EnsurePort(ctx, stale),
		d.CheckPort(ctx, p.Name, stale.IfaceID),
		d.DeletePort(ctx, p.Bridge, p.Name, stale.IfaceID),
	} {
		if err == nil || !strings.Contains(err.Error(), "wrong OVS binding") {
			t.Errorf("stale owner: %v", err)
		}
	}
	stale = p
	stale.MAC = ""
	if err := d.EnsurePort(ctx, stale); err == nil || !strings.Contains(err.Error(), "interface type") {
		t.Fatalf("changed interface type: %v", err)
	}
	rows, err := db.List[ovs.Interface](ctx, d, db.OVS)
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(rows, func(i *ovs.Interface) bool { return i.Name == p.Name })
	if idx < 0 {
		t.Fatal("lost owned interface")
	}
	i := rows[idx]
	if i.Type != "internal" || i.ExternalIDs["iface-id"] != p.IfaceID || i.MTURequest == nil || *i.MTURequest != p.MTU || i.MAC == nil || *i.MAC != p.MAC {
		t.Fatal(i)
	}
	for range 2 {
		if err := d.DeletePort(ctx, p.Bridge, p.Name, p.IfaceID); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.DeleteBridge(ctx, "br-int"); err == nil {
		t.Fatal("removed integration bridge")
	}
}
