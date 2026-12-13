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

	ctrl, nbClient := newDnatDeletionController(t, dnat, eip)
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Spec.Vpc))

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

	require.ErrorContains(t, ctrl.handleAddOvnDnatRule(dnat.Name), "injected failure after nat status recorded")

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Get(t.Context(), dnat.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, got.Finalizers, util.KubeOVNControllerFinalizer)
	require.Equal(t, dnat.Spec.Vpc, got.Status.Vpc)
	require.Equal(t, eip.Status.V4Ip, got.Status.V4Eip)
	require.Equal(t, dnat.Spec.ExternalPort, got.Status.ExternalPort)
	require.False(t, got.Status.Ready)
}

func TestAddDnatRule_RecordsObjectOwner(t *testing.T) {
	t.Parallel()

	dnat := &kubeovnv1.OvnDnatRule{
		Name: "test-dnat", UID: types.UID("dnat-uid"),
		Spec: kubeovnv1.OvnDnatRuleSpec{Vpc: "test-vpc"},
	}
	ctrl, nbClient := newDnatDeletionController(t, dnat)
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Spec.Vpc))

	require.NoError(t, ctrl.addDnatRule(dnat.Spec.Vpc, dnat.Name, "tcp", string(dnat.UID), map[string]string{"10.0.0.10:2222": "10.0.1.5:22"}))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Equal(t, dnatLoadBalancerExternalIDs(dnat, dnat.Spec.Vpc), lb.ExternalIDs)

	// Reconciliation is idempotent and preserves the same ownership identity.
	require.NoError(t, ctrl.addDnatRule(dnat.Spec.Vpc, dnat.Name, "tcp", string(dnat.UID), map[string]string{"10.0.0.10:2222": "10.0.1.5:22"}))
	lb, err = nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Equal(t, dnatLoadBalancerExternalIDs(dnat, dnat.Spec.Vpc), lb.ExternalIDs)
}

func TestDnatOwnershipRespectsLegacySwitchReferences(t *testing.T) {
	const vpc, name, subnet = "test-vpc", "vpc-test-vpc-tcp-load", "test-subnet"
	const dnatVIP, dnatBackend = "10.0.0.10:2222", "10.0.1.5:22"
	dnat := &kubeovnv1.OvnDnatRule{
		Name: name, UID: "dnat-uid",
		Status: kubeovnv1.OvnDnatRuleStatus{Vpc: vpc, V4Eip: "10.0.0.10", V4Ip: "10.0.1.5", ExternalPort: "2222", InternalPort: "22"},
	}
	for _, tc := range []struct {
		name      string
		backfill  bool
		populated bool
	}{
		{name: "add with live VIP", populated: true},
		{name: "backfill with live VIP", populated: true, backfill: true},
		{name: "add with empty row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, nb := newDnatDeletionController(t, dnat)
			require.NoError(t, nb.CreateLogicalRouter(vpc))
			require.NoError(t, nb.CreateBareLogicalSwitch(subnet))
			require.NoError(t, nb.CreateLoadBalancer(name, "tcp"))
			if tc.populated {
				require.NoError(t, nb.LoadBalancerAddVip(name, dnatVIP, dnatBackend))
			}
			require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers(subnet, ovsdb.MutateOperationInsert, name))

			claim := func() error {
				if tc.backfill {
					return ctrl.ensureDnatLoadBalancerOwner(dnat, vpc)
				}
				return ctrl.addDnatRule(vpc, name, "tcp", string(dnat.UID), map[string]string{dnatVIP: dnatBackend})
			}
			if tc.populated {
				require.ErrorContains(t, claim(), "timed out")
				lb, err := nb.GetLoadBalancer(name, false)
				require.NoError(t, err)
				require.False(t, ovs.LoadBalancerHasOwnerMetadata(lb))
				require.Equal(t, map[string]string{dnatVIP: dnatBackend}, lb.Vips)
				ls, err := nb.GetLogicalSwitch(subnet, false)
				require.NoError(t, err)
				require.Equal(t, []string{lb.UUID}, ls.LoadBalancer)
				require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers(subnet, ovsdb.MutateOperationDelete, name))
			}

			require.NoError(t, claim())
			lb, err := nb.GetLoadBalancer(name, false)
			require.NoError(t, err)
			require.True(t, dnatLoadBalancerOwns(dnat, vpc, lb))
			ls, err := nb.GetLogicalSwitch(subnet, false)
			require.NoError(t, err)
			require.Empty(t, ls.LoadBalancer)
			if !tc.backfill {
				require.Equal(t, "10.0.1.5:22", lb.Vips["10.0.0.10:2222"])
				router, err := nb.GetLogicalRouter(vpc, false)
				require.NoError(t, err)
				require.Equal(t, []string{lb.UUID}, router.LoadBalancer)
			}
		})
	}
}

