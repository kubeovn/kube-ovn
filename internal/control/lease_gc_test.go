package control

import (
	"testing"

	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestLostNodeLeaseRecovery(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sch := runtime.NewScheme()
	must(scheme.AddToScheme(sch))
	must(api.AddToScheme(sch))
	c := Controller{Client: fake.NewClientBuilder().WithScheme(sch).Build()}
	node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original"}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "app", UID: "p"}}
	claim := &dra.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "app", UID: "c"}}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Labels: map[string]string{model.ClaimLabel: "c", api.NodeUIDLabel: "original", model.PodUIDLabel: "p"}}
	}
	ip := "10.0.1.5"
	mac := "02:00:00:00:00:01"
	address := &api.AddressLease{ObjectMeta: meta("ip-" + model.ID("n", ip)), Spec: api.AddressLeaseSpec{Address: ip, NetworkUID: "n", AttachmentUID: "a", ClaimUID: "c", NodeUID: "original", PodUID: "p", PrimaryInterface: true}}
	hardware := &api.MACLease{ObjectMeta: meta("mac-" + model.ID("s", mac)), Spec: api.MACLeaseSpec{MAC: mac, SubnetUID: "s", ClaimUID: "c", NodeUID: "original", PodUID: "p"}}
	primary := &api.FabricAllocation{ObjectMeta: meta("primary-" + model.ID(ip)), Spec: api.FabricAllocationSpec{Domain: "PrimaryIP", Key: ip, OwnerUID: "a", Purpose: "primary-interface"}}
	for _, obj := range []client.Object{node, pod, claim, address, hardware, primary} {
		must(c.Create(ctx, obj))
	}
	check := func(want bool) {
		t.Helper()
		must(c.collectTopology(ctx))
		for _, obj := range []client.Object{address, hardware, primary} {
			err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
			if want {
				must(err)
			} else if !kerrors.IsNotFound(err) {
				t.Fatalf("orphan %s: %v", obj.GetName(), err)
			}
		}
	}
	check(true)
	must(c.Delete(ctx, node))
	must(c.Create(ctx, &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "replacement"}}))
	check(true)
	must(c.Delete(ctx, pod))
	check(true)
	must(c.Delete(ctx, claim))
	check(false)
	check(false)
}

func TestLostLeaseRequiresPodLabel(t *testing.T) {
	ctx := t.Context()
	const ip = "10.0.1.5"
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Labels: map[string]string{model.ClaimLabel: "c", api.NodeUIDLabel: "node"}}
	}
	address := &api.AddressLease{
		ObjectMeta: meta(ipLeasePrefix + model.ID("n", ip)),
		Spec:       api.AddressLeaseSpec{Address: ip, NetworkUID: "n", AttachmentUID: "a", ClaimUID: "c", NodeUID: "node", PodUID: "p", PrimaryInterface: true},
	}
	primary := &api.FabricAllocation{
		ObjectMeta: meta(primaryIPPrefix + model.ID(ip)),
		Spec:       api.FabricAllocationSpec{Domain: api.DomainPrimaryIP, Key: ip, OwnerUID: "a", Purpose: primaryIPPurpose},
	}
	c := Controller{Client: controlClient(t, address, primary)}
	requireSuccess(t, c.collectTopology(ctx))
	for _, obj := range []client.Object{address, primary} {
		requireSuccess(t, c.Get(ctx, client.ObjectKeyFromObject(obj), obj))
	}
}

func TestConfirmOrphanClaims(t *testing.T) {
	ctx := t.Context()
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns", UID: "pod"}}
	claim := &dra.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ns", UID: "claim", Finalizers: []string{"keep"}}}
	c := &Controller{Client: controlClient(t, pod, claim)}
	check := func(want int) {
		t.Helper()
		reply, err := c.orphanClaims(ctx, map[string]string{"claim": "pod", "unknown": ""})
		if err != nil || len(reply.OrphanClaims) != want || want == 1 && reply.OrphanClaims[0] != "claim" {
			t.Fatalf("got %v, %v", reply.OrphanClaims, err)
		}
	}
	reply, err := c.orphanClaims(ctx, map[string]string{"gone": "pod"})
	requireSuccess(t, err)
	if len(reply.OrphanClaims) != 0 {
		t.Fatal("ignored live Pod")
	}
	requireSuccess(t, c.Delete(ctx, claim))
	requireSuccess(t, c.Delete(ctx, pod))
	check(0)
	requireSuccess(t, c.Get(ctx, client.ObjectKeyFromObject(claim), claim))
	claim.Finalizers = nil
	requireSuccess(t, c.Update(ctx, claim))
	reply, err = c.orphanClaims(ctx, map[string]string{"gone": "pod"})
	requireSuccess(t, err)
	if len(reply.OrphanClaims) != 1 {
		t.Fatal("missing orphan after Pod deletion")
	}
	pod.UID, pod.ResourceVersion = "replacement", ""
	requireSuccess(t, c.Create(ctx, pod))
	check(1)
}
