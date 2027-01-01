package ovn

import (
	"context"
	"strings"
	"testing"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/db/ovs"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestIsolatedSwitchReconciliation(t *testing.T) {
	applyEgress := func(context.Context, model.Snapshot) error { return nil }
	_, d := test.Databases(t)
	ctx := t.Context()
	client := Client{DB: d}
	seg := model.Segment{UID: "lan", Switch: "ls-lan", NetworkUID: "blue", Spec: api.SubnetSpec{Type: "L2"}}
	s := model.Snapshot{Segments: []model.Segment{seg}}
	var previous model.Snapshot
	for range 2 {
		if err := client.apply(ctx, s, previous, nil, applyEgress); err != nil {
			t.Fatal(err)
		}
		previous = s
	}
	row := oneNB[nb.LogicalSwitch](t, d, func(sw *nb.LogicalSwitch) bool { return sw.Name == seg.Switch })
	if len(row.ACLs) != 2 {
		t.Fatalf("unexpected ACLs %v", row.ACLs)
	}
	bad := seg
	bad.Spec.AddressMode = "MACOnly"
	if err := client.apply(ctx, model.Snapshot{Segments: []model.Segment{bad}}, previous, nil, applyEgress); err == nil {
		t.Fatal("accepted invalid plan")
	}
	oneNB[nb.LogicalSwitch](t, d, func(sw *nb.LogicalSwitch) bool { return sw.UUID == row.UUID })
	if err := client.apply(ctx, model.Snapshot{}, previous, nil, applyEgress); err != nil {
		t.Fatal(err)
	}
	emptyNB[nb.LogicalSwitch](t, d)
	emptyNB[nb.ACL](t, d)
}

func TestDetachProviderUplink(t *testing.T) {
	_, d := test.Databases(t)
	ctx := t.Context()
	client := Client{DB: d}
	bridge := &api.SubnetSpecBridge{Interface: "uplink", Physnet: "outer", VLAN: 33}
	seg := model.Segment{UID: "lan", Switch: "ls-lan", BridgeActive: true, Spec: api.SubnetSpec{Bridge: bridge}}
	previous := model.Snapshot{Segments: []model.Segment{seg}}
	name := "kb" + model.ID(seg.UID)[:10]
	if err := d.EnsureBridge(ctx, name, bridge.Interface, bridge.VLAN); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
		t.Fatal(err)
	}
	if err := client.detachUplinks(ctx, previous, previous); err != nil {
		t.Fatal(err)
	}
	checkPorts := func(want int) {
		t.Helper()
		bridges, err := db.List[ovs.Bridge](ctx, d, db.OVS)
		if err != nil || len(bridges) != 1 || bridges[0].Name != name || len(bridges[0].Ports) != want {
			t.Fatalf("bridge %s should have %d ports: %v, %v", name, want, bridges, err)
		}
	}
	checkPorts(2)
	if err := d.DeleteBridge(ctx, name); err == nil {
		t.Fatal("deleted a bridge with an attached uplink")
	}
	checkPorts(2)
	if err := client.detachUplinks(ctx, model.Snapshot{}, previous); err != nil {
		t.Fatal(err)
	}
	checkPorts(1)
	// The failed bridge creation is absent from the last applied plan.
	applyEgress := func(context.Context, model.Snapshot) error { return nil }
	if err := client.apply(ctx, model.Snapshot{}, model.Snapshot{}, previous.Segments, applyEgress); err != nil {
		t.Fatal(err)
	}
	if bridges, err := db.List[ovs.Bridge](ctx, d, db.OVS); err != nil || len(bridges) != 0 {
		t.Fatalf("obsolete bridge: %v, %v", bridges, err)
	}
	if err := client.Bind(ctx, "veth", "lsp"); err == nil || !strings.Contains(err.Error(), "missing bridge") {
		t.Fatal(err)
	}
	if err := client.Check(ctx, "veth", "lsp"); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatal(err)
	}
}

func TestAbandonedPlanLeavesForeignPorts(t *testing.T) {
	_, d := test.Databases(t)
	ctx := t.Context()
	client := Client{DB: d}
	if err := d.InitSwitch(ctx, "worker", "unix:/sb.sock"); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
		t.Fatal(err)
	}
	port := db.Port{Bridge: db.IntegrationBridge, Name: "kh1", IfaceID: "other"}
	if err := d.EnsurePort(ctx, port); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
		t.Fatal(err)
	}
	pending := []model.Segment{{HostName: port.Name, Switch: "ls-1"}}
	noEgress := func(context.Context, model.Snapshot) error { return nil }
	if err := client.apply(ctx, model.Snapshot{}, model.Snapshot{}, pending, noEgress); err != nil {
		t.Fatal(err)
	}
	if err := d.CheckPort(ctx, port.Name, port.IfaceID); err == nil || !strings.Contains(err.Error(), "no valid ofport") {
		t.Fatalf("foreign binding disappeared: %v", err)
	}
}
