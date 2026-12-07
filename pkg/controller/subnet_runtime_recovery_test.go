package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestSubnetRuntimeRecoveryWaitsForStartup(t *testing.T) {
	t.Parallel()

	controller := &Controller{}
	controller.beginSubnetRuntimeRecovery()
	result := make(chan error, 1)
	go func() { result <- controller.WaitForSubnetRuntimeRecovery(context.Background()) }()

	select {
	case err := <-result:
		t.Fatalf("recovery gate opened before startup completed: %v", err)
	case <-time.After(10 * time.Millisecond):
	}

	controller.finishSubnetRuntimeRecovery()
	require.NoError(t, <-result)
	require.NoError(t, controller.WaitForSubnetRuntimeRecovery(t.Context()))
}

func TestSubnetRuntimeRecoveryHonorsCanceledContext(t *testing.T) {
	t.Parallel()

	controller := &Controller{}
	controller.beginSubnetRuntimeRecovery()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, controller.WaitForSubnetRuntimeRecovery(ctx), context.Canceled)
}

func TestSubnetRuntimeRecoveryFinishIsIdempotent(t *testing.T) {
	t.Parallel()

	controller := &Controller{}
	controller.beginSubnetRuntimeRecovery()
	controller.finishSubnetRuntimeRecovery()
	controller.finishSubnetRuntimeRecovery()
	require.NoError(t, controller.WaitForSubnetRuntimeRecovery(t.Context()))
}

func TestRecoverSubnetRuntimeRestoresSubnetAndU2OAddress(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/29",
			Gateway:   "10.0.0.1",
			Vpc:       "ovn-cluster",
		},
		Status: kubeovnv1.SubnetStatus{
			U2OInterconnectionIP:  "10.0.0.2",
			U2OInterconnectionMAC: "00:00:00:00:00:22",
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()

	require.NoError(t, controller.RecoverSubnetRuntime(t.Context(), subnet))
	_, _, mac, err := controller.ipam.GetStaticAddress(
		"u2o-interconnection.ovn-cluster.subnet",
		"ovn-cluster-subnet",
		subnet.Status.U2OInterconnectionIP,
		new(subnet.Status.U2OInterconnectionMAC),
		subnet.Name,
		false,
	)
	require.NoError(t, err)
	require.Equal(t, subnet.Status.U2OInterconnectionMAC, mac)

	address, _, _, err := controller.ipam.GetRandomAddress("pod", "pod-nic", nil, subnet.Name, "", nil, true)
	require.NoError(t, err)
	require.NotEqual(t, subnet.Status.U2OInterconnectionIP, address)
}

func TestReconcileSubnetRuntimeRejectsClosedAllocationGate(t *testing.T) {
	t.Parallel()

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()
	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/29", Gateway: "10.0.0.1"},
	}

	require.ErrorIs(t, controller.ReconcileSubnetRuntimeWithGate(t.Context(), subnet, false), ErrSubnetRuntimeAllocationNotAllowed)
	_, _, _, err = controller.ipam.GetRandomAddress("pod", "pod-nic", nil, subnet.Name, "", nil, true)
	require.ErrorIs(t, err, ipam.ErrNoSubnet)
}

func TestReconcileSubnetRuntimeRejectsReplacementBeforeCleanup(t *testing.T) {
	t.Parallel()

	deleting := metav1.Now()
	snapshot := &kubeovnv1.Subnet{
		Name:              "subnet",
		UID:               "deleted-uid",
		Generation:        1,
		DeletionTimestamp: &deleting,
	}
	replacement := snapshot.DeepCopy()
	replacement.UID = "replacement-uid"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{replacement}})
	require.NoError(t, err)

	err = fc.fakeController.ReconcileSubnetRuntimeWithGate(t.Context(), snapshot, false)
	require.True(t, k8serrors.IsConflict(err), err)
}

