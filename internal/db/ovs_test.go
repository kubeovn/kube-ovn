package db_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/ovs"
)

// Use a private network namespace and dummy datapath, like TestNorthbound.
func TestSwitch(t *testing.T) {
	if os.Getenv("FABRIC_OVN_TEST") != "1" {
		t.Skip("requires isolated OVN binaries")
	}
	run := t.TempDir()
	sup := datapath.Supervisor{Run: run, Data: run, OVNSchemaDir: os.Getenv("OVN_SCHEMA_DIR"), OVSSchemaDir: os.Getenv("OVS_SCHEMA_DIR"), Dummy: true}
	const uid = "70c3e8da-f775-465d-b0d4-392adfaf9369"
	if err := os.WriteFile(filepath.Join(run, "node-id"), []byte(uid), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	stop := make(chan error, 1)
	go func() { defer close(stop); stop <- sup.Start(ctx) }()
	defer func() { cancel(); <-stop }()
	d := db.New(run)
	defer d.Close()
	for {
		select {
		case err := <-stop:
			t.Fatalf("supervisor: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
		if d.CheckChassis(ctx, uid) == nil {
			break
		}
	}

	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(datapath.Probe(ctx, run, true))
	if d.CheckChassis(ctx, "different-node") == nil {
		t.Fatal("accepted foreign chassis")
	}
	check(d.Init(ctx))
	host := db.Port{Bridge: "br-int", Name: "kh0", IfaceID: "host-net", MAC: "02:00:00:00:00:02", MTU: 1400}
	const bridge = "kb0123456789"
	for range 2 {
		check(d.EnsurePort(ctx, host))
		check(d.CheckPort(ctx, host.Name, host.IfaceID))
		check(d.EnsureBridge(ctx, bridge, "uplink", 101))
	}
	if d.DeletePort(ctx, host.Bridge, host.Name, "another-pod") == nil {
		t.Fatal("deleted another port owner's interface")
	}
	if d.EnsureBridge(ctx, bridge, host.Name, 101) == nil {
		t.Fatal("moved host port onto uplink bridge")
	}
	check(d.CheckPort(ctx, host.Name, host.IfaceID))

	uplink := func() *ovs.Port {
		t.Helper()
		ports, err := db.List[ovs.Port](ctx, d, db.OVS)
		check(err)
		for _, port := range ports {
			if port.Name == "uplink" {
				return port
			}
		}
		t.Fatal("missing uplink")
		return nil
	}
	if port := uplink(); port.VLANMode == nil || *port.VLANMode != ovs.PortVLANModeTrunk || !slices.Equal(port.Trunks, []int{101}) {
		t.Fatalf("uplink: %+v", port)
	}
	ifaces, err := db.List[ovs.Interface](ctx, d, db.OVS)
	check(err)
	i := slices.IndexFunc(ifaces, func(iface *ovs.Interface) bool { return iface.Name == host.Name })
	if i < 0 {
		t.Fatalf("missing internal interface %s", host.Name)
	}
	iface := ifaces[i]
	if iface.Type != "internal" || iface.MAC == nil || *iface.MAC != host.MAC || iface.MTURequest == nil || *iface.MTURequest != host.MTU {
		t.Fatalf("internal interface: %+v", iface)
	}
	check(d.EnsureBridge(ctx, bridge, "uplink", 0))
	if port := uplink(); port.VLANMode != nil || len(port.Trunks) != 0 {
		t.Fatalf("stale VLAN: %+v", port)
	}
	check(d.ConfigureEVPN(ctx, []string{"4789"}, []string{"101-192.0.2.1"}, []string{"site:kb-edge", "managed:" + bridge}))
	check(d.ConfigureEVPN(ctx, nil, nil, nil))

	roots, err := db.List[ovs.OpenvSwitch](ctx, d, db.OVS)
	check(err)
	if len(roots) != 1 {
		t.Fatalf("expected Open_vSwitch singleton, got %d", len(roots))
	}
	ids := roots[0].ExternalIDs
	if ids["ovn-bridge-mappings"] != "site:kb-edge" || ids["system-id"] != uid || ids["ovn-evpn-local-ip"] != "" {
		t.Fatalf("bridge mappings: %v", ids)
	}
	for range 2 {
		check(d.DeletePort(ctx, host.Bridge, host.Name, host.IfaceID))
		check(d.DeletePort(ctx, bridge, "uplink", ""))
		check(d.DeleteBridge(ctx, bridge))
	}
	if d.CheckPort(ctx, host.Name, host.IfaceID) == nil {
		t.Fatal("deleted interface still present")
	}
}
