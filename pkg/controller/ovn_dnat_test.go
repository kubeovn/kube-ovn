package controller

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestHandleAddOvnDnatRule_RecordsNatStatusBeforeReady(t *testing.T) {
	t.Parallel()

	eip := &kubeovnv1.OvnEip{
		Name: "test-eip",
		Spec: kubeovnv1.OvnEipSpec{ExternalSubnet: "pubnet"},
	}
	eip.Status.V4Ip = "10.0.0.10"
	dnat := &kubeovnv1.OvnDnatRule{
		Name: "test-dnat",
		Spec: kubeovnv1.OvnDnatRuleSpec{
			OvnEip:       eip.Name,
			Vpc:          "test-vpc",
			V4Ip:         "10.0.1.5",
			Protocol:     "tcp",
			ExternalPort: "2222",
			InternalPort: "22",
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		OvnEips:      []*kubeovnv1.OvnEip{eip},
		OvnDnatRules: []*kubeovnv1.OvnDnatRule{dnat},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController

	fc.mockOvnClient.EXPECT().CreateLoadBalancer(dnat.Name, dnat.Spec.Protocol).Return(nil)
	fc.mockOvnClient.EXPECT().LoadBalancerAddVip(dnat.Name, eip.Status.V4Ip+":"+dnat.Spec.ExternalPort, dnat.Spec.V4Ip+":"+dnat.Spec.InternalPort).Return(nil)
	fc.mockOvnClient.EXPECT().LogicalRouterUpdateLoadBalancers(dnat.Spec.Vpc, ovsdb.MutateOperationInsert, dnat.Name).Return(nil)

	kubeovnClient, ok := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
	require.True(t, ok)
	kubeovnClient.PrependReactor("patch", "ovn-dnat-rules", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchAction, ok := action.(k8stesting.PatchAction)
		if ok && patchAction.GetPatchType() == types.JSONPatchType &&
			strings.Contains(string(patchAction.GetPatch()), "/metadata/annotations") {
			return true, nil, errors.New("injected failure after nat status recorded")
		}
		return false, nil, nil
	})

	err = ctrl.handleAddOvnDnatRule(dnat.Name)
	require.Error(t, err)

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Get(t.Context(), dnat.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, got.Finalizers, util.KubeOVNControllerFinalizer)
	require.Equal(t, dnat.Spec.Vpc, got.Status.Vpc)
	require.Equal(t, eip.Status.V4Ip, got.Status.V4Eip)
	require.Equal(t, dnat.Spec.ExternalPort, got.Status.ExternalPort)
	require.False(t, got.Status.Ready)
}

func TestHandleUpdateOvnDnatRule_DeleteRemovesLBAndFinalizer(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	dnat := &kubeovnv1.OvnDnatRule{
		Name:              "test-dnat",
		Finalizers:        []string{util.KubeOVNControllerFinalizer},
		DeletionTimestamp: &now,
		Spec:              kubeovnv1.OvnDnatRuleSpec{OvnEip: "test-eip", Vpc: "test-vpc"},
	}
	dnat.Status = kubeovnv1.OvnDnatRuleStatus{
		Vpc:          "test-vpc",
		V4Eip:        "10.0.0.10",
		V6Eip:        "fd00::10",
		ExternalPort: "2222",
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{OvnDnatRules: []*kubeovnv1.OvnDnatRule{dnat}})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.resetOvnEipQueue = newTypedRateLimitingQueue[string]("ResetOvnEip", nil)
	t.Cleanup(ctrl.resetOvnEipQueue.ShutDown)
	ctrl.updateOvnEipQueue = newTypedRateLimitingQueue[string]("UpdateOvnEip", nil)
	t.Cleanup(ctrl.updateOvnEipQueue.ShutDown)

	nbClient := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nbClient
	ctrl.OVNNbTables = nbClient
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Status.Vpc))
	require.NoError(t, ctrl.AddDnatRule(dnat.Status.Vpc, dnat.Name, dnat.Status.V4Eip, "10.0.1.5", dnat.Status.ExternalPort, "22", "tcp"))
	require.NoError(t, ctrl.AddDnatRule(dnat.Status.Vpc, dnat.Name, dnat.Status.V6Eip, "fd00:1::5", dnat.Status.ExternalPort, "22", "tcp"))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Len(t, lb.Vips, 2)

	const otherLB = "other-dnat"
	require.NoError(t, ctrl.AddDnatRule(dnat.Status.Vpc, otherLB, "10.0.0.11", "10.0.1.6", "80", "8080", "tcp"))
	other, err := nbClient.GetLoadBalancer(otherLB, false)
	require.NoError(t, err)

	// Hold the pre-transaction cache view while transactions reach the database.
	ctrl.OVNNbTables = frozenDnatLoadBalancerProvider{Provider: nbClient, row: lb}
	require.NoError(t, ctrl.handleUpdateOvnDnatRule(dnat.Name))

	ctrl.OVNNbTables = nbClient
	lb, err = nbClient.GetLoadBalancer(dnat.Name, true)
	require.NoError(t, err)
	require.Nil(t, lb, "deleting the rule must remove its load balancer row")
	router, err := nbClient.GetLogicalRouter(dnat.Status.Vpc, false)
	require.NoError(t, err)
	require.Equal(t, []string{other.UUID}, router.LoadBalancer)

	// A reconciliation retry can still see the terminating object in the informer cache.
	require.NoError(t, ctrl.handleUpdateOvnDnatRule(dnat.Name))

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Get(t.Context(), dnat.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotContains(t, got.Finalizers, util.KubeOVNControllerFinalizer)
}

