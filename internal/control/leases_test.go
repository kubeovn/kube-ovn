package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func requireSuccess(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func controlClient(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	sch := runtime.NewScheme()
	requireSuccess(t, scheme.AddToScheme(sch))
	requireSuccess(t, api.AddToScheme(sch))
	// Claims, attachments and leases reference the UIDs returned by Create.
	return fake.NewClientBuilder().WithScheme(sch).WithStatusSubresource(
		&dra.ResourceClaim{}, &api.PodAttachment{}, &api.AddressLease{}, &api.MACLease{},
		&api.FabricAllocation{}, &api.Network{}, &api.NodeSubnetBlock{}, &api.NodeNetworkState{},
	).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				obj.SetUID(types.UID("uid-" + obj.GetName()))
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
}

// Publish the claim and let a simulated scheduler reserve actual published
// devices. The primary interface requests its secondary address first.
func scheduledClaim(t *testing.T) (*Controller, model.Prepare) {
	t.Helper()
	ctx := t.Context()
	ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}
	worker := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node", Labels: map[string]string{model.Key + "runtime": "worker"}}}
	in := model.Intent{ClaimName: "claim", Interfaces: []model.Selection{
		{NetworkUID: "blue", SubnetUID: "app", Attachment: api.Attachment{
			InterfaceName: "eth0", Primary: true, AddressRequests: []api.AddressRequest{
				{Family: "IPv4", Mode: "Static", Address: "10.0.0.90"},
				{Family: "IPv4", Mode: "Static", Address: "10.0.0.80", Primary: true},
			},
		}},
		{NetworkUID: "blue", SubnetUID: "lan", Attachment: api.Attachment{InterfaceName: "net1", MAC: "02:00:00:00:02:01"}},
	}}
	data, err := json.Marshal(in)
	requireSuccess(t, err)
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: ns.Name, UID: "pod", Annotations: map[string]string{model.IntentKey: string(data)}}}
	pod.Spec.SchedulingGates = []core.PodSchedulingGate{{Name: model.Gate}, {Name: "example.org/wait"}}
	plan := model.Snapshot{Host: model.Host{Name: worker.Name, UID: string(worker.UID)}, Segments: []model.Segment{
		{
			UID: "app", NetworkUID: "blue", Node: worker.Name, Switch: "ls-app", MTU: 1400,
			Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}, Gateways: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
			Spec: api.SubnetSpec{Type: "L3", CIDRs: []string{"10.0.0.0/24"}},
		},
		{UID: "lan", NetworkUID: "blue", Node: worker.Name, Switch: "ls-lan", MTU: 1500, Spec: api.SubnetSpec{Type: "L2", AddressMode: "MACOnly"}},
	}}
	objects := []client.Object{ns, worker, pod}
	for i, seg := range plan.Segments {
		plan.Segments[i].Name = seg.UID
		objects = append(objects, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: seg.UID, UID: types.UID(seg.UID)}, Spec: seg.Spec})
	}
	c := &Controller{Client: controlClient(t, objects...), Window: 2, states: map[string]*nodeState{
		worker.Name: {plan: plan, ready: true, seen: time.Now()},
	}}
	result, err := c.Reconcile(ctx, ctrl.Request{})
	requireSuccess(t, err)
	if result.RequeueAfter <= 0 {
		t.Fatal("missing periodic reconciliation")
	}
	requireSuccess(t, c.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	if !slices.Equal(pod.Spec.SchedulingGates, []core.PodSchedulingGate{{Name: "example.org/wait"}}) {
		t.Fatalf("incorrect gates: %v", pod.Spec.SchedulingGates)
	}
	requireSuccess(t, c.claim(ctx, pod, in))
	pod.Spec.NodeName = worker.Name
	pod.Spec.SchedulingGates = nil
	requireSuccess(t, c.Update(ctx, pod))

	var claim dra.ResourceClaim
	requireSuccess(t, c.Get(ctx, client.ObjectKey{Name: in.ClaimName, Namespace: ns.Name}, &claim))
	if !metav1.IsControlledBy(&claim, pod) || len(claim.Spec.Devices.Requests) != 3 {
		t.Fatalf("invalid generated claim: %+v", claim)
	}
	claim.Status.ReservedFor = []dra.ResourceClaimConsumerReference{{Name: pod.Name, Resource: "pods", UID: pod.UID}}
	claim.Status.Allocation = &dra.AllocationResult{}
	for _, q := range ipam.Requests(in) {
		seg := plan.Segments[q.Interface]
		key := ipam.PoolName(seg) + "/d-" + model.ID(q.Address.Address)
		slot, ok := c.slots[key]
		if !ok {
			t.Fatalf("missing requested slot %s", key)
		}
		claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results, dra.DeviceRequestAllocationResult{
			Request: q.Name, Driver: model.Driver, Pool: slot.Pool, Device: slot.Device,
		})
	}
	requireSuccess(t, c.Status().Update(ctx, &claim))
	return c, model.Prepare{Namespace: ns.Name, Claim: claim.Name, UID: string(claim.UID)}
}

