package controller

import (
	"context"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	discoverylisters "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlisters "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func vipAttachTestSubnet(name, vpc string) *kubeovnv1.Subnet {
	return &kubeovnv1.Subnet{Name: name, Spec: kubeovnv1.SubnetSpec{Vpc: vpc}}
}

func vipAttachTestVpc(name, tcpLB string) *kubeovnv1.Vpc {
	return &kubeovnv1.Vpc{Name: name, Status: kubeovnv1.VpcStatus{Router: name, TCPLoadBalancer: tcpLB}}
}

func vipAttachTestVip(name, subnet string, attach []string, annotations map[string]string) *kubeovnv1.Vip {
	return &kubeovnv1.Vip{
		Name:        name,
		Annotations: annotations,
		Spec: kubeovnv1.VipSpec{
			Subnet:        subnet,
			AttachSubnets: attach,
			Type:          util.SwitchLBRuleVip,
		},
	}
}

func Test_reconcileVipAttachSubnets(t *testing.T) {
	t.Run("home subnet not found returns error", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, nil)
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "missing-subnet", []string{"attach1"}, nil)
		assert.Error(t, fc.fakeController.reconcileVipAttachSubnets(vip))
	})

	t.Run("vpc not found returns error", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "missing-vpc")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"attach1"}, nil)
		assert.Error(t, fc.fakeController.reconcileVipAttachSubnets(vip))
	})

	t.Run("vpc with no load balancers is a no-op", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"attach1"}, nil)
		// No mock expectations — any OVN call would fail the test.
		assert.NoError(t, fc.fakeController.reconcileVipAttachSubnets(vip))
	})

	t.Run("happy path attaches to desired subnets and persists annotation", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "vpc1-tcp-lb")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"attach1", "attach2"}, nil)
		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Create(
			context.Background(), vip, metav1.CreateOptions{},
		)
		require.NoError(t, err)

		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("attach1", ovsdb.MutateOperationInsert, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(nil)
		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("attach2", ovsdb.MutateOperationInsert, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(nil)

		require.NoError(t, fc.fakeController.reconcileVipAttachSubnets(vip))

		updated, err := fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(
			context.Background(), "vip1", metav1.GetOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, "attach1,attach2", updated.Annotations[util.VipAttachSubnetsAnnotation])
	})

	t.Run("detaches subnet dropped from desired list and keeps still-desired one", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "vpc1-tcp-lb")},
		})
		require.NoError(t, err)
		// Previously attached to "old" and "keep"; now only "keep" is desired.
		vip := vipAttachTestVip("vip1", "home", []string{"keep"}, map[string]string{
			util.VipAttachSubnetsAnnotation: "old,keep",
		})
		_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Create(
			context.Background(), vip, metav1.CreateOptions{},
		)
		require.NoError(t, err)

		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("old", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(nil)
		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("keep", ovsdb.MutateOperationInsert, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(nil)

		require.NoError(t, fc.fakeController.reconcileVipAttachSubnets(vip))

		updated, err := fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(
			context.Background(), "vip1", metav1.GetOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, "keep", updated.Annotations[util.VipAttachSubnetsAnnotation])
	})
}

func Test_serviceScopedVipLoadBalancerNames(t *testing.T) {
	svc := vipAttachTestService("rule", "home")
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{svc}})
	require.NoError(t, err)
	vip := &kubeovnv1.Vip{
		Name:   "vip1",
		Spec:   kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: "home", V4ip: "10.0.0.10"},
		Status: kubeovnv1.VipStatus{V4ip: "10.0.0.10"},
	}
	names, err := fc.fakeController.serviceScopedVipLoadBalancerNames(vip)
	require.NoError(t, err)
	require.Len(t, names, 1)
	assert.Equal(t, serviceScopedExternalLBName(svc, corev1.ProtocolTCP, "10.0.0.10"), names[0])
}

