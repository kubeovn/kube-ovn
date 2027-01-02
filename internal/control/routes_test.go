package control

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func selector(key, value string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{key: value}}
}

func podRoutes(t *testing.T, policies ...client.Object) ([]model.Port, error) {
	t.Helper()
	ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", Labels: map[string]string{"tenant": "blue"}}}
	workload := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: ns.Name, UID: "sts"}}
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "db-0", Namespace: ns.Name, UID: "pod", Labels: map[string]string{"app": "db"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(workload, apps.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	c := Controller{Client: controlClient(t, append(policies, ns, workload)...)}
	plan := model.Snapshot{Host: model.Host{Labels: map[string]string{"zone": "east"}}, Segments: []model.Segment{
		{
			Name: "app", Network: "blue", Switch: "app", Gateways: []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("fd00::1")},
			ServiceGateways: []netip.Addr{netip.MustParseAddr("10.0.0.9")},
			ServiceRoutes:   []netip.Prefix{netip.MustParsePrefix("10.96.0.0/12"), netip.MustParsePrefix("192.0.2.0/24")},
		},
		{Name: "lan", Network: "red", Switch: "lan", Gateways: []netip.Addr{netip.MustParseAddr("192.0.2.1")}},
	}}
	ports := []model.Port{
		{Switch: "app", Interface: "eth0", Primary: true, Addresses: []netip.Prefix{netip.MustParsePrefix("10.0.0.3/24"), netip.MustParsePrefix("10.0.0.4/24"), netip.MustParsePrefix("fd00::3/64")}},
		{Switch: "lan", Interface: "net1", Addresses: []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24")}},
	}
	return ports, c.routesForPod(t.Context(), pod, plan, ports)
}

func TestPodRoutesScopeAndReplacement(t *testing.T) {
	global := &api.ClusterPodRoutePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default", UID: "base", Generation: 3},
		Spec: api.ClusterPodRoutePolicySpec{
			Target: api.RouteTarget{
				NetworkRef: "blue", SubnetRef: "app", NamespaceSelector: selector("tenant", "blue"), NodeSelector: selector("zone", "east"), PodSelector: selector("app", "db"),
				PodRef: &api.PodRef{Namespace: "ns", Name: "db-0", UID: "pod"}, WorkloadRef: &api.WorkloadRef{Kind: "StatefulSet", APIVersion: "apps/v1", Name: "db"},
			},
			Priority: 10, Routes: []api.RouteRule{
				{Action: "Add", Dst: "10.10.0.0/16", Via: "SubnetGateway", Metric: ptr.To(int64(20))},
				{Action: "Add", Dst: "2001:db8::/32", Via: "SubnetGateway"},
			},
		},
	}
	local := &api.PodRoutePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "ns", UID: "override", Generation: 7},
		Spec: api.PodRoutePolicySpec{Priority: 20, Routes: []api.RouteRule{
			{Action: "Replace", Dst: "10.10.0.0/16", Via: "10.0.0.7"},
		}},
	}
	secondary := &api.PodRoutePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "lan", Namespace: "ns", UID: "secondary", Generation: 1},
		Spec: api.PodRoutePolicySpec{Target: &api.RouteTarget{InterfaceName: "net1"}, Priority: 30, Routes: []api.RouteRule{
			{Action: "Replace", Dst: "0.0.0.0/0", Via: "SubnetGateway"},
		}},
	}
	ports, err := podRoutes(t, local, secondary, global)
	requireSuccess(t, err)
	want := []api.AttachedRoute{
		{Dst: "10.10.0.0/16", Via: "10.0.0.7", Metric: 20, InterfaceName: "eth0", PolicyUID: "override", PolicyGeneration: 7},
		{Dst: "10.96.0.0/12", Via: "10.0.0.9", InterfaceName: "eth0"},
		{Dst: "2001:db8::/32", Via: "fd00::1", InterfaceName: "eth0", PolicyUID: "base", PolicyGeneration: 3},
		{Dst: "::/0", Via: "fd00::1", InterfaceName: "eth0"},
	}
	if !slices.Equal(ports[0].Routes, want) {
		t.Fatalf("primary routes: %+v", ports[0].Routes)
	}
	want = []api.AttachedRoute{{Dst: "0.0.0.0/0", Via: "192.0.2.1", InterfaceName: "net1", PolicyUID: "secondary", PolicyGeneration: 1}}
	if !slices.Equal(ports[1].Routes, want) {
		t.Fatalf("secondary routes: %+v", ports[1].Routes)
	}
	local.Spec.Routes[0].Metric = ptr.To(int64(0))
	ports, err = podRoutes(t, local, global)
	requireSuccess(t, err)
	if ports[0].Routes[0].Metric != 0 {
		t.Fatal("explicit zero inherited previous metric")
	}
	local.Spec.Priority = 10
	if _, err := podRoutes(t, local, global); err == nil || !strings.Contains(err.Error(), "route conflict") {
		t.Fatalf("equal priority: %v", err)
	}
}

