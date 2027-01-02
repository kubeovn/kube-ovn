package control

import (
	"net/netip"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestPublishBeforeFirstPrepare(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	scheme := runtime.NewScheme()
	must(core.AddToScheme(scheme))
	must(dra.AddToScheme(scheme))
	must(api.AddToScheme(scheme))
	worker := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node", Labels: map[string]string{model.Key + "runtime": "worker"}}}
	claim := &dra.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "ns"}}
	claim.Status.Allocation = &dra.AllocationResult{}
	segments := []model.Segment{
		{UID: "l3", Node: worker.Name, Spec: api.SubnetSpec{Type: "L3", CIDRs: []string{"10.0.0.0/24"}}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}},
		{UID: "l2", Node: worker.Name, Spec: api.SubnetSpec{Type: "L2", AddressMode: "MACOnly"}},
	}
	objects := []client.Object{worker, claim}
	var pinned []ipam.Slot
	for _, seg := range segments {
		objects = append(objects, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: seg.UID, UID: types.UID(seg.UID)}, Spec: seg.Spec})
		devices, err := ipam.Slots(seg, nil, 160)
		must(err)
		for _, s := range ipam.Slices(devices, 1) {
			objects = append(objects, &s)
		}
		last := devices[len(devices)-1]
		pinned = append(pinned, last)
		claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results, dra.DeviceRequestAllocationResult{
			Driver: model.Driver, Pool: last.Pool, Device: last.Device,
		})
	}
	k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	// A cold leader reconciles before the first node heartbeat, then a
	// successor sees only API state and a much smaller publication window.
	c := Controller{Client: k, Window: 2}
	must(c.publish(ctx))
	if len(c.slots) != 0 {
		t.Fatal("unready node exposed slots")
	}
	plan := model.Snapshot{Host: model.Host{UID: string(worker.UID)}, Segments: segments}
	c = Controller{Client: k, Window: 2, states: map[string]*nodeState{worker.Name: {ready: true, seen: time.Now(), plan: plan}}}
	must(c.publish(ctx))
	if len(c.slots) != 6 {
		t.Fatalf("unexpected slots after shrink: %v", c.slots)
	}
	for _, slot := range pinned {
		if c.slots[slot.Key()] != slot {
			t.Errorf("lost allocation %v", slot)
		}
	}
	// Newly excluded addresses are not authorized by older slices.
	segments[0].Spec.IPAM = &api.IPAM{Excluded: []string{pinned[0].Address}}
	must(c.publish(ctx))
	if _, ok := c.slots[pinned[0].Key()]; ok {
		t.Fatal("restored excluded IP")
	}
	must(k.Delete(ctx, claim))
	must(c.publish(ctx))
	if len(c.slots) != 4 {
		t.Fatalf("released devices persisted: %v", c.slots)
	}
}

func TestSharedPoolSkipsStaleNodePlans(t *testing.T) {
	ctx := t.Context()
	c, req := scheduledClaim(t)
	var subnet api.Subnet
	requireSuccess(t, c.Get(ctx, client.ObjectKey{Name: "lan"}, &subnet))
	subnet.Generation++
	requireSuccess(t, c.Update(ctx, &subnet))
	if _, err := c.prepare(ctx, "worker", req); err == nil {
		t.Fatal("prepared stale subnet plan")
	}
	requireSuccess(t, c.publish(ctx))
	for _, slot := range c.slots {
		if slot.SubnetUID == "lan" {
			t.Fatal("published stale L2 device")
		}
	}
	var worker core.Node
	requireSuccess(t, c.Get(ctx, client.ObjectKey{Name: "worker"}, &worker))
	if worker.Labels[ipam.ReadyKey("lan")] != "" || worker.Labels[ipam.ReadyKey("app")] != ipam.ReadyValue {
		t.Fatalf("unexpected node readiness: %v", worker.Labels)
	}
	c.states["worker"].plan.Segments[1].SubnetGeneration = subnet.Generation
	requireSuccess(t, c.publish(ctx))
	_, err := c.prepare(ctx, "worker", req)
	requireSuccess(t, err)
}
