package controller

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func healthCheckOptionAnnotations(interval, timeout, successCount, failureCount string) map[string]string {
	return map[string]string{
		util.ServiceHealthCheckIntervalAnnotation:     interval,
		util.ServiceHealthCheckTimeoutAnnotation:      timeout,
		util.ServiceHealthCheckSuccessCountAnnotation: successCount,
		util.ServiceHealthCheckFailureCountAnnotation: failureCount,
	}
}

func requireHealthCheckOptionAnnotations(t *testing.T, svc *corev1.Service, want map[string]string) {
	t.Helper()
	got := make(map[string]string)
	for _, key := range util.ServiceHealthCheckOptionAnnotations {
		if value, ok := svc.Annotations[key]; ok {
			got[key] = value
		}
	}
	require.Equal(t, want, got)
}

func TestLBHealthCheckOptionsCoverSharedAnnotationKeys(t *testing.T) {
	require.Len(t, lbHealthCheckOptions, len(util.ServiceHealthCheckOptionAnnotations))
	for _, key := range util.ServiceHealthCheckOptionAnnotations {
		require.Contains(t, lbHealthCheckOptions, key)
	}
}

func TestGenerateHeadlessServiceHealthCheckOptions(t *testing.T) {
	slr := &kubeovnv1.SwitchLBRule{
		Name: "slr", UID: "slr-uid",
		Spec: kubeovnv1.SwitchLBRuleSpec{
			Vip:       "10.0.0.10",
			Namespace: metav1.NamespaceDefault,
			Selector:  []string{"app:web"},
			Ports:     []kubeovnv1.SwitchLBRulePort{{Name: "tcp", Port: 80, TargetPort: 8080, Protocol: "TCP"}},
		},
	}

	svc := generateHeadlessService(slr, nil)
	requireHealthCheckOptionAnnotations(t, svc, map[string]string{})

	slr.Spec.HealthCheck = &kubeovnv1.LBRuleHealthCheck{Interval: 7, Timeout: 30, SuccessCount: 2, FailureCount: 4}
	svc = generateHeadlessService(slr, svc)
	requireHealthCheckOptionAnnotations(t, svc, healthCheckOptionAnnotations("7", "30", "2", "4"))

	// Zero fields use the defaults, e.g. when the CRD defaults were not applied.
	slr.Spec.HealthCheck = &kubeovnv1.LBRuleHealthCheck{Interval: 9}
	svc = generateHeadlessService(slr, svc)
	requireHealthCheckOptionAnnotations(t, svc, healthCheckOptionAnnotations("9", "20", "3", "3"))

	slr.Spec.HealthCheck = nil
	svc = generateHeadlessService(slr, svc)
	requireHealthCheckOptionAnnotations(t, svc, map[string]string{})
	require.Equal(t, "10.0.0.10", svc.Annotations[util.SwitchLBRuleVipsAnnotation])
}

func TestGenerateRlrHeadlessServiceHealthCheckOptions(t *testing.T) {
	rlr := &kubeovnv1.RouterLBRule{
		Name: "rlr", UID: "rlr-uid",
		Spec: kubeovnv1.RouterLBRuleSpec{
			Vpc:      "vpc1",
			OvnEip:   "eip1",
			Selector: []string{"app:web"},
			Ports:    []kubeovnv1.RouterLBRulePort{{Name: "tcp", Port: 80, TargetPort: 8080, Protocol: "TCP"}},
		},
	}

	svc := generateRlrHeadlessService(rlr, nil, "rlr-rlr", metav1.NamespaceDefault, "10.0.0.1")
	requireHealthCheckOptionAnnotations(t, svc, map[string]string{})
	unchanged := generateRlrHeadlessService(rlr, svc, "rlr-rlr", metav1.NamespaceDefault, "10.0.0.1")
	require.Equal(t, svc.Annotations, unchanged.Annotations, "a rule without healthCheck must not change its Service annotations")

	rlr.Spec.HealthCheck = &kubeovnv1.LBRuleHealthCheck{Interval: 7, Timeout: 30, SuccessCount: 2, FailureCount: 4}
	svc = generateRlrHeadlessService(rlr, svc, "rlr-rlr", metav1.NamespaceDefault, "10.0.0.1")
	requireHealthCheckOptionAnnotations(t, svc, healthCheckOptionAnnotations("7", "30", "2", "4"))

	rlr.Spec.HealthCheck.FailureCount = 6
	svc = generateRlrHeadlessService(rlr, svc, "rlr-rlr", metav1.NamespaceDefault, "10.0.0.1")
	requireHealthCheckOptionAnnotations(t, svc, healthCheckOptionAnnotations("7", "30", "2", "6"))

	// The generator merges annotations into the old Service, so removal must be explicit.
	rlr.Spec.HealthCheck = nil
	svc = generateRlrHeadlessService(rlr, svc, "rlr-rlr", metav1.NamespaceDefault, "10.0.0.1")
	requireHealthCheckOptionAnnotations(t, svc, map[string]string{})
	require.Equal(t, "10.0.0.1", svc.Annotations[util.RouterLBRuleVipsAnnotation])
}

