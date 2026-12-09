package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	"github.com/kubeovn/kube-ovn/pkg/internal"
	ovnipam "github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestSubnetRuntimeHelpersHonorCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	controller := &Controller{}
	subnet := &kubeovnv1.Subnet{Name: "subnet-a"}

	_, err := controller.prepareOvnSubnet(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.finishOvnSubnetReconcile(ctx, subnet, nil)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.handleDeleteLogicalSwitchWithContext(ctx, subnet.Name)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.recordSubnetGatewayMACWithContext(ctx, subnet, "router-port")
	require.ErrorIs(t, err, context.Canceled)
	err = controller.patchSubnetStatusWithContext(ctx, subnet, "Canceled", "")
	require.ErrorIs(t, err, context.Canceled)
	_, err = controller.calcSubnetStatusIPWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.deleteSubnetHealthCheckVipWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	_, err = controller.acquireMcastQuerierIPWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.updateVlanStatusForSubnetDeletionWithContext(ctx, nil, subnet.Name)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.reconcileVlanWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.releaseU2OIPWithContext(ctx, subnet, "u2o")
	require.ErrorIs(t, err, context.Canceled)
	_, err = controller.releaseMcastQuerierIPWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.checkSubnetConflictWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	err = controller.reconcileOvnDefaultVpcRouteWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	fenceErr := errors.New("subnet fence lost")
	fenced := &Controller{subnetRuntimeFence: func(context.Context) error { return fenceErr }}
	err = fenced.reconcileOvnDefaultVpcRouteWithContext(context.Background(), subnet)
	require.ErrorIs(t, err, fenceErr)
}

func TestSubnetPolicyRouteWritersStopWhenRuntimeFenceIsLost(t *testing.T) {
	fenceErr := errors.New("subnet writer fence lost")
	controller := &Controller{subnetRuntimeFence: func(context.Context) error { return fenceErr }}
	require.ErrorIs(t, controller.updatePolicyRouteForCentralizedSubnet("subnet-a", "10.0.0.0/24", nil, nil), fenceErr)
	require.ErrorIs(t, controller.deletePolicyRouteByGatewayType(&kubeovnv1.Subnet{Name: "subnet-a"}, kubeovnv1.GWCentralizedType, false), fenceErr)
}

func TestSubnetRuntimeWritersReplaceDirectStatusAndFinalizerPatches(t *testing.T) {
	var statusCalls, gatewayCalls, finalizerCalls int
	controller := &Controller{}
	err := controller.SetSubnetRuntimeWriters(
		func(_ context.Context, subnet *kubeovnv1.Subnet) error {
			statusCalls++
			subnet.Status.GatewayMAC = "00:11:22:33:44:55"
			return nil
		},
		func(_ context.Context, _ *kubeovnv1.Subnet) error { return nil },
		func(_ context.Context, _ *kubeovnv1.Subnet, _ string) error {
			gatewayCalls++
			return nil
		},
		func(_ context.Context, subnet *kubeovnv1.Subnet, remove bool) (*kubeovnv1.Subnet, error) {
			finalizerCalls++
			updated := subnet.DeepCopy()
			if remove {
				updated.Finalizers = nil
			} else {
				updated.Finalizers = []string{util.KubeOVNControllerFinalizer}
			}
			return updated, nil
		},
		func(_ context.Context, _ *kubeovnv1.Subnet, _ SubnetRuntimeDomainOperation, apply func(context.Context) error) error {
			return apply(t.Context())
		},
		func(_ context.Context, _ *kubeovnv1.Subnet, _ SubnetRuntimeDomainOperation, apply func(context.Context) error) error {
			return apply(t.Context())
		},
	)
	require.NoError(t, err)
	require.Error(t, controller.SetSubnetRuntimeWriters(nil, nil, nil, nil, nil, nil))

	active := &kubeovnv1.Subnet{Name: "subnet-a"}
	require.NoError(t, controller.patchSubnetStatusWithContext(t.Context(), active, "SetNonOvnSubnetSuccess", ""))
	require.Equal(t, 1, statusCalls)

	terminating := active.DeepCopy()
	deletionTimestamp := metav1.Now()
	terminating.DeletionTimestamp = &deletionTimestamp
	terminating.Finalizers = []string{util.KubeOVNControllerFinalizer}
	updated, removed, err := controller.handleSubnetFinalizerWithContext(t.Context(), terminating)
	require.NoError(t, err)
	require.True(t, removed)
	require.Empty(t, updated.Finalizers)
	require.Equal(t, 1, finalizerCalls)

	require.NoError(t, controller.patchSubnetGatewayMACWithContext(t.Context(), active, "00:11:22:33:44:55"))
	require.Equal(t, 1, gatewayCalls)
}

func TestSubnetRuntimeOVNMutationWriterOverridesGenericDomainWriter(t *testing.T) {
	controller := &Controller{}
	var genericCalls, mutationCalls int
	require.NoError(t, controller.SetSubnetRuntimePhaseWriter(func(_ context.Context, _ *kubeovnv1.Subnet, _ SubnetRuntimeDomainOperation, _ SubnetRuntimePhase, apply func(context.Context) error) error {
		return apply(t.Context())
	}))
	require.NoError(t, controller.SetSubnetRuntimeOVNMutationWriter(func(_ context.Context, subnet *kubeovnv1.Subnet, operation SubnetRuntimeOVNMutationOperation, apply func(context.Context) error) error {
		require.Equal(t, "subnet-a", subnet.Name)
		require.Equal(t, SubnetRuntimeOVNAllocateMutationOperation, operation)
		mutationCalls++
		return apply(t.Context())
	}))
	require.Error(t, controller.SetSubnetRuntimeOVNMutationWriter(func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeOVNMutationOperation, func(context.Context) error) error {
		return nil
	}))
	applyCalls := 0
	require.NoError(t, controller.runSubnetRuntimeDomainWriters(t.Context(), &kubeovnv1.Subnet{Name: "subnet-a"}, func(context.Context) error {
		applyCalls++
		return nil
	}))
	controller.subnetRuntimeOVNWriter = func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeDomainOperation, func(context.Context) error) error {
		genericCalls++
		return nil
	}
	require.NoError(t, controller.runSubnetRuntimeDomainWriters(t.Context(), &kubeovnv1.Subnet{Name: "subnet-a"}, func(context.Context) error {
		applyCalls++
		return nil
	}))
	require.Equal(t, 2, mutationCalls)
	require.Zero(t, genericCalls)
	require.Equal(t, 2, applyCalls)
}

func TestSubnetRuntimeDomainWritersRejectOVNMutationWithoutPhaseWriter(t *testing.T) {
	controller := &Controller{}
	require.NoError(t, controller.SetSubnetRuntimeOVNMutationWriter(func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeOVNMutationOperation, func(context.Context) error) error {
		return nil
	}))

	err := controller.runSubnetRuntimeDomainWriters(t.Context(), &kubeovnv1.Subnet{Name: "subnet-a"}, func(context.Context) error {
		return nil
	})
	require.EqualError(t, err, "subnet runtime OVN mutation writer requires a phase writer")
}

func TestSubnetRuntimePhaseRejectsOVNMutationWithoutPhaseWriter(t *testing.T) {
	controller := &Controller{}
	require.NoError(t, controller.SetSubnetRuntimeOVNMutationWriter(func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeOVNMutationOperation, func(context.Context) error) error {
		return nil
	}))

	err := controller.runSubnetRuntimePhase(t.Context(), &kubeovnv1.Subnet{Name: "subnet-a"}, SubnetRuntimeOVNPreparePhase, func(context.Context) error {
		return nil
	})
	require.EqualError(t, err, "subnet runtime OVN mutation writer requires a phase writer")
}

func TestSubnetRuntimePhaseWriterCarriesPhaseAndOperation(t *testing.T) {
	controller := &Controller{}
	var gotPhase SubnetRuntimePhase
	var gotOperation SubnetRuntimeDomainOperation
	applyCalls := 0
	require.NoError(t, controller.SetSubnetRuntimePhaseWriter(func(_ context.Context, subnet *kubeovnv1.Subnet, operation SubnetRuntimeDomainOperation, phase SubnetRuntimePhase, apply func(context.Context) error) error {
		require.Equal(t, "subnet-a", subnet.Name)
		gotOperation = operation
		gotPhase = phase
		return apply(t.Context())
	}))
	require.Error(t, controller.SetSubnetRuntimePhaseWriter(func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeDomainOperation, SubnetRuntimePhase, func(context.Context) error) error {
		return nil
	}))

	subnet := &kubeovnv1.Subnet{Name: "subnet-a"}
	require.NoError(t, controller.runSubnetRuntimePhase(t.Context(), subnet, SubnetRuntimeOVNPreparePhase, func(context.Context) error {
		applyCalls++
		return nil
	}))
	require.Equal(t, SubnetRuntimeOVNAllocateOperation, gotOperation)
	require.Equal(t, SubnetRuntimeOVNPreparePhase, gotPhase)
	require.Equal(t, 1, applyCalls)

	deletionTimestamp := metav1.Now()
	subnet.DeletionTimestamp = &deletionTimestamp
	require.NoError(t, controller.runSubnetRuntimePhase(t.Context(), subnet, SubnetRuntimeDeleteFinalizerPhase, func(context.Context) error {
		applyCalls++
		return nil
	}))
	require.Equal(t, SubnetRuntimeOVNCleanupOperation, gotOperation)
	require.Equal(t, SubnetRuntimeDeleteFinalizerPhase, gotPhase)
	require.Equal(t, 2, applyCalls)
}

func TestSubnetRuntimePhaseRoutesOVNMutationWriter(t *testing.T) {
	tests := []struct {
		name          string
		phase         SubnetRuntimePhase
		deleting      bool
		wantMutation  bool
		wantOperation SubnetRuntimeOVNMutationOperation
	}{
		{
			name:         "validation does not use OVN mutation",
			phase:        SubnetRuntimeValidationPhase,
			wantMutation: false,
		},
		{
			name:         "IPAM does not use OVN mutation",
			phase:        SubnetRuntimeIPAMPhase,
			wantMutation: false,
		},
		{
			name:         "finalizer does not use OVN mutation",
			phase:        SubnetRuntimeFinalizerPhase,
			wantMutation: false,
		},
		{
			name:         "non OVN status does not use OVN mutation",
			phase:        SubnetRuntimeNonOVNStatusPhase,
			wantMutation: false,
		},
		{
			name:          "OVN prepare uses allocation mutation",
			phase:         SubnetRuntimeOVNPreparePhase,
			wantMutation:  true,
			wantOperation: SubnetRuntimeOVNAllocateMutationOperation,
		},
		{
			name:          "OVN finish uses a distinct mutation",
			phase:         SubnetRuntimeOVNFinishPhase,
			wantMutation:  true,
			wantOperation: SubnetRuntimeOVNFinishMutationOperation,
		},
		{
			name:          "delete cleanup uses cleanup mutation",
			phase:         SubnetRuntimeDeleteCleanupPhase,
			deleting:      true,
			wantMutation:  true,
			wantOperation: SubnetRuntimeOVNCleanupMutationOperation,
		},
		{
			name:         "delete finalizer does not use OVN mutation",
			phase:        SubnetRuntimeDeleteFinalizerPhase,
			deleting:     true,
			wantMutation: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			controller := &Controller{}
			var mutationCalls, phaseCalls, applyCalls int
			var gotMutation SubnetRuntimeOVNMutationOperation
			var gotPhase SubnetRuntimePhase
			require.NoError(t, controller.SetSubnetRuntimePhaseWriter(func(_ context.Context, _ *kubeovnv1.Subnet, _ SubnetRuntimeDomainOperation, phase SubnetRuntimePhase, apply func(context.Context) error) error {
				phaseCalls++
				gotPhase = phase
				return apply(t.Context())
			}))
			require.NoError(t, controller.SetSubnetRuntimeOVNMutationWriter(func(_ context.Context, _ *kubeovnv1.Subnet, operation SubnetRuntimeOVNMutationOperation, apply func(context.Context) error) error {
				mutationCalls++
				gotMutation = operation
				return apply(t.Context())
			}))

			subnet := &kubeovnv1.Subnet{Name: "subnet-a"}
			if test.deleting {
				deletionTimestamp := metav1.Now()
				subnet.DeletionTimestamp = &deletionTimestamp
			}
			require.NoError(t, controller.runSubnetRuntimePhase(t.Context(), subnet, test.phase, func(context.Context) error {
				applyCalls++
				return nil
			}))

			require.Equal(t, 1, phaseCalls)
			if test.wantMutation {
				require.Equal(t, 1, mutationCalls)
			} else {
				require.Zero(t, mutationCalls)
			}
			if test.wantMutation {
				require.Equal(t, test.wantOperation, gotMutation)
			}
			require.Equal(t, test.phase, gotPhase)
			require.Equal(t, 1, applyCalls)
		})
	}
}

