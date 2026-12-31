package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	metallbv1beta1 "go.universe.tf/metallb/api/v1beta1"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnsb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type serviceLBTransactionClient struct {
	*table.Client
	transactions [][]ovsdb.Operation
	fail         bool
}

func (c *serviceLBTransactionClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transactions = append(c.transactions, slices.Clone(ops))
	if c.fail {
		ops = append(slices.Clone(ops), ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: ovnnb.LoadBalancerTable, Timeout: new(0), Until: "==", Columns: []string{"name"},
			Where: []ovsdb.Condition{ovsdb.NewCondition("name", ovsdb.ConditionEqual, "missing-lb-to-reject-transaction")},
			Rows:  []ovsdb.Row{{"name": "missing-lb-to-reject-transaction"}},
		})
	}
	return c.TransactResults(ctx, ops...)
}

func serviceLBReconcileFixture(t *testing.T, serviceType corev1.ServiceType, template bool) (*Controller, *ovs.OVNNbClient, *corev1.Service, []*discoveryv1.EndpointSlice) {
	t.Helper()
	svc := &corev1.Service{
		Namespace: "default", Name: "multi-protocol", UID: "service-uid",
		Annotations: map[string]string{util.LogicalRouterAnnotation: "vpc", util.VpcAnnotation: "vpc", util.LogicalSwitchAnnotation: "subnet"},
		Spec: corev1.ServiceSpec{
			Type: serviceType, ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10", "fd00::10"},
			Ports: []corev1.ServicePort{
				{Name: "web", Protocol: corev1.ProtocolTCP, Port: 80},
				{Name: "web2", Protocol: corev1.ProtocolTCP, Port: 81},
				{Name: "dns", Protocol: corev1.ProtocolUDP, Port: 53},
			},
		},
	}
	if serviceType == corev1.ServiceTypeLoadBalancer {
		svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "172.19.0.100"}}
	}
	if template && serviceType == corev1.ServiceTypeClusterIP {
		svc.Spec.TrafficDistribution = new(corev1.ServiceTrafficDistributionPreferSameNode)
	}
	if template && serviceType == corev1.ServiceTypeLoadBalancer {
		svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyTypeLocal
	}
	subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", Provider: util.OvnProvider}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{svc}, Subnets: []*kubeovnv1.Subnet{subnet}, Vpcs: []*kubeovnv1.Vpc{{Name: "vpc"}},
		Nodes: []*corev1.Node{{Name: "node"}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.svcKeyMutex = keymutex.NewHashed(0)
	ctrl.config.EnableOvnLB = true
	ctrl.config.ClusterRouter = "vpc"
	if template {
		chassises := []ovnsb.Chassis{{Name: "chassis", Hostname: "node"}}
		fc.mockOvnSbClient.EXPECT().ListChassis().Return(&chassises, nil).AnyTimes()
		ctrl.serviceL2StatusIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{serviceL2StatusServiceIndex: indexServiceL2StatusByService})
		ctrl.serviceL2StatusSynced = func() bool { return true }
		ctrl.serviceL2StatusStarted = true
		require.NoError(t, ctrl.serviceL2StatusIndexer.Add(&metallbv1beta1.ServiceL2Status{
			Name: "announcer", Namespace: "metallb-system",
			Status: metallbv1beta1.MetalLBServiceL2Status{Node: "node", ServiceNamespace: svc.Namespace, ServiceName: svc.Name},
		}))
	}
	nbClient := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nbClient
	require.NoError(t, nbClient.CreateBareLogicalSwitch("subnet"))
	require.NoError(t, nbClient.CreateLogicalRouter("vpc"))
	var ports []discoveryv1.EndpointPort
	for _, port := range svc.Spec.Ports {
		ports = append(ports, discoveryv1.EndpointPort{Name: new(port.Name), Protocol: new(port.Protocol), Port: new(port.Port + 8000)})
	}
	endpoints := []*discoveryv1.EndpointSlice{
		{AddressType: discoveryv1.AddressTypeIPv4, Ports: ports, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.2"}, NodeName: new("node")}}},
		{AddressType: discoveryv1.AddressTypeIPv6, Ports: ports, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"fd00::2"}, NodeName: new("node")}}},
	}
	return ctrl, nbClient, svc, endpoints
}

func routerLBRuleHealthCheckReconcileFixture(t *testing.T, vips string) (*Controller, *ovs.OVNNbClient, *corev1.Service, []*discoveryv1.EndpointSlice) {
	t.Helper()
	return ruleHealthCheckReconcileFixture(t, routerLBRuleLBOwnerKind, vips)
}

func ruleHealthCheckReconcileFixture(t *testing.T, kind, vips string) (*Controller, *ovs.OVNNbClient, *corev1.Service, []*discoveryv1.EndpointSlice) {
	t.Helper()

	rule, name, annotation := "rlr1", generateRlrSvcName("rlr1"), util.RouterLBRuleVipsAnnotation
	if kind == switchLBRuleLBOwnerKind {
		rule, name, annotation = "slr1", generateSvcName("slr1"), util.SwitchLBRuleVipsAnnotation
	}
	svc := &corev1.Service{
		Namespace: "default",
		Name:      name,
		UID:       "service-uid",
		Annotations: map[string]string{
			util.LogicalRouterAnnotation: "vpc",
			util.VpcAnnotation:           "vpc",
			util.LogicalSwitchAnnotation: "subnet",
			annotation:                   vips,
			util.ServiceHealthCheck:      "true",
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: corev1.ClusterIPNone,
			Ports: []corev1.ServicePort{{
				Name:     "web",
				Protocol: corev1.ProtocolTCP,
				Port:     80,
			}},
			Selector: map[string]string{"app": "backend"},
		},
	}
	setServiceScopedLBOwner(svc, kind, rule, rule+"-uid")

	hasIPv4, hasIPv6 := false, false
	for vip := range strings.SplitSeq(vips, ",") {
		switch util.CheckProtocol(strings.TrimSpace(vip)) {
		case kubeovnv1.ProtocolIPv4:
			hasIPv4 = true
		case kubeovnv1.ProtocolIPv6:
			hasIPv6 = true
		}
	}
	addresses := make([]string, 0, 2)
	if hasIPv4 {
		addresses = append(addresses, "10.0.0.2")
	}
	if hasIPv6 {
		addresses = append(addresses, "fd00::2")
	}
	pod := &corev1.Pod{
		Namespace: "default",
		Name:      "backend",
		Labels:    map[string]string{"app": "backend"},
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation: "subnet",
			util.LogicalRouterAnnotation: "vpc",
			util.IPAddressAnnotation:     strings.Join(addresses, ","),
		},
	}
	subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", Provider: util.OvnProvider}}
	healthCheckVIP := &kubeovnv1.Vip{
		Name:   "subnet",
		Spec:   kubeovnv1.VipSpec{Subnet: "subnet"},
		Status: kubeovnv1.VipStatus{},
	}
	if hasIPv4 {
		healthCheckVIP.Status.V4ip = "10.0.0.254"
	}
	if hasIPv6 {
		healthCheckVIP.Status.V6ip = "fd00::254"
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{svc},
		Pods:     []*corev1.Pod{pod},
		Subnets:  []*kubeovnv1.Subnet{subnet},
		Vips:     []*kubeovnv1.Vip{healthCheckVIP},
		Vpcs:     []*kubeovnv1.Vpc{{Name: "vpc"}},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	ctrl.config.EnableOvnLB = true
	ctrl.config.ClusterRouter = "vpc"
	nbClient := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nbClient
	require.NoError(t, nbClient.CreateBareLogicalSwitch("subnet"))
	require.NoError(t, nbClient.CreateLogicalRouter("vpc"))

	endpoints := ruleHealthCheckEndpointSlices(pod.Name, hasIPv4, hasIPv6)
	portNameForOVN := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	require.NoError(t, nbClient.CreateBareLogicalSwitchPort("subnet", portNameForOVN, strings.Join(addresses, ","), "00:00:00:00:00:02"))
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	return ctrl, nbClient, svc, endpoints
}

func ruleHealthCheckEndpointSlices(podName string, hasIPv4, hasIPv6 bool) []*discoveryv1.EndpointSlice {
	targetRef := &corev1.ObjectReference{Kind: util.KindPod, Namespace: "default", Name: podName}
	portName := "web"
	protocol := corev1.ProtocolTCP
	port := int32(8080)
	endpoints := make([]*discoveryv1.EndpointSlice, 0, 2)
	if hasIPv4 {
		endpoints = append(endpoints, &discoveryv1.EndpointSlice{
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Name: &portName, Protocol: &protocol, Port: &port}},
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.2"}, TargetRef: targetRef}},
		})
	}
	if hasIPv6 {
		endpoints = append(endpoints, &discoveryv1.EndpointSlice{
			AddressType: discoveryv1.AddressTypeIPv6,
			Ports:       []discoveryv1.EndpointPort{{Name: &portName, Protocol: &protocol, Port: &port}},
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"fd00::2"}, TargetRef: targetRef}},
		})
	}
	return endpoints
}

