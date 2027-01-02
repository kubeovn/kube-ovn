package policy

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func fixture(t *testing.T, extra ...client.Object) (client.Client, *model.Snapshot) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{core.AddToScheme, discovery.AddToScheme, networking.AddToScheme, api.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	objects := []client.Object{
		&api.Network{ObjectMeta: metav1.ObjectMeta{Name: "blue", UID: "blue"}, Spec: api.NetworkSpec{ServiceScope: "Network"}},
		&core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "front"}},
		&core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "back", Labels: map[string]string{"tenant": "blue"}}},
	}
	for _, name := range []string{"app", "db"} {
		objects = append(objects, &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)}, Spec: api.SubnetSpec{NetworkRef: "blue", Type: "L3"}})
	}
	for _, item := range []struct {
		name, ns, node, network, subnet, phase, ip string
		port                                       int32
	}{
		{"client", "front", "a", "blue", "app", "Prepared", "10.0.0.1", 8080},
		{"one", "back", "b", "blue", "db", "Bound", "10.0.1.1", 8443},
		{"two", "back", "c", "blue", "db", "Bound", "10.0.1.2", 9443},
		{"other", "back", "b", "red", "other", "Bound", "10.0.1.3", 7443},
	} {
		meta := metav1.ObjectMeta{Name: item.name, UID: types.UID(item.name), Namespace: item.ns, Labels: map[string]string{"app": "web"}}
		pod := &core.Pod{ObjectMeta: meta, Spec: core.PodSpec{NodeName: item.node, Containers: []core.Container{{Ports: []core.ContainerPort{{Name: "https", ContainerPort: item.port}}}}}}
		a := &api.PodAttachment{
			ObjectMeta: meta, Spec: api.PodAttachmentSpec{PodUID: item.name, Primary: true, InterfaceName: "eth0", NetworkUID: item.network, SubnetUID: item.subnet},
			Status: api.PodAttachmentStatus{Phase: item.phase, Addresses: []api.PodAttachmentStatusAddresses{{Address: item.ip, Primary: true}}},
		}
		if item.name == "one" {
			a.Status.Addresses = append(a.Status.Addresses, api.PodAttachmentStatusAddresses{Address: "10.0.1.11"})
		}
		objects = append(objects, pod, a)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, extra...)...).Build(),
		&model.Snapshot{Host: model.Host{Name: "a"}, Segments: []model.Segment{{NetworkUID: "blue", UID: "app", Switch: "ls-app"}}}
}

func TestPolicyPortLifetime(t *testing.T) {
	meta := metav1.ObjectMeta{Namespace: "front", Name: "client"}
	for _, object := range []client.Object{&core.Pod{ObjectMeta: meta}, &api.PodAttachment{ObjectMeta: meta}} {
		c, plan := fixture(t)
		ctx := t.Context()
		if err := Compile(ctx, c, plan, false); err != nil {
			t.Fatal(err)
		}
		name := model.PodPortPrefix + model.ID("client", "eth0")
		if len(plan.WorkloadPorts) != 1 || plan.WorkloadPorts[name] != "ls-app" {
			t.Fatalf("prepared ports: %v", plan.WorkloadPorts)
		}
		if err := c.Delete(ctx, object); err != nil {
			t.Fatal(err)
		}
		if err := Compile(ctx, c, plan, false); err != nil {
			t.Fatal(err)
		}
		if len(plan.WorkloadPorts) != 0 {
			t.Fatalf("port survived deletion of %T: %v", object, plan.WorkloadPorts)
		}
	}
}

func TestMACOnlyPortLifetime(t *testing.T) {
	a := &api.PodAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "extra", Namespace: "front"},
		Spec:       api.PodAttachmentSpec{PodUID: "client", NetworkUID: "blue", SubnetUID: "ether", InterfaceName: "net1", AddressMode: api.AddressModeMACOnly},
		Status:     api.PodAttachmentStatus{Phase: api.PhaseBound, MAC: model.MAC("extra")},
	}
	c, plan := fixture(t, a)
	plan.Segments = append(plan.Segments, model.Segment{UID: "ether", NetworkUID: "blue", Switch: "ls-extra", Spec: api.SubnetSpec{AddressMode: api.AddressModeMACOnly}})
	name := model.PodPortPrefix + model.ID("client", "net1")
	check := func(want string) {
		t.Helper()
		if err := Compile(t.Context(), c, plan, false); err != nil {
			t.Fatal(err)
		}
		if plan.WorkloadPorts[name] != want || plan.WorkloadPorts[model.PodPortPrefix+model.ID("client", "eth0")] != "ls-app" {
			t.Fatal(plan.WorkloadPorts)
		}
	}
	check("ls-extra")
	if err := c.Delete(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	check("")
	a.ResourceVersion = ""
	if err := c.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	check("ls-extra")
}