func TestSubnetRuntimePhaseOVNMutationWriterStopsBeforePhase(t *testing.T) {
	controller := &Controller{}
	multiplexErr := errors.New("OVN mutation rejected")
	phaseCalls := 0
	applyCalls := 0
	require.NoError(t, controller.SetSubnetRuntimePhaseWriter(func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeDomainOperation, SubnetRuntimePhase, func(context.Context) error) error {
		phaseCalls++
		return nil
	}))
	require.NoError(t, controller.SetSubnetRuntimeOVNMutationWriter(func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeOVNMutationOperation, func(context.Context) error) error {
		return multiplexErr
	}))

	err := controller.runSubnetRuntimePhase(t.Context(), &kubeovnv1.Subnet{Name: "subnet-a"}, SubnetRuntimeOVNPreparePhase, func(context.Context) error {
		applyCalls++
		return nil
	})
	require.ErrorIs(t, err, multiplexErr)
	require.Zero(t, phaseCalls)
	require.Zero(t, applyCalls)
}

func TestSubnetRuntimeOVNMutationIntentUsesPatchPortRows(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name:       "subnet-a",
		Generation: 3,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:       util.DefaultVpc,
			CIDRBlock: "10.0.0.0/24,fd00::/64",
			Gateway:   "10.0.0.1,fd00::1",
		},
	}
	vpc := &kubeovnv1.Vpc{Name: util.DefaultVpc, Status: kubeovnv1.VpcStatus{Default: true, Standby: true, Router: "ovn-cluster"}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Vpcs: []*kubeovnv1.Vpc{vpc}, Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)

	intent, err := fc.fakeController.SubnetRuntimeOVNMutationIntent(t.Context(), subnet)
	require.NoError(t, err)
	require.Equal(t, "subnet-a", intent.LogicalSwitchName)
	require.Equal(t, "ovn-cluster", intent.LogicalRouterName)
	require.Equal(t, "ovn-cluster-subnet-a", intent.LogicalRouterPortName)
	require.Equal(t, "subnet-a-ovn-cluster", intent.LogicalSwitchPortName)
	require.Equal(t, []string{"10.0.0.1/24", "fd00::1/64"}, intent.LogicalRouterNetworks)
	require.True(t, intent.RequirePatchPorts)

	subnet.Spec.U2OInterconnection = true
	subnet.Spec.Vlan = "vlan-a"
	subnet.Status.U2OInterconnectionIP = ""
	subnet.Status.U2OInterconnectionMAC = ""
	pendingIntent, err := fc.fakeController.SubnetRuntimeOVNMutationIntent(t.Context(), subnet)
	require.NoError(t, err)
	require.True(t, pendingIntent.RequirePatchPorts)
	require.Empty(t, pendingIntent.LogicalRouterNetworks)
	require.Empty(t, pendingIntent.GatewayMAC)

	subnet.Spec.U2OInterconnection = false
	subnet.Spec.Vlan = "vlan-a"
	plainIntent, err := fc.fakeController.SubnetRuntimeOVNMutationIntent(t.Context(), subnet)
	require.NoError(t, err)
	require.False(t, plainIntent.RequirePatchPorts)
	require.Empty(t, plainIntent.LogicalRouterName)
	require.Empty(t, plainIntent.LogicalRouterPortName)
	require.Empty(t, plainIntent.LogicalSwitchPortName)
	require.Empty(t, plainIntent.LogicalRouterNetworks)
}

func TestSubnetRuntimeIPAMMutationWriterIsExplicitAndSingleInstall(t *testing.T) {
	controller := &Controller{}
	var calls int
	writer := func(ctx context.Context, _ *kubeovnv1.Subnet, _ SubnetRuntimeIPAMMutationOperation, apply func(context.Context) error) error {
		calls++
		return apply(ctx)
	}
	require.NoError(t, controller.SetSubnetRuntimeIPAMMutationWriter(writer))
	require.Error(t, controller.SetSubnetRuntimeIPAMMutationWriter(writer))
	require.NoError(t, controller.runSubnetRuntimeIPAMMutation(t.Context(), &kubeovnv1.Subnet{}, SubnetRuntimeIPAMRegisterOperation, func(context.Context) error {
		return nil
	}))
	require.Equal(t, 1, calls)
}

func TestEnqueueDeleteSubnetRuntimeWriterOwnership(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mode   string
		queued int
	}{
		{name: "legacy mode", mode: ControllerRuntimeModeDisabled, queued: 1},
		{name: "runtime writer mode", mode: ControllerRuntimeModeSubnetWriter, queued: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			controller := &Controller{
				config:            &Configuration{ControllerRuntimeMode: tc.mode},
				deleteSubnetQueue: newTypedRateLimitingQueue[*kubeovnv1.Subnet]("DeleteSubnetTest", nil),
			}
			t.Cleanup(controller.deleteSubnetQueue.ShutDown)

			controller.enqueueDeleteSubnet(&kubeovnv1.Subnet{Name: "subnet-a"})
			require.Equal(t, tc.queued, controller.deleteSubnetQueue.Len())
		})
	}
}

func TestReconcileSubnetRuntimeInvalidatesPolicySelectorCache(t *testing.T) {
	t.Parallel()

	controller := &Controller{}
	before := controller.policySelectorCacheGeneration()
	err := controller.ReconcileSubnetRuntime(t.Context(), nil)
	require.Error(t, err)
	require.Equal(t, before+1, controller.policySelectorCacheGeneration())
}

func TestEnqueueDeleteSubnetRuntimeWriterLeavesNativeDeleteWatchOwnership(t *testing.T) {
	t.Parallel()

	controller := &Controller{
		config:              &Configuration{ControllerRuntimeMode: ControllerRuntimeModeSubnetWriter},
		subnetRuntimeEvents: newSubnetRuntimeEventFanout(),
	}
	controller.enqueueDeleteSubnet(&kubeovnv1.Subnet{Name: "subnet-a"})
	require.Contains(t, controller.subnetRuntimeEvents.pending, "subnet-a")
	require.Len(t, controller.subnetRuntimeEvents.deletePending["subnet-a"], 1)
	require.Equal(t, "subnet-a", controller.subnetRuntimeEvents.deletePending["subnet-a"][0].Name)
}

func TestEnqueueAddSubnetRuntimeWriterLeavesNativeCreateWatchOwnership(t *testing.T) {
	t.Parallel()

	controller := &Controller{
		config:              &Configuration{ControllerRuntimeMode: ControllerRuntimeModeSubnetWriter},
		subnetRuntimeEvents: newSubnetRuntimeEventFanout(),
	}
	controller.enqueueAddSubnet(&kubeovnv1.Subnet{Name: "subnet-a"})
	require.Empty(t, controller.subnetRuntimeEvents.pending)
}

func TestEnqueueUpdateSubnetRuntimeWriterFansOutStatusOnlyReadyEvent(t *testing.T) {
	t.Parallel()

	deletionTimestamp := metav1.Now()
	controller := &Controller{
		config:              &Configuration{ControllerRuntimeMode: ControllerRuntimeModeSubnetWriter},
		subnetRuntimeEvents: newSubnetRuntimeEventFanout(),
	}
	oldSubnet := &kubeovnv1.Subnet{
		Name:              "subnet-a",
		Generation:        2,
		DeletionTimestamp: &deletionTimestamp,
		Status:            kubeovnv1.SubnetStatus{V4UsingIPs: internal.NewBigInt(1)},
	}
	statusOnly := oldSubnet.DeepCopy()
	statusOnly.Status.V4UsingIPs = internal.NewBigInt(0)
	controller.enqueueUpdateSubnet(oldSubnet, statusOnly)
	require.Contains(t, controller.subnetRuntimeEvents.pending, oldSubnet.Name)

	clear(controller.subnetRuntimeEvents.pending)
	active := statusOnly.DeepCopy()
	active.DeletionTimestamp = nil
	controller.enqueueUpdateSubnet(active, statusOnly)
	require.Empty(t, controller.subnetRuntimeEvents.pending)

	clear(controller.subnetRuntimeEvents.pending)
	generationUpdate := statusOnly.DeepCopy()
	generationUpdate.Generation++
	controller.enqueueUpdateSubnet(statusOnly, generationUpdate)
	require.Empty(t, controller.subnetRuntimeEvents.pending)

	clear(controller.subnetRuntimeEvents.pending)
	finalizerUpdate := statusOnly.DeepCopy()
	finalizerUpdate.Finalizers = []string{"example.com/finalizer"}
	controller.enqueueUpdateSubnet(statusOnly, finalizerUpdate)
	require.Empty(t, controller.subnetRuntimeEvents.pending)
}

func TestAcquireU2OIPWithContextPreservesExistingAndOtherNICAllocations(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		existing bool
	}{
		{name: "new allocation is compensated", existing: false},
		{name: "existing allocation is retained", existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const (
				subnetName = "subnet-a"
				podName    = "u2o"
				nicName    = "vpc-subnet-a"
				otherNIC   = "other-nic"
			)
			controller := &Controller{ipam: ovnipam.NewIPAM()}
			require.NoError(t, controller.ipam.AddOrUpdateSubnet(subnetName, "10.0.0.0/24", "10.0.0.1", nil))
			if tc.existing {
				_, _, _, err := controller.ipam.GetStaticAddress(podName, nicName, "10.0.0.2", nil, subnetName, true)
				require.NoError(t, err)
			}
			_, _, _, err := controller.ipam.GetStaticAddress(podName, otherNIC, "10.0.0.3", nil, subnetName, true)
			require.NoError(t, err)

			fenceErr := errors.New("subnet fence lost")
			checks := 0
			controller.subnetRuntimeFence = func(context.Context) error {
				checks++
				if checks >= 2 {
					return fenceErr
				}
				return nil
			}
			subnet := &kubeovnv1.Subnet{
				Name: subnetName,
				Spec: kubeovnv1.SubnetSpec{
					Protocol:             kubeovnv1.ProtocolIPv4,
					U2OInterconnectionIP: "10.0.0.2",
					U2OInterconnection:   true,
				},
			}
			_, _, _, err = controller.acquireU2OIPWithContext(context.Background(), subnet, podName, nicName)
			require.ErrorIs(t, err, fenceErr)

			_, _, _, targetFound := controller.ipam.GetPodAddressByNic(podName, nicName, subnetName)
			require.Equal(t, tc.existing, targetFound)
			_, _, _, otherFound := controller.ipam.GetPodAddressByNic(podName, otherNIC, subnetName)
			require.True(t, otherFound)
		})
	}
}