func TestReconcileSubnetRuntimeStopsWhenReplacementAppearsBeforeCleanup(t *testing.T) {
	t.Parallel()

	deleting := metav1.Now()
	snapshot := &kubeovnv1.Subnet{
		Name:              "subnet",
		UID:               "deleted-uid",
		Generation:        1,
		DeletionTimestamp: &deleting,
	}
	replacement := snapshot.DeepCopy()
	replacement.UID = "replacement-uid"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{replacement}})
	require.NoError(t, err)
	client := fc.fakeController.config.KubeOvnClient.(*kubeovnfake.Clientset)
	gets := 0
	client.PrependReactor("get", "subnets", func(ktesting.Action) (bool, runtime.Object, error) {
		gets++
		if gets == 1 {
			return true, nil, k8serrors.NewNotFound(kubeovnv1.Resource("subnets"), snapshot.Name)
		}
		return false, nil, nil
	})

	err = fc.fakeController.ReconcileSubnetRuntimeWithGate(t.Context(), snapshot, false)
	require.True(t, k8serrors.IsConflict(err), err)
	require.Equal(t, 2, gets)
}

func TestRecoverSubnetRuntimeStopsBeforeIPAMWhenFenceFails(t *testing.T) {
	t.Parallel()

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()
	fenceErr := context.Canceled
	require.NoError(t, controller.SetSubnetRuntimeFence(func(context.Context) error { return fenceErr }))

	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/29", Gateway: "10.0.0.1"},
	}
	require.ErrorIs(t, controller.RecoverSubnetRuntime(t.Context(), subnet), fenceErr)
	_, _, _, err = controller.ipam.GetRandomAddress("pod", "pod-nic", nil, subnet.Name, "", nil, true)
	require.ErrorIs(t, err, ipam.ErrNoSubnet)
}

func TestRecoverSubnetRuntimeStopsBeforeU2OWhenFenceExpires(t *testing.T) {
	t.Parallel()

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()
	fenceErr := context.Canceled
	fenceChecks := 0
	require.NoError(t, controller.SetSubnetRuntimeFence(func(context.Context) error {
		fenceChecks++
		if fenceChecks > 1 {
			return fenceErr
		}
		return nil
	}))

	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/29",
			Gateway:   "10.0.0.1",
			Vpc:       "ovn-cluster",
		},
		Status: kubeovnv1.SubnetStatus{
			U2OInterconnectionIP:  "10.0.0.2",
			U2OInterconnectionMAC: "00:00:00:00:00:22",
		},
	}
	require.ErrorIs(t, controller.RecoverSubnetRuntime(t.Context(), subnet), fenceErr)
	require.NotContains(t, controller.ipam.Subnets, subnet.Name)
	_, _, _, allocated := controller.ipam.GetPodAddressByNic(
		"u2o-interconnection.ovn-cluster.subnet",
		"ovn-cluster-subnet",
		subnet.Name,
	)
	require.False(t, allocated)
}

func TestRecoverSubnetRuntimeFailsClosedWithoutU2OMAC(t *testing.T) {
	t.Parallel()

	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("ovn-cluster-subnet", true).Return(nil, nil)

	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/29",
			Gateway:   "10.0.0.1",
			Vpc:       "ovn-cluster",
		},
		Status: kubeovnv1.SubnetStatus{U2OInterconnectionIP: "10.0.0.2"},
	}
	require.ErrorContains(t, controller.RecoverSubnetRuntime(t.Context(), subnet), "MAC is unavailable")
	require.NotContains(t, controller.ipam.Subnets, subnet.Name)
}

func TestReconcileSubnetChecksFenceBeforeIPAM(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock:   "10.0.0.0/29",
			Gateway:     "10.0.0.1",
			Provider:    util.OvnProvider,
			Vpc:         util.DefaultVpc,
			GatewayType: kubeovnv1.GWDistributedType,
			EnableLb:    new(false),
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()
	fenceErr := context.Canceled
	fenceChecks := 0
	require.NoError(t, controller.SetSubnetRuntimeFence(func(context.Context) error {
		fenceChecks++
		if fenceChecks > 3 {
			return fenceErr
		}
		return nil
	}))
	require.ErrorIs(t, controller.reconcileSubnetObject(t.Context(), subnet), fenceErr)
	require.NotContains(t, controller.ipam.Subnets, subnet.Name)
}