func TestPodRouteTargetMismatch(t *testing.T) {
	for name, target := range map[string]api.RouteTarget{
		"namespace":     {NamespaceSelector: selector("tenant", "red")},
		"node":          {NodeSelector: selector("zone", "west")},
		"pod":           {PodSelector: selector("app", "web")},
		"recreated pod": {PodRef: &api.PodRef{Name: "db-0", UID: "old"}},
		"workload":      {WorkloadRef: &api.WorkloadRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "other"}},
		"network":       {NetworkRef: "red", SubnetRef: "app"},
		"interface":     {InterfaceName: "eth1"},
	} {
		t.Run(name, func(t *testing.T) {
			policy := &api.ClusterPodRoutePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other"},
				Spec:       api.ClusterPodRoutePolicySpec{Target: target, Routes: []api.RouteRule{{Action: "Add", Dst: "10.10.0.0/16", Via: "SubnetGateway"}}},
			}
			ports, err := podRoutes(t, policy)
			requireSuccess(t, err)
			if len(ports[0].Routes) != 3 || len(ports[1].Routes) != 0 {
				t.Fatalf("unmatched policy took effect: %+v", ports)
			}
		})
	}
}

func TestLinkLocalGateway(t *testing.T) {
	addrs := []netip.Prefix{netip.MustParsePrefix("fd00::2/64")}
	if reachableGateway(netip.MustParseAddr("fe80::1"), []netip.Prefix{netip.MustParsePrefix("10.0.0.3/24")}) {
		t.Fatal("IPv6 link-local next hop on an IPv4-only interface")
	}
	if !reachableGateway(netip.MustParseAddr("fe80::1"), addrs) || reachableGateway(netip.MustParseAddr("fe80::1%eth0"), addrs) {
		t.Fatal("expected only the unzoned on-link gateway")
	}
}

func TestEqualPriorityDefaultReplacement(t *testing.T) {
	for _, gateways := range [][]string{{"10.0.0.1", "10.0.0.7"}, {"10.0.0.7", "10.0.0.1"}} {
		a := &api.PodRoutePolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "a"},
			Spec:       api.PodRoutePolicySpec{Routes: []api.RouteRule{{Action: "Replace", Dst: "0.0.0.0/0", Via: gateways[0]}}},
		}
		b := a.DeepCopy()
		b.Name, b.UID, b.Spec.Routes[0].Via = "b", "b", gateways[1]
		if _, err := podRoutes(t, a, b); err == nil || !strings.Contains(err.Error(), "route conflict") {
			t.Fatalf("gateways %v: %v", gateways, err)
		}
	}
}

func TestPodRouteRejection(t *testing.T) {
	for _, tt := range []struct{ name, dst, via, action, problem string }{
		{"connected", "192.0.2.0/24", "SubnetGateway", "Add", "protected"},
		{"service more specific", "10.96.0.16/32", "SubnetGateway", "Add", "protected"},
		{"multicast", "224.0.0.0/4", "SubnetGateway", "Add", "protected"},
		{"link local", "fe80::/64", "SubnetGateway", "Add", "protected"},
		{"wrong family", "10.20.0.0/16", "fd00::1", "Add", "unreachable"},
		{"self", "10.20.0.0/16", "10.0.0.3", "Add", "unreachable"},
		{"secondary IP", "10.20.0.0/16", "10.0.0.4", "Add", "unreachable"},
		{"network", "10.20.0.0/16", "10.0.0.0", "Add", "unreachable"},
		{"broadcast", "10.20.0.0/16", "10.0.0.255", "Add", "unreachable"},
		{"wrong subnet", "10.20.0.0/16", "192.0.2.1", "Add", "unreachable"},
		{"absent", "10.20.0.0/16", "SubnetGateway", "Replace", "absent"},
		{"default conflict", "0.0.0.0/0", "10.0.0.7", "Add", "conflict"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := &api.PodRoutePolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "unsafe", UID: "unsafe", Namespace: "ns"},
				Spec:       api.PodRoutePolicySpec{Routes: []api.RouteRule{{Action: tt.action, Dst: tt.dst, Via: tt.via}}},
			}
			if _, err := podRoutes(t, policy); err == nil || !strings.Contains(err.Error(), tt.problem) {
				t.Fatalf("expected %q, got %v", tt.problem, err)
			}
		})
	}
	ambiguous := &api.ClusterPodRoutePolicy{ObjectMeta: metav1.ObjectMeta{Name: "all", UID: "all"}}
	if _, err := podRoutes(t, ambiguous); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous policy: %v", err)
	}

	policy := &api.PodRoutePolicy{ObjectMeta: metav1.ObjectMeta{Name: "many", Namespace: "ns", UID: "many"}}
	for i := range 510 {
		policy.Spec.Routes = append(policy.Spec.Routes, api.RouteRule{Action: "Add", Dst: fmt.Sprintf("10.20.%d.%d/32", i/256, i%256), Via: "SubnetGateway"})
	}
	if _, err := podRoutes(t, policy); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Fatalf("513 routes: %v", err)
	}
	policy.Spec.Routes = policy.Spec.Routes[:509]
	ports, err := podRoutes(t, policy)
	requireSuccess(t, err)
	if len(ports[0].Routes) != 512 {
		t.Fatalf("expected 512 routes, got %d", len(ports[0].Routes))
	}
}