func TestVipAttachSubnetsPreservesNonLegacyLoadBalancers(t *testing.T) {
	const vpcName = "vpc1"
	vpc := vipAttachTestVpc(vpcName, "vpc-vpc1-tcp-load")
	vpc.Status.TCPSessionLoadBalancer = "vpc-vpc1-tcp-sess-load"
	vpc.Status.UDPLoadBalancer = "vpc-vpc1-udp-load"
	vpc.Status.SctpLoadBalancer = "vpc-vpc1-sctp-load"
	vip := vipAttachTestVip("vip1", "home", []string{"target"}, map[string]string{util.VipAttachSubnetsAnnotation: "target"})
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*kubeovnv1.Vpc{vpc}, Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", vpcName)},
		OvnDnatRules: []*kubeovnv1.OvnDnatRule{{Name: vpc.Status.TCPLoadBalancer, UID: "dnat-uid"}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	nb := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nb
	require.NoError(t, nb.CreateBareLogicalSwitch("target"))
	require.NoError(t, nb.CreateLogicalRouter(vpcName))
	require.NoError(t, nb.CreateLoadBalancer(vpc.Status.TCPLoadBalancer, "tcp"))
	require.NoError(t, nb.LogicalRouterUpdateLoadBalancers(vpcName, ovsdb.MutateOperationInsert, vpc.Status.TCPLoadBalancer))
	require.NoError(t, nb.CreateLoadBalancer(vpc.Status.TCPSessionLoadBalancer, "tcp"))
	require.NoError(t, nb.ReconcileLoadBalancer(ovs.LoadBalancerConfig{
		Name: vpc.Status.UDPLoadBalancer, Protocol: "udp", ExternalIDs: map[string]string{serviceLBOwnerKindID: "ovndnatrule"},
	}))
	require.NoError(t, nb.ReconcileLoadBalancer(ovs.LoadBalancerConfig{
		Name: vpc.Status.SctpLoadBalancer, Protocol: "sctp", ExternalIDs: map[string]string{"vendor": "other"},
	}))

	require.NoError(t, ctrl.reconcileVipAttachSubnets(vip))
	ls, err := nb.GetLogicalSwitch("target", false)
	require.NoError(t, err)
	legacy, err := nb.GetLoadBalancer(vpc.Status.TCPSessionLoadBalancer, false)
	require.NoError(t, err)
	require.Equal(t, []string{legacy.UUID}, ls.LoadBalancer)
	lr, err := nb.GetLogicalRouter(vpcName, false)
	require.NoError(t, err)
	require.Len(t, lr.LoadBalancer, 1)

	// A load balancer already attached by another owner survives VIP deletion.
	require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers("target", ovsdb.MutateOperationInsert, vpc.Status.SctpLoadBalancer))
	require.NoError(t, ctrl.detachAllVipAttachSubnets(vip))
	ls, err = nb.GetLogicalSwitch("target", false)
	require.NoError(t, err)
	foreign, err := nb.GetLoadBalancer(vpc.Status.SctpLoadBalancer, false)
	require.NoError(t, err)
	require.Equal(t, []string{foreign.UUID}, ls.LoadBalancer)
}

