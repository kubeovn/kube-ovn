package routing

import (
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	frrv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
	// An unchanged RIB should reuse cached writes on events and heal
	// missing entries on the periodic pass.
	agent := NewAgent(0, true, 0)
	agent.speakers[receiver.VRF] = b
	kernel := forwarding{}
	agent.kernel.write = func(k forwardingKey, v forwardingValue, add bool) error {
		if add {
			kernel[k] = v
		} else {
			delete(kernel, k)
		}
		return nil
	}
	if err := agent.refresh(ctx, false); err != nil || len(kernel) != 5 {
		t.Fatal(kernel, err)
	}
	clear(kernel)
	if err := agent.refresh(ctx, false); err != nil || len(kernel) != 0 {
		t.Fatal(kernel, err)
	}
	if err := agent.refresh(ctx, true); err != nil || len(kernel) != 5 {
		t.Fatal(kernel, err)
	}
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

func TestFRRRunningConfigScope(t *testing.T) {
	d := testDomain()
	d.VRF = "blue"
	d.Prefixes = []Prefix{{CIDR: "10.0.0.0/2"}}
	const header = "router bgp 65000 vrf blue\n neighbor 127.0.0.12 remote-as 65000\n"
	const network = " network 10.0.0.0/2\n"
	const vni = " vni 11001\n  rd 65000:11\n exit-vni\n"
	if !d.matchesRunningConfig(header + network + vni + "exit\n") {
		t.Fatal("expected matching VRF")
	}
	for _, config := range []string{
		header + network + "router bgp 65000 vrf red\n" + vni,
		header + " network 10.0.0.0/24\n" + vni,
		header + network + " vni 110010\n rd 65000:11\n",
		header + network + " vni 11001\n exit-vni\n vni 2\n rd 65000:11\n",
		header + network + " vni 11001\n rd 65000:111\n",
	} {
		if d.matchesRunningConfig(config) {
			t.Fatalf("matched incomplete config %q", config)
		}
	}
}

func TestFRRReconcile(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := frrv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&frrv1beta1.FRRNodeState{}, &frrv1beta1.BGPSessionState{}).Build()
	plan := Plan{Domains: []Domain{testDomain()}}
	peer := &plan.Domains[0].Peers[0]
	peer.BFDProfile = "fast"
	peer.AuthSecretRef = &SecretRef{Name: "peer-password", Namespace: "frr", Key: "password"}
	ctx := t.Context()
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
	cfg := &frrv1beta1.FRRConfiguration{}
	key := client.ObjectKey{Name: "kubeovn-node1", Namespace: "frr"}
	if err := c.Get(ctx, key, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Spec.NodeSelector.MatchLabels[nodeUIDLabel] != "node1" || cfg.Labels[nodeUIDLabel] != "node1" {
		t.Fatal("missing node selector or ownership label")
	}
	if len(cfg.OwnerReferences) != 1 || cfg.OwnerReferences[0].Kind != "Node" || cfg.OwnerReferences[0].UID != "node1" || cfg.OwnerReferences[0].Name != "worker" {
		t.Fatalf("missing node owner: %v", cfg.OwnerReferences)
	}
	router := cfg.Spec.BGP.Routers[0]
	n := router.Neighbors[0]
	if n.Port == nil || *n.Port != 1179 || n.HoldTime.Duration != 180*time.Second || n.KeepaliveTime.Duration != 60*time.Second ||
		n.BFDProfile != "fast" || n.PasswordSecret != (frrv1beta1.SecretReference{Name: "peer-password", Namespace: "frr"}) {
		t.Fatalf("bad neighbor: %+v", n)
	}
	if !n.DualStackAddressFamily || !slices.Equal(n.AddressFamilies, []frrv1beta1.AddressFamily{frrv1beta1.AddressFamilyEVPN, frrv1beta1.AddressFamilyUnicast}) ||
		!slices.Equal(n.ToAdvertise.Allowed.Prefixes, []string{"10.42.1.0/24", "2001:db8:1::/64"}) ||
		n.ToAdvertise.NextHop != (frrv1beta1.NextHop{IPv4: "192.0.2.11", IPv6: "2001:db8::11"}) ||
		!slices.Equal(n.ToReceive.Allowed.Prefixes, []frrv1beta1.PrefixSelector{{Prefix: "10.42.0.0/16", LE: 32}, {Prefix: "2001:db8::/32", LE: 128}}) {
		t.Fatalf("bad prefix filters: %+v", n)
	}
	vni := router.EVPN.L2VNIs[0]
	if *router.EVPN.AdvertiseVNIs != frrv1beta1.VNIAdvertisementAll || vni.VNI != 11001 || vni.RD != "65000:11" ||
		!slices.Equal(vni.ImportRTs, []frrv1beta1.ImportRouteTarget{"65000:11001"}) ||
		!slices.Equal(vni.ExportRTs, []frrv1beta1.ExportRouteTarget{"65000:11001"}) {
		t.Fatalf("bad EVPN: %+v", router.EVPN)
	}
	state := &frrv1beta1.FRRNodeState{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	if err := c.Create(ctx, state); err != nil {
		t.Fatal(err)
	}
	state.Status = frrv1beta1.FRRNodeStateStatus{
		LastConversionResult: "success", LastReloadResult: "success",
		RunningConfig: "router bgp 65000\nneighbor 127.0.0.12 remote-as 65000\nvni 11001\nrd 65000:11\nnetwork 10.42.1.0/24\nnetwork 2001:db8:1::/64\nnetwork 10.100.1.0/24",
	}
	if err := c.Status().Update(ctx, state); err != nil {
		t.Fatal(err)
	}
	session := &frrv1beta1.BGPSessionState{ObjectMeta: metav1.ObjectMeta{Name: "peer", Namespace: "frr"}}
	if err := c.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	session.Status = frrv1beta1.BGPSessionStateStatus{Node: "worker", Peer: peer.Address, VRF: "default", BGPStatus: "Established", BFDStatus: "down"}
	if err := c.Status().Update(ctx, session); err != nil {
		t.Fatal(err)
	}
	if apply(plan) {
		t.Fatal("ready before BFD is up")
	}
	session.Status.BFDStatus = "up"
	if err := c.Status().Update(ctx, session); err != nil {
		t.Fatal(err)
	}
	if !apply(plan) {
		t.Fatal("missing session")
	}
	plan.Domains[0].Prefixes = nil
	if apply(plan) {
		t.Fatal("ready during reload")
	}
	updated := &frrv1beta1.FRRConfiguration{}
	if err := c.Get(ctx, key, updated); err != nil {
		t.Fatal(err)
	}
	router = updated.Spec.BGP.Routers[0]
	n = router.Neighbors[0]
	if len(router.Prefixes) != 0 || n.ToAdvertise.Allowed.Mode != frrv1beta1.AllowRestricted ||
		len(n.ToAdvertise.Allowed.Prefixes) != 0 || n.ToAdvertise.NextHop != (frrv1beta1.NextHop{}) || !apply(plan) {
		t.Fatal("prefix withdrawal failed to converge")
	}
	apply(Plan{})
	if !apply(Plan{}) {
		t.Fatal("configuration still present")
	}
	foreign, err := FRRConfiguration("frr", "node1", plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []Plan{plan, {}} {
		if _, err := ReconcileFRR(ctx, c, "frr", "worker", "node1", attempt); err == nil {
			t.Fatal("accepted an ownerless FRR configuration")
		}
	}
	if err := c.Get(ctx, key, foreign); err != nil || len(foreign.OwnerReferences) != 0 {
		t.Fatalf("foreign configuration changed: %+v, %v", foreign, err)
	}
	peer.BFDProfile = ""
	peer.RemotePort = 20179
	if Validate(plan, "frr-k8s") == nil || Validate(plan, "gobgp") != nil {
		t.Fatal("wrong port limits")
	}
}

func TestFRRSelectorConflict(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := frrv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node1", Labels: map[string]string{"zone": "east"}}}
	other := &frrv1beta1.FRRConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "frr"}}
	other.Spec.NodeSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "zone", Operator: metav1.LabelSelectorOpIn, Values: []string{"east"}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, other).Build()
	if _, err := ReconcileFRR(t.Context(), c, "frr", node.Name, string(node.UID), Plan{Domains: []Domain{testDomain()}}); err == nil {
		t.Fatal("accepted an overlapping site selector")
	}
}