func TestRouterLBRuleHealthCheckReconcileUsesIPv6SourceBrackets(t *testing.T) {
	for _, tc := range []struct {
		name string
		vips string
	}{
		{name: "IPv6-only", vips: "fd00::100"},
		{name: "dual-stack", vips: "192.0.2.100,fd00::100"},
		{name: "dual-stack reversed", vips: "fd00::100,192.0.2.100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, nbClient, svc, _ := routerLBRuleHealthCheckReconcileFixture(t, tc.vips)
			lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			lspName := ovs.PodNameToPortName("backend", "default", util.OvnProvider)
			wantVIPs := map[string]string{"[fd00::100]:80": "[fd00::2]:8080"}
			wantMappings := map[string]string{"[fd00::2]": lspName + ":[fd00::254]"}
			wantHealthCheckVIPs := []string{"[fd00::100]:80"}
			if strings.Contains(tc.name, "dual-stack") {
				wantVIPs["192.0.2.100:80"] = "10.0.0.2:8080"
				wantMappings["10.0.0.2"] = lspName + ":10.0.0.254"
				wantHealthCheckVIPs = append(wantHealthCheckVIPs, "192.0.2.100:80")
			}
			require.Equal(t, wantVIPs, lb.Vips)
			require.Equal(t, wantMappings, lb.IPPortMappings)

			healthChecks, err := nbClient.ListLoadBalancerHealthChecks(nil)
			require.NoError(t, err)
			require.Len(t, healthChecks, len(wantHealthCheckVIPs))
			healthCheckUUIDs := make([]string, 0, len(healthChecks))
			healthCheckVIPs := make([]string, 0, len(healthChecks))
			healthChecksByVIP := make(map[string]string, len(healthChecks))
			for _, healthCheck := range healthChecks {
				healthCheckUUIDs = append(healthCheckUUIDs, healthCheck.UUID)
				healthCheckVIPs = append(healthCheckVIPs, healthCheck.Vip)
				healthChecksByVIP[healthCheck.Vip] = healthCheck.UUID
			}
			require.ElementsMatch(t, lb.HealthCheck, healthCheckUUIDs)
			require.ElementsMatch(t, wantHealthCheckVIPs, healthCheckVIPs)
			for _, vip := range wantHealthCheckVIPs {
				require.Contains(t, lb.HealthCheck, healthChecksByVIP[vip])
			}
		})
	}
}

func TestRouterLBRuleHealthCheckReconcileDisablesAndPrunesFamilyMappings(t *testing.T) {
	ctrl, nbClient, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, "192.0.2.100,fd00::100")
	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)

	svc.Annotations[util.ServiceHealthCheck] = "false"
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"192.0.2.100:80": "10.0.0.2:8080",
		"[fd00::100]:80": "[fd00::2]:8080",
	}, lb.Vips)
	require.Empty(t, lb.HealthCheck)
	require.Empty(t, lb.IPPortMappings)
	healthChecks, err := nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Empty(t, healthChecks)

	svc.Annotations[util.ServiceHealthCheck] = "true"
	endpoints[0].Endpoints[0].TargetRef = nil
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"192.0.2.100:80": "10.0.0.2:8080",
		"[fd00::100]:80": "[fd00::2]:8080",
	}, lb.Vips)
	require.Equal(t, map[string]string{"[fd00::2]": "backend.default:[fd00::254]"}, lb.IPPortMappings)
	require.Len(t, lb.HealthCheck, 1)
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, "[fd00::100]:80", healthChecks[0].Vip)
	require.Equal(t, lb.HealthCheck[0], healthChecks[0].UUID)
}

func TestRuleServiceLoadBalancerCTFlushOffline(t *testing.T) {
	for _, kind := range []string{switchLBRuleLBOwnerKind, routerLBRuleLBOwnerKind} {
		t.Run(kind, func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := ruleHealthCheckReconcileFixture(t, kind, "10.96.0.20")
			lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
			assertCTFlushOffline := func(want bool) {
				t.Helper()
				lb, err := nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)
				require.Equal(t, want, len(lb.HealthCheck) != 0, "health checks: %v", lb.HealthCheck)
				if want {
					require.Equal(t, "true", lb.Options[serviceLBCTFlushOfflineOption])
				} else {
					require.NotContains(t, lb.Options, serviceLBCTFlushOfflineOption)
				}
				require.NotContains(t, lb.Options, "ct_flush")
			}
			assertCTFlushOffline(true)

			svc.Annotations[util.ServiceHealthCheck] = "false"
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			assertCTFlushOffline(false)

			svc.Annotations[util.ServiceHealthCheck] = "true"
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			assertCTFlushOffline(true)

			// A load balancer created before the option existed gets it on
			// the next reconciliation.
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			delete(lb.Options, serviceLBCTFlushOfflineOption)
			require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.Options))
			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.NotContains(t, lb.Options, serviceLBCTFlushOfflineOption)
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			assertCTFlushOffline(true)
		})
	}
}

func TestServiceLoadBalancersNeverSetCTFlushOffline(t *testing.T) {
	for _, serviceType := range []corev1.ServiceType{corev1.ServiceTypeClusterIP, corev1.ServiceTypeLoadBalancer} {
		t.Run(string(serviceType), func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, serviceType, false)
			svc.Annotations[util.ServiceHealthCheck] = "true"
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			lbs, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.NotEmpty(t, lbs)
			for _, lb := range lbs {
				require.NotContains(t, lb.Options, serviceLBCTFlushOfflineOption, lb.Name)
			}
		})
	}
}

func TestServiceLoadBalancersReconcileAtomically(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serviceType corev1.ServiceType
		template    bool
	}{
		{"ClusterIP", corev1.ServiceTypeClusterIP, false},
		{"NodePort", corev1.ServiceTypeNodePort, false},
		{"LoadBalancer", corev1.ServiceTypeLoadBalancer, false},
		{"traffic distribution", corev1.ServiceTypeClusterIP, true},
		{"external local template", corev1.ServiceTypeLoadBalancer, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, tc.serviceType, tc.template)
			recorder := &serviceLBTransactionClient{Client: nbClient.Client}
			nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			require.Len(t, recorder.transactions, 1, "all protocols, address families, VIPs and attachments must be committed together")
			lbs, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(lbs), 2)
			templateRevisions := make(map[string]string)
			for _, lb := range lbs {
				if tc.serviceType == corev1.ServiceTypeLoadBalancer && lb.Name == serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv6") ||
					tc.serviceType == corev1.ServiceTypeLoadBalancer && lb.Name == serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolUDP, serviceLBExternalTraffic, "ipv6") {
					// No IPv6 external ingress was allocated, so this family has no VIP.
					require.Empty(t, lb.Vips)
					continue
				}
				require.NotEmpty(t, lb.Vips)
				isTemplate := tc.template && (tc.serviceType == corev1.ServiceTypeClusterIP ||
					lb.ExternalIDs[serviceLBScopeExternalID] == "logical-switch/external")
				if isTemplate {
					require.Equal(t, "true", lb.Options["ct_flush"], lb.Name)
					templateRevisions[lb.Name] = lb.Options[serviceLBTemplateRevisionOption]
					require.NotEmpty(t, templateRevisions[lb.Name], lb.Name)
				} else {
					require.NotContains(t, lb.Options, "ct_flush", lb.Name)
					require.NotContains(t, lb.Options, serviceLBTemplateRevisionOption, lb.Name)
				}
			}
			if tc.template {
				updatedEndpoints := make([]*discoveryv1.EndpointSlice, 0, len(endpoints))
				for _, endpointSlice := range endpoints {
					updatedEndpoints = append(updatedEndpoints, endpointSlice.DeepCopy())
				}
				updatedEndpoints[0].Endpoints[0].Addresses[0] = "10.0.0.3"
				require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, updatedEndpoints))
				require.Len(t, recorder.transactions, 2, "a template backend change must update the load balancer revision")
				loadBalancerUpdate := slices.IndexFunc(recorder.transactions[1], func(op ovsdb.Operation) bool {
					return op.Op == ovsdb.OperationUpdate && op.Table == ovnnb.LoadBalancerTable
				})
				templateVariableUpdate := slices.IndexFunc(recorder.transactions[1], func(op ovsdb.Operation) bool {
					return op.Op == ovsdb.OperationUpdate && op.Table == ovnnb.ChassisTemplateVarTable
				})
				require.GreaterOrEqual(t, loadBalancerUpdate, 0, "template backend changes must update the load balancer row")
				require.GreaterOrEqual(t, templateVariableUpdate, 0, "template backend changes must update chassis variables")
				require.Less(t, loadBalancerUpdate, templateVariableUpdate, "load balancer update must precede template variable update")
				updated, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
				require.NoError(t, err)
				for _, lb := range updated {
					if revision := templateRevisions[lb.Name]; revision != "" {
						require.NotEqual(t, revision, lb.Options[serviceLBTemplateRevisionOption], lb.Name)
					}
				}
				endpoints = updatedEndpoints
			}
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			require.Len(t, recorder.transactions, func() int {
				if tc.template {
					return 2
				}
				return 1
			}(), "an unchanged Service must not produce another NB transaction")
		})
	}
}

func TestServiceLoadBalancerReconciliationPreservesAffinityFields(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serviceType corev1.ServiceType
		template    bool
		timeout     int32
	}{
		{"ClusterIP", corev1.ServiceTypeClusterIP, false, 0},
		{"NodePort", corev1.ServiceTypeNodePort, false, 0},
		{"LoadBalancer", corev1.ServiceTypeLoadBalancer, false, 0},
		{"traffic distribution", corev1.ServiceTypeClusterIP, true, 0},
		{"external local template", corev1.ServiceTypeLoadBalancer, true, 0},
		{"explicit TCP timeout", corev1.ServiceTypeClusterIP, false, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, tc.serviceType, tc.template)
			svc.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
			if tc.timeout != 0 {
				svc.Spec.SessionAffinityConfig = &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: new(tc.timeout)}}
			}
			recorder := &serviceLBTransactionClient{Client: nbClient.Client}
			nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			require.Len(t, recorder.transactions, 1)
			lbs, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.NotEmpty(t, lbs)
			for _, lb := range lbs {
				fields := []string{ovnnb.LoadBalancerSelectionFieldsIPSrc, ovnnb.LoadBalancerSelectionFieldsIpv6Src}
				switch {
				case strings.HasSuffix(lb.Name, ":ipv4"):
					fields = []string{ovnnb.LoadBalancerSelectionFieldsIPSrc}
				case strings.HasSuffix(lb.Name, ":ipv6"):
					fields = []string{ovnnb.LoadBalancerSelectionFieldsIpv6Src}
				}
				if tc.timeout != 0 && lb.Protocol != nil && *lb.Protocol == "tcp" {
					require.Empty(t, lb.SelectionFields, lb.Name)
				} else {
					require.ElementsMatch(t, fields, lb.SelectionFields, lb.Name)
				}
			}
			svc.Spec.SessionAffinity = corev1.ServiceAffinityNone
			svc.Spec.SessionAffinityConfig = nil
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			require.Len(t, recorder.transactions, 2)
			lbs, err = nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.NotEmpty(t, lbs)
			for _, lb := range lbs {
				require.Empty(t, lb.SelectionFields, lb.Name)
				require.NotContains(t, lb.Options, "affinity_timeout", lb.Name)
			}
		})
	}
}