func TestVipAttachSubnetsRetriesBlockedLegacyDetach(t *testing.T) {
	const vpcName, lbName, subnetName = "vpc1", "vpc-vpc1-tcp-load", "old-subnet"
	vip := vipAttachTestVip("vip1", "home", nil, map[string]string{util.VipAttachSubnetsAnnotation: subnetName})
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*kubeovnv1.Vpc{vipAttachTestVpc(vpcName, lbName)}, Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", vpcName)},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	dnat := &kubeovnv1.OvnDnatRule{Name: lbName, UID: "dnat-uid"}
	require.NoError(t, indexer.Add(dnat))
	ctrl.ovnDnatRulesLister = kubeovnlisters.NewOvnDnatRuleLister(indexer)
	otherVips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	other := vipAttachTestVip("other", "home", nil, map[string]string{util.VipAttachSubnetsAnnotation: subnetName})
	require.NoError(t, otherVips.Add(other))
	ctrl.virtualIpsLister = kubeovnlisters.NewVipLister(otherVips)
	nb := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nb
	require.NoError(t, nb.CreateBareLogicalSwitch(subnetName))
	require.NoError(t, nb.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers(subnetName, ovsdb.MutateOperationInsert, lbName))
	vips := ctrl.config.KubeOvnClient.KubeovnV1().Vips()
	_, err = vips.Create(t.Context(), vip, metav1.CreateOptions{})
	require.NoError(t, err)

	require.ErrorContains(t, ctrl.reconcileVipAttachSubnets(vip), lbName)
	current, err := vips.Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, subnetName, current.Annotations[util.VipAttachSubnetsAnnotation])
	ls, err := nb.GetLogicalSwitch(subnetName, false)
	require.NoError(t, err)
	require.Len(t, ls.LoadBalancer, 1)

	require.NoError(t, indexer.Delete(dnat))
	require.NoError(t, ctrl.reconcileVipAttachSubnets(current))
	ls, err = nb.GetLogicalSwitch(subnetName, false)
	require.NoError(t, err)
	require.Empty(t, ls.LoadBalancer)
	current, err = vips.Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Annotations[util.VipAttachSubnetsAnnotation])
}

func TestVipAttachSubnetsUpdatesStaleAnnotationWhenOnlyDnatRemains(t *testing.T) {
	const vpcName, dnatName = "vpc1", "vpc-vpc1-tcp-load"
	vip := vipAttachTestVip("vip1", "home", nil, map[string]string{util.VipAttachSubnetsAnnotation: "old-subnet"})
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*kubeovnv1.Vpc{vipAttachTestVpc(vpcName, dnatName)}, Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", vpcName)},
		OvnDnatRules: []*kubeovnv1.OvnDnatRule{{Name: dnatName, UID: "dnat-uid"}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	fc.mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(nil, nil)
	vips := ctrl.config.KubeOvnClient.KubeovnV1().Vips()
	_, err = vips.Create(t.Context(), vip, metav1.CreateOptions{})
	require.NoError(t, err)

	require.NoError(t, ctrl.reconcileVipAttachSubnets(vip))
	current, err := vips.Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, current.Annotations[util.VipAttachSubnetsAnnotation])
}

func Test_reconcileVipAttachSubnetsUsesServiceScopedLoadBalancer(t *testing.T) {
	svc := vipAttachTestService("rule", "home")
	vip := &kubeovnv1.Vip{
		Name:   "vip1",
		Spec:   kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: "home", V4ip: "10.0.0.10", AttachSubnets: []string{"attached"}},
		Status: kubeovnv1.VipStatus{V4ip: "10.0.0.10"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{svc},
		Subnets:  []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
		Vpcs:     []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "")},
	})
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	fc.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
	_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Create(context.Background(), vip, metav1.CreateOptions{})
	require.NoError(t, err)
	lbName := serviceScopedExternalLBName(svc, corev1.ProtocolTCP, "10.0.0.10")
	fc.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancersWithLegacy("attached", ovsdb.MutateOperationInsert, []string{lbName}, gomock.Len(0)).Return(nil)

	require.NoError(t, fc.fakeController.reconcileVipAttachSubnets(vip))
	updated, err := fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(context.Background(), "vip1", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "attached", updated.Annotations[util.VipAttachSubnetsAnnotation])
}