func TestClaimLeaseLifecycle(t *testing.T) {
	c, req := scheduledClaim(t)
	ctx := t.Context()
	pod, err := c.prepare(ctx, "worker", req)
	requireSuccess(t, err)
	if len(pod.Ports) != 2 {
		t.Fatalf("ports: %v", pod.Ports)
	}
	primary, extra := pod.Ports[0], pod.Ports[1]
	if !slices.Equal(primary.Addresses, []netip.Prefix{netip.MustParsePrefix("10.0.0.80/24"), netip.MustParsePrefix("10.0.0.90/24")}) ||
		primary.MAC != model.MAC(pod.UID, "eth0") || primary.MTU != 1400 {
		t.Fatalf("primary port: %+v", primary)
	}
	if extra.MAC != "02:00:00:00:02:01" || len(extra.Addresses)+len(extra.Routes) != 0 {
		t.Fatalf("MACOnly port: %+v", extra)
	}
	sig := model.Signal{Namespace: req.Namespace, Claim: req.Claim, ClaimUID: req.UID, PodUID: pod.UID, Phase: "Bound", IfName: "pod0"}
	key := client.ObjectKey{Namespace: req.Namespace, Name: req.Claim}
	var claim dra.ResourceClaim
	for range 2 {
		requireSuccess(t, c.signal(ctx, "worker", sig))
		// A kubelet retry after binding must preserve the runtime's interface
		// name and the routes installed when the claim was first prepared.
		retry, err := c.prepare(ctx, "worker", req)
		requireSuccess(t, err)
		if !reflect.DeepEqual(retry, pod) {
			t.Fatalf("retry changed Pod result: %+v", retry)
		}
	}
	requireSuccess(t, c.Get(ctx, key, &claim))
	if len(claim.Status.Devices) != 3 {
		t.Fatalf("bound devices: %v", claim.Status.Devices)
	}
	for i, dev := range claim.Status.Devices {
		network := dev.NetworkData
		if network == nil {
			t.Fatalf("missing network data for %s", dev.Device)
		}
		if i < 2 {
			want := []string{"10.0.0.90/24", "10.0.0.80/24"}[i]
			if network.InterfaceName != "pod0" || !slices.Equal(network.IPs, []string{want}) {
				t.Fatalf("device %d: %+v", i, network)
			}
		} else if network.InterfaceName != "net1" || network.HardwareAddress != extra.MAC || len(network.IPs) > 0 {
			t.Fatalf("MAC device: %+v", network)
		}
	}
	var ips api.AddressLeaseList
	var macs api.MACLeaseList
	var guards api.FabricAllocationList
	verifyLeases := func(count int, phase string) {
		t.Helper()
		requireSuccess(t, c.List(ctx, &ips))
		requireSuccess(t, c.List(ctx, &macs))
		requireSuccess(t, c.List(ctx, &guards))
		if len(ips.Items) != count || len(macs.Items) != count || len(guards.Items) != count {
			t.Fatalf("lease counts: IP %d MAC %d primary %d, want %d each", len(ips.Items), len(macs.Items), len(guards.Items), count)
		}
		for _, ip := range ips.Items {
			if ip.Status.Phase != phase || !ip.Spec.PrimaryInterface {
				t.Fatalf("IP lease: %+v", ip)
			}
		}
		for _, mac := range macs.Items {
			if mac.Status.Phase != phase {
				t.Fatalf("MAC lease: %+v", mac)
			}
		}
	}
	verifyLeases(2, "Bound")
	var pa api.PodAttachment
	requireSuccess(t, c.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: attachmentName(pod.UID, "eth0")}, &pa))
	if pa.Status.InterfaceName != "pod0" || pa.Status.Phase != "Bound" || len(pa.Status.Addresses) != 2 ||
		pa.Status.Addresses[1].Gateway != "10.0.0.1" || pa.Status.Addresses[1].LeaseUID == "" {
		t.Fatalf("attachment: %+v", pa.Status)
	}
	sig.Phase = "Prepared"
	requireSuccess(t, c.signal(ctx, "worker", sig))
	verifyLeases(2, "Prepared")
	requireSuccess(t, c.Get(ctx, key, &claim))
	if len(claim.Status.Devices) != 0 {
		t.Fatal("stale network data after DEL")
	}
	sig.Phase = "Bound"
	requireSuccess(t, c.signal(ctx, "worker", sig))
	sig.Phase = "Released"
	for range 2 {
		requireSuccess(t, c.signal(ctx, "worker", sig))
	}
	verifyLeases(0, "")
	requireSuccess(t, c.Get(ctx, key, &claim))
	if len(claim.Status.Devices) != 0 {
		t.Fatal("stale network data after release")
	}
	sig.Phase = "Bound"
	if err := c.signal(ctx, "worker", sig); err == nil {
		t.Fatal("accepted late bind for released claim")
	}
}

