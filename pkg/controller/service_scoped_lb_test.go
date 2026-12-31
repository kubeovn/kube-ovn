package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovnlisters "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnsb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestServiceSessionAffinityTimeout(t *testing.T) {
	tests := []struct {
		name    string
		svc     *corev1.Service
		want    int
		wantErr bool
	}{
		{
			name: "default timeout",
			svc:  &corev1.Service{Namespace: "default", Name: "web", Spec: corev1.ServiceSpec{SessionAffinity: corev1.ServiceAffinityClientIP}},
			want: util.DefaultServiceSessionStickinessTimeout,
		},
		{
			name: "configured timeout",
			svc: &corev1.Service{Namespace: "default", Name: "web", Spec: corev1.ServiceSpec{
				SessionAffinity:       corev1.ServiceAffinityClientIP,
				SessionAffinityConfig: &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: new(int32(10))}},
			}},
			want: 10,
		},
		{
			name: "zero is rejected",
			svc: &corev1.Service{Namespace: "default", Name: "web", Spec: corev1.ServiceSpec{
				SessionAffinity:       corev1.ServiceAffinityClientIP,
				SessionAffinityConfig: &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: new(int32(0))}},
			}},
			wantErr: true,
		},
		{
			name: "value above OVN limit is rejected",
			svc: &corev1.Service{Namespace: "default", Name: "web", Spec: corev1.ServiceSpec{
				SessionAffinity:       corev1.ServiceAffinityClientIP,
				SessionAffinityConfig: &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: new(int32(maxOVNLBSessionTimeout + 1))}},
			}},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := serviceSessionAffinityTimeout(tt.svc)
			if (err != nil) != tt.wantErr {
				t.Fatalf("serviceSessionAffinityTimeout() error = %v, wantErr %t", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Fatalf("serviceSessionAffinityTimeout() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestServiceScopedLBSelectionFields(t *testing.T) {
	svc := &corev1.Service{Spec: corev1.ServiceSpec{SessionAffinity: corev1.ServiceAffinityClientIP}}
	want := []string{ovnnb.LoadBalancerSelectionFieldsIPSrc, ovnnb.LoadBalancerSelectionFieldsIpv6Src}
	for _, protocol := range []corev1.Protocol{corev1.ProtocolUDP, corev1.ProtocolSCTP} {
		if got := serviceScopedLBSelectionFields(svc, protocol, 10, ""); !slices.Equal(got, want) {
			t.Fatalf("serviceScopedLBSelectionFields(%s) = %v, want %v", protocol, got, want)
		}
	}
	if got := serviceScopedLBSelectionFields(svc, corev1.ProtocolTCP, util.DefaultServiceSessionStickinessTimeout, ""); !slices.Equal(got, want) {
		t.Fatalf("serviceScopedLBSelectionFields(default tcp) = %v, want %v", got, want)
	}
	for _, tt := range []struct {
		name       string
		clusterIP  string
		clusterIPs []string
		want       []string
	}{
		{name: "ipv4", clusterIP: "10.96.0.10", want: []string{ovnnb.LoadBalancerSelectionFieldsIPSrc}},
		{name: "ipv6", clusterIP: "fd00:10:96::a", want: []string{ovnnb.LoadBalancerSelectionFieldsIpv6Src}},
		{name: "ipv4 ignores invalid secondary address", clusterIP: "10.96.0.10", clusterIPs: []string{"10.96.0.10", "not-an-ip"}, want: []string{ovnnb.LoadBalancerSelectionFieldsIPSrc}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc.Spec.ClusterIP = tt.clusterIP
			svc.Spec.ClusterIPs = tt.clusterIPs
			if len(svc.Spec.ClusterIPs) == 0 {
				svc.Spec.ClusterIPs = []string{tt.clusterIP}
			}
			if got := serviceScopedLBSelectionFields(svc, corev1.ProtocolUDP, 10, ""); !slices.Equal(got, tt.want) {
				t.Fatalf("serviceScopedLBSelectionFields(%s) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
	svc.Spec.ClusterIPs = []string{"10.96.0.10", "fd00:10:96::a"}
	if got := serviceScopedLBSelectionFields(svc, corev1.ProtocolUDP, 10, ""); !slices.Equal(got, want) {
		t.Fatalf("serviceScopedLBSelectionFields(dual-stack) = %v, want %v", got, want)
	}
	if got := serviceScopedLBSelectionFields(svc, corev1.ProtocolTCP, 10, ""); got != nil {
		t.Fatalf("serviceScopedLBSelectionFields(explicit tcp) = %v, want nil", got)
	}
	svc.Spec.SessionAffinity = corev1.ServiceAffinityNone
	if got := serviceScopedLBSelectionFields(svc, corev1.ProtocolUDP, 10, ""); got != nil {
		t.Fatalf("serviceScopedLBSelectionFields without affinity = %v, want nil", got)
	}
}

func TestEnsureServiceScopedLBAffinityUsesLoadBalancerFamily(t *testing.T) {
	for _, tt := range []struct {
		name         string
		clusterIPs   []string
		ingressIP    string
		annotations  map[string]string
		trafficClass serviceLBTrafficClass
		family       string
		timeout      int32
		noAffinity   bool
		want         []string
	}{
		{name: "ipv6 ingress with ipv4 cluster IP", clusterIPs: []string{"10.96.0.10"}, ingressIP: "fd00::100", trafficClass: serviceLBExternalTraffic, family: "ipv6", want: []string{ovnnb.LoadBalancerSelectionFieldsIpv6Src}},
		{name: "ipv4 ingress with ipv6 cluster IP", clusterIPs: []string{"fd00::10"}, ingressIP: "192.0.2.100", trafficClass: serviceLBExternalTraffic, family: "ipv4", want: []string{ovnnb.LoadBalancerSelectionFieldsIPSrc}},
		{name: "dual stack ipv4 template", clusterIPs: []string{"10.96.0.10", "fd00::10"}, trafficClass: serviceLBInternalTraffic, family: "ipv4", want: []string{ovnnb.LoadBalancerSelectionFieldsIPSrc}},
		{name: "dual stack ipv6 template", clusterIPs: []string{"10.96.0.10", "fd00::10"}, trafficClass: serviceLBInternalTraffic, family: "ipv6", want: []string{ovnnb.LoadBalancerSelectionFieldsIpv6Src}},
		{name: "ipv6 switch rule VIP", clusterIPs: []string{"10.96.0.10"}, annotations: map[string]string{util.SwitchLBRuleVipsAnnotation: "fd00::100"}, trafficClass: serviceLBExternalTraffic, want: []string{ovnnb.LoadBalancerSelectionFieldsIpv6Src}},
		{name: "router rule VIP families", clusterIPs: []string{"10.96.0.10"}, annotations: map[string]string{util.RouterLBRuleVipsAnnotation: "fd00::100, 192.0.2.100"}, trafficClass: serviceLBExternalTraffic, want: []string{ovnnb.LoadBalancerSelectionFieldsIpv6Src, ovnnb.LoadBalancerSelectionFieldsIPSrc}},
		{name: "explicit TCP timeout", clusterIPs: []string{"10.96.0.10"}, ingressIP: "fd00::100", trafficClass: serviceLBExternalTraffic, family: "ipv6", timeout: 10},
		{name: "no affinity", clusterIPs: []string{"10.96.0.10"}, ingressIP: "fd00::100", trafficClass: serviceLBExternalTraffic, family: "ipv6", noAffinity: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := newFakeController(t).fakeController
			nbClient := newInMemoryOVNNbClient(t)
			ctrl.OVNNbClient = nbClient
			svc := &corev1.Service{
				Namespace: "default", Name: "web", UID: types.UID("uid-affinity-family"), Annotations: tt.annotations,
				Spec: corev1.ServiceSpec{
					Type:            corev1.ServiceTypeLoadBalancer,
					ClusterIP:       tt.clusterIPs[0],
					ClusterIPs:      tt.clusterIPs,
					SessionAffinity: corev1.ServiceAffinityClientIP,
				},
			}
			if tt.ingressIP != "" {
				svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: tt.ingressIP}}
			} else if tt.trafficClass == serviceLBInternalTraffic {
				svc.Spec.Type = corev1.ServiceTypeClusterIP
				svc.Spec.TrafficDistribution = new(corev1.ServiceTrafficDistributionPreferSameNode)
			}
			if tt.timeout != 0 {
				svc.Spec.SessionAffinityConfig = &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: new(tt.timeout)}}
			}
			if tt.noAffinity {
				svc.Spec.SessionAffinity = corev1.ServiceAffinityNone
			}
			lbName, err := ctrl.ensureServiceScopedLBForTrafficClass(svc, corev1.ProtocolTCP, tt.trafficClass, tt.family)
			if err != nil {
				t.Fatal(err)
			}
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(lb.SelectionFields, tt.want) {
				t.Fatalf("load balancer %s selection fields = %v, want %v", lbName, lb.SelectionFields, tt.want)
			}
		})
	}
}

func TestServiceScopedLBIdentityAndPolicy(t *testing.T) {
	local := corev1.ServiceInternalTrafficPolicyLocal
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-123"),
		Spec: corev1.ServiceSpec{
			SessionAffinity:       corev1.ServiceAffinityClientIP,
			InternalTrafficPolicy: &local,
			Ports:                 []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}, {Protocol: corev1.ProtocolTCP}, {Protocol: corev1.ProtocolUDP}},
		},
	}

	if !serviceUsesScopedLB(svc) || !serviceUsesDistributedLB(svc) {
		t.Fatal("service with ClientIP and Local policy must use a distributed scoped LB")
	}
	if got := serviceScopedLBName(svc, corev1.ProtocolTCP); got == serviceScopedLBName(svc, corev1.ProtocolUDP) {
		t.Fatal("protocols must have distinct service-scoped LB names")
	}
	if got, want := serviceScopedLBName(svc, corev1.ProtocolTCP), "service:default/web:tcp:internal"; got != want {
		t.Fatalf("serviceScopedLBName() = %q, want %q", got, want)
	}
	other := svc.DeepCopy()
	other.UID = types.UID("different-uid")
	if serviceScopedLBName(other, corev1.ProtocolTCP) != serviceScopedLBName(svc, corev1.ProtocolTCP) {
		t.Fatal("service-scoped LB name must not depend on service UID")
	}
	if got := len(serviceScopedLBNames(svc)); got != 4 {
		t.Fatalf("serviceScopedLBNames() returned %d names, want 4", got)
	}
	if internal, external := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBInternalTraffic), serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic); internal == external {
		t.Fatalf("internal and external traffic classes must have distinct LB names: %q", internal)
	}
	ids := serviceScopedLBExternalIDs(svc, util.DefaultVpc, serviceLBInternalTraffic)
	if ids[serviceLBOwnerExternalID] != string(svc.UID) || ids[serviceLBVersionID] != serviceLBVersion {
		t.Fatalf("service LB ownership metadata = %v", ids)
	}
}