func Test_reconcileVipAttachSubnetsPreservesAnnotations(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
		Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "vpc1-tcp-lb")},
	})
	require.NoError(t, err)
	vip := vipAttachTestVip("vip1", "home", []string{"attach1"}, map[string]string{
		util.VipAttachSubnetsAnnotation: "attach1",
		"unrelated":                     "keep-me",
	})
	_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Create(
		context.Background(), vip, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	fc.mockOvnClient.EXPECT().
		LogicalSwitchUpdateLoadBalancersWithLegacy("attach1", ovsdb.MutateOperationInsert, gomock.Len(0), []string{"vpc1-tcp-lb"}).
		Return(nil)

	require.NoError(t, fc.fakeController.reconcileVipAttachSubnets(vip))

	updated, err := fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Get(
		context.Background(), "vip1", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "keep-me", updated.Annotations["unrelated"], "unrelated annotations must survive a no-op reconcile")
}

func Test_reconcileVipAttachSubnetsErrors(t *testing.T) {
	t.Run("detach error is propagated before attach loop runs", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "vpc1-tcp-lb")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"keep"}, map[string]string{
			util.VipAttachSubnetsAnnotation: "old,keep",
		})

		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("old", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(assert.AnError)
		// No INSERT expectation — attach loop must not run once detach fails.

		assert.Error(t, fc.fakeController.reconcileVipAttachSubnets(vip))
	})

	t.Run("attach error is propagated", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "vpc1-tcp-lb")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"attach1"}, nil)

		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("attach1", ovsdb.MutateOperationInsert, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(assert.AnError)

		assert.Error(t, fc.fakeController.reconcileVipAttachSubnets(vip))
	})
}

func Test_detachAllVipAttachSubnets(t *testing.T) {
	t.Run("nothing to detach is a no-op", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, nil)
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", nil, nil)
		// No lister data and no mock expectations — the function must return
		// before ever touching the subnet/vpc listers.
		assert.NoError(t, fc.fakeController.detachAllVipAttachSubnets(vip))
	})

	t.Run("home subnet not found returns error", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, nil)
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "missing-subnet", []string{"attach1"}, nil)
		assert.Error(t, fc.fakeController.detachAllVipAttachSubnets(vip))
	})

	t.Run("vpc not found returns error", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "missing-vpc")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"attach1"}, nil)
		assert.Error(t, fc.fakeController.detachAllVipAttachSubnets(vip))
	})

	t.Run("vpc with no load balancers is a no-op", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"attach1"}, nil)
		assert.NoError(t, fc.fakeController.detachAllVipAttachSubnets(vip))
	})

	t.Run("union of spec and annotation subnets is deduped and detached", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "vpc1-tcp-lb")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"shared", "spec-only"}, map[string]string{
			util.VipAttachSubnetsAnnotation: "shared,anno-only",
		})

		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("shared", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(nil).Times(1)
		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("spec-only", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(nil)
		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("anno-only", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(nil)

		assert.NoError(t, fc.fakeController.detachAllVipAttachSubnets(vip))
	})

	t.Run("OVN error is propagated", func(t *testing.T) {
		fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
			Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "vpc1-tcp-lb")},
		})
		require.NoError(t, err)
		vip := vipAttachTestVip("vip1", "home", []string{"attach1"}, nil)

		fc.mockOvnClient.EXPECT().
			LogicalSwitchUpdateLoadBalancersWithLegacy("attach1", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"vpc1-tcp-lb"}).
			Return(assert.AnError)

		assert.Error(t, fc.fakeController.detachAllVipAttachSubnets(vip))
	})
}

