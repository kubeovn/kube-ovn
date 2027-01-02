package admission

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	admissionv1 "k8s.io/api/admission/v1"
	apps "k8s.io/api/apps/v1"
	authentication "k8s.io/api/authentication/v1"
	auth "k8s.io/api/authorization/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	wh "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func selectionClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, register := range []func(*runtime.Scheme) error{api.AddToScheme, core.AddToScheme, apps.AddToScheme} {
		if err := register(scheme); err != nil {
			t.Fatal(err)
		}
	}
	main := &api.Network{
		ObjectMeta: metav1.ObjectMeta{Name: "main", UID: "net-1"},
		Spec:       api.NetworkSpec{HostRouting: api.NetworkSpecHostRouting{Mode: "Main"}, DefaultSubnet: "primary"},
	}
	tenant := &api.Network{
		ObjectMeta: metav1.ObjectMeta{Name: "blue", UID: "net-2"},
		Spec:       api.NetworkSpec{AllowedNamespaces: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "blue"}}, DefaultSubnet: "lan"},
	}
	primary := &api.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "primary", UID: "sub-1"},
		Spec:       api.SubnetSpec{Type: "L2", NetworkRef: "main", CIDRs: []string{"10.0.0.0/24", "fd00::/64"}},
	}
	lan := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "lan", UID: "sub-2"}, Spec: api.SubnetSpec{Type: "L2", NetworkRef: "blue", CIDRs: []string{"192.0.2.0/24"}}}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(main, tenant, primary, lan).WithObjects(objects...).Build()
}

func TestSelectionPrecedence(t *testing.T) {
	ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "lab", Labels: map[string]string{"team": "blue"}, Annotations: map[string]string{model.Key + "network": "blue"}}}
	ref := &api.WorkloadRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "app"}
	deploy := &apps.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "lab", UID: "deployment-uid"}}
	rs := &apps.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "rs", Namespace: "lab", UID: "rs-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deploy, apps.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "lab", Labels: map[string]string{"app": "db"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, apps.SchemeGroupVersion.WithKind("ReplicaSet"))},
	}}
	rule := &api.NetworkBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "by-owner", Namespace: "lab"},
		Spec: api.NetworkBindingSpec{
			WorkloadRef: ref, Priority: 20,
			Attachments: []api.Attachment{{Primary: true, InterfaceName: "eth0", SubnetRef: "primary"}},
		},
	}
	lower := rule.DeepCopy()
	lower.Name = "by-label"
	lower.Spec.Priority = 10
	lower.Spec.WorkloadRef = nil
	lower.Spec.PodSelector = &metav1.LabelSelector{MatchLabels: pod.Labels}
	lower.Spec.Attachments[0].SubnetRef = "lan"
	check := func(want string, extra ...client.Object) {
		t.Helper()
		r := selectionClient(t, append([]client.Object{ns, deploy, rs}, extra...)...)
		got, err := Resolve(t.Context(), r, pod)
		if want == "" {
			if err == nil {
				t.Errorf("expected rejection, got %+v", got)
			}
			return
		}
		if err != nil || len(got) != 1 || got[0].SubnetUID != want || got[0].NetworkUID == "" {
			t.Fatalf("want %s, got %+v: %v", want, got, err)
		}
	}
	check("sub-2")
	check("sub-1", lower, rule)
	lower.Spec.Priority = 20
	check("", lower, rule)
	pod.Annotations = map[string]string{model.Key + "subnet": "lan", model.Key + "ip": "192.0.2.8"}
	check("sub-2", lower, rule)
	pod.Annotations[model.Key+"network"] = "main"
	check("")
	pod.Annotations = nil
	pod.OwnerReferences[0].UID = "stale"
	check("", rule)
	ns.Labels = nil
	check("")
	ns.Annotations = nil
	check("sub-1")
}

