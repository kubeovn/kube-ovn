package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/exp/collection/set"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	netlisters "k8s.io/client-go/listers/networking/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/keymutex"
	kubevirtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/kubecli"
	v1alpha1 "sigs.k8s.io/network-policy-api/apis/v1alpha1"
	v1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"
	anplisters "sigs.k8s.io/network-policy-api/pkg/client/listers/apis/v1alpha1"
	cnplisters "sigs.k8s.io/network-policy-api/pkg/client/listers/apis/v1beta1"

	mockovs "github.com/kubeovn/kube-ovn/mocks/pkg/ovs"
	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovnlisters "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnsb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func newLogicalRouterPort(lrName, lrpName, mac string, networks []string) *ovnnb.LogicalRouterPort {
	return &ovnnb.LogicalRouterPort{
		Name:     lrpName,
		MAC:      mac,
		Networks: networks,
		ExternalIDs: map[string]string{
			"lr":     lrName,
			"vendor": util.CniTypeName,
		},
	}
}

func Test_logicalRouterPortFilter(t *testing.T) {
	t.Parallel()

	exceptPeerPorts := set.Of[string]("except-lrp-0", "except-lrp-1")

	lrpNames := []string{"other-0", "other-1", "other-2", "except-lrp-0", "except-lrp-1"}
	lrps := make([]*ovnnb.LogicalRouterPort, 0)
	for _, lrpName := range lrpNames {
		lrp := newLogicalRouterPort("", lrpName, "", nil)
		peer := lrpName + "-peer"
		lrp.Peer = &peer
		lrps = append(lrps, lrp)
	}

	filterFunc := logicalRouterPortFilter(exceptPeerPorts)

	for _, lrp := range lrps {
		if exceptPeerPorts.Contains(lrp.Name) {
			require.False(t, filterFunc(lrp))
		} else {
			require.True(t, filterFunc(lrp))
		}
	}
}

func TestGcSecurityGroupSkipsVpcEgressGatewayPortGroup(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	mockOvnClient.EXPECT().ListPortGroups(map[string]string{"vendor": util.CniTypeName}).Return([]ovnnb.PortGroup{{
		Name: "VEG.0b5177562709",
		ExternalIDs: map[string]string{
			"af":                           "4",
			ovs.ExternalIDVendor:           util.CniTypeName,
			ovs.ExternalIDVpcEgressGateway: "default/egress-ha-a",
		},
	}}, nil)
	mockOvnClient.EXPECT().DeletePortGroup(gomock.Any()).Times(0)

	require.NoError(t, ctrl.gcSecurityGroup())
}

func TestGcNetworkPolicyQueuesNormalizedPortGroupDeletion(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	ctrl.config.EnableNP = true
	ctrl.deleteNpQueue = newTypedRateLimitingQueue[networkPolicyDeleteRequest]("TestDeleteNetworkPolicy", nil)
	ctrl.npsLister = netlisters.NewNetworkPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	ctrl.nodesLister = corelisters.NewNodeLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	ctrl.subnetsLister = kubeovnlisters.NewSubnetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	t.Cleanup(ctrl.deleteNpQueue.ShutDown)

	fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{networkPolicyKey: ""}).Return([]ovnnb.PortGroup{{
		Name:        "np1test.default",
		ExternalIDs: map[string]string{networkPolicyKey: "default/np1test"},
	}}, nil)
	// Enabled NetworkPolicy cleanup runs through the serialized delete worker;
	// GC must not delete a port group after a replacement policy appears.
	fakeController.mockOvnClient.EXPECT().DeletePortGroup().Return(nil)

	require.NoError(t, ctrl.gcNetworkPolicy())
	require.Equal(t, 1, ctrl.deleteNpQueue.Len())
	request, shutdown := ctrl.deleteNpQueue.Get()
	require.False(t, shutdown)
	ctrl.deleteNpQueue.Done(request)
	require.Equal(t, "default/np1test", request.key)
	require.Equal(t, "np1test.default", request.portGroupName)
}

func TestGcVPCDNSWhenOvnLBDisabledDeletesGeneratedResources(t *testing.T) {
	const name = "dns1"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		VpcDNSs: []*kubeovnv1.VpcDns{{Name: name}},
		SwitchLBRules: []*kubeovnv1.SwitchLBRule{{
			Name:   genVpcDNSDpName(name),
			Labels: map[string]string{util.VpcDNSNameLabel: "true"},
		}},
		Deployments: []*appsv1.Deployment{{
			Name:      genVpcDNSDpName(name),
			Namespace: metav1.NamespaceSystem,
			Labels:    map[string]string{util.VpcDNSNameLabel: "true"},
		}},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableOvnLB = false

	require.NoError(t, fc.fakeController.gcVPCDNS())
	_, err = fc.kubeClient.AppsV1().Deployments(metav1.NamespaceSystem).Get(
		context.Background(), genVpcDNSDpName(name), metav1.GetOptions{},
	)
	require.True(t, k8serrors.IsNotFound(err))
	_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().SwitchLBRules().Get(
		context.Background(), genVpcDNSDpName(name), metav1.GetOptions{},
	)
	require.True(t, k8serrors.IsNotFound(err))
	_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().VpcDnses().Get(
		context.Background(), name, metav1.GetOptions{},
	)
	require.NoError(t, err)
}

// The workers already run when the startup gc does, so they can delete an object between the list and
// the delete of the gc. The gc must go on: its errors stop the controller.
func TestGcToleratesObjectsDeletedMeanwhile(t *testing.T) {
	dnsLabels := map[string]string{util.VpcDNSNameLabel: "true"}
	natGwLabels := map[string]string{util.VpcNatGatewayLabel: "true"}
	opts := &FakeControllerOptions{}
	for _, name := range []string{"a", "b"} {
		opts.Deployments = append(opts.Deployments, &appsv1.Deployment{Name: genVpcDNSDpName(name), Namespace: metav1.NamespaceSystem, Labels: dnsLabels})
		opts.SwitchLBRules = append(opts.SwitchLBRules, &kubeovnv1.SwitchLBRule{Name: genVpcDNSDpName(name), Labels: dnsLabels})
		opts.VpcNatGateways = append(opts.VpcNatGateways, &kubeovnv1.VpcNatGateway{Name: name, Spec: kubeovnv1.VpcNatGatewaySpec{Vpc: "deleted"}})
		opts.StatefulSets = append(opts.StatefulSets, &appsv1.StatefulSet{Name: util.GenNatGwName("orphan-" + name), Namespace: metav1.NamespaceSystem, Labels: natGwLabels})
	}

	for _, tt := range []struct {
		resource string
		gc       func(*Controller) error
	}{
		{"deployments", (*Controller).gcVPCDNS},
		{"switch-lb-rules", (*Controller).gcVPCDNS},
		{"vpc-nat-gateways", (*Controller).gcVpcNatGateway},
		{"statefulsets", (*Controller).gcVpcNatGateway},
	} {
		t.Run(tt.resource, func(t *testing.T) {
			fc, err := newFakeControllerWithOptions(t, opts)
			require.NoError(t, err)
			c := fc.fakeController
			c.config.PodNamespace = metav1.NamespaceSystem

			var deleted []string
			notFound := func(action k8stesting.Action) (bool, runtime.Object, error) {
				name := action.(k8stesting.DeleteAction).GetName()
				deleted = append(deleted, name)
				return true, nil, k8serrors.NewNotFound(action.GetResource().GroupResource(), name)
			}
			for _, client := range []any{c.config.KubeClient, c.config.KubeOvnClient} {
				client.(interface {
					PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
				}).PrependReactor("delete", tt.resource, notFound)
			}

			require.NoError(t, tt.gc(c))
			require.Len(t, deleted, 2, "the gc must go on after the first object")
		})
	}
}

// A gateway whose delete returns NotFound no longer exists: its leftover StatefulSet must not be kept.
func TestGcVpcNatGatewayDeletesStatefulSetOfGoneGateway(t *testing.T) {
	const name = "gone"
	stsName := util.GenNatGwName(name)
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		VpcNatGateways: []*kubeovnv1.VpcNatGateway{{Name: name, Spec: kubeovnv1.VpcNatGatewaySpec{Vpc: "deleted"}}},
		StatefulSets: []*appsv1.StatefulSet{{
			Name: stsName, Namespace: metav1.NamespaceSystem, Labels: map[string]string{util.VpcNatGatewayLabel: "true"},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.PodNamespace = metav1.NamespaceSystem

	// delete the gateway from the API server only: the lister still has it
	c.config.KubeOvnClient.(interface {
		PrependReactor(verb, resource string, reaction k8stesting.ReactionFunc)
	}).PrependReactor("delete", "vpc-nat-gateways", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewNotFound(action.GetResource().GroupResource(), name)
	})

	require.NoError(t, c.gcVpcNatGateway())
	_, err = c.config.KubeClient.AppsV1().StatefulSets(metav1.NamespaceSystem).Get(context.Background(), stsName, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "the StatefulSet of a gone gateway must be deleted, got: %v", err)
}

func TestGcRouterLBRulesWhenOvnLBDisabledDeletesGeneratedServices(t *testing.T) {
	const name = "rlr1"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		RouterLBRules: []*kubeovnv1.RouterLBRule{{Name: name}},
		Services: []*corev1.Service{{
			Name:      generateRlrSvcName(name),
			Namespace: metav1.NamespaceDefault,
			Annotations: map[string]string{
				util.RouterLBRuleVipsAnnotation: "192.0.2.1",
			},
		}},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableOvnLB = false

	require.NoError(t, fc.fakeController.gcRouterLBRules())
	_, err = fc.kubeClient.CoreV1().Services(metav1.NamespaceDefault).Get(
		context.Background(), generateRlrSvcName(name), metav1.GetOptions{},
	)
	require.True(t, k8serrors.IsNotFound(err))
	_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().RouterLBRules().Get(
		context.Background(), name, metav1.GetOptions{},
	)
	require.NoError(t, err)
}

func TestGcLoadBalancerKeepsLegacyRowWhenDnatAppearsAfterList(t *testing.T) {
	const vpcName, lbName, subnetName = "vpc1", "vpc-vpc1-tcp-load", "subnet1"
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("ovn-lb-enabled=%t", enabled), func(t *testing.T) {
			vpc := vipAttachTestVpc(vpcName, lbName)
			vpc.Status.Subnets = []string{subnetName}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Vpcs: []*kubeovnv1.Vpc{vpc}, Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet(subnetName, vpcName)},
				OvnDnatRules: []*kubeovnv1.OvnDnatRule{{Name: lbName, UID: "dnat-uid"}},
			})
			require.NoError(t, err)
			c := fc.fakeController
			c.config.EnableOvnLB = enabled
			nb := newInMemoryOVNNbClient(t)
			c.OVNNbClient = nb
			require.NoError(t, nb.CreateLoadBalancer(lbName, "tcp"))
			require.NoError(t, nb.LoadBalancerAddVip(lbName, "10.96.0.10:80", "10.0.0.2:8080"))
			require.NoError(t, nb.CreateBareLogicalSwitch(subnetName))
			require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers(subnetName, ovsdb.MutateOperationInsert, lbName))

			// The name check sees a DNAT rule missing from the earlier GC snapshot.
			gc := c.gcLoadBalancersEnabled
			if !enabled {
				gc = c.gcLoadBalancersDisabled
			}
			require.NoError(t, gc(set.Of[string](), set.Of[string]()))
			lb, err := nb.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.Equal(t, "10.0.0.2:8080", lb.Vips["10.96.0.10:80"])
			ls, err := nb.GetLogicalSwitch(subnetName, false)
			require.NoError(t, err)
			require.Equal(t, []string{lb.UUID}, ls.LoadBalancer)
		})
	}
}

func TestGcLoadBalancerRechecksDnatOwnerBeforeDeleting(t *testing.T) {
	const name, vpc = "ordinary-dnat", "test-vpc"
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableOvnLB = true
	client := c.config.KubeOvnClient.KubeovnV1().OvnDnatRules()
	// A DNAT can derive its VPC from the target IP before its status records it.
	dnat := &kubeovnv1.OvnDnatRule{Name: name, UID: "new-uid"}
	row := ovnnb.LoadBalancer{Name: name, ExternalIDs: dnatLoadBalancerExternalIDs(dnat, vpc)}
	fc.mockOvnClient.EXPECT().DeleteChassisTemplateVariables(gomock.Any()).Return(nil)
	fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
		// The rule reaches the API before its informer sees the creation.
		_, err := client.Create(t.Context(), dnat, metav1.CreateOptions{})
		require.NoError(t, err)
		require.True(t, filter(&row))
		return []ovnnb.LoadBalancer{row}, nil
	})
	require.NoError(t, c.gcLoadBalancer())
}

