package controller

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func Test_getIPFamilies(t *testing.T) {
	tests := []struct {
		name                 string
		vip                  string
		expectedFamilies     []corev1.IPFamily
		expectedFamilyPolicy corev1.IPFamilyPolicy
	}{
		{
			name:                 "IPv4 VIP",
			vip:                  "10.0.0.0",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "IPv6 VIP",
			vip:                  "fd00::1",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "IPv6/v4 VIP",
			vip:                  "fd00::1,10.0.0.0",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicyPreferDualStack,
		},
		{
			name:                 "IPv4/v6 VIP",
			vip:                  "10.0.0.0,fd00::1",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicyPreferDualStack,
		},
		{
			name:                 "Many v4 VIP",
			vip:                  "10.0.0.0,10.0.0.1,10.0.0.2",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "Many v6 VIP",
			vip:                  "fd00::1,fd00::2,fd00::3",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
		{
			name:                 "Many v6/v4 VIP",
			vip:                  "fd00::1,fd00::2,fd00::3,10.0.0.0,10.0.0.1,10.0.0.2",
			expectedFamilies:     []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
			expectedFamilyPolicy: corev1.IPFamilyPolicyPreferDualStack,
		},
		{
			name:                 "Invalid",
			vip:                  "invalid",
			expectedFamilies:     []corev1.IPFamily{},
			expectedFamilyPolicy: corev1.IPFamilyPolicySingleStack,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			families, policy := getIPFamilies(tt.vip)

			if !reflect.DeepEqual(families, tt.expectedFamilies) {
				t.Errorf("Expected families %v, but got %v", tt.expectedFamilies, families)
			}

			if policy != tt.expectedFamilyPolicy {
				t.Errorf("Expected familyPolicy %s, but got %s", tt.expectedFamilyPolicy, policy)
			}
		})
	}
}

func TestGenerateHeadlessServiceExplicitEndpointsHasNoSelector(t *testing.T) {
	slr := &kubeovnv1.SwitchLBRule{
		Name: "slr", Namespace: "default",
		Spec: kubeovnv1.SwitchLBRuleSpec{
			Vip:       "10.0.0.10",
			Endpoints: []string{"10.0.0.2"},
			Ports: []kubeovnv1.SwitchLBRulePort{{
				Name: "tcp", Port: 80, TargetPort: 80, Protocol: "TCP",
			}},
		},
	}

	service := generateHeadlessService(slr, nil)
	if service.Spec.Selector != nil {
		t.Fatalf("explicit endpoint service selector = %#v, want nil", service.Spec.Selector)
	}
	ref := metav1.GetControllerOf(service)
	if ref == nil || ref.Kind != util.KindSwitchLBRule || ref.Name != slr.Name {
		t.Fatalf("generated service controller = %#v", ref)
	}
}