func TestServiceRejectsEmptyBackendsScopesLegacyLoadBalancers(t *testing.T) {
	tests := []struct {
		name         string
		svc          *corev1.Service
		trafficClass serviceLBTrafficClass
		wantReject   bool
	}{
		{
			name: "headless ordinary load balancer keeps legacy behavior",
			svc: &corev1.Service{Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeLoadBalancer, ClusterIP: corev1.ClusterIPNone,
			}},
			trafficClass: serviceLBExternalTraffic,
		},
		{
			name: "cluster ip load balancer uses service scoped reject",
			svc: &corev1.Service{Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeLoadBalancer, ClusterIP: "10.96.0.10",
			}},
			trafficClass: serviceLBExternalTraffic,
			wantReject:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := serviceRejectsEmptyBackends(tt.svc, tt.trafficClass); got != tt.wantReject {
				t.Fatalf("serviceRejectsEmptyBackends() = %t, want %t", got, tt.wantReject)
			}
		})
	}
}

func TestRuleScopedLBIdentity(t *testing.T) {
	for _, tt := range []struct {
		kind string
		name string
		want string
	}{
		{kind: switchLBRuleLBOwnerKind, name: "slr1", want: "switchlbrule:ns1/slr1:tcp:external"},
		{kind: routerLBRuleLBOwnerKind, name: "rlr1", want: "routerlbrule:ns1/rlr1:tcp:external"},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			serviceName := generateSvcName(tt.name)
			if tt.kind == routerLBRuleLBOwnerKind {
				serviceName = generateRlrSvcName(tt.name)
			}
			svc := &corev1.Service{Name: serviceName, Namespace: "ns1", UID: types.UID("service-uid")}
			setServiceScopedLBOwner(svc, tt.kind, tt.name, "rule-uid")
			if got := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic); got != tt.want {
				t.Fatalf("rule-scoped load balancer name = %q, want %q", got, tt.want)
			}
			ids := serviceScopedLBExternalIDs(svc, "vpc1", serviceLBExternalTraffic)
			if ids[serviceLBOwnerExternalID] != "rule-uid" || ids[serviceLBOwnerKindID] != tt.kind || ids[serviceLBVPCExternalID] != "vpc1" {
				t.Fatalf("rule-scoped load balancer metadata = %v", ids)
			}
		})
	}
}

func generatedRuleServiceName(kind, ruleName string) string {
	if kind == routerLBRuleLBOwnerKind {
		return generateRlrSvcName(ruleName)
	}
	return generateSvcName(ruleName)
}

func assertDeleteFilterIgnoresLB(t *testing.T, svc *corev1.Service, lb *ovnnb.LoadBalancer, msg string) {
	t.Helper()
	if serviceOwnsScopedLB(svc, lb) {
		t.Fatal(msg)
	}
	fake := newFakeController(t)
	fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) error {
		if filter(lb) {
			t.Fatal(msg)
		}
		return nil
	})
	if err := fake.fakeController.deleteServiceScopedLoadBalancers(svc); err != nil {
		t.Fatal(err)
	}
}

func TestServiceScopedLBOwnerIgnoresForgedControllerRef(t *testing.T) {
	for _, tt := range []struct {
		kind string
		name string
	}{
		{kind: switchLBRuleLBOwnerKind, name: "victim"},
		{kind: routerLBRuleLBOwnerKind, name: "victim"},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			svc := &corev1.Service{Name: "web", Namespace: "default", UID: types.UID("service-uid")}
			setServiceScopedLBOwner(svc, tt.kind, tt.name, "victim-uid")
			victim := &ovnnb.LoadBalancer{ExternalIDs: map[string]string{
				serviceLBOwnerExternalID: "victim-uid",
				serviceLBOwnerKindID:     tt.kind,
				serviceLBNamespaceID:     svc.Namespace,
				serviceLBNameExternalID:  tt.name,
				serviceLBVersionID:       serviceLBVersion,
			}}

			owner := serviceScopedLBOwner(svc)
			if owner.kind != serviceLBOwnerKind || owner.namespace != svc.Namespace || owner.name != svc.Name || owner.uid != string(svc.UID) {
				t.Fatalf("forged controller owner reference changed ordinary Service owner to %#v", owner)
			}
			assertDeleteFilterIgnoresLB(t, svc, victim, "forged controller owner reference selected victim load balancer for deletion")
		})
	}
}

func TestServiceScopedLBOwnerAcceptsGeneratedRuleService(t *testing.T) {
	for _, tt := range []struct {
		kind string
		name string
	}{
		{kind: switchLBRuleLBOwnerKind, name: "rule1"},
		{kind: routerLBRuleLBOwnerKind, name: "rule2"},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			svc := &corev1.Service{Name: generatedRuleServiceName(tt.kind, tt.name), Namespace: "default", UID: types.UID("service-uid")}
			setServiceScopedLBOwner(svc, tt.kind, tt.name, "rule-uid")
			ref := metav1.GetControllerOf(svc)
			if ref == nil || ref.Name != tt.name || string(ref.UID) != "rule-uid" {
				t.Fatalf("generated rule Service controller = %#v", ref)
			}
			if ref.BlockOwnerDeletion != nil {
				t.Fatalf("generated rule Service must not require owner finalizer permission, got BlockOwnerDeletion=%t", *ref.BlockOwnerDeletion)
			}

			owner := serviceScopedLBOwner(svc)
			if owner.kind != tt.kind || owner.name != tt.name || owner.uid != "rule-uid" {
				t.Fatalf("generated rule Service owner = %#v", owner)
			}
		})
	}
}

func TestServiceScopedLBOwnerRejectsMismatchedRuleService(t *testing.T) {
	for _, tt := range []struct {
		name string
		kind string
		svc  string
		rule string
		uid  string
	}{
		{name: "switch name mismatch", kind: switchLBRuleLBOwnerKind, svc: generateSvcName("attacker"), rule: "victim", uid: "victim-uid"},
		{name: "router name mismatch", kind: routerLBRuleLBOwnerKind, svc: generateRlrSvcName("attacker"), rule: "victim", uid: "victim-uid"},
		{name: "switch service with router owner", kind: routerLBRuleLBOwnerKind, svc: generateSvcName("victim"), rule: "victim", uid: "victim-uid"},
		{name: "router service with switch owner", kind: switchLBRuleLBOwnerKind, svc: generateRlrSvcName("victim"), rule: "victim", uid: "victim-uid"},
		{name: "incomplete uid", kind: switchLBRuleLBOwnerKind, svc: generateSvcName("victim"), rule: "victim"},
		{name: "incomplete name", kind: switchLBRuleLBOwnerKind, svc: generateSvcName("victim"), uid: "victim-uid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := &corev1.Service{Name: tt.svc, Namespace: "default", UID: types.UID("service-uid")}
			setServiceScopedLBOwner(svc, tt.kind, tt.rule, tt.uid)
			owner := serviceScopedLBOwner(svc)
			if owner.kind != serviceLBOwnerKind || owner.name != svc.Name || owner.uid != string(svc.UID) {
				t.Fatalf("mismatched rule Service owner = %#v", owner)
			}
			victim := &ovnnb.LoadBalancer{ExternalIDs: map[string]string{
				serviceLBOwnerExternalID: "victim-uid",
				serviceLBOwnerKindID:     tt.kind,
				serviceLBNamespaceID:     svc.Namespace,
				serviceLBNameExternalID:  "victim",
				serviceLBVersionID:       serviceLBVersion,
			}}
			assertDeleteFilterIgnoresLB(t, svc, victim, "mismatched rule Service selected victim load balancer for deletion")
		})
	}
}

func TestServiceScopedLBOwnerDeleteIgnoresCrossRuleUID(t *testing.T) {
	for _, tt := range []struct {
		kind string
		name string
	}{
		{kind: switchLBRuleLBOwnerKind, name: "attacker"},
		{kind: routerLBRuleLBOwnerKind, name: "attacker"},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			svc := &corev1.Service{Name: generatedRuleServiceName(tt.kind, tt.name), Namespace: "default", UID: types.UID("service-uid")}
			setServiceScopedLBOwner(svc, tt.kind, tt.name, "victim-uid")
			owner := serviceScopedLBOwner(svc)
			if owner.kind != tt.kind || owner.name != tt.name || owner.uid != "victim-uid" {
				t.Fatalf("matching generated Service owner = %#v", owner)
			}
			victim := &ovnnb.LoadBalancer{ExternalIDs: map[string]string{
				serviceLBOwnerExternalID: "victim-uid",
				serviceLBOwnerKindID:     tt.kind,
				serviceLBNamespaceID:     svc.Namespace,
				serviceLBNameExternalID:  "victim",
				serviceLBVersionID:       serviceLBVersion,
			}}
			assertDeleteFilterIgnoresLB(t, svc, victim, "forged rule UID selected victim load balancer for deletion")
		})
	}
}