func TestGcLoadBalancerRechecksServiceOwnerBeforeDeleting(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableOvnLB = true
	svc := &corev1.Service{
		Name: "service", Namespace: "default", UID: "new-uid",
		Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10"},
	}
	row := ovnnb.LoadBalancer{Name: "service-lb", ExternalIDs: map[string]string{
		"vendor": util.CniTypeName, serviceLBOwnerKindID: serviceLBOwnerKind,
		serviceLBOwnerExternalID: string(svc.UID), serviceLBNameExternalID: svc.Name,
		serviceLBNamespaceID: svc.Namespace, serviceLBVersionID: serviceLBVersion,
	}}
	orphan := ovnnb.LoadBalancer{Name: "previous-service-lb", ExternalIDs: maps.Clone(row.ExternalIDs)}
	orphan.ExternalIDs[serviceLBOwnerExternalID] = "old-uid"
	fc.mockOvnClient.EXPECT().DeleteChassisTemplateVariables(gomock.Any()).Return(nil)
	fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
		_, err := c.config.KubeClient.CoreV1().Services(svc.Namespace).Create(t.Context(), svc, metav1.CreateOptions{})
		require.NoError(t, err)
		require.True(t, filter(&row))
		require.True(t, filter(&orphan))
		return []ovnnb.LoadBalancer{row, orphan}, nil
	})
	fc.mockOvnClient.EXPECT().DeleteLoadBalancerIfUnchanged(&orphan).Return(true, nil)
	require.NoError(t, c.gcLoadBalancer())
}

func TestGcLoadBalancerContinuesAfterLegacyVpcStatusConflict(t *testing.T) {
	const vpcName, lbName = "vpc1", "vpc-vpc1-tcp-load"
	vpc := vipAttachTestVpc(vpcName, lbName)
	vpc.ResourceVersion = "7"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*kubeovnv1.Vpc{vpc}})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.EnableOvnLB = true
	client := kubeovnfake.NewSimpleClientset(vpc)
	c.config.KubeOvnClient = client
	client.PrependReactor("patch", "vpcs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patch := action.(k8stesting.PatchAction)
		require.Equal(t, "status", patch.GetSubresource())
		require.JSONEq(t, `{"metadata":{"resourceVersion":"7"},"status":{"tcpLoadBalancer":""}}`, string(patch.GetPatch()))
		return true, nil, k8serrors.NewConflict(kubeovnv1.Resource("vpcs"), vpcName, errors.New("VPC changed"))
	})
	fc.mockOvnClient.EXPECT().DeleteChassisTemplateVariables(gomock.Any()).Return(nil)
	fc.mockOvnClient.EXPECT().GetLoadBalancer(lbName, true).Return(nil, nil)
	fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(nil, nil)

	require.NoError(t, c.gcLoadBalancer())
	current, err := client.KubeovnV1().Vpcs().Get(t.Context(), vpcName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, lbName, current.Status.TCPLoadBalancer)
}

func TestGcLoadBalancerWhenOvnLBDisabledDeletesOwnedOrphans(t *testing.T) {
	const (
		vpcName    = "vpc1"
		subnetName = "subnet1"
		orphanLB   = "orphan-lb"
		keptLB     = "keep-dnat"
	)
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
		}},
		Vpcs: []*kubeovnv1.Vpc{{
			Name: vpcName,
			Status: kubeovnv1.VpcStatus{
				Subnets:                 []string{subnetName},
				TCPLoadBalancer:         "tcp-lb",
				TCPSessionLoadBalancer:  "tcp-session-lb",
				UDPLoadBalancer:         "udp-lb",
				UDPSessionLoadBalancer:  "udp-session-lb",
				SctpLoadBalancer:        "sctp-lb",
				SctpSessionLoadBalancer: "sctp-session-lb",
			},
		}},
		OvnDnatRules: []*kubeovnv1.OvnDnatRule{{
			Name: keptLB, UID: types.UID("live-dnat-uid"),
			Spec: kubeovnv1.OvnDnatRuleSpec{Vpc: vpcName},
		}},
	})
	require.NoError(t, err)
	fc.fakeController.config.EnableOvnLB = false

	fc.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancersWithLegacy(
		subnetName, ovsdb.MutateOperationDelete, nil,
		[]string{"tcp-lb", "tcp-session-lb", "udp-lb", "udp-session-lb", "sctp-lb", "sctp-session-lb"},
	).Return(nil)
	fc.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).DoAndReturn(func(filter func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
		rows := []ovnnb.LoadBalancer{
			{Name: orphanLB, ExternalIDs: map[string]string{"vendor": util.CniTypeName}},
			{Name: keptLB, ExternalIDs: map[string]string{"vendor": util.CniTypeName}},
		}
		live := &kubeovnv1.OvnDnatRule{Name: keptLB, UID: types.UID("live-dnat-uid"), Spec: kubeovnv1.OvnDnatRuleSpec{Vpc: vpcName}}
		orphan := live.DeepCopy()
		orphan.UID = types.UID("deleted-dnat-uid")
		rows = append(rows, ovnnb.LoadBalancer{Name: "live-owned-lb", ExternalIDs: dnatLoadBalancerExternalIDs(live, vpcName)})
		rows = append(rows, ovnnb.LoadBalancer{Name: "orphan-owned-lb", ExternalIDs: dnatLoadBalancerExternalIDs(orphan, vpcName)})
		wrongScope := dnatLoadBalancerExternalIDs(live, vpcName)
		wrongScope[serviceLBNamespaceID] = "unexpected"
		rows = append(rows, ovnnb.LoadBalancer{Name: "wrong-namespace-lb", ExternalIDs: wrongScope})
		rows = append(rows, ovnnb.LoadBalancer{Name: "external-lb", ExternalIDs: map[string]string{"vendor": "external"}})
		filtered := make([]ovnnb.LoadBalancer, 0, len(rows))
		for i := range rows {
			if filter(&rows[i]) {
				filtered = append(filtered, rows[i])
			}
		}
		return filtered, nil
	})
	fc.mockOvnClient.EXPECT().DeleteLoadBalancerIfUnchanged(gomock.Any()).Times(3).Return(true, nil)
	fc.mockOvnClient.EXPECT().DeleteChassisTemplateVariables(gomock.Any()).Return(nil)

	require.NoError(t, fc.fakeController.gcLoadBalancer())
	vpc, err := fc.fakeController.config.KubeOvnClient.KubeovnV1().Vpcs().Get(
		context.Background(), vpcName, metav1.GetOptions{},
	)
	require.NoError(t, err)
	require.Empty(t, vpc.Status.TCPLoadBalancer)
	require.Empty(t, vpc.Status.TCPSessionLoadBalancer)
	require.Empty(t, vpc.Status.UDPLoadBalancer)
	require.Empty(t, vpc.Status.UDPSessionLoadBalancer)
	require.Empty(t, vpc.Status.SctpLoadBalancer)
	require.Empty(t, vpc.Status.SctpSessionLoadBalancer)
}

func vmTemplate(networks []kubevirtv1.Network, annotations map[string]string) *kubevirtv1.VirtualMachineInstanceTemplateSpec {
	return &kubevirtv1.VirtualMachineInstanceTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Annotations: annotations},
		Spec:       kubevirtv1.VirtualMachineInstanceSpec{Networks: networks},
	}
}

// mockKubevirtList wires a MockKubevirtClient so that a cluster-wide
// VirtualMachine(NamespaceAll).List returns the given list/error exactly once.
func mockKubevirtList(t *testing.T, list *kubevirtv1.VirtualMachineList, listErr error) kubecli.KubevirtClient {
	t.Helper()
	ctrl := gomock.NewController(t)
	mockVMI := kubecli.NewMockVirtualMachineInterface(ctrl)
	mockVMI.EXPECT().List(gomock.Any(), gomock.Any()).Return(list, listErr)
	mockClient := kubecli.NewMockKubevirtClient(ctrl)
	mockClient.EXPECT().VirtualMachine(metav1.NamespaceAll).Return(mockVMI)
	return mockClient
}

func TestGetVMLsps(t *testing.T) {
	t.Parallel()

	t.Run("disabled keeps no vm lsp and never lists", func(t *testing.T) {
		// KubevirtClient is intentionally a mock with no expectations: if getVMLsps
		// touched the apiserver while disabled, gomock would fail the test.
		ctrl := gomock.NewController(t)
		c := &Controller{config: &Configuration{
			EnableKeepVMIP: false,
			KubevirtClient: kubecli.NewMockKubevirtClient(ctrl),
		}}
		lsps, err := c.getVMLsps()
		require.NoError(t, err)
		require.Empty(t, lsps)
	})

	t.Run("missing kubevirt crd resolves to empty set", func(t *testing.T) {
		notFound := k8serrors.NewNotFound(schema.GroupResource{Group: "kubevirt.io", Resource: "virtualmachines"}, "")
		c := &Controller{config: &Configuration{
			EnableKeepVMIP: true,
			KubevirtClient: mockKubevirtList(t, nil, notFound),
		}}
		lsps, err := c.getVMLsps()
		require.NoError(t, err)
		require.Empty(t, lsps)
	})

	t.Run("transient list failure is propagated", func(t *testing.T) {
		c := &Controller{config: &Configuration{
			EnableKeepVMIP: true,
			KubevirtClient: mockKubevirtList(t, nil, errors.New("boom")),
		}}
		lsps, err := c.getVMLsps()
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to list vms")
		require.Nil(t, lsps)
	})

	t.Run("lists vms cluster-wide using their own namespace", func(t *testing.T) {
		vms := &kubevirtv1.VirtualMachineList{Items: []kubevirtv1.VirtualMachine{
			{
				Name: "vm-primary", Namespace: "ns1",
				Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate(nil, nil)},
			},
			{
				// Default multus network: primary lsp is skipped, but the attachment
				// network derived from NetworkName must still be kept.
				Name: "vm-default-multus", Namespace: "ns2",
				Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate([]kubevirtv1.Network{{
					Name:   "secondary",
					Multus: &kubevirtv1.MultusNetwork{Default: true, NetworkName: "ns2/net2"},
				}}, nil)},
			},
			{
				// NAD annotation contributes an attachment lsp on top of the primary one.
				Name: "vm-nad", Namespace: "ns3",
				Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate(nil, map[string]string{nadv1.NetworkAttachmentAnnot: "netx"})},
			},
		}}
		c := &Controller{config: &Configuration{
			EnableKeepVMIP: true,
			KubevirtClient: mockKubevirtList(t, vms, nil),
		}}

		lsps, err := c.getVMLsps()
		require.NoError(t, err)

		net2Provider := fmt.Sprintf("%s.%s.%s", "net2", "ns2", util.OvnProvider)
		nadProvider := fmt.Sprintf("%s.%s.%s", "netx", "ns3", util.OvnProvider)
		require.ElementsMatch(t, []string{
			ovs.PodNameToPortName("vm-primary", "ns1", util.OvnProvider),
			ovs.PodNameToPortName("vm-default-multus", "ns2", net2Provider),
			ovs.PodNameToPortName("vm-nad", "ns3", util.OvnProvider),
			ovs.PodNameToPortName("vm-nad", "ns3", nadProvider),
		}, lsps)
	})

	t.Run("non-primary cni mode keeps only attachment lsps", func(t *testing.T) {
		vms := &kubevirtv1.VirtualMachineList{Items: []kubevirtv1.VirtualMachine{
			{
				// The default network is the primary CNI's: no default-provider lsp.
				Name: "vm-primary", Namespace: "ns1",
				Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate(nil, nil)},
			},
			{
				Name: "vm-attached", Namespace: "ns2",
				Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate([]kubevirtv1.Network{{
					Name:   "secondary",
					Multus: &kubevirtv1.MultusNetwork{NetworkName: "ns2/net2"},
				}}, map[string]string{nadv1.NetworkAttachmentAnnot: "netx"})},
			},
		}}
		c := &Controller{config: &Configuration{
			EnableKeepVMIP:      true,
			EnableNonPrimaryCNI: true,
			KubevirtClient:      mockKubevirtList(t, vms, nil),
		}}

		lsps, err := c.getVMLsps()
		require.NoError(t, err)

		net2Provider := fmt.Sprintf("%s.%s.%s", "net2", "ns2", util.OvnProvider)
		nadProvider := fmt.Sprintf("%s.%s.%s", "netx", "ns2", util.OvnProvider)
		require.ElementsMatch(t, []string{
			ovs.PodNameToPortName("vm-attached", "ns2", net2Provider),
			ovs.PodNameToPortName("vm-attached", "ns2", nadProvider),
		}, lsps)
	})

	t.Run("non-primary cni mode with default multus network", func(t *testing.T) {
		vms := &kubevirtv1.VirtualMachineList{Items: []kubevirtv1.VirtualMachine{
			{
				Name: "vm-default-multus", Namespace: "ns1",
				Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate([]kubevirtv1.Network{{
					Name:   "default",
					Multus: &kubevirtv1.MultusNetwork{Default: true, NetworkName: "ns1/net1"},
				}}, nil)},
			},
		}}
		c := &Controller{config: &Configuration{
			EnableKeepVMIP:      true,
			EnableNonPrimaryCNI: true,
			KubevirtClient:      mockKubevirtList(t, vms, nil),
		}}

		lsps, err := c.getVMLsps()
		require.NoError(t, err)

		net1Provider := fmt.Sprintf("%s.%s.%s", "net1", "ns1", util.OvnProvider)
		require.Equal(t, []string{ovs.PodNameToPortName("vm-default-multus", "ns1", net1Provider)}, lsps)
	})
}