func TestPrepareRejectsInfrastructureMAC(t *testing.T) {
	for _, host := range []bool{true, false} {
		c, req := scheduledClaim(t)
		seg := &c.states["worker"].plan.Segments[1]
		const requested = "02:00:00:00:02:01"
		if host {
			seg.HostMAC = requested
		} else {
			seg.GatewayMAC = requested
		}
		if _, err := c.prepare(t.Context(), "worker", req); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("infrastructure MAC accepted: %v", err)
		}
	}
}

func TestPrepareRevalidatesPublishedSlots(t *testing.T) {
	c, req := scheduledClaim(t)
	spec := &c.states["worker"].plan.Segments[0].Spec
	spec.IPAM = &api.IPAM{Excluded: []string{"10.0.0.80"}}
	if _, err := c.prepare(t.Context(), "worker", req); err == nil {
		t.Fatal("allocated excluded address from an old ResourceSlice")
	}
	spec.IPAM = &api.IPAM{Reserved: []string{"10.0.0.80"}}
	_, err := c.prepare(t.Context(), "worker", req)
	requireSuccess(t, err)
}

func TestIncompleteSignalDoesNotBindOtherPorts(t *testing.T) {
	c, req := scheduledClaim(t)
	ctx := t.Context()
	pod, err := c.prepare(ctx, "worker", req)
	requireSuccess(t, err)
	var attachments api.PodAttachmentList
	requireSuccess(t, c.List(ctx, &attachments))
	requireSuccess(t, c.Delete(ctx, &attachments.Items[1]))
	sig := model.Signal{Namespace: req.Namespace, Claim: req.Claim, ClaimUID: req.UID, PodUID: pod.UID, Phase: "Bound"}
	if err := c.signal(ctx, "worker", sig); err == nil {
		t.Fatal("accepted partial attachment set")
	}
	var remaining api.PodAttachment
	requireSuccess(t, c.Get(ctx, client.ObjectKeyFromObject(&attachments.Items[0]), &remaining))
	if remaining.Status.Phase != api.PhasePrepared {
		t.Fatalf("partially bound claim: %s", remaining.Status.Phase)
	}
}