func TestServiceLoadBalancerMigrationPreservesDnatBeforeOwnerBackfill(t *testing.T) {
	ctrl, nb, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	const vip = "10.96.0.10:80"
	ctrl.config.ClusterTCPLoadBalancer = "cluster-tcp-loadbalancer"
	ctrl.config.ClusterTCPSessionLoadBalancer = "cluster-tcp-session-loadbalancer"
	legacy := ctrl.GenVpcLoadBalancer("vpc")
	vpcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
	require.NoError(t, vpcs.Add(&kubeovnv1.Vpc{Name: "vpc", Status: kubeovnv1.VpcStatus{
		TCPLoadBalancer: legacy.TCPLoadBalancer, TCPSessionLoadBalancer: legacy.TCPSessLoadBalancer,
	}}))
	ctrl.vpcsLister = kubeovnlister.NewVpcLister(vpcs)
	dnats := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
	require.NoError(t, dnats.Add(&kubeovnv1.OvnDnatRule{
		Name: legacy.TCPLoadBalancer, UID: "dnat-owner",
		Status: kubeovnv1.OvnDnatRuleStatus{Ready: true, Vpc: "vpc", V4Ip: "10.96.0.10"},
	}))
	ctrl.ovnDnatRulesLister = kubeovnlister.NewOvnDnatRuleLister(dnats)
	require.NoError(t, nb.CreateLoadBalancer(legacy.TCPLoadBalancer, "tcp"))
	require.NoError(t, nb.LoadBalancerAddVip(legacy.TCPLoadBalancer, vip, "10.0.0.3:8080"))
	require.NoError(t, nb.LogicalRouterUpdateLoadBalancers("vpc", ovsdb.MutateOperationInsert, legacy.TCPLoadBalancer))
	require.NoError(t, nb.CreateLoadBalancer(legacy.TCPSessLoadBalancer, "tcp"))
	require.NoError(t, nb.LoadBalancerAddVip(legacy.TCPSessLoadBalancer, vip, "10.0.0.2:8080"))
	// Keep a second VIP so this test exercises migration independently of empty-row cleanup.
	require.NoError(t, nb.LoadBalancerAddVip(legacy.TCPSessLoadBalancer, "10.96.0.99:80", "10.0.0.9:8080"))

	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	dnatLB, err := nb.GetLoadBalancer(legacy.TCPLoadBalancer, false)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.3:8080", dnatLB.Vips[vip])
	legacyLB, err := nb.GetLoadBalancer(legacy.TCPSessLoadBalancer, false)
	require.NoError(t, err)
	require.NotContains(t, legacyLB.Vips, vip)
	scopedLB, err := nb.GetLoadBalancer(serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBInternalTraffic), false)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.2:8080", scopedLB.Vips[vip])
}

func TestDeleteServiceLoadBalancerStateCleansEmptyLegacyLoadBalancers(t *testing.T) {
	for _, kind := range []string{serviceLBOwnerKind, switchLBRuleLBOwnerKind, routerLBRuleLBOwnerKind} {
		t.Run(kind, func(t *testing.T) {
			ctrl, nbClient, svc, _ := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
			ctrl.config.ClusterTCPLoadBalancer = "vpc-tcp-load"
			ctrl.config.ClusterTCPSessionLoadBalancer = "vpc-tcp-sess-load"
			vpc, err := ctrl.vpcsLister.Get("vpc")
			require.NoError(t, err)
			vpc = vpc.DeepCopy()
			legacy := ctrl.GenVpcLoadBalancer("vpc")
			vpc.Status.TCPLoadBalancer = legacy.TCPLoadBalancer
			vpc.Status.TCPSessionLoadBalancer = legacy.TCPSessLoadBalancer
			_, err = ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().UpdateStatus(t.Context(), vpc, metav1.UpdateOptions{})
			require.NoError(t, err)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(vpc))
			ctrl.vpcsLister = kubeovnlister.NewVpcLister(indexer)
			require.NoError(t, nbClient.CreateLoadBalancer(legacy.TCPLoadBalancer, "tcp"))
			require.NoError(t, nbClient.CreateLoadBalancer(legacy.TCPSessLoadBalancer, "tcp"))
			require.NoError(t, nbClient.LoadBalancerAddVip(legacy.TCPLoadBalancer, "10.96.0.10:80", "10.0.0.2:8080"))
			require.NoError(t, nbClient.LoadBalancerAddVip(legacy.TCPSessLoadBalancer, "10.96.0.10:80", "10.0.0.2:8080"))
			require.NoError(t, nbClient.LoadBalancerAddVip(legacy.TCPSessLoadBalancer, "10.96.0.99:80", "10.0.0.9:8080"))

			if kind == serviceLBOwnerKind {
				require.NoError(t, ctrl.deleteServiceLoadBalancerState(&vpcService{Svc: svc, Vpc: "vpc"}, nil))
			} else {
				setServiceScopedLBOwner(svc, kind, "rule", "rule-uid")
				require.NoError(t, ctrl.deleteServiceScopedLoadBalancersWithLegacyVIPs(svc, "vpc", []string{"10.96.0.10:80"}))
			}
			lb, err := nbClient.GetLoadBalancer(legacy.TCPLoadBalancer, true)
			require.NoError(t, err)
			require.Nil(t, lb)
			session, err := nbClient.GetLoadBalancer(legacy.TCPSessLoadBalancer, false)
			require.NoError(t, err)
			require.Equal(t, map[string]string{"10.96.0.99:80": "10.0.0.9:8080"}, session.Vips)
			updated, err := ctrl.config.KubeOvnClient.KubeovnV1().Vpcs().Get(t.Context(), "vpc", metav1.GetOptions{})
			require.NoError(t, err)
			require.Empty(t, updated.Status.TCPLoadBalancer)
			require.Equal(t, legacy.TCPSessLoadBalancer, updated.Status.TCPSessionLoadBalancer)
		})
	}
}

func TestServiceLoadBalancerProtocolChangeRollsBack(t *testing.T) {
	ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeNodePort, false)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	before, err := nbClient.ListLoadBalancers(nil)
	require.NoError(t, err)
	updated := svc.DeepCopy()
	updated.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	updated.Spec.Ports[2] = corev1.ServicePort{Name: "sctp", Protocol: corev1.ProtocolSCTP, Port: 9000}
	newEndpoints := []*discoveryv1.EndpointSlice{endpoints[0].DeepCopy()}
	newEndpoints[0].Endpoints[0].Addresses = []string{"10.0.0.3"}
	newEndpoints[0].Ports[2] = discoveryv1.EndpointPort{Name: new("sctp"), Protocol: new(corev1.ProtocolSCTP), Port: new(int32(9000))}
	recorder := &serviceLBTransactionClient{Client: nbClient.Client, fail: true}
	nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
	require.Error(t, ctrl.reconcileServiceEndpointSlices(updated, newEndpoints))
	require.Len(t, recorder.transactions, 1)
	after, err := nbClient.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.ElementsMatch(t, before, after, "TCP update, SCTP creation and UDP deletion must all roll back")
	recorder.fail = false
	recorder.transactions = nil
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(updated, newEndpoints))
	require.Len(t, recorder.transactions, 1)
	udp, err := nbClient.GetLoadBalancer(serviceScopedLBName(svc, corev1.ProtocolUDP), true)
	require.NoError(t, err)
	require.Nil(t, udp)
	tcp, err := nbClient.GetLoadBalancer(serviceScopedLBName(svc, corev1.ProtocolTCP), false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"10.96.0.10:80": "10.0.0.3:8080", "10.96.0.10:81": "10.0.0.3:8081", "[fd00::10]:80": "", "[fd00::10]:81": "",
	}, tcp.Vips)
	require.Equal(t, "10800", tcp.Options["affinity_timeout"])
	sctp, err := nbClient.GetLoadBalancer(serviceScopedLBName(svc, corev1.ProtocolSCTP), false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"10.96.0.10:9000": "10.0.0.3:9000", "[fd00::10]:9000": ""}, sctp.Vips)
	recorder.transactions = nil
	require.NoError(t, ctrl.handleDeleteService(&vpcService{Svc: svc, Vpc: "vpc"}))
	require.Len(t, recorder.transactions, 1, "Service deletion must delete all protocol LBs together")
	remaining, err := nbClient.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestServiceLoadBalancerTemplateTransitionIsAtomic(t *testing.T) {
	for _, serviceType := range []corev1.ServiceType{corev1.ServiceTypeClusterIP, corev1.ServiceTypeLoadBalancer} {
		t.Run(string(serviceType), func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, serviceType, true)
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			before, err := nbClient.ListLoadBalancers(nil)
			require.NoError(t, err)
			updated := svc.DeepCopy()
			updated.Spec.TrafficDistribution = nil
			updated.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyTypeCluster
			recorder := &serviceLBTransactionClient{Client: nbClient.Client, fail: true}
			nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
			require.Error(t, ctrl.reconcileServiceEndpointSlices(updated, endpoints))
			require.Len(t, recorder.transactions, 1)
			after, err := nbClient.ListLoadBalancers(nil)
			require.NoError(t, err)
			require.ElementsMatch(t, before, after)
			recorder.fail = false
			recorder.transactions = nil
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(updated, endpoints))
			require.Len(t, recorder.transactions, 1, "template cleanup and literal VIP installation must share a transaction")
			lbs, err := nbClient.ListLoadBalancers(nil)
			require.NoError(t, err)
			for _, lb := range lbs {
				require.Equal(t, "false", lb.Options["template"])
				require.NotContains(t, lb.Options, "ct_flush", lb.Name)
			}
			var variables []ovnnb.ChassisTemplateVar
			require.NoError(t, nbClient.WhereCache(func(*ovnnb.ChassisTemplateVar) bool { return true }).List(t.Context(), &variables))
			for _, row := range variables {
				require.Empty(t, row.Variables)
			}
		})
	}
}