func TestServiceHealthCheckOptions(t *testing.T) {
	newService := func(kind string, annotations map[string]string) *corev1.Service {
		svc := &corev1.Service{Namespace: metav1.NamespaceDefault, Annotations: annotations}
		switch kind {
		case switchLBRuleLBOwnerKind:
			svc.Name = generateSvcName("rule")
		case routerLBRuleLBOwnerKind:
			svc.Name = generateRlrSvcName("rule")
		default:
			svc.Name = "plain"
		}
		setServiceScopedLBOwner(svc, kind, "rule", "rule-uid")
		return svc
	}
	options := func(interval, timeout, successCount, failureCount string) map[string]string {
		return map[string]string{
			ovs.LoadBalancerHealthCheckOptionInterval:     interval,
			ovs.LoadBalancerHealthCheckOptionTimeout:      timeout,
			ovs.LoadBalancerHealthCheckOptionSuccessCount: successCount,
			ovs.LoadBalancerHealthCheckOptionFailureCount: failureCount,
		}
	}

	tests := []struct {
		name        string
		kind        string
		annotations map[string]string
		want        map[string]string
	}{
		{
			name: "switch lb rule without annotations uses defaults",
			kind: switchLBRuleLBOwnerKind,
			want: ovs.DefaultLoadBalancerHealthCheckOptions(),
		},
		{
			name:        "switch lb rule valid annotations",
			kind:        switchLBRuleLBOwnerKind,
			annotations: healthCheckOptionAnnotations("7", "30", "2", "4"),
			want:        options("7", "30", "2", "4"),
		},
		{
			name:        "router lb rule valid annotations at the bounds",
			kind:        routerLBRuleLBOwnerKind,
			annotations: healthCheckOptionAnnotations("3600", "1", "1", "100000"),
			want:        options("3600", "1", "1", "100000"),
		},
		{
			name:        "partial annotations use defaults for missing keys",
			kind:        routerLBRuleLBOwnerKind,
			annotations: map[string]string{util.ServiceHealthCheckTimeoutAnnotation: "40"},
			want:        options("5", "40", "3", "3"),
		},
		{
			name:        "invalid annotations fall back per key",
			kind:        switchLBRuleLBOwnerKind,
			annotations: healthCheckOptionAnnotations("3601", "abc", "0", "4"),
			want:        options("5", "20", "3", "4"),
		},
		{
			name:        "negative and empty values fall back",
			kind:        switchLBRuleLBOwnerKind,
			annotations: healthCheckOptionAnnotations("-1", "", "2", "99999999999"),
			want:        options("5", "20", "2", "3"),
		},
		{
			name:        "plain service ignores annotations",
			kind:        serviceLBOwnerKind,
			annotations: healthCheckOptionAnnotations("7", "30", "2", "4"),
			want:        ovs.DefaultLoadBalancerHealthCheckOptions(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, serviceHealthCheckOptions(newService(tt.kind, tt.annotations)))
		})
	}
}

func TestServiceHealthCheckOptionsChanged(t *testing.T) {
	newService := func(owned bool, annotations map[string]string) *corev1.Service {
		svc := &corev1.Service{Name: "plain", Namespace: metav1.NamespaceDefault, Annotations: annotations}
		if owned {
			svc.Name = generateSvcName("slr")
			setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "slr", "slr-uid")
		}
		return svc
	}
	configured := healthCheckOptionAnnotations("7", "30", "2", "4")

	tests := []struct {
		name            string
		oldOwned        bool
		newOwned        bool
		oldAnnotations  map[string]string
		newAnnotations  map[string]string
		expectedChanged bool
	}{
		{name: "plain service annotation change is ignored", newAnnotations: configured},
		{name: "rule service without change", oldOwned: true, newOwned: true, oldAnnotations: configured, newAnnotations: maps.Clone(configured)},
		{name: "rule service annotation added", oldOwned: true, newOwned: true, newAnnotations: configured, expectedChanged: true},
		{name: "rule service annotation removed", oldOwned: true, newOwned: true, oldAnnotations: configured, expectedChanged: true},
		{name: "service adopted by rule", newOwned: true, newAnnotations: configured, expectedChanged: true},
		{name: "service released by rule", oldOwned: true, oldAnnotations: configured, expectedChanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldSvc := newService(tt.oldOwned, tt.oldAnnotations)
			newSvc := newService(tt.newOwned, tt.newAnnotations)
			require.Equal(t, tt.expectedChanged, serviceHealthCheckOptionsChanged(oldSvc, newSvc))
		})
	}
}