func TestMarkAndCleanLSPEnqueuesMissingNodeLSP(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: []*corev1.Node{{
			Name: "node-1",
			Annotations: map[string]string{
				util.AllocatedAnnotation: "true",
			},
		}},
	})
	require.NoError(t, err)

	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	ctrl.config.EnableKeepVMIP = false
	ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)
	ctrl.virtualIpsLister = kubeovnlisters.NewVipLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return(nil, nil)

	require.NoError(t, ctrl.markAndCleanLSP())
	require.Equal(t, 1, ctrl.addNodeQueue.Len())

	item, shutdown := ctrl.addNodeQueue.Get()
	require.False(t, shutdown)
	require.Equal(t, "node-1", item)
	ctrl.addNodeQueue.Done(item)
}

func TestMarkAndCleanLSPKeepsExistingNodeLSP(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: []*corev1.Node{{
			Name: "node-1",
			Annotations: map[string]string{
				util.AllocatedAnnotation: "true",
			},
		}},
	})
	require.NoError(t, err)

	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	ctrl.config.EnableKeepVMIP = false
	ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)
	ctrl.virtualIpsLister = kubeovnlisters.NewVipLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))

	previousLastNoPodLSP := lastNoPodLSP
	lastNoPodLSP = set.Of[lspAllocation]()
	t.Cleanup(func() { lastNoPodLSP = previousLastNoPodLSP })

	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{
		{Name: util.NodeLspName("node-1")},
		{Name: "orphan"},
	}, nil)

	require.NoError(t, ctrl.markAndCleanLSP())
	require.Equal(t, 0, ctrl.addNodeQueue.Len())
	require.True(t, lastNoPodLSP.Contains(lspAllocation{name: "orphan"}))
}

func TestEnqueueMissingNodeLSPsSkipsExistingLSP(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)

	ctrl.enqueueMissingNodeLSPs(
		map[string]string{
			util.NodeLspName("node-1"): "node-1",
			util.NodeLspName("node-2"): "node-2",
		},
		set.Of[string](util.NodeLspName("node-1")),
	)

	require.Equal(t, 1, ctrl.addNodeQueue.Len())
	item, shutdown := ctrl.addNodeQueue.Get()
	require.False(t, shutdown)
	require.Equal(t, "node-2", item)
	ctrl.addNodeQueue.Done(item)
}

func TestGcNetworkPolicyDeletesLeftoversWhenDisabled(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: []*corev1.Node{{Name: "node1"}},
	})
	require.NoError(t, err)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	ctrl.config.EnableNP = false

	npPG := ovnnb.PortGroup{
		Name:        "allow.default",
		ExternalIDs: map[string]string{networkPolicyKey: "default/allow"},
	}
	nodePG := ovnnb.PortGroup{
		Name:        "node.node1",
		ExternalIDs: map[string]string{networkPolicyKey: "node/node1"},
	}

	mockOvnClient.EXPECT().ListPortGroups(map[string]string{networkPolicyKey: ""}).Return([]ovnnb.PortGroup{npPG, nodePG}, nil)
	mockOvnClient.EXPECT().DeletePortGroup(npPG.Name).Return(nil)
	mockOvnClient.EXPECT().ListAddressSets(map[string]string{networkPolicyKey: ""}).Return([]ovnnb.AddressSet{{
		Name: "default.allow.ipv4.ingress",
		ExternalIDs: map[string]string{
			networkPolicyKey: "default/allow/ingress",
		},
	}}, nil)
	mockOvnClient.EXPECT().DeleteMeter("allow.default_to-lport_meter").Return(nil)
	mockOvnClient.EXPECT().DeleteMeter("allow.default_from-lport_meter").Return(nil)
	mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{networkPolicyKey: ""}).Return(nil)

	require.NoError(t, ctrl.gcNetworkPolicy())
}

func TestGcAddressSetDeletesOrphanedU2OOverlayCIDRs(t *testing.T) {
	t.Parallel()

	const liveVpc = "live-vpc"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*kubeovnv1.Vpc{{Name: liveVpc}},
	})
	require.NoError(t, err)

	orphanV4, orphanV6 := u2oOverlayCIDRsAddressSetNames("orphan-vpc")
	liveV4, liveV6 := u2oOverlayCIDRsAddressSetNames(liveVpc)
	addressSets := []ovnnb.AddressSet{
		{Name: orphanV4, ExternalIDs: u2oOverlayCIDRsAddressSetExternalIDs("orphan-vpc")},
		{Name: orphanV6, ExternalIDs: u2oOverlayCIDRsAddressSetExternalIDs("orphan-vpc")},
		{Name: liveV4, ExternalIDs: u2oOverlayCIDRsAddressSetExternalIDs(liveVpc)},
		{Name: liveV6, ExternalIDs: u2oOverlayCIDRsAddressSetExternalIDs(liveVpc)},
	}

	fc.mockOvnClient.EXPECT().ListAddressSets(map[string]string{"vendor": util.CniTypeName}).Return(addressSets, nil)
	fc.mockOvnClient.EXPECT().DeleteAddressSet(orphanV4, orphanV6).Return(nil)

	require.NoError(t, fc.fakeController.gcAddressSet())
}

func TestGcAddressSetSkipsVpcRecreatedWhileWaitingForLock(t *testing.T) {
	t.Parallel()

	const vpcName = "recreated-vpc"
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.vpcKeyMutex = keymutex.NewHashed(1)
	orphanV4, orphanV6 := u2oOverlayCIDRsAddressSetNames(vpcName)
	listed := make(chan struct{})
	fc.mockOvnClient.EXPECT().ListAddressSets(map[string]string{"vendor": util.CniTypeName}).DoAndReturn(func(map[string]string) ([]ovnnb.AddressSet, error) {
		close(listed)
		return []ovnnb.AddressSet{
			{Name: orphanV4, ExternalIDs: u2oOverlayCIDRsAddressSetExternalIDs(vpcName)},
			{Name: orphanV6, ExternalIDs: u2oOverlayCIDRsAddressSetExternalIDs(vpcName)},
		}, nil
	})

	ctrl.vpcKeyMutex.LockKey(vpcName)
	errCh := make(chan error, 1)
	go func() { errCh <- ctrl.gcAddressSet() }()
	<-listed
	require.NoError(t, fc.fakeInformers.vpcInformer.Informer().GetStore().Add(&kubeovnv1.Vpc{Name: vpcName}))
	_ = ctrl.vpcKeyMutex.UnlockKey(vpcName)

	require.NoError(t, <-errCh)
}

func TestGcAdminNetworkPolicySkipsWhenEnabled(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{EnableANP: true})
	require.NoError(t, err)
	require.NoError(t, fakeController.fakeController.gcAdminNetworkPolicy())
}

func TestGcAdminNetworkPolicyDeletesLeftoversWhenDisabled(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	anpPG := ovnnb.PortGroup{
		Name:        "anp.foo",
		ExternalIDs: map[string]string{adminNetworkPolicyKey: "anp.foo"},
	}
	banpPG := ovnnb.PortGroup{
		Name:        "banp.bar",
		ExternalIDs: map[string]string{baselineAdminNetworkPolicyKey: "banp.bar"},
	}

	mockOvnClient.EXPECT().ListPortGroups(map[string]string{adminNetworkPolicyKey: ""}).Return([]ovnnb.PortGroup{anpPG}, nil)
	mockOvnClient.EXPECT().DeletePortGroup(anpPG.Name).Return(nil)
	mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{adminNetworkPolicyKey: ""}).Return(nil)

	mockOvnClient.EXPECT().ListPortGroups(map[string]string{baselineAdminNetworkPolicyKey: ""}).Return([]ovnnb.PortGroup{banpPG}, nil)
	mockOvnClient.EXPECT().DeletePortGroup(banpPG.Name).Return(nil)
	mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{baselineAdminNetworkPolicyKey: ""}).Return(nil)

	mockOvnClient.EXPECT().ListPortGroups(map[string]string{clusterNetworkPolicyKey: ""}).Return(nil, nil)
	mockOvnClient.EXPECT().DeletePortGroup().Return(nil)
	mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{clusterNetworkPolicyKey: ""}).Return(nil)

	require.NoError(t, ctrl.gcAdminNetworkPolicy())
}

func TestGcDisabledDNSNameResolvers(t *testing.T) {
	tests := []struct {
		name                  string
		enableANP             bool
		enableDNSNameResolver bool
		shouldDelete          bool
	}{
		{name: "all features enabled", enableANP: true, enableDNSNameResolver: true},
		{name: "anp disabled", enableDNSNameResolver: true, shouldDelete: true},
		{name: "dns resolver disabled", enableANP: true, shouldDelete: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				EnableANP:             tt.enableANP,
				EnableDNSNameResolver: tt.enableDNSNameResolver,
			})
			require.NoError(t, err)
			ctrl := fakeController.fakeController
			ctrl.anpsLister = anplisters.NewAdminNetworkPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
			ctrl.cnpsLister = cnplisters.NewClusterNetworkPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))

			resolver := &kubeovnv1.DNSNameResolver{
				Name:   "anp-example-resolver",
				Labels: map[string]string{adminNetworkPolicyKey: "example"},
			}
			unmanaged := &kubeovnv1.DNSNameResolver{Name: "unmanaged-resolver"}
			client := ctrl.config.KubeOvnClient.KubeovnV1().DNSNameResolvers()
			_, err = client.Create(context.Background(), resolver, metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = client.Create(context.Background(), unmanaged, metav1.CreateOptions{})
			require.NoError(t, err)

			if tt.enableANP && !tt.enableDNSNameResolver {
				fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{adminNetworkPolicyKey: ""}).Return(nil, nil)
				fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{adminNetworkPolicyKey: ""}).Return(nil, nil)
				fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{clusterNetworkPolicyKey: ""}).Return(nil, nil)
				fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{clusterNetworkPolicyKey: ""}).Return(nil, nil)
			}
			require.NoError(t, ctrl.gcDisabledDNSNameResolvers())
			_, err = client.Get(context.Background(), resolver.Name, metav1.GetOptions{})
			if tt.shouldDelete {
				require.True(t, k8serrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
			}
			_, err = client.Get(context.Background(), unmanaged.Name, metav1.GetOptions{})
			require.NoError(t, err)
		})
	}
}

