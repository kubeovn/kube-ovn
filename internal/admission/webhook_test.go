package admission

import (
	"encoding/json"
	"testing"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
	admissionv1 "k8s.io/api/admission/v1"
	auth "k8s.io/api/authentication/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestPrivateClaimFinalizer(t *testing.T) {
	h := Handler{Controller: "system:serviceaccount:fabric:fabric-controller"}
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Kind:      metav1.GroupVersionKind{Kind: "ResourceClaim"},
		UserInfo:  auth.UserInfo{Username: "system:kube-scheduler"},
	}}
	claim := dra.ResourceClaim{}
	claim.Spec.Devices.Requests = []dra.DeviceRequest{{Name: "nic-0-0", Exactly: &dra.ExactDeviceRequest{DeviceClassName: model.Class}}}
	check := func(allowed bool) {
		t.Helper()
		raw, err := json.Marshal(claim)
		if err != nil {
			t.Fatal(err)
		}
		req.Object.Raw = raw
		if res := h.Handle(t.Context(), req); res.Allowed != allowed {
			t.Fatalf("expected allowed=%t for %s, got %+v", allowed, req.Operation, res.Result)
		}
	}
	check(false)
	req.OldObject.Raw = req.Object.Raw
	req.Operation = admissionv1.Update
	claim.Finalizers = []string{"resource.kubernetes.io/delete-protection"}
	check(true)
	claim.OwnerReferences = []metav1.OwnerReference{{Name: "other"}}
	check(false)
}