func TestRuleScopedLoadBalancerAttachments(t *testing.T) {
	t.Run("switch rule", func(t *testing.T) {
		fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
			{Name: "subnet1"},
			{Name: "subnet2"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		svc := &corev1.Service{Name: "slr-slr1", Namespace: "ns1"}
		setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "slr1", "slr-uid")
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet1", ovsdb.MutateOperationInsert, "slr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet2", ovsdb.MutateOperationDelete, "slr-lb").Return(nil)
		if err := fake.fakeController.reconcileResourceScopedLoadBalancerAttachments(svc, "vpc1", "subnet1", "slr-lb"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("switch rule attaches enabled VPC subnets", func(t *testing.T) {
		fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
			{Name: "home", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", Provider: util.OvnProvider, EnableLb: new(true)}},
			{Name: "enabled", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", Provider: util.OvnProvider, EnableLb: new(true)}},
			{Name: "disabled", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", Provider: util.OvnProvider, EnableLb: new(false)}},
			{Name: "other-vpc", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc2", Provider: util.OvnProvider, EnableLb: new(true)}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		svc := &corev1.Service{
			Name: "slr-slr1", Namespace: "ns1",
			Annotations: map[string]string{util.LogicalSwitchAnnotation: "home"},
		}
		setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "slr1", "slr-uid")
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("home", ovsdb.MutateOperationInsert, "slr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("enabled", ovsdb.MutateOperationInsert, "slr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("disabled", ovsdb.MutateOperationDelete, "slr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("other-vpc", ovsdb.MutateOperationDelete, "slr-lb").Return(nil)
		if err := fake.fakeController.reconcileResourceScopedLoadBalancerAttachments(svc, "vpc1", "home", "slr-lb"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("router rule", func(t *testing.T) {
		fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*kubeovnv1.Vpc{
			{Name: "vpc1"},
			{Name: "vpc2"},
		}, Subnets: []*kubeovnv1.Subnet{
			{Name: "subnet1", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", EnableLb: new(true)}},
			{Name: "subnet2", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", EnableLb: new(false)}},
			{Name: "subnet3", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc2", EnableLb: new(true)}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		svc := &corev1.Service{Name: "rlr-rlr1", Namespace: "ns1"}
		setServiceScopedLBOwner(svc, routerLBRuleLBOwnerKind, "rlr1", "rlr-uid")
		fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers("vpc1", ovsdb.MutateOperationInsert, "rlr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers("vpc2", ovsdb.MutateOperationDelete, "rlr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet1", ovsdb.MutateOperationInsert, "rlr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet2", ovsdb.MutateOperationDelete, "rlr-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet3", ovsdb.MutateOperationDelete, "rlr-lb").Return(nil)
		if err := fake.fakeController.reconcileResourceScopedLoadBalancerAttachments(svc, "vpc1", "", "rlr-lb"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("nil enableLb follows controller default", func(t *testing.T) {
		fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
			{Name: "subnet-nil", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc}},
			{Name: "disabled", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(false)}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		fake.fakeController.config.EnableOvnLB = true
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet-nil", ovsdb.MutateOperationInsert, "svc-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("disabled", ovsdb.MutateOperationDelete, "svc-lb").Return(nil)
		if err := fake.fakeController.reconcileServiceScopedLoadBalancerAttachments(util.DefaultVpc, "svc-lb"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("missing logical switch does not block other subnets", func(t *testing.T) {
		fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
			{Name: "good", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}},
			{Name: "missing", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("good", ovsdb.MutateOperationInsert, "svc-lb").Return(nil)
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("missing", ovsdb.MutateOperationInsert, "svc-lb").Return(
			fmt.Errorf("get logical switch missing when generate mutate operations: not found logical switch %q", "missing"),
		)
		if err := fake.fakeController.reconcileServiceScopedLoadBalancerAttachments(util.DefaultVpc, "svc-lb"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSubnetEnablesServiceLB(t *testing.T) {
	if !subnetEnablesServiceLB(&kubeovnv1.Subnet{}, true) {
		t.Fatal("nil EnableLb should follow default true")
	}
	if subnetEnablesServiceLB(&kubeovnv1.Subnet{}, false) {
		t.Fatal("nil EnableLb should follow default false")
	}
	if !subnetEnablesServiceLB(&kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{EnableLb: new(true)}}, false) {
		t.Fatal("explicit true should enable load balancers")
	}
	if subnetEnablesServiceLB(&kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{EnableLb: new(false)}}, true) {
		t.Fatal("explicit false should disable load balancers")
	}
}

func TestServiceScopedLoadBalancerNamesForVPCIncludesSwitchLBRule(t *testing.T) {
	withVPC := &corev1.Service{
		Name: "slr-rule", Namespace: "default",
		Annotations: map[string]string{
			util.VpcAnnotation:              "vpc1",
			util.SwitchLBRuleVipsAnnotation: "10.0.0.10",
		},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}}},
	}
	setServiceScopedLBOwner(withVPC, switchLBRuleLBOwnerKind, "rule", "rule-uid")
	withoutVPC := &corev1.Service{
		Name: "slr-no-vpc", Namespace: "default",
		Annotations: map[string]string{util.SwitchLBRuleVipsAnnotation: "10.0.0.11"},
		Spec:        corev1.ServiceSpec{Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}}},
	}
	setServiceScopedLBOwner(withoutVPC, switchLBRuleLBOwnerKind, "no-vpc", "no-vpc-uid")

	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{withVPC, withoutVPC}})
	require.NoError(t, err)
	names, err := fake.fakeController.serviceScopedLoadBalancerNamesForVPC("vpc1")
	require.NoError(t, err)
	require.Equal(t, []string{serviceScopedExternalLBName(withVPC, corev1.ProtocolTCP, "10.0.0.10")}, names)
}

func TestServiceLoadBalancerParentsSwitchLBRuleIncludesVPCSubnets(t *testing.T) {
	svc := &corev1.Service{
		Name: "slr-rule", Namespace: "default",
		Annotations: map[string]string{
			util.SwitchLBRuleVipsAnnotation: "10.0.0.10",
			util.LogicalSwitchAnnotation:    "home",
		},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}}},
	}
	setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "rule", "rule-uid")
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
		{Name: "home", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", Provider: util.OvnProvider, EnableLb: new(true)}},
		{Name: "enabled", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", Provider: util.OvnProvider, EnableLb: new(true)}},
		{Name: "disabled", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1", Provider: util.OvnProvider, EnableLb: new(false)}},
		{Name: "attached", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc2", Provider: util.OvnProvider, EnableLb: new(false)}},
		{Name: "other-vpc", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc2", Provider: util.OvnProvider, EnableLb: new(true)}},
	}})
	require.NoError(t, err)
	vip := &kubeovnv1.Vip{
		Name: "vip1",
		Spec: kubeovnv1.VipSpec{
			Type:          util.SwitchLBRuleVip,
			Subnet:        "home",
			V4ip:          "10.0.0.10",
			AttachSubnets: []string{"attached"},
		},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	fake.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)

	switches, routers, err := fake.fakeController.serviceLoadBalancerParents(&endpointSliceReconcileContext{
		service:    svc,
		vpcName:    "vpc1",
		subnetName: "home",
	}, serviceLBExternalTraffic)
	require.NoError(t, err)
	require.Empty(t, routers)
	require.Equal(t, []string{"attached", "enabled", "home"}, switches)
}

func TestServiceScopedLBNamesTrafficDistributionDualStack(t *testing.T) {
	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameZone
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-dual-stack"),
		Spec: corev1.ServiceSpec{
			Type:                corev1.ServiceTypeClusterIP,
			ClusterIPs:          []string{"10.96.0.10", "fd00:10:96::10"},
			TrafficDistribution: &trafficDistribution,
			Ports:               []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}},
		},
	}

	names := serviceScopedLBNames(svc)
	for _, family := range []string{"ipv4", "ipv6"} {
		want := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBInternalTraffic, family)
		if !slices.Contains(names, want) {
			t.Fatalf("serviceScopedLBNames() = %v, want %q", names, want)
		}
	}
	if slices.Contains(names, serviceScopedLBName(svc, corev1.ProtocolTCP)) {
		t.Fatalf("dual-stack template load balancers must be split by address family: %v", names)
	}
	if slices.Contains(names, serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)) {
		t.Fatalf("traffic distribution must not create a scoped external load balancer: %v", names)
	}
}

func TestServiceUsesTrafficDistributionExcludesRuleServices(t *testing.T) {
	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameZone
	for _, annotation := range []string{util.SwitchLBRuleVipsAnnotation, util.RouterLBRuleVipsAnnotation} {
		svc := &corev1.Service{
			Annotations: map[string]string{annotation: "10.0.0.10"},
			Spec:        corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, TrafficDistribution: &trafficDistribution},
		}
		if serviceUsesTrafficDistribution(svc) || serviceUsesTemplateLB(svc) || !serviceUsesScopedLB(svc) {
			t.Fatalf("service with %s must use a non-template resource-scoped load balancer", annotation)
		}
	}
}

func TestServiceUsesTrafficDistributionOnlyForClusterIPServices(t *testing.T) {
	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameZone
	for _, serviceType := range []corev1.ServiceType{corev1.ServiceTypeNodePort, corev1.ServiceTypeLoadBalancer, corev1.ServiceTypeExternalName} {
		svc := &corev1.Service{Spec: corev1.ServiceSpec{Type: serviceType, TrafficDistribution: &trafficDistribution}}
		if serviceUsesTrafficDistribution(svc) || serviceUsesTemplateLB(svc) {
			t.Fatalf("trafficDistribution must not use scoped template LBs for service type %s", serviceType)
		}
	}

	clusterIP := &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, TrafficDistribution: &trafficDistribution}}
	if !serviceUsesTrafficDistribution(clusterIP) || !serviceUsesTemplateLB(clusterIP) {
		t.Fatal("trafficDistribution must use scoped template LBs for ClusterIP services")
	}
}

func TestEnsureServiceScopedLB(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	timeout := int32(42)
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-ensure"),
		Spec: corev1.ServiceSpec{
			SessionAffinity:       corev1.ServiceAffinityClientIP,
			SessionAffinityConfig: &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: &timeout}},
		},
	}
	lbName := serviceScopedLBName(svc, corev1.ProtocolTCP)
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().CreateLoadBalancer(lbName, "tcp").Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerSelectionFields(lbName, []string(nil)).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerExternalIDs(lbName, gomock.Eq(serviceScopedLBExternalIDs(svc, ctrl.config.ClusterRouter, serviceLBInternalTraffic))).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerAffinityTimeout(lbName, 42).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerDistributed(lbName, false).Return(nil),
	)

	got, err := ctrl.ensureServiceScopedLB(svc, corev1.ProtocolTCP, "")
	if err != nil {
		t.Fatal(err)
	}
	if got != lbName {
		t.Fatalf("ensureServiceScopedLB() = %q, want %q", got, lbName)
	}
}

func TestEnsureServiceScopedLBExternalTrafficDoesNotDistribute(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	local := corev1.ServiceInternalTrafficPolicyLocal
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-external"),
		Spec: corev1.ServiceSpec{
			SessionAffinity:       corev1.ServiceAffinityClientIP,
			InternalTrafficPolicy: &local,
		},
	}
	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().CreateLoadBalancer(lbName, "tcp").Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerSelectionFields(lbName, []string{ovnnb.LoadBalancerSelectionFieldsIPSrc, ovnnb.LoadBalancerSelectionFieldsIpv6Src}).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerExternalIDs(lbName, gomock.Eq(serviceScopedLBExternalIDs(svc, ctrl.config.ClusterRouter, serviceLBExternalTraffic))).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerAffinityTimeout(lbName, util.DefaultServiceSessionStickinessTimeout).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerDistributed(lbName, false).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerTemplate(lbName, false).Return(nil),
	)
	if _, err := ctrl.ensureServiceScopedLBForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, ""); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureServiceScopedLBExternalTraffic(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
		{Name: "subnet-a", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}},
		{Name: "subnet-b", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}},
		{Name: "join", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}},
		{Name: "disabled", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(false)}},
		{Name: "other-vpc", Spec: kubeovnv1.SubnetSpec{Vpc: "other-vpc", EnableLb: new(true)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctrl := fake.fakeController
	local := corev1.ServiceInternalTrafficPolicyLocal
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-external-attach"),
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			InternalTrafficPolicy: &local,
			Ports:                 []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}},
		},
	}
	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().CreateLoadBalancer(lbName, "tcp").Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerSelectionFields(lbName, []string(nil)).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerExternalIDs(lbName, gomock.Eq(serviceScopedLBExternalIDs(svc, ctrl.config.ClusterRouter, serviceLBExternalTraffic))).Return(nil),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancerAffinityTimeout(lbName).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerDistributed(lbName, false).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerTemplate(lbName, false).Return(nil),
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet-a", ovsdb.MutateOperationInsert, lbName).Return(nil),
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet-b", ovsdb.MutateOperationInsert, lbName).Return(nil),
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("disabled", ovsdb.MutateOperationDelete, lbName).Return(nil),
		fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("other-vpc", ovsdb.MutateOperationDelete, lbName).Return(nil),
		fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers(util.DefaultVpc, ovsdb.MutateOperationInsert, lbName).Return(nil),
	)
	if _, err := ctrl.ensureServiceScopedLBExternalTraffic(svc, corev1.ProtocolTCP); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.reconcileResourceScopedLoadBalancerAttachments(svc, util.DefaultVpc, "", lbName); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileServiceScopedLoadBalancerAttachmentsClusterIP(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
		{Name: "subnet-a", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}},
		{Name: "subnet-b", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(false)}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{Namespace: "default", Name: "web", Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP}}
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet-a", ovsdb.MutateOperationInsert, "svc-lb").Return(nil)
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet-b", ovsdb.MutateOperationDelete, "svc-lb").Return(nil)

	if err := fake.fakeController.reconcileResourceScopedLoadBalancerAttachments(svc, util.DefaultVpc, "", "svc-lb"); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileSwitchLBRuleAttachmentsPreservesVipSubnets(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{
		{Name: "home", Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider}},
		{Name: "attached", Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider}},
		{Name: "other", Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		Namespace: "default", Name: "slr-rule", UID: types.UID("slr-uid"),
		Annotations: map[string]string{
			util.SwitchLBRuleVipsAnnotation: "10.0.0.10",
			util.LogicalSwitchAnnotation:    "home",
		},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}}},
	}
	setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "rule", "rule-uid")
	vip := &kubeovnv1.Vip{
		Name:   "attached-vip",
		Spec:   kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: "home", V4ip: "10.0.0.10", AttachSubnets: []string{"attached"}},
		Status: kubeovnv1.VipStatus{V4ip: "10.0.0.10"},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(vip); err != nil {
		t.Fatal(err)
	}
	fake.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("home", ovsdb.MutateOperationInsert, "slr-lb").Return(nil)
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("attached", ovsdb.MutateOperationInsert, "slr-lb").Return(nil)
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("other", ovsdb.MutateOperationDelete, "slr-lb").Return(nil)

	if err := fake.fakeController.reconcileResourceScopedLoadBalancerAttachments(svc, "", "", "slr-lb"); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileServiceScopedLoadBalancerAttachmentsNodePort(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:    []*kubeovnv1.Vpc{{Name: util.DefaultVpc}},
		Subnets: []*kubeovnv1.Subnet{{Name: "subnet-a", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		Namespace: "default", Name: "node-port",
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, NodePort: 30080}},
		},
	}
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet-a", ovsdb.MutateOperationInsert, "svc-lb").Return(nil)
	fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers(util.DefaultVpc, ovsdb.MutateOperationDelete, "svc-lb").Return(nil)

	if err := fake.fakeController.reconcileResourceScopedLoadBalancerAttachments(svc, util.DefaultVpc, "", "svc-lb"); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileServiceScopedLoadBalancerAttachmentsLoadBalancerSeparatesTrafficScopes(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:    []*kubeovnv1.Vpc{{Name: util.DefaultVpc}},
		Subnets: []*kubeovnv1.Subnet{{Name: "subnet-a", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, EnableLb: new(true)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("svc-uid"),
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeLoadBalancer,
			ClusterIP: "10.96.0.10",
			Ports:     []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, NodePort: 30080}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "172.19.0.10"}}}},
	}
	internal := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBInternalTraffic)
	external := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv4")
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers("subnet-a", ovsdb.MutateOperationInsert, internal, external).Return(nil)
	fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers(util.DefaultVpc, ovsdb.MutateOperationDelete, internal).Return(nil)
	fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers(util.DefaultVpc, ovsdb.MutateOperationInsert, external).Return(nil)

	if err := fake.fakeController.reconcileResourceScopedLoadBalancerAttachments(svc, util.DefaultVpc, "", internal, external); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureServiceScopedLBClearsAffinityTimeout(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	local := corev1.ServiceInternalTrafficPolicyLocal
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-clear-affinity"),
		Spec: corev1.ServiceSpec{InternalTrafficPolicy: &local},
	}
	lbName := serviceScopedLBName(svc, corev1.ProtocolTCP)
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().CreateLoadBalancer(lbName, "tcp").Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerSelectionFields(lbName, []string(nil)).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerExternalIDs(lbName, gomock.Eq(serviceScopedLBExternalIDs(svc, ctrl.config.ClusterRouter, serviceLBInternalTraffic))).Return(nil),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancerAffinityTimeout(lbName).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerDistributed(lbName, true).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerTemplate(lbName, false).Return(nil),
	)
	if _, err := ctrl.ensureServiceScopedLB(svc, corev1.ProtocolTCP, ""); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureServiceScopedLBTrafficDistributionAddressFamily(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameNode
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-template-ipv6"),
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, TrafficDistribution: &trafficDistribution},
	}
	lbName := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBInternalTraffic, "ipv6")
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().CreateLoadBalancer(lbName, "tcp").Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerSelectionFields(lbName, []string(nil)).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerExternalIDs(lbName, gomock.Eq(serviceScopedLBExternalIDs(svc, ctrl.config.ClusterRouter, serviceLBInternalTraffic))).Return(nil),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancerAffinityTimeout(lbName).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerDistributed(lbName, false).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerTemplate(lbName, true).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerAddressFamily(lbName, "ipv6").Return(nil),
	)

	got, err := ctrl.ensureServiceScopedLB(svc, corev1.ProtocolTCP, "ipv6")
	if err != nil {
		t.Fatal(err)
	}
	if got != lbName {
		t.Fatalf("ensureServiceScopedLB() = %q, want %q", got, lbName)
	}
}