func TestReleaseU2OIPWithContextOnlyReleasesU2ONIC(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	controller := fakeController.fakeController
	const (
		subnetName = "subnet-a"
		podName    = "u2o-interconnection.vpc.subnet-a"
		nicName    = "vpc-subnet-a"
		otherNIC   = "other-nic"
	)
	require.NoError(t, controller.ipam.AddOrUpdateSubnet(subnetName, "10.0.0.0/24", "10.0.0.1", nil))
	_, _, _, err := controller.ipam.GetStaticAddress(podName, nicName, "10.0.0.2", nil, subnetName, true)
	require.NoError(t, err)
	_, _, _, err = controller.ipam.GetStaticAddress(podName, otherNIC, "10.0.0.3", nil, subnetName, true)
	require.NoError(t, err)

	subnet := &kubeovnv1.Subnet{
		Name:   subnetName,
		Spec:   kubeovnv1.SubnetSpec{Vpc: "vpc"},
		Status: kubeovnv1.SubnetStatus{U2OInterconnectionIP: "10.0.0.2"},
	}
	err = controller.releaseU2OIPWithContext(t.Context(), subnet, "u2o-interconnection.vpc.subnet-a")
	require.NoError(t, err)

	_, _, _, targetFound := controller.ipam.GetPodAddressByNic(podName, nicName, subnetName)
	require.False(t, targetFound)
	_, _, _, otherFound := controller.ipam.GetPodAddressByNic(podName, otherNIC, subnetName)
	require.True(t, otherFound)
}

func TestAcquireSubnetRuntimeIPAddressExcludesNodeAddresses(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "subnet-a", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, CIDRBlock: "10.0.0.0/24"},
	}
	node := &corev1.Node{
		Name: "node-a", Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.2"}}},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, Nodes: []*corev1.Node{node}})
	require.NoError(t, err)
	controller := fake.fakeController
	controller.config.ClusterRouter = subnet.Spec.Vpc
	controller.subnetRuntimeIPAMAddressWriter = func(_ context.Context, _ *kubeovnv1.Subnet, request SubnetRuntimeIPAMAddressRequest) (SubnetRuntimeIPAMAddressResult, error) {
		require.Equal(t, []string{"10.0.0.2"}, request.SkippedAddrs)
		return SubnetRuntimeIPAMAddressResult{V4: "10.0.0.3"}, nil
	}
	address, _, _, err := controller.acquireIPAddressWithContext(t.Context(), subnet, subnet.Name, "querier", "querier")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.3", address)
}

func TestAcquireMcastQuerierCompensatesReplacementOnIPCRFailure(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "subnet-a", UID: "subnet-uid", Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, Protocol: kubeovnv1.ProtocolIPv4, CIDRBlock: "10.0.0.0/24"},
	}
	node := &corev1.Node{
		Name: "node-a", Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.2"}}},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, Nodes: []*corev1.Node{node}})
	require.NoError(t, err)
	controller := fake.fakeController
	controller.config.ClusterRouter = subnet.Spec.Vpc
	querier := fmt.Sprintf(util.McastQuerierName, subnet.Name)
	require.NoError(t, controller.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, "10.0.0.1", nil))
	_, _, _, err = controller.ipam.GetStaticAddress(querier, querier, "10.0.0.2", nil, subnet.Name, true)
	require.NoError(t, err)
	controller.subnetRuntimeIPAMAddressWriter = func(_ context.Context, _ *kubeovnv1.Subnet, request SubnetRuntimeIPAMAddressRequest) (SubnetRuntimeIPAMAddressResult, error) {
		if request.Operation == SubnetRuntimeIPAMReleaseAddressOperation {
			controller.ipam.ReleaseAddressByNic(querier, querier, subnet.Name)
			return SubnetRuntimeIPAMAddressResult{}, nil
		}
		if _, _, _, found := controller.ipam.GetPodAddressByNic(querier, querier, subnet.Name); found {
			return SubnetRuntimeIPAMAddressResult{}, ovnipam.ErrConflict
		}
		ipv4, ipv6, mac, err := controller.ipam.GetStaticAddress(querier, querier, "10.0.0.3", nil, subnet.Name, true)
		return SubnetRuntimeIPAMAddressResult{V4: ipv4, V6: ipv6, MAC: mac}, err
	}
	createErr := k8serrors.NewForbidden(kubeovnv1.Resource("ips"), querier, errors.New("IP creation denied"))
	api, ok := controller.config.KubeOvnClient.(*kubeovnfake.Clientset)
	require.True(t, ok)
	api.PrependReactor("create", "ips", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, createErr
	})
	changed, err := controller.acquireMcastQuerierIPWithContext(t.Context(), subnet)
	require.ErrorIs(t, err, createErr)
	require.False(t, changed)
	_, _, _, found := controller.ipam.GetPodAddressByNic(querier, querier, subnet.Name)
	require.False(t, found, "retain neither the rejected candidate nor the unpublished replacement")
}

func TestTerminatingSubnetUsageExcludesOwnedU2OIPWithoutStatus(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "subnet-a", UID: "subnet-uid", DeletionTimestamp: new(metav1.Now()),
		Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, CIDRBlock: "10.0.0.0/24", Protocol: kubeovnv1.ProtocolIPv4},
	}
	name := fmt.Sprintf(util.U2OInterconnName, subnet.Spec.Vpc, subnet.Name)
	owned := &kubeovnv1.IP{
		Name: name, OwnerReferences: []metav1.OwnerReference{{Kind: util.KindSubnet, Name: subnet.Name, UID: subnet.UID}},
		Spec: kubeovnv1.IPSpec{PodName: name, Subnet: subnet.Name, V4IPAddress: "10.0.0.2"},
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, IPs: []*kubeovnv1.IP{owned}})
	require.NoError(t, err)
	controller := fake.fakeController
	projected, err := controller.projectTerminatingSubnetUsage(subnet)
	require.NoError(t, err)
	require.True(t, readyToRemoveFinalizer(projected))

	foreign := owned.DeepCopy()
	foreign.OwnerReferences[0].UID = "different-subnet"
	require.NoError(t, controller.ipIndexer.Update(foreign))
	projected, err = controller.projectTerminatingSubnetUsage(subnet)
	require.NoError(t, err)
	require.False(t, readyToRemoveFinalizer(projected))
}

func TestRecoverTerminatingSubnetSkipsAllocation(t *testing.T) {
	t.Parallel()

	fake := newFakeController(t)
	controller := fake.fakeController
	controller.subnetRuntimeIPAMMutationWriter = func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeIPAMMutationOperation, func(context.Context) error) error {
		t.Fatal("terminating recovery must not register or allocate a subnet")
		return nil
	}
	subnet := &kubeovnv1.Subnet{
		Name: "terminating-subnet", DeletionTimestamp: new(metav1.Now()),
		Status: kubeovnv1.SubnetStatus{U2OInterconnectionIP: "10.0.0.2"},
	}
	require.NoError(t, controller.RecoverSubnetRuntime(t.Context(), subnet))
}

func TestValidateSubnetRuntimeDeleteTarget(t *testing.T) {
	t.Parallel()

	deleting := metav1.Now()
	snapshot := &kubeovnv1.Subnet{Name: "subnet-a", UID: "uid-a", Generation: 2, DeletionTimestamp: &deleting}
	tests := []struct {
		name string
		live *kubeovnv1.Subnet
		want bool
	}{
		{
			name: "same identity",
			live: snapshot.DeepCopy(),
			want: true,
		},
		{
			name: "replacement uid",
			live: &kubeovnv1.Subnet{Name: snapshot.Name, UID: "uid-b", Generation: snapshot.Generation},
		},
		{
			name: "updated generation",
			live: &kubeovnv1.Subnet{Name: snapshot.Name, UID: snapshot.UID, Generation: 3},
		},
		{
			name: "replacement is not terminating",
			live: &kubeovnv1.Subnet{Name: snapshot.Name, UID: snapshot.UID, Generation: snapshot.Generation},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSubnetRuntimeDeleteTarget(snapshot, tc.live)
			if tc.want {
				require.NoError(t, err)
				return
			}
			require.True(t, k8serrors.IsConflict(err))
		})
	}
}

func TestHandleDeleteLogicalSwitchResources(t *testing.T) {
	t.Parallel()
	failure := errors.New("resource deletion failed")
	for _, deletionErr := range []error{nil, failure} {
		t.Run(fmt.Sprintf("error=%v", deletionErr), func(t *testing.T) {
			t.Parallel()
			fake := newFakeController(t)
			name := "delete-subnet"
			fake.mockOvnClient.EXPECT().LogicalSwitchExists(name).Return(true, nil)
			fake.mockOvnClient.EXPECT().DeleteLogicalSwitchResources(name, kubeovnv1.ProtocolDual).Return(deletionErr)
			if deletionErr == nil {
				fake.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(ovs.GetLocalnetName(name)).Return(nil)
			}
			require.ErrorIs(t, fake.fakeController.handleDeleteLogicalSwitch(name), deletionErr)
		})
	}
}

func Test_readyToRemoveFinalizer(t *testing.T) {
	t.Parallel()

	now := metav1.NewTime(time.Now())

	tests := []struct {
		name   string
		subnet *kubeovnv1.Subnet
		want   bool
	}{
		{
			name:   "not deleted",
			subnet: &kubeovnv1.Subnet{},
			want:   false,
		},
		{
			name: "deleted with no IPs in use",
			subnet: &kubeovnv1.Subnet{
				DeletionTimestamp: &now,
				Status:            kubeovnv1.SubnetStatus{},
			},
			want: true,
		},
		{
			name: "deleted with V4 IPs in use",
			subnet: &kubeovnv1.Subnet{
				DeletionTimestamp: &now,
				Status:            kubeovnv1.SubnetStatus{V4UsingIPs: internal.NewBigInt(2), V6UsingIPs: internal.BigInt{}},
			},
			want: false,
		},
		{
			name: "deleted dual-stack with only V6 IPs in use",
			subnet: &kubeovnv1.Subnet{
				DeletionTimestamp: &now,
				Status:            kubeovnv1.SubnetStatus{V4UsingIPs: internal.BigInt{}, V6UsingIPs: internal.NewBigInt(3)},
			},
			want: false,
		},
		{
			name: "deleted dual-stack with both V4 and V6 IPs in use",
			subnet: &kubeovnv1.Subnet{
				DeletionTimestamp: &now,
				Status:            kubeovnv1.SubnetStatus{V4UsingIPs: internal.NewBigInt(1), V6UsingIPs: internal.NewBigInt(1)},
			},
			want: false,
		},
		{
			name: "deleted with only U2O interconnection IPv4 IP remaining",
			subnet: &kubeovnv1.Subnet{
				DeletionTimestamp: &now,
				Status: kubeovnv1.SubnetStatus{
					V4UsingIPs: internal.NewBigInt(1), V6UsingIPs: internal.BigInt{},
					U2OInterconnectionIP: "10.0.0.1",
				},
			},
			want: true,
		},
		{
			name: "deleted dual-stack with only U2O interconnection IPs remaining",
			subnet: &kubeovnv1.Subnet{
				DeletionTimestamp: &now,
				Status: kubeovnv1.SubnetStatus{
					V4UsingIPs: internal.NewBigInt(1), V6UsingIPs: internal.NewBigInt(1),
					U2OInterconnectionIP: "10.0.0.1,fd00::1",
				},
			},
			want: true,
		},
		{
			name: "deleted with U2O IP but extra IPs still in use",
			subnet: &kubeovnv1.Subnet{
				DeletionTimestamp: &now,
				Status: kubeovnv1.SubnetStatus{
					V4UsingIPs: internal.NewBigInt(2), V6UsingIPs: internal.NewBigInt(1),
					U2OInterconnectionIP: "10.0.0.1,fd00::1",
				},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, readyToRemoveFinalizer(tc.subnet))
		})
	}
}

