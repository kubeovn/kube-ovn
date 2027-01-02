package control

import (
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func topologyClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := core.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := api.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(
		&api.FabricAllocation{}, &api.Network{}, &api.NodeSubnetBlock{},
	).WithObjects(objs...).Build()
}

func TestOrdinalReuseAfterDrain(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	a := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "node-a"}}
	b := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "node-b"}}
	n := &api.Network{ObjectMeta: metav1.ObjectMeta{Name: "main", UID: "n"}}
	n.Spec.HostRouting.Mode = "Main"
	s := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "s"}, Spec: api.SubnetSpec{
		Type: "L3", NetworkRef: n.Name, CIDRs: []string{"10.2.0.0/16"}, NodePrefixLength: &api.NodePrefixLength{IPv4: 24},
	}}
	lease := &api.MACLease{ObjectMeta: metav1.ObjectMeta{Name: "mac"}, Spec: api.MACLeaseSpec{
		NetworkUID: "n", SubnetUID: "s", NodeUID: "node-a",
	}}
	k := topologyClient(t, a, b, n, s, lease)
	c := &Controller{Client: k}
	tp := topology{Client: k}
	must(tp.load(ctx))
	checkBlock := func(node string, want string) {
		t.Helper()
		prefixes, err := tp.block(ctx, n, s, node)
		must(err)
		if len(prefixes) != 1 || prefixes[0].String() != want {
			t.Fatalf("%s got %v want %s", node, prefixes, want)
		}
	}
	checkBlock("node-a", "10.2.0.0/24")
	checkBlock("node-b", "10.2.1.0/24")
	checkCounts := func(want int) {
		t.Helper()
		var blocks api.NodeSubnetBlockList
		var indices api.FabricAllocationList
		must(k.List(ctx, &blocks))
		must(k.List(ctx, &indices))
		if len(blocks.Items) != want || len(indices.Items) != want {
			t.Fatalf("got %d blocks %d indices want %d", len(blocks.Items), len(indices.Items), want)
		}
		for _, b := range blocks.Items {
			if len(b.OwnerReferences) != 1 || b.OwnerReferences[0].UID != s.UID {
				t.Fatal("missing subnet owner")
			}
		}
	}
	must(k.Delete(ctx, a))
	must(c.collectTopology(ctx))
	checkCounts(2)
	must(k.Delete(ctx, lease))
	must(c.collectTopology(ctx))
	checkCounts(1)
	tp = topology{Client: k}
	must(tp.load(ctx))
	checkBlock("node-b", "10.2.1.0/24")
	checkBlock("node-new", "10.2.0.0/24")
	checkCounts(2)
}

func TestTopologyIdentitiesRecreatedWithNewUIDs(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	main := &api.Network{ObjectMeta: metav1.ObjectMeta{Name: "main", UID: "main-old"}}
	main.Spec.HostRouting.Mode = "Main"
	n := &api.Network{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "old"}}
	n.Spec.HostRouting.Mode = "VRF"
	n.Spec.HostRouting.Table = 12345
	n.Spec.FabricRef = "fabric"
	s := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "test", UID: "s"}, Spec: api.SubnetSpec{
		Type: "L2", NetworkRef: n.Name, CIDRs: []string{"10.2.0.0/16"}, VNI: 1234,
	}}
	lease := &api.AddressLease{ObjectMeta: metav1.ObjectMeta{Name: "ip"}, Spec: api.AddressLeaseSpec{
		Address:    "10.2.0.10",
		NetworkUID: "old", SubnetUID: "s", NodeUID: "worker",
	}}
	k := topologyClient(t, main, n, s, lease, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "worker"}})
	c := &Controller{Client: k}
	reserve := func() {
		tp := topology{Client: k}
		must(tp.load(ctx))
		_, _, err := tp.domain(ctx, *main)
		must(err)
		_, _, err = tp.domain(ctx, *n)
		must(err)
		must(tp.reserve(ctx, "FabricVNI", "fabric/1234", string(n.UID), string(s.UID)))
		must(tp.reserve(ctx, "NodeVNI", "worker/1234", string(n.UID), string(s.UID)))
	}
	reserve()
	var list api.FabricAllocationList
	must(k.List(ctx, &list))
	for i := range list.Items {
		a := &list.Items[i]
		if len(a.OwnerReferences) != 1 || len(a.Finalizers) != 1 {
			t.Fatalf("missing protection for %s", a.Spec.Domain)
		}
		// Simulate the API garbage collector racing the topology sweep.
		must(k.Delete(ctx, a))
	}
	for _, obj := range []client.Object{main, n, s} {
		must(k.Delete(ctx, obj))
		obj.SetResourceVersion("")
		obj.SetUID(obj.GetUID() + "-new")
		must(k.Create(ctx, obj))
	}
	must(c.collectTopology(ctx))
	must(k.List(ctx, &list))
	if len(list.Items) != 3 {
		t.Fatalf("expected VRF and two VNIs while draining, got %v", list.Items)
	}
	must(k.Delete(ctx, lease))
	must(c.collectTopology(ctx))
	reserve()
}