func trafficDistributionEndpoint(address, node, zone string) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{
		Addresses: []string{address},
		NodeName:  &node,
		Hints: &discoveryv1.EndpointHints{
			ForNodes: []discoveryv1.ForNode{{Name: node}},
			ForZones: []discoveryv1.ForZone{{Name: zone}},
		},
	}
}

func TestReconcileServiceTrafficDistribution(t *testing.T) {
	nodes := []*corev1.Node{
		{Name: "node-a", Labels: map[string]string{corev1.LabelTopologyZone: "zone-a"}},
		{Name: "node-x", Labels: map[string]string{corev1.LabelTopologyZone: "zone-a"}},
		{Name: "node-y", Labels: map[string]string{corev1.LabelTopologyZone: "zone-c"}},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: nodes})
	if err != nil {
		t.Fatal(err)
	}

	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameNode
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-template-reconcile"),
		Spec: corev1.ServiceSpec{
			Type:                corev1.ServiceTypeClusterIP,
			ClusterIPs:          []string{"10.96.0.10"},
			TrafficDistribution: &trafficDistribution,
			Ports:               []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80}},
		},
	}
	endpointSlices := []*discoveryv1.EndpointSlice{{
		Ports: []discoveryv1.EndpointPort{{Name: new("http"), Port: new(int32(8080))}},
		Endpoints: []discoveryv1.Endpoint{
			trafficDistributionEndpoint("10.0.0.2", "node-a", "zone-a"),
			trafficDistributionEndpoint("10.0.0.3", "node-b", "zone-a"),
			trafficDistributionEndpoint("10.0.0.4", "node-c", "zone-b"),
		},
	}}
	vpc := &kubeovnv1.Vpc{Status: kubeovnv1.VpcStatus{
		TCPLoadBalancer:        "tcp",
		TCPSessionLoadBalancer: "tcp-session",
	}}
	chassises := []ovnsb.Chassis{
		{Name: "chassis-a", Hostname: "host-a", ExternalIDs: map[string]string{"node": "node-a"}},
		{Name: "chassis-x", Hostname: "host-x", ExternalIDs: map[string]string{"node": "node-x"}},
		{Name: "chassis-y", Hostname: "host-y", ExternalIDs: map[string]string{"node": "node-y"}},
	}
	prefix := serviceTrafficDistributionVariablePrefix(svc)
	base := prefix + "tcp_" + util.Sha256Hash([]byte("10.96.0.10:80"))[:8]
	vipVariable, backendVariable := base+"_vip", base+"_backends"
	templateVIP := "^" + vipVariable + ":80"
	lbName := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBInternalTraffic, "ipv4")
	staleVIP := "^" + prefix + "stale_vip:81"

	fake.mockOvnSbClient.EXPECT().ListChassis().Return(&chassises, nil)
	fake.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{{
		Name:        lbName,
		ExternalIDs: map[string]string{serviceLBOwnerExternalID: string(svc.UID)},
		Vips: map[string]string{
			templateVIP: "^" + backendVariable,
			staleVIP:    "^old_backends",
		},
	}}, nil)
	fake.mockOvnClient.EXPECT().ReconcileTemplateVIPAndChassisVariables(
		[]ovs.TemplateVIPMigration{{
			LoadBalancer:     lbName,
			VIP:              templateVIP,
			Backends:         []string{"^" + backendVariable},
			OldVIP:           "10.96.0.10:80",
			OldLoadBalancers: []string{serviceScopedLBName(svc, corev1.ProtocolTCP), lbName},
		}},
		[]ovs.TemplateVIPDeletion{{LoadBalancer: lbName, VIP: staleVIP}},
		[]ovs.ChassisTemplateVariableReconciliation{
			{Chassis: "chassis-a", Prefix: prefix, Variables: map[string]string{vipVariable: "10.96.0.10", backendVariable: "10.0.0.2:8080"}},
			{Chassis: "chassis-x", Prefix: prefix, Variables: map[string]string{vipVariable: "10.96.0.10", backendVariable: "10.0.0.2:8080,10.0.0.3:8080"}},
			{Chassis: "chassis-y", Prefix: prefix, Variables: map[string]string{vipVariable: "10.96.0.10", backendVariable: "10.0.0.2:8080,10.0.0.3:8080,10.0.0.4:8080"}},
		},
	).Return(nil)

	if err := fake.fakeController.reconcileServiceTrafficDistribution(
		svc,
		endpointSlices,
		vpc,
		[]string{"10.96.0.10"},
		map[string]serviceLBTrafficClass{"10.96.0.10": serviceLBInternalTraffic},
	); err != nil {
		t.Fatal(err)
	}
}