func TestGcDisabledDNSNameResolversDeletesPoliciesWithDomains(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{EnableANP: true})
	require.NoError(t, err)
	ctrl := fakeController.fakeController

	anp := &v1alpha1.AdminNetworkPolicy{
		Name: "uses-dns",
		Spec: v1alpha1.AdminNetworkPolicySpec{Egress: []v1alpha1.AdminNetworkPolicyEgressRule{{
			To: []v1alpha1.AdminNetworkPolicyEgressPeer{{DomainNames: []v1alpha1.DomainName{"example.test."}}},
		}}},
	}
	cnp := &v1beta1.ClusterNetworkPolicy{
		Name: "uses-dns",
		Spec: v1beta1.ClusterNetworkPolicySpec{Egress: []v1beta1.ClusterNetworkPolicyEgressRule{{
			To: []v1beta1.ClusterNetworkPolicyEgressPeer{{DomainNames: []v1beta1.DomainName{"example.test."}}},
		}}},
	}
	anpIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	cnpIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, anpIndexer.Add(anp))
	require.NoError(t, cnpIndexer.Add(cnp))
	require.NoError(t, anpIndexer.Add(&v1alpha1.AdminNetworkPolicy{Name: "without-dns"}))
	require.NoError(t, cnpIndexer.Add(&v1beta1.ClusterNetworkPolicy{Name: "without-dns"}))
	ctrl.anpsLister = anplisters.NewAdminNetworkPolicyLister(anpIndexer)
	ctrl.cnpsLister = cnplisters.NewClusterNetworkPolicyLister(cnpIndexer)

	for _, policy := range []struct {
		key         string
		name        string
		portGroupID string
	}{
		{adminNetworkPolicyKey, getAnpName(anp.Name), getAnpName(anp.Name)},
		{clusterNetworkPolicyKey, getCnpName(cnp.Name), getCnpPortGroupName(cnp)},
	} {
		externalIDs := map[string]string{policy.key: policy.portGroupID}
		pgName := policy.name + ".pg"
		fakeController.mockOvnClient.EXPECT().ListPortGroups(externalIDs).Return([]ovnnb.PortGroup{{Name: pgName}}, nil)
		fakeController.mockOvnClient.EXPECT().DeletePortGroup(pgName).Return(nil)
		fakeController.mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{policy.key: policy.name + "/ingress"}).Return(nil)
		fakeController.mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{policy.key: policy.name + "/egress"}).Return(nil)
	}
	fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{adminNetworkPolicyKey: ""}).Return(nil, nil)
	fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{adminNetworkPolicyKey: ""}).Return(nil, nil)
	fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{clusterNetworkPolicyKey: ""}).Return(nil, nil)
	fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{clusterNetworkPolicyKey: ""}).Return(nil, nil)

	require.NoError(t, ctrl.gcDisabledDNSNameResolvers())
}

func TestGcDisabledDNSNameResolversDeletesOrphanedPolicyResources(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{EnableANP: true})
	require.NoError(t, err)
	ctrl := fakeController.fakeController
	ctrl.anpsLister = anplisters.NewAdminNetworkPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	ctrl.cnpsLister = cnplisters.NewClusterNetworkPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))

	anpPG := ovnnb.PortGroup{
		Name:        "anp-orphan.pg",
		ExternalIDs: map[string]string{adminNetworkPolicyKey: "anp-orphan"},
	}
	cnpPG := ovnnb.PortGroup{
		Name:        "cnp-orphan.pg",
		ExternalIDs: map[string]string{clusterNetworkPolicyKey: "cnp-orphan"},
	}
	fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{adminNetworkPolicyKey: ""}).Return([]ovnnb.PortGroup{anpPG}, nil)
	fakeController.mockOvnClient.EXPECT().DeletePortGroup(anpPG.Name).Return(nil)
	fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{adminNetworkPolicyKey: ""}).Return([]ovnnb.AddressSet{{
		Name:        "anp-orphan.egress.0.rule.ipv4",
		ExternalIDs: map[string]string{adminNetworkPolicyKey: "anp-orphan/egress"},
	}}, nil)
	fakeController.mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{adminNetworkPolicyKey: "anp-orphan/egress"}).Return(nil)

	fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{clusterNetworkPolicyKey: ""}).Return([]ovnnb.PortGroup{cnpPG}, nil)
	fakeController.mockOvnClient.EXPECT().DeletePortGroup(cnpPG.Name).Return(nil)
	fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{clusterNetworkPolicyKey: ""}).Return([]ovnnb.AddressSet{{
		Name:        "cnp-orphan.egress.0.rule.ipv4",
		ExternalIDs: map[string]string{clusterNetworkPolicyKey: "cnp-orphan/egress"},
	}}, nil)
	fakeController.mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{clusterNetworkPolicyKey: "cnp-orphan/egress"}).Return(nil)

	require.NoError(t, ctrl.gcDisabledDNSNameResolvers())
}

func TestGcDisabledDNSNameResolversPreservesPoliciesWithoutDomains(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{EnableANP: true})
	require.NoError(t, err)
	ctrl := fakeController.fakeController

	anp := &v1alpha1.AdminNetworkPolicy{Name: "live-anp"}
	cnp := &v1beta1.ClusterNetworkPolicy{Name: "live-cnp"}
	anpIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	cnpIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, anpIndexer.Add(anp))
	require.NoError(t, cnpIndexer.Add(cnp))
	ctrl.anpsLister = anplisters.NewAdminNetworkPolicyLister(anpIndexer)
	ctrl.cnpsLister = cnplisters.NewClusterNetworkPolicyLister(cnpIndexer)

	anpID := getAnpName(anp.Name)
	cnpID := getCnpName(cnp.Name)
	cnpPGID := getCnpPortGroupName(cnp)
	fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{adminNetworkPolicyKey: ""}).Return([]ovnnb.PortGroup{{
		Name:        "live-anp.pg",
		ExternalIDs: map[string]string{adminNetworkPolicyKey: anpID},
	}}, nil)
	fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{adminNetworkPolicyKey: ""}).Return([]ovnnb.AddressSet{{
		Name:        "live-anp.egress.0.rule.ipv4",
		ExternalIDs: map[string]string{adminNetworkPolicyKey: anpID + "/egress"},
	}}, nil)
	fakeController.mockOvnClient.EXPECT().ListPortGroups(map[string]string{clusterNetworkPolicyKey: ""}).Return([]ovnnb.PortGroup{{
		Name:        "live-cnp.pg",
		ExternalIDs: map[string]string{clusterNetworkPolicyKey: cnpPGID},
	}}, nil)
	fakeController.mockOvnClient.EXPECT().ListAddressSets(map[string]string{clusterNetworkPolicyKey: ""}).Return([]ovnnb.AddressSet{{
		Name:        "live-cnp.egress.0.rule.ipv4",
		ExternalIDs: map[string]string{clusterNetworkPolicyKey: cnpID + "/egress"},
	}}, nil)

	require.NoError(t, ctrl.gcDisabledDNSNameResolvers())
}

func TestHandleDeleteNpReturnsMeterError(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	ctrl.npKeyMutex = keymutex.NewHashed(1)
	ctrl.npsLister = netlisters.NewNetworkPolicyLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	meterErr := errors.New("meter delete failed")

	mockOvnClient.EXPECT().DeleteMeter("allow.default_to-lport_meter").Return(meterErr)
	mockOvnClient.EXPECT().DeleteMeter("allow.default_from-lport_meter").Return(nil)
	mockOvnClient.EXPECT().DeletePortGroup("allow.default").Return(nil)
	mockOvnClient.EXPECT().ListPortGroups(map[string]string{
		networkPolicyKey:          "default/allow",
		networkPolicyNamedPortKey: "true",
	}).Return(nil, nil)
	mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{
		networkPolicyKey: "default/allow/ingress",
	}).Return(nil)
	mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{
		networkPolicyKey: "default/allow/egress",
	}).Return(nil)

	err := ctrl.handleDeleteNp(networkPolicyDeleteRequest{
		key:           "default/allow",
		portGroupName: "allow.default",
	})
	require.ErrorIs(t, err, meterErr)
}