func TestCollectDrainedTopology(t *testing.T) {
	top, host := overlayTopology(t)
	ctx := t.Context()
	c := &Controller{Client: top.Client, states: map[string]*nodeState{}}
	report := func(ready bool) {
		t.Helper()
		requireSuccess(t, top.load(ctx))
		plan, err := top.plan(ctx, host, "gobgp")
		requireSuccess(t, err)
		requireSuccess(t, c.record(ctx, plan, ready, top.blocks))
		c.states[host.Name] = &nodeState{plan: plan, ready: ready, seen: time.Now(), unused: top.unusedReservations(host.UID)}
	}
	check := func(wantBlocks, wantLocal, wantStates int) {
		t.Helper()
		requireSuccess(t, c.collectTopology(ctx))
		var states api.NodeNetworkStateList
		var blocks api.NodeSubnetBlockList
		var allocations api.FabricAllocationList
		requireSuccess(t, c.List(ctx, &states))
		requireSuccess(t, c.List(ctx, &blocks))
		requireSuccess(t, c.List(ctx, &allocations))
		var local, remote, shared int
		for _, a := range allocations.Items {
			switch a.Spec.Domain {
			case api.DomainSystemAddress:
				if a.Spec.OwnerUID == host.UID {
					local++
				}
			case api.DomainNodeVNI:
				local++
			case api.DomainFabricVNI:
				shared++
			}
		}
		for _, b := range blocks.Items {
			if b.Spec.NodeUID != host.UID {
				remote++
			}
		}
		if remote != 2 || shared != 2 || len(blocks.Items)-remote != wantBlocks || local != wantLocal || len(states.Items) != wantStates {
			t.Fatalf("blocks %d remote %d local %d shared %d states %d", len(blocks.Items), remote, local, shared, len(states.Items))
		}
	}
	report(true)
	check(1, 7, 1)
	lease := &api.MACLease{ObjectMeta: metav1.ObjectMeta{Name: "pin"}, Spec: api.MACLeaseSpec{NetworkUID: "network", SubnetUID: "lan", NodeUID: host.UID}}
	requireSuccess(t, c.Create(ctx, lease))
	delete(host.Labels, "lan")
	report(false)
	check(1, 7, 1)
	report(true)
	check(1, 7, 1)
	requireSuccess(t, c.Delete(ctx, lease))
	c.states[host.Name].seen = time.Now().Add(-2 * model.NodeReadinessTTL)
	check(1, 7, 1)
	report(true)
	check(1, 3, 1)
	delete(host.Labels, "site")
	report(true)
	// The other worker sees the node reselected before its next report.
	peer := model.Host{Name: "b", UID: "b", Labels: map[string]string{"site": "east", "gateway": "yes"}, Addresses: host.Addresses}
	requireSuccess(t, top.load(ctx))
	_, err := top.plan(ctx, peer, "gobgp")
	requireSuccess(t, err)
	c.retainReservations(top.reserved)
	// The peer has its own transit VNI, plus the local block and
	// transit address that its routes still reference.
	check(1, 3, 0)
	report(true)
	check(0, 1, 0)
	check(0, 1, 0)
	c.states["retired"] = &nodeState{plan: model.Snapshot{Host: model.Host{UID: "gone"}}}
	check(0, 1, 0)
	if c.states["retired"] != nil || c.states[host.Name] == nil {
		t.Fatal("unexpected node report cache")
	}
}

func TestResumeTopologyReleaseAfterLeaderChange(t *testing.T) {
	ctx := t.Context()
	top, host := overlayTopology(t)
	_, err := top.plan(ctx, host, "gobgp")
	requireSuccess(t, err)
	block := top.blocks[blockPrefix+model.ID("app", host.UID)]
	var ordinal api.FabricAllocation
	for _, a := range top.allocations {
		if a.Spec.OwnerUID == host.UID && a.Spec.Key == "block/app/0" {
			ordinal = a
		}
	}
	if ordinal.UID == "" || block.UID == "" {
		t.Fatal("expected a local block and ordinal")
	}
	pin := &api.MACLease{ObjectMeta: metav1.ObjectMeta{Name: "pin"}, Spec: api.MACLeaseSpec{NetworkUID: "network", SubnetUID: "app", NodeUID: host.UID}}
	requireSuccess(t, top.Create(ctx, pin))
	requireSuccess(t, top.Delete(ctx, &block))
	requireSuccess(t, top.Delete(ctx, &ordinal))
	c := &Controller{Client: top.Client}
	requireSuccess(t, c.collectTopology(ctx))
	for _, obj := range []client.Object{&block, &ordinal} {
		requireSuccess(t, c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
		if !finishingRelease(obj) {
			t.Fatal("removed a pinned finalizer")
		}
	}
	requireSuccess(t, top.Delete(ctx, pin))
	requireSuccess(t, c.collectTopology(ctx))
	requireSuccess(t, top.load(ctx))
	_, err = top.plan(ctx, host, "gobgp")
	requireSuccess(t, err)
}