func TestServiceLoadBalancerEmptyEndpointsIsAtomic(t *testing.T) {
	ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	recorder := &serviceLBTransactionClient{Client: nbClient.Client}
	nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, nil))
	require.Len(t, recorder.transactions, 1)
	lbs, err := nbClient.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Len(t, lbs, 2)
	for _, lb := range lbs {
		require.Equal(t, "true", lb.Options["reject"])
		require.NotEmpty(t, lb.Vips)
		for _, backends := range lb.Vips {
			require.Empty(t, backends)
		}
		require.Empty(t, lb.IPPortMappings)
		require.Empty(t, lb.HealthCheck)
	}
}

func TestServiceLoadBalancerEmptyBackendLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serviceType corev1.ServiceType
		template    bool
		affinity    corev1.ServiceAffinity
	}{
		{"ClusterIP", corev1.ServiceTypeClusterIP, false, corev1.ServiceAffinityNone},
		{"session affinity", corev1.ServiceTypeClusterIP, false, corev1.ServiceAffinityClientIP},
		{"traffic distribution", corev1.ServiceTypeClusterIP, true, corev1.ServiceAffinityNone},
		{"NodePort ClusterIP", corev1.ServiceTypeNodePort, false, corev1.ServiceAffinityNone},
		{"LoadBalancer ClusterIP", corev1.ServiceTypeLoadBalancer, false, corev1.ServiceAffinityNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, tc.serviceType, tc.template)
			svc.Spec.SessionAffinity = tc.affinity
			svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Name: "sctp", Protocol: corev1.ProtocolSCTP, Port: 9000})
			for _, slice := range endpoints {
				slice.Ports = append(slice.Ports, discoveryv1.EndpointPort{Name: new("sctp"), Protocol: new(corev1.ProtocolSCTP), Port: new(int32(9000))})
			}
			unready := []*discoveryv1.EndpointSlice{endpoints[0].DeepCopy(), endpoints[1].DeepCopy()}
			for _, slice := range unready {
				slice.Endpoints[0].Conditions.Ready = new(false)
			}
			for _, stage := range []struct {
				name      string
				endpoints []*discoveryv1.EndpointSlice
				empty     bool
			}{
				{"initially empty", nil, true},
				{"ready", endpoints, false},
				{"all unready", unready, true},
				{"removed", nil, true},
				{"restored", endpoints, false},
			} {
				t.Run(stage.name, func(t *testing.T) {
					require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, stage.endpoints))
					assertServiceClusterVIPBackends(t, nbClient, svc, stage.empty)
					if tc.serviceType == corev1.ServiceTypeLoadBalancer {
						if tc.template {
							assertServiceExternalLocalTemplateState(t, nbClient, svc)
						} else {
							assertServiceExternalVIPBackends(t, nbClient, svc, stage.empty)
						}
					}
				})
			}
			require.NoError(t, ctrl.handleDeleteService(&vpcService{Svc: svc, Vpc: "vpc"}))
			remaining, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.Empty(t, remaining)
		})
	}
}

func assertServiceClusterVIPBackends(t *testing.T, nbClient *ovs.OVNNbClient, svc *corev1.Service, empty bool) {
	t.Helper()
	var variables []ovnnb.ChassisTemplateVar
	require.NoError(t, nbClient.WhereCache(func(*ovnnb.ChassisTemplateVar) bool { return true }).List(t.Context(), &variables))
	for _, port := range svc.Spec.Ports {
		for _, ip := range svc.Spec.ClusterIPs {
			family := ""
			if serviceUsesTemplateLB(svc) {
				family = strings.ToLower(util.CheckProtocol(ip))
			}
			lb, err := nbClient.GetLoadBalancer(serviceScopedLBNameForTrafficClassAndFamily(svc, port.Protocol, serviceLBInternalTraffic, family), false)
			require.NoError(t, err)
			require.Equal(t, "true", lb.Options["reject"])
			vip := util.JoinHostPort(ip, port.Port)
			if serviceUsesTemplateLB(svc) {
				require.Len(t, variables, 1)
				base := fmt.Sprintf("%s%s_%s", serviceTrafficDistributionVariablePrefix(svc), strings.ToLower(string(port.Protocol)), util.Sha256Hash([]byte(vip))[:8])
				vip = "^" + base + "_vip:" + strconv.Itoa(int(port.Port))
				require.Equal(t, ip, variables[0].Variables[base+"_vip"])
				value, exists := lb.Vips[vip]
				require.True(t, exists)
				if empty {
					require.Empty(t, value, "northd must see empty backends before chassis variables are resolved")
				} else {
					require.Equal(t, "^"+base+"_backends", value)
				}
				_, exists = variables[0].Variables[base+"_backends"]
				require.True(t, exists)
				require.Equal(t, empty, variables[0].Variables[base+"_backends"] == "")
			} else {
				backends, exists := lb.Vips[vip]
				require.True(t, exists, "VIP %s must remain while its Service exists", vip)
				require.Equal(t, empty, backends == "", vip)
			}
		}
	}
}

func assertServiceExternalVIPBackends(t *testing.T, nbClient *ovs.OVNNbClient, svc *corev1.Service, empty bool) {
	t.Helper()
	var vips []string
	switch {
	case svc.Annotations[util.SwitchLBRuleVipsAnnotation] != "":
		vips = []string{svc.Annotations[util.SwitchLBRuleVipsAnnotation]}
	case svc.Annotations[util.RouterLBRuleVipsAnnotation] != "":
		vips = strings.Split(svc.Annotations[util.RouterLBRuleVipsAnnotation], ",")
	default:
		for _, ingress := range svc.Status.LoadBalancer.Ingress {
			if ingress.IP != "" {
				vips = append(vips, ingress.IP)
			}
		}
	}
	for _, lbVip := range vips {
		lbVip = strings.TrimSpace(lbVip)
		if lbVip == "" {
			continue
		}
		for _, port := range svc.Spec.Ports {
			lbName := serviceScopedExternalLBName(svc, port.Protocol, lbVip)
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.Equal(t, "true", lb.Options["reject"], lbName)
			vip := util.JoinHostPort(lbVip, port.Port)
			backends, exists := lb.Vips[vip]
			require.True(t, exists, "VIP %s must remain while its Service exists", vip)
			require.Equal(t, empty, backends == "", vip)
		}
	}
}

func assertServiceExternalLocalTemplateState(t *testing.T, nbClient *ovs.OVNNbClient, svc *corev1.Service) {
	t.Helper()
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		if ingress.IP == "" {
			continue
		}
		for _, port := range svc.Spec.Ports {
			lbName := serviceScopedExternalLBName(svc, port.Protocol, ingress.IP)
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.NotContains(t, lb.Options, "reject", lbName)
			require.NotEmpty(t, lb.Vips, lbName)
		}
	}
}

func TestServiceLoadBalancerRejectPolicyTransitions(t *testing.T) {
	ctrl, nbClient, svc, _ := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	svc.Spec.Selector = map[string]string{"app": "no-matching-backend"}
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, nil))
	assertServiceClusterVIPBackends(t, nbClient, svc, true)
	svc.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyLocal)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, nil))
	lbs, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
	require.NoError(t, err)
	require.NotEmpty(t, lbs)
	for _, lb := range lbs {
		require.NotContains(t, lb.Options, "reject")
		require.Empty(t, lb.Vips)
	}
	svc.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyCluster)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, nil))
	assertServiceClusterVIPBackends(t, nbClient, svc, true)
}

func TestServiceLoadBalancerExternalRejectWithDistributedInternalTraffic(t *testing.T) {
	ctrl, nbClient, svc, _ := serviceLBReconcileFixture(t, corev1.ServiceTypeLoadBalancer, false)
	svc.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyLocal)
	svc.Spec.Selector = map[string]string{"app": "backend"}
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, nil))
	assertServiceExternalVIPBackends(t, nbClient, svc, true)

	internal, err := nbClient.GetLoadBalancer(serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBInternalTraffic, ""), false)
	require.NoError(t, err)
	require.NotContains(t, internal.Options, "reject")
	require.Empty(t, internal.Vips)
}