func TestInitIPAMSubnetWriterFailsClosedBeforeU2ORegistration(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/29",
			Gateway:   "10.0.0.1",
			Vpc:       "ovn-cluster",
		},
		Status: kubeovnv1.SubnetStatus{U2OInterconnectionIP: "10.0.0.2"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.config.ControllerRuntimeMode = ControllerRuntimeModeSubnetWriter
	controller.ipam = ipam.NewIPAM()
	fc.mockOvnClient.EXPECT().GetLogicalRouterPort("ovn-cluster-subnet", true).Return(nil, nil)

	require.ErrorContains(t, controller.InitIPAM(), "MAC is unavailable")
	require.NotContains(t, controller.ipam.Subnets, subnet.Name)
}

func TestInitIPAMReusesPersistedU2OMACInLegacyMode(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "subnet",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/29",
			Gateway:   "10.0.0.1",
			Vpc:       "ovn-cluster",
		},
		Status: kubeovnv1.SubnetStatus{
			U2OInterconnectionIP:  "10.0.0.2",
			U2OInterconnectionMAC: "00:00:00:00:00:22",
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()

	require.NoError(t, controller.InitIPAM())
	_, _, mac, allocated := controller.ipam.GetPodAddressByNic(
		"u2o-interconnection.ovn-cluster.subnet",
		"ovn-cluster-subnet",
		subnet.Name,
	)
	require.True(t, allocated)
	require.Equal(t, subnet.Status.U2OInterconnectionMAC, mac)
}

func TestInitIPAMLegacyModeToleratesSubnetRegistrationFailure(t *testing.T) {
	t.Parallel()

	subnet := &kubeovnv1.Subnet{
		Name: "invalid-dual-subnet",
		UID:  "subnet-uid",
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/29,fd00::/64",
		},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	controller := fc.fakeController
	controller.ipam = ipam.NewIPAM()

	// Legacy startup logs a transiently invalid Subnet and continues. The
	// failed registration must not be followed by a fatal UID bind against a
	// Subnet that was never admitted to IPAM.
	require.NoError(t, controller.InitIPAM())
	require.NotContains(t, controller.ipam.Subnets, subnet.Name)
}

func TestInitIPAMSubnetWriterRestoresOwnedQuerierBeforeStatus(t *testing.T) {
	t.Parallel()
	for _, wantOwned := range []bool{true, false} {
		t.Run(fmt.Sprintf("owned=%t", wantOwned), func(t *testing.T) {
			t.Parallel()
			subnet := &kubeovnv1.Subnet{
				Name: "subnet", UID: "subnet-uid",
				Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/29", Gateway: "10.0.0.1", EnableMulticastSnoop: true},
			}
			name := fmt.Sprintf(util.McastQuerierName, subnet.Name)
			querier := &kubeovnv1.IP{
				Name:            name,
				OwnerReferences: []metav1.OwnerReference{{Kind: util.KindSubnet, Name: subnet.Name, UID: subnet.UID}},
				Spec:            kubeovnv1.IPSpec{PodName: name, Subnet: subnet.Name, IPAddress: "10.0.0.2", MacAddress: "00:00:00:00:00:22"},
			}
			if !wantOwned {
				querier.OwnerReferences[0].UID = "previous-subnet"
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: []*kubeovnv1.Subnet{subnet}, IPs: []*kubeovnv1.IP{querier},
			})
			require.NoError(t, err)
			c := fc.fakeController
			c.config.ControllerRuntimeMode = ControllerRuntimeModeSubnetWriter
			c.ipam = ipam.NewIPAM()
			require.NoError(t, c.InitIPAM())
			v4, _, mac, found := c.ipam.GetPodAddressByNic(name, name, subnet.Name)
			require.Equal(t, wantOwned, found)
			if wantOwned {
				require.Equal(t, querier.Spec.IPAddress, v4)
				require.Equal(t, querier.Spec.MacAddress, mac)
			}
		})
	}
}