func TestNormalizeAddresses(t *testing.T) {
	spec := api.SubnetSpec{Type: "L2", CIDRs: []string{"10.0.0.0/24", "fd00::/64"}, IPAM: &api.IPAM{Reserved: []string{"10.0.0.9"}, Excluded: []string{"10.0.0.10"}}}
	a := api.Attachment{Primary: true}
	count, err := normalize(&a, spec)
	if err != nil || count != 2 || a.AddressRequests[0].Family != "IPv4" || a.AddressRequests[1].Family != "IPv6" {
		t.Fatal(a, err)
	}
	primary := api.AddressRequest{Family: "IPv4", Mode: "Static", Primary: true, Address: "10.0.0.9"}
	secondary := api.AddressRequest{Family: "IPv4", Mode: "Auto", Count: 2}
	for _, tc := range []struct {
		name     string
		requests []api.AddressRequest
		dhcp     bool
		want     int
	}{
		{"reserved", []api.AddressRequest{primary}, false, 1},
		{"multi", []api.AddressRequest{primary, secondary}, false, 3},
		{"multi DHCP", []api.AddressRequest{primary, secondary}, true, 0},
		{"no primary", []api.AddressRequest{secondary}, false, 0},
		{"duplicate", []api.AddressRequest{primary, primary}, false, 0},
		{"excluded", []api.AddressRequest{{Family: "IPv4", Mode: "Static", Address: "10.0.0.10", Primary: true}}, false, 0},
		{"primary count", []api.AddressRequest{{Family: "IPv4", Mode: "Auto", Primary: true, Count: 2}}, false, 0},
		{"automatic with address", []api.AddressRequest{{Family: "IPv4", Mode: "Auto", Primary: true, Address: "10.0.0.9"}}, false, 0},
		{"invalid mode", []api.AddressRequest{{Family: "IPv4", Mode: "Other", Primary: true}}, false, 0},
		{"static count", []api.AddressRequest{primary, {Family: "IPv4", Mode: "Static", Count: 2, Address: "10.0.0.11"}}, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := spec
			if tc.dhcp {
				s.DHCP = &api.DHCP{IPv4: &api.DHCPIPv4{Mode: "OVNNative"}}
			}
			n, err := normalize(&api.Attachment{AddressRequests: tc.requests}, s)
			if n != tc.want || (err == nil) != (tc.want > 0) {
				t.Errorf("count=%d, error=%v", n, err)
			}
		})
	}
	macOnly := api.SubnetSpec{Type: "L2", AddressMode: "MACOnly"}
	for _, a := range []api.Attachment{{Primary: true}, {MAC: "01:00:5e:00:00:01"}, {MAC: "00:00:00:00:00:00"}, {AddressRequests: []api.AddressRequest{primary}}} {
		if _, err := normalize(&a, macOnly); err == nil {
			t.Errorf("accepted %+v", a)
		}
	}
	a = api.Attachment{MAC: "02-AA-BB-CC-DD-EE"}
	if count, err := normalize(&a, macOnly); err != nil || count != 1 || a.MAC != "02:aa:bb:cc:dd:ee" {
		t.Fatal(a, err)
	}
}

func TestPodAdmissionRoundTrip(t *testing.T) {
	r := selectionClient(t, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "lab"}})
	allow := false
	w := interceptor.NewClient(r, interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
		review := obj.(*auth.SubjectAccessReview)
		attrs := review.Spec.ResourceAttributes
		if !slices.Equal(review.Spec.Extra["tenant"], auth.ExtraValue{"blue", "green"}) {
			t.Fatalf("incomplete user identity: %v", review.Spec.Extra)
		}
		if attrs.Name != "primary" || attrs.Resource != "subnets" || attrs.Verb != "use" || review.Spec.User != "alice" {
			t.Fatalf("incorrect authorization: %+v", review.Spec)
		}
		review.Status.Allowed = allow
		return nil
	}})
	h := Handler{Reader: r, Writer: w, Mutate: true, Controller: "manager"}
	req := wh.Request{}
	req.Kind.Kind = "Pod"
	req.Operation = admissionv1.Create
	req.Namespace = "lab"
	req.UserInfo.Username = "alice"
	req.UserInfo.Extra = map[string]authentication.ExtraValue{"tenant": {"blue", "green"}}
	req.UID = "admission-id"
	raw := func(obj any) []byte {
		data, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	pod := core.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{model.Key + "ip": "10.0.0.9"}},
		Spec:       core.PodSpec{Containers: []core.Container{{Name: "app"}, {Name: "sidecar"}}},
	}
	req.Object.Raw = raw(pod)
	if resp := h.Handle(t.Context(), req); resp.Allowed || !strings.Contains(resp.Result.Message, "requires use") {
		t.Fatal(resp)
	}
	allow = true
	resp := h.Handle(t.Context(), req)
	if !resp.Allowed || len(resp.Patches) == 0 {
		t.Fatal(resp)
	}
	patch, err := jsonpatch.DecodePatch(raw(resp.Patches))
	if err != nil {
		t.Fatal(err)
	}
	req.Object.Raw, err = patch.Apply(req.Object.Raw)
	if err != nil {
		t.Fatal(err)
	}
	var admitted core.Pod
	if err := json.Unmarshal(req.Object.Raw, &admitted); err != nil {
		t.Fatal(err)
	}
	if !HasGate(&admitted) || !references(&admitted, "net-"+model.ID(req.UID)) {
		t.Fatal(admitted.Spec)
	}
	h.Mutate = false
	if result := h.Handle(t.Context(), req); !result.Allowed || len(result.Patches) > 0 {
		t.Fatal(result)
	}
	req.OldObject = req.Object
	admitted.Spec.Containers[1].Resources.Claims = nil
	req.Object.Raw = raw(admitted)
	if h.Handle(t.Context(), req).Allowed {
		t.Fatal("accepted missing sidecar claim")
	}
	req.Operation = admissionv1.Update
	if err := json.Unmarshal(req.OldObject.Raw, &admitted); err != nil {
		t.Fatal(err)
	}
	admitted.Spec.SchedulingGates = nil
	req.Object.Raw = raw(admitted)
	if h.Handle(t.Context(), req).Allowed {
		t.Fatal("user removed scheduling gate")
	}
	req.UserInfo.Username = h.Controller
	if !h.Handle(t.Context(), req).Allowed {
		t.Fatal("controller could not remove gate")
	}
	admitted.Annotations[model.IntentKey] = "forged"
	req.Object.Raw = raw(admitted)
	if h.Handle(t.Context(), req).Allowed {
		t.Fatal("modified frozen intent")
	}
}