func TestHandleAddOrUpdateSwitchLBRuleClearsSelectorBeforeEndpoints(t *testing.T) {
	service := &corev1.Service{
		Name: "slr-static", Namespace: metav1.NamespaceDefault,
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
			Selector:  map[string]string{"app": "stale"},
			Type:      corev1.ServiceTypeClusterIP,
		},
	}
	slr := &kubeovnv1.SwitchLBRule{
		Name: "static", UID: "slr-uid",
		Spec: kubeovnv1.SwitchLBRuleSpec{
			Namespace: metav1.NamespaceDefault,
			Vip:       "10.0.0.10",
			Selector:  []string{"app:stale"},
			Endpoints: []string{"10.0.0.2"},
			Ports:     []kubeovnv1.SwitchLBRulePort{{Name: "http", Port: 80, TargetPort: 80, Protocol: "TCP"}},
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services:      []*corev1.Service{service},
		SwitchLBRules: []*kubeovnv1.SwitchLBRule{slr},
	})
	require.NoError(t, err)
	_, err = fc.kubeClient.DiscoveryV1().EndpointSlices(metav1.NamespaceDefault).Create(
		context.Background(), &discoveryv1.EndpointSlice{
			Name:      "stale-slice",
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: service.Name,
				discoveryv1.LabelManagedBy:   "endpointslice-controller.k8s.io",
			},
		}, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	require.NoError(t, fc.fakeController.handleAddOrUpdateSwitchLBRule(slr.Name))
	cachedRule, err := fc.fakeController.switchLBRuleLister.Get(slr.Name)
	require.NoError(t, err)
	require.Equal(t, []string{"app:stale"}, cachedRule.Spec.Selector)

	updatedService, err := fc.fakeController.config.KubeClient.CoreV1().Services(metav1.NamespaceDefault).Get(
		context.Background(), service.Name, metav1.GetOptions{},
	)
	require.NoError(t, err)
	require.Nil(t, updatedService.Spec.Selector)

	serviceUpdateIndex, endpointsCreateIndex := -1, -1
	for i, action := range fc.kubeClient.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "services" {
			serviceUpdateIndex = i
		}
		if action.GetVerb() == "create" && action.GetResource().Resource == "endpoints" {
			endpointsCreateIndex = i
		}
	}
	require.GreaterOrEqual(t, serviceUpdateIndex, 0)
	require.GreaterOrEqual(t, endpointsCreateIndex, 0)
	require.Less(t, serviceUpdateIndex, endpointsCreateIndex)
}

func TestFilterServiceEndpointSlicesIgnoresStaleSelectorSlices(t *testing.T) {
	service := &corev1.Service{Spec: corev1.ServiceSpec{Selector: nil}}
	selectorSlice := &discoveryv1.EndpointSlice{Labels: map[string]string{
		discoveryv1.LabelManagedBy:   "endpointslice-controller.k8s.io",
		discoveryv1.LabelServiceName: "svc",
	}}
	mirrorSlice := &discoveryv1.EndpointSlice{Labels: map[string]string{
		discoveryv1.LabelManagedBy:   "endpointslicemirror-controller.k8s.io",
		discoveryv1.LabelServiceName: "svc",
	}}

	filtered := filterServiceEndpointSlices(service, []*discoveryv1.EndpointSlice{selectorSlice, mirrorSlice})
	require.Equal(t, []*discoveryv1.EndpointSlice{mirrorSlice}, filtered)

	service.Spec.Selector = map[string]string{"app": "backend"}
	require.Equal(t, []*discoveryv1.EndpointSlice{selectorSlice, mirrorSlice}, filterServiceEndpointSlices(service, []*discoveryv1.EndpointSlice{selectorSlice, mirrorSlice}))
}

func Test_setUserDefinedNetwork(t *testing.T) {
	tests := []struct {
		name    string
		service *corev1.Service
		slr     *kubeovnv1.SwitchLBRule
		result  *corev1.Service
	}{
		{
			name:    "Propagate VPC",
			service: &corev1.Service{},
			slr: &kubeovnv1.SwitchLBRule{
				Annotations: map[string]string{
					util.LogicalRouterAnnotation: "test",
				},
			},
			result: &corev1.Service{
				Annotations: map[string]string{
					util.LogicalRouterAnnotation: "test",
					util.VpcAnnotation:           "test",
				},
			},
		},
		{
			name:    "Propagate Subnet",
			service: &corev1.Service{},
			slr: &kubeovnv1.SwitchLBRule{
				Annotations: map[string]string{
					util.LogicalSwitchAnnotation: "test",
				},
			},
			result: &corev1.Service{
				Annotations: map[string]string{
					util.LogicalSwitchAnnotation: "test",
				},
			},
		},
		{
			name:    "Propagate VPC/Subnet",
			service: &corev1.Service{},
			slr: &kubeovnv1.SwitchLBRule{
				Annotations: map[string]string{
					util.LogicalRouterAnnotation: "test1",
					util.LogicalSwitchAnnotation: "test2",
				},
			},
			result: &corev1.Service{
				Annotations: map[string]string{
					util.LogicalRouterAnnotation: "test1",
					util.LogicalSwitchAnnotation: "test2",
					util.VpcAnnotation:           "test1",
				},
			},
		},
		{
			name: "Remove stale VPC/subnet",
			service: &corev1.Service{Annotations: map[string]string{
				util.LogicalRouterAnnotation: "old-vpc",
				util.LogicalSwitchAnnotation: "old-subnet",
				util.VpcAnnotation:           "old-vpc",
			}},
			slr:    &kubeovnv1.SwitchLBRule{},
			result: &corev1.Service{Annotations: map[string]string{}},
		},
		{
			name:    "Propagate nothing",
			service: &corev1.Service{},
			slr:     &kubeovnv1.SwitchLBRule{},
			result:  &corev1.Service{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setUserDefinedNetwork(tt.service, tt.slr)

			if !reflect.DeepEqual(*tt.service, *tt.result) {
				t.Errorf("Expected service %v, but got %v", *tt.service, *tt.result)
			}
		})
	}
}