func TestServiceLBTrafficClassForVIP(t *testing.T) {
	classes := map[string]serviceLBTrafficClass{"10.0.0.1": serviceLBExternalTraffic}
	if got := serviceLBTrafficClassForVIP(classes, "10.0.0.1"); got != serviceLBExternalTraffic {
		t.Fatalf("external VIP class = %q", got)
	}
	if got := serviceLBTrafficClassForVIP(classes, "10.0.0.2"); got != serviceLBInternalTraffic {
		t.Fatalf("default VIP class = %q", got)
	}
}

func TestServiceLBMigrationCandidates(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	svc := &corev1.Service{Namespace: "default", Name: "web", UID: types.UID("uid-migrate"), Spec: corev1.ServiceSpec{SessionAffinity: corev1.ServiceAffinityClientIP}}
	const vpcName = "test-vpc"
	legacy := ctrl.GenVpcLoadBalancer(vpcName)
	vpc := &kubeovnv1.Vpc{Name: vpcName, Status: kubeovnv1.VpcStatus{TCPLoadBalancer: legacy.TCPLoadBalancer, TCPSessionLoadBalancer: legacy.TCPSessLoadBalancer}}
	for _, trafficClass := range []serviceLBTrafficClass{serviceLBInternalTraffic, serviceLBExternalTraffic} {
		candidates, err := ctrl.serviceLBMigrationCandidates(svc, corev1.ProtocolTCP, vpc, trafficClass)
		require.NoError(t, err)
		for _, want := range []string{legacy.TCPLoadBalancer, legacy.TCPSessLoadBalancer, serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, trafficClass)} {
			if !slices.Contains(candidates, want) {
				t.Fatalf("migration candidates %v do not contain %q", candidates, want)
			}
		}
		otherClass := serviceLBInternalTraffic
		if trafficClass == serviceLBInternalTraffic {
			otherClass = serviceLBExternalTraffic
		}
		if slices.Contains(candidates, serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, otherClass)) {
			t.Fatalf("%s migration candidates unexpectedly contain %s LB: %v", trafficClass, otherClass, candidates)
		}
	}
	nonLegacy := vpc.DeepCopy()
	nonLegacy.Status.TCPLoadBalancer = "svc-hash-tcp-external"
	for _, trafficClass := range []serviceLBTrafficClass{serviceLBInternalTraffic, serviceLBExternalTraffic} {
		candidates, err := ctrl.serviceLBMigrationCandidates(svc, corev1.ProtocolTCP, nonLegacy, trafficClass)
		require.NoError(t, err)
		if slices.Contains(candidates, nonLegacy.Status.TCPLoadBalancer) {
			t.Fatalf("resource-scoped load balancer %q must not be treated as a legacy VPC load balancer: %v", nonLegacy.Status.TCPLoadBalancer, candidates)
		}
	}

	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameZone
	templateService := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-template-migrate"),
		Spec: corev1.ServiceSpec{
			Type:                corev1.ServiceTypeClusterIP,
			ClusterIPs:          []string{"10.96.0.10", "fd00:10:96::10"},
			TrafficDistribution: &trafficDistribution,
		},
	}
	candidates, err := ctrl.serviceLBMigrationCandidates(templateService, corev1.ProtocolTCP, vpc, serviceLBInternalTraffic)
	require.NoError(t, err)
	for _, family := range []string{"ipv4", "ipv6"} {
		want := serviceScopedLBNameForTrafficClassAndFamily(templateService, corev1.ProtocolTCP, serviceLBInternalTraffic, family)
		if !slices.Contains(candidates, want) {
			t.Fatalf("template migration candidates %v do not contain %q", candidates, want)
		}
	}

	dual := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-dual-migrate"),
		Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10", "fd00::10"}},
	}
	candidates, err = ctrl.serviceLBMigrationCandidates(dual, corev1.ProtocolTCP, vpc, serviceLBInternalTraffic)
	require.NoError(t, err)
	wantUnsuffixed := serviceScopedLBNameForTrafficClass(dual, corev1.ProtocolTCP, serviceLBInternalTraffic)
	if !slices.Contains(candidates, wantUnsuffixed) {
		t.Fatalf("non-template dual-stack migration candidates %v do not contain %q", candidates, wantUnsuffixed)
	}
	for _, family := range []string{"ipv4", "ipv6"} {
		familyName := serviceScopedLBNameForTrafficClassAndFamily(dual, corev1.ProtocolTCP, serviceLBInternalTraffic, family)
		if slices.Contains(candidates, familyName) {
			t.Fatalf("non-template dual-stack migration candidates %v unexpectedly contain %q", candidates, familyName)
		}
	}
}

func TestDeleteServiceLBMigrationVIPSkipsMissingLoadBalancers(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameZone
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-template-delete"),
		Spec: corev1.ServiceSpec{
			Type:                corev1.ServiceTypeClusterIP,
			ClusterIPs:          []string{"10.96.0.10", "fd00:10:96::10"},
			TrafficDistribution: &trafficDistribution,
		},
	}
	const vpcName = "test-vpc"
	legacy := ctrl.GenVpcLoadBalancer(vpcName)
	vpc := &kubeovnv1.Vpc{Name: vpcName, Status: kubeovnv1.VpcStatus{
		TCPLoadBalancer:        legacy.TCPLoadBalancer,
		TCPSessionLoadBalancer: legacy.TCPSessLoadBalancer,
	}}
	current := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBInternalTraffic, "ipv4")
	base := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBInternalTraffic)
	ipv6 := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBInternalTraffic, "ipv6")
	legacyRow := &ovnnb.LoadBalancer{Name: legacy.TCPLoadBalancer, ExternalIDs: map[string]string{}, Vips: map[string]string{"10.96.0.10:80": "10.0.0.2:8080"}, IPPortMappings: map[string]string{}}
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().GetLoadBalancer(legacy.TCPLoadBalancer, true).Return(legacyRow, nil),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancerVIPsIfUnchanged(legacyRow, []string{"10.96.0.10:80"}).Return(nil),
		fake.mockOvnClient.EXPECT().GetLoadBalancer(legacy.TCPSessLoadBalancer, true).Return(nil, nil),
		fake.mockOvnClient.EXPECT().GetLoadBalancer(base, true).Return(nil, nil),
		fake.mockOvnClient.EXPECT().GetLoadBalancer(ipv6, true).Return(nil, nil),
	)

	if err := ctrl.deleteServiceLBMigrationVIP(svc, corev1.ProtocolTCP, current, "10.96.0.10:80", vpc, serviceLBInternalTraffic); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupLegacyVpcLoadBalancersOnlyDeletesFixedEmptyLBs(t *testing.T) {
	const vpcName = "test-vpc"
	probe := newFakeController(t)
	legacy := probe.fakeController.GenVpcLoadBalancer(vpcName)
	vpc := &kubeovnv1.Vpc{
		Name: vpcName,
		Status: kubeovnv1.VpcStatus{
			TCPLoadBalancer:        legacy.TCPLoadBalancer,
			UDPLoadBalancer:        "svc-hash-tcp-external",
			TCPSessionLoadBalancer: legacy.TCPSessLoadBalancer,
			UDPSessionLoadBalancer: legacy.UDPSessLoadBalancer,
			SctpLoadBalancer:       legacy.SctpLoadBalancer,
		},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*kubeovnv1.Vpc{vpc}})
	if err != nil {
		t.Fatal(err)
	}
	empty := &ovnnb.LoadBalancer{Name: legacy.TCPLoadBalancer}
	changed := &ovnnb.LoadBalancer{Name: legacy.SctpLoadBalancer}
	fake.mockOvnClient.EXPECT().GetLoadBalancer(empty.Name, true).Return(empty, nil)
	fake.mockOvnClient.EXPECT().DeleteLoadBalancerIfUnchanged(empty).Return(true, nil)
	fake.mockOvnClient.EXPECT().GetLoadBalancer(changed.Name, true).Return(changed, nil)
	fake.mockOvnClient.EXPECT().DeleteLoadBalancerIfUnchanged(changed).Return(false, nil)
	fake.mockOvnClient.EXPECT().GetLoadBalancer(legacy.TCPSessLoadBalancer, true).Return(&ovnnb.LoadBalancer{
		Name: legacy.TCPSessLoadBalancer, ExternalIDs: map[string]string{serviceLBOwnerKindID: "ovndnatrule"},
	}, nil)
	fake.mockOvnClient.EXPECT().GetLoadBalancer(legacy.UDPSessLoadBalancer, true).Return(&ovnnb.LoadBalancer{
		Name: legacy.UDPSessLoadBalancer, ExternalIDs: map[string]string{"vendor": "other"},
	}, nil)

	if err := fake.fakeController.cleanupLegacyVpcLoadBalancers(vpc); err != nil {
		t.Fatal(err)
	}
	updated, err := fake.fakeController.config.KubeOvnClient.KubeovnV1().Vpcs().Get(context.Background(), vpcName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status.TCPLoadBalancer != "" {
		t.Fatalf("legacy TCP load balancer status = %q, want empty", updated.Status.TCPLoadBalancer)
	}
	want := vpc.Status
	want.TCPLoadBalancer = ""
	if updated.Status.UDPLoadBalancer != want.UDPLoadBalancer ||
		updated.Status.TCPSessionLoadBalancer != want.TCPSessionLoadBalancer ||
		updated.Status.UDPSessionLoadBalancer != want.UDPSessionLoadBalancer ||
		updated.Status.SctpLoadBalancer != want.SctpLoadBalancer {
		t.Fatalf("cleanup changed a protected VPC status field: %+v", updated.Status)
	}
}

func TestCleanupLegacyVpcLoadBalancersChecksVpcVersion(t *testing.T) {
	const vpcName = "test-vpc"
	fake := newFakeController(t)
	ctrl := fake.fakeController
	legacy := ctrl.GenVpcLoadBalancer(vpcName)
	vpc := &kubeovnv1.Vpc{Name: vpcName, ResourceVersion: "7", Status: kubeovnv1.VpcStatus{TCPLoadBalancer: legacy.TCPLoadBalancer}}
	client := kubeovnfake.NewSimpleClientset(vpc)
	ctrl.config.KubeOvnClient = client
	fake.mockOvnClient.EXPECT().GetLoadBalancer(legacy.TCPLoadBalancer, true).Return(nil, nil)
	client.PrependReactor("patch", "vpcs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		require.Equal(t, "status", patch.GetSubresource())
		require.JSONEq(t, `{"metadata":{"resourceVersion":"7"},"status":{"tcpLoadBalancer":""}}`, string(patch.GetPatch()))
		return true, nil, apierrors.NewConflict(kubeovnv1.Resource("vpcs"), vpcName, errors.New("VPC changed"))
	})
	require.True(t, apierrors.IsConflict(ctrl.cleanupLegacyVpcLoadBalancers(vpc)))
}