func TestSubnetRouteOwnershipForLiveSuccessors(t *testing.T) {
	deleting := metav1.Now()
	base := &kubeovnv1.Subnet{
		Name: "subnet-a",
		UID:  "old-subnet",
		Spec: kubeovnv1.SubnetSpec{Vpc: "vpc-a", CIDRBlock: "10.0.0.0/24,fd00::/64", Gateway: "10.0.0.1,fd00::1", RouteTable: "100"},
	}

	tests := []struct {
		name      string
		candidate *kubeovnv1.Subnet
		want      subnetRouteOwnership
	}{
		{
			name:      "live successor",
			candidate: &kubeovnv1.Subnet{Name: "subnet-b", Spec: base.Spec},
			want:      subnetRouteOwnership{policyV4: true, policyV6: true, staticV4: true, staticV6: true},
		},
		{
			name:      "same name with a replacement UID",
			candidate: &kubeovnv1.Subnet{Name: base.Name, UID: "replacement-subnet", Spec: base.Spec},
			want:      subnetRouteOwnership{policyV4: true, policyV6: true, staticV4: true, staticV6: true},
		},
		{
			name: "terminating successor",
			candidate: &kubeovnv1.Subnet{
				Name:              "subnet-b",
				Spec:              base.Spec,
				DeletionTimestamp: new(deleting),
			},
			want: subnetRouteOwnership{},
		},
		{
			name:      "different vpc",
			candidate: &kubeovnv1.Subnet{Name: "subnet-b", Spec: kubeovnv1.SubnetSpec{Vpc: "vpc-b", CIDRBlock: base.Spec.CIDRBlock}},
			want:      subnetRouteOwnership{},
		},
		{
			name: "different vlan without routes",
			candidate: &kubeovnv1.Subnet{
				Name: "subnet-b",
				Spec: kubeovnv1.SubnetSpec{Vpc: base.Spec.Vpc, Vlan: "vlan-a", CIDRBlock: base.Spec.CIDRBlock},
			},
			want: subnetRouteOwnership{},
		},
		{
			name: "logical gateway vlan successor",
			candidate: &kubeovnv1.Subnet{
				Name: "subnet-b",
				Spec: kubeovnv1.SubnetSpec{
					Vpc: base.Spec.Vpc, Vlan: "vlan-a", LogicalGateway: true,
					CIDRBlock: base.Spec.CIDRBlock, Gateway: base.Spec.Gateway, RouteTable: base.Spec.RouteTable,
				},
			},
			want: subnetRouteOwnership{policyV4: true, policyV6: true, staticV4: true, staticV6: true},
		},
		{
			name: "overlapping but different cidr",
			candidate: &kubeovnv1.Subnet{
				Name: "subnet-b",
				Spec: kubeovnv1.SubnetSpec{Vpc: base.Spec.Vpc, CIDRBlock: "10.0.0.0/25,fd00::/65"},
			},
			want: subnetRouteOwnership{},
		},
		{
			name: "single family successor",
			candidate: &kubeovnv1.Subnet{
				Name: "subnet-b",
				Spec: kubeovnv1.SubnetSpec{Vpc: base.Spec.Vpc, CIDRBlock: "10.0.0.0/24"},
			},
			want: subnetRouteOwnership{policyV4: true},
		},
		{
			name: "same cidr with different static route key",
			candidate: &kubeovnv1.Subnet{
				Name: "subnet-b",
				Spec: kubeovnv1.SubnetSpec{Vpc: base.Spec.Vpc, CIDRBlock: base.Spec.CIDRBlock, Gateway: "10.0.0.2,fd00::2", RouteTable: "100"},
			},
			want: subnetRouteOwnership{policyV4: true, policyV6: true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, subnetRouteOwnershipForLiveSuccessors(base, []*kubeovnv1.Subnet{base, tc.candidate}))
		})
	}
}

func TestEnqueueUpdateSubnetOnDeletionTimestamp(t *testing.T) {
	deletionTimestamp := metav1.Now()
	tests := []struct {
		name           string
		v4UsingIPs     int64
		v6UsingIPs     int64
		alreadyDeleted bool
		markDeleted    bool
		updateStatus   bool
		wantQueued     bool
	}{
		{
			name: "IPv4 deletion timestamp added", v4UsingIPs: 1,
			markDeleted: true, wantQueued: true,
		},
		{
			name: "IPv6 deletion timestamp added", v6UsingIPs: 1,
			markDeleted: true, wantQueued: true,
		},
		{
			name: "dual-stack deletion timestamp added", v4UsingIPs: 1, v6UsingIPs: 1,
			markDeleted: true, wantQueued: true,
		},
		{
			name: "live subnet status-only update", v4UsingIPs: 1,
			updateStatus: true,
		},
		{
			name: "terminating subnet with IPs in use", v4UsingIPs: 1,
			alreadyDeleted: true, markDeleted: true, updateStatus: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			queue := newTypedRateLimitingQueue[string]("AddOrUpdateSubnet", nil)
			t.Cleanup(queue.ShutDown)

			oldSubnet := &kubeovnv1.Subnet{
				Name: "subnet-a",
				Status: kubeovnv1.SubnetStatus{
					V4UsingIPs: internal.NewBigInt(tc.v4UsingIPs),
					V6UsingIPs: internal.NewBigInt(tc.v6UsingIPs),
				},
			}
			if tc.alreadyDeleted {
				oldSubnet.DeletionTimestamp = new(deletionTimestamp)
			}
			newSubnet := oldSubnet.DeepCopy()
			if tc.markDeleted {
				newSubnet.DeletionTimestamp = new(deletionTimestamp)
			}
			if tc.updateStatus {
				newSubnet.Status.V4UsingIPs = internal.NewBigInt(tc.v4UsingIPs + 1)
			}

			ctrl := &Controller{addOrUpdateSubnetQueue: queue}
			ctrl.enqueueUpdateSubnet(oldSubnet, newSubnet)

			if !tc.wantQueued {
				require.Zero(t, queue.Len())
				return
			}
			require.Equal(t, 1, queue.Len())
			key, shutdown := queue.Get()
			require.False(t, shutdown)
			require.Equal(t, oldSubnet.Name, key)
			queue.Done(key)
		})
	}
}

func TestAddPolicyRouteForU2OInterconn_OverlayOnlyRouting(t *testing.T) {
	t.Parallel()

	const (
		subnetName  = "subnet-a"
		overlayName = "overlay-a"
		vlanName    = "vlan1"
		cidr        = "10.16.1.0/24"
		overlayCIDR = "10.244.0.0/16"
		gateway     = "10.16.1.1"
	)

	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:                util.DefaultVpc,
			Vlan:               vlanName,
			CIDRBlock:          cidr,
			Gateway:            gateway,
			U2OInterconnection: true,
			U2OFeatures: kubeovnv1.U2OFeatures{
				OverlayOnlyRouting: true,
			},
		},
		Status: kubeovnv1.SubnetStatus{
			U2OInterconnectionVPC: util.DefaultVpc,
		},
	}
	overlaySubnet := &kubeovnv1.Subnet{
		Name: overlayName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:       util.DefaultVpc,
			CIDRBlock: overlayCIDR,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:    []*kubeovnv1.Vpc{{Name: util.DefaultVpc}},
		Subnets: []*kubeovnv1.Subnet{subnet, overlaySubnet},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")
	overlayCIDRs4Ag, overlayCIDRs6Ag := u2oOverlayCIDRsAddressSetNames(subnet.Spec.Vpc)
	overlayExternalIDs := u2oOverlayCIDRsAddressSetExternalIDs(subnet.Spec.Vpc)
	overlayPolicyExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{
		"isU2ORoutePolicy":            "true",
		"isU2OOverlayOnlyRoutePolicy": "true",
	})
	routeExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"isU2ORoutePolicy": "true"})

	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP4Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP6Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs4Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs6Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs4Ag, overlayCIDR).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs6Ag).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSubnetPolicyPriority, fmt.Sprintf("ip4.src == $%s && ip4.dst == %s", overlayCIDRs4Ag, cidr), string(kubeovnv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.SubnetRouterPolicyPriority, fmt.Sprintf("ip4.dst == $%s && ip4.src == %s", u2oExcludeIP4Ag, cidr), string(kubeovnv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSameSubnetPolicyPriority, fmt.Sprintf("ip4.src == %s && ip4.dst == %s", cidr, cidr), string(kubeovnv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OPhysicalGatewayPolicyPriority, fmt.Sprintf("ip4.src == %s", cidr), string(kubeovnv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().GetLogicalRouter(util.DefaultVpc, true).Return(&ovnnb.LogicalRouter{Name: util.DefaultVpc}, nil)
	mockOvnClient.EXPECT().ListLogicalRouterPolicies(util.DefaultVpc, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.CniTypeName,
		"subnet":           subnet.Name,
	}, true).Return(nil, nil)

	err = ctrl.addPolicyRouteForU2OInterconn(subnet)
	require.NoError(t, err)
}

func TestAddPolicyRouteForU2OInterconn_OverlayOnlyRoutingDeletesLegacyPolicies(t *testing.T) {
	t.Parallel()

	const (
		subnetName  = "subnet-a"
		overlayName = "overlay-a"
		vlanName    = "vlan1"
		cidr        = "10.16.1.0/24"
		overlayCIDR = "10.244.0.0/16"
		gateway     = "10.16.1.1"
	)

	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:                util.DefaultVpc,
			Vlan:               vlanName,
			CIDRBlock:          cidr,
			Gateway:            gateway,
			U2OInterconnection: true,
			U2OFeatures: kubeovnv1.U2OFeatures{
				OverlayOnlyRouting: true,
			},
		},
		Status: kubeovnv1.SubnetStatus{
			U2OInterconnectionVPC: util.DefaultVpc,
		},
	}
	overlaySubnet := &kubeovnv1.Subnet{
		Name: overlayName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:       util.DefaultVpc,
			CIDRBlock: overlayCIDR,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:    []*kubeovnv1.Vpc{{Name: util.DefaultVpc}},
		Subnets: []*kubeovnv1.Subnet{subnet, overlaySubnet},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")
	overlayCIDRs4Ag, overlayCIDRs6Ag := u2oOverlayCIDRsAddressSetNames(subnet.Spec.Vpc)
	overlayExternalIDs := u2oOverlayCIDRsAddressSetExternalIDs(subnet.Spec.Vpc)
	overlayPolicyExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{
		"isU2ORoutePolicy":            "true",
		"isU2OOverlayOnlyRoutePolicy": "true",
	})
	routeExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"isU2ORoutePolicy": "true"})

	legacyAllowMatch := fmt.Sprintf("ip4.dst == %s", cidr)
	legacyNodeMatch := fmt.Sprintf("ip4.dst == $%s && ip4.src == %s", u2oExcludeIP4Ag, cidr)
	overlayToUnderlayMatch := fmt.Sprintf("ip4.src == $%s && ip4.dst == %s", overlayCIDRs4Ag, cidr)
	underlayToOverlayMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == $%s", cidr, overlayCIDRs4Ag)
	sameSubnetMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == %s", cidr, cidr)
	physicalGwMatch := fmt.Sprintf("ip4.src == %s", cidr)

	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP4Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP6Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs4Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs6Ag, overlayExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs4Ag, overlayCIDR).Return(nil)
	mockOvnClient.EXPECT().AddressSetUpdateAddress(overlayCIDRs6Ag).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSubnetPolicyPriority, overlayToUnderlayMatch, string(kubeovnv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.SubnetRouterPolicyPriority, legacyNodeMatch, string(kubeovnv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSameSubnetPolicyPriority, sameSubnetMatch, string(kubeovnv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), overlayPolicyExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OPhysicalGatewayPolicyPriority, physicalGwMatch, string(kubeovnv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().GetLogicalRouter(util.DefaultVpc, true).Return(&ovnnb.LogicalRouter{Name: util.DefaultVpc}, nil)
	mockOvnClient.EXPECT().ListLogicalRouterPolicies(util.DefaultVpc, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.CniTypeName,
		"subnet":           subnet.Name,
	}, true).Return([]*ovnnb.LogicalRouterPolicy{
		{
			UUID:     "legacy-allow",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    legacyAllowMatch,
		},
		{
			UUID:     "legacy-node",
			Priority: util.SubnetRouterPolicyPriority,
			Match:    legacyNodeMatch,
		},
		{
			UUID:     "overlay-to-underlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    overlayToUnderlayMatch,
		},
		{
			UUID:     "underlay-to-overlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    underlayToOverlayMatch,
		},
		{
			UUID:     "old-physical-gw",
			Priority: util.GatewayRouterPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "physical-gw",
			Priority: util.U2OPhysicalGatewayPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "same-subnet",
			Priority: util.U2OSameSubnetPolicyPriority,
			Match:    sameSubnetMatch,
		},
	}, nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "legacy-allow").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "underlay-to-overlay").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "old-physical-gw").Return(nil)

	err = ctrl.addPolicyRouteForU2OInterconn(subnet)
	require.NoError(t, err)
}

