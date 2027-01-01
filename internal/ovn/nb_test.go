package ovn

import (
	"context"
	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	defer cancel()
	stop := make(chan error, 1)
	sup := datapath.Supervisor{Run: run, Data: run, OVNSchemaDir: os.Getenv("OVN_SCHEMA_DIR"), OVSSchemaDir: os.Getenv("OVS_SCHEMA_DIR"), Dummy: true}
	if err := os.WriteFile(filepath.Join(run, "node-id"), []byte(uid), 0600); err != nil {
		t.Fatal(err)
	}
	go func() { stop <- sup.Start(ctx) }()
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
	plan := model.Snapshot{Host: model.Host{UID: uid}, Segments: []model.Segment{seg, {Switch: "ls-y", VNI: 11001, NetworkUID: "test", Spec: api.SubnetSpec{Type: "L2"}}}, Services: []model.VIP{{Address: "172.16.1.1:80", Backends: []string{"10.20.0.3:80"}, Protocol: "tcp", Switch: "ls-x"}}, Policies: []model.ACL{{Switch: "ls-x", Direction: "from-lport", Match: "ip4", Action: "allow-related", Priority: 2000, Tier: 1}}}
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
	cancel()
	if err := <-stop; err != nil {
		t.Fatal(err)
	}
}
