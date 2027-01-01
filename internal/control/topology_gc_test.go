package control

import (
	"testing"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