func TestAddPolicyRouteForU2OInterconn_LegacyRoutingDeletesOverlayOnlyPolicies(t *testing.T) {
	t.Parallel()

	const (
		subnetName = "subnet-a"
		vlanName   = "vlan1"
		cidr       = "10.16.1.0/24"
		gateway    = "10.16.1.1"
	)

	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:                util.DefaultVpc,
			Vlan:               vlanName,
			CIDRBlock:          cidr,
			Gateway:            gateway,
			U2OInterconnection: true,
		},
		Status: kubeovnv1.SubnetStatus{
			U2OInterconnectionVPC: util.DefaultVpc,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")
	overlayCIDRs4Ag, _ := u2oOverlayCIDRsAddressSetNames(subnet.Spec.Vpc)
	routeExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"isU2ORoutePolicy": "true"})

	legacyAllowMatch := fmt.Sprintf("ip4.dst == %s", cidr)
	legacyNodeMatch := fmt.Sprintf("ip4.dst == $%s && ip4.src == %s", u2oExcludeIP4Ag, cidr)
	physicalGwMatch := fmt.Sprintf("ip4.src == %s", cidr)
	overlayToUnderlayMatch := fmt.Sprintf("ip4.src == $%s && ip4.dst == %s", overlayCIDRs4Ag, cidr)
	underlayToOverlayMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == $%s", cidr, overlayCIDRs4Ag)
	sameSubnetMatch := fmt.Sprintf("ip4.src == %s && ip4.dst == %s", cidr, cidr)

	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP4Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().CreateAddressSet(u2oExcludeIP6Ag, routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.U2OSubnetPolicyPriority, legacyAllowMatch, string(kubeovnv1.PolicyRouteActionAllow), ([]string)(nil), ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.SubnetRouterPolicyPriority, legacyNodeMatch, string(kubeovnv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().AddLogicalRouterPolicy(util.DefaultVpc, util.GatewayRouterPolicyPriority, physicalGwMatch, string(kubeovnv1.PolicyRouteActionReroute), []string{gateway}, ([]string)(nil), routeExternalIDs).Return(nil)
	mockOvnClient.EXPECT().GetLogicalRouter(util.DefaultVpc, true).Return(&ovnnb.LogicalRouter{Name: util.DefaultVpc}, nil)
	mockOvnClient.EXPECT().ListLogicalRouterPolicies(util.DefaultVpc, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.CniTypeName,
		"subnet":           subnet.Name,
	}, true).Return([]*ovnnb.LogicalRouterPolicy{
		{
			UUID:     "legacy-allow",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    legacyAllowMatch,
		},
		{
			UUID:     "legacy-node",
			Priority: util.SubnetRouterPolicyPriority,
			Match:    legacyNodeMatch,
		},
		{
			UUID:     "physical-gw",
			Priority: util.GatewayRouterPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "overlay-to-underlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    overlayToUnderlayMatch,
		},
		{
			UUID:     "underlay-to-overlay",
			Priority: util.U2OSubnetPolicyPriority,
			Match:    underlayToOverlayMatch,
		},
		{
			UUID:     "overlay-only-physical-gw",
			Priority: util.U2OPhysicalGatewayPolicyPriority,
			Match:    physicalGwMatch,
		},
		{
			UUID:     "overlay-only-same-subnet",
			Priority: util.U2OSameSubnetPolicyPriority,
			Match:    sameSubnetMatch,
		},
	}, nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "overlay-to-underlay").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "underlay-to-overlay").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "overlay-only-physical-gw").Return(nil)
	mockOvnClient.EXPECT().DeleteLogicalRouterPolicyByUUID(util.DefaultVpc, "overlay-only-same-subnet").Return(nil)

	err = ctrl.addPolicyRouteForU2OInterconn(subnet)
	require.NoError(t, err)
}

func TestSyncU2OOverlayCIDRsAddressSet_UpdatesAfterOverlaySubnetDeletion(t *testing.T) {
	t.Parallel()

	const (
		vpcName      = util.DefaultVpc
		overlayAName = "overlay-a"
		overlayBName = "overlay-b"
		underlayName = "underlay-a"
		overlayAV4   = "10.244.0.0/16"
		overlayAV6   = "fd00:244::/64"
		overlayBV4   = "10.245.0.0/16"
		overlayBV6   = "fd00:245::/64"
		underlayCIDR = "10.16.1.0/24"
		underlayVlan = "vlan1"
	)

	overlayA := &kubeovnv1.Subnet{
		Name: overlayAName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:       vpcName,
			CIDRBlock: overlayAV4 + "," + overlayAV6,
		},
	}
	overlayB := &kubeovnv1.Subnet{
		Name: overlayBName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:       vpcName,
			CIDRBlock: overlayBV4 + "," + overlayBV6,
		},
	}
	underlay := &kubeovnv1.Subnet{
		Name: underlayName,
		Spec: kubeovnv1.SubnetSpec{
			Vpc:       vpcName,
			Vlan:      underlayVlan,
			CIDRBlock: underlayCIDR,
		},
	}

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:    []*kubeovnv1.Vpc{{Name: vpcName}},
		Subnets: []*kubeovnv1.Subnet{overlayA, overlayB, underlay},
	})
	require.NoError(t, err)

	ctrl := fc.fakeController
	mockOvnClient := fc.mockOvnClient
	overlayCIDRs4Ag, overlayCIDRs6Ag := u2oOverlayCIDRsAddressSetNames(vpcName)
	overlayExternalIDs := u2oOverlayCIDRsAddressSetExternalIDs(vpcName)

	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs4Ag, overlayExternalIDs).Return(nil).Times(2)
	mockOvnClient.EXPECT().CreateAddressSet(overlayCIDRs6Ag, overlayExternalIDs).Return(nil).Times(2)
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs4Ag, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ string, addresses ...string) error {
			require.ElementsMatch(t, []string{overlayAV4, overlayBV4}, addresses)
			return nil
		})
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs6Ag, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ string, addresses ...string) error {
			require.ElementsMatch(t, []string{overlayAV6, overlayBV6}, addresses)
			return nil
		})
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs4Ag, overlayAV4).
		Return(nil)
	mockOvnClient.EXPECT().
		AddressSetUpdateAddress(overlayCIDRs6Ag, overlayAV6).
		Return(nil)

	v4CIDRs, v6CIDRs, err := ctrl.syncU2OOverlayCIDRsAddressSet(vpcName, "")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{overlayAV4, overlayBV4}, v4CIDRs)
	require.ElementsMatch(t, []string{overlayAV6, overlayBV6}, v6CIDRs)

	err = fc.fakeInformers.subnetInformer.Informer().GetStore().Delete(overlayB)
	require.NoError(t, err)

	v4CIDRs, v6CIDRs, err = ctrl.syncU2OOverlayCIDRsAddressSet(vpcName, "")
	require.NoError(t, err)
	require.Equal(t, []string{overlayAV4}, v4CIDRs)
	require.Equal(t, []string{overlayAV6}, v6CIDRs)
}

func TestSyncU2OOverlayCIDRsAddressSet_DeletesWhenVpcIsGone(t *testing.T) {
	t.Parallel()

	const vpcName = "deleted-vpc"
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)

	v4Name, v6Name := u2oOverlayCIDRsAddressSetNames(vpcName)
	fc.mockOvnClient.EXPECT().DeleteAddressSet(v4Name, v6Name).Return(nil)

	v4CIDRs, v6CIDRs, err := fc.fakeController.syncU2OOverlayCIDRsAddressSet(vpcName, "")
	require.NoError(t, err)
	require.Empty(t, v4CIDRs)
	require.Empty(t, v6CIDRs)
}

func TestSyncU2OOverlayCIDRsAddressSetSerializesPerVPC(t *testing.T) {
	const vpcName = util.DefaultVpc
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs: []*kubeovnv1.Vpc{{Name: vpcName}},
		Subnets: []*kubeovnv1.Subnet{{
			Name: "overlay-a",
			Spec: kubeovnv1.SubnetSpec{
				Vpc:       vpcName,
				CIDRBlock: "10.244.0.0/16,fd00:244::/64",
			},
		}},
	})
	require.NoError(t, err)

	var active, maxActive atomic.Int32
	fc.mockOvnClient.EXPECT().
		CreateAddressSet(gomock.Any(), gomock.Any()).
		DoAndReturn(func(string, map[string]string) error {
			current := active.Add(1)
			for {
				observed := maxActive.Load()
				if current <= observed || maxActive.CompareAndSwap(observed, current) {
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
			active.Add(-1)
			return nil
		}).AnyTimes()
	fc.mockOvnClient.EXPECT().
		AddressSetUpdateAddress(gomock.Any(), gomock.Any()).
		Return(nil).AnyTimes()

	const calls = 8
	var wg sync.WaitGroup
	errCh := make(chan error, calls)
	for range calls {
		wg.Go(func() {
			_, _, err := fc.fakeController.syncU2OOverlayCIDRsAddressSet(vpcName, "")
			errCh <- err
		})
	}
	wg.Wait()
	close(errCh)
	for syncErr := range errCh {
		require.NoError(t, syncErr)
	}

	require.Equal(t, int32(1), maxActive.Load())
}

func Test_reconcileVips(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient

	lspNamePrefix := "ovn-test-vip"
	lspName := func(ip string) string {
		return lspNamePrefix + "-" + ip
	}

	subnet := &kubeovnv1.Subnet{
		Name: "ovn-test",
		Spec: kubeovnv1.SubnetSpec{
			Vips: []string{"192.168.123.10", "192.168.123.11", "192.168.123.12", "192.168.123.13"},
		},
	}

	lsps := []ovnnb.LogicalSwitchPort{
		mockReconcileVipsLSP("", lspName("192.168.123.8"), "192.168.123.8"),
		mockReconcileVipsLSP("", lspName("192.168.123.9"), "192.168.123.9"),
		mockReconcileVipsLSP("", lspName("192.168.123.10"), "192.168.123.10"),
	}

	t.Run("existent vips and new vips has intersection", func(t *testing.T) {
		mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(lsps, nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName("192.168.123.8")).Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName("192.168.123.9")).Return(nil)
		mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name, "192.168.123.11", "192.168.123.12", "192.168.123.13").Return(nil)

		err := ctrl.reconcileVips(subnet)
		require.NoError(t, err)
	})

	t.Run("existent vips is empty", func(t *testing.T) {
		mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(nil, nil)
		mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name, "192.168.123.10", "192.168.123.11", "192.168.123.12", "192.168.123.13").Return(nil)

		err := ctrl.reconcileVips(subnet)
		require.NoError(t, err)
	})

	t.Run("new vips is empty", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			Name: "ovn-test",
		}

		mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return(lsps, nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName("192.168.123.8")).Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName("192.168.123.9")).Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName("192.168.123.10")).Return(nil)
		mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name).Return(nil)

		err := ctrl.reconcileVips(subnet)
		require.NoError(t, err)
	})
}

