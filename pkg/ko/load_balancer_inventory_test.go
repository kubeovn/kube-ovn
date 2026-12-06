package ko

import (
	"context"
	"encoding/json/v2"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func TestDiagnoseLoadBalancers(t *testing.T) {
	service := &corev1.Service{
		Name: "web", Namespace: "default", UID: "web-uid",
		Annotations: map[string]string{annotationPrefix + "vpc": "blue"},
		Spec: corev1.ServiceSpec{
			ClusterIP: "10.96.0.10", Ports: []corev1.ServicePort{{Port: 80, Protocol: corev1.ProtocolTCP}},
		},
	}
	leader := readyPod("nb", "worker", "ovn-central", map[string]string{"ovn-nb-leader": "true"})
	app, executor, out, _ := testApplication(t, service, leader)
	client, err := app.newClient()
	require.NoError(t, err)
	rule := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubeovn.io/v1", "kind": "SwitchLBRule", "metadata": map[string]any{"name": "rule", "uid": "rule-uid"},
	}}
	vpc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubeovn.io/v1", "kind": "Vpc", "metadata": map[string]any{"name": "blue"},
		"status": map[string]any{"tcpLoadBalancer": "custom-tcp"},
	}}
	listKinds := make(map[schema.GroupVersionResource]string)
	for resource, kind := range map[string]string{
		"vpcs": "VpcList", "switch-lb-rules": "SwitchLBRuleList", "router-lb-rules": "RouterLBRuleList", "ovn-dnat-rules": "OvnDnatRuleList",
	} {
		listKinds[schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: resource}] = kind
	}
	dynamic := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
	require.NoError(t, dynamic.Tracker().Add(vpc))
	require.NoError(t, dynamic.Tracker().Create(schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "switch-lb-rules"}, rule, ""))
	client.Dynamic = dynamic
	responses := map[string]string{
		"Load_Balancer": `{"headings":["_uuid","name","protocol","vips","ip_port_mappings","external_ids","options"],"data":[
			[["uuid","lb-rule"],"switchlbrule:default/rule:tcp:external","tcp",["map",[]],["map",[]],["map",[["vendor","kube-ovn"],["kube-ovn.io/lb-owner-kind","switchlbrule"],["kube-ovn.io/lb-owner-namespace","default"],["kube-ovn.io/lb-owner-name","rule"],["kube-ovn.io/lb-owner-uid","rule-uid"]]],["map",[]]],
			[["uuid","lb-legacy"],"custom-tcp",["set",[]],["map",[["10.96.0.10:80","10.0.0.2:8080"],["10.96.0.11:80","10.0.0.3:8080"]]],["map",[]],["map",[]],["map",[]]]]}`,
		"Load_Balancer_Group": `{"headings":["_uuid","name","load_balancer"],"data":[[["uuid","group"],"service-group",["uuid","lb-legacy"]]]}`,
		"Logical_Switch":      `{"headings":["name","load_balancer","load_balancer_group"],"data":[["blue-switch",["uuid","lb-legacy"],["uuid","group"]]]}`,
		"Logical_Router":      `{"headings":["name","load_balancer","load_balancer_group"],"data":[["blue",["set",[["uuid","lb-rule"]]],["set",[]]]]}`,
	}
	executor.run = func(_ context.Context, target Target, argv []string, streams Streams) error {
		require.Equal(t, "nb", target.Pod)
		require.Len(t, argv, 5)
		require.Equal(t, []string{"ovn-nbctl", "--format=json"}, argv[:2])
		require.Equal(t, "find", argv[3])
		result, found := responses[argv[4]]
		require.True(t, found, argv)
		_, err := io.WriteString(streams.Out, result)
		return err
	}
	require.NoError(t, app.Execute(t.Context(), []string{"diagnose", "load-balancers"}))
	var inventory []loadBalancerInventory
	require.NoError(t, json.Unmarshal(out.Bytes(), &inventory))
	require.Len(t, inventory, 2)
	legacy := inventory[0]
	require.True(t, legacy.LegacyShared)
	require.False(t, legacy.Ambiguous)
	require.False(t, legacy.Orphan)
	require.Equal(t, []string{"Load_Balancer_Group:service-group", "Logical_Switch:blue-switch"}, legacy.Attachments)
	require.Equal(t, "10.0.0.2:8080", legacy.VIPs["10.96.0.10:80"])
	require.Empty(t, legacy.Owners)
	require.Equal(t, []loadBalancerOwner{{Kind: lbOwnerService, Namespace: "default", Name: "web", UID: "web-uid"}},
		legacy.VIPOwnership["10.96.0.10:80"].Candidates)
	require.True(t, legacy.VIPOwnership["10.96.0.11:80"].Orphan)
	require.Equal(t, []loadBalancerOwner{{Kind: "switchlbrule", Name: "rule", UID: "rule-uid"}}, inventory[1].Owners)
	require.Equal(t, []string{"Logical_Router:blue"}, inventory[1].Attachments)
	require.Len(t, executor.calls, 4)
}