func Test_enqueueUpdateVirtualIP_attachSubnetsChange(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.updateVirtualIPQueue = newTypedRateLimitingQueue[string]("UpdateVirtualIPTest", nil)
	ctrl.updateVirtualParentsQueue = newTypedRateLimitingQueue[string]("UpdateVirtualParentsTest", nil)

	base := &kubeovnv1.Vip{
		Name: "vip1",
		Spec: kubeovnv1.VipSpec{
			Subnet:        "subnet1",
			AttachSubnets: []string{"attach1"},
		},
	}

	t.Run("no change does not enqueue", func(t *testing.T) {
		newVip := base.DeepCopy()
		ctrl.enqueueUpdateVirtualIP(base, newVip)
		assert.Equal(t, 0, ctrl.updateVirtualIPQueue.Len())
		assert.Equal(t, 0, ctrl.updateVirtualParentsQueue.Len())
	})

	t.Run("AttachSubnets change enqueues update", func(t *testing.T) {
		newVip := base.DeepCopy()
		newVip.Spec.AttachSubnets = []string{"attach1", "attach2"}
		ctrl.enqueueUpdateVirtualIP(base, newVip)

		require.Equal(t, 1, ctrl.updateVirtualIPQueue.Len())
		item, _ := ctrl.updateVirtualIPQueue.Get()
		ctrl.updateVirtualIPQueue.Done(item)
		assert.Equal(t, "vip1", item)
		assert.Equal(t, 0, ctrl.updateVirtualParentsQueue.Len())
	})
}

func Test_reconcileVipAttachSubnetsDoesNotDetachSharedSubnet(t *testing.T) {
	current := &kubeovnv1.Vip{
		Name:        "current",
		Annotations: map[string]string{util.VipAttachSubnetsAnnotation: "shared"},
		Spec:        kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: "home", AttachSubnets: nil},
	}
	other := &kubeovnv1.Vip{
		Name: "other",
		Spec: kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: "home", AttachSubnets: []string{"shared"}},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1"), vipAttachTestSubnet("shared", "vpc1")},
		Vpcs:    []*kubeovnv1.Vpc{{Name: "vpc1", Status: kubeovnv1.VpcStatus{Router: "vpc1", TCPLoadBalancer: "tcp-lb"}}},
	})
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(other))
	fc.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)

	// The other VIP still owns the shared subnet, so no delete transaction is allowed.
	require.NoError(t, fc.fakeController.reconcileVipAttachSubnets(current))
}

func Test_handleAddVirtualIPRetriesAttachAfterStatusAllocation(t *testing.T) {
	vip := &kubeovnv1.Vip{
		Name:   "vip1",
		Spec:   kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: "home", AttachSubnets: []string{"target"}},
		Status: kubeovnv1.VipStatus{Mac: "00:00:00:00:00:01"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{{Name: "home", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1"}}},
		Vpcs:    []*kubeovnv1.Vpc{{Name: "vpc1", Status: kubeovnv1.VpcStatus{Router: "vpc1", TCPLoadBalancer: "tcp-lb"}}},
	})
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	fc.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
	fc.mockOvnClient.EXPECT().LogicalSwitchPortExists("home-vpc1").Return(false, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Return(nil)
	fc.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancersWithLegacy("target", ovsdb.MutateOperationInsert, gomock.Len(0), []string{"tcp-lb"}).Return(nil)
	require.NoError(t, fc.fakeController.handleAddVirtualIP(vip.Name))
}

func Test_handleUpdateVirtualIPTypeChangeDetachesAttachSubnets(t *testing.T) {
	vip := &kubeovnv1.Vip{
		Name:        "vip1",
		Finalizers:  []string{util.KubeOVNControllerFinalizer},
		Annotations: map[string]string{util.VipAttachSubnetsAnnotation: "target"},
		Spec:        kubeovnv1.VipSpec{Type: "router_lb_vip", Subnet: "home", MacAddress: "00:00:00:00:00:01", AttachSubnets: []string{"target"}},
		Status:      kubeovnv1.VipStatus{Mac: "00:00:00:00:00:01", Type: util.SwitchLBRuleVip},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1")},
		Vpcs:    []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "tcp-lb")},
	})
	require.NoError(t, err)
	_, err = fc.fakeController.config.KubeOvnClient.KubeovnV1().Vips().Create(
		context.Background(), vip, metav1.CreateOptions{},
	)
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	fc.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
	fc.mockOvnClient.EXPECT().
		LogicalSwitchUpdateLoadBalancersWithLegacy("target", ovsdb.MutateOperationDelete, gomock.Len(0), []string{"tcp-lb"}).
		Return(nil)
	fc.mockOvnClient.EXPECT().LogicalSwitchPortExists("home-vpc1").Return(false, nil)
	// a legacy lsp left from the former type is removed as well
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Return(nil)

	require.NoError(t, fc.fakeController.handleUpdateVirtualIP(vip.Name))
}