func TestGcNodeKeepsPolicyOfNodeCreatedDuringGc(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Nodes: []*corev1.Node{{Name: "node-live"}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.nodeKeyMutex = keymutex.NewHashed(0)

	newPolicy := func(node, ip string) *ovnnb.LogicalRouterPolicy {
		return &ovnnb.LogicalRouterPolicy{
			UUID:        "policy-" + node,
			Priority:    util.NodeRouterPolicyPriority,
			Match:       "ip4.dst == " + ip,
			ExternalIDs: map[string]string{"vendor": util.CniTypeName, "node": node},
		}
	}
	livePolicy := newPolicy("node-live", "10.0.0.1")
	latePolicy := newPolicy("node-late", "10.0.0.2")
	orphanPolicy := newPolicy("node-gone", "10.0.0.3")

	// workers run while gc lists: node-late joins after the node snapshot and before the policy list
	fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies(
		ctrl.config.ClusterRouter, util.NodeRouterPolicyPriority, map[string]string{"vendor": util.CniTypeName}, false,
	).DoAndReturn(func(string, int, map[string]string, bool) ([]*ovnnb.LogicalRouterPolicy, error) {
		lateNode := &corev1.Node{Name: "node-late"}
		require.NoError(t, fc.fakeInformers.nodeInformer.Informer().GetIndexer().Add(lateNode))
		return []*ovnnb.LogicalRouterPolicy{livePolicy, latePolicy, orphanPolicy}, nil
	})
	fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies(
		ctrl.config.ClusterRouter, util.GatewayRouterPolicyPriority, map[string]string{"vendor": util.CniTypeName}, false,
	).Return(nil, nil)
	// only the orphan goes, and only under the ownership guard so a takeover after the list survives
	fc.mockOvnClient.EXPECT().DeleteLogicalRouterPolicyIfUnchanged(ctrl.config.ClusterRouter, orphanPolicy).Return(true, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalRouterPolicy(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

	require.NoError(t, ctrl.gcNode())
}

// ipListerAddingNode adds a node to the informer when the IPs are listed, inside the gc window between the
// node reads and the ip list.
type ipListerAddingNode struct {
	kubeovnlisters.IPLister
	addNode func()
}

func (l ipListerAddingNode) List(selector labels.Selector) ([]*kubeovnv1.IP, error) {
	l.addNode()
	return l.IPLister.List(selector)
}

func TestGcNodeKeepsIPOfNodeCreatedDuringGc(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		IPs: []*kubeovnv1.IP{{Name: util.NodeLspName("node-late")}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.nodeKeyMutex = keymutex.NewHashed(0)

	// workers run while gc lists: node-late joins after any node snapshot and before its ip is listed
	ctrl.ipsLister = ipListerAddingNode{IPLister: ctrl.ipsLister, addNode: func() {
		require.NoError(t, fc.fakeInformers.nodeInformer.Informer().GetIndexer().Add(&corev1.Node{Name: "node-late"}))
	}}
	fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies(ctrl.config.ClusterRouter, gomock.Any(), map[string]string{"vendor": util.CniTypeName}, false).Return(nil, nil).Times(2)
	// no other call is expected: deleting the node would start with its logical switch port
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Times(0)

	require.NoError(t, ctrl.gcNode())
}

func TestGcNodeWaitsForNodeHandlerBeforeDeletingNode(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		IPs: []*kubeovnv1.IP{{Name: util.NodeLspName("node-late")}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.nodeKeyMutex = keymutex.NewHashed(0)

	// the add handler of node-late holds the node lock while gc runs, and the node is in the informer before it
	// releases the lock: gc must read the node after the handler, not between the ip list and the delete
	ctrl.nodeKeyMutex.LockKey("node-late")
	var handler sync.WaitGroup
	ctrl.ipsLister = ipListerAddingNode{IPLister: ctrl.ipsLister, addNode: func() {
		handler.Go(func() {
			time.Sleep(50 * time.Millisecond)
			require.NoError(t, fc.fakeInformers.nodeInformer.Informer().GetIndexer().Add(&corev1.Node{Name: "node-late"}))
			require.NoError(t, ctrl.nodeKeyMutex.UnlockKey("node-late"))
		})
	}}
	fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies(ctrl.config.ClusterRouter, gomock.Any(), map[string]string{"vendor": util.CniTypeName}, false).Return(nil, nil).Times(2)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Times(0)

	require.NoError(t, ctrl.gcNode())
	handler.Wait()
}

// nbClientRelabelingAfterList hands every listed node policy to another node right after listing it,
// inside the gc window between the policy list and the delete.
type nbClientRelabelingAfterList struct {
	ovs.NbClient
	t        *testing.T
	newOwner string
}

func (c nbClientRelabelingAfterList) ListLogicalRouterPolicies(lrName string, priority int, externalIDs map[string]string, ignoreExtIDEmptyValue bool) ([]*ovnnb.LogicalRouterPolicy, error) {
	policies, err := c.NbClient.ListLogicalRouterPolicies(lrName, priority, externalIDs, ignoreExtIDEmptyValue)
	for _, policy := range policies {
		ids := maps.Clone(policy.ExternalIDs)
		ids["node"] = c.newOwner
		require.NoError(c.t, c.AddLogicalRouterPolicy(lrName, policy.Priority, policy.Match, policy.Action, policy.Nexthops, policy.BFDSessions, ids))
	}
	return policies, err
}

func TestGcNodeKeepsPolicyTakenOverAfterList(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: []*corev1.Node{{Name: "node-b"}}})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.nodeKeyMutex = keymutex.NewHashed(0)

	nbClient := newInMemoryOVNNbClient(t)
	require.NoError(t, nbClient.CreateLogicalRouter(ctrl.config.ClusterRouter))
	match := "ip4.dst == 172.15.2.16"
	orphanIDs := map[string]string{"vendor": util.CniTypeName, "node": "node-gone", "address-family": "4"}
	require.NoError(t, nbClient.AddLogicalRouterPolicy(ctrl.config.ClusterRouter, util.NodeRouterPolicyPriority, match, ovnnb.LogicalRouterPolicyActionReroute, []string{"100.64.0.2"}, nil, orphanIDs))

	// node-b reuses the join address and takes the row over between the gc list and the gc delete
	ctrl.OVNNbClient = nbClientRelabelingAfterList{NbClient: nbClient, t: t, newOwner: "node-b"}
	require.NoError(t, ctrl.gcNode())

	remaining, err := nbClient.GetLogicalRouterPolicy(ctrl.config.ClusterRouter, util.NodeRouterPolicyPriority, match, true)
	require.NoError(t, err)
	require.Len(t, remaining, 1, "a policy taken over by a live node after the gc list must survive")
	require.Equal(t, "node-b", remaining[0].ExternalIDs["node"])
}

// nodeListerRunningReplacement starts a same-name replacement of a node the moment gc reads the node as gone,
// the way its add handler would run: under the node lock, adding the node and adopting its policies.
type nodeListerRunningReplacement struct {
	corelisters.NodeLister
	node        string
	replacement func()
	started     sync.WaitGroup
}

func (l *nodeListerRunningReplacement) Get(name string) (*corev1.Node, error) {
	node, err := l.NodeLister.Get(name)
	if name == l.node && k8serrors.IsNotFound(err) {
		l.started.Go(l.replacement)
		// leave the replacement time to run now, if nothing holds it back
		time.Sleep(50 * time.Millisecond)
	}
	return node, err
}

func TestGcNodeKeepsPolicyAdoptedBySameNameReplacement(t *testing.T) {
	fc := newFakeController(t)
	ctrl := fc.fakeController
	ctrl.nodeKeyMutex = keymutex.NewHashed(0)

	nbClient := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nbClient
	require.NoError(t, nbClient.CreateLogicalRouter(ctrl.config.ClusterRouter))
	match := "ip4.dst == 172.15.2.16"
	ids := map[string]string{"vendor": util.CniTypeName, "node": "node-a", "address-family": "4"}
	addPolicy := func() error {
		return nbClient.AddLogicalRouterPolicy(ctrl.config.ClusterRouter, util.NodeRouterPolicyPriority, match, ovnnb.LogicalRouterPolicyActionReroute, []string{"100.64.0.2"}, nil, ids)
	}
	require.NoError(t, addPolicy())

	// the replacement keeps the name, so it adopts the row unchanged: same UUID, same external IDs
	replacement := &nodeListerRunningReplacement{NodeLister: ctrl.nodesLister, node: "node-a", replacement: func() {
		ctrl.nodeKeyMutex.LockKey("node-a")
		defer func() { _ = ctrl.nodeKeyMutex.UnlockKey("node-a") }()
		require.NoError(t, fc.fakeInformers.nodeInformer.Informer().GetIndexer().Add(&corev1.Node{Name: "node-a", UID: "replacement"}))
		require.NoError(t, addPolicy())
	}}
	ctrl.nodesLister = replacement

	require.NoError(t, ctrl.gcNode())
	replacement.started.Wait()

	remaining, err := nbClient.GetLogicalRouterPolicy(ctrl.config.ClusterRouter, util.NodeRouterPolicyPriority, match, true)
	require.NoError(t, err)
	require.Len(t, remaining, 1, "the policy of a same-name replacement node must survive gc")
}

func TestMarkAndCleanLSPReclaimsOnlyUnmanagedVipLSPs(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "subnet-a",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24", Provider: util.OvnProvider},
	}
	// switch_lb_rule is the only type whose normal lsp kube-ovn still creates and reconciles
	slr := &kubeovnv1.Vip{
		Name: "slr",
		Spec: kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: subnet.Name, Namespace: "default"},
	}
	// leftover of the removed kube_host_vm_vip handling: nothing manages its lsp anymore
	legacy := &kubeovnv1.Vip{
		Name: "legacy",
		Spec: kubeovnv1.VipSpec{Type: "kube_host_vm_vip", Subnet: subnet.Name, Namespace: "default"},
	}
	// an aap vip only has a virtual lsp, which ListNormalLogicalSwitchPorts never returns
	aap := &kubeovnv1.Vip{
		Name: "aap",
		Spec: kubeovnv1.VipSpec{Subnet: subnet.Name, Namespace: "default"},
	}
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{slr, legacy, aap},
	})
	require.NoError(t, err)

	ctrl := fakeController.fakeController
	ctrl.config.EnableKeepVMIP = false
	ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)

	slrLsp := ovs.PodNameToPortName(slr.Name, slr.Spec.Namespace, util.OvnProvider)
	legacyLsp := ovs.PodNameToPortName(legacy.Name, legacy.Spec.Namespace, util.OvnProvider)

	// second gc round: both lsps were already seen without a pod
	previousLastNoPodLSP := lastNoPodLSP
	lastNoPodLSP = set.Of(lspAllocation{name: slrLsp}, lspAllocation{name: legacyLsp})
	t.Cleanup(func() { lastNoPodLSP = previousLastNoPodLSP })

	fakeController.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{
		{Name: slrLsp}, {Name: legacyLsp},
	}, nil)
	fakeController.mockOvnClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == slrLsp })).Times(0)
	fakeController.mockOvnClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == legacyLsp })).Return(true, nil)

	require.NoError(t, ctrl.markAndCleanLSP())
}

func newMarkAndCleanLSPTestController(t *testing.T, opts *FakeControllerOptions) (*Controller, *mockovs.MockNbClient) {
	t.Helper()
	fakeController, err := newFakeControllerWithOptions(t, opts)
	require.NoError(t, err)

	ctrl := fakeController.fakeController
	ctrl.config.EnableKeepVMIP = false
	ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)
	ctrl.virtualIpsLister = kubeovnlisters.NewVipLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))

	previousLastNoPodLSP := lastNoPodLSP
	lastNoPodLSP = set.Of[lspAllocation]()
	t.Cleanup(func() { lastNoPodLSP = previousLastNoPodLSP })
	return ctrl, fakeController.mockOvnClient
}

func TestMarkAndCleanLSPSweepsOrphanOnSecondCycle(t *testing.T) {
	tests := []struct {
		name          string
		ip            *kubeovnv1.IP
		wantIPRemains bool
	}{
		{name: "orphan without ip cr"},
		{
			name: "non-reserved ip cr is deleted with the lsp",
			ip:   &kubeovnv1.IP{Name: "orphan", Spec: kubeovnv1.IPSpec{Subnet: util.DefaultSubnet}},
		},
		{
			name:          "reserved ip cr is kept",
			ip:            &kubeovnv1.IP{Name: "orphan", Labels: map[string]string{util.IPReservedLabel: "true"}, Spec: kubeovnv1.IPSpec{Subnet: util.DefaultSubnet}},
			wantIPRemains: true,
		},
		{
			name: "ip cr without subnet is deleted with the lsp",
			ip:   &kubeovnv1.IP{Name: "orphan"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := &FakeControllerOptions{}
			if tt.ip != nil {
				opts.IPs = []*kubeovnv1.IP{tt.ip}
			}
			ctrl, mockOvnClient := newMarkAndCleanLSPTestController(t, opts)

			mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{
				{Name: "orphan", ExternalIDs: map[string]string{"pod": "default/orphan"}},
			}, nil).Times(2)

			// First cycle only marks the orphan; no delete is expected yet.
			require.NoError(t, ctrl.markAndCleanLSP())
			require.True(t, lastNoPodLSP.Contains(lspAllocation{name: "orphan", pod: "default/orphan"}))

			mockOvnClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == "orphan" })).Return(true, nil)
			require.NoError(t, ctrl.markAndCleanLSP())

			_, err := ctrl.config.KubeOvnClient.KubeovnV1().IPs().Get(context.Background(), "orphan", metav1.GetOptions{})
			if tt.wantIPRemains {
				require.NoError(t, err)
			} else {
				require.True(t, k8serrors.IsNotFound(err), "expected ip cr to be gone, got %v", err)
			}
		})
	}
}

func TestMarkAndCleanLSPRequiresTwoObservationsOfUpdatedAllocation(t *testing.T) {
	ctrl, nbClient := newMarkAndCleanLSPTestController(t, nil)
	original := ovnnb.LogicalSwitchPort{
		Name: "orphan", UUID: "same-port-uuid", Addresses: []string{"02:00:00:00:00:02 192.0.2.2"},
		ExternalIDs: map[string]string{"pod": "default/old"},
	}
	updated := original
	updated.Addresses = []string{"02:00:00:00:00:03 192.0.2.3"}
	gomock.InOrder(
		nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{original}, nil),
		nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{updated}, nil),
		nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{updated}, nil),
		nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(&updated).Return(true, nil),
	)
	for range 3 {
		require.NoError(t, ctrl.markAndCleanLSP())
	}
}

func TestMarkAndCleanLSPReleasesOnlyDeletedVMPort(t *testing.T) {
	const (
		vmName       = "vm"
		namespace    = "default"
		vmKey        = namespace + "/" + vmName
		subnetName   = "shared-subnet"
		retainedPort = "vm.default.nad-a.default.ovn"
		stalePort    = retainedPort + ".pod34a0261db67"
		retainedIP   = "192.0.2.2"
		staleIP      = "192.0.2.3"
	)

	ips := []*kubeovnv1.IP{
		{Name: retainedPort, Spec: kubeovnv1.IPSpec{PodName: vmName, Namespace: namespace, Subnet: subnetName, IPAddress: retainedIP}},
		{Name: stalePort, Spec: kubeovnv1.IPSpec{PodName: vmName, Namespace: namespace, Subnet: subnetName, IPAddress: staleIP}},
	}
	ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: ips})
	ctrl.config.EnableKeepVMIP = true
	vm := kubevirtv1.VirtualMachine{
		Name:      vmName,
		Namespace: namespace,
		Spec: kubevirtv1.VirtualMachineSpec{Template: vmTemplate([]kubevirtv1.Network{{
			Name:   "primary",
			Multus: &kubevirtv1.MultusNetwork{Default: true, NetworkName: "default/nad-a"},
		}}, nil)},
	}
	mockCtrl := gomock.NewController(t)
	vmClient := kubecli.NewMockVirtualMachineInterface(mockCtrl)
	vmClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(&kubevirtv1.VirtualMachineList{Items: []kubevirtv1.VirtualMachine{vm}}, nil).Times(2)
	kubevirtClient := kubecli.NewMockKubevirtClient(mockCtrl)
	kubevirtClient.EXPECT().VirtualMachine(metav1.NamespaceAll).Return(vmClient).Times(2)
	ctrl.config.KubevirtClient = kubevirtClient

	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, retainedMAC, err := ctrl.ipam.GetStaticAddress(vmKey, retainedPort, retainedIP, nil, subnetName, true)
	require.NoError(t, err)
	_, _, _, err = ctrl.ipam.GetStaticAddress(vmKey, stalePort, staleIP, nil, subnetName, true)
	require.NoError(t, err)

	nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{
		{Name: retainedPort, ExternalIDs: map[string]string{"pod": vmKey}},
		{Name: stalePort, ExternalIDs: map[string]string{"pod": vmKey}},
	}, nil).Times(2)
	require.NoError(t, ctrl.markAndCleanLSP())
	require.True(t, lastNoPodLSP.Contains(lspAllocation{name: stalePort, pod: vmKey}))
	require.False(t, lastNoPodLSP.Contains(lspAllocation{name: retainedPort, pod: vmKey}))

	nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == stalePort })).Return(true, nil)
	require.NoError(t, ctrl.markAndCleanLSP())

	ipClient := ctrl.config.KubeOvnClient.KubeovnV1().IPs()
	_, err = ipClient.Get(t.Context(), stalePort, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "expected stale IP CR to be deleted, got %v", err)
	_, err = ipClient.Get(t.Context(), retainedPort, metav1.GetOptions{})
	require.NoError(t, err)
	_, _, _, found := ctrl.ipam.GetPodAddressByNic(vmKey, stalePort, subnetName)
	require.False(t, found, "the deleted NIC still has an IPAM reservation")
	v4, _, mac, found := ctrl.ipam.GetPodAddressByNic(vmKey, retainedPort, subnetName)
	require.True(t, found, "the retained NIC lost its IPAM reservation")
	require.Equal(t, retainedIP, v4)
	require.Equal(t, retainedMAC, mac)
}

