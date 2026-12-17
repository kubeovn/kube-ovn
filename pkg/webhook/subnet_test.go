package webhook

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestExternalLBSubnetAdmissionUsesDefaultVPC(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))
	cache := &mockCache{objects: map[string]runtime.Object{
		"/renamed-default": &ovnv1.Vpc{Name: "renamed-default", Status: ovnv1.VpcStatus{Default: true}},
		"/tenant":          &ovnv1.Vpc{Name: "tenant"},
	}}
	hook := &ValidatingHook{decoder: admission.NewDecoder(scheme), cache: cache}
	subnet := ovnv1.Subnet{Name: "underlay", Spec: ovnv1.SubnetSpec{
		CIDRBlock: "192.0.2.0/24", Gateway: "192.0.2.1", Vlan: "vlan",
		EnableExternalLBAddress: true, ExternalLBInterface: "mlb0",
	}}
	oldRaw, err := json.Marshal(subnet)
	require.NoError(t, err)
	for _, tc := range []struct {
		vpc     string
		allowed bool
	}{
		{"", true},
		{"renamed-default", true},
		{"tenant", false},
	} {
		changed := subnet.DeepCopy()
		changed.Spec.Vpc = tc.vpc
		raw, err := json.Marshal(changed)
		require.NoError(t, err)
		req := admission.Request{
			Object: runtime.RawExtension{Raw: raw}, OldObject: runtime.RawExtension{Raw: oldRaw},
		}
		created := hook.SubnetCreateHook(t.Context(), req)
		require.Equal(t, tc.allowed, created.Allowed, "create with VPC %q: %v", tc.vpc, created.Result)
		updated := hook.SubnetUpdateHook(t.Context(), req)
		require.Equal(t, tc.allowed, updated.Allowed, "default VPC to %q: %v", tc.vpc, updated.Result)
	}
}