func TestRuntimeSubnetAuxiliaryIPDeleteChecksOwnerAndRevision(t *testing.T) {
	t.Parallel()
	subnet := &kubeovnv1.Subnet{Name: "subnet", UID: "subnet-uid"}
	name := fmt.Sprintf(util.U2OInterconnName, "vpc", subnet.Name)
	for _, owned := range []bool{true, false} {
		t.Run(fmt.Sprintf("owned=%t", owned), func(t *testing.T) {
			t.Parallel()
			ip := &kubeovnv1.IP{
				Name: name, UID: "ip-uid", ResourceVersion: "7",
				OwnerReferences: []metav1.OwnerReference{{Kind: util.KindSubnet, Name: subnet.Name, UID: subnet.UID}},
				Spec:            kubeovnv1.IPSpec{PodName: name, Subnet: subnet.Name},
			}
			if !owned {
				ip.OwnerReferences[0].UID = "replacement-subnet"
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
			require.NoError(t, err)
			c := fc.fakeController
			api := c.config.KubeOvnClient.(*kubeovnfake.Clientset)
			deletes := 0
			api.PrependReactor("delete", "ips", func(action ktesting.Action) (bool, runtime.Object, error) {
				deletes++
				options := action.(ktesting.DeleteAction).GetDeleteOptions()
				require.Equal(t, &metav1.Preconditions{UID: new(ip.UID), ResourceVersion: new(ip.ResourceVersion)}, options.Preconditions)
				return true, nil, k8serrors.NewConflict(kubeovnv1.Resource("ips"), ip.Name, errors.New("IP was replaced"))
			})
			err = c.deleteSubnetAuxiliaryIP(t.Context(), subnet, ip.Name, true)
			if owned {
				require.True(t, k8serrors.IsConflict(err), err)
				require.Equal(t, 1, deletes)
			} else {
				require.ErrorContains(t, err, "is not owned by Subnet")
				require.Zero(t, deletes)
			}
		})
	}
}

func TestInitIPAMSubnetWriterUsesPublishedU2OBeforeStatus(t *testing.T) {
	t.Parallel()
	for _, statusIP := range []string{"", "10.0.0.3"} {
		t.Run("previous status "+statusIP, func(t *testing.T) {
			t.Parallel()
			subnet := &kubeovnv1.Subnet{
				Name: "subnet", UID: "subnet-uid",
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock: "10.0.0.0/29", Gateway: "10.0.0.1", Vpc: "ovn-cluster", Protocol: kubeovnv1.ProtocolIPv4,
					U2OInterconnection: true, U2OInterconnectionIP: "10.0.0.2",
				},
				Status: kubeovnv1.SubnetStatus{U2OInterconnectionIP: statusIP},
			}
			name, nic := "u2o-interconnection.ovn-cluster.subnet", "ovn-cluster-subnet"
			ip := &kubeovnv1.IP{
				Name: name, OwnerReferences: []metav1.OwnerReference{{Kind: util.KindSubnet, Name: subnet.Name, UID: subnet.UID}},
				Spec: kubeovnv1.IPSpec{PodName: name, Subnet: subnet.Name, IPAddress: subnet.Spec.U2OInterconnectionIP, MacAddress: "00:00:00:00:00:22"},
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, IPs: []*kubeovnv1.IP{ip}})
			require.NoError(t, err)
			c := fc.fakeController
			c.config.ControllerRuntimeMode = ControllerRuntimeModeSubnetWriter
			c.ipam = ipam.NewIPAM()
			require.NoError(t, c.InitIPAM())
			require.NoError(t, c.RecoverSubnetRuntime(t.Context(), subnet))
			v4, _, mac, found := c.ipam.GetPodAddressByNic(name, nic, subnet.Name)
			require.True(t, found)
			require.Equal(t, ip.Spec.IPAddress, v4)
			require.Equal(t, ip.Spec.MacAddress, mac)
			c.subnetRuntimeIPAMAddressWriter = func(_ context.Context, _ *kubeovnv1.Subnet, request SubnetRuntimeIPAMAddressRequest) (SubnetRuntimeIPAMAddressResult, error) {
				require.Equal(t, SubnetRuntimeIPAMAllocateAddressOperation, request.Operation)
				require.Equal(t, v4, request.RequestedIP)
				return SubnetRuntimeIPAMAddressResult{V4: v4, MAC: mac}, nil
			}
			_, _, _, err = c.acquireU2OIPWithContext(t.Context(), subnet, name, nic)
			require.NoError(t, err)
			require.Equal(t, v4, subnet.Status.U2OInterconnectionIP)
			require.Equal(t, mac, subnet.Status.U2OInterconnectionMAC)
		})
	}
}

