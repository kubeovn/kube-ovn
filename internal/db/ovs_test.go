package db_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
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
	results, err := d.Transact(ctx, db.OVS,
		ovsdb.Operation{Op: ovsdb.OperationSelect, Table: "Port", Where: []ovsdb.Condition{db.Equal("name", "uplink")}, Columns: []string{"trunks", "vlan_mode"}},
		ovsdb.Operation{Op: ovsdb.OperationSelect, Table: "Interface", Where: []ovsdb.Condition{db.Equal("name", host.Name)}, Columns: []string{"type", "mac", "mtu_request"}})
	check(err)
	if row := results[0].Rows[0]; row["vlan_mode"] != "trunk" || row["trunks"] != float64(101) {
		t.Fatalf("uplink: %v", row)
	}
	if row := results[1].Rows[0]; row["type"] != "internal" || row["mac"] != host.MAC || row["mtu_request"] != float64(host.MTU) {
		t.Fatalf("internal interface: %v", row)
	}
	check(d.EnsureBridge(ctx, bridge, "uplink", 0))
	results, err = d.Transact(ctx, db.OVS, ovsdb.Operation{Op: ovsdb.OperationSelect, Table: "Port", Where: []ovsdb.Condition{db.Equal("name", "uplink")}, Columns: []string{"trunks", "vlan_mode"}})
	check(err)
	for _, col := range []string{"trunks", "vlan_mode"} {
		if set, ok := results[0].Rows[0][col].(ovsdb.OvsSet); !ok || len(set.GoSet) != 0 {
			t.Fatal("stale VLAN", results[0].Rows)
		}
	}
	check(d.ConfigureEVPN(ctx, []string{"4789"}, []string{"101-192.0.2.1"}, []string{"site:kb-edge", "managed:" + bridge}))
	check(d.ConfigureEVPN(ctx, nil, nil, nil))
	results, err = d.Transact(ctx, db.OVS, db.Select("Open_vSwitch", "external_ids"))
	check(err)
	ids := db.StringMap(results[0].Rows[0]["external_ids"])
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