func TestHandleDelOvnDnatRule_LoadBalancerOwnership(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name          string
		externalIDs   map[string]string
		missingStatus bool
		vips          map[string]string
		want          map[string]string
	}{
		{
			name: "legacy", vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
		},
		{
			name: "legacy empty",
		},
		{
			name: "legacy with missing status", missingStatus: true,
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
		},
		{
			name: "inferred VIP with different backend", missingStatus: true,
			externalIDs: map[string]string{"vendor": util.CniTypeName},
			vips:        map[string]string{"10.0.0.10:2222": "10.0.1.6:22"},
			want:        map[string]string{"10.0.0.10:2222": "10.0.1.6:22"},
		},
		{
			name: "another vendor", externalIDs: map[string]string{"vendor": "other"},
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
			want: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
		},
		{
			name: "unrelated untagged",
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.6:22"},
			want: map[string]string{"10.0.0.10:2222": "10.0.1.6:22"},
		},
		{
			name: "unrelated VIP remains", externalIDs: map[string]string{"vendor": util.CniTypeName},
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22", "10.0.0.11:80": "10.0.1.6:8080"},
			want: map[string]string{"10.0.0.11:80": "10.0.1.6:8080"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dnat := &kubeovnv1.OvnDnatRule{
				Name:              "test-dnat",
				Finalizers:        []string{util.KubeOVNControllerFinalizer},
				DeletionTimestamp: new(metav1.Now()),
				Spec: kubeovnv1.OvnDnatRuleSpec{
					OvnEip: "test-eip", Vpc: "test-vpc", Protocol: "tcp", V4Ip: "10.0.1.5",
					ExternalPort: "2222", InternalPort: "22",
				},
			}
			eip := &kubeovnv1.OvnEip{Name: dnat.Spec.OvnEip}
			eip.Status.V4Ip = "10.0.0.10"
			if !tt.missingStatus {
				dnat.Status = kubeovnv1.OvnDnatRuleStatus{
					Vpc: dnat.Spec.Vpc, Protocol: dnat.Spec.Protocol, V4Eip: eip.Status.V4Ip,
					V4Ip: dnat.Spec.V4Ip, ExternalPort: dnat.Spec.ExternalPort, InternalPort: dnat.Spec.InternalPort,
				}
			}
			ctrl, nbClient := newDnatDeletionController(t, dnat, eip)
			require.NoError(t, nbClient.CreateLogicalRouter(dnat.Spec.Vpc))
			require.NoError(t, nbClient.CreateLoadBalancer(dnat.Name, dnat.Spec.Protocol))
			for vip, backend := range tt.vips {
				require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, vip, backend))
			}
			if len(tt.vips) == 0 {
				// Model an older deletion that removed the VIP but left the row.
				const vip = "10.0.0.10:2222"
				require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, vip, "10.0.1.5:22"))
				require.NoError(t, nbClient.LoadBalancerDeleteVip(dnat.Name, vip, true))
			}
			lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
			require.NoError(t, err)
			lb.ExternalIDs = tt.externalIDs
			require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))
			require.NoError(t, nbClient.LogicalRouterUpdateLoadBalancers(dnat.Spec.Vpc, ovsdb.MutateOperationInsert, dnat.Name))

			require.NoError(t, ctrl.handleDelOvnDnatRule(dnat.Name))

			got, err := nbClient.GetLoadBalancer(dnat.Name, true)
			require.NoError(t, err)
			router, err := nbClient.GetLogicalRouter(dnat.Spec.Vpc, false)
			require.NoError(t, err)
			if tt.want == nil {
				require.Nil(t, got)
				require.Empty(t, router.LoadBalancer)
			} else {
				require.NotNil(t, got)
				require.Equal(t, tt.want, got.Vips)
				require.Equal(t, []string{lb.UUID}, router.LoadBalancer)
			}
			getDnatAfterDeletion(t, ctrl, dnat.Name, false)
		})
	}
}