func TestRuntimeSubnetAuxiliaryIPPublicationKeepsUncertainAllocation(t *testing.T) {
	t.Parallel()
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
			t.Parallel()
			subnet := &kubeovnv1.Subnet{Name: "subnet", UID: "subnet-uid"}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}})
			require.NoError(t, err)
			c := fc.fakeController
			c.subnetRuntimeIPAMAddressWriter = func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeIPAMAddressRequest) (SubnetRuntimeIPAMAddressResult, error) {
				t.Fatal("uncertain publication must keep the allocation")
				return SubnetRuntimeIPAMAddressResult{}, nil
			}
			api := c.config.KubeOvnClient.(*kubeovnfake.Clientset)
			timeout := k8serrors.NewTimeoutError("lost IP creation response", 0)
			api.PrependReactor("create", "ips", func(action ktesting.Action) (bool, runtime.Object, error) {
				if committed {
					created := action.(ktesting.CreateAction).GetObject()
					require.NoError(t, api.Tracker().Create(action.GetResource(), created, ""))
				}
				return true, nil, timeout
			})
			name := fmt.Sprintf(util.McastQuerierName, subnet.Name)
			err = c.publishSubnetAuxiliaryIP(t.Context(), subnet, name, name, SubnetRuntimeIPAMAddressResult{V4: "10.0.0.2", MAC: "00:00:00:00:00:22"}, true)
			if committed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, timeout)
			}
		})
	}
}

func TestMatchesRequestedU2OIP(t *testing.T) {
	t.Parallel()
	const v4, v6 = "10.0.0.2", "fd00::2"
	require.True(t, matchesRequestedU2OIP(v4, v4, v6))
	require.True(t, matchesRequestedU2OIP("fd00:0:0:0:0:0:0:2", v4, v6))
	require.True(t, matchesRequestedU2OIP("fd00:0:0:0:0:0:0:2,10.0.0.2", v4, v6))
	require.False(t, matchesRequestedU2OIP("10.0.0.3,fd00::2", v4, v6))
}

func TestRestoreSubnetRuntimeUnpublishedU2O(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"no previous IP", "previous owned IP", "foreign IP", "allocated to another port"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			subnet := &kubeovnv1.Subnet{
				Name: "subnet", UID: "subnet-uid", Generation: 3,
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock: "10.0.0.0/29", Gateway: "10.0.0.1", Vpc: "ovn-cluster", Protocol: kubeovnv1.ProtocolIPv4,
					U2OInterconnection: true, U2OInterconnectionIP: "10.0.0.2",
				},
			}
			name, nic := "u2o-interconnection.ovn-cluster.subnet", "ovn-cluster-subnet"
			var ips []*kubeovnv1.IP
			if mode != "no previous IP" {
				ips = []*kubeovnv1.IP{{
					Name: name, OwnerReferences: []metav1.OwnerReference{*subnetOwnerReference(subnet)},
					Spec: kubeovnv1.IPSpec{PodName: name, Subnet: subnet.Name, IPAddress: "10.0.0.3", MacAddress: "00:00:00:00:00:33"},
				}}
				if mode == "foreign IP" {
					ips[0].OwnerReferences[0].UID = "replacement-subnet"
				}
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, IPs: ips})
			require.NoError(t, err)
			c := fc.fakeController
			c.config.ControllerRuntimeMode = ControllerRuntimeModeSubnetWriter
			c.ipam = ipam.NewIPAM()
			require.NoError(t, c.InitIPAM())
			address := SubnetRuntimeIPAMAddressResult{V4: "10.0.0.2", MAC: "00:00:00:00:00:22"}
			if mode == "allocated to another port" {
				_, _, _, err := c.ipam.GetStaticAddress("pod", "pod-nic", address.V4, nil, subnet.Name, true)
				require.NoError(t, err)
			}
			owner := SubnetRuntimeIPAMOwner{Token: 7, SubnetUID: string(subnet.UID), Generation: subnet.Generation, ResourceVersion: "4", WriterEpoch: "old-epoch"}
			err = c.RestoreSubnetRuntimeAuxiliaryIP(t.Context(), subnet, name, nic, address, owner)
			v4, _, mac, found := c.ipam.GetPodAddressByNic(name, nic, subnet.Name)
			switch mode {
			case "foreign IP":
				require.ErrorIs(t, err, ipam.ErrAddressOwnershipChanged)
				require.False(t, found)
			case "allocated to another port":
				require.ErrorIs(t, err, ipam.ErrConflict)
				require.True(t, found)
				require.Equal(t, ips[0].Spec.IPAddress, v4)
			default:
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, address.V4, v4)
				require.Equal(t, address.MAC, mac)
				got, owned, err := c.ExistingSubnetRuntimeIPAMOwner(t.Context(), name, nic, subnet.Name)
				require.NoError(t, err)
				require.True(t, owned)
				require.Equal(t, owner, got)
			}
		})
	}
}