func TestPrepareRetriesPartialRouteSnapshot(t *testing.T) {
	c, req := scheduledClaim(t)
	ctx := t.Context()
	conflict := errors.New("concurrent status update")
	writes := 0
	c.Client = interceptor.NewClient(c.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, k client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*api.PodAttachment); ok {
				writes++
				if writes == 2 {
					return conflict
				}
			}
			return k.SubResource(name).Update(ctx, obj, opts...)
		},
	})
	if _, err := c.prepare(ctx, "worker", req); !errors.Is(err, conflict) {
		t.Fatalf("expected failure on second attachment: %v", err)
	}
	requireSuccess(t, c.Create(ctx, &api.PodRoutePolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: "new-gateway"},
		Spec:       api.PodRoutePolicySpec{Routes: []api.RouteRule{{Action: "Replace", Dst: "0.0.0.0/0", Via: "10.0.0.7"}}},
	}))
	pod, err := c.prepare(ctx, "worker", req)
	requireSuccess(t, err)
	if len(pod.Ports[0].Routes) != 1 || pod.Ports[0].Routes[0].Via != "10.0.0.7" {
		t.Fatalf("mixed policy snapshots: %+v", pod.Ports)
	}
}

func TestPreparedRoutesSurvivePolicyConflict(t *testing.T) {
	c, req := scheduledClaim(t)
	ctx := t.Context()
	first, err := c.prepare(ctx, "worker", req)
	requireSuccess(t, err)
	requireSuccess(t, c.Create(ctx, &api.PodRoutePolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: "conflict"},
		Spec:       api.PodRoutePolicySpec{Routes: []api.RouteRule{{Action: "Add", Dst: "0.0.0.0/0", Via: "10.0.0.7"}}},
	}))
	retry, err := c.prepare(ctx, "worker", req)
	requireSuccess(t, err)
	if !reflect.DeepEqual(first, retry) {
		t.Fatalf("changed prepared routes: %+v", retry)
	}
}

func TestPrepareRollsBackOnMACConflict(t *testing.T) {
	c, req := scheduledClaim(t)
	ctx := t.Context()
	name := "mac-" + model.ID("lan", "02:00:00:00:02:01")
	previous := &api.MACLease{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.MACLeaseSpec{ClaimUID: "other"}}
	requireSuccess(t, c.Create(ctx, previous))
	if _, err := c.prepare(ctx, "worker", req); err == nil || !strings.Contains(err.Error(), "another owner") {
		t.Fatalf("MAC conflict: %v", err)
	}
	var ips api.AddressLeaseList
	var macs api.MACLeaseList
	var guards api.FabricAllocationList
	requireSuccess(t, c.List(ctx, &ips))
	requireSuccess(t, c.List(ctx, &macs))
	requireSuccess(t, c.List(ctx, &guards))
	if len(ips.Items)+len(guards.Items) != 0 || len(macs.Items) != 1 || macs.Items[0].UID != previous.UID {
		t.Fatalf("rollback leaked allocations or removed prior lease: %+v %+v %+v", ips.Items, guards.Items, macs.Items)
	}
	requireSuccess(t, c.Delete(ctx, previous))
	_, err := c.prepare(ctx, "worker", req)
	requireSuccess(t, err)
}

func TestRejectStaleClaimRequests(t *testing.T) {
	c, req := scheduledClaim(t)
	ctx := t.Context()
	st := c.states["worker"]
	st.seen = time.Now().Add(-time.Minute)
	if _, err := c.prepare(ctx, "worker", req); err == nil {
		t.Fatal("expired node accepted prepare")
	}
	st.seen = time.Now()
	wrong := req
	wrong.UID = "recreated"
	if _, err := c.prepare(ctx, "worker", wrong); err == nil {
		t.Fatal("stale claim accepted")
	}
	st.plan.Segments[0].UID = "different"
	if _, err := c.prepare(ctx, "worker", req); err == nil {
		t.Fatal("stale subnet accepted")
	}
	sig := model.Signal{Namespace: req.Namespace, Claim: req.Claim, ClaimUID: req.UID, Phase: "Bound", PodUID: "other"}
	if err := c.signal(ctx, "worker", sig); err == nil {
		t.Fatal("signal from another pod accepted")
	}
	sig.Phase = "invalid"
	if err := c.signal(ctx, "worker", sig); err == nil {
		t.Fatal("invalid phase accepted")
	}
	sig.Phase = "Released"
	sig.Namespace = ""
	if err := c.signal(ctx, "worker", sig); err == nil {
		t.Fatal("release without namespace accepted")
	}
}
