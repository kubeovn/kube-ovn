package admission

import (
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	auth "k8s.io/api/authentication/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestNetworkAdmission(t *testing.T) {
	check := func(backend, kind string, obj any, want string) {
		t.Helper()
		req := admission.Request{}
		req.Kind.Kind = kind
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		req.Object.Raw = raw
		result := (Handler{Backend: backend}).Handle(t.Context(), req)
		if want == "" {
			if !result.Allowed {
				t.Errorf("%s: unexpected denial: %v", kind, result.Result)
			}
		} else if result.Allowed || result.Result == nil || !strings.Contains(result.Result.Message, want) {
			t.Errorf("%s: expected denial containing %q, got %v", kind, want, result.Result)
		}
	}

	peer := api.Peer{Address: "192.0.2.1", RemoteASN: 64512, Families: []string{"evpn"}}
	bad := peer
	bad.AuthSecretRef = &api.PeerAuthSecretRef{Namespace: "system", Name: "peer", Key: "nested/key"}
	check("gobgp", "FabricProfile", api.FabricProfile{Spec: api.FabricProfileSpec{Peers: []api.Peer{bad}}}, "invalid peer secret path")
	profile := api.FabricProfile{Spec: api.FabricProfileSpec{
		LocalASN: 64513, Peers: []api.Peer{peer},
		Overrides: []api.FabricProfileSpecOverride{{NodeName: "node-a", Peers: []api.Peer{peer}}},
	}}
	override := &profile.Spec.Overrides[0].Peers[0]
	override.BfdProfile = "fast"
	check("frr-k8s", "FabricProfile", profile, "")
	check("gobgp", "FabricProfile", profile, "BFD")
	override.BfdProfile = ""
	override.RemotePort = 16385
	check("frr-k8s", "FabricProfile", profile, "16384")
	check("gobgp", "FabricProfile", profile, "")
	override.ImportRTs = []string{"bad-target"}
	check("gobgp", "FabricProfile", profile, "invalid route target")

	peer.Families = []string{"unicast"}
	peer.ImportPrefixes = []string{"10.0.0.1/24"}
	network := api.Network{Spec: api.NetworkSpec{RouteProfiles: []api.RouteProfile{{
		Name: "native", Nodes: []api.RouteNode{{Node: "node-a", Peers: []api.Peer{peer}}},
	}}}}
	check("gobgp", "Network", network, "invalid prefix filter")

	egress := api.EgressPolicy{Spec: api.EgressPolicySpec{
		Uplink: &api.EgressPolicySpecUplink{CIDR: "192.0.2.0/24", NextHop: "192.0.2.1", SecondaryCIDR: "fd00::/64", SecondaryNextHop: "fd00::2"},
		SNAT:   api.EgressPolicySpecSNAT{Enabled: true, Backend: "OVN", Pool: "203.0.113.10-203.0.113.20"},
	}}
	check("gobgp", "EgressPolicy", egress, "")
	egress.Spec.SNAT.SecondaryPool = "fd00::1-fd00::4"
	check("gobgp", "EgressPolicy", egress, "conflicts with uplink")
	egress.Spec.SNAT.SecondaryPool = "fd00::5-fd00::4"
	check("gobgp", "EgressPolicy", egress, "invalid SNAT pool")
	egress.Spec.SNAT.SecondaryPool = "fd00::4-fd00::5"
	egress.Spec.Uplink.NextHop = "192.0.2.255"
	check("gobgp", "EgressPolicy", egress, "unusable next hop")

	subnet := api.Subnet{Spec: api.SubnetSpec{
		Type: "L2", CIDRs: []string{"10.0.0.0/24"}, ServiceRange: "10.0.0.240-10.0.0.254",
		IPAM: &api.IPAM{Excluded: []string{"10.0.0.200-10.0.0.239"}},
	}}
	check("gobgp", "Subnet", subnet, "")
	subnet.Spec.ServiceRange = "10.0.0.239-10.0.0.254"
	check("gobgp", "Subnet", subnet, "overlaps an exclusion")
	subnet.Spec.ServiceRange = "10.0.0.254-10.0.0.255"
	check("gobgp", "Subnet", subnet, "broadcast address")
}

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