func TestDnatClaimPreservesUnrecognizedVIPAndBackfillsDualStack(t *testing.T) {
	t.Parallel()

	const vpc, name = "test-vpc", "vpc-test-vpc-tcp-load"
	const serviceVIP, serviceBackend = "10.96.0.10:80", "10.0.0.2:8080"
	dnat := &kubeovnv1.OvnDnatRule{
		Name: name, UID: "dnat-uid",
		Status: kubeovnv1.OvnDnatRuleStatus{
			Vpc: vpc, V4Eip: "10.0.0.10", V6Eip: "fd00::10", V4Ip: "10.0.1.5", V6Ip: "fd00:1::5",
			ExternalPort: "2222", InternalPort: "22", Ready: true,
		},
	}
	ctrl, nb := newDnatDeletionController(t, dnat)
	require.NoError(t, nb.CreateLogicalRouter(vpc))
	require.NoError(t, nb.CreateLoadBalancer(name, "tcp"))
	require.NoError(t, nb.LogicalRouterUpdateLoadBalancers(vpc, ovsdb.MutateOperationInsert, name))
	require.NoError(t, nb.CreateBareLogicalSwitch("legacy-subnet"))
	require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers("legacy-subnet", ovsdb.MutateOperationInsert, name))
	vips := map[string]string{"10.0.0.10:2222": "10.0.1.5:22", "[fd00::10]:2222": "[fd00:1::5]:22"}
	for vip, backend := range vips {
		require.NoError(t, nb.LoadBalancerAddVip(name, vip, backend))
	}
	require.NoError(t, nb.LoadBalancerAddVip(name, serviceVIP, serviceBackend))
	before, err := nb.GetLoadBalancer(name, false)
	require.NoError(t, err)
	require.ErrorContains(t, ctrl.addDnatRule(vpc, name, "tcp", string(dnat.UID), vips), serviceVIP)
	require.ErrorContains(t, ctrl.ensureDnatLoadBalancerOwner(dnat, vpc), serviceVIP)
	unchanged, err := nb.GetLoadBalancer(name, false)
	require.NoError(t, err)
	require.Equal(t, before, unchanged)

	require.NoError(t, nb.LoadBalancerDeleteVip(name, serviceVIP, true))
	require.ErrorContains(t, ctrl.addDnatRule(vpc, name, "udp", string(dnat.UID), vips), "has protocol tcp")
	wrongProtocol := dnat.DeepCopy()
	wrongProtocol.Status.Protocol = "udp"
	require.ErrorContains(t, ctrl.ensureDnatLoadBalancerOwner(wrongProtocol, vpc), "has protocol tcp")
	stillAttached, err := nb.GetLogicalSwitch("legacy-subnet", false)
	require.NoError(t, err)
	require.Equal(t, []string{before.UUID}, stillAttached.LoadBalancer)

	require.NoError(t, ctrl.ensureDnatLoadBalancerOwner(dnat, vpc))
	claimed, err := nb.GetLoadBalancer(name, false)
	require.NoError(t, err)
	require.True(t, dnatLoadBalancerOwns(dnat, vpc, claimed))
	require.Equal(t, vips, claimed.Vips)
	switchRow, err := nb.GetLogicalSwitch("legacy-subnet", false)
	require.NoError(t, err)
	require.Empty(t, switchRow.LoadBalancer)
	router, err := nb.GetLogicalRouter(vpc, false)
	require.NoError(t, err)
	require.Equal(t, []string{claimed.UUID}, router.LoadBalancer)
}