func TestEndpointSliceReconcileSkipsServicesWithoutOVNLoadBalancers(t *testing.T) {
	for _, serviceType := range []corev1.ServiceType{corev1.ServiceTypeClusterIP, corev1.ServiceTypeLoadBalancer, corev1.ServiceTypeExternalName} {
		t.Run(string(serviceType), func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeLoadBalancer, false)
			svc.Spec.Type = serviceType
			svc.Spec.ClusterIP = corev1.ClusterIPNone
			svc.Spec.ClusterIPs = nil
			if serviceType != corev1.ServiceTypeLoadBalancer {
				svc.Status.LoadBalancer.Ingress = nil
			}
			if serviceType == corev1.ServiceTypeExternalName {
				svc.Spec.ClusterIP = ""
				svc.Spec.ExternalName = "example.com"
				svc.Annotations[util.RouterLBRuleVipsAnnotation] = "172.19.0.100"
			}

			const legacyLB = "cluster-tcp-loadbalancer"
			vpc, err := ctrl.vpcsLister.Get("vpc")
			require.NoError(t, err)
			vpc = vpc.DeepCopy()
			vpc.Status.TCPLoadBalancer = legacyLB
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(vpc))
			ctrl.vpcsLister = kubeovnlister.NewVpcLister(indexer)
			require.NoError(t, nbClient.CreateLoadBalancer(legacyLB, "tcp"))
			require.NoError(t, nbClient.LoadBalancerAddVip(legacyLB, "172.19.0.100:80", "10.0.0.9:8080"))
			before, err := nbClient.ListLoadBalancers(nil)
			require.NoError(t, err)

			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			after, err := nbClient.ListLoadBalancers(nil)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestExternalNameServiceUpdateCleansOnlyReleasedVIPs(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oldType    corev1.ServiceType
		reassigned bool
		ownerIDs   map[string]string
	}{
		{name: "ExternalName update", oldType: corev1.ServiceTypeExternalName},
		{name: "ClusterIP released", oldType: corev1.ServiceTypeClusterIP},
		{name: "ClusterIP reassigned", oldType: corev1.ServiceTypeClusterIP, reassigned: true},
		{name: "legacy name reused by DNAT", oldType: corev1.ServiceTypeClusterIP, ownerIDs: map[string]string{serviceLBOwnerKindID: dnatLBOwnerKind, serviceLBOwnerExternalID: "dnat-uid"}},
		{name: "legacy name reused by foreign vendor", oldType: corev1.ServiceTypeClusterIP, ownerIDs: map[string]string{"vendor": "other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nbClient, oldSvc, endpoints := serviceLBReconcileFixture(t, tc.oldType, false)
			const (
				vipFromAnnotation = "172.19.0.100:80"
				clusterVIP        = "10.96.0.10:80"
				unrelatedPortVIP  = "10.96.0.10:82"
				backend           = "10.0.0.9:8080"
			)
			if tc.oldType == corev1.ServiceTypeClusterIP {
				require.NoError(t, ctrl.reconcileServiceEndpointSlices(oldSvc, endpoints))
			} else {
				oldSvc.Spec.ClusterIP = ""
				oldSvc.Spec.ClusterIPs = nil
				oldSvc.Spec.ExternalName = "old.example.com"
				oldSvc.Annotations[util.RouterLBRuleVipsAnnotation] = "172.19.0.100"
			}
			legacy := &kubeovnv1.Vpc{Name: "vpc", Status: kubeovnv1.VpcStatus{
				TCPLoadBalancer: "cluster-tcp-loadbalancer", TCPSessionLoadBalancer: "cluster-tcp-session-loadbalancer",
				UDPLoadBalancer: "cluster-udp-loadbalancer",
			}}
			ctrl.config.ClusterTCPLoadBalancer = legacy.Status.TCPLoadBalancer
			ctrl.config.ClusterTCPSessionLoadBalancer = legacy.Status.TCPSessionLoadBalancer
			ctrl.config.ClusterUDPLoadBalancer = legacy.Status.UDPLoadBalancer
			ctrl.config.ClusterUDPSessionLoadBalancer = "cluster-udp-session-loadbalancer"
			legacy.Status.UDPSessionLoadBalancer = ctrl.config.ClusterUDPSessionLoadBalancer
			vpcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, vpcs.Add(legacy))
			ctrl.vpcsLister = kubeovnlister.NewVpcLister(vpcs)
			for _, name := range []string{legacy.Status.TCPLoadBalancer, legacy.Status.TCPSessionLoadBalancer} {
				require.NoError(t, nbClient.CreateLoadBalancer(name, "tcp"))
				require.NoError(t, nbClient.LoadBalancerAddVip(name, vipFromAnnotation, backend))
				require.NoError(t, nbClient.LoadBalancerAddVip(name, clusterVIP, backend))
				require.NoError(t, nbClient.LoadBalancerAddVip(name, unrelatedPortVIP, backend))
			}
			if tc.ownerIDs != nil {
				require.NoError(t, nbClient.SetLoadBalancerExternalIDs(legacy.Status.TCPLoadBalancer, tc.ownerIDs))
			}
			require.NoError(t, nbClient.CreateLoadBalancer(legacy.Status.UDPLoadBalancer, "udp"))
			require.NoError(t, nbClient.LoadBalancerAddVip(legacy.Status.UDPLoadBalancer, clusterVIP, backend))
			newSvc := oldSvc.DeepCopy()
			newSvc.Spec.Type = corev1.ServiceTypeExternalName
			newSvc.Spec.ClusterIP = ""
			newSvc.Spec.ClusterIPs = nil
			newSvc.Spec.ExternalName = "new.example.com"
			newSvc.Annotations[util.RouterLBRuleVipsAnnotation] = "172.19.0.100"
			newSvc.Annotations[util.VpcAnnotation] = "new-vpc"
			oldSvc.ResourceVersion, newSvc.ResourceVersion = "1", "2"
			services := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, services.Add(newSvc))
			ctrl.servicesLister = corelisters.NewServiceLister(services)
			ctrl.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("test-external-name-update", nil)
			t.Cleanup(ctrl.updateServiceQueue.ShutDown)
			ctrl.enqueueUpdateService(oldSvc, newSvc)
			require.Equal(t, 1, ctrl.updateServiceQueue.Len())
			update, shutdown := ctrl.updateServiceQueue.Get()
			require.False(t, shutdown)
			defer ctrl.updateServiceQueue.Done(update)
			if tc.reassigned {
				replacement := oldSvc.DeepCopy()
				replacement.Name, replacement.UID = "new-owner", "new-owner-uid"
				require.NoError(t, services.Add(replacement))
			}
			require.NoError(t, ctrl.handleUpdateService(update))

			for _, name := range []string{legacy.Status.TCPLoadBalancer, legacy.Status.TCPSessionLoadBalancer} {
				lb, err := nbClient.GetLoadBalancer(name, false)
				require.NoError(t, err)
				require.Equal(t, backend, lb.Vips[vipFromAnnotation])
				require.Equal(t, backend, lb.Vips[unrelatedPortVIP])
				if tc.oldType == corev1.ServiceTypeExternalName || tc.reassigned || (name == legacy.Status.TCPLoadBalancer && tc.ownerIDs != nil) {
					require.Equal(t, backend, lb.Vips[clusterVIP])
				} else {
					require.NotContains(t, lb.Vips, clusterVIP)
				}
			}
			udpLB, err := nbClient.GetLoadBalancer(legacy.Status.UDPLoadBalancer, false)
			require.NoError(t, err)
			require.Equal(t, backend, udpLB.Vips[clusterVIP])
			owned, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(oldSvc).ownsLoadBalancer)
			require.NoError(t, err)
			require.Empty(t, owned)
		})
	}
}

func TestReleasedServiceVIPCleanupMatchesIPv6Addresses(t *testing.T) {
	const (
		legacyLB = "cluster-tcp-loadbalancer"
		shortIP  = "2001:db8::10"
		longIP   = "2001:0db8:0000:0000:0000:0000:0000:0010"
		backend  = "[2001:db8::20]:8080"
	)
	for _, tc := range []struct {
		name      string
		legacyIP  string
		ingressIP string
	}{
		{name: "claim with another spelling", legacyIP: shortIP, ingressIP: longIP},
		{name: "release with another spelling", legacyIP: longIP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nb, oldSvc, _ := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
			oldSvc.ResourceVersion = "1"
			oldSvc.Spec.ClusterIP, oldSvc.Spec.ClusterIPs = shortIP, []string{shortIP}
			ctrl.config.ClusterTCPLoadBalancer = legacyLB
			vpcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
			require.NoError(t, vpcs.Add(&kubeovnv1.Vpc{Name: "vpc", Status: kubeovnv1.VpcStatus{TCPLoadBalancer: legacyLB}}))
			ctrl.vpcsLister = kubeovnlister.NewVpcLister(vpcs)

			vip := util.JoinHostPort(tc.legacyIP, 80)
			markerOnlyVIP := util.JoinHostPort(tc.legacyIP, 81)
			otherVIP := util.JoinHostPort(tc.legacyIP, 82)
			require.NoError(t, nb.CreateLoadBalancer(legacyLB, "tcp"))
			require.NoError(t, nb.LoadBalancerAddVip(legacyLB, vip, backend))
			require.NoError(t, nb.LoadBalancerAddVip(legacyLB, otherVIP, backend))
			require.NoError(t, nb.SetLoadBalancerExternalIDs(legacyLB, map[string]string{localExternalVIPKeyPrefix + markerOnlyVIP: "node"}))
			healthCheckVIP := util.JoinHostPort(shortIP, 80)
			require.NoError(t, nb.AddLoadBalancerHealthCheck(legacyLB, healthCheckVIP, nil, nil))
			_, healthCheck, err := nb.GetLoadBalancerHealthCheck(legacyLB, healthCheckVIP, false)
			require.NoError(t, err)
			require.NotNil(t, healthCheck)
			require.NoError(t, nb.AddLoadBalancerHealthCheck(legacyLB, otherVIP, nil, nil))

			external := oldSvc.DeepCopy()
			external.ResourceVersion = "2"
			external.Spec.Type = corev1.ServiceTypeExternalName
			external.Spec.ClusterIP, external.Spec.ClusterIPs = "", nil
			external.Spec.ExternalName = "example.com"
			services := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, services.Add(external))
			if tc.ingressIP != "" {
				replacement := oldSvc.DeepCopy()
				replacement.Name, replacement.UID = "new-owner", "new-owner-uid"
				replacement.Spec.Type = corev1.ServiceTypeLoadBalancer
				replacement.Spec.ClusterIP, replacement.Spec.ClusterIPs = "2001:db8::30", []string{"2001:db8::30"}
				replacement.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: tc.ingressIP}}
				require.NoError(t, services.Add(replacement))
			}
			ctrl.servicesLister = corelisters.NewServiceLister(services)
			ctrl.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("test-ipv6-released-vip", nil)
			t.Cleanup(ctrl.updateServiceQueue.ShutDown)
			ctrl.enqueueUpdateService(oldSvc, external)
			require.Equal(t, 1, ctrl.updateServiceQueue.Len())
			update, shutdown := ctrl.updateServiceQueue.Get()
			require.False(t, shutdown)
			defer ctrl.updateServiceQueue.Done(update)
			require.NoError(t, ctrl.handleUpdateService(update))

			lb, err := nb.GetLoadBalancer(legacyLB, false)
			require.NoError(t, err)
			require.Equal(t, backend, lb.Vips[otherVIP])
			_, otherHealthCheck, err := nb.GetLoadBalancerHealthCheck(legacyLB, otherVIP, false)
			require.NoError(t, err)
			require.NotNil(t, otherHealthCheck)
			if tc.ingressIP == "" {
				require.NotContains(t, lb.Vips, vip)
				require.NotContains(t, lb.ExternalIDs, localExternalVIPKeyPrefix+markerOnlyVIP)
				require.NotContains(t, lb.HealthCheck, healthCheck.UUID)
			} else {
				require.Equal(t, backend, lb.Vips[vip])
				require.Equal(t, "node", lb.ExternalIDs[localExternalVIPKeyPrefix+markerOnlyVIP])
				require.Contains(t, lb.HealthCheck, healthCheck.UUID)
			}
		})
	}
}