func Test_reconcileVipsPreservesVipCRPort(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	subnet := &kubeovnv1.Subnet{Name: "ovn-test"}
	vipCRPort := mockReconcileVipsLSP(subnet.Name, "vip:demo:ipv4", "192.168.123.20")
	managedPort := mockReconcileVipsLSP(subnet.Name, "ovn-test-vip-192.168.123.8", "192.168.123.8")

	mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitchPort{vipCRPort, managedPort}, nil)
	mockOvnClient.EXPECT().DeleteLogicalSwitchPort("ovn-test-vip-192.168.123.8").Return(nil)
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name).Return(nil)

	require.NoError(t, ctrl.reconcileVips(subnet))
}

func Test_reconcileVipsIgnoresSamePrefixNonOwnedPort(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	subnet := &kubeovnv1.Subnet{
		Name: "ovn-test",
		Spec: kubeovnv1.SubnetSpec{Vips: []string{"192.168.123.20"}},
	}
	nonOwnedPort := mockReconcileVipsLSP(subnet.Name, "ovn-test-vip-owned", "192.168.123.20")

	mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitchPort{nonOwnedPort}, nil)
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name, "192.168.123.20").Return(nil)

	require.NoError(t, ctrl.reconcileVips(subnet))
}

func Test_reconcileVipsRecreatesStaleVirtualIP(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	mockOvnClient := fakeController.mockOvnClient
	subnet := &kubeovnv1.Subnet{
		Name: "ovn-test",
		Spec: kubeovnv1.SubnetSpec{Vips: []string{"192.168.123.20"}},
	}
	stalePort := mockReconcileVipsLSP(subnet.Name, "ovn-test-vip-192.168.123.20", "192.168.123.21")

	mockOvnClient.EXPECT().ListLogicalSwitchPorts(true, gomock.Any(), gomock.Any()).Return([]ovnnb.LogicalSwitchPort{stalePort}, nil)
	mockOvnClient.EXPECT().DeleteLogicalSwitchPort("ovn-test-vip-192.168.123.20").Return(nil)
	mockOvnClient.EXPECT().CreateVirtualLogicalSwitchPorts(subnet.Name, "192.168.123.20").Return(nil)

	require.NoError(t, ctrl.reconcileVips(subnet))
}

func mockReconcileVipsLSP(lsName, lspName, vip string) ovnnb.LogicalSwitchPort {
	return ovnnb.LogicalSwitchPort{
		Name: lspName,
		ExternalIDs: map[string]string{
			"ls": lsName,
		},
		Options: map[string]string{
			"virtual-ip": vip,
		},
	}
}

func TestReconcileVipsStopsWhenRuntimeFenceIsLost(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	fenceErr := errors.New("subnet writer fence lost")
	ctrl.subnetRuntimeFence = func(context.Context) error { return fenceErr }

	err := ctrl.reconcileVips(&kubeovnv1.Subnet{Name: "ovn-test"})
	require.ErrorIs(t, err, fenceErr)
}

func Test_syncVirtualPort(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	fakeinformers := fakeController.fakeInformers
	mockOvnClient := fakeController.mockOvnClient

	lspNamePrefix := "sync-virt-lsp"

	subnet := &kubeovnv1.Subnet{
		Name: "ovn-test",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "192.168.123.0/24",
			Vips:      []string{"192.168.123.10", "192.168.123.11", "192.168.123.12", "192.168.123.13"},
		},
	}

	err := fakeinformers.subnetInformer.Informer().GetStore().Add(subnet)
	require.NoError(t, err)

	mockLsp := func(lsName, lspName, vips string) ovnnb.LogicalSwitchPort {
		return ovnnb.LogicalSwitchPort{
			Name: lspName,
			ExternalIDs: map[string]string{
				"ls":   lsName,
				"vips": vips,
			},
		}
	}

	lsps := []ovnnb.LogicalSwitchPort{
		mockLsp("", lspNamePrefix+"-0", "192.168.123.10,192.168.123.11"),
		mockLsp("", lspNamePrefix+"-1", "192.168.123.10,192.168.123.11"),
	}

	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(lsps, nil)
	virtualParents := fmt.Sprintf("%s,%s", lspNamePrefix+"-0", lspNamePrefix+"-1")
	mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, virtualParents, "192.168.123.10").Return(nil)
	mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, virtualParents, "192.168.123.11").Return(nil)

	err = ctrl.syncVirtualPort(subnet.Name)
	require.NoError(t, err)
}

func TestSyncVirtualPortStopsWhenRuntimeFenceIsLost(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	fakeinformers := fakeController.fakeInformers
	subnet := &kubeovnv1.Subnet{
		Name: "ovn-test",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "192.168.123.0/24",
			Vips:      []string{"192.168.123.10"},
		},
	}
	require.NoError(t, fakeinformers.subnetInformer.Informer().GetStore().Add(subnet))

	fenceErr := errors.New("subnet writer fence lost")
	ctrl.subnetRuntimeFence = func(context.Context) error { return fenceErr }

	err := ctrl.syncVirtualPort(subnet.Name)
	require.ErrorIs(t, err, fenceErr)
}

func TestSyncVirtualPortChecksRuntimeFenceBeforeEachOVNWrite(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	fakeinformers := fakeController.fakeInformers
	mockOvnClient := fakeController.mockOvnClient
	subnet := &kubeovnv1.Subnet{
		Name: "ovn-test",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "192.168.123.0/24",
			Vips:      []string{"192.168.123.10", "192.168.123.11"},
		},
	}
	require.NoError(t, fakeinformers.subnetInformer.Informer().GetStore().Add(subnet))
	mockLsp := func(name string) ovnnb.LogicalSwitchPort {
		return ovnnb.LogicalSwitchPort{
			Name: name,
			ExternalIDs: map[string]string{
				"ls":   "",
				"vips": "192.168.123.10,192.168.123.11",
			},
		}
	}
	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return([]ovnnb.LogicalSwitchPort{mockLsp("lsp-a")}, nil)
	mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, "lsp-a", "192.168.123.10").Return(nil)
	fenceErr := errors.New("subnet writer fence lost")
	checks := 0
	ctrl.subnetRuntimeFence = func(context.Context) error {
		checks++
		if checks >= 3 {
			return fenceErr
		}
		return nil
	}

	err := ctrl.syncVirtualPort(subnet.Name)
	require.ErrorIs(t, err, fenceErr)
	require.Equal(t, 3, checks)
}

func Test_syncVirtualPort_noSubstringMatch(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	fakeinformers := fakeController.fakeInformers
	mockOvnClient := fakeController.mockOvnClient

	subnet := &kubeovnv1.Subnet{
		Name: "ovn-test",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Vips:      []string{"10.0.0.1"},
		},
	}

	err := fakeinformers.subnetInformer.Informer().GetStore().Add(subnet)
	require.NoError(t, err)

	// LSP has vip "10.0.0.10" which contains "10.0.0.1" as a substring
	// but should NOT match the vip "10.0.0.1"
	lsps := []ovnnb.LogicalSwitchPort{
		{
			Name: "lsp-no-match",
			ExternalIDs: map[string]string{
				"ls":   "",
				"vips": "10.0.0.10,10.0.0.2",
			},
		},
		{
			Name: "lsp-match",
			ExternalIDs: map[string]string{
				"ls":   "",
				"vips": "10.0.0.1,10.0.0.3",
			},
		},
	}

	mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, gomock.Any()).Return(lsps, nil)
	// Only "lsp-match" should be a virtual parent, not "lsp-no-match"
	mockOvnClient.EXPECT().SetLogicalSwitchPortVirtualParents(subnet.Name, "lsp-match", "10.0.0.1").Return(nil)

	err = ctrl.syncVirtualPort(subnet.Name)
	require.NoError(t, err)
}

func Test_formatSubnet(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController

	tests := map[string]struct {
		input  *kubeovnv1.Subnet
		output *kubeovnv1.Subnet
	}{
		"simple subnet with cidr block only": {
			input: &kubeovnv1.Subnet{
				Name: "simple",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock: "192.168.0.1/24",
				},
			},
			output: &kubeovnv1.Subnet{
				Name: "simple",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock:   "192.168.0.0/24",
					Protocol:    kubeovnv1.ProtocolIPv4,
					Gateway:     "192.168.0.1",
					Vpc:         ctrl.config.ClusterRouter,
					ExcludeIps:  []string{"192.168.0.1"},
					Provider:    util.OvnProvider,
					GatewayType: kubeovnv1.GWDistributedType,
					EnableLb:    new(ctrl.config.EnableOvnLB),
				},
			},
		},
		"complete subnet that do not need to be formatted": {
			input: &kubeovnv1.Subnet{
				Name: "complete",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock:   "192.168.0.0/24",
					Protocol:    kubeovnv1.ProtocolIPv4,
					Gateway:     "192.168.0.255",
					Vpc:         "test-vpc",
					ExcludeIps:  []string{"192.168.0.1", "192.168.0.255"},
					Provider:    "ovn.test-provider",
					GatewayType: kubeovnv1.GWCentralizedType,
					EnableLb:    new(false),
				},
			},
			output: &kubeovnv1.Subnet{
				Name: "complete",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock:   "192.168.0.0/24",
					Protocol:    kubeovnv1.ProtocolIPv4,
					Gateway:     "192.168.0.255",
					Vpc:         "test-vpc",
					ExcludeIps:  []string{"192.168.0.1", "192.168.0.255"},
					Provider:    "ovn.test-provider",
					GatewayType: kubeovnv1.GWCentralizedType,
					EnableLb:    new(false),
				},
			},
		},
		"do not format gatewayType for custom VPC subnet": {
			input: &kubeovnv1.Subnet{
				Name: "custom-vpc",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   kubeovnv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					Vpc:        "test-vpc",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "ovn.test-provider",
					EnableLb:   new(false),
				},
			},
			output: &kubeovnv1.Subnet{
				Name: "custom-vpc",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   kubeovnv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					Vpc:        "test-vpc",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "ovn.test-provider",
					EnableLb:   new(false),
				},
			},
		},
		"do not format gatewayType for non ovn subnet": {
			input: &kubeovnv1.Subnet{
				Name: "external",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   kubeovnv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "test-provider",
					EnableLb:   new(false),
				},
			},
			output: &kubeovnv1.Subnet{
				Name: "external",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock:  "192.168.0.0/24",
					Protocol:   kubeovnv1.ProtocolIPv4,
					Gateway:    "192.168.0.255",
					ExcludeIps: []string{"192.168.0.1", "192.168.0.255"},
					Provider:   "test-provider",
					EnableLb:   new(false),
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ctrl.config.KubeOvnClient.KubeovnV1().Subnets().Create(context.Background(), tc.input, metav1.CreateOptions{})
			require.NoError(t, err)
			formattedSubnet, err := ctrl.formatSubnet(tc.input)
			require.NoError(t, err)
			formattedSubnet.SetManagedFields(nil)
			require.Equal(t, tc.output, formattedSubnet)
			err = ctrl.config.KubeOvnClient.KubeovnV1().Subnets().Delete(context.Background(), tc.input.Name, metav1.DeleteOptions{})
			require.NoError(t, err)
		})
	}
}