func TestDeleteServiceScopedLoadBalancers(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{Namespace: "default", Name: "web", UID: types.UID("uid-delete")}
	fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil)
	if err := fake.fakeController.deleteServiceScopedLoadBalancers(svc); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteServiceScopedLoadBalancersExternalLocalTemplate(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-delete-eloc"),
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
		},
	}
	fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil)
	fake.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(nil, nil)
	fake.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{}, nil)
	if err := fake.fakeController.deleteServiceScopedLoadBalancers(svc); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupServiceExternalLocalTemplateState(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{Namespace: "default", Name: "web", UID: types.UID("uid-clean-eloc")}
	prefix := serviceExternalLocalTemplatePrefix(svc)
	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	staleVIP := "^" + prefix + "tcp_vip:80"
	fake.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{{
		Name:        lbName,
		ExternalIDs: map[string]string{serviceLBOwnerExternalID: string(svc.UID)},
		Vips:        map[string]string{staleVIP: "^backends", "172.19.0.100:80": "10.0.0.2:8080"},
	}}, nil)
	fake.mockOvnClient.EXPECT().LoadBalancerDeleteVip(lbName, staleVIP, true).Return(nil)
	fake.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{}, nil)
	if err := fake.fakeController.cleanupServiceExternalLocalTemplateState(svc); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteServiceScopedLBTrafficClass(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{Namespace: "default", Name: "web", UID: types.UID("uid-delete-class")}
	fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil)
	if err := fake.fakeController.deleteServiceScopedLBTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteServiceScopedLBExternalTraffic(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-delete-external"),
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
			{Protocol: corev1.ProtocolTCP},
			{Protocol: corev1.ProtocolUDP},
			{Protocol: corev1.ProtocolTCP},
		}},
	}
	fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Times(2).Return(nil)
	if err := fake.fakeController.deleteServiceScopedLBExternalTraffic(svc); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteServiceScopedLBExternalTrafficDeletesFamilyScopedLBs(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-delete-family-scoped"),
		Spec: corev1.ServiceSpec{
			Type:       corev1.ServiceTypeLoadBalancer,
			ClusterIPs: []string{"10.96.0.10", "fd00::10"},
			Ports:      []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}},
		},
	}
	base := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	ipv4 := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv4")
	ipv6 := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv6")
	internal := serviceScopedLBName(svc, corev1.ProtocolTCP)
	ownerIDs := serviceScopedLBExternalIDs(svc, util.DefaultVpc, serviceLBExternalTraffic)
	fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) error {
		for _, name := range []string{base, ipv4, ipv6} {
			if !filter(&ovnnb.LoadBalancer{Name: name, ExternalIDs: ownerIDs}) {
				t.Fatalf("external load balancer %q should be deleted", name)
			}
		}
		if filter(&ovnnb.LoadBalancer{Name: internal, ExternalIDs: ownerIDs}) {
			t.Fatalf("internal load balancer %q should be preserved", internal)
		}
		return nil
	}).Return(nil)

	if err := fake.fakeController.deleteServiceScopedLBExternalTraffic(svc); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteStaleServiceScopedLoadBalancers(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-stale-lb"),
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeCluster,
			Ports:                 []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "172.19.0.100"}}}},
	}
	stale := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	keep := serviceScopedExternalLBName(svc, corev1.ProtocolTCP, "172.19.0.100")
	fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) error {
		ownerIDs := map[string]string{
			serviceLBOwnerExternalID: string(svc.UID),
			serviceLBOwnerKindID:     serviceLBOwnerKind,
			serviceLBNamespaceID:     svc.Namespace,
			serviceLBNameExternalID:  svc.Name,
			serviceLBVersionID:       serviceLBVersion,
		}
		if !filter(&ovnnb.LoadBalancer{Name: stale, ExternalIDs: ownerIDs}) {
			t.Fatalf("stale unsuffixed external LB %q should be deleted", stale)
		}
		if filter(&ovnnb.LoadBalancer{Name: keep, ExternalIDs: ownerIDs}) {
			t.Fatalf("family-scoped external LB %q should be kept", keep)
		}
		if filter(&ovnnb.LoadBalancer{Name: stale, ExternalIDs: map[string]string{
			serviceLBOwnerExternalID: string(svc.UID),
			serviceLBOwnerKindID:     serviceLBOwnerKind,
			serviceLBNamespaceID:     svc.Namespace,
			serviceLBNameExternalID:  "victim",
			serviceLBVersionID:       serviceLBVersion,
		}}) {
			t.Fatal("load balancer owned by another name should not be deleted as stale")
		}
		return nil
	})
	if err := fake.fakeController.deleteStaleServiceScopedLoadBalancers(svc); err != nil {
		t.Fatal(err)
	}
}

func TestFinishServiceEndpointSliceReconcileDeletesFamilyScopedExternalLBsAfterIngressCleared(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-finish-family-scoped"),
		Annotations: map[string]string{util.VpcAnnotation: util.DefaultVpc},
		Spec: corev1.ServiceSpec{
			Type:       corev1.ServiceTypeLoadBalancer,
			ClusterIPs: []string{"10.96.0.10", "fd00::10"},
			Ports:      []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}},
		},
	}
	base := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	ipv4 := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv4")
	ipv6 := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv6")
	ownerIDs := serviceScopedLBExternalIDs(svc, util.DefaultVpc, serviceLBExternalTraffic)

	gomock.InOrder(
		fake.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(nil, nil),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) error {
			if !filter(&ovnnb.LoadBalancer{Name: base, ExternalIDs: ownerIDs}) {
				t.Fatalf("stale unsuffixed external load balancer %q should enter stale cleanup", base)
			}
			for _, name := range []string{ipv4, ipv6} {
				if filter(&ovnnb.LoadBalancer{Name: name, ExternalIDs: ownerIDs}) {
					t.Fatalf("family-scoped external load balancer %q should remain until external cleanup", name)
				}
			}
			return nil
		}),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) error {
			for _, name := range []string{base, ipv4, ipv6} {
				if !filter(&ovnnb.LoadBalancer{Name: name, ExternalIDs: ownerIDs}) {
					t.Fatalf("external load balancer %q should be deleted by final external cleanup", name)
				}
			}
			return nil
		}),
	)

	err := fake.fakeController.finishServiceEndpointSliceReconcile(&endpointSliceReconcileContext{
		service:           svc,
		vpc:               &kubeovnv1.Vpc{},
		vpcName:           util.DefaultVpc,
		desiredScopedVIPs: make(map[string]set.Set[string]),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCleanupServiceScopedLBVIPs(t *testing.T) {
	fake := newFakeController(t)
	svc := &corev1.Service{Namespace: "default", Name: "web", UID: types.UID("uid-clean-vips")}
	lbName := serviceScopedLBName(svc, corev1.ProtocolTCP)
	templateVIP := "^" + serviceTrafficDistributionVariablePrefix(svc) + "tcp_vip:80"
	fake.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{{
		Name: lbName,
		ExternalIDs: map[string]string{
			serviceLBOwnerExternalID: string(svc.UID),
			serviceLBVersionID:       serviceLBVersion,
		},
		Vips: map[string]string{
			"10.96.0.10:80": "10.0.0.2:8080",
			"10.96.0.10:81": "10.0.0.2:8081",
			templateVIP:     "^backends",
		},
	}}, nil)
	fake.mockOvnClient.EXPECT().LoadBalancerDeleteVip(lbName, "10.96.0.10:81", true).Return(nil)
	fake.mockOvnClient.EXPECT().LoadBalancerDeleteIPPortMapping(lbName, "10.96.0.10:81").Return(nil)
	desired := map[string]set.Set[string]{lbName: {"10.96.0.10:80": {}}}
	if err := fake.fakeController.cleanupServiceScopedLBVIPs(svc, desired); err != nil {
		t.Fatal(err)
	}
}

func TestGCServiceTrafficDistributionVariables(t *testing.T) {
	fake := newFakeController(t)
	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameZone
	svc := &corev1.Service{UID: types.UID("uid-active"), Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, TrafficDistribution: &trafficDistribution}}
	activePrefix := serviceTrafficDistributionVariablePrefix(svc)
	fake.mockOvnClient.EXPECT().DeleteChassisTemplateVariables(gomock.Any()).DoAndReturn(func(filter func(string) bool) error {
		if filter(activePrefix + "tcp_vip") {
			t.Fatal("active service variable selected for garbage collection")
		}
		if !filter(serviceTemplateVarRoot + "orphan_tcp_vip") {
			t.Fatal("orphan service variable not selected for garbage collection")
		}
		if filter("other_controller_variable") {
			t.Fatal("unmanaged variable selected for garbage collection")
		}
		return nil
	})
	if err := fake.fakeController.gcServiceTrafficDistributionVariables([]*corev1.Service{svc}); err != nil {
		t.Fatal(err)
	}
}

func TestGetDistributedIPPortMapping(t *testing.T) {
	pod := &corev1.Pod{
		Namespace: "default", Name: "backend",
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation: util.DefaultSubnet,
		},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:    []*corev1.Pod{pod},
		Subnets: []*kubeovnv1.Subnet{{Name: util.DefaultSubnet}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctrl := fake.fakeController
	service := &corev1.Service{Namespace: "default", Name: "web", Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}}}
	servicePort := corev1.ServicePort{Port: 80}
	endpoint := discoveryv1.Endpoint{Addresses: []string{"10.0.0.2"}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "default", Name: "backend"}}
	endpointSlice := &discoveryv1.EndpointSlice{
		Ports:     []discoveryv1.EndpointPort{{Port: new(int32(8080))}},
		Endpoints: []discoveryv1.Endpoint{endpoint},
	}
	portName := ovs.PodNameToPortName("backend", "default", util.OvnProvider)
	fake.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, true).Return(&ovnnb.LogicalSwitchPort{Name: portName}, nil)
	mapping, err := ctrl.getDistributedIPPortMapping(serviceEndpointCandidates([]*discoveryv1.EndpointSlice{endpointSlice}, servicePort, "10.96.0.10"), service)
	if err != nil {
		t.Fatal(err)
	}
	if mapping["10.0.0.2"] != portName {
		t.Fatalf("distributed mapping = %v, want backend mapped to %q", mapping, portName)
	}

	endpoint.TargetRef = nil
	endpointSlice.Endpoints = []discoveryv1.Endpoint{endpoint}
	if _, err := ctrl.getDistributedIPPortMapping(serviceEndpointCandidates([]*discoveryv1.EndpointSlice{endpointSlice}, servicePort, "10.96.0.10"), service); err == nil {
		t.Fatal("expected ready endpoint without target to fail")
	}
}