func TestHandleDelOvnDnatRule_PreservesDifferentObjectOwner(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	dnat := &kubeovnv1.OvnDnatRule{
		Name:              "test-dnat",
		UID:               types.UID("current-uid"),
		Finalizers:        []string{util.KubeOVNControllerFinalizer},
		DeletionTimestamp: &now,
		Spec:              kubeovnv1.OvnDnatRuleSpec{Vpc: "test-vpc", Protocol: "tcp"},
		Status: kubeovnv1.OvnDnatRuleStatus{
			Vpc: "test-vpc", Protocol: "tcp", V4Eip: "10.0.0.10", V4Ip: "10.0.1.5",
			ExternalPort: "2222", InternalPort: "22",
		},
	}
	ctrl, nbClient := newDnatDeletionController(t, dnat)
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Status.Vpc))
	require.NoError(t, nbClient.CreateLoadBalancer(dnat.Name, dnat.Spec.Protocol))
	require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, "10.0.0.10:2222", "10.0.1.5:22"))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	otherOwner := dnat.DeepCopy()
	otherOwner.UID = types.UID("other-uid")
	lb.ExternalIDs = dnatLoadBalancerExternalIDs(otherOwner, dnat.Status.Vpc)
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))
	require.NoError(t, nbClient.LogicalRouterUpdateLoadBalancers(dnat.Status.Vpc, ovsdb.MutateOperationInsert, dnat.Name))

	require.NoError(t, ctrl.handleDelOvnDnatRule(dnat.Name))
	got, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Equal(t, lb.UUID, got.UUID)
	require.Equal(t, lb.ExternalIDs, got.ExternalIDs)
	require.Equal(t, map[string]string{"10.0.0.10:2222": "10.0.1.5:22"}, got.Vips)
	router, err := nbClient.GetLogicalRouter(dnat.Status.Vpc, false)
	require.NoError(t, err)
	require.Equal(t, []string{lb.UUID}, router.LoadBalancer)
	getDnatAfterDeletion(t, ctrl, dnat.Name, false)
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
	require.NoError(t, ctrl.addDnatRule(dnat.Status.Vpc, dnat.Name, "tcp", "", map[string]string{net.JoinHostPort(dnat.Status.V4Eip, dnat.Status.ExternalPort): "10.0.1.5:22"}))
	require.NoError(t, ctrl.addDnatRule(dnat.Status.Vpc, dnat.Name, "tcp", "", map[string]string{net.JoinHostPort(dnat.Status.V6Eip, dnat.Status.ExternalPort): "[fd00:1::5]:22"}))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Len(t, lb.Vips, 2)

	const otherLB = "other-dnat"
	require.NoError(t, ctrl.addDnatRule(dnat.Status.Vpc, otherLB, "tcp", "", map[string]string{"10.0.0.11:80": "10.0.1.6:8080"}))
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

func TestDnatForeignLoadBalancer_CreateToDelete(t *testing.T) {
	t.Parallel()

	eip := &kubeovnv1.OvnEip{Name: "test-eip"}
	eip.Status.V4Ip = "10.0.0.10"
	dnat := &kubeovnv1.OvnDnatRule{
		Name: "test-dnat",
		Spec: kubeovnv1.OvnDnatRuleSpec{
			OvnEip: eip.Name, Vpc: "test-vpc", Protocol: "udp", V4Ip: "10.0.1.5",
			ExternalPort: "2222", InternalPort: "22",
		},
	}
	ctrl, nbClient := newDnatDeletionController(t, dnat, eip)
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Spec.Vpc))
	require.NoError(t, nbClient.CreateLoadBalancer(dnat.Name, dnat.Spec.Protocol))
	const unrelatedVIP, unrelatedBackend = "10.0.0.11:80", "10.0.1.6:8080"
	require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, unrelatedVIP, unrelatedBackend))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	lb.ExternalIDs = map[string]string{"vendor": "other"}
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))

	require.ErrorContains(t, ctrl.handleAddOvnDnatRule(dnat.Name), "vendor")
	rule, err := ctrl.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Get(t.Context(), dnat.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, rule.Status.Ready)
	require.Empty(t, rule.Finalizers)

	require.NoError(t, ctrl.handleDelOvnDnatRule(dnat.Name))
	got, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Equal(t, lb.UUID, got.UUID)
	require.Equal(t, lb.ExternalIDs, got.ExternalIDs)
	require.Equal(t, map[string]string{unrelatedVIP: unrelatedBackend}, got.Vips)
	require.NotContains(t, got.Options, "ct_flush")
	router, err := nbClient.GetLogicalRouter(dnat.Spec.Vpc, false)
	require.NoError(t, err)
	require.Empty(t, router.LoadBalancer)
}

