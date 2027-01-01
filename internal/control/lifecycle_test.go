package control

import (
	"encoding/json"
	"net/netip"
	"os"
	"testing"

	patch "github.com/evanphx/json-patch/v5"
	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/admission"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	admissionv1 "k8s.io/api/admission/v1"
	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	wh "sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// TestLifecycle requires a disposable apiserver with the CRDs, DeviceClass,
// examples/network.yaml and an empty research namespace. Emulate allocation and
// binding only, so the test also works without a scheduler and kubelet.
func TestLifecycle(t *testing.T) {
	path := os.Getenv("FABRIC_TEST_KUBECONFIG")
	if path == "" {
		t.Skip("requires a disposable Kubernetes API server")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	must(err)
	cfg.QPS, cfg.Burst = 100, 200
	s := runtime.NewScheme()
	must(scheme.AddToScheme(s))
	must(api.AddToScheme(s))
	k, err := client.New(cfg, client.Options{Scheme: s})
	must(err)
	c := Controller{Client: k, Backend: "gobgp", PeerPort: 179, Window: 32, states: map[string]*nodeState{}}
	n := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"kubeovn.io/runtime": "worker", "kubeovn.io/lan": "enabled"}}}
	must(k.Create(ctx, n))
	report := model.Report{Backend: c.Backend, Host: model.Host{Name: n.Name, Addresses: map[string][]netip.Addr{"ens5": {netip.MustParseAddr("192.0.2.1")}}}}
	sync := func() model.Reply {
		t.Helper()
		reply, err := c.report(ctx, n, report)
		if err != nil {
			t.Fatal(err)
		}
		report.Revision = reply.Revision
		report.Installed, report.Ready = true, true
		return reply
	}
	if sync().Ready || !sync().Ready {
		t.Fatal("topology acknowledgement")
	}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "research", Name: "demo"}, Spec: core.PodSpec{Containers: []core.Container{{Name: "app", Image: "pause"}}}}
	raw, err := json.Marshal(pod)
	must(err)
	req := wh.Request{AdmissionRequest: admissionv1.AdmissionRequest{UID: "admission-id", Kind: metav1.GroupVersionKind{Kind: "Pod", Version: "v1"}, Operation: admissionv1.Create, Namespace: pod.Namespace, Object: runtime.RawExtension{Raw: raw}}}
	handler := admission.Handler{Reader: k, Writer: k, Mutate: true}
	response := handler.Handle(ctx, req)
	if !response.Allowed {
		t.Fatal(response.Result)
	}
	data, err := json.Marshal(response.Patches)
	must(err)
	ops, err := patch.DecodePatch(data)
	must(err)
	req.Object.Raw, err = ops.Apply(raw)
	must(err)
	handler.Mutate = false
	if res := handler.Handle(ctx, req); !res.Allowed {
		t.Fatal(res.Result)
	}
	must(json.Unmarshal(req.Object.Raw, pod))
	must(k.Create(ctx, pod))
	if !admission.HasGate(pod) {
		t.Fatal("no scheduling gate")
	}
	must(c.publish(ctx))
	must(k.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	if admission.HasGate(pod) {
		t.Fatal("gate was not removed")
	}
	var intent model.Intent
	must(json.Unmarshal([]byte(pod.Annotations[model.IntentKey]), &intent))
	claim := &dra.ResourceClaim{}
	must(k.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: intent.ClaimName}, claim))
	var dev dra.DeviceRequestAllocationResult
	for _, slot := range c.slots {
		if slot.Node == n.Name && slot.Auto {
			dev = dra.DeviceRequestAllocationResult{Driver: model.Driver, Request: claim.Spec.Devices.Requests[0].Name, Pool: slot.Pool, Device: slot.Device}
			break
		}
	}
	if dev.Device == "" {
		t.Fatal("no device")
	}
	claim.Status.ReservedFor = []dra.ResourceClaimConsumerReference{{Resource: "pods", UID: pod.UID, Name: pod.Name}}
	claim.Status.Allocation = &dra.AllocationResult{Devices: dra.DeviceAllocationResult{Results: []dra.DeviceRequestAllocationResult{dev}}}
	must(k.Status().Update(ctx, claim))
	must(k.SubResource("binding").Create(ctx, pod, &core.Binding{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}, Target: core.ObjectReference{Kind: "Node", Name: n.Name}}))
	prepare := model.Prepare{Namespace: claim.Namespace, Claim: claim.Name, UID: string(claim.UID)}
	for range 2 {
		allocation, err := c.prepare(ctx, n.Name, prepare)
		must(err)
		if len(allocation.Ports) != 1 || len(allocation.Ports[0].Routes) != 1 {
			t.Fatalf("invalid allocation %+v", allocation)
		}
	}
	if !sync().Ready {
		t.Fatal("node stopped being ready after Prepare")
	}
	for _, phase := range []string{"Bound", "Bound", "Prepared", "Released", "Released"} {
		must(c.signal(ctx, n.Name, model.Signal{Phase: phase, Claim: claim.Name, Namespace: claim.Namespace, ClaimUID: string(claim.UID), PodUID: string(pod.UID)}))
	}
	var ips api.AddressLeaseList
	var macs api.MACLeaseList
	must(k.List(ctx, &ips))
	must(k.List(ctx, &macs))
	if len(ips.Items)+len(macs.Items) != 0 {
		t.Fatal("orphaned leases")
	}
}