// setupHandleDelSLRTest creates a fakeController with a VPC (with LB names in Status)
// and a Service (with subnet/VPC annotations) pre-populated in both the informer cache
// and the fake API client.  It also creates a VIP CR so we can verify deletion.
func setupHandleDelSLRTest(t *testing.T, vpcName, subnetName, slrName, namespace, tcpLBName string) *fakeController {
	t.Helper()
	vpc := &kubeovnv1.Vpc{
		Name: vpcName,
		Status: kubeovnv1.VpcStatus{
			TCPLoadBalancer: tcpLBName,
		},
	}
	svcName := generateSvcName(slrName)
	svc := &corev1.Service{
		Name:      svcName,
		Namespace: namespace,
		UID:       "slr-owner-uid",
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation: subnetName,
			util.VpcAnnotation:           vpcName,
		},
	}
	setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, slrName, "slr-owner-uid")
	// Load fixtures before starting informers. Mixing API creates with manual
	// store writes lets a queued Added event overwrite later cache mutations.
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:     []*kubeovnv1.Vpc{vpc},
		Services: []*corev1.Service{svc},
		Vips:     []*kubeovnv1.Vip{{Name: subnetName}},
	})
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil).AnyTimes()

	return fc
}

func Test_handleDelSwitchLBRule(t *testing.T) {
	t.Parallel()

	const (
		vpcName    = "test-vpc"
		subnetName = "test-subnet"
		slrName    = "test-slr"
		namespace  = "default"
		lbhcUUID1  = "lbhc-uuid-1"
		lbhcUUID2  = "lbhc-uuid-2"
		vip1       = "10.0.0.1:8080"
		vip2       = "10.0.0.2:8082"
		tcpLBName  = "vpc-test-tcp-load"
		ownerUID   = "slr-owner-uid"
	)

	t.Run("orphaned LBHC with no LB references should be cleaned up", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		// First call: find LBHC matching the VIP
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(
			[]ovnnb.LoadBalancerHealthCheck{{
				UUID:        lbhcUUID1,
				Vip:         vip1,
				ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName},
			}}, nil,
		)
		// No LB references this LBHC (orphaned)
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{}, nil)
		// Expect LBHC to be deleted
		fc.mockOvnClient.EXPECT().DeleteLoadBalancerHealthChecks(gomock.Any()).Return(nil)
		// Second call: after LBHC deletion, no more LBHCs for this subnet
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{}, nil)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, UID: ownerUID, Vips: []string{vip1}}
		err := fc.fakeController.handleDelSwitchLBRule(info)
		require.NoError(t, err)

		// VIP should have been deleted
		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "VIP %s should have been deleted", subnetName)
	})

	t.Run("LBHC referenced by owner LB should be cleaned up", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(
			[]ovnnb.LoadBalancerHealthCheck{{
				UUID:        lbhcUUID1,
				Vip:         vip1,
				ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName},
			}}, nil,
		)
		// The resource-scoped LB owned by this SLR references this LBHC.
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(
			[]ovnnb.LoadBalancer{{
				Name:        tcpLBName,
				HealthCheck: []string{lbhcUUID1},
				ExternalIDs: map[string]string{
					serviceLBOwnerExternalID: "slr-owner-uid",
					serviceLBOwnerKindID:     switchLBRuleLBOwnerKind,
					serviceLBNamespaceID:     namespace,
					serviceLBNameExternalID:  slrName,
					serviceLBVersionID:       serviceLBVersion,
				},
			}}, nil,
		)
		fc.mockOvnClient.EXPECT().LoadBalancerDeleteHealthCheck(tcpLBName, lbhcUUID1).Return(nil)
		fc.mockOvnClient.EXPECT().LoadBalancerDeleteIPPortMapping(tcpLBName, vip1).Return(nil)
		fc.mockOvnClient.EXPECT().DeleteLoadBalancerHealthChecks(gomock.Any()).Return(nil)
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{}, nil)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, UID: ownerUID, Vips: []string{vip1}}
		err := fc.fakeController.handleDelSwitchLBRule(info)
		require.NoError(t, err)

		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "VIP %s should have been deleted", subnetName)
	})

	t.Run("forged live service owner uid skips stale cleanup", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		svc, err := fc.fakeController.servicesLister.Services(namespace).Get(generateSvcName(slrName))
		require.NoError(t, err)
		tampered := svc.DeepCopy()
		ref := metav1.GetControllerOfNoCopy(tampered)
		require.NotNil(t, ref)
		ref.UID = "other-rule-uid"
		require.EqualValues(t, "other-rule-uid", metav1.GetControllerOf(tampered).UID)
		_, err = fc.fakeController.config.KubeClient.CoreV1().Services(namespace).Update(t.Context(), tampered, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			cached, err := fc.fakeController.servicesLister.Services(namespace).Get(tampered.Name)
			if err != nil {
				return false
			}
			owner := metav1.GetControllerOf(cached)
			return owner != nil && owner.UID == ref.UID
		}, fakeInformerTimeout, time.Millisecond, "handler must observe the forged owner")

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, UID: ownerUID, Vips: []string{vip1}}
		require.NoError(t, fc.fakeController.handleDelSwitchLBRule(info))
	})

	t.Run("LBHC referenced by another owner LB should not be cleaned up", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(
			[]ovnnb.LoadBalancerHealthCheck{{
				UUID:        lbhcUUID1,
				Vip:         vip1,
				ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName},
			}}, nil,
		)
		// LB from a DIFFERENT VPC references this LBHC
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(
			[]ovnnb.LoadBalancer{{
				Name:        "vpc-other-tcp-load",
				HealthCheck: []string{lbhcUUID1},
			}}, nil,
		)
		// No DeleteLoadBalancerHealthChecks expected (LBHC belongs to other VPC)
		// Fallback path: vips empty → uses service annotation subnet, then checks remaining LBHCs
		// The LBHC still exists for this subnet, so VIP is not deleted
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(
			[]ovnnb.LoadBalancerHealthCheck{{
				UUID:        lbhcUUID1,
				Vip:         vip1,
				ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName},
			}}, nil,
		)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, UID: ownerUID, Vips: []string{vip1}}
		err := fc.fakeController.handleDelSwitchLBRule(info)
		require.NoError(t, err)

		// VIP should still exist
		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.NoError(t, err, "VIP %s should still exist (other VPC owns the LBHC)", subnetName)
	})

	t.Run("no LBHC found should fallback to service annotation subnet", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		// No LBHCs found at all
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{}, nil)
		// Fallback: no LBHC for subnet after deletion check
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{}, nil)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, UID: ownerUID, Vips: []string{vip1}}
		err := fc.fakeController.handleDelSwitchLBRule(info)
		require.NoError(t, err)

		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "VIP %s should have been deleted via fallback path", subnetName)
	})

	t.Run("service missing from lister falls back to info.Subnet", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		// Simulate a racing service-delete event that removed the backing service
		// from both the informer cache and the API before the SLR delete worker ran.
		svcName := generateSvcName(slrName)
		require.NoError(t, fc.fakeController.config.KubeClient.CoreV1().Services(namespace).Delete(t.Context(), svcName, metav1.DeleteOptions{}))
		require.Eventually(t, func() bool {
			_, err := fc.fakeController.servicesLister.Services(namespace).Get(svcName)
			return k8serrors.IsNotFound(err)
		}, fakeInformerTimeout, 10*time.Millisecond)

		// With no LBHC matching info.Vips and the service gone, the handler must
		// still clean up the VIP via the subnet recorded on info.Subnet.
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{}, nil)
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{}, nil)

		info := &SwitchLBRuleInfo{
			Name:      slrName,
			Namespace: namespace,
			UID:       ownerUID,
			Subnet:    subnetName,
			Vips:      []string{vip1},
		}
		err := fc.fakeController.handleDelSwitchLBRule(info)
		require.NoError(t, err)

		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "VIP %s should have been deleted via info.Subnet fallback", subnetName)
	})

	t.Run("service missing from lister still honours info.VPC scoping", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		svcName := generateSvcName(slrName)
		require.NoError(t, fc.fakeController.config.KubeClient.CoreV1().Services(namespace).Delete(t.Context(), svcName, metav1.DeleteOptions{}))
		require.Eventually(t, func() bool {
			_, err := fc.fakeController.servicesLister.Services(namespace).Get(svcName)
			return k8serrors.IsNotFound(err)
		}, fakeInformerTimeout, 10*time.Millisecond)

		// Matching LBHC is referenced by a DIFFERENT VPC's LB; without info.VPC the
		// handler would fall back to unscoped deletion and remove a health check
		// that still belongs to another VPC.  With info.VPC set we must skip it.
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(
			[]ovnnb.LoadBalancerHealthCheck{{
				UUID:        lbhcUUID1,
				Vip:         vip1,
				ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName},
			}}, nil,
		)
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(
			[]ovnnb.LoadBalancer{{
				Name:        "vpc-other-tcp-load",
				HealthCheck: []string{lbhcUUID1},
			}}, nil,
		)
		// Fallback VIP-by-subnet lookup still finds the foreign LBHC, so the VIP
		// must stay.
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(
			[]ovnnb.LoadBalancerHealthCheck{{
				UUID:        lbhcUUID1,
				Vip:         vip1,
				ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName},
			}}, nil,
		)

		info := &SwitchLBRuleInfo{
			Name:      slrName,
			Namespace: namespace,
			UID:       ownerUID,
			Subnet:    subnetName,
			VPC:       vpcName,
			Vips:      []string{vip1},
		}
		err := fc.fakeController.handleDelSwitchLBRule(info)
		require.NoError(t, err)

		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.NoError(t, err, "VIP %s should still exist (other VPC owns the LBHC)", subnetName)
	})

	t.Run("multiple orphaned LBHCs for same subnet should all be cleaned up", func(t *testing.T) {
		fc := setupHandleDelSLRTest(t, vpcName, subnetName, slrName, namespace, tcpLBName)

		// Two orphaned LBHCs for the same subnet
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return(
			[]ovnnb.LoadBalancerHealthCheck{
				{UUID: lbhcUUID1, Vip: vip1, ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName}},
				{UUID: lbhcUUID2, Vip: vip2, ExternalIDs: map[string]string{util.SwitchLBRuleSubnet: subnetName}},
			}, nil,
		)
		// Both have no LB references
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{}, nil)
		fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{}, nil)
		// Both should be deleted
		fc.mockOvnClient.EXPECT().DeleteLoadBalancerHealthChecks(gomock.Any()).Return(nil)
		// After deletion, no more LBHCs for this subnet
		fc.mockOvnClient.EXPECT().ListLoadBalancerHealthChecks(gomock.Any()).Return([]ovnnb.LoadBalancerHealthCheck{}, nil)

		info := &SwitchLBRuleInfo{Name: slrName, Namespace: namespace, UID: ownerUID, Vips: []string{vip1, vip2}}
		err := fc.fakeController.handleDelSwitchLBRule(info)
		require.NoError(t, err)

		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), subnetName, metav1.GetOptions{})
		require.True(t, k8serrors.IsNotFound(err), "VIP %s should have been deleted", subnetName)
	})
}