func TestHandleDelOvnDnatRule_PreservesForeignLoadBalancerOwnedByAnotherDnat(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	dnat := &kubeovnv1.OvnDnatRule{
		Name:              "test-dnat",
		UID:               types.UID("current-uid"),
		Finalizers:        []string{util.KubeOVNControllerFinalizer},
		DeletionTimestamp: &now,
		Spec:              kubeovnv1.OvnDnatRuleSpec{Vpc: "test-vpc", Protocol: "tcp"},
		Status: kubeovnv1.OvnDnatRuleStatus{
			Vpc: "test-vpc", Protocol: "tcp", V4Eip: "10.0.0.10", V4Ip: "10.0.1.5",
			ExternalPort: "2222", InternalPort: "22",
		},
	}
	ctrl, nbClient := newDnatDeletionController(t, dnat)
	require.NoError(t, nbClient.CreateLogicalRouter(dnat.Status.Vpc))
	require.NoError(t, nbClient.CreateLoadBalancer(dnat.Name, dnat.Spec.Protocol))
	require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, "10.0.0.10:2222", "10.0.1.5:22"))
	lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	otherOwner := dnat.DeepCopy()
	otherOwner.UID = types.UID("other-uid")
	ids := dnatLoadBalancerExternalIDs(otherOwner, dnat.Status.Vpc)
	ids["vendor"] = "external"
	lb.ExternalIDs = ids
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))
	require.NoError(t, nbClient.LogicalRouterUpdateLoadBalancers(dnat.Status.Vpc, ovsdb.MutateOperationInsert, dnat.Name))

	require.NoError(t, ctrl.handleDelOvnDnatRule(dnat.Name))
	got, err := nbClient.GetLoadBalancer(dnat.Name, false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"10.0.0.10:2222": "10.0.1.5:22"}, got.Vips)
	require.Equal(t, ids, got.ExternalIDs)
	getDnatAfterDeletion(t, ctrl, dnat.Name, false)
}

type dnatLoadBalancerOwnershipCase struct {
	name          string
	externalIDs   map[string]string
	missingStatus bool
	detached      bool
	vips          map[string]string
	want          map[string]string
}

func TestHandleDelOvnDnatRule_LoadBalancerOwnership(t *testing.T) {
	t.Parallel()

	for _, tt := range []dnatLoadBalancerOwnershipCase{
		{
			name: "legacy", vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
		},
		{
			name: "legacy with unrelated IDs", externalIDs: map[string]string{"other-key": "other-value"},
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
		},
		{
			name: "legacy empty",
		},
		{
			name: "legacy empty detached", detached: true,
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
			name: "another vendor without applied status", missingStatus: true, externalIDs: map[string]string{"vendor": "other"},
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
			want: map[string]string{"10.0.0.10:2222": "10.0.1.5:22"},
		},
		{
			name: "previously applied on another vendor", externalIDs: map[string]string{"vendor": "other", "metadata": "keep"},
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.5:22", "10.0.0.11:80": "10.0.1.6:8080"},
			want: map[string]string{"10.0.0.11:80": "10.0.1.6:8080"},
		},
		{
			name: "previously applied on another vendor with changed backend", externalIDs: map[string]string{"vendor": "other"},
			vips: map[string]string{"10.0.0.10:2222": "10.0.1.6:22"},
			want: map[string]string{"10.0.0.10:2222": "10.0.1.6:22"},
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
			checkDnatLoadBalancerOwnership(t, tt)
		})
	}
}

func checkDnatLoadBalancerOwnership(t *testing.T, tt dnatLoadBalancerOwnershipCase) {
	t.Helper()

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
	if !tt.detached {
		require.NoError(t, nbClient.LogicalRouterUpdateLoadBalancers(dnat.Spec.Vpc, ovsdb.MutateOperationInsert, dnat.Name))
	}

	require.NoError(t, ctrl.handleDelOvnDnatRule(dnat.Name))

	got, err := nbClient.GetLoadBalancer(dnat.Name, true)
	require.NoError(t, err)
	router, err := nbClient.GetLogicalRouter(dnat.Spec.Vpc, false)
	require.NoError(t, err)
	switch {
	case tt.detached:
		require.NotNil(t, got)
		require.Equal(t, lb.UUID, got.UUID)
		require.Empty(t, got.Vips)
		require.Empty(t, router.LoadBalancer)
	case tt.want == nil:
		require.Nil(t, got)
		require.Empty(t, router.LoadBalancer)
	default:
		require.NotNil(t, got)
		require.Equal(t, lb.ExternalIDs, got.ExternalIDs)
		require.Equal(t, tt.want, got.Vips)
		require.Equal(t, []string{lb.UUID}, router.LoadBalancer)
	}
	getDnatAfterDeletion(t, ctrl, dnat.Name, false)
}