func TestTerminatingSubnetTombstoneReleasesQuerierAllocation(t *testing.T) {
	t.Parallel()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
	require.NoError(t, err)
	c := fc.fakeController
	subnet := &kubeovnv1.Subnet{Name: "deleted-subnet", UID: "subnet-uid", DeletionTimestamp: new(metav1.Now())}
	require.NoError(t, c.SetSubnetRuntimePhaseWriter(func(ctx context.Context, _ *kubeovnv1.Subnet, _ SubnetRuntimeDomainOperation, phase SubnetRuntimePhase, apply func(context.Context) error) error {
		require.Equal(t, SubnetRuntimeDeleteCleanupPhase, phase)
		return apply(ctx)
	}))
	releaseErr := errors.New("stop after querier release")
	c.subnetRuntimeIPAMAddressWriter = func(_ context.Context, got *kubeovnv1.Subnet, request SubnetRuntimeIPAMAddressRequest) (SubnetRuntimeIPAMAddressResult, error) {
		require.Equal(t, subnet.UID, got.UID)
		require.Equal(t, SubnetRuntimeIPAMReleaseAddressOperation, request.Operation)
		require.Equal(t, fmt.Sprintf(util.McastQuerierName, subnet.Name), request.NICName)
		return SubnetRuntimeIPAMAddressResult{}, releaseErr
	}
	require.ErrorIs(t, c.ReconcileSubnetRuntime(t.Context(), subnet), releaseErr)
}

func TestInitIPAMSubnetWriterToleratesQuerierOutsideResizedSubnet(t *testing.T) {
	t.Parallel()
	subnet := &kubeovnv1.Subnet{
		Name: "subnet", UID: "subnet-uid",
		Spec: kubeovnv1.SubnetSpec{CIDRBlock: "10.0.0.0/29", Gateway: "10.0.0.1", EnableMulticastSnoop: true},
	}
	name := fmt.Sprintf(util.McastQuerierName, subnet.Name)
	querier := &kubeovnv1.IP{
		Name: name, Spec: kubeovnv1.IPSpec{PodName: name, Subnet: subnet.Name, IPAddress: "10.0.0.12", MacAddress: "00:00:00:00:00:12"},
		OwnerReferences: []metav1.OwnerReference{{Kind: util.KindSubnet, Name: subnet.Name, UID: subnet.UID}},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{subnet}, IPs: []*kubeovnv1.IP{querier}})
	require.NoError(t, err)
	c := fc.fakeController
	c.config.ControllerRuntimeMode = ControllerRuntimeModeSubnetWriter
	c.ipam = ipam.NewIPAM()
	require.NoError(t, c.InitIPAM())
	_, _, _, found := c.ipam.GetPodAddressByNic(name, name, subnet.Name)
	require.False(t, found)
}