func TestHandleDelSwitchLBRuleSkipsStaleDeleteAfterRecreate(t *testing.T) {
	const (
		ruleName = "recreated-slr"
		ns       = metav1.NamespaceDefault
	)
	current := &kubeovnv1.SwitchLBRule{
		Name: ruleName,
		UID:  "new-uid",
		Spec: kubeovnv1.SwitchLBRuleSpec{
			Namespace: ns,
			Vip:       "10.0.0.10",
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{SwitchLBRules: []*kubeovnv1.SwitchLBRule{current}})
	require.NoError(t, err)

	info := &SwitchLBRuleInfo{Name: ruleName, Namespace: ns, UID: "old-uid", Vips: []string{"10.0.0.10:80"}}
	require.NoError(t, fc.fakeController.handleDelSwitchLBRule(info))

	for _, action := range fc.kubeClient.Actions() {
		require.NotEqual(t, "delete", action.GetVerb(), "stale delete must not delete the recreated Service")
	}
}

func TestHandleDelSwitchLBRuleUsesAPIServerWhenListerIsStale(t *testing.T) {
	const ruleName = "api-current-slr"
	current := &kubeovnv1.SwitchLBRule{
		Name: ruleName,
		UID:  "new-uid",
		Spec: kubeovnv1.SwitchLBRuleSpec{Namespace: metav1.NamespaceDefault},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{SwitchLBRules: []*kubeovnv1.SwitchLBRule{current}})
	require.NoError(t, err)
	require.NoError(t, fc.fakeInformers.switchLBRuleInformer.Informer().GetStore().Delete(current))

	info := &SwitchLBRuleInfo{Name: ruleName, Namespace: metav1.NamespaceDefault, UID: "old-uid"}
	require.NoError(t, fc.fakeController.handleDelSwitchLBRule(info))
}

func TestValidateSwitchLBRuleVIP(t *testing.T) {
	for _, tt := range []struct {
		name    string
		vip     string
		wantErr bool
	}{
		{name: "IPv4", vip: "10.0.0.1"},
		{name: "IPv6", vip: "fd00::1"},
		{name: "IPv4 then IPv6", vip: "10.0.0.1,fd00::1"},
		{name: "IPv6 then IPv4", vip: "fd00::1, 10.0.0.1"},
		{name: "empty", vip: "", wantErr: true},
		{name: "invalid", vip: "web", wantErr: true},
		{name: "two IPv4", vip: "10.0.0.1,10.0.0.2", wantErr: true},
		{name: "two IPv6", vip: "fd00::1,fd00::2", wantErr: true},
		{name: "trailing comma", vip: "10.0.0.1,", wantErr: true},
		{name: "leading comma", vip: ",10.0.0.1", wantErr: true},
		{name: "empty segment", vip: "10.0.0.1,,fd00::1", wantErr: true},
		{name: "three addresses", vip: "10.0.0.1,fd00::1,10.0.0.2", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSwitchLBRuleVIP(tt.vip)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}