func TestMarkAndCleanLSPKeepsAllocationOwnedByAnotherPodKey(t *testing.T) {
	const (
		portName     = "vm.default"
		subnet       = "shared-subnet"
		staleOwner   = "default/vm"
		currentOwner = "vm"
		currentIP    = "192.0.2.2"
	)
	// A VIP can use the same NIC name as a pod while holding the address
	// under its own IPAM key. An older pod IP CR may have no finalizer.
	ip := &kubeovnv1.IP{Name: portName, Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: subnet, IPAddress: currentIP}}
	ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnet, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, currentMAC, err := ctrl.ipam.GetStaticAddress(currentOwner, portName, currentIP, nil, subnet, true)
	require.NoError(t, err)
	// The failed allocation leaves the stale owner in the pod-to-NIC index.
	_, _, _, err = ctrl.ipam.GetStaticAddress(staleOwner, portName, currentIP, nil, subnet, true)
	require.ErrorIs(t, err, ipam.ErrConflict)
	_, _, _, found := ctrl.ipam.GetPodAddressByNic(staleOwner, portName, subnet)
	require.True(t, found)

	lastNoPodLSP.Insert(lspAllocation{name: portName, pod: staleOwner})
	nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{
		{Name: portName, ExternalIDs: map[string]string{"pod": staleOwner}},
	}, nil)
	nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == portName })).Return(true, nil)
	require.NoError(t, ctrl.markAndCleanLSP())

	_, err = ctrl.config.KubeOvnClient.KubeovnV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "expected stale IP CR to be deleted, got %v", err)
	v4, _, mac, found := ctrl.ipam.GetPodAddressByNic(currentOwner, portName, subnet)
	require.True(t, found, "the current owner lost its IPAM reservation")
	require.Equal(t, currentIP, v4)
	require.Equal(t, currentMAC, mac)
}

func TestMarkAndCleanLSPKeepsReplacementIPCR(t *testing.T) {
	const subnet, owner, portName, address = "shared-subnet", "default/vm", "vm.default", "192.0.2.2"
	ip := &kubeovnv1.IP{
		Name: portName, UID: "old-uid", ResourceVersion: "10",
		Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: subnet, IPAddress: address},
	}
	ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnet, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := ctrl.ipam.GetStaticAddress(owner, portName, address, nil, subnet, true)
	require.NoError(t, err)

	kubeClient := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
	ipClient := kubeClient.KubeovnV1().IPs()
	replacement := ip.DeepCopy()
	replacement.UID = "new-uid"
	replacement.ResourceVersion = "11"
	kubeClient.PrependReactor("delete", "ips", func(action k8stesting.Action) (bool, runtime.Object, error) {
		preconditions := action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		require.NotNil(t, preconditions)
		require.Equal(t, &ip.UID, preconditions.UID)
		require.Equal(t, &ip.ResourceVersion, preconditions.ResourceVersion)
		return true, nil, k8serrors.NewConflict(schema.GroupResource{Resource: "ips"}, portName, errors.New("UID changed"))
	})
	lastNoPodLSP.Insert(lspAllocation{name: portName, pod: owner})
	nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{
		{Name: portName, ExternalIDs: map[string]string{"pod": owner}},
	}, nil)
	nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == portName })).DoAndReturn(func(*ovnnb.LogicalSwitchPort) (bool, error) {
		resource := kubeovnv1.SchemeGroupVersion.WithResource("ips")
		if err := kubeClient.Tracker().Delete(resource, "", portName); err != nil {
			return false, err
		}
		err := kubeClient.Tracker().Create(resource, replacement, "")
		return err == nil, err
	})
	require.NoError(t, ctrl.markAndCleanLSP())

	got, err := ipClient.Get(t.Context(), portName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, replacement.UID, got.UID)
	v4, _, _, found := ctrl.ipam.GetPodAddressByNic(owner, portName, subnet)
	require.True(t, found)
	require.Equal(t, address, v4)
}

func TestIPCRMatchesLSPWithSplitDualStackAddresses(t *testing.T) {
	ip := &kubeovnv1.IP{Spec: kubeovnv1.IPSpec{
		Namespace: "default", PodName: "vm", MacAddress: "02:00:00:00:00:02",
		V4IPAddress: "192.0.2.2", V6IPAddress: "2001:db8::2",
	}}
	lsp := ovnnb.LogicalSwitchPort{
		Addresses: []string{"02:00:00:00:00:02 192.0.2.2", "02:00:00:00:00:02 2001:db8::2", "unknown"},
	}
	require.True(t, ipCRMatchesLSP(ip, lsp))
	lsp.Addresses = lsp.Addresses[:1]
	require.False(t, ipCRMatchesLSP(ip, lsp))
}

func TestMarkAndCleanLSPKeepsMismatchedIPCR(t *testing.T) {
	const portName = "vm.default"
	ip := &kubeovnv1.IP{
		Name: portName,
		Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: "shared-subnet", IPAddress: "192.0.2.3"},
	}
	ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
	port := ovnnb.LogicalSwitchPort{
		Name: portName, UUID: "port-uuid", Addresses: []string{"02:00:00:00:00:02 192.0.2.2"},
		ExternalIDs: map[string]string{"pod": "default/vm"},
	}
	lastNoPodLSP.Insert(observedLSPAllocation(port))
	nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{port}, nil)
	nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(&port).Return(true, nil)
	require.NoError(t, ctrl.markAndCleanLSP())

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, ip.Spec.IPAddress, got.Spec.IPAddress)
}

func TestMarkAndCleanLSPHandlesIPVersionConflict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		newNode string
	}{
		{name: "retry after metadata update"},
		{name: "keep allocation after node change", newNode: "node-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const portName = "vm.default"
			ip := &kubeovnv1.IP{
				Name: portName, UID: "same-uid", ResourceVersion: "10",
				Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: "shared-subnet", NodeName: "node-a", IPAddress: "192.0.2.2"},
			}
			ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
			require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(ip.Spec.Subnet, "192.0.2.0/24", "192.0.2.1", nil))
			_, _, _, err := ctrl.ipam.GetStaticAddress("default/vm", portName, ip.Spec.IPAddress, nil, ip.Spec.Subnet, true)
			require.NoError(t, err)
			kubeClient := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
			updated := ip.DeepCopy()
			updated.ResourceVersion = "11"
			updated.Annotations = map[string]string{"metadata-only": "updated"}
			if tc.newNode != "" {
				updated.Spec.NodeName = tc.newNode
			}
			var deleteVersions []string
			kubeClient.PrependReactor("delete", "ips", func(action k8stesting.Action) (bool, runtime.Object, error) {
				preconditions := action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				require.NotNil(t, preconditions)
				require.Equal(t, &ip.UID, preconditions.UID)
				deleteVersions = append(deleteVersions, *preconditions.ResourceVersion)
				if *preconditions.ResourceVersion != updated.ResourceVersion {
					return true, nil, k8serrors.NewConflict(schema.GroupResource{Resource: "ips"}, portName, errors.New("resource version changed"))
				}
				return false, nil, nil
			})
			lastNoPodLSP.Insert(lspAllocation{name: portName, pod: "default/vm"})
			nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{
				{Name: portName, ExternalIDs: map[string]string{"pod": "default/vm"}},
			}, nil)
			nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == portName })).DoAndReturn(func(*ovnnb.LogicalSwitchPort) (bool, error) {
				err := kubeClient.Tracker().Update(kubeovnv1.SchemeGroupVersion.WithResource("ips"), updated, "")
				return err == nil, err
			})
			require.NoError(t, ctrl.markAndCleanLSP())
			got, err := kubeClient.KubeovnV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
			_, _, _, found := ctrl.ipam.GetPodAddressByNic("default/vm", portName, ip.Spec.Subnet)
			if tc.newNode != "" {
				require.Equal(t, []string{"10"}, deleteVersions)
				require.NoError(t, err)
				require.Equal(t, tc.newNode, got.Spec.NodeName)
				require.True(t, found)
			} else {
				require.Equal(t, []string{"10", "11"}, deleteVersions)
				require.True(t, k8serrors.IsNotFound(err), "expected stale IP CR to be deleted, got %v", err)
				require.False(t, found)
			}
		})
	}
}

func TestMarkAndCleanLSPRetriesUnavailableIPDelete(t *testing.T) {
	const portName = "vm.default"
	ip := &kubeovnv1.IP{
		Name: portName, UID: "orphan-uid", ResourceVersion: "10",
		Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: "shared-subnet", IPAddress: "192.0.2.2"},
	}
	ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(ip.Spec.Subnet, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := ctrl.ipam.GetStaticAddress("default/vm", portName, ip.Spec.IPAddress, nil, ip.Spec.Subnet, true)
	require.NoError(t, err)
	port := ovnnb.LogicalSwitchPort{Name: portName, ExternalIDs: map[string]string{"pod": "default/vm"}}
	lastNoPodLSP.Insert(observedLSPAllocation(port))
	nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{port}, nil)
	nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(&port).Return(true, nil)

	client := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
	attempts := 0
	client.PrependReactor("delete", "ips", func(action k8stesting.Action) (bool, runtime.Object, error) {
		preconditions := action.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		require.Equal(t, &metav1.Preconditions{UID: &ip.UID, ResourceVersion: &ip.ResourceVersion}, preconditions)
		attempts++
		if attempts == 1 {
			return true, nil, k8serrors.NewServiceUnavailable("temporary API outage")
		}
		return false, nil, nil
	})
	require.NoError(t, ctrl.markAndCleanLSP())
	require.Equal(t, 2, attempts)
	_, err = client.KubeovnV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err), "expected stale IP CR to be deleted, got %v", err)
	_, _, _, found := ctrl.ipam.GetPodAddressByNic("default/vm", portName, ip.Spec.Subnet)
	require.False(t, found)
}

func TestMarkAndCleanLSPHandlesDeletedIPCR(t *testing.T) {
	for _, deleteErr := range []error{
		k8serrors.NewTimeoutError("response lost", 0),
		k8serrors.NewNotFound(schema.GroupResource{Resource: "ips"}, "vm.default"),
	} {
		t.Run(deleteErr.Error(), func(t *testing.T) {
			ip := &kubeovnv1.IP{
				Name: "vm.default", UID: "orphan-uid", ResourceVersion: "10",
				Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: "subnet", IPAddress: "192.0.2.2"},
			}
			ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
			require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(ip.Spec.Subnet, "192.0.2.0/24", "192.0.2.1", nil))
			_, _, _, err := ctrl.ipam.GetStaticAddress("default/vm", ip.Name, ip.Spec.IPAddress, nil, ip.Spec.Subnet, true)
			require.NoError(t, err)
			port := ovnnb.LogicalSwitchPort{Name: ip.Name, ExternalIDs: map[string]string{"pod": "default/vm"}}
			lastNoPodLSP.Insert(observedLSPAllocation(port))
			nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{port}, nil)
			nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(&port).Return(true, nil)
			client := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
			client.PrependReactor("delete", "ips", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				require.NoError(t, client.Tracker().Delete(kubeovnv1.SchemeGroupVersion.WithResource("ips"), "", ip.Name))
				return true, nil, deleteErr
			})
			require.NoError(t, ctrl.markAndCleanLSP())
			require.Empty(t, ctrl.pendingOrphanIPs)
			_, _, _, found := ctrl.ipam.GetPodAddressByNic("default/vm", ip.Name, ip.Spec.Subnet)
			require.False(t, found)
		})
	}
}