func TestLegacyLoadBalancerVIPCandidates(t *testing.T) {
	objects := &loadBalancerObjects{
		owners: set.Of[loadBalancerOwner](), serviceVIP: make(map[serviceVIP][]serviceVIPOwner), defaultVPC: "red",
	}
	for _, entry := range []struct {
		name, vpc string
		port      int32
		protocol  corev1.Protocol
	}{
		{"web", "blue", 80, corev1.ProtocolTCP},
		{"alternate", "blue", 80, corev1.ProtocolTCP},
		{"other-port", "blue", 81, corev1.ProtocolTCP},
		{"other-protocol", "blue", 80, corev1.ProtocolUDP},
		{"other-vpc", "red", 80, corev1.ProtocolTCP},
	} {
		objects.indexService(&corev1.Service{
			Name: entry.name, Namespace: "default", UID: "uid",
			Annotations: map[string]string{annotationPrefix + "logical_router": entry.vpc},
			Spec: corev1.ServiceSpec{
				ClusterIP: "2001:db8::10", ExternalIPs: []string{"2001:db8::11"},
				Ports: []corev1.ServicePort{{Port: entry.port, Protocol: entry.protocol}},
			},
		})
	}
	lb := &loadBalancerInventory{Name: "vpc-blue-tcp-load", Protocol: "tcp", VIPs: map[string]string{
		"[2001:0db8::10]:80": "", "[2001:db8::10]:81": "", "[2001:db8::10]:82": "", "[2001:db8::11]:80": "",
	}}
	objects.correlate(lb)
	require.True(t, lb.LegacyShared)
	require.True(t, lb.Ambiguous)
	require.False(t, lb.Orphan)
	owners := lb.VIPOwnership["[2001:0db8::10]:80"].Candidates
	require.Len(t, owners, 2)
	require.Equal(t, "alternate", owners[0].Name)
	require.Equal(t, "web", owners[1].Name)
	require.False(t, lb.VIPOwnership["[2001:db8::10]:81"].Ambiguous)
	require.True(t, lb.VIPOwnership["[2001:db8::10]:82"].Orphan)
	require.True(t, lb.VIPOwnership["[2001:db8::11]:80"].Orphan)
	objects.indexService(&corev1.Service{
		Name: "missing-uid", Namespace: "default",
		Spec: corev1.ServiceSpec{ClusterIP: "2001:db8::10", Ports: []corev1.ServicePort{{Port: 80}}},
	})
	objects.correlate(lb)
	require.NotContains(t, lb.VIPOwnership["[2001:0db8::10]:80"].Candidates,
		loadBalancerOwner{Name: "missing-uid"})
}

func TestSwitchRuleVIPCandidatesSplitDualStackAnnotation(t *testing.T) {
	objects := &loadBalancerObjects{
		owners: set.Of[loadBalancerOwner](), serviceVIP: make(map[serviceVIP][]serviceVIPOwner),
		defaultVPC: "ovn-cluster",
	}
	objects.indexService(&corev1.Service{
		Name: "switch-service", Namespace: "default", UID: "service-uid",
		Annotations: map[string]string{annotationPrefix + "switch_lb_vip": "10.0.0.10,fd00::10"},
		Spec:        corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	})
	lb := &loadBalancerInventory{Name: "cluster-tcp-loadbalancer", Protocol: "tcp", VIPs: map[string]string{
		"10.0.0.10:80": "", "[fd00::10]:80": "",
	}}
	objects.correlate(lb)
	require.False(t, lb.VIPOwnership["10.0.0.10:80"].Orphan)
	require.False(t, lb.VIPOwnership["[fd00::10]:80"].Orphan)
	require.Equal(t, "switch-service", lb.VIPOwnership["[fd00::10]:80"].Candidates[0].Name)
}

func TestLoadBalancerStoredOwner(t *testing.T) {
	objects := &loadBalancerObjects{owners: set.Of(
		loadBalancerOwner{Kind: lbOwnerDnat, Name: "dnat", UID: "current"},
		loadBalancerOwner{Kind: "routerlbrule", Name: "router-rule", UID: "router-uid"},
	)}
	for _, tc := range []struct {
		name, kind, owner, ns, uid string
		invalid, orphan, matched   bool
	}{
		{name: "same UID", kind: lbOwnerDnat, owner: "dnat", uid: "current", matched: true},
		{name: "recreated", kind: lbOwnerDnat, owner: "dnat", uid: "old", orphan: true},
		{name: "missing UID", kind: lbOwnerDnat, owner: "dnat", invalid: true},
		{name: "unknown kind", kind: "unknown", owner: "dnat", uid: "current", invalid: true},
		{name: "router rule", kind: "routerlbrule", owner: "router-rule", ns: "default", uid: "router-uid", matched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lb := &loadBalancerInventory{ExternalIDs: map[string]string{
				lbOwnerKindKey: tc.kind, lbOwnerNameKey: tc.owner, lbOwnerUIDKey: tc.uid, lbOwnerNamespaceKey: tc.ns,
			}}
			objects.correlate(lb)
			require.Equal(t, tc.invalid, lb.InvalidOwner)
			require.Equal(t, tc.orphan, lb.Orphan)
			require.Equal(t, tc.matched, len(lb.Owners) == 1)
		})
	}
	objects.defaultVPC = "ovn-cluster"
	legacy := &loadBalancerInventory{Name: "cluster-tcp-loadbalancer"}
	objects.correlate(legacy)
	require.True(t, legacy.LegacyShared)
	require.True(t, legacy.Orphan)

	foreign := &loadBalancerInventory{Name: "vpc-blue-tcp-load", ExternalIDs: map[string]string{"vendor": "external"}}
	objects.correlate(foreign)
	require.False(t, foreign.LegacyShared)
	require.False(t, foreign.Orphan)
}