type serviceLBReadClient struct {
	*ovs.OVNNbClient
	beforeRead func(string) error
}

func (c *serviceLBReadClient) GetLoadBalancer(name string, ignoreNotFound bool) (*ovnnb.LoadBalancer, error) {
	if err := c.beforeRead(name); err != nil {
		return nil, err
	}
	return c.OVNNbClient.GetLoadBalancer(name, ignoreNotFound)
}

func TestReleasedServiceVIPCleanupUsesCurrentClaims(t *testing.T) {
	const (
		legacyLB   = "cluster-tcp-loadbalancer"
		vip        = "10.96.0.10:80"
		oldBackend = "10.0.0.9:8080"
		newBackend = "10.0.0.10:8080"
	)
	for _, tc := range []struct {
		name        string
		laterIP     string
		staysScoped bool
		deleted     bool
		takeover    bool
		wantBackend string
	}{
		{name: "another Service claims the VIP during the OVN read", takeover: true, wantBackend: newBackend},
		{name: "Service transitions back to ClusterIP with a different VIP", laterIP: "10.96.0.20"},
		{name: "Service transitions back to ClusterIP and reclaims the VIP", laterIP: "10.96.0.10", wantBackend: oldBackend},
		{name: "Service is deleted before the release is processed", deleted: true},
		{name: "a scoped update leaves legacy cleanup to endpoint reconciliation", laterIP: "10.96.0.20", staysScoped: true, wantBackend: oldBackend},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nb, oldSvc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
			if tc.deleted {
				require.NoError(t, ctrl.reconcileServiceEndpointSlices(oldSvc, endpoints))
			}
			ctrl.config.ClusterTCPLoadBalancer = legacyLB
			vpcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
			require.NoError(t, vpcs.Add(&kubeovnv1.Vpc{Name: "vpc", Status: kubeovnv1.VpcStatus{TCPLoadBalancer: legacyLB}}))
			ctrl.vpcsLister = kubeovnlister.NewVpcLister(vpcs)
			require.NoError(t, nb.CreateLoadBalancer(legacyLB, "tcp"))
			require.NoError(t, nb.LoadBalancerAddVip(legacyLB, vip, oldBackend))

			services := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			ctrl.servicesLister = corelisters.NewServiceLister(services)
			ctrl.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("test-released-service-vip", nil)
			t.Cleanup(ctrl.updateServiceQueue.ShutDown)
			oldSvc.ResourceVersion = "1"
			external := oldSvc.DeepCopy()
			external.ResourceVersion = "2"
			external.Spec.Type = corev1.ServiceTypeExternalName
			external.Spec.ClusterIP, external.Spec.ClusterIPs = "", nil
			external.Spec.ExternalName = "example.com"
			require.NoError(t, services.Add(external))
			if !tc.staysScoped {
				ctrl.enqueueUpdateService(oldSvc, external)
			}
			if tc.deleted {
				require.NoError(t, services.Delete(external))
			}
			if tc.laterIP != "" {
				latest := oldSvc.DeepCopy()
				latest.ResourceVersion = "3"
				latest.Spec.ClusterIP, latest.Spec.ClusterIPs = tc.laterIP, []string{tc.laterIP}
				require.NoError(t, services.Update(latest))
				if tc.staysScoped {
					ctrl.enqueueUpdateService(oldSvc, latest)
				} else {
					ctrl.enqueueUpdateService(external, latest)
				}
			}
			if tc.takeover {
				ctrl.OVNNbClient = &serviceLBReadClient{OVNNbClient: nb, beforeRead: func(name string) error {
					require.Equal(t, legacyLB, name)
					replacement := oldSvc.DeepCopy()
					replacement.Name, replacement.UID = "new-owner", "new-owner-uid"
					require.NoError(t, services.Add(replacement))
					return nb.LoadBalancerAddVip(name, vip, newBackend)
				}}
			}

			require.Positive(t, ctrl.updateServiceQueue.Len())
			update, shutdown := ctrl.updateServiceQueue.Get()
			require.False(t, shutdown)
			defer ctrl.updateServiceQueue.Done(update)
			require.NoError(t, ctrl.handleUpdateService(update))
			lb, err := nb.GetLoadBalancer(legacyLB, false)
			require.NoError(t, err)
			if tc.wantBackend == "" {
				require.NotContains(t, lb.Vips, vip)
			} else {
				require.Equal(t, tc.wantBackend, lb.Vips[vip])
			}
			owned, err := nb.ListLoadBalancers(serviceScopedLBOwner(oldSvc).ownsLoadBalancer)
			require.NoError(t, err)
			require.Empty(t, owned)
		})
	}
}

func TestReleasedServiceVIPCleanupFailureDoesNotRetainScopedLoadBalancers(t *testing.T) {
	ctrl, nb, oldSvc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(oldSvc, endpoints))
	owner := serviceScopedLBOwner(oldSvc)
	before, err := nb.ListLoadBalancers(owner.ownsLoadBalancer)
	require.NoError(t, err)
	require.NotEmpty(t, before)

	const legacyLB = "cluster-tcp-loadbalancer"
	ctrl.config.ClusterTCPLoadBalancer = legacyLB
	vpcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
	require.NoError(t, vpcs.Add(&kubeovnv1.Vpc{Name: "vpc", Status: kubeovnv1.VpcStatus{TCPLoadBalancer: legacyLB}}))
	ctrl.vpcsLister = kubeovnlister.NewVpcLister(vpcs)
	readErr := errors.New("cannot read the legacy load balancer")
	ctrl.OVNNbClient = &serviceLBReadClient{OVNNbClient: nb, beforeRead: func(name string) error {
		require.Equal(t, legacyLB, name)
		return readErr
	}}

	oldSvc.ResourceVersion = "1"
	external := oldSvc.DeepCopy()
	external.ResourceVersion = "2"
	external.Spec.Type = corev1.ServiceTypeExternalName
	external.Spec.ClusterIP, external.Spec.ClusterIPs = "", nil
	external.Spec.ExternalName = "example.com"
	services := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, services.Add(external))
	ctrl.servicesLister = corelisters.NewServiceLister(services)
	ctrl.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("test-released-service-vip-error", nil)
	t.Cleanup(ctrl.updateServiceQueue.ShutDown)
	ctrl.enqueueUpdateService(oldSvc, external)
	require.Equal(t, 1, ctrl.updateServiceQueue.Len())
	update, shutdown := ctrl.updateServiceQueue.Get()
	require.False(t, shutdown)
	defer ctrl.updateServiceQueue.Done(update)

	require.ErrorIs(t, ctrl.handleUpdateService(update), readErr)
	remaining, err := nb.ListLoadBalancers(owner.ownsLoadBalancer)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestReleasedServiceVIPCleanupPreservesRecreatedService(t *testing.T) {
	ctrl, nb, oldSvc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(oldSvc, endpoints))
	oldOwner := serviceScopedLBOwner(oldSvc)
	oldLBs, err := nb.ListLoadBalancers(oldOwner.ownsLoadBalancer)
	require.NoError(t, err)
	require.NotEmpty(t, oldLBs)

	oldSvc.ResourceVersion = "1"
	external := oldSvc.DeepCopy()
	external.ResourceVersion = "2"
	external.Spec.Type = corev1.ServiceTypeExternalName
	external.Spec.ClusterIP, external.Spec.ClusterIPs = "", nil
	external.Spec.ExternalName = "example.com"
	ctrl.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("test-recreated-service-vip", nil)
	t.Cleanup(ctrl.updateServiceQueue.ShutDown)
	ctrl.enqueueUpdateService(oldSvc, external)
	require.Equal(t, 1, ctrl.updateServiceQueue.Len())

	recreated := oldSvc.DeepCopy()
	recreated.UID = "recreated-service-uid"
	recreated.ResourceVersion = "3"
	// A different protocol gives the replacement its own LB name while the old rows still exist.
	recreated.Spec.Ports = []corev1.ServicePort{{Name: "sctp", Protocol: corev1.ProtocolSCTP, Port: 90}}
	services := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, services.Add(recreated))
	ctrl.servicesLister = corelisters.NewServiceLister(services)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(recreated, nil))
	newOwner := serviceScopedLBOwner(recreated)
	newLBs, err := nb.ListLoadBalancers(newOwner.ownsLoadBalancer)
	require.NoError(t, err)
	require.NotEmpty(t, newLBs)

	update, shutdown := ctrl.updateServiceQueue.Get()
	require.False(t, shutdown)
	defer ctrl.updateServiceQueue.Done(update)
	require.NoError(t, ctrl.handleUpdateService(update))

	remainingOld, err := nb.ListLoadBalancers(oldOwner.ownsLoadBalancer)
	require.NoError(t, err)
	require.Empty(t, remainingOld)
	remainingNew, err := nb.ListLoadBalancers(newOwner.ownsLoadBalancer)
	require.NoError(t, err)
	require.ElementsMatch(t, newLBs, remainingNew)
}