func TestMarkAndCleanLSPResumesIPCleanupAfterAPIOutage(t *testing.T) {
	const portName = "vm.default"
	ip := &kubeovnv1.IP{
		Name: portName, UID: "orphan-uid", ResourceVersion: "10",
		Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: "shared-subnet", IPAddress: "192.0.2.2"},
	}
	ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(ip.Spec.Subnet, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err := ctrl.ipam.GetStaticAddress("default/vm", portName, ip.Spec.IPAddress, nil, ip.Spec.Subnet, true)
	require.NoError(t, err)
	port := ovnnb.LogicalSwitchPort{Name: portName, ExternalIDs: map[string]string{"pod": "default/vm"}}
	lastNoPodLSP.Insert(observedLSPAllocation(port))
	nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{port}, nil)
	nbClient.EXPECT().DeleteLogicalSwitchPortIfUnchanged(&port).Return(true, nil)
	client := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
	unavailable := true
	client.PrependReactor("delete", "ips", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if unavailable {
			return true, nil, k8serrors.NewServiceUnavailable("API outage")
		}
		return false, nil, nil
	})
	require.Error(t, ctrl.markAndCleanLSP())
	require.Contains(t, ctrl.pendingOrphanIPs, portName)
	unavailable = false
	nbClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return(nil, nil)
	nbClient.EXPECT().LogicalSwitchPortExists(portName).Return(false, nil)
	require.NoError(t, ctrl.markAndCleanLSP())
	require.Empty(t, ctrl.pendingOrphanIPs)
	_, err = client.KubeovnV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
	require.True(t, k8serrors.IsNotFound(err))
	_, _, _, found := ctrl.ipam.GetPodAddressByNic("default/vm", portName, ip.Spec.Subnet)
	require.False(t, found)
}

func TestRetryOrphanIPCleanupKeepsRetainedRecords(t *testing.T) {
	for _, tc := range []struct {
		name                                              string
		retained, portExists, replaced, reserved, updated bool
	}{
		{name: "desired again", retained: true},
		{name: "port restored", portExists: true},
		{name: "IP CR replaced", replaced: true},
		{name: "IP CR reserved", reserved: true},
		{name: "IP CR updated", updated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ip := &kubeovnv1.IP{
				Name: "vm.default", UID: "uid", ResourceVersion: "10",
				Spec: kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: "subnet", IPAddress: "192.0.2.2"},
			}
			current := ip.DeepCopy()
			if tc.replaced {
				current.UID = "replacement"
			}
			if tc.reserved {
				current.Labels = map[string]string{util.IPReservedLabel: "true"}
			}
			if tc.updated {
				current.ResourceVersion = "11"
			}
			ctrl, nbClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{current}})
			ctrl.pendingOrphanIPs = map[string]orphanIPCleanup{ip.Name: {ip: ip, podKey: "default/vm"}}
			if !tc.retained {
				nbClient.EXPECT().LogicalSwitchPortExists(ip.Name).Return(tc.portExists, nil)
			}
			require.NoError(t, ctrl.retryOrphanIPCleanup(func(string) bool { return tc.retained }))
			require.Empty(t, ctrl.pendingOrphanIPs)
			got, err := ctrl.config.KubeOvnClient.KubeovnV1().IPs().Get(t.Context(), ip.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, current.UID, got.UID)
		})
	}
}

func TestMarkAndCleanLSPSweepErrors(t *testing.T) {
	errBoom := errors.New("boom")
	ip := &kubeovnv1.IP{Name: "orphan", Spec: kubeovnv1.IPSpec{Subnet: util.DefaultSubnet}}

	tests := []struct {
		name    string
		ips     []*kubeovnv1.IP
		setup   func(*kubeovnfake.Clientset, *mockovs.MockNbClient)
		wantErr bool
	}{
		{
			name: "list lsp error aborts the cycle",
			setup: func(_ *kubeovnfake.Clientset, m *mockovs.MockNbClient) {
				m.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return(nil, errBoom)
			},
			wantErr: true,
		},
		{
			name: "delete lsp error aborts the cycle",
			setup: func(_ *kubeovnfake.Clientset, m *mockovs.MockNbClient) {
				m.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{{Name: "orphan"}}, nil)
				m.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == "orphan" })).Return(false, errBoom)
			},
			wantErr: true,
		},
		{
			name: "get ip error aborts the cycle",
			setup: func(c *kubeovnfake.Clientset, m *mockovs.MockNbClient) {
				m.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{{Name: "orphan"}}, nil)
				c.PrependReactor("get", "ips", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errBoom
				})
			},
			wantErr: true,
		},
		{
			name: "ip already deleted concurrently is skipped",
			ips:  []*kubeovnv1.IP{ip},
			setup: func(c *kubeovnfake.Clientset, m *mockovs.MockNbClient) {
				m.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{{Name: "orphan"}}, nil)
				m.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == "orphan" })).Return(true, nil)
				c.PrependReactor("delete", "ips", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewNotFound(schema.GroupResource{Resource: "ips"}, "orphan")
				})
			},
		},
		{
			name: "delete ip error aborts the cycle",
			ips:  []*kubeovnv1.IP{ip},
			setup: func(c *kubeovnfake.Clientset, m *mockovs.MockNbClient) {
				m.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return([]ovnnb.LogicalSwitchPort{{Name: "orphan"}}, nil)
				m.EXPECT().DeleteLogicalSwitchPortIfUnchanged(gomock.Cond(func(lsp *ovnnb.LogicalSwitchPort) bool { return lsp.Name == "orphan" })).Return(true, nil)
				c.PrependReactor("delete", "ips", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errBoom
				})
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, mockOvnClient := newMarkAndCleanLSPTestController(t, &FakeControllerOptions{IPs: tt.ips})
			kubeOvnClient, ok := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
			require.True(t, ok)
			// Pre-mark the orphan so the sweep runs on this single cycle.
			lastNoPodLSP = set.Of(lspAllocation{name: "orphan"})
			tt.setup(kubeOvnClient, mockOvnClient)

			err := ctrl.markAndCleanLSP()
			if tt.wantErr {
				require.ErrorIs(t, err, errBoom)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestGcChassisWithExternalVpcDisabled(t *testing.T) {
	errBoom := errors.New("boom")
	liveNode := &corev1.Node{Name: "node-1", Annotations: map[string]string{util.ChassisAnnotation: "chassis-live"}}
	renamedNode := &corev1.Node{Name: "node-2", Annotations: map[string]string{util.ChassisAnnotation: "chassis-renamed"}}
	notReadyNode := &corev1.Node{Name: "node-3"}

	tests := []struct {
		name    string
		nodes   []*corev1.Node
		setup   func(*mockovs.MockSbClient)
		wantErr bool
	}{
		{
			name:  "chassis of a live node is kept and nodes without chassis annotation are skipped",
			nodes: []*corev1.Node{liveNode, notReadyNode},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{{Name: "chassis-live", Hostname: "node-1"}}, nil)
			},
		},
		{
			name:  "chassis whose hostname no longer matches its node is deleted",
			nodes: []*corev1.Node{renamedNode},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{{Name: "chassis-renamed", Hostname: "old-name"}}, nil)
				m.EXPECT().DeleteChassis("chassis-renamed").Return(nil).MinTimes(1)
			},
		},
		{
			name:  "untagged chassis is still gc'd when external vpc is disabled",
			nodes: nil,
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{{Name: "chassis-orphan", Hostname: "gone"}}, nil)
				m.EXPECT().DeleteChassis("chassis-orphan").Return(nil)
			},
		},
		{
			name: "list chassis error aborts gc",
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(nil, errBoom)
			},
			wantErr: true,
		},
		{
			name:  "delete error on hostname mismatch aborts gc",
			nodes: []*corev1.Node{renamedNode},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{{Name: "chassis-renamed", Hostname: "old-name"}}, nil)
				m.EXPECT().DeleteChassis("chassis-renamed").Return(errBoom)
			},
			wantErr: true,
		},
		{
			name: "delete error on unclaimed chassis aborts gc",
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{{Name: "chassis-orphan", Hostname: "gone"}}, nil)
				m.EXPECT().DeleteChassis("chassis-orphan").Return(errBoom)
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: tt.nodes})
			require.NoError(t, err)
			tt.setup(fakeController.mockOvnSbClient)

			err = fakeController.fakeController.gcChassis()
			if tt.wantErr {
				require.ErrorIs(t, err, errBoom)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestGcChassisUnderExternalVpcSkipsUntaggedChassis exercises the
// --enable-external-vpc gating added to gcChassis: an untagged chassis is an
// externally-managed gateway (e.g. a non-k8s KVM hypervisor bridged into the
// same OVN deployment) and must never be deleted under this flag, whether
// it's unclaimed by any node or merely has a hostname that doesn't match a
// node's chassis annotation.
func TestGcChassisUnderExternalVpcSkipsUntaggedChassis(t *testing.T) {
	t.Run("unclaimed untagged chassis survives", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "external-hv-1", Hostname: "external-hv-1"},
		}, nil)
		// No DeleteChassis expectation: gomock fails if the untagged,
		// unclaimed chassis is deleted.
		require.NoError(t, ctrl.gcChassis())
	})

	t.Run("untagged chassis with a hostname mismatch survives", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Nodes: []*corev1.Node{{
				Name:        "node-1",
				Annotations: map[string]string{util.ChassisAnnotation: "external-hv-1"},
			}},
		})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "external-hv-1", Hostname: "some-other-host"},
		}, nil)
		// No DeleteChassis expectation: gomock fails if the untagged chassis
		// is deleted despite the hostname mismatch against node-1's
		// annotation (a coincidental name collision, not actually node-1's
		// chassis).
		require.NoError(t, ctrl.gcChassis())
	})

	t.Run("untagged chassis with ExternalIDs set but no vendor key survives", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "external-hv-1", Hostname: "external-hv-1", ExternalIDs: map[string]string{"other": "tag"}},
		}, nil)
		require.NoError(t, ctrl.gcChassis())
	})
}

// TestGcChassisUnderExternalVpcSelfHealsUntaggedLiveNodeChassis covers the
// upgrade/migration gap a reviewer flagged: a chassis that genuinely belongs
// to a still-live k8s node but is missing the vendor tag (an upgrade from
// before vendor tagging existed, or a race with initNodeChassis/
// UpdateChassisTag) must not be permanently excluded from GC like a real
// external chassis - gcChassis must recognize it via its hostname matching a
// current Node, tag it, and subject it to the normal match/orphan logic.
func TestGcChassisUnderExternalVpcSelfHealsUntaggedLiveNodeChassis(t *testing.T) {
	errBoom := errors.New("boom")

	t.Run("untagged chassis matching a live, correctly-annotated node is tagged and kept", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Nodes: []*corev1.Node{{
				Name:        "node-1",
				Annotations: map[string]string{util.ChassisAnnotation: "node-1-chassis"},
			}},
		})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "node-1-chassis", Hostname: "node-1"},
		}, nil)
		fakeController.mockOvnSbClient.EXPECT().UpdateChassisTag("node-1-chassis", "node-1").Return(nil)
		// No DeleteChassis expectation: the node is live and correctly
		// annotated, so the now-tagged chassis must be kept, not swept as an
		// orphan in the same pass.
		require.NoError(t, ctrl.gcChassis())
	})

	t.Run("untagged chassis matching a live but not-yet-annotated node is tagged and deferred, not gc'd", func(t *testing.T) {
		// The node hasn't gotten its ChassisAnnotation patched yet (same
		// race as the readiness gate, just past it). Self-healing the vendor
		// tag alone doesn't give this chassis a matching annotation this
		// tick, so it must be deferred rather than swept as an orphan in the
		// same pass - a genuinely external chassis can never share a
		// hostname with a live k8s Node, so treating the match as pending
		// convergence (not absence) is safe. Confirms the tag is still
		// applied, but DeleteChassis is never called.
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Nodes: []*corev1.Node{{Name: "node-1"}},
		})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "node-1-chassis", Hostname: "node-1"},
		}, nil)
		fakeController.mockOvnSbClient.EXPECT().UpdateChassisTag("node-1-chassis", "node-1").Return(nil)
		// No DeleteChassis expectation: gomock fails if the chassis is
		// deleted before the node's annotation converges to it.
		require.NoError(t, ctrl.gcChassis())
	})

	t.Run("tag failure aborts gc", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Nodes: []*corev1.Node{{
				Name:        "node-1",
				Annotations: map[string]string{util.ChassisAnnotation: "node-1-chassis"},
			}},
		})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "node-1-chassis", Hostname: "node-1"},
		}, nil)
		fakeController.mockOvnSbClient.EXPECT().UpdateChassisTag("node-1-chassis", "node-1").Return(errBoom)
		require.ErrorIs(t, ctrl.gcChassis(), errBoom)
	})
}

