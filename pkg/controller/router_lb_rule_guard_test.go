package controller

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	testSourceVIPv4   = "192.0.2.10"
	testSourceVIPv6   = "2001:db8::10"
	testSourceVIPs    = testSourceVIPv4 + "," + testSourceVIPv6
	testSourceRangeV4 = "198.51.100.0/24"
	testSourceRangeV6 = "2001:db8:1::/64"
)

type sourceGuard struct {
	priority int
	action   string
	match    string
}

func listSourceGuards(t *testing.T, nb *ovs.OVNNbClient) []sourceGuard {
	t.Helper()
	acls, err := nb.ListAcls("", map[string]string{ovs.LoadBalancerIngressGuardExternalID: "true"})
	require.NoError(t, err)
	guards := make([]sourceGuard, 0, len(acls))
	for _, acl := range acls {
		require.Equal(t, ovnnb.ACLDirectionFromLport, acl.Direction)
		require.Zero(t, acl.Tier)
		require.Equal(t, "false", acl.Options["apply-after-lb"])
		guards = append(guards, sourceGuard{acl.Priority, acl.Action, acl.Match})
	}
	return guards
}

func setTestSourceRanges(svc *corev1.Service, ranges string) {
	svc.Annotations[util.RouterLBRuleSourceRangesAnnotation] = ranges
	svc.Annotations[util.RouterLBRuleExternalSubnetAnnotation] = "subnet"
}

func TestParseSourceRanges(t *testing.T) {
	ranges, err := parseSourceRanges([]string{" 198.51.100.7/24", testSourceRangeV6, testSourceRangeV4})
	require.NoError(t, err)
	require.Equal(t, testSourceRangeV4+","+testSourceRangeV6, joinPrefixes(ranges, sourceRangesSeparator))

	for _, invalid := range []string{"", "198.51.100.7", "198.51.100.0/33", "::ffff:198.51.100.0/120", "1.1.1.0/24} || ip4"} {
		_, err := parseSourceRanges([]string{testSourceRangeV4, invalid})
		require.Error(t, err, invalid)
	}
}

func TestSourceRangeGuards(t *testing.T) {
	ports := []corev1.ServicePort{{Port: 443, Protocol: corev1.ProtocolTCP}, {Port: 53, Protocol: corev1.ProtocolUDP}}
	v4, v6 := netip.MustParsePrefix(testSourceRangeV4), netip.MustParsePrefix(testSourceRangeV6)
	drop := func(match string) ovs.LoadBalancerIngressGuard {
		return ovs.LoadBalancerIngressGuard{LogicalSwitch: "external", Match: match, Action: ovnnb.ACLActionDrop, Priority: 32700}
	}
	pass := func(match string) ovs.LoadBalancerIngressGuard {
		return ovs.LoadBalancerIngressGuard{LogicalSwitch: "external", Match: match, Action: ovnnb.ACLActionPass, Priority: 32701}
	}
	for _, tc := range []struct {
		name, vip string
		ranges    []netip.Prefix
		want      []ovs.LoadBalancerIngressGuard
	}{
		{"IPv4", testSourceVIPv4, []netip.Prefix{v4, netip.MustParsePrefix("203.0.113.7/32"), v6}, []ovs.LoadBalancerIngressGuard{
			drop("ip4.dst == 192.0.2.10 && tcp.dst == 443"),
			pass("ip4.dst == 192.0.2.10 && tcp.dst == 443 && ip4.src == {198.51.100.0/24, 203.0.113.7/32}"),
			drop("ip4.dst == 192.0.2.10 && udp.dst == 53"),
			pass("ip4.dst == 192.0.2.10 && udp.dst == 53 && ip4.src == {198.51.100.0/24, 203.0.113.7/32}"),
		}},
		{"IPv6", testSourceVIPv6, []netip.Prefix{v4, v6}, []ovs.LoadBalancerIngressGuard{
			drop("ip6.dst == 2001:db8::10 && tcp.dst == 443"),
			pass("ip6.dst == 2001:db8::10 && tcp.dst == 443 && ip6.src == {2001:db8:1::/64}"),
			drop("ip6.dst == 2001:db8::10 && udp.dst == 53"),
			pass("ip6.dst == 2001:db8::10 && udp.dst == 53 && ip6.src == {2001:db8:1::/64}"),
		}},
		{"family without ranges is closed", testSourceVIPv6, []netip.Prefix{v4}, []ovs.LoadBalancerIngressGuard{
			drop("ip6.dst == 2001:db8::10 && tcp.dst == 443"),
			drop("ip6.dst == 2001:db8::10 && udp.dst == 53"),
		}},
		{"default route opens the family", testSourceVIPv4, []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), v4}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guards, err := sourceRangeGuards("external", tc.vip, ports, tc.ranges)
			require.NoError(t, err)
			require.Equal(t, tc.want, guards)
		})
	}
}