func TestNativeRules(t *testing.T) {
	named, start, end := intstr.FromString("https"), intstr.FromInt32(8000), int32(8100)
	p := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow", Namespace: "front"}}
	p.Spec.Egress = []networking.NetworkPolicyEgressRule{
		{To: []networking.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "blue"}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
		}}, Ports: []networking.NetworkPolicyPort{{Port: &named}}},
		{
			To:    []networking.NetworkPolicyPeer{{IPBlock: &networking.IPBlock{CIDR: "192.0.2.0/24", Except: []string{"192.0.2.4/32"}}}},
			Ports: []networking.NetworkPolicyPort{{Port: &start, EndPort: &end}},
		},
	}
	c, s := fixture(t, p)
	if err := Compile(t.Context(), c, s, false); err != nil {
		t.Fatal(err)
	}
	var allowed []string
	drops := map[string]int{}
	for _, a := range s.Policies {
		if a.Priority == 2000 {
			allowed = append(allowed, a.Match)
		}
		if a.Action == "drop" {
			drops[a.Direction]++
		}
	}
	if drops[ingress] != 1 || drops[egress] != 1 || len(allowed) != 3 {
		t.Fatal(s.Policies)
	}
	for _, suffix := range []string{
		"ip4.dst == {10.0.1.1, 10.0.1.11} && tcp.dst == 8443", "ip4.dst == 10.0.1.2 && tcp.dst == 9443",
		"ip4.dst == 192.0.2.0/24 && ip4.dst != 192.0.2.4/32 && tcp.dst >= 8000 && tcp.dst <= 8100",
	} {
		if !slices.ContainsFunc(allowed, func(match string) bool { return strings.HasSuffix(match, suffix) }) {
			t.Fatal(allowed)
		}
	}
}

func TestClusterRules(t *testing.T) {
	cnp := &unstructured.Unstructured{}
	err := json.Unmarshal([]byte(`{"apiVersion":"policy.networking.k8s.io/v1beta1","kind":"ClusterNetworkPolicy","metadata":{"name":"guard"},
 "spec":{"tier":"Admin","priority":20,"subject":{"namespaces":{}},"ingress":[
 {"action":"Deny","from":[{"namespaces":{"matchLabels":{"tenant":"blue"}}}],"protocols":[{"tcp":{"destinationPort":{"number":8080}}}]},
 {"action":"Pass","from":[{"unknown":{}}]},
 {"action":"Accept","from":[{"unknown":{}}]}]}}`), cnp)
	if err != nil {
		t.Fatal(err)
	}
	c, s := fixture(t, cnp)
	if err := Compile(t.Context(), c, s, true); err != nil {
		t.Fatal(err)
	}
	var rules []model.ACL
	for _, a := range s.Policies {
		if a.Tier == 1 && a.Priority > 1 {
			rules = append(rules, a)
		}
	}
	if len(rules) != 2 || rules[0].Priority != 29500 || !strings.Contains(rules[0].Match, "tcp.dst == 8080") ||
		rules[1].Priority != 29499 || rules[1].Action != "drop" || strings.Contains(rules[1].Match, "ip4.src") {
		t.Fatal(rules)
	}
	old := s.Policies
	duplicate := cnp.DeepCopy()
	duplicate.SetName("other")
	duplicate.SetResourceVersion("")
	if err := c.Create(t.Context(), duplicate); err != nil {
		t.Fatal(err)
	}
	if err := Compile(t.Context(), c, s, true); err == nil || !reflect.DeepEqual(old, s.Policies) {
		t.Fatal("priority conflict must preserve last generation", err)
	}
	if err := Compile(t.Context(), c, s, false); err != nil || len(s.Policies) != 4 {
		t.Fatal("disabled CNP", err, s.Policies)
	}
}