func TestFormatSubnetWithContextStopsBeforeUpdateWhenCanceled(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	subnet := &kubeovnv1.Subnet{
		Name: "canceled-format",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "192.168.0.1/24"},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := fakeController.fakeController.config.KubeOvnClient.(*kubeovnfake.Clientset)
	actionsBefore := len(client.Actions())

	_, err := ctrl.formatSubnetWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, client.Actions()[actionsBefore:])
}

func TestCalcSubnetStatusIPWithContextStopsBeforePatchWhenCanceled(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController
	subnet := &kubeovnv1.Subnet{
		Name: "canceled-status",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "192.168.0.0/24"},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := fakeController.fakeController.config.KubeOvnClient.(*kubeovnfake.Clientset)
	actionsBefore := len(client.Actions())

	_, err := ctrl.calcSubnetStatusIPWithContext(ctx, subnet)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, client.Actions()[actionsBefore:])
}

func Test_handleAddOrUpdateSubnet_vlanValidationError(t *testing.T) {
	t.Parallel()

	// Create a subnet that references a non-existent vlan
	subnet := &kubeovnv1.Subnet{
		Name: "test-underlay",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Gateway:   "10.0.0.1",
			Vlan:      "non-existent-vlan",
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
	})
	require.NoError(t, err)
	ctrl := fakeController.fakeController

	// handleAddOrUpdateSubnet should return an error when the vlan does not exist,
	// so that the work queue retries the item instead of forgetting it
	err = ctrl.handleAddOrUpdateSubnet("test-underlay")
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to validate vlan")
}

func TestSyncDistributedSubnetPortGroupMembers(t *testing.T) {
	const subnetName = "test-subnet"
	const portUUID = "port-uuid"
	source := getOverlaySubnetsPortGroupName(subnetName, "node-a")
	target := getOverlaySubnetsPortGroupName(subnetName, "node-c")
	port := ovs.PodNameToPortName("test-pod", "default", util.OvnProvider)
	addErr := errors.New("OVN write failed")
	for _, tc := range []struct {
		name               string
		inSource, inTarget bool
		wantRemove         bool
		addErr             error
	}{
		{name: "reassert cached target", inTarget: true},
		{name: "move", inSource: true, wantRemove: true},
		{name: "duplicate", inSource: true, inTarget: true, wantRemove: true},
		{name: "missing membership"},
		{name: "retry after add fails", inSource: true, wantRemove: true, addErr: addErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subnet := &kubeovnv1.Subnet{Name: subnetName, Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc}}
			pod := &corev1.Pod{
				Name: "test-pod", Namespace: "default",
				Annotations: map[string]string{
					util.LogicalSwitchAnnotation: subnetName,
					util.IPAddressAnnotation:     "10.0.0.2",
				},
				Spec: corev1.PodSpec{NodeName: "node-c"},
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: []*kubeovnv1.Subnet{subnet}, Pods: []*corev1.Pod{pod},
			})
			require.NoError(t, err)

			groups := []ovnnb.PortGroup{{Name: source, Ports: []string{"unrelated-port"}}, {Name: target}}
			if tc.inSource {
				groups[0].Ports = append(groups[0].Ports, portUUID)
			}
			if tc.inTarget {
				groups[1].Ports = []string{portUUID}
			}
			nb := fc.mockOvnClient.EXPECT()
			scope := map[string]string{"subnet": subnetName, "node": "", networkPolicyKey: ""}
			steps := []any{
				nb.ListPortGroups(scope).Return(groups, nil),
				nb.GetLogicalSwitchPort(port, true).Return(&ovnnb.LogicalSwitchPort{UUID: portUUID}, nil),
			}
			if tc.wantRemove {
				steps = append(steps, nb.PortGroupRemovePorts(source, port).Return(nil))
			}
			steps = append(steps, nb.PortGroupAddPorts(target, port).Return(tc.addErr))
			if tc.addErr == nil {
				gomock.InOrder(steps...)
				require.NoError(t, fc.fakeController.reconcileDistributedSubnetRouteInDefaultVpc(subnet))
				return
			}
			steps = append(steps,
				nb.ListPortGroups(scope).Return([]ovnnb.PortGroup{{Name: source, Ports: []string{"unrelated-port"}}, {Name: target}}, nil),
				nb.GetLogicalSwitchPort(port, true).Return(&ovnnb.LogicalSwitchPort{UUID: portUUID}, nil),
				nb.PortGroupAddPorts(target, port).Return(nil),
			)
			gomock.InOrder(steps...)
			require.ErrorIs(t, fc.fakeController.reconcileDistributedSubnetRouteInDefaultVpc(subnet), addErr)
			require.NoError(t, fc.fakeController.reconcileDistributedSubnetRouteInDefaultVpc(subnet))
		})
	}
}

func TestSyncDistributedSubnetPortGroupMembersGroupsPodPorts(t *testing.T) {
	const subnet = "test-subnet"
	const provider = "net1.default.ovn"
	pod := &corev1.Pod{
		Name: "test-pod", Namespace: "default",
		Annotations: map[string]string{
			util.LogicalSwitchAnnotation:                                subnet,
			util.IPAddressAnnotation:                                    "10.0.0.2",
			nadv1.NetworkAttachmentAnnot:                                "net1",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnet,
			fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     "10.0.0.3",
		},
		Spec: corev1.PodSpec{NodeName: "node-c"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{{Name: subnet, Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc}}},
		Pods:    []*corev1.Pod{pod},
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{{
			Name: "net1", Namespace: "default",
			Spec: nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","name":"net1","type":"kube-ovn"}`},
		}},
	})
	require.NoError(t, err)

	primary := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	secondary := ovs.PodNameToPortName(pod.Name, pod.Namespace, provider)
	source := getOverlaySubnetsPortGroupName(subnet, "node-a")
	unrelated := getOverlaySubnetsPortGroupName(subnet, "node-b")
	target := getOverlaySubnetsPortGroupName(subnet, "node-c")
	nb := fc.mockOvnClient.EXPECT()
	gomock.InOrder(
		nb.ListPortGroups(map[string]string{"subnet": subnet, "node": "", networkPolicyKey: ""}).Return([]ovnnb.PortGroup{
			{Name: source, Ports: []string{"primary-uuid", "secondary-uuid"}},
			{Name: unrelated, Ports: []string{"other-uuid"}},
			{Name: target},
		}, nil),
		nb.GetLogicalSwitchPort(secondary, true).Return(&ovnnb.LogicalSwitchPort{UUID: "secondary-uuid"}, nil),
		nb.GetLogicalSwitchPort(primary, true).Return(&ovnnb.LogicalSwitchPort{UUID: "primary-uuid"}, nil),
		nb.PortGroupRemovePorts(source, secondary, primary).Return(nil),
		nb.PortGroupAddPorts(target, secondary, primary).Return(nil),
	)
	require.NoError(t, fc.fakeController.syncDistributedSubnetPortGroupMembers(subnet))
}

// A pod rescheduled after the sync listed pods must be synced from its current
// state: its retained LSP moves to the new node's group and is never re-added to
// the old one.
func TestSyncDistributedSubnetPortGroupMembersRereadsPod(t *testing.T) {
	const subnet = "test-subnet"
	newPod := func(name, node string) *corev1.Pod {
		return &corev1.Pod{
			Name: name, Namespace: "default",
			Annotations: map[string]string{util.LogicalSwitchAnnotation: subnet, util.IPAddressAnnotation: "10.0.0.2"},
			Spec:        corev1.PodSpec{NodeName: node},
		}
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{{Name: subnet, Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc}}},
		Pods:    []*corev1.Pod{newPod("sts-0", "node-a"), newPod("sts-1", "node-a")},
	})
	require.NoError(t, err)

	oldGroup := getOverlaySubnetsPortGroupName(subnet, "node-a")
	newGroup := getOverlaySubnetsPortGroupName(subnet, "node-b")
	port0 := ovs.PodNameToPortName("sts-0", "default", util.OvnProvider)
	port1 := ovs.PodNameToPortName("sts-1", "default", util.OvnProvider)
	otherPod := map[string]string{port0: "sts-1", port1: "sts-0"}
	// port of the pod rescheduled while the first pod was being synced
	var moved string
	members := map[string]string{}
	nb := fc.mockOvnClient.EXPECT()
	nb.ListPortGroups(gomock.Any()).Return([]ovnnb.PortGroup{
		{Name: oldGroup, Ports: []string{port0 + "-uuid", port1 + "-uuid"}}, {Name: newGroup},
	}, nil)
	nb.GetLogicalSwitchPort(gomock.Any(), true).DoAndReturn(func(port string, _ bool) (*ovnnb.LogicalSwitchPort, error) {
		if moved == "" {
			other := otherPod[port]
			moved = ovs.PodNameToPortName(other, "default", util.OvnProvider)
			require.NoError(t, fc.fakeInformers.podInformer.Informer().GetIndexer().Update(newPod(other, "node-b")))
		}
		return &ovnnb.LogicalSwitchPort{UUID: port + "-uuid"}, nil
	}).Times(2)
	nb.PortGroupRemovePorts(oldGroup, gomock.Any()).DoAndReturn(func(_ string, port ...string) error {
		require.Equal(t, []string{moved}, port)
		return nil
	})
	nb.PortGroupAddPorts(gomock.Any(), gomock.Any()).DoAndReturn(func(group string, port ...string) error {
		require.Len(t, port, 1)
		members[port[0]] = group
		return nil
	}).Times(2)

	require.NoError(t, fc.fakeController.syncDistributedSubnetPortGroupMembers(subnet))
	require.Equal(t, newGroup, members[moved])
	require.Len(t, members, 2)
}

func Test_isOvnSubnet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		subnet *kubeovnv1.Subnet
		want   bool
	}{
		{
			name:   "nil subnet returns false",
			subnet: nil,
			want:   false,
		},
		{
			name: "empty provider defaults to OVN",
			subnet: &kubeovnv1.Subnet{
				Spec: kubeovnv1.SubnetSpec{Provider: ""},
			},
			want: true,
		},
		{
			name: "explicit OVN provider",
			subnet: &kubeovnv1.Subnet{
				Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
			},
			want: true,
		},
		{
			name: "non-OVN provider",
			subnet: &kubeovnv1.Subnet{
				Spec: kubeovnv1.SubnetSpec{Provider: "external.provider"},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isOvnSubnet(tc.subnet))
		})
	}
}

