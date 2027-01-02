package control

import (
	"net/netip"
	"slices"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

// The remote subnet isn't selected here. Its blocks must still pass this
// node's unicast filter and use the router link, including the second family.
func TestNativeAcrossDisjointSubnets(t *testing.T) {
	sch := runtime.NewScheme()
	if err := scheme.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	if err := api.AddToScheme(sch); err != nil {
		t.Fatal(err)
	}
	n := api.Network{ObjectMeta: metav1.ObjectMeta{Name: "native", UID: "network"}}
	n.Spec.HostRouting.Mode = "Main"
	profile := api.RouteProfile{Name: "fabric", LinkPool: "172.31.0.0/16", SecondaryLinkPool: "fd01::/64"}
	profile.Nodes = []api.RouteNode{{Node: "left", LocalASN: 65001, Source: api.Source{Address: "192.0.2.1", Interface: "wan"}, Peers: []api.Peer{{Address: "192.0.2.2", RemoteASN: 65002}}}}
	n.Spec.RouteProfiles = []api.RouteProfile{profile}
	n.Spec.Transports = []api.Transport{{Name: "other", Source: api.Source{Interface: "absent"}, Transit: &api.Transit{VNI: 9001, CIDR: "172.28.0.0/24"}}}
	k := fake.NewClientBuilder().WithScheme(sch).WithStatusSubresource(&api.FabricAllocation{}, &api.NodeSubnetBlock{}).WithObjects(&n)
	for name, v4 := range map[string]string{"left": "10.10.0.0/16", "right": "10.20.0.0/16"} {
		labels := map[string]string{"side": name, model.Key + "runtime": "worker"}
		node := &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Labels: labels}}
		sub := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("sub-" + name)}}
		sub.Spec = api.SubnetSpec{NetworkRef: n.Name, Type: "L3", L3Mode: "Route", RouteRef: "fabric", NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"side": name}}, NodePrefixLength: &api.NodePrefixLength{IPv4: 24, IPv6: 64}, CIDRs: []string{v4, "fd10::/48"}}
		if name == "right" {
			sub.Spec.CIDRs[1] = "fd20::/48"
		}
		k.WithObjects(node, sub)
	}
	// Only the other node needs a VTEP for this unrelated overlay.
	overlay := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "overlay", UID: "overlay"}}
	overlay.Spec = api.SubnetSpec{NetworkRef: n.Name, Type: "L3", TransportRef: "other", NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"side": "right"}}, NodePrefixLength: &api.NodePrefixLength{IPv4: 24}, CIDRs: []string{"10.30.0.0/16"}}
	k.WithObjects(overlay)
	top := topology{Client: k.Build()}
	if err := top.load(t.Context()); err != nil {
		t.Fatal(err)
	}
	h := model.Host{Name: "left", UID: "left", Labels: map[string]string{"side": "left"}, Addresses: map[string][]netip.Addr{"wan": {netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")}}}
	plan, err := top.plan(t.Context(), h, "gobgp")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Segments) != 2 || !plan.Segments[0].Transit {
		t.Fatalf("wrong access topology %+v", plan)
	}
	link, access := plan.Segments[0], plan.Segments[1]
	if len(access.NativeSources) != 2 {
		t.Fatalf("untrusted remote prefix list %+v", access.NativeSources)
	}
	for _, remote := range access.NativeSources {
		if !slices.ContainsFunc(access.Routes, func(r model.Route) bool {
			return r.Dst == remote.String() && r.BGP && r.Out == "rp-"+link.Switch && r.Via != "discard"
		}) {
			t.Fatalf("missing native route for %s", remote)
		}
	}
	for _, backend := range []string{"gobgp", "frr-k8s"} {
		plan.Backend = backend
		bgp, err := plan.BGP(179, nil)
		if err != nil {
			t.Fatal(err)
		}
		domain := bgp.Domains[0]
		if len(domain.VNIs) != 0 || len(domain.Prefixes) != 2 || domain.Prefixes[1].NextHop != "2001:db8::1" || !slices.Contains(domain.Peers[0].ImportPrefixes, "fd20::/48") {
			t.Fatalf("wrong native domain %+v", domain)
		}
	}
}