func TestServiceScopeAndLocality(t *testing.T) {
	svc := &core.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "back", Name: "api", UID: "svc"},
		Spec:       core.ServiceSpec{ClusterIPs: []string{"10.96.0.80"}, Ports: []core.ServicePort{{Name: "api", Port: 443}}, SessionAffinity: core.ServiceAffinityClientIP},
	}
	controller, ready, terminating, name, number := true, false, true, "api", int32(8443)
	es := &discovery.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "slice", Namespace: "back",
			Labels:          map[string]string{discovery.LabelManagedBy: "endpointslice-controller.k8s.io", discovery.LabelServiceName: "api"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Service", APIVersion: "v1", UID: "svc", Controller: &controller, Name: "api"}},
		},
		AddressType: discovery.AddressTypeIPv4, Ports: []discovery.EndpointPort{{Name: &name, Port: &number}},
		Endpoints: []discovery.Endpoint{
			{TargetRef: &core.ObjectReference{Namespace: "back", Name: "one", Kind: "Pod", UID: "one"}, Addresses: []string{"10.0.1.1", "10.0.1.11"}},
			{TargetRef: &core.ObjectReference{Namespace: "back", Name: "two", Kind: "Pod", UID: "two"}, Addresses: []string{"10.0.1.2"}, Conditions: discovery.EndpointConditions{Ready: &ready, Terminating: &terminating}},
		},
	}
	copySlice := es.DeepCopy()
	copySlice.Name = "second"
	c, s := fixture(t, svc, es, copySlice)
	if err := Compile(t.Context(), c, s, false); err != nil {
		t.Fatal(err)
	}
	if len(s.Services) != 1 || !slices.Equal(s.Services[0].Backends, []string{"10.0.1.1:8443"}) || s.Services[0].AffinityTimeout != 10800 {
		t.Fatal(s.Services)
	}
	// The draining endpoint is eligible after the ready identity disappears
	// even if the stale address remains in both slices.
	if err := c.Delete(t.Context(), &api.PodAttachment{ObjectMeta: metav1.ObjectMeta{Name: "one", Namespace: "back"}}); err != nil {
		t.Fatal(err)
	}
	if err := Compile(t.Context(), c, s, false); err != nil {
		t.Fatal(err)
	}
	if len(s.Services) != 1 || !slices.Equal(s.Services[0].Backends, []string{"10.0.1.2:8443"}) {
		t.Fatal(s.Services)
	}
	local := core.ServiceInternalTrafficPolicyLocal
	svc.Spec.InternalTrafficPolicy = &local
	if err := c.Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	if err := Compile(t.Context(), c, s, false); err != nil {
		t.Fatal(err)
	}
	if len(s.Services) != 0 || !slices.ContainsFunc(s.Policies, func(a model.ACL) bool {
		return a.BeforeLB && a.Action == "reject" && strings.Contains(a.Match, "10.96.0.80")
	}) {
		t.Fatal(s)
	}
	svc.Spec.InternalTrafficPolicy = nil
	if err := c.Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	var subnet api.Subnet
	if err := c.Get(t.Context(), client.ObjectKey{Name: "db"}, &subnet); err != nil {
		t.Fatal(err)
	}
	subnet.Spec.ServiceScope = "Subnet"
	if err := c.Update(t.Context(), &subnet); err != nil {
		t.Fatal(err)
	}
	if err := Compile(t.Context(), c, s, false); err != nil {
		t.Fatal(err)
	}
	if len(s.Services) != 0 {
		t.Fatal("backend subnet must be able to restrict visibility", s.Services)
	}
}