func Test_enqueueUpdateVpcLoadBalancerChangeRequeuesVips(t *testing.T) {
	vip := &kubeovnv1.Vip{
		Name: "vip1",
		Spec: kubeovnv1.VipSpec{Type: util.SwitchLBRuleVip, Subnet: "home"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{{Name: "home", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc1"}}},
	})
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	fc.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
	fc.fakeController.updateVirtualIPQueue = newTypedRateLimitingQueue[string]("VipVpcStatus", nil)
	oldVpc := &kubeovnv1.Vpc{Name: "vpc1", Status: kubeovnv1.VpcStatus{TCPLoadBalancer: "old"}}
	newVpc := oldVpc.DeepCopy()
	newVpc.Status.TCPLoadBalancer = "new"
	fc.fakeController.enqueueUpdateVpc(oldVpc, newVpc)
	item, shutdown := fc.fakeController.updateVirtualIPQueue.Get()
	require.False(t, shutdown)
	require.Equal(t, "vip1", item)
	fc.fakeController.updateVirtualIPQueue.Done(item)
}

func vipAttachTestService(name, subnet string) *corev1.Service {
	svc := &corev1.Service{
		Name: "slr-" + name, Namespace: "default",
		Annotations: map[string]string{
			util.SwitchLBRuleVipsAnnotation: "10.0.0.10",
			util.LogicalSwitchAnnotation:    subnet,
		},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP}}},
	}
	setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, name, name+"-uid")
	return svc
}

func TestVipScopedAttachmentsIsolateNetworks(t *testing.T) {
	for _, address := range []string{"10.0.0.10", "fd00::10"} {
		t.Run(address, func(t *testing.T) {
			own := vipAttachTestService("own", "home")
			other := vipAttachTestService("other", "other-home")
			own.Annotations[util.SwitchLBRuleVipsAnnotation] = address
			other.Annotations[util.SwitchLBRuleVipsAnnotation] = address
			vip := vipAttachTestVip("vip1", "home", []string{"attached"}, nil)
			foreignVip := vipAttachTestVip("vip2", "other-home", []string{"foreign-attached"}, nil)
			for _, item := range []*kubeovnv1.Vip{vip, foreignVip} {
				item.Spec.V4ip, item.Spec.V6ip = util.SplitStringIP(address)
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Services: []*corev1.Service{own, other},
				Subnets:  []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1"), vipAttachTestSubnet("other-home", "vpc2")},
				Vpcs:     []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", ""), vipAttachTestVpc("vpc2", "")},
			})
			require.NoError(t, err)
			ctrl := fc.fakeController
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(vip))
			require.NoError(t, indexer.Add(foreignVip))
			ctrl.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
			ctrl.addOrUpdateEndpointSliceQueue = newTypedRateLimitingQueue[string]("VipNetworks", nil)
			t.Cleanup(ctrl.addOrUpdateEndpointSliceQueue.ShutDown)

			names, err := ctrl.serviceScopedVipLoadBalancerNames(vip)
			require.NoError(t, err)
			assert.Equal(t, []string{serviceScopedExternalLBName(own, corev1.ProtocolTCP, address)}, names)
			subnets, err := ctrl.serviceScopedVipAttachSubnets(own, "home")
			require.NoError(t, err)
			assert.Equal(t, []string{"attached"}, subnets)
			_, err = ctrl.config.KubeOvnClient.KubeovnV1().Vips().Create(t.Context(), vip, metav1.CreateOptions{})
			require.NoError(t, err)
			fc.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancersWithLegacy("attached", ovsdb.MutateOperationInsert, []string{names[0]}, gomock.Len(0)).Return(nil)
			require.NoError(t, ctrl.reconcileVipAttachSubnets(vip))
			require.Equal(t, 1, ctrl.addOrUpdateEndpointSliceQueue.Len())
			key, shutdown := ctrl.addOrUpdateEndpointSliceQueue.Get()
			require.False(t, shutdown)
			assert.Equal(t, "default/slr-own", key)
			ctrl.addOrUpdateEndpointSliceQueue.Done(key)
		})
	}
}