func TestRouterLBRuleSourceRangesLifecycle(t *testing.T) {
	ctrl, nb, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, testSourceVIPs)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	require.Empty(t, listSourceGuards(t, nb))

	setTestSourceRanges(svc, testSourceRangeV4)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	require.ElementsMatch(t, []sourceGuard{
		{32701, "pass", "ip4.dst == 192.0.2.10 && tcp.dst == 80 && ip4.src == {198.51.100.0/24}"},
		{32700, "drop", "ip4.dst == 192.0.2.10 && tcp.dst == 80"},
		{32700, "drop", "ip6.dst == 2001:db8::10 && tcp.dst == 80"},
	}, listSourceGuards(t, nb))

	setTestSourceRanges(svc, testSourceRangeV4+","+testSourceRangeV6)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	require.Len(t, listSourceGuards(t, nb), 4)

	setRouterLBRuleSourceFilter(svc, nil, "subnet")
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	require.Empty(t, listSourceGuards(t, nb))
}

func TestRouterLBRuleSourceRangesFailClosed(t *testing.T) {
	for name, mutate := range map[string]func(*corev1.Service){
		"missing switch":  func(svc *corev1.Service) { svc.Annotations[util.RouterLBRuleExternalSubnetAnnotation] = "missing" },
		"no switch":       func(svc *corev1.Service) { delete(svc.Annotations, util.RouterLBRuleExternalSubnetAnnotation) },
		"tampered ranges": func(svc *corev1.Service) { setTestSourceRanges(svc, "0.0.0.0/0} || ip4") },
	} {
		t.Run(name, func(t *testing.T) {
			ctrl, nb, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, testSourceVIPv4)
			// The fixture publishes the VIP once, so start again without it.
			require.NoError(t, nb.ReconcileLoadBalancers(newServiceLoadBalancerReconciliation(svc).batch))
			setTestSourceRanges(svc, testSourceRangeV4)
			mutate(svc)
			require.Error(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
			lbs, err := nb.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
			require.NoError(t, err)
			require.Empty(t, lbs, "the VIP must not be published without its filter")
		})
	}
}

func TestRouterLBRuleIngressGuardGC(t *testing.T) {
	ctrl, nb, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, testSourceVIPs)
	setTestSourceRanges(svc, testSourceRangeV4)
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	ctrl.config.EnableOvnLB = true
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	ctrl.routerLBRuleLister = kubeovnlister.NewRouterLBRuleLister(indexer)
	require.NoError(t, indexer.Add(&kubeovnv1.RouterLBRule{Name: "rlr1", UID: "rlr-uid"}))

	require.NoError(t, ctrl.gcServiceNodePortIngressGuards(nil))
	require.NoError(t, ctrl.gcRouterLBRuleIngressGuards())
	require.Len(t, listSourceGuards(t, nb), 3, "guards of a live rule must survive GC")

	require.NoError(t, indexer.Update(&kubeovnv1.RouterLBRule{Name: "rlr1", UID: "recreated-uid"}))
	require.NoError(t, ctrl.gcRouterLBRuleIngressGuards())
	require.Empty(t, listSourceGuards(t, nb))
	lbs, err := nb.ListLoadBalancers(serviceScopedLBOwner(svc).ownsLoadBalancer)
	require.NoError(t, err)
	require.Empty(t, lbs, "the LB and its guards must be removed together")
}