func TestGetDistributedIPPortMappingHostNetwork(t *testing.T) {
	for _, tt := range []struct {
		name        string
		serviceIP   string
		backendIP   string
		nodeName    string
		missingPort bool
		wantErr     string
	}{
		{name: "ipv4", serviceIP: "10.96.0.10", backendIP: "192.0.2.10", nodeName: "worker"},
		{name: "ipv6", serviceIP: "fd00:10:96::a", backendIP: "2001:db8::10", nodeName: "worker"},
		{name: "unassigned node", serviceIP: "10.96.0.10", backendIP: "192.0.2.10", wantErr: "has no node assigned"},
		{name: "missing node port", serviceIP: "10.96.0.10", backendIP: "192.0.2.10", nodeName: "worker", missingPort: true, wantErr: "does not exist"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				Namespace: "default", Name: "agent",
				Spec: corev1.PodSpec{HostNetwork: true, NodeName: tt.nodeName},
			}
			fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Pods:    []*corev1.Pod{pod},
				Subnets: []*kubeovnv1.Subnet{{Name: util.DefaultSubnet}},
			})
			if err != nil {
				t.Fatal(err)
			}
			portName := util.NodeLspName(pod.Spec.NodeName)
			if tt.nodeName != "" {
				var port *ovnnb.LogicalSwitchPort
				if !tt.missingPort {
					port = &ovnnb.LogicalSwitchPort{Name: portName}
				}
				fake.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, true).Return(port, nil)
			}
			service := &corev1.Service{Namespace: "default", Name: "agent", Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "agent"}}}
			endpointSlice := &discoveryv1.EndpointSlice{
				Ports: []discoveryv1.EndpointPort{{Port: new(int32(8080))}},
				Endpoints: []discoveryv1.Endpoint{{
					Addresses: []string{tt.backendIP},
					TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name},
				}},
			}
			mapping, err := fake.fakeController.getDistributedIPPortMapping(serviceEndpointCandidates([]*discoveryv1.EndpointSlice{endpointSlice}, corev1.ServicePort{Port: 80}, tt.serviceIP), service)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("getDistributedIPPortMapping() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("host-network agent must map to its node port: %v", err)
			}
			key := tt.backendIP
			if util.CheckProtocol(key) == kubeovnv1.ProtocolIPv6 {
				key = "[" + key + "]"
			}
			if len(mapping) != 1 || mapping[key] != portName {
				t.Fatalf("distributed mapping = %v, want %s mapped to %s", mapping, key, portName)
			}
		})
	}
}

func TestGetDistributedIPPortMappingHostNetworkCacheSkew(t *testing.T) {
	for _, tt := range []struct {
		name         string
		podUID       types.UID
		endpointUID  types.UID
		podNode      string
		endpointNode string
		regularPod   bool
		wantErr      string
	}{
		{name: "pod cache behind endpoint", podUID: "old", endpointUID: "new", podNode: "old-node", endpointNode: "new-node", wantErr: "UID"},
		{name: "endpoint cache behind pod", podUID: "new", endpointUID: "old", podNode: "new-node", endpointNode: "old-node", wantErr: "UID"},
		{name: "node mismatch without UID", podNode: "old-node", endpointNode: "new-node", wantErr: "node"},
		{name: "regular pod replaced by host-network pod", podUID: "old", endpointUID: "new", podNode: "old-node", endpointNode: "new-node", regularPod: true, wantErr: "UID"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				Namespace: "default", Name: "agent", UID: tt.podUID,
				Annotations: map[string]string{util.LogicalSwitchAnnotation: util.DefaultSubnet},
				Spec:        corev1.PodSpec{HostNetwork: !tt.regularPod, NodeName: tt.podNode},
			}
			fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Pods:    []*corev1.Pod{pod},
				Subnets: []*kubeovnv1.Subnet{{Name: util.DefaultSubnet}},
			})
			if err != nil {
				t.Fatal(err)
			}
			// Both ports exist: stale cache data must fail before choosing a chassis.
			for _, node := range []string{"old-node", "new-node"} {
				portName := util.NodeLspName(node)
				fake.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, true).
					Return(&ovnnb.LogicalSwitchPort{Name: portName}, nil).AnyTimes()
			}
			if tt.regularPod {
				portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
				fake.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, true).
					Return(&ovnnb.LogicalSwitchPort{Name: portName}, nil).AnyTimes()
			}
			svc := &corev1.Service{Namespace: "default", Name: "agent", Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "agent"}}}
			endpointSlice := &discoveryv1.EndpointSlice{
				Ports: []discoveryv1.EndpointPort{{Port: new(int32(8080))}},
				Endpoints: []discoveryv1.Endpoint{{
					Addresses: []string{"192.0.2.20"}, NodeName: new(tt.endpointNode),
					TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: tt.endpointUID},
				}},
			}
			if tt.endpointUID == "old" {
				endpointSlice.Endpoints[0].Addresses = []string{"192.0.2.10"}
			}
			mapping, err := fake.fakeController.getDistributedIPPortMapping(serviceEndpointCandidates([]*discoveryv1.EndpointSlice{endpointSlice}, corev1.ServicePort{Port: 80}, "10.96.0.10"), svc)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("cache skew must retry instead of installing mapping %v: error = %v, want %q", mapping, err, tt.wantErr)
			}

			// Once both caches converge on the replacement Pod, retry must succeed.
			pod = pod.DeepCopy()
			pod.UID, pod.Spec.NodeName, pod.Spec.HostNetwork = "new", "new-node", true
			if err := fake.fakeInformers.podInformer.Informer().GetIndexer().Update(pod); err != nil {
				t.Fatal(err)
			}
			endpointSlice.Endpoints[0].TargetRef.UID = pod.UID
			endpointSlice.Endpoints[0].NodeName = new(pod.Spec.NodeName)
			endpointSlice.Endpoints[0].Addresses = []string{"192.0.2.20"}
			mapping, err = fake.fakeController.getDistributedIPPortMapping(serviceEndpointCandidates([]*discoveryv1.EndpointSlice{endpointSlice}, corev1.ServicePort{Port: 80}, "10.96.0.10"), svc)
			if err != nil {
				t.Fatalf("retry after cache convergence: %v", err)
			}
			if len(mapping) != 1 || mapping["192.0.2.20"] != util.NodeLspName("new-node") {
				t.Fatalf("replacement backend mapping = %v, want new-node", mapping)
			}
		})
	}
}

func TestServiceEndpointCandidatesTerminatingFallback(t *testing.T) {
	ready, notReady := true, false
	terminating := true
	httpName, otherName := "http", "other"
	localNode, remoteNode := "local", "remote"
	servicePort := corev1.ServicePort{Name: httpName, Port: 80}
	endpointSlices := []*discoveryv1.EndpointSlice{
		{
			Ports: []discoveryv1.EndpointPort{{Name: &httpName, Port: new(int32(8080))}},
			Endpoints: []discoveryv1.Endpoint{
				{Addresses: []string{"10.0.0.2", "fd00::2"}, NodeName: &localNode, Conditions: discoveryv1.EndpointConditions{Ready: &notReady, Terminating: &terminating}},
				{Addresses: []string{"10.0.0.3"}, NodeName: &remoteNode, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
			},
		},
		{
			Ports:     []discoveryv1.EndpointPort{{Name: &otherName, Port: new(int32(9090))}},
			Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.4"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}}},
		},
	}

	if got := endpointBackends(serviceEndpointCandidates(endpointSlices, servicePort, "10.96.0.10")); !slices.Equal(got, []string{"10.0.0.3:8080"}) {
		t.Fatalf("backends with a ready endpoint = %v, want ready endpoint only", got)
	}
	if got := serviceEndpointBackendsOnNode(endpointSlices, servicePort, "10.96.0.10", localNode); !slices.Equal(got, []string{"10.0.0.2:8080"}) {
		t.Fatalf("local backends with only a remote ready endpoint = %v, want local serving and terminating fallback", got)
	}

	endpointSlices[0].Endpoints[1].Conditions.Ready = &notReady
	if got := endpointBackends(serviceEndpointCandidates(endpointSlices, servicePort, "10.96.0.10")); !slices.Equal(got, []string{"10.0.0.2:8080"}) {
		t.Fatalf("backends without a ready endpoint = %v, want serving and terminating fallback", got)
	}
	endpointSlices[0].Endpoints[0].Conditions.Serving = new(false)
	if got := endpointBackends(serviceEndpointCandidates(endpointSlices, servicePort, "10.96.0.10")); len(got) != 0 {
		t.Fatalf("backends without a ready or serving terminating endpoint = %v, want none", got)
	}
}

func TestUpdateSubnetLoadBalancersIncludesScopedLoadBalancers(t *testing.T) {
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-new-subnet"),
		Spec: corev1.ServiceSpec{
			SessionAffinity: corev1.ServiceAffinityClientIP,
			Ports:           []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}},
		},
	}
	routerRuleSvc := &corev1.Service{
		Namespace: "default", Name: "rlr-rlr1", UID: types.UID("rlr-service-uid"),
		Annotations: map[string]string{
			util.RouterLBRuleVipsAnnotation: "192.0.2.10",
			util.VpcAnnotation:              util.DefaultVpc,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Ports:     []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}},
		},
	}
	setServiceScopedLBOwner(routerRuleSvc, routerLBRuleLBOwnerKind, "rlr1", "rlr-uid")
	otherVPCRouterRuleSvc := routerRuleSvc.DeepCopy()
	otherVPCRouterRuleSvc.Name = "rlr-rlr2"
	otherVPCRouterRuleSvc.Annotations[util.VpcAnnotation] = "other-vpc"
	setServiceScopedLBOwner(otherVPCRouterRuleSvc, routerLBRuleLBOwnerKind, "rlr2", "other-rlr-uid")
	switchRuleSvc := routerRuleSvc.DeepCopy()
	switchRuleSvc.Name = "slr-slr1"
	setServiceScopedLBOwner(switchRuleSvc, switchLBRuleLBOwnerKind, "slr1", "slr-uid")

	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{
		svc,
		routerRuleSvc,
		otherVPCRouterRuleSvc,
		switchRuleSvc,
	}})
	if err != nil {
		t.Fatal(err)
	}
	fake.fakeController.config.EnableOvnLB = true
	vpc := &kubeovnv1.Vpc{
		Name: util.DefaultVpc,
		Status: kubeovnv1.VpcStatus{
			TCPLoadBalancer:         "tcp",
			TCPSessionLoadBalancer:  "tcp-session",
			UDPLoadBalancer:         "udp",
			UDPSessionLoadBalancer:  "udp-session",
			SctpLoadBalancer:        "sctp",
			SctpSessionLoadBalancer: "sctp-session",
		},
	}
	subnet := &kubeovnv1.Subnet{Name: "new-subnet", Spec: kubeovnv1.SubnetSpec{EnableLb: new(true)}}
	fake.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancers(
		subnet.Name,
		ovsdb.MutateOperationInsert,
		serviceScopedLBNameForTrafficClass(routerRuleSvc, corev1.ProtocolTCP, serviceLBExternalTraffic),
		serviceScopedLBName(svc, corev1.ProtocolTCP),
		serviceScopedLBNameForTrafficClass(switchRuleSvc, corev1.ProtocolTCP, serviceLBExternalTraffic),
	).Return(nil)
	if err := fake.fakeController.updateSubnetLoadBalancers(subnet, vpc); err != nil {
		t.Fatal(err)
	}
}

