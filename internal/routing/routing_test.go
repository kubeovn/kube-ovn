package routing

import (
	"context"
	"net"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testDomain() Domain {
	return Domain{
		Table: 254, ASN: 65000, RouterID: "127.0.0.11",
		Peers: []Peer{{
			Address: "127.0.0.12", RemoteASN: 65000, RemotePort: 1179, Families: []string{"evpn", "unicast"},
			ImportPrefixes: []string{"10.42.0.0/16", "2001:db8::/32"}, ExportPrefixes: []string{"10.42.0.0/16", "2001:db8::/32"},
		}},
		VNIs: []VNI{{
			ID: 11001, RD: "65000:11", RT: "65000:11001", VTEP: "192.0.2.11", Bridge: "eb11001", VXLAN: "ev11001", Port: 8472,
			MACs: []MAC{{Address: "02:00:00:00:00:11", IPs: []string{"10.60.0.50"}}},
		}},
		Prefixes: []Prefix{
			{CIDR: "10.42.1.0/24", NextHop: "192.0.2.11"},
			{CIDR: "2001:db8:1::/64", NextHop: "2001:db8::11"},
			{CIDR: "10.100.1.0/24", NextHop: "192.0.2.11"},
		},
	}
}

// Direct loopback peers exercise GoBGP's actual transport and policy engine.
// Read the resulting RIB without running the host kernel writer.
func TestPeerPublishAndWithdraw(t *testing.T) {
	ctx := t.Context()
	sender, receiver := testDomain(), testDomain()
	receiver.RouterID = "127.0.0.12"
	receiver.Peers[0].Address = sender.RouterID
	receiver.VNIs[0].RD = "65000:12"
	receiver.VNIs[0].VTEP = "192.0.2.12"
	receiver.VNIs[0].MACs = nil
	receiver.Prefixes = nil
	listener, err := net.Listen("tcp4", receiver.RouterID+":0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	sender.Peers[0].RemotePort = port
	receiver.Peers[0].RemotePort = port
	b, err := NewAgent(port, false, 0).startSpeaker(ctx, receiver)
	if err != nil {
		t.Fatal(err)
	}
	defer b.stop()
	a, err := NewAgent(0, true, 0).startSpeaker(ctx, sender)
	if err != nil {
		t.Fatal(err)
	}
	defer a.stop()
	if err := a.publish(sender); err != nil {
		t.Fatal(err)
	}
	if err := a.publish(sender); err != nil {
		t.Fatal(err)
	}
	if len(a.published) != 6 {
		t.Fatalf("local RIB %d", len(a.published))
	}
	wait := func(count int, wantEntries int) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			n := 0
			for _, family := range []bgp.Family{bgp.RF_EVPN, bgp.RF_IPv4_UC, bgp.RF_IPv6_UC} {
				err := b.server.ListPath(apiutil.ListPathRequest{TableType: api.TableType_TABLE_TYPE_GLOBAL, Family: family}, func(_ bgp.NLRI, paths []*apiutil.Path) { n += len(paths) })
				if err != nil {
					t.Fatal(err)
				}
			}
			result := newRIB()
			if err := b.read(result); err != nil {
				t.Fatal(err)
			}
			entries, err := result.finish()
			if err != nil {
				t.Fatal(err)
			}
			if n == count && len(entries) == wantEntries {
				if count > 0 {
					key := forwardingKey{kind: fdb, device: "ev11001", dst: "02:00:00:00:00:11"}
					if entries[key].port != 8472 || entries[key].hop != netip.MustParseAddr("192.0.2.11") {
						t.Fatalf("bad FDB %v", entries)
					}
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d paths (want %d), forwarding %v", n, count, entries)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	wait(5, 5)
	sender.VNIs[0].MACs[0].IPs = nil
	if err := a.publish(sender); err != nil {
		t.Fatal(err)
	}
	wait(4, 4)
	if err := a.publish(Domain{}); err != nil {
		t.Fatal(err)
	}
	wait(0, 0)
}

func TestFRRReconcile(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	plan := Plan{Domains: []Domain{testDomain()}}
	ctx := context.Background()
	apply := func(plan Plan) bool {
		t.Helper()
		ready, err := ReconcileFRR(ctx, c, "frr", "worker", "node1", plan)
		if err != nil {
			t.Fatal(err)
		}
		return ready
	}
	if apply(plan) {
		t.Fatal("ready before reload")
	}
	cfg, err := FRRConfiguration("frr", "node1", plan)
	if err != nil {
		t.Fatal(err)
	}
	routers, _, _ := unstructured.NestedSlice(cfg.Object, "spec", "bgp", "routers")
	router := routers[0].(map[string]any)
	n := router["neighbors"].([]any)[0].(map[string]any)
	allowed, _, _ := unstructured.NestedSlice(n, "toAdvertise", "allowed", "prefixes")
	if n["port"] != int64(1179) || !reflect.DeepEqual(allowed, []any{"10.42.1.0/24", "2001:db8:1::/64"}) {
		t.Fatalf("bad neighbor: %v", n)
	}
	state := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"lastConversionResult": "success", "lastReloadResult": "success",
		"runningConfig": "neighbor 127.0.0.12 remote-as 65000\nvni 11001\nrd 65000:11\nnetwork 10.42.1.0/24\nnetwork 2001:db8:1::/64\nnetwork 10.100.1.0/24",
	}}}
	state.SetGroupVersionKind(frrGV.WithKind("FRRNodeState"))
	state.SetName("worker")
	if err := c.Create(ctx, state); err != nil {
		t.Fatal(err)
	}
	session := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"node": "worker", "peer": "127.0.0.12", "bgpStatus": "Established"}}}
	session.SetGroupVersionKind(frrGV.WithKind("BGPSessionState"))
	session.SetName("peer")
	session.SetNamespace("frr")
	if err := c.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	if !apply(plan) {
		t.Fatal("missing session")
	}
	plan.Domains[0].Prefixes = nil
	if apply(plan) {
		t.Fatal("ready during reload")
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cfg), cfg); err != nil {
		t.Fatal(err)
	}
	routers, _, _ = unstructured.NestedSlice(cfg.Object, "spec", "bgp", "routers")
	if _, found := routers[0].(map[string]any)["prefixes"]; found {
		t.Fatal("prefix withdrawal failed")
	}
	apply(Plan{})
	if !apply(Plan{}) {
		t.Fatal("configuration still present")
	}
	plan.Domains[0].Peers[0].RemotePort = 20179
	if Validate(plan, "frr-k8s") == nil || Validate(plan, "gobgp") != nil {
		t.Fatal("wrong port limits")
	}
}