func TestVipTypeChangeDetachesScopedLoadBalancer(t *testing.T) {
	vip := vipAttachTestVip("vip1", "home", []string{"target"}, map[string]string{util.VipAttachSubnetsAnnotation: "target"})
	vip.Spec.Type = "router_lb_vip"
	vip.Spec.V4ip = "10.0.0.10"
	vip.Spec.MacAddress = "00:00:00:00:00:01"
	vip.Status = kubeovnv1.VipStatus{Type: util.SwitchLBRuleVip, V4ip: vip.Spec.V4ip, Mac: vip.Spec.MacAddress}
	vip.Finalizers = []string{util.KubeOVNControllerFinalizer}
	svc := vipAttachTestService("own", "home")
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{svc},
		Subnets:  []*kubeovnv1.Subnet{vipAttachTestSubnet("home", "vpc1"), vipAttachTestSubnet("target", "vpc2")},
		Vpcs:     []*kubeovnv1.Vpc{vipAttachTestVpc("vpc1", "")},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	_, err = ctrl.config.KubeOvnClient.KubeovnV1().Vips().Create(t.Context(), vip, metav1.CreateOptions{})
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	ctrl.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)
	ctrl.addOrUpdateEndpointSliceQueue = newTypedRateLimitingQueue[string]("VipTypeChange", nil)
	t.Cleanup(ctrl.addOrUpdateEndpointSliceQueue.ShutDown)
	lbName := serviceScopedExternalLBName(svc, corev1.ProtocolTCP, vip.Spec.V4ip)
	fc.mockOvnClient.EXPECT().LogicalSwitchUpdateLoadBalancersWithLegacy("target", ovsdb.MutateOperationDelete, []string{lbName}, gomock.Len(0)).Return(nil)
	fc.mockOvnClient.EXPECT().LogicalSwitchPortExists("home-vpc1").Return(false, nil)
	// a legacy lsp left from the former type is removed as well
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(gomock.Any()).Return(nil)

	require.NoError(t, ctrl.handleUpdateVirtualIP(vip.Name))
	updated, err := ctrl.config.KubeOvnClient.KubeovnV1().Vips().Get(t.Context(), vip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, updated.Annotations, util.VipAttachSubnetsAnnotation)
	require.Equal(t, 1, ctrl.addOrUpdateEndpointSliceQueue.Len())
	key, shutdown := ctrl.addOrUpdateEndpointSliceQueue.Get()
	require.False(t, shutdown)
	assert.Equal(t, "default/slr-own", key)
	ctrl.addOrUpdateEndpointSliceQueue.Done(key)
	// The Service worker must not restore attachments from the VIP's old type.
	subnets, err := ctrl.serviceScopedVipAttachSubnets(svc, "home")
	require.NoError(t, err)
	assert.Empty(t, subnets)
}