func TestHandleUpdateOvnDnatRule_LoadBalancerChangesBeforeCleanup(t *testing.T) {
	t.Parallel()

	dnat := &kubeovnv1.OvnDnatRule{
		Name:              "test-dnat",
		Finalizers:        []string{util.KubeOVNControllerFinalizer},
		DeletionTimestamp: new(metav1.Now()),
		Status: kubeovnv1.OvnDnatRuleStatus{
			Vpc: "test-vpc", V4Eip: "10.0.0.10", ExternalPort: "2222",
		},
	}
	ctrl, nbClient := newDnatDeletionController(t, dnat)
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Status.Vpc))
	require.NoError(t, ctrl.AddDnatRule(dnat.Status.Vpc, dnat.Name, dnat.Status.V4Eip, "10.0.1.5", dnat.Status.ExternalPort, "22", "tcp"))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)

	ctrl.OVNNbTables = frozenDnatLoadBalancerProvider{Provider: nbClient, row: lb}
	const otherVIP = "10.0.0.11:80"
	const otherBackend = "10.0.1.6:8080"
	require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, otherVIP, otherBackend))

	require.Error(t, ctrl.handleUpdateOvnDnatRule(dnat.Name))
	getDnatAfterDeletion(t, ctrl, dnat.Name, true)
	got, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Contains(t, got.Vips, net.JoinHostPort(dnat.Status.V4Eip, dnat.Status.ExternalPort))
	require.Equal(t, otherBackend, got.Vips[otherVIP])

	ctrl.OVNNbTables = nbClient
	require.NoError(t, ctrl.handleUpdateOvnDnatRule(dnat.Name))
	getDnatAfterDeletion(t, ctrl, dnat.Name, false)
	got, err = nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{otherVIP: otherBackend}, got.Vips)
}

func newDnatDeletionController(t *testing.T, dnat *kubeovnv1.OvnDnatRule, eips ...*kubeovnv1.OvnEip) (*Controller, *ovs.OVNNbClient) {
	t.Helper()

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		OvnDnatRules: []*kubeovnv1.OvnDnatRule{dnat}, OvnEips: eips,
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	ctrl.resetOvnEipQueue = newTypedRateLimitingQueue[string]("ResetOvnEip", nil)
	t.Cleanup(ctrl.resetOvnEipQueue.ShutDown)
	ctrl.updateOvnEipQueue = newTypedRateLimitingQueue[string]("UpdateOvnEip", nil)
	t.Cleanup(ctrl.updateOvnEipQueue.ShutDown)
	nbClient := newInMemoryOVNNbClient(t)
	ctrl.OVNNbClient = nbClient
	ctrl.OVNNbTables = nbClient
	return ctrl, nbClient
}

func getDnatAfterDeletion(t *testing.T, ctrl *Controller, name string, hasFinalizer bool) {
	t.Helper()

	dnat, err := ctrl.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	if hasFinalizer {
		require.Contains(t, dnat.Finalizers, util.KubeOVNControllerFinalizer)
	} else {
		require.NotContains(t, dnat.Finalizers, util.KubeOVNControllerFinalizer)
	}
}

type frozenDnatLoadBalancerProvider struct {
	table.Provider
	row *ovnnb.LoadBalancer
}

func (p frozenDnatLoadBalancerProvider) Table(prototype model.Model) table.Handle {
	handle := p.Provider.Table(prototype)
	if _, ok := prototype.(*ovnnb.LoadBalancer); ok {
		return frozenDnatLoadBalancerHandle{Handle: handle, row: p.row}
	}
	return handle
}

type frozenDnatLoadBalancerHandle struct {
	table.Handle
	row *ovnnb.LoadBalancer
}

func (h frozenDnatLoadBalancerHandle) Filter(_ context.Context, pred, result any) error {
	if pred.(func(*ovnnb.LoadBalancer) bool)(h.row) {
		rows := result.(*[]ovnnb.LoadBalancer)
		*rows = append(*rows, *h.row)
	}
	return nil
}

func (h frozenDnatLoadBalancerHandle) DeleteFilter(ctx context.Context, method string, pred any) error {
	if pred.(func(*ovnnb.LoadBalancer) bool)(h.row) {
		return h.Delete(ctx, method, h.row)
	}
	return nil
}