func TestServiceUpdatePreservesRuleLoadBalancersWithoutVIPAnnotation(t *testing.T) {
	for _, kind := range []string{switchLBRuleLBOwnerKind, routerLBRuleLBOwnerKind} {
		t.Run(kind, func(t *testing.T) {
			ctrl, nb, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
			svc.Name = generateSvcName("rule")
			annotation := util.SwitchLBRuleVipsAnnotation
			if kind == routerLBRuleLBOwnerKind {
				svc.Name = generateRlrSvcName("rule")
				annotation = util.RouterLBRuleVipsAnnotation
			}
			setServiceScopedLBOwner(svc, kind, "rule", "rule-uid")
			svc.Spec.ClusterIP, svc.Spec.ClusterIPs = corev1.ClusterIPNone, nil
			svc.Annotations[util.ServiceHealthCheck] = "false"
			svc.Annotations[annotation] = "10.96.0.10"
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			ruleLBs, err := nb.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.NotEmpty(t, ruleLBs)

			const legacyLB = "cluster-tcp-loadbalancer"
			ctrl.config.ClusterTCPLoadBalancer = legacyLB
			vpcs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
			require.NoError(t, vpcs.Add(&kubeovnv1.Vpc{Name: "vpc", Status: kubeovnv1.VpcStatus{TCPLoadBalancer: legacyLB}}))
			ctrl.vpcsLister = kubeovnlister.NewVpcLister(vpcs)
			require.NoError(t, nb.CreateLoadBalancer(legacyLB, "tcp"))
			require.NoError(t, nb.LoadBalancerAddVip(legacyLB, "10.96.0.10:80", "10.0.0.9:8080"))
			before, err := nb.ListLoadBalancers(nil)
			require.NoError(t, err)

			svc.ResourceVersion = "1"
			updated := svc.DeepCopy()
			updated.ResourceVersion = "2"
			delete(updated.Annotations, annotation)
			services := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, services.Add(updated))
			ctrl.servicesLister = corelisters.NewServiceLister(services)
			ctrl.updateServiceQueue = newTypedRateLimitingQueue[*updateSvcObject]("test-rule-service-vip", nil)
			t.Cleanup(ctrl.updateServiceQueue.ShutDown)
			ctrl.enqueueUpdateService(svc, updated)
			require.Equal(t, 1, ctrl.updateServiceQueue.Len())
			update, shutdown := ctrl.updateServiceQueue.Get()
			require.False(t, shutdown)
			defer ctrl.updateServiceQueue.Done(update)
			require.NoError(t, ctrl.handleUpdateService(update))

			remaining, err := nb.ListLoadBalancers(nil)
			require.NoError(t, err)
			require.ElementsMatch(t, before, remaining)
		})
	}
}

func TestRuleServiceLoadBalancersAreAtomic(t *testing.T) {
	for _, kind := range []string{switchLBRuleLBOwnerKind, routerLBRuleLBOwnerKind} {
		t.Run(kind, func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
			svc.Name = generateSvcName("rule")
			if kind == routerLBRuleLBOwnerKind {
				svc.Name = generateRlrSvcName("rule")
			}
			setServiceScopedLBOwner(svc, kind, "rule", "rule-uid")
			svc.Spec.ClusterIP = corev1.ClusterIPNone
			svc.Spec.ClusterIPs = nil
			svc.Annotations[util.ServiceHealthCheck] = "false"
			annotation := util.SwitchLBRuleVipsAnnotation
			if kind == routerLBRuleLBOwnerKind {
				annotation = util.RouterLBRuleVipsAnnotation
			}
			svc.Annotations[annotation] = "10.96.0.10"
			recorder := &serviceLBTransactionClient{Client: nbClient.Client}
			nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			require.Len(t, recorder.transactions, 1)
			lbs, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.Len(t, lbs, 2)
			var uuids []string
			for _, lb := range lbs {
				uuids = append(uuids, lb.UUID)
				require.NotEmpty(t, lb.Vips)
			}
			ls, err := nbClient.GetLogicalSwitch("subnet", false)
			require.NoError(t, err)
			require.ElementsMatch(t, uuids, ls.LoadBalancer)
			lr, err := nbClient.GetLogicalRouter("vpc", false)
			require.NoError(t, err)
			if kind == routerLBRuleLBOwnerKind {
				require.ElementsMatch(t, uuids, lr.LoadBalancer)
			} else {
				require.Empty(t, lr.LoadBalancer)
			}

			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, nil))
			assertServiceExternalVIPBackends(t, nbClient, svc, true)
		})
	}
}

func TestRuleServiceSkipsHealthCheckWithoutOVNBackendMapping(t *testing.T) {
	ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	svc.Spec.ClusterIP = corev1.ClusterIPNone
	svc.Spec.ClusterIPs = nil
	svc.Annotations[util.SwitchLBRuleVipsAnnotation] = "10.96.0.20"
	setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "rule", "rule-uid")

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(&corev1.Pod{
		Namespace: svc.Namespace, Name: "unrelated",
		Annotations: map[string]string{nadv1.NetworkAttachmentAnnot: "["},
	}))
	ctrl.podsLister = corelisters.NewPodLister(indexer)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))

	_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), "subnet", metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err))

	lbs, err := nbClient.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
	require.NoError(t, err)
	require.NotEmpty(t, lbs)
	backendFound := false
	for _, lb := range lbs {
		require.Empty(t, lb.HealthCheck, lb.Name)
		if backend, ok := lb.Vips["10.96.0.20:80"]; ok {
			require.Equal(t, "10.0.0.2:8080", backend)
			backendFound = true
		}
	}
	require.True(t, backendFound)
}

func TestRuleServiceKeepsHealthCheckForStaticEndpointSlicesWithUnmappedBackends(t *testing.T) {
	ctrl, nbClient, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, "10.0.0.20")
	svc.Spec.Selector = nil
	for _, endpointSlice := range endpoints {
		endpointSlice.Labels = staticEndpointSliceLabels(svc)
	}
	endpoints[0].Endpoints = []discoveryv1.Endpoint{
		{Addresses: []string{"10.0.0.2"}},
		{Addresses: []string{"10.0.0.99"}},
	}

	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))

	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	lb, check, err := nbClient.GetLoadBalancerHealthCheck(lbName, "10.0.0.20:80", false)
	require.NoError(t, err)
	require.NotNil(t, check)
	require.Equal(t, map[string]string{"10.0.0.20:80": "10.0.0.2:8080,10.0.0.99:8080"}, lb.Vips)
	portName := ovs.PodNameToPortName("backend", "default", util.OvnProvider)
	require.Equal(t, map[string]string{"10.0.0.2": portName + ":10.0.0.254"}, lb.IPPortMappings)

	terminatingPod, err := ctrl.podsLister.Pods("default").Get("backend")
	require.NoError(t, err)
	terminatingPod = terminatingPod.DeepCopy()
	terminatingPod.DeletionTimestamp = new(metav1.Time)
	*terminatingPod.DeletionTimestamp = metav1.Now()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(terminatingPod))
	ctrl.podsLister = corelisters.NewPodLister(indexer)

	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	lb, check, err = nbClient.GetLoadBalancerHealthCheck(lbName, "10.0.0.20:80", false)
	require.NoError(t, err)
	require.NotNil(t, check)
	require.Empty(t, lb.IPPortMappings)
}

func TestRuleServiceStaticHostNetworkBackendHealthCheck(t *testing.T) {
	for _, tc := range []struct {
		name           string
		phase          corev1.PodPhase
		healthCheckSet bool
	}{
		{name: "running", phase: corev1.PodRunning},
		{name: "succeeded", phase: corev1.PodSucceeded, healthCheckSet: true},
		{name: "failed", phase: corev1.PodFailed, healthCheckSet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, "10.0.0.20")
			svc.Spec.Selector = nil
			for _, endpointSlice := range endpoints {
				endpointSlice.Labels = staticEndpointSliceLabels(svc)
				endpointSlice.Endpoints = []discoveryv1.Endpoint{{
					Addresses: []string{"10.0.0.99"},
				}}
			}

			pod, err := ctrl.podsLister.Pods("default").Get("backend")
			require.NoError(t, err)
			pod = pod.DeepCopy()
			pod.Spec.HostNetwork = true
			pod.Status.Phase = tc.phase
			pod.Status.PodIP = "10.0.0.99"
			pod.Status.PodIPs = []corev1.PodIP{{IP: pod.Status.PodIP}}
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, indexer.Add(pod))
			ctrl.podsLister = corelisters.NewPodLister(indexer)

			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))

			lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			if tc.healthCheckSet {
				require.NotEmpty(t, lb.HealthCheck)
			} else {
				require.Empty(t, lb.HealthCheck)
			}
			require.Equal(t, map[string]string{"10.0.0.20:80": "10.0.0.99:8080"}, lb.Vips)
			require.Empty(t, lb.IPPortMappings)
		})
	}
}

func TestRuleServiceSkipsHealthCheckForUnmappedNonStaticBackendAlongsideStaticSlice(t *testing.T) {
	ctrl, nbClient, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, "10.0.0.20")
	endpoints[0].Labels = staticEndpointSliceLabels(svc)
	nonStatic := endpoints[0].DeepCopy()
	nonStatic.Name = "selector"
	nonStatic.Labels[discoveryv1.LabelManagedBy] = "endpointslice-controller.k8s.io"
	nonStatic.Endpoints = []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.98"}}}
	endpoints = append(endpoints, nonStatic)

	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))

	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"10.0.0.20:80": "10.0.0.2:8080,10.0.0.98:8080"}, lb.Vips)
	require.Empty(t, lb.HealthCheck)
	require.Empty(t, lb.IPPortMappings)
}