func TestAttachServiceScopedLoadBalancersToRouter(t *testing.T) {
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*kubeovnv1.Vpc{
		{Name: util.DefaultVpc},
		{Name: "other-vpc"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers(util.DefaultVpc, ovsdb.MutateOperationInsert, "svc-lb").Return(nil)
	fake.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers("other-vpc", ovsdb.MutateOperationDelete, "svc-lb").Return(nil)
	if err := fake.fakeController.attachServiceScopedLoadBalancersToRouter(util.DefaultVpc, "svc-lb"); err != nil {
		t.Fatal(err)
	}
}

func TestDecorateDistributedIPPortMapping(t *testing.T) {
	mapping := IPPortMapping{"10.0.0.2": "pod-backend"}
	decorateIPPortMappingWithHealthCheck(mapping, "10.0.0.10")
	if mapping["10.0.0.2"] != "pod-backend:10.0.0.10" {
		t.Fatalf("decorated mapping = %v", mapping)
	}
	decorateIPPortMappingWithHealthCheck(mapping, "")
	if mapping["10.0.0.2"] != "pod-backend:10.0.0.10" {
		t.Fatalf("empty source IP changed mapping = %v", mapping)
	}

	ipv6Mapping := IPPortMapping{"[fd00::2]": "pod-backend"}
	decorateIPPortMappingWithHealthCheck(ipv6Mapping, "fd00::10")
	if ipv6Mapping["[fd00::2]"] != "pod-backend:[fd00::10]" {
		t.Fatalf("IPv6 decorated mapping = %v", ipv6Mapping)
	}
}

func TestServiceScopedInternalLBFamilies(t *testing.T) {
	single := &corev1.Service{Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10"}}}
	if got := serviceScopedInternalLBFamilies(single); len(got) != 1 || got[0] != "" {
		t.Fatalf("single-stack families = %v, want [\"\"]", got)
	}

	dual := &corev1.Service{Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10", "fd00::10"}}}
	if got := serviceScopedInternalLBFamilies(dual); len(got) != 1 || got[0] != "" {
		t.Fatalf("non-template dual-stack families = %v, want [\"\"]", got)
	}

	trafficDistribution := corev1.ServiceTrafficDistributionPreferSameZone
	template := &corev1.Service{Spec: corev1.ServiceSpec{
		Type:                corev1.ServiceTypeClusterIP,
		ClusterIPs:          []string{"10.96.0.10", "fd00::10"},
		TrafficDistribution: &trafficDistribution,
	}}
	got := serviceScopedInternalLBFamilies(template)
	if len(got) != 2 {
		t.Fatalf("template dual-stack families = %v, want ipv4 and ipv6", got)
	}
	want := set.Set[string]{"ipv4": {}, "ipv6": {}}
	for _, family := range got {
		if _, ok := want[family]; !ok {
			t.Fatalf("template dual-stack families = %v, unexpected %q", got, family)
		}
		delete(want, family)
	}
}

func TestServiceUsesExternalLocalTemplate(t *testing.T) {
	svc := &corev1.Service{Spec: corev1.ServiceSpec{
		Type:                  corev1.ServiceTypeLoadBalancer,
		ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
	}}
	if !serviceUsesExternalLocalTemplate(svc) {
		t.Fatal("LoadBalancer ETP Local must use external local templates")
	}
	svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyTypeCluster
	if serviceUsesExternalLocalTemplate(svc) {
		t.Fatal("LoadBalancer ETP Cluster must not use external local templates")
	}
	svc.Spec.Type = corev1.ServiceTypeClusterIP
	svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyTypeLocal
	if serviceUsesExternalLocalTemplate(svc) {
		t.Fatal("ClusterIP must not use external local templates")
	}
}

func TestServiceScopedExternalLBFamilies(t *testing.T) {
	svc := &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP}}
	if got := serviceScopedExternalLBFamilies(svc); len(got) != 1 || got[0] != "" {
		t.Fatalf("non-template families = %v, want [\"\"]", got)
	}
	svc = &corev1.Service{
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
			ClusterIPs:            []string{"fd00::10"},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "fc00::64"}}}},
	}
	got := serviceScopedExternalLBFamilies(svc)
	if len(got) != 1 || got[0] != "ipv6" {
		t.Fatalf("ipv6 families = %v, want [ipv6]", got)
	}
	ipv4svc := &corev1.Service{
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeCluster,
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "172.19.0.100"}}}},
	}
	got = serviceScopedExternalLBFamilies(ipv4svc)
	if len(got) != 1 || got[0] != "ipv4" {
		t.Fatalf("ipv4 cluster etp families = %v, want [ipv4]", got)
	}
	wantName := serviceScopedLBNameForTrafficClassAndFamily(ipv4svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv4")
	if name := serviceScopedExternalLBName(ipv4svc, corev1.ProtocolTCP, "172.19.0.100"); name != wantName {
		t.Fatalf("cluster etp external LB name = %q, want %q", name, wantName)
	}
	nodePort := &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeNodePort, Ports: []corev1.ServicePort{{NodePort: 30080}}}}
	if got = serviceScopedExternalLBFamilies(nodePort); !slices.Equal(got, []string{""}) {
		t.Fatalf("NodePort external families = %v, want one static LB", got)
	}
}

func TestEnsureServiceScopedLBExternalETPLocalIPv6SetsAddressFamily(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-eloc-ipv6"),
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
			ClusterIPs:            []string{"fd00::10"},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "fc00::64"}}}},
	}
	lbName := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv6")
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().CreateLoadBalancer(lbName, "tcp").Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerSelectionFields(lbName, []string(nil)).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerExternalIDs(lbName, gomock.Eq(serviceScopedLBExternalIDs(svc, ctrl.config.ClusterRouter, serviceLBExternalTraffic))).Return(nil),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancerAffinityTimeout(lbName).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerDistributed(lbName, false).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerTemplate(lbName, true).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerAddressFamily(lbName, "ipv6").Return(nil),
	)
	if _, err := ctrl.ensureServiceScopedLBForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv6"); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureServiceScopedLBExternalETPLocalEnablesTemplate(t *testing.T) {
	fake := newFakeController(t)
	ctrl := fake.fakeController
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-eloc-ensure"),
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
		},
	}
	lbName := serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic)
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().CreateLoadBalancer(lbName, "tcp").Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerSelectionFields(lbName, []string(nil)).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerExternalIDs(lbName, gomock.Eq(serviceScopedLBExternalIDs(svc, ctrl.config.ClusterRouter, serviceLBExternalTraffic))).Return(nil),
		fake.mockOvnClient.EXPECT().DeleteLoadBalancerAffinityTimeout(lbName).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerDistributed(lbName, false).Return(nil),
		fake.mockOvnClient.EXPECT().SetLoadBalancerTemplate(lbName, true).Return(nil),
	)
	if _, err := ctrl.ensureServiceScopedLBForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, ""); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileServiceExternalLocalTemplate(t *testing.T) {
	fake := newFakeController(t)
	nodeA := "node-a"
	svc := &corev1.Service{
		Namespace: "default", Name: "web", UID: types.UID("uid-eloc-reconcile"),
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeLocal,
			Ports:                 []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80}},
		},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "172.19.0.100"}}}},
	}
	endpointSlices := []*discoveryv1.EndpointSlice{{
		Ports: []discoveryv1.EndpointPort{{Name: new("http"), Port: new(int32(8080))}},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.2"}, NodeName: &nodeA},
			{Addresses: []string{"10.0.0.3"}, NodeName: new("node-b")},
		},
	}}
	vpc := &kubeovnv1.Vpc{Status: kubeovnv1.VpcStatus{
		TCPLoadBalancer:        "tcp",
		TCPSessionLoadBalancer: "tcp-session",
	}}
	chassises := []ovnsb.Chassis{
		{Name: "chassis-a", Hostname: "node-a"},
		{Name: "chassis-x", Hostname: "node-x"},
	}
	prefix := serviceExternalLocalTemplatePrefix(svc)
	base := prefix + "tcp_" + util.Sha256Hash([]byte("172.19.0.100:80"))[:8]
	vipVariable, backendVariable := base+"_vip", base+"_backends"
	templateVIP := "^" + vipVariable + ":80"
	lbName := serviceScopedLBNameForTrafficClassAndFamily(svc, corev1.ProtocolTCP, serviceLBExternalTraffic, "ipv4")
	staleVIP := "^" + prefix + "stale_vip:81"

	fake.mockOvnSbClient.EXPECT().ListChassis().Return(&chassises, nil)
	fake.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return([]ovnnb.LoadBalancer{{
		Name:        lbName,
		ExternalIDs: map[string]string{serviceLBOwnerExternalID: string(svc.UID)},
		Vips: map[string]string{
			templateVIP: "^" + backendVariable,
			staleVIP:    "^old_backends",
		},
	}}, nil)
	fake.mockOvnClient.EXPECT().ReconcileTemplateVIPAndChassisVariables(
		[]ovs.TemplateVIPMigration{{
			LoadBalancer:     lbName,
			VIP:              templateVIP,
			Backends:         []string{"^" + backendVariable},
			OldVIP:           "172.19.0.100:80",
			OldLoadBalancers: []string{serviceScopedLBNameForTrafficClass(svc, corev1.ProtocolTCP, serviceLBExternalTraffic), lbName},
		}},
		[]ovs.TemplateVIPDeletion{{LoadBalancer: lbName, VIP: staleVIP}},
		[]ovs.ChassisTemplateVariableReconciliation{
			{Chassis: "chassis-a", Prefix: prefix, Variables: map[string]string{vipVariable: "172.19.0.100", backendVariable: "10.0.0.2:8080"}},
			{Chassis: "chassis-x", Prefix: prefix, Variables: map[string]string{}},
		},
	).Return(nil)

	if err := fake.fakeController.reconcileServiceExternalLocalTemplate(&endpointSliceReconcileContext{
		service:        svc,
		endpointSlices: endpointSlices,
		vpc:            vpc,
		profile: endpointSliceServiceProfile{
			lbVips:               []string{"172.19.0.100"},
			trafficClasses:       map[string]serviceLBTrafficClass{"172.19.0.100": serviceLBExternalTraffic},
			externalVIPNode:      "node-a",
			serviceL2StatusReady: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
}