// TestGcChassisSkipsUntilNodeChassisInitialized covers the startup race a
// reviewer flagged: the periodic GC ticker (controller.go) starts and fires
// its first tick before initResourceOnce's initNodeChassis pass has tagged
// every live node's chassis, and possibly before kube-ovn-cni has even
// patched a just-allocated node's ChassisAnnotation. gcChassis must no-op
// entirely (not even list chassis) until that pass has completed once.
func TestGcChassisSkipsUntilNodeChassisInitialized(t *testing.T) {
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	ctrl := fakeController.fakeController
	ctrl.nodeChassisInitialized.Store(false)

	// No ListChassis/DeleteChassis expectations at all: gomock fails this
	// test if gcChassis does anything besides returning nil early.
	require.NoError(t, ctrl.gcChassis())
}

// TestGcChassisUnderExternalVpcStillGCsTaggedChassis confirms the vendor
// filter does not regress cleanup of kube-ovn's own node chassis: a
// decommissioned/renamed k8s node's chassis is still tagged vendor=kube-ovn
// by UpdateChassisTag, so it must still be gc'd like today even when
// --enable-external-vpc is set.
func TestGcChassisUnderExternalVpcStillGCsTaggedChassis(t *testing.T) {
	kubeOvnTag := map[string]string{"vendor": util.CniTypeName}

	t.Run("unclaimed tagged chassis is deleted", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "stale-node-chassis", Hostname: "gone", ExternalIDs: kubeOvnTag},
		}, nil)
		fakeController.mockOvnSbClient.EXPECT().DeleteChassis("stale-node-chassis").Return(nil)
		require.NoError(t, ctrl.gcChassis())
	})

	t.Run("tagged chassis of a live node is kept", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Nodes: []*corev1.Node{{
				Name:        "node-1",
				Annotations: map[string]string{util.ChassisAnnotation: "chassis-live"},
			}},
		})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "chassis-live", Hostname: "node-1", ExternalIDs: kubeOvnTag},
		}, nil)
		require.NoError(t, ctrl.gcChassis())
	})

	t.Run("tagged chassis with a hostname mismatch is deleted", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Nodes: []*corev1.Node{{
				Name:        "node-2",
				Annotations: map[string]string{util.ChassisAnnotation: "chassis-renamed"},
			}},
		})
		require.NoError(t, err)
		ctrl := fakeController.fakeController
		ctrl.config.EnableExternalVpc = true

		fakeController.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
			{Name: "chassis-renamed", Hostname: "old-name", ExternalIDs: kubeOvnTag},
		}, nil)
		fakeController.mockOvnSbClient.EXPECT().DeleteChassis("chassis-renamed").Return(nil).MinTimes(1)
		require.NoError(t, ctrl.gcChassis())
	})
}

// TestGcChassisDeletesStaleDuplicateOfClaimedLiveNode covers a stale chassis
// left behind after chassis recreation: once a live node's ChassisAnnotation
// claims one chassis, any other chassis with the same hostname that already
// carries the kube-ovn vendor tag is a confirmed duplicate
// (ErrOneNodeMultiChassis) and must be deleted rather than deferred. An
// untagged same-hostname chassis, by contrast, is left completely untouched
// once a claim exists - a hostname match alone can't prove it's kube-ovn's,
// since an external OVN host can coincidentally share the node's hostname.
// Deferral (for untagged chassis) only applies while the node has not
// claimed any chassis yet.
func TestGcChassisDeletesStaleDuplicateOfClaimedLiveNode(t *testing.T) {
	kubeOvnTag := map[string]string{"vendor": util.CniTypeName}
	claimedNode := &corev1.Node{
		Name:        "node-1",
		Annotations: map[string]string{util.ChassisAnnotation: "chassis-current"},
	}

	tests := []struct {
		name              string
		enableExternalVpc bool
		nodes             []*corev1.Node
		setup             func(*mockovs.MockSbClient)
	}{
		{
			name:              "tagged stale duplicate is deleted under external vpc",
			enableExternalVpc: true,
			nodes:             []*corev1.Node{claimedNode},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
					{Name: "chassis-current", Hostname: "node-1", ExternalIDs: kubeOvnTag},
					{Name: "chassis-old", Hostname: "node-1", ExternalIDs: kubeOvnTag},
				}, nil)
				m.EXPECT().DeleteChassis("chassis-old").Return(nil)
			},
		},
		{
			// A hostname match alone isn't proof of kube-ovn ownership once
			// the node already has an authoritative claim: an external OVN
			// host can coincidentally share the node's hostname. Unlike an
			// already-tagged duplicate (confirmed kube-ovn, safe to delete),
			// an untagged same-hostname chassis here must be left completely
			// alone - no relabeling, no deletion.
			name:              "untagged chassis sharing a claimed node's hostname is left untouched under external vpc",
			enableExternalVpc: true,
			nodes:             []*corev1.Node{claimedNode},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
					{Name: "chassis-current", Hostname: "node-1", ExternalIDs: kubeOvnTag},
					{Name: "external-hv", Hostname: "node-1"},
				}, nil)
				// No UpdateChassisTag/DeleteChassis for "external-hv": gomock
				// fails if it's relabeled or removed despite the hostname
				// collision with an already-claimed node.
			},
		},
		{
			name:  "stale duplicate is deleted with external vpc disabled",
			nodes: []*corev1.Node{claimedNode},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
					{Name: "chassis-current", Hostname: "node-1"},
					{Name: "chassis-old", Hostname: "node-1"},
				}, nil)
				m.EXPECT().DeleteChassis("chassis-old").Return(nil)
			},
		},
		{
			name:              "chassis of a node with a dangling annotation is still deferred",
			enableExternalVpc: true,
			nodes: []*corev1.Node{{
				Name:        "node-1",
				Annotations: map[string]string{util.ChassisAnnotation: "chassis-missing"},
			}},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
					{Name: "chassis-new", Hostname: "node-1", ExternalIDs: kubeOvnTag},
				}, nil)
				// No DeleteChassis: the node has not claimed any existing
				// chassis yet, so the hostname match is pending convergence.
			},
		},
		{
			name:              "multiple chassis of a not-yet-annotated node are all deferred",
			enableExternalVpc: true,
			nodes:             []*corev1.Node{{Name: "node-1"}},
			setup: func(m *mockovs.MockSbClient) {
				m.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{
					{Name: "chassis-a", Hostname: "node-1", ExternalIDs: kubeOvnTag},
					{Name: "chassis-b", Hostname: "node-1", ExternalIDs: kubeOvnTag},
				}, nil)
				// No DeleteChassis: without a claim gc cannot tell which
				// chassis is current.
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: tt.nodes})
			require.NoError(t, err)
			ctrl := fakeController.fakeController
			ctrl.config.EnableExternalVpc = tt.enableExternalVpc
			tt.setup(fakeController.mockOvnSbClient)

			require.NoError(t, ctrl.gcChassis())
		})
	}
}

// TestGcChassisConcurrentReactiveAndPeriodicRunsSerialize exercises the
// concurrency risk introduced by adding gcChassis to the periodic GC ticker
// (pkg/controller/controller.go) alongside its pre-existing reactive call
// from UpdateChassisTag: both can now call gcChassis at the same time.
// gcChassisMu must serialize them so ListChassis/DeleteChassis sequences
// never interleave.
func TestGcChassisConcurrentReactiveAndPeriodicRunsSerialize(t *testing.T) {
	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController

	var concurrent, maxConcurrent int32
	fakeController.mockOvnSbClient.EXPECT().ListChassis().DoAndReturn(func() (*[]ovnsb.Chassis, error) {
		n := atomic.AddInt32(&concurrent, 1)
		for {
			old := atomic.LoadInt32(&maxConcurrent)
			if n <= old || atomic.CompareAndSwapInt32(&maxConcurrent, old, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		atomic.AddInt32(&concurrent, -1)
		return &[]ovnsb.Chassis{}, nil
	}).Times(2)

	// require.NoError inside a goroutine only unwinds that goroutine (via
	// t.FailNow -> runtime.Goexit); the parent keeps running past wg.Wait
	// unaware, and the assertion below can mask the real failure. Collect
	// each call's error and assert on it from the parent instead.
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = ctrl.gcChassis() }()
	go func() { defer wg.Done(); errs[1] = ctrl.gcChassis() }()
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, int32(1), atomic.LoadInt32(&maxConcurrent), "gcChassisMu must serialize concurrent gcChassis calls")
}

// TestPeriodicGC covers the periodic GC tick body: a failure in one gc pass
// must not skip the other, so a broken lsp gc can't stall chassis gc.
func TestPeriodicGC(t *testing.T) {
	errBoom := errors.New("boom")

	tests := []struct {
		name  string
		setup func(*mockovs.MockNbClient, *mockovs.MockSbClient)
	}{
		{
			name: "chassis gc still runs after lsp gc fails",
			setup: func(nb *mockovs.MockNbClient, sb *mockovs.MockSbClient) {
				nb.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return(nil, errBoom)
				sb.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{{Name: "chassis-orphan", Hostname: "gone"}}, nil)
				sb.EXPECT().DeleteChassis("chassis-orphan").Return(nil)
			},
		},
		{
			name: "chassis gc error is logged, not propagated",
			setup: func(nb *mockovs.MockNbClient, sb *mockovs.MockSbClient) {
				nb.EXPECT().ListNormalLogicalSwitchPorts(false, nil).Return(nil, nil)
				sb.EXPECT().ListChassis().Return(nil, errBoom)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
			require.NoError(t, err)
			ctrl := fakeController.fakeController
			ctrl.config.EnableKeepVMIP = false
			ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)
			ctrl.virtualIpsLister = kubeovnlisters.NewVipLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
			previousLastNoPodLSP := lastNoPodLSP
			lastNoPodLSP = set.Of[lspAllocation]()
			t.Cleanup(func() { lastNoPodLSP = previousLastNoPodLSP })
			tt.setup(fakeController.mockOvnClient, fakeController.mockOvnSbClient)

			ctrl.periodicGC()
		})
	}
}

// TestMarkAndCleanLSPKeepsSwitchLBVipLSPWhileMigrationFails covers a legacy switch_lb_vip lsp whose
// migration keeps failing: gc must not remove it, otherwise nobody answers ARP for the vip, since
// the router port proxy is not configured.
func TestMarkAndCleanLSPKeepsSwitchLBVipLSPWhileMigrationFails(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "subnet-a",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24", Provider: util.OvnProvider, Vpc: "missing-vpc"},
	}
	slr := &kubeovnv1.Vip{
		Name:   "slr",
		Spec:   kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: subnet.Name, Namespace: "default"},
		Status: kubeovnv1.VipStatus{V4ip: "10.0.0.50"},
	}
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    []*kubeovnv1.Vip{slr},
	})
	require.NoError(t, err)

	ctrl := fakeController.fakeController
	ctrl.config.EnableKeepVMIP = false
	ctrl.addNodeQueue = newTypedRateLimitingQueue[string]("AddNode", nil)
	slrLsp := ovs.PodNameToPortName(slr.Name, slr.Spec.Namespace, util.OvnProvider)

	// the vpc is not available, so the proxy cannot be set and the legacy lsp is retained: no
	// expectation for SetLogicalSwitchPortArpProxy or DeleteLogicalSwitchPort, a call fails the test
	require.Error(t, ctrl.reconcileSwitchLBVipPort(slr))

	previousLastNoPodLSP := lastNoPodLSP
	lastNoPodLSP = set.Of[lspAllocation]()
	t.Cleanup(func() { lastNoPodLSP = previousLastNoPodLSP })

	fakeController.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(false, nil).
		Return([]ovnnb.LogicalSwitchPort{{Name: slrLsp}}, nil).Times(3)
	// the lsp is seen without a pod in every round, and still survives the rounds that would delete it
	for range 3 {
		require.NoError(t, ctrl.markAndCleanLSP())
	}
}