func TestRuleServiceSkipsHealthCheckForUnmappedEligibleBackend(t *testing.T) {
	for _, backendReady := range []bool{false, true} {
		t.Run(fmt.Sprintf("OVN backend ready=%t", backendReady), func(t *testing.T) {
			ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
			svc.Spec.ClusterIP = corev1.ClusterIPNone
			svc.Spec.ClusterIPs = nil
			svc.Spec.Ports = svc.Spec.Ports[:1]
			svc.Spec.Selector = map[string]string{"app": "backend"}
			svc.Annotations[util.SwitchLBRuleVipsAnnotation] = "10.96.0.20"
			setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "rule", "rule-uid")
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			ctrl.podsLister = corelisters.NewPodLister(indexer)
			for _, pod := range []*corev1.Pod{
				{Name: "agent", Namespace: svc.Namespace, Spec: corev1.PodSpec{HostNetwork: true}},
				{Name: "backend", Namespace: svc.Namespace, Annotations: map[string]string{
					util.LogicalSwitchAnnotation: "subnet", util.IPAddressAnnotation: "10.0.0.3",
				}},
			} {
				require.NoError(t, indexer.Add(pod))
			}
			require.NoError(t, nbClient.CreateBareLogicalSwitchPort("subnet", "backend.default", "10.0.0.3", "00:00:00:00:00:03"))
			endpoints[0].Endpoints[0].TargetRef = &corev1.ObjectReference{Kind: "Pod", Namespace: svc.Namespace, Name: "agent"}
			endpoints[0].Endpoints = append(endpoints[0].Endpoints, discoveryv1.Endpoint{
				Addresses:  []string{"10.0.0.3"},
				TargetRef:  &corev1.ObjectReference{Kind: "Pod", Namespace: svc.Namespace, Name: "backend"},
				Conditions: discoveryv1.EndpointConditions{Ready: new(backendReady)},
			})

			require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints[:1]))

			_, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), "subnet", metav1.GetOptions{})
			require.True(t, k8serrors.IsNotFound(err))
			lbName := serviceScopedExternalLBName(svc, corev1.ProtocolTCP, "10.96.0.20")
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			wantBackend := "10.0.0.2:8080"
			if backendReady {
				wantBackend += ",10.0.0.3:8080"
			}
			require.Equal(t, map[string]string{"10.96.0.20:80": wantBackend}, lb.Vips)
			require.Empty(t, lb.HealthCheck)
			require.Empty(t, lb.IPPortMappings)
		})
	}
}

type serviceLBCompatibilityClient struct {
	ovs.NbClient
}

func TestServiceLoadBalancerCompatibilityPathDisablesHealthCheck(t *testing.T) {
	ctrl, nbClient, svc, _ := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	ctrl.OVNNbClient = serviceLBCompatibilityClient{NbClient: nbClient}
	const lbName, vip, backend = "legacy", "10.96.0.10:80", "10.0.0.2:8080"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.LoadBalancerAddVip(lbName, vip, backend))
	require.NoError(t, nbClient.LoadBalancerAddHealthCheck(lbName, vip, false, map[string]string{"10.0.0.2": "backend.default:10.0.0.254"}, nil, nil))

	mapping := IPPortMapping{"10.0.0.2": "backend.default"}
	ctx := &endpointSliceReconcileContext{
		service: svc, vpc: &kubeovnv1.Vpc{Name: "vpc"},
		desiredScopedVIPs: make(map[string]set.Set[string]),
	}
	state := &serviceEndpointVIPState{
		lb: lbName, vip: vip, port: svc.Spec.Ports[0],
		backends: []string{backend}, mapping: mapping, distributed: true,
	}
	require.NoError(t, ctrl.addServiceEndpointVIP(ctx, state))

	lb, check, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, true)
	require.NoError(t, err)
	require.Nil(t, check)
	require.Equal(t, map[string]string{vip: backend}, lb.Vips)
	require.Equal(t, map[string]string(mapping), lb.IPPortMappings)
}

func TestRuleServiceHealthChecksRemainPerVIP(t *testing.T) {
	service := &corev1.Service{
		Namespace: "default",
		Name:      "rlr-service",
		UID:       "service-uid",
		Annotations: map[string]string{
			util.LogicalRouterAnnotation:    "vpc",
			util.VpcAnnotation:              "vpc",
			util.LogicalSwitchAnnotation:    "subnet",
			util.RouterLBRuleVipsAnnotation: "fd00::20,10.96.0.20",
			util.ServiceHealthCheck:         "true",
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: corev1.ClusterIPNone,
			Ports:     []corev1.ServicePort{{Name: "web", Protocol: corev1.ProtocolTCP, Port: 80}},
			Selector:  map[string]string{"app": "backend"},
		},
	}
	setServiceScopedLBOwner(service, routerLBRuleLBOwnerKind, "rule", "rule-uid")
	pod := &corev1.Pod{
		Namespace: "default",
		Name:      "backend",
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation: "subnet",
			util.IPAddressAnnotation:     "10.0.0.2,fd00::2",
		},
	}
	endpointSlice := &discoveryv1.EndpointSlice{
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: new("web"), Protocol: new(corev1.ProtocolTCP), Port: new(int32(8080))}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{"10.0.0.2"},
			TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "default", Name: "backend"},
		}},
	}
	ipv6Endpoints := endpointSlice.DeepCopy()
	ipv6Endpoints.AddressType = discoveryv1.AddressTypeIPv6
	ipv6Endpoints.Endpoints[0].Addresses = []string{"fd00::2"}
	healthCheckVIP := &kubeovnv1.Vip{
		Name:   "subnet",
		Spec:   kubeovnv1.VipSpec{Subnet: "subnet"},
		Status: kubeovnv1.VipStatus{V4ip: "10.0.0.254", V6ip: "fd00::254"},
	}
	subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc", Provider: util.OvnProvider}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{service},
		Pods:     []*corev1.Pod{pod},
		Subnets:  []*kubeovnv1.Subnet{subnet},
		Vpcs:     []*kubeovnv1.Vpc{{Name: "vpc"}},
		Vips:     []*kubeovnv1.Vip{healthCheckVIP},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.svcKeyMutex = keymutex.NewHashed(0)
	ctrl.config.EnableOvnLB = true
	ctrl.config.ClusterRouter = "vpc"
	nbClient := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nbClient
	require.NoError(t, nbClient.CreateBareLogicalSwitch("subnet"))
	require.NoError(t, nbClient.CreateLogicalRouter("vpc"))

	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	lbName := serviceScopedExternalLBName(service, corev1.ProtocolTCP, "10.96.0.20")
	endpoints := []*discoveryv1.EndpointSlice{endpointSlice, ipv6Endpoints}

	assertForwardingWithoutProbe := func() {
		t.Helper()
		lb, check, err := nbClient.GetLoadBalancerHealthCheck(lbName, "10.96.0.20:80", true)
		require.NoError(t, err)
		require.Nil(t, check)
		require.Equal(t, map[string]string{"10.96.0.20:80": "10.0.0.2:8080", "[fd00::20]:80": "[fd00::2]:8080"}, lb.Vips)
	}
	require.ErrorContains(t, ctrl.reconcileServiceEndpointSlices(service, endpoints), "waiting for health-check backend logical port")
	assertForwardingWithoutProbe()

	require.NoError(t, nbClient.CreateBareLogicalSwitchPort("subnet", portName, "10.0.0.2,fd00::2", "00:00:00:00:00:02"))
	stalePod := pod.DeepCopy()
	delete(stalePod.Annotations, util.IPAddressAnnotation)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(stalePod))
	ctrl.podsLister = corelisters.NewPodLister(indexer)
	require.ErrorContains(t, ctrl.reconcileServiceEndpointSlices(service, endpoints), "waiting for OVN IP annotation")
	assertForwardingWithoutProbe()

	require.NoError(t, indexer.Update(pod))
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(service, endpoints))

	lb, check, err := nbClient.GetLoadBalancerHealthCheck(lbName, "10.96.0.20:80", false)
	require.NoError(t, err)
	require.NotNil(t, check)
	require.Equal(t, map[string]string{"10.96.0.20:80": "10.0.0.2:8080", "[fd00::20]:80": "[fd00::2]:8080"}, lb.Vips)
	require.Equal(t, map[string]string{
		"10.0.0.2":  portName + ":10.0.0.254",
		"[fd00::2]": portName + ":[fd00::254]",
	}, lb.IPPortMappings)
	_, check, err = nbClient.GetLoadBalancerHealthCheck(lbName, "[fd00::20]:80", false)
	require.NoError(t, err)
	require.NotNil(t, check)
}

func TestRuleServiceKeepsForwardingWhenHealthCheckVIPIsUnavailable(t *testing.T) {
	ctrl, nbClient, svc, _ := routerLBRuleHealthCheckReconcileFixture(t, "10.96.0.20")
	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)

	require.NoError(t, ctrl.config.KubeOvnClient.KubeovnV1().Vips().Delete(t.Context(), "subnet", metav1.DeleteOptions{}))
	ctrl.virtualIpsLister = kubeovnlister.NewVipLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))

	err := ctrl.reconcileServiceEndpointSlices(svc, []*discoveryv1.EndpointSlice{
		{
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Name: new("web"), Protocol: new(corev1.ProtocolTCP), Port: new(int32(8080))}},
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{"10.0.0.2"},
				TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "default", Name: "backend"},
			}},
		},
	})
	require.ErrorContains(t, err, "get health-check VIP for service")

	lb, check, err := nbClient.GetLoadBalancerHealthCheck(lbName, "10.96.0.20:80", true)
	require.NoError(t, err)
	require.Nil(t, check)
	require.Equal(t, map[string]string{"10.96.0.20:80": "10.0.0.2:8080"}, lb.Vips)
}

func TestDistributedServiceMappingIsKeptWithoutHealthCheck(t *testing.T) {
	ctrl, nbClient, svc, endpoints := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	svc.Spec.ClusterIPs = []string{"10.96.0.10"}
	svc.Spec.Ports = svc.Spec.Ports[:1]
	svc.Spec.InternalTrafficPolicy = new(corev1.ServiceInternalTrafficPolicyLocal)
	svc.Spec.Selector = map[string]string{"app": "backend"}
	pod := &corev1.Pod{
		Namespace: svc.Namespace, Name: "backend",
		Annotations: map[string]string{util.LogicalSwitchAnnotation: "subnet", util.IPAddressAnnotation: "10.0.0.2"},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(pod))
	ctrl.podsLister = corelisters.NewPodLister(indexer)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	require.NoError(t, nbClient.CreateBareLogicalSwitchPort("subnet", portName, "10.0.0.2", "00:00:00:00:00:02"))
	endpoints[0].Endpoints[0].TargetRef = &corev1.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name}

	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints[:1]))

	lb, err := nbClient.GetLoadBalancer(serviceScopedLBName(svc, corev1.ProtocolTCP), false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"10.96.0.10:80": "10.0.0.2:8080"}, lb.Vips)
	require.Equal(t, map[string]string{"10.0.0.2": portName}, lb.IPPortMappings)
	require.Empty(t, lb.HealthCheck)
}