func TestEnqueueUpdateServiceHealthCheckOptionChange(t *testing.T) {
	tests := []struct {
		name        string
		ruleOwned   bool
		expectedLen int
	}{
		{name: "rule owned service reconciles", ruleOwned: true, expectedLen: 1},
		{name: "plain service annotation-only edit is ignored"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldSvc := &corev1.Service{
				Name:            "plain",
				Namespace:       metav1.NamespaceDefault,
				ResourceVersion: "1",
				Annotations:     map[string]string{},
				Spec: corev1.ServiceSpec{
					Type:      corev1.ServiceTypeClusterIP,
					ClusterIP: corev1.ClusterIPNone,
					Ports:     []corev1.ServicePort{{Name: "tcp", Port: 80, Protocol: corev1.ProtocolTCP}},
				},
			}
			if tt.ruleOwned {
				oldSvc.Name = generateRlrSvcName("rlr")
				oldSvc.Annotations[util.RouterLBRuleVipsAnnotation] = "192.0.2.10"
				setServiceScopedLBOwner(oldSvc, routerLBRuleLBOwnerKind, "rlr", "rlr-uid")
			}
			newSvc := oldSvc.DeepCopy()
			newSvc.ResourceVersion = "2"
			newSvc.Annotations[util.ServiceHealthCheckIntervalAnnotation] = "7"

			c := &Controller{
				config:                        &Configuration{EnableOvnLB: true},
				updateServiceQueue:            newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil),
				addOrUpdateEndpointSliceQueue: newTypedRateLimitingQueue[string]("UpdateEndpointSlice", nil),
			}
			t.Cleanup(c.updateServiceQueue.ShutDown)
			t.Cleanup(c.addOrUpdateEndpointSliceQueue.ShutDown)

			c.enqueueUpdateService(oldSvc, newSvc)
			require.Equal(t, tt.expectedLen, c.updateServiceQueue.Len())
			require.Equal(t, tt.expectedLen, c.addOrUpdateEndpointSliceQueue.Len())
		})
	}
}

func TestRouterLBRuleHealthCheckReconcileAppliesOptionsInPlace(t *testing.T) {
	ctrl, nbClient, svc, endpoints := routerLBRuleHealthCheckReconcileFixture(t, "192.0.2.100")
	healthChecks, err := nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, ovs.DefaultLoadBalancerHealthCheckOptions(), healthChecks[0].Options)
	uuid := healthChecks[0].UUID

	maps.Copy(svc.Annotations, healthCheckOptionAnnotations("7", "30", "2", "4"))
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, uuid, healthChecks[0].UUID, "options must be updated in place")
	require.Equal(t, map[string]string{"interval": "7", "timeout": "30", "success_count": "2", "failure_count": "4"}, healthChecks[0].Options)

	for _, key := range util.ServiceHealthCheckOptionAnnotations {
		delete(svc.Annotations, key)
	}
	require.NoError(t, ctrl.reconcileServiceEndpointSlices(svc, endpoints))
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, uuid, healthChecks[0].UUID)
	require.Equal(t, ovs.DefaultLoadBalancerHealthCheckOptions(), healthChecks[0].Options)
}

func TestServiceEndpointVIPPerVIPPathAppliesHealthCheckOptions(t *testing.T) {
	ctrl, nbClient, svc, _ := serviceLBReconcileFixture(t, corev1.ServiceTypeClusterIP, false)
	ctrl.OVNNbClient = serviceLBCompatibilityClient{NbClient: nbClient}
	const lbName, vip, backend = "legacy-hc-options", "10.96.0.10:80", "10.0.0.2:8080"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.LoadBalancerAddVip(lbName, vip, backend))
	require.NoError(t, nbClient.LoadBalancerAddHealthCheck(lbName, vip, false, map[string]string{"10.0.0.2": "backend.default:10.0.0.254"}, nil, nil))
	_, created, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
	require.NoError(t, err)

	configured := map[string]string{"interval": "7", "timeout": "30", "success_count": "2", "failure_count": "4"}
	ctx := &endpointSliceReconcileContext{
		service: svc, vpc: &kubeovnv1.Vpc{Name: "vpc"},
		desiredScopedVIPs: make(map[string]set.Set[string]),
	}
	state := &serviceEndpointVIPState{
		lb: lbName, vip: vip, port: svc.Spec.Ports[0], backends: []string{backend},
		mapping: IPPortMapping{"10.0.0.2": "backend.default:10.0.0.254"}, healthCheck: true,
		healthCheckOptions: configured,
	}
	require.NoError(t, ctrl.addServiceEndpointVIP(ctx, state))
	_, updated, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
	require.NoError(t, err)
	require.Equal(t, created.UUID, updated.UUID, "options must be updated in place")
	require.Equal(t, configured, updated.Options)
}