func TestDnatDelete_RouterAttachment(t *testing.T) {
	t.Parallel()

	for _, handler := range []struct {
		name string
		run  func(*Controller, string) error
	}{
		{name: "delete", run: (*Controller).handleDelOvnDnatRule},
		{name: "update", run: (*Controller).handleUpdateOvnDnatRule},
	} {
		for _, tt := range []struct {
			name              string
			initiallyAttached bool
		}{
			{name: "stale monitor"},
			{name: "concurrent detach", initiallyAttached: true},
		} {
			t.Run(handler.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				dnat := &kubeovnv1.OvnDnatRule{
					Name:              "test-dnat",
					Finalizers:        []string{util.KubeOVNControllerFinalizer},
					DeletionTimestamp: new(metav1.Now()),
					Status:            kubeovnv1.OvnDnatRuleStatus{Vpc: "test-vpc", Protocol: "tcp"},
				}
				ctrl, nbClient := newDnatDeletionController(t, dnat)
				vpc := dnat.Status.Vpc
				require.NoError(t, nbClient.CreateLogicalRouter(vpc))
				require.NoError(t, nbClient.CreateLoadBalancer(dnat.Name, dnat.Status.Protocol))
				const vip = "10.0.0.10:2222"
				require.NoError(t, nbClient.LoadBalancerAddVip(dnat.Name, vip, "10.0.1.5:22"))
				require.NoError(t, nbClient.LoadBalancerDeleteVip(dnat.Name, vip, true))
				lb, err := nbClient.GetLoadBalancer(dnat.Name, false)
				require.NoError(t, err)
				lb.ExternalIDs = nil
				require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))
				updateAttachment := func(mutation ovsdb.Mutator) {
					require.NoError(t, nbClient.LogicalRouterUpdateLoadBalancers(vpc, mutation, dnat.Name))
				}
				if tt.initiallyAttached {
					updateAttachment(ovsdb.MutateOperationInsert)
				}
				snapshot, err := nbClient.GetLogicalRouter(vpc, false)
				require.NoError(t, err)
				provider := dnatRouterAttachmentProvider{Provider: nbClient, snapshot: snapshot}
				if tt.initiallyAttached {
					require.Contains(t, snapshot.LoadBalancer, lb.UUID)
					provider.beforeCleanup = func() { updateAttachment(ovsdb.MutateOperationDelete) }
				} else {
					require.Empty(t, snapshot.LoadBalancer)
					updateAttachment(ovsdb.MutateOperationInsert)
				}
				ctrl.OVNNbTables = provider

				var timedOut *ovsdb.TimedOut
				require.ErrorAs(t, handler.run(ctrl, dnat.Name), &timedOut)
				getDnatAfterDeletion(t, ctrl, dnat.Name, true)
				got, err := nbClient.GetLoadBalancer(dnat.Name, false)
				require.NoError(t, err)
				require.Equal(t, lb.UUID, got.UUID)

				ctrl.OVNNbTables = nbClient
				require.NoError(t, handler.run(ctrl, dnat.Name))
				getDnatAfterDeletion(t, ctrl, dnat.Name, false)
				got, err = nbClient.GetLoadBalancer(dnat.Name, true)
				require.NoError(t, err)
				if tt.initiallyAttached {
					require.NotNil(t, got)
					require.Equal(t, lb.UUID, got.UUID)
				} else {
					require.Nil(t, got)
				}
				router, err := nbClient.GetLogicalRouter(vpc, false)
				require.NoError(t, err)
				require.Empty(t, router.LoadBalancer)
			})
		}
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
	require.NoError(t, ctrl.addDnatRule(dnat.Status.Vpc, dnat.Name, "tcp", "", map[string]string{net.JoinHostPort(dnat.Status.V4Eip, dnat.Status.ExternalPort): "10.0.1.5:22"}))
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

type dnatRouterAttachmentProvider struct {
	table.Provider
	snapshot      *ovnnb.LogicalRouter
	beforeCleanup func()
}

func (p dnatRouterAttachmentProvider) Table(prototype model.Model) table.Handle {
	handle := p.Provider.Table(prototype)
	switch prototype.(type) {
	case *ovnnb.LogicalRouter:
		return frozenDnatRouterHandle{Handle: handle, snapshot: p.snapshot}
	case *ovnnb.LoadBalancer:
		return dnatCleanupHandle{Handle: handle, beforeCleanup: p.beforeCleanup}
	default:
		return handle
	}
}

type frozenDnatRouterHandle struct {
	table.Handle
	snapshot *ovnnb.LogicalRouter
}

func (h frozenDnatRouterHandle) Filter(_ context.Context, pred, result any) error {
	if pred.(func(*ovnnb.LogicalRouter) bool)(h.snapshot) {
		rows := result.(*[]ovnnb.LogicalRouter)
		*rows = append(*rows, *h.snapshot)
	}
	return nil
}

type dnatCleanupHandle struct {
	table.Handle
	beforeCleanup func()
}

func (h dnatCleanupHandle) Transact(ctx context.Context, method string, operations ...ovsdb.Operation) error {
	if h.beforeCleanup != nil {
		h.beforeCleanup()
	}
	return h.Handle.Transact(ctx, method, operations...)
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