func TestDualStackService(t *testing.T) {
	name, port, owner := "http", int32(8080), true
	svc := &core.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "dual", Namespace: "back", UID: "dual"},
		Spec:       core.ServiceSpec{ClusterIPs: []string{"10.96.0.80", "fd00::80"}, Ports: []core.ServicePort{{Name: name, Port: 80}}},
	}
	slice := &discovery.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ipv6", Namespace: "back",
			Labels:          map[string]string{discovery.LabelServiceName: "dual", discovery.LabelManagedBy: "endpointslice-controller.k8s.io"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", UID: "dual", Name: "dual", Controller: &owner}},
		},
		AddressType: discovery.AddressTypeIPv6,
		Ports:       []discovery.EndpointPort{{Name: &name, Port: &port}},
		Endpoints:   []discovery.Endpoint{{TargetRef: &core.ObjectReference{Kind: "Pod", UID: "one", Namespace: "back", Name: "one"}, Addresses: []string{"fd10::1"}}},
	}
	c, s := fixture(t, svc, slice)
	for key, address := range map[client.ObjectKey]string{
		{Namespace: "front", Name: "client"}: "fd10::2",
		{Namespace: "back", Name: "one"}:     "fd10::1",
	} {
		var attachment api.PodAttachment
		if err := c.Get(t.Context(), key, &attachment); err != nil {
			t.Fatal(err)
		}
		attachment.Status.Addresses = append(attachment.Status.Addresses, api.PodAttachmentStatusAddresses{Address: address, Primary: true})
		if err := c.Update(t.Context(), &attachment); err != nil {
			t.Fatal(err)
		}
	}
	if err := Compile(t.Context(), c, s, false); err != nil {
		t.Fatal(err)
	}
	if len(s.Services) != 1 || s.Services[0].Address != "[fd00::80]:80" || !slices.Equal(s.Services[0].Backends, []string{"[fd10::1]:8080"}) {
		t.Fatal(s.Services)
	}
	if !slices.ContainsFunc(s.Policies, func(a model.ACL) bool { return a.BeforeLB && strings.Contains(a.Match, "ip4.dst == 10.96.0.80") }) {
		t.Fatal(s.Policies)
	}
}

func TestBootstrapAPIService(t *testing.T) {
	svc := &core.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes", UID: "svc"},
		Spec:       core.ServiceSpec{ClusterIPs: []string{"10.96.0.1"}, Ports: []core.ServicePort{{Name: "https", Port: 443}}},
	}
	c, s := fixture(t, svc)
	var network api.Network
	if err := c.Get(t.Context(), client.ObjectKey{Name: "blue"}, &network); err != nil {
		t.Fatal(err)
	}
	network.Spec.HostRouting.Mode = "Main"
	if err := c.Update(t.Context(), &network); err != nil {
		t.Fatal(err)
	}
	server := netip.MustParseAddrPort("192.0.2.240:17443")
	s.APIServer = server
	seg := &s.Segments[0]
	seg.Spec.Type, seg.HostName, seg.Table = "L3", "kh0", 254
	seg.Hosts = []netip.Addr{netip.MustParseAddr("10.0.0.2")}
	check := func(allowed bool) {
		t.Helper()
		if err := Compile(t.Context(), c, s, false); err != nil {
			t.Fatal(err)
		}
		if allowed {
			if len(s.Services) != 1 || !s.Services[0].APIServer || s.Services[0].Address != "10.96.0.1:443" ||
				!slices.Equal(s.Services[0].Backends, []string{server.String()}) {
				t.Fatal(s.Services)
			}
		} else if len(s.Services) != 0 || !slices.ContainsFunc(s.Policies, func(a model.ACL) bool {
			return a.BeforeLB && a.Action == "reject" && strings.Contains(a.Match, "10.96.0.1")
		}) {
			t.Fatal("must reject unavailable API VIP", s.Services, s.Policies)
		}
	}
	check(true)
	seg.VRF = "tenant"
	check(false)
	seg.VRF = ""
	s.APIServer = netip.MustParseAddrPort("[2001:db8::1]:6443")
	check(false)
	s.APIServer = server
	network.Spec.ServiceScope = "Disabled"
	if err := c.Update(t.Context(), &network); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestDisabledSubnetsRejectLocalService(t *testing.T) {
	for _, disabled := range []string{"network", "subnet"} {
		t.Run(disabled, func(t *testing.T) {
			n := api.Network{ObjectMeta: metav1.ObjectMeta{Name: "blue", UID: "blue"}}
			subnet := api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "app", UID: "app"}, Spec: api.SubnetSpec{NetworkRef: "blue", Type: "L3"}}
			if disabled == "network" {
				n.Spec.ServiceScope = "Disabled"
			} else {
				subnet.Spec.ServiceScope = "Disabled"
			}
			inv := inventory{networks: api.NetworkList{Items: []api.Network{n}}, subnets: api.SubnetList{Items: []api.Subnet{subnet}}}
			if _, found := inv.indexServices().scopes["app"]; found {
				t.Fatal("disabled subnet remains a Service client/backend")
			}
		})
	}
}