func TestHandleRouterLBRuleSourceRanges(t *testing.T) {
	rlr := &kubeovnv1.RouterLBRule{
		Name: "rlr1",
		Spec: kubeovnv1.RouterLBRuleSpec{
			OvnEip: "eip1", Vpc: "vpc1",
			Ports: []kubeovnv1.RouterLBRulePort{{Name: "http", Port: 80, TargetPort: 8080, Protocol: "TCP"}},
		},
	}
	newController := func(t *testing.T, ranges ...string) *fakeController {
		rule := rlr.DeepCopy()
		rule.Spec.SourceRanges = ranges
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			RouterLBRules: []*kubeovnv1.RouterLBRule{rule},
			OvnEips: []*kubeovnv1.OvnEip{
				{Name: "eip1", Spec: kubeovnv1.OvnEipSpec{Type: util.OvnEipTypeNAT, ExternalSubnet: "pubnet"}, Status: kubeovnv1.OvnEipStatus{V4Ip: testSourceVIPv4}},
				{Name: "vpc1-pubnet", Spec: kubeovnv1.OvnEipSpec{Type: util.OvnEipTypeLRP, ExternalSubnet: "pubnet"}, Status: kubeovnv1.OvnEipStatus{Ready: true}},
			},
			Vpcs: []*kubeovnv1.Vpc{{Name: "vpc1"}},
		})
		require.NoError(t, err)
		return fc
	}
	validated := func(t *testing.T, fc *fakeController) *kubeovnv1.Condition {
		rule, err := fc.fakeController.config.KubeOvnClient.KubeovnV1().RouterLBRules().Get(context.Background(), "rlr1", metav1.GetOptions{})
		require.NoError(t, err)
		conditions := kubeovnv1.Conditions(rule.Status.Conditions)
		return conditions.GetCondition(kubeovnv1.Validated)
	}

	t.Run("valid ranges are published", func(t *testing.T) {
		fc := newController(t, "198.51.100.9/24")
		require.NoError(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
		svc, err := fc.kubeClient.CoreV1().Services(metav1.NamespaceDefault).Get(context.Background(), "rlr-rlr1", metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, testSourceRangeV4, svc.Annotations[util.RouterLBRuleSourceRangesAnnotation])
		require.Equal(t, "pubnet", svc.Annotations[util.RouterLBRuleExternalSubnetAnnotation])
		require.Equal(t, corev1.ConditionTrue, validated(t, fc).Status)
	})

	t.Run("invalid ranges create nothing", func(t *testing.T) {
		fc := newController(t, testSourceRangeV4, "not-a-cidr")
		require.NoError(t, fc.fakeController.handleAddOrUpdateRouterLBRule("rlr1"))
		svcs, err := fc.kubeClient.CoreV1().Services(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		require.Empty(t, svcs.Items)
		condition := validated(t, fc)
		require.Equal(t, corev1.ConditionFalse, condition.Status)
		require.Contains(t, condition.Message, "not-a-cidr")
	})
}

func TestSetRouterLBRuleSourceFilter(t *testing.T) {
	ranges := []netip.Prefix{netip.MustParsePrefix(testSourceRangeV4)}
	oldSvc := &corev1.Service{Annotations: map[string]string{"keep": "me"}}
	newSvc := oldSvc.DeepCopy()
	setRouterLBRuleSourceFilter(newSvc, ranges, "external")
	require.True(t, routerLBRuleSourceFilterChanged(oldSvc, newSvc))
	setRouterLBRuleSourceFilter(newSvc, nil, "external")
	require.Equal(t, oldSvc.Annotations, newSvc.Annotations)
	require.False(t, routerLBRuleSourceFilterChanged(oldSvc, newSvc))
}