func TestDeviceClassAndTemplateAdmission(t *testing.T) {
	h := Handler{Controller: "fabric-controller"}
	var r wh.Request
	r.Kind.Kind = "DeviceClass"
	r.Operation = admissionv1.Update
	r.UserInfo.Username = "operator"
	r.OldObject.Raw = []byte(`{"metadata":{"name":"pod-net.kubeovn.io"},"spec":{}}`)
	r.Object.Raw = []byte(`{"metadata":{"name":"pod-net.kubeovn.io"},"spec":{"selectors":[{"cel":{"expression":"true"}}]}}`)
	if reply := h.Handle(t.Context(), r); reply.Allowed || reply.Result == nil || !strings.Contains(reply.Result.Message, "immutable") {
		t.Fatalf("changed device class: %+v", reply)
	}
	r.OldObject = r.Object
	if reply := h.Handle(t.Context(), r); !reply.Allowed {
		t.Fatalf("unchanged spec: %+v", reply)
	}
	r.Kind.Kind = "ResourceClaimTemplate"
	r.Operation = admissionv1.Create
	r.Object.Raw = []byte(`{"spec":{"spec":{"devices":{"requests":[{"firstAvailable":[
 {"name":"other","deviceClassName":"other.io"},
 {"name":"private","deviceClassName":"pod-net.kubeovn.io"}
 ]}]}}}}`)
	if reply := h.Handle(t.Context(), r); reply.Allowed || reply.Result == nil || !strings.Contains(reply.Result.Message, "controller identity") {
		t.Fatalf("private request in alternative: %+v", reply)
	}
	r.UserInfo.Username = h.Controller
	if reply := h.Handle(t.Context(), r); !reply.Allowed {
		t.Fatalf("controller denied: %+v", reply)
	}
}

func TestStaticDualStackAnnotation(t *testing.T) {
	ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "lab", Annotations: map[string]string{
		model.IPAnnotation: "fd00:0::8, 10.0.0.8",
	}}}
	reader := selectionClient(t, ns)
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name}}
	got, err := Resolve(t.Context(), reader, pod)
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	requests := got[0].AddressRequests
	if len(requests) != 2 || requests[0].Address != "fd00::8" || requests[1].Address != "10.0.0.8" {
		t.Fatalf("unexpected address order %v", requests)
	}
	for _, req := range requests {
		if !req.Primary || req.Mode != api.AddressRequestStatic {
			t.Fatalf("expected a static primary per family, got %v", req)
		}
	}
	for _, invalid := range []string{"10.0.0.8,", "fd00::8,fd00::9", "10.0.0.8,fd01::8", "::ffff:10.0.0.8,fd00::9"} {
		pod.Annotations = map[string]string{model.IPAnnotation: invalid}
		if _, err := Resolve(t.Context(), reader, pod); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}