func TestVipScopedAttachmentsResolveDefaultNetwork(t *testing.T) {
	svc := vipAttachTestService("own", "")
	spoofed := vipAttachTestService("spoofed", util.DefaultSubnet)
	spoofed.OwnerReferences = nil
	vip := vipAttachTestVip("vip1", util.DefaultSubnet, []string{"attached"}, nil)
	vip.Spec.V4ip = "10.0.0.10"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*corev1.Service{svc, spoofed}})
	require.NoError(t, err)
	ctrl := fc.fakeController
	names, err := ctrl.serviceScopedVipLoadBalancerNames(vip)
	require.NoError(t, err)
	assert.Equal(t, []string{serviceScopedExternalLBName(svc, corev1.ProtocolTCP, vip.Spec.V4ip)}, names)

	vip.Spec.Subnet = "other-home"
	names, err = ctrl.serviceScopedVipLoadBalancerNames(vip)
	require.NoError(t, err)
	assert.Empty(t, names)
}

func TestVipScopedAttachmentsSkipDeletingVip(t *testing.T) {
	svc := vipAttachTestService("own", "home")
	vip := vipAttachTestVip("vip1", "home", []string{"attached"}, nil)
	vip.Spec.V4ip = "10.0.0.10"
	vip.DeletionTimestamp = new(metav1.Now())
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, indexer.Add(vip))
	fc.fakeController.virtualIpsLister = kubeovnlisters.NewVipLister(indexer)

	subnets, err := fc.fakeController.serviceScopedVipAttachSubnets(svc, "home")
	require.NoError(t, err)
	assert.Empty(t, subnets)
}

func TestVipScopedAttachmentsResolveSecondaryNetwork(t *testing.T) {
	svc := vipAttachTestService("own", "")
	svc.Spec.Selector = map[string]string{"app": "backend"}
	vip := vipAttachTestVip("vip1", "secondary", []string{"attached"}, nil)
	vip.Spec.V4ip = "10.0.0.10"
	pod := &corev1.Pod{
		Name: "backend", Namespace: "default", Labels: svc.Spec.Selector,
		Annotations: map[string]string{
			nadv1.NetworkAttachmentAnnot:                    `[{"name":"net1"}]`,
			"net1.default.ovn.kubernetes.io/logical_switch": "secondary",
			"net1.default.ovn.kubernetes.io/logical_router": "vpc1",
			"net1.default.ovn.kubernetes.io/ip_address":     "192.168.1.10",
		},
		Status: corev1.PodStatus{PodIP: "10.244.0.5"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*corev1.Service{svc}, Pods: []*corev1.Pod{pod},
		Subnets: []*kubeovnv1.Subnet{{Name: "secondary", Spec: kubeovnv1.SubnetSpec{
			Vpc: "vpc1", Provider: "net1.default.ovn", CIDRBlock: "192.168.1.0/24",
		}}},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			Name: "net1", Namespace: "default",
			Spec: nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","name":"net1","type":"kube-ovn","provider":"net1.default.ovn"}`},
		}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.config.EnableNonPrimaryCNI = true
	endpointSlice := &discoveryv1.EndpointSlice{
		Name: "backends", Namespace: svc.Namespace, AddressType: discoveryv1.AddressTypeIPv4,
		Labels: map[string]string{discoveryv1.LabelServiceName: svc.Name},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{pod.Status.PodIP},
			TargetRef: &corev1.ObjectReference{Kind: util.KindPod, Namespace: pod.Namespace, Name: pod.Name},
		}},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(endpointSlice))
	ctrl.endpointSlicesLister = discoverylisters.NewEndpointSliceLister(indexer)

	names, err := ctrl.serviceScopedVipLoadBalancerNames(vip)
	require.NoError(t, err)
	assert.Equal(t, []string{serviceScopedExternalLBName(svc, corev1.ProtocolTCP, vip.Spec.V4ip)}, names)
	assert.Equal(t, []string{pod.Status.PodIP}, endpointSlice.Endpoints[0].Addresses, "informer objects must remain unchanged")
	vip.Spec.Subnet = util.DefaultSubnet
	names, err = ctrl.serviceScopedVipLoadBalancerNames(vip)
	require.NoError(t, err)
	assert.Empty(t, names)
}