func Test_checkSubnetConflict(t *testing.T) {
	t.Parallel()

	existingSubnet := &kubeovnv1.Subnet{
		Name: "existing-subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24",
			Vpc:       util.DefaultVpc,
		},
	}

	t.Run("CIDR overlap should return error", func(t *testing.T) {
		newSubnet := &kubeovnv1.Subnet{
			Name: "new-subnet",
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "10.0.0.0/16",
				Vpc:       util.DefaultVpc,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{existingSubnet, newSubnet},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(newSubnet)
		require.Error(t, err, "checkSubnetConflict should return error for overlapping CIDRs")
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("PolicyRoutingTableID conflict should return error", func(t *testing.T) {
		existingWithEgress := &kubeovnv1.Subnet{
			Name: "existing-egress",
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock:             "10.1.0.0/24",
				Vpc:                   util.DefaultVpc,
				ExternalEgressGateway: "1.2.3.4",
				PolicyRoutingTableID:  100,
			},
		}
		newWithEgress := &kubeovnv1.Subnet{
			Name: "new-egress",
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock:             "10.2.0.0/24",
				Vpc:                   util.DefaultVpc,
				ExternalEgressGateway: "5.6.7.8",
				PolicyRoutingTableID:  100,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{existingWithEgress, newWithEgress},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(newWithEgress)
		require.Error(t, err, "checkSubnetConflict should return error for conflicting PolicyRoutingTableID")
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("node address conflict should return error", func(t *testing.T) {
		nodeSubnet := &kubeovnv1.Subnet{
			Name: "node-conflict-subnet",
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "192.168.1.0/24",
				Vpc:       util.DefaultVpc,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{nodeSubnet},
			Nodes: []*corev1.Node{{
				Name: "test-node",
				Status: corev1.NodeStatus{
					Addresses: []corev1.NodeAddress{{
						Type:    corev1.NodeInternalIP,
						Address: "192.168.1.10",
					}},
				},
			}},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(nodeSubnet)
		require.Error(t, err, "checkSubnetConflict should return error for node address conflict")
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("no conflict should return nil", func(t *testing.T) {
		noConflictSubnet := &kubeovnv1.Subnet{
			Name: "no-conflict",
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "172.16.0.0/24",
				Vpc:       util.DefaultVpc,
			},
		}

		fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: []*kubeovnv1.Subnet{existingSubnet, noConflictSubnet},
		})
		require.NoError(t, err)

		err = fakeCtrl.fakeController.checkSubnetConflict(noConflictSubnet)
		require.NoError(t, err)
	})
}

func Test_validateSubnetVlan(t *testing.T) {
	t.Parallel()

	pn := &kubeovnv1.ProviderNetwork{
		Name: "test-pn",
		Status: kubeovnv1.ProviderNetworkStatus{
			Vlans: []string{"ready-vlan"},
		},
	}
	conflictVlan := &kubeovnv1.Vlan{
		Name:   "conflict-vlan",
		Spec:   kubeovnv1.VlanSpec{ID: 100, Provider: "test-pn"},
		Status: kubeovnv1.VlanStatus{Conflict: true},
	}
	readyVlan := &kubeovnv1.Vlan{
		Name:   "ready-vlan",
		Spec:   kubeovnv1.VlanSpec{ID: 200, Provider: "test-pn"},
		Status: kubeovnv1.VlanStatus{Conflict: false},
	}
	unprocessedVlan := &kubeovnv1.Vlan{
		Name:   "unprocessed-vlan",
		Spec:   kubeovnv1.VlanSpec{ID: 300, Provider: "test-pn"},
		Status: kubeovnv1.VlanStatus{Conflict: false}, // same as ready, but NOT in pn.Status.Vlans
	}
	emptyProviderVlan := &kubeovnv1.Vlan{
		Name: "empty-provider-vlan",
		Spec: kubeovnv1.VlanSpec{ID: 400, Provider: ""}, // not yet defaulted by vlan handler
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vlans:            []*kubeovnv1.Vlan{conflictVlan, readyVlan, unprocessedVlan, emptyProviderVlan},
		ProviderNetworks: []*kubeovnv1.ProviderNetwork{pn},
	})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController

	t.Run("conflict vlan is rejected", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			Name: "test-subnet",
			Spec: kubeovnv1.SubnetSpec{Vlan: "conflict-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "conflict")
	})

	t.Run("ready vlan passes validation", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			Name: "test-subnet",
			Spec: kubeovnv1.SubnetSpec{Vlan: "ready-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.NoError(t, err)
	})

	t.Run("unprocessed vlan defers subnet processing", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			Name: "test-subnet",
			Spec: kubeovnv1.SubnetSpec{Vlan: "unprocessed-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
		require.ErrorIs(t, err, errVlanNotReady)
	})

	t.Run("empty provider vlan is not ready", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			Name: "test-subnet",
			Spec: kubeovnv1.SubnetSpec{Vlan: "empty-provider-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
		require.ErrorIs(t, err, errVlanNotReady)
	})

	t.Run("missing vlan returns error", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			Name: "test-subnet",
			Spec: kubeovnv1.SubnetSpec{Vlan: "nonexistent-vlan"},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.Error(t, err)
	})

	t.Run("empty vlan passes validation", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			Name: "test-subnet",
			Spec: kubeovnv1.SubnetSpec{Vlan: ""},
		}
		err := ctrl.validateSubnetVlan(subnet)
		require.NoError(t, err)
	})
}

func Test_handleMcastQuerierChange(t *testing.T) {
	t.Parallel()

	subnetName := "test-mcast-subnet"
	lspName := fmt.Sprintf(util.McastQuerierName, subnetName)
	querierIP := "10.16.0.100"
	querierMAC := "00:00:00:ab:cd:ef"

	t.Run("enable multicast snoop successfully", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name:   subnetName,
			Spec:   kubeovnv1.SubnetSpec{EnableMulticastSnoop: true},
			Status: kubeovnv1.SubnetStatus{McastQuerierIP: querierIP, McastQuerierMAC: querierMAC},
		}

		mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnetName, lspName, querierIP, querierMAC, lspName, metav1.NamespaceDefault, false, "", "", false, nil, "").Return(nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationInsert, gomock.Any()).Return(nil)

		err := ctrl.handleMcastQuerierChange(subnet)
		require.NoError(t, err)
	})

	t.Run("enable multicast snoop create lsp fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name:   subnetName,
			Spec:   kubeovnv1.SubnetSpec{EnableMulticastSnoop: true},
			Status: kubeovnv1.SubnetStatus{McastQuerierIP: querierIP, McastQuerierMAC: querierMAC},
		}

		mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnetName, lspName, querierIP, querierMAC, lspName, metav1.NamespaceDefault, false, "", "", false, nil, "").Return(errors.New("create lsp failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "create lsp failed")
	})

	t.Run("enable multicast snoop update other config fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name:   subnetName,
			Spec:   kubeovnv1.SubnetSpec{EnableMulticastSnoop: true},
			Status: kubeovnv1.SubnetStatus{McastQuerierIP: querierIP, McastQuerierMAC: querierMAC},
		}

		mockOvnClient.EXPECT().CreateLogicalSwitchPort(subnetName, lspName, querierIP, querierMAC, lspName, metav1.NamespaceDefault, false, "", "", false, nil, "").Return(nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationInsert, gomock.Any()).Return(errors.New("update config failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "update config failed")
	})

	t.Run("disable multicast snoop successfully", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		lss := []ovnnb.LogicalSwitch{{
			Name: subnetName,
			OtherConfig: map[string]string{
				"mcast_snoop":   "true",
				"mcast_querier": "true",
				"mcast_ip4_src": querierIP,
				"mcast_eth_src": querierMAC,
			},
		}}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(lss, nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationDelete, gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName).Return(nil)

		err := ctrl.handleMcastQuerierChange(subnet)
		require.NoError(t, err)
	})

	t.Run("disable multicast snoop list logical switch fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(nil, errors.New("list failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "list failed")
	})

	// logical switch not found: cleanup is unnecessary, should return nil to avoid infinite requeue
	t.Run("disable multicast snoop logical switch not found skips cleanup", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return([]ovnnb.LogicalSwitch{}, nil)

		err := ctrl.handleMcastQuerierChange(subnet)
		require.NoError(t, err)
	})

	t.Run("disable multicast snoop delete other config fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		lss := []ovnnb.LogicalSwitch{{
			Name:        subnetName,
			OtherConfig: map[string]string{},
		}}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(lss, nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationDelete, gomock.Any()).Return(errors.New("delete config failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "delete config failed")
	})

	t.Run("disable multicast snoop delete lsp fails", func(t *testing.T) {
		fakeController := newFakeController(t)
		ctrl := fakeController.fakeController
		mockOvnClient := fakeController.mockOvnClient

		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{EnableMulticastSnoop: false},
		}

		lss := []ovnnb.LogicalSwitch{{
			Name:        subnetName,
			OtherConfig: map[string]string{},
		}}

		mockOvnClient.EXPECT().ListLogicalSwitch(false, gomock.Any()).Return(lss, nil)
		mockOvnClient.EXPECT().LogicalSwitchUpdateOtherConfig(subnetName, ovsdb.MutateOperationDelete, gomock.Any()).Return(nil)
		mockOvnClient.EXPECT().DeleteLogicalSwitchPort(lspName).Return(errors.New("delete lsp failed"))

		err := ctrl.handleMcastQuerierChange(subnet)
		require.Error(t, err)
		require.Contains(t, err.Error(), "delete lsp failed")
	})
}

func TestRecordSubnetGatewayMACRetriesAfterFailedPatch(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "subnet-gw-mac",
		Spec: kubeovnv1.SubnetSpec{Vpc: util.DefaultVpc, CIDRBlock: "10.20.0.0/24", Gateway: "10.20.0.1"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	ctrl := fc.fakeController
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))

	const routerPortName = "lrp-subnet-gw-mac"
	const gatewayMAC = "00:00:00:00:00:09"
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort(routerPortName, true).
		Return(&ovnnb.LogicalRouterPort{MAC: gatewayMAC}, nil).Times(2)

	patchErr := errors.New("status patch failed")
	failNext := true
	ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset).PrependReactor("patch", "subnets", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" || !failNext {
			return false, nil, nil
		}
		failNext = false
		return true, nil, patchErr
	})

	require.ErrorIs(t, ctrl.recordSubnetGatewayMAC(subnet, routerPortName), patchErr)
	require.Empty(t, subnet.Status.GatewayMAC)

	require.NoError(t, ctrl.recordSubnetGatewayMAC(subnet, routerPortName))
	require.Equal(t, gatewayMAC, subnet.Status.GatewayMAC)

	got, err := ctrl.config.KubeOvnClient.KubeovnV1().Subnets().Get(context.Background(), subnet.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, gatewayMAC, got.Status.GatewayMAC)
}

// Vips are counted by their subnet label only: the ip_reserved label, which used to
// exclude vips assigned to a pod, no longer has any effect since v1.17.
func TestCalculateUsingIPsCountsVips(t *testing.T) {
	subnet := &kubeovnv1.Subnet{
		Name: "subnet-a",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/24", Provider: util.OvnProvider},
	}
	vips := []*kubeovnv1.Vip{
		{
			// created by this controller: no ip_reserved label at all
			Name:   "aap",
			Labels: map[string]string{util.SubnetNameLabel: subnet.Name},
			Spec:   kubeovnv1.VipSpec{Subnet: subnet.Name},
		},
		{
			// upgraded cluster: label kept from v1.16, no longer read by anything
			Name:   "legacy-free",
			Labels: map[string]string{util.SubnetNameLabel: subnet.Name, util.IPReservedLabel: ""},
			Spec:   kubeovnv1.VipSpec{Subnet: subnet.Name},
		},
		{
			// upgraded cluster: still labelled as reserved by a pre-v1.17 pod. It holds an
			// address of its own once that pod is gone, so it must be counted as well.
			Name:   "legacy-reserved",
			Labels: map[string]string{util.SubnetNameLabel: subnet.Name, util.IPReservedLabel: "busybox.default"},
			Spec:   kubeovnv1.VipSpec{Subnet: subnet.Name},
		},
		{
			Name:   "other-subnet",
			Labels: map[string]string{util.SubnetNameLabel: "subnet-b"},
			Spec:   kubeovnv1.VipSpec{Subnet: "subnet-b"},
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{subnet},
		Vips:    vips,
	})
	require.NoError(t, err)

	podUsedIPs := []*kubeovnv1.IP{{
		Name: "busybox.default",
		Spec: kubeovnv1.IPSpec{Subnet: subnet.Name, IPAddress: "10.0.0.10"},
	}}

	using, err := fc.fakeController.calculateUsingIPs(subnet, podUsedIPs, nil)
	require.NoError(t, err)
	// 1 pod + the 3 vips of subnet-a, the vip of another subnet excluded
	require.Equal(t, int64(4), using.Int64())
}
