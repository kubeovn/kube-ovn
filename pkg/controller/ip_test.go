package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func Test_handleUpdateIP_deletedSubnet(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	ip := &kubeovnv1.IP{
		Name:              "test-ip",
		DeletionTimestamp: &now,
		Finalizers:        []string{util.KubeOVNControllerFinalizer},
		Spec: kubeovnv1.IPSpec{
			Subnet:    "deleted-subnet",
			Namespace: "default",
			PodName:   "test-pod",
		},
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		IPs: []*kubeovnv1.IP{ip},
	})
	require.NoError(t, err)

	ctrl := fakeCtrl.fakeController

	// Shut down work queues to avoid goroutine leaks
	t.Cleanup(func() {
		ctrl.updateSubnetStatusQueue.ShutDown()
		ctrl.syncVirtualPortsQueue.ShutDown()
	})

	// The subnet "deleted-subnet" does not exist in the fake client.
	// This must not panic (previously caused NPE in isOvnSubnet).
	err = ctrl.handleUpdateIP("test-ip")
	require.NoError(t, err)

	// Verify the subnet status update was enqueued
	require.Equal(t, 1, ctrl.updateSubnetStatusQueue.Len())
}

func TestHandleUpdateIPFinalizerReleasesOnlyMatchingAllocation(t *testing.T) {
	const subnetName, owner, portName = "subnet-a", "default/vm", "vm.default"
	for _, tc := range []struct {
		name, recordedIP string
		wantRetained     bool
	}{
		{name: "matching allocation", recordedIP: "192.0.2.2"},
		{name: "changed allocation", recordedIP: "192.0.2.3", wantRetained: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const currentIP = "192.0.2.2"
			ip := &kubeovnv1.IP{
				Name: portName, DeletionTimestamp: new(metav1.Now()),
				Finalizers: []string{util.KubeOVNControllerFinalizer},
				Spec:       kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: subnetName, IPAddress: tc.recordedIP},
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
			require.NoError(t, err)
			ctrl := fc.fakeController
			require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))
			_, _, mac, err := ctrl.ipam.GetStaticAddress(owner, portName, currentIP, nil, subnetName, true)
			require.NoError(t, err)
			require.NoError(t, ctrl.handleUpdateIP(ip.Name))

			updated, err := ctrl.config.KubeOvnClient.KubeovnV1().IPs().Get(t.Context(), ip.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Empty(t, updated.Finalizers)
			v4, _, gotMAC, retained := ctrl.ipam.GetPodAddressByNic(owner, portName, subnetName)
			require.Equal(t, tc.wantRetained, retained)
			if tc.wantRetained {
				require.Equal(t, currentIP, v4)
				require.Equal(t, mac, gotMAC)
			}
		})
	}
}

func TestHandleUpdateIPFinalizerReleasesMcastQuerierAllocation(t *testing.T) {
	const subnetName = "subnet-a"
	portName := fmt.Sprintf(util.McastQuerierName, subnetName)
	ip := &kubeovnv1.IP{
		Name: portName, DeletionTimestamp: new(metav1.Now()),
		Finalizers: []string{util.KubeOVNControllerFinalizer},
		Spec:       kubeovnv1.IPSpec{PodName: portName, Namespace: metav1.NamespaceDefault, Subnet: subnetName, IPAddress: "192.0.2.2", MacAddress: "02:00:00:00:00:02"},
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		IPs:     []*kubeovnv1.IP{ip},
		Subnets: []*kubeovnv1.Subnet{{Name: subnetName, Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, CIDRBlock: "192.0.2.0/24", Gateway: "192.0.2.1"}}},
	})
	require.NoError(t, err)
	ctrl := fc.fakeController
	require.NoError(t, ctrl.ipam.AddOrUpdateSubnet(subnetName, "192.0.2.0/24", "192.0.2.1", nil))
	_, _, _, err = ctrl.ipam.GetStaticAddress(portName, portName, ip.Spec.IPAddress, &ip.Spec.MacAddress, subnetName, true)
	require.NoError(t, err)
	fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, true).Return(nil, nil)
	require.NoError(t, ctrl.handleUpdateIP(portName))

	updated, err := ctrl.config.KubeOvnClient.KubeovnV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, updated.Finalizers)
	_, _, _, found := ctrl.ipam.GetPodAddressByNic(portName, portName, subnetName)
	require.False(t, found)
}

func TestHandleUpdateIPFinalizerKeepsReplacementLogicalSwitchPort(t *testing.T) {
	for _, tc := range []struct {
		name, addresses string
	}{
		{name: "changed IPv4", addresses: "02:00:00:00:00:03 192.0.2.3"},
		{name: "added IPv6", addresses: "02:00:00:00:00:02 192.0.2.2 2001:db8::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const portName, subnetName, owner = "vm.default", "subnet-a", "default/vm"
			ip := &kubeovnv1.IP{
				Name: portName, DeletionTimestamp: new(metav1.Now()),
				Finalizers: []string{util.KubeOVNControllerFinalizer},
				Spec:       kubeovnv1.IPSpec{PodName: "vm", Namespace: "default", Subnet: subnetName, IPAddress: "192.0.2.2", MacAddress: "02:00:00:00:00:02"},
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				IPs:     []*kubeovnv1.IP{ip},
				Subnets: []*kubeovnv1.Subnet{{Name: subnetName, Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider}}},
			})
			require.NoError(t, err)
			fc.mockOvnClient.EXPECT().GetLogicalSwitchPort(portName, true).Return(&ovnnb.LogicalSwitchPort{
				Name: portName, Addresses: []string{tc.addresses}, ExternalIDs: map[string]string{"pod": owner},
			}, nil)
			require.NoError(t, fc.fakeController.handleUpdateIP(portName))
			updated, err := fc.fakeController.config.KubeOvnClient.KubeovnV1().IPs().Get(t.Context(), portName, metav1.GetOptions{})
			require.NoError(t, err)
			require.Empty(t, updated.Finalizers)
		})
	}
}

func TestEnqueueUpdateIPRecordsSubnetChangeEvent(t *testing.T) {
	oldIP := &kubeovnv1.IP{Name: "test-ip", Spec: kubeovnv1.IPSpec{Subnet: "subnet-a"}}
	newIP := oldIP.DeepCopy()
	newIP.Spec.Subnet = "subnet-b"
	recorder := record.NewFakeRecorder(1)
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	t.Cleanup(queue.ShutDown)
	controller := &Controller{recorder: recorder, updateSubnetStatusQueue: queue}

	controller.enqueueUpdateIP(oldIP, newIP)

	require.Equal(t, "Warning UpdateIPFailed ip test-ip subnet changed from subnet-a to subnet-b", requireRecorderEvent(t, recorder))
	require.Equal(t, 2, queue.Len())
	for _, expected := range []string{"subnet-a", "subnet-b"} {
		key, shutdown := queue.Get()
		require.False(t, shutdown)
		require.Equal(t, expected, key)
		queue.Done(key)
	}
}

func TestEnqueueUpdateIPNoOpDoesNotRecordFailureEvent(t *testing.T) {
	for _, ipv6 := range []string{"fd00::2", "FD00::2"} {
		t.Run(ipv6, func(t *testing.T) {
			oldIP := &kubeovnv1.IP{Name: "test-ip", Spec: kubeovnv1.IPSpec{V6IPAddress: ipv6}}
			newIP := oldIP.DeepCopy()
			newIP.Labels = map[string]string{"updated": "true"}
			recorder := record.NewFakeRecorder(1)
			controller := &Controller{recorder: recorder}

			controller.enqueueUpdateIP(oldIP, newIP)

			require.Empty(t, recorder.Events, "metadata-only updates must not emit failure events")
		})
	}
}

func TestHandleUpdateIPFinalizerFailureEvents(t *testing.T) {
	for _, name := range []string{"test-ip", "u2o-interconnection.subnet-a.vpc-a", "mcast-querier.subnet-a"} {
		t.Run(name, func(t *testing.T) {
			ip := &kubeovnv1.IP{
				Name: name, DeletionTimestamp: new(metav1.Now()),
				Finalizers: []string{util.KubeOVNControllerFinalizer},
				Spec:       kubeovnv1.IPSpec{Subnet: "deleted-subnet"},
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
			require.NoError(t, err)
			controller := fc.fakeController
			patchErr := errors.New("finalizer patch failed")
			controller.config.KubeOvnClient.(*kubeovnfake.Clientset).PrependReactor("patch", "ips", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, nil, patchErr
			})

			err = controller.handleUpdateIP(ip.Name)

			require.ErrorIs(t, err, patchErr)
			recorder := controller.recorder.(*record.FakeRecorder)
			if name == "test-ip" {
				require.Equal(t, "Warning UpdateIPFailed finalizer patch failed", requireRecorderEvent(t, recorder))
			} else {
				require.Empty(t, recorder.Events, "internal IP failures must not emit events")
			}
		})
	}
}

func TestCreateOrUpdateIPCRPersistsReplacementNodeOwner(t *testing.T) {
	t.Parallel()

	// a replacement node with the same name reuses the node ip CR: only the owner uid differs
	node := &corev1.Node{Name: "node-a", UID: "new-uid"}
	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Nodes: []*corev1.Node{node}})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController

	subnet := ctrl.config.NodeSwitch
	joinIP, mac := "100.64.0.5", "00:00:00:00:00:01"
	ip := &kubeovnv1.IP{
		Name:       util.NodeLspName(node.Name),
		Labels:     map[string]string{util.SubnetNameLabel: subnet, util.NodeNameLabel: node.Name, subnet: ""},
		Finalizers: []string{util.KubeOVNControllerFinalizer},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: corev1.SchemeGroupVersion.String(), Kind: util.KindNode, Name: node.Name, UID: "old-uid",
		}},
		Spec: kubeovnv1.IPSpec{
			PodName: node.Name, NodeName: node.Name, Subnet: subnet, IPAddress: joinIP, V4IPAddress: joinIP, MacAddress: mac,
			AttachIPs: []string{}, AttachMacs: []string{}, AttachSubnets: []string{},
		},
	}
	_, err = ctrl.config.KubeOvnClient.KubeovnV1().IPs().Create(context.Background(), ip, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, fakeCtrl.fakeInformers.ipInformer.Informer().GetIndexer().Add(ip))

	require.NoError(t, ctrl.createOrUpdateIPCR("", "", joinIP, mac, subnet, "", node.Name, ""))

	updated, err := ctrl.config.KubeOvnClient.KubeovnV1().IPs().Get(context.Background(), ip.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, updated.OwnerReferences, 1)
	require.Equal(t, node.UID, updated.OwnerReferences[0].UID, "the node ip CR must be owned by the replacement node")
}

func TestHandleAddReservedIPRecordsFailureEvent(t *testing.T) {
	t.Parallel()

	ip := &kubeovnv1.IP{Name: "test-ip"}
	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		IPs: []*kubeovnv1.IP{ip},
	})
	require.NoError(t, err)

	err = fakeCtrl.fakeController.handleAddReservedIP(ip.Name)

	require.EqualError(t, err, "subnet parameter cannot be empty")
	require.Equal(t, "Warning AddIPFailed subnet parameter cannot be empty", requireRecorderEvent(t, fakeCtrl.fakeController.recorder.(*record.FakeRecorder)))
}

func TestHandleUpdateIPRecordsFailureEvent(t *testing.T) {
	t.Parallel()

	now := metav1.Now()
	ip := &kubeovnv1.IP{
		Name:              "test-ip",
		DeletionTimestamp: &now,
		Finalizers:        []string{util.KubeOVNControllerFinalizer},
		Spec:              kubeovnv1.IPSpec{Subnet: "test-subnet"},
	}
	subnet := &kubeovnv1.Subnet{
		Name: ip.Spec.Subnet,
		Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
	}
	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		IPs:     []*kubeovnv1.IP{ip},
		Subnets: []*kubeovnv1.Subnet{subnet},
	})
	require.NoError(t, err)
	injectedErr := errors.New("get logical switch port failed")
	fakeCtrl.mockOvnClient.EXPECT().GetLogicalSwitchPort(ip.Name, true).Return(nil, injectedErr)

	err = fakeCtrl.fakeController.handleUpdateIP(ip.Name)

	require.ErrorIs(t, err, injectedErr)
	require.Equal(t, "Warning UpdateIPFailed "+injectedErr.Error(), requireRecorderEvent(t, fakeCtrl.fakeController.recorder.(*record.FakeRecorder)))
}

func TestEnqueueUpdateIPRecordsImmutableFieldChangeEvent(t *testing.T) {
	original := &kubeovnv1.IP{
		Name: "test-ip",
		Spec: kubeovnv1.IPSpec{
			Subnet:      "subnet-a",
			Namespace:   "default",
			PodName:     "pod-a",
			PodType:     util.KindStatefulSet,
			MacAddress:  "00:00:00:AA:BB:CC",
			V4IPAddress: "10.0.0.2",
			V6IPAddress: "fd00::2",
		},
	}
	tests := []struct {
		name    string
		mutate  func(*kubeovnv1.IP)
		message string
	}{
		{name: "namespace", mutate: func(ip *kubeovnv1.IP) { ip.Spec.Namespace = "other" }, message: "ip test-ip namespace can not change"},
		{name: "pod name", mutate: func(ip *kubeovnv1.IP) { ip.Spec.PodName = "pod-b" }, message: "ip test-ip podName can not change"},
		{name: "pod type", mutate: func(ip *kubeovnv1.IP) { ip.Spec.PodType = util.KindVirtualMachine }, message: "ip test-ip podType can not change"},
		{name: "MAC address", mutate: func(ip *kubeovnv1.IP) { ip.Spec.MacAddress = "00:00:00:DD:EE:FF" }, message: "ip test-ip macAddress can not change"},
		{name: "IPv4 address", mutate: func(ip *kubeovnv1.IP) { ip.Spec.V4IPAddress = "10.0.0.3" }, message: "ip test-ip v4IPAddress can not change"},
		{name: "uppercase IPv6 address", mutate: func(ip *kubeovnv1.IP) { ip.Spec.V6IPAddress = "FD00::2" }, message: "ip test-ip v6 ip address FD00::2 can not contain upper case"},
		{name: "IPv6 address", mutate: func(ip *kubeovnv1.IP) { ip.Spec.V6IPAddress = "fd00::3" }, message: "ip test-ip v6IPAddress can not change"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updated := original.DeepCopy()
			tt.mutate(updated)
			recorder := record.NewFakeRecorder(1)
			controller := &Controller{recorder: recorder}

			controller.enqueueUpdateIP(original, updated)

			require.Equal(t, "Warning UpdateIPFailed "+tt.message, requireRecorderEvent(t, recorder))
		})
	}
}

func TestCreateOrUpdateIPCREnqueuesSubnetStatus(t *testing.T) {
	t.Parallel()

	const subnet, podIP, oldMac, newMac = "subnet-a", "10.16.0.3", "00:00:00:00:00:01", "00:00:00:00:00:02"
	for _, tt := range []struct {
		name        string
		recordedMac string
		wantUpdate  bool
	}{
		// a pod re-allocated after a controller restart gets a freshly generated MAC, and the
		// update handler rejects the resulting ip CR change as an immutable field change
		{name: "immutable field change rejected by the update handler", recordedMac: oldMac, wantUpdate: true},
		// nothing changed, so no update and no watch event follow
		{name: "ip CR already up to date", recordedMac: newMac},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ip := &kubeovnv1.IP{
				Name:       "pod-a.default",
				Labels:     map[string]string{util.SubnetNameLabel: subnet, util.NodeNameLabel: "node-a", subnet: "", util.IPReservedLabel: "false"},
				Finalizers: []string{util.KubeOVNControllerFinalizer},
				Spec: kubeovnv1.IPSpec{
					PodName: "pod-a", Namespace: "default", NodeName: "node-a", Subnet: subnet,
					IPAddress: podIP, V4IPAddress: podIP, MacAddress: tt.recordedMac,
					AttachIPs: []string{}, AttachMacs: []string{}, AttachSubnets: []string{},
				},
			}
			fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{IPs: []*kubeovnv1.IP{ip}})
			require.NoError(t, err)
			ctrl := fakeCtrl.fakeController
			t.Cleanup(ctrl.updateSubnetStatusQueue.ShutDown)
			client := ctrl.config.KubeOvnClient.(*kubeovnfake.Clientset)
			client.ClearActions()

			require.NoError(t, ctrl.createOrUpdateIPCR(ip.Name, "pod-a", podIP, newMac, subnet, "default", "node-a", ""))

			updated := slices.ContainsFunc(client.Actions(), func(action ktesting.Action) bool {
				return action.Matches("update", "ips")
			})
			require.Equal(t, tt.wantUpdate, updated, "the test must exercise the intended branch")
			require.Equal(t, 1, ctrl.updateSubnetStatusQueue.Len(), "the subnet status must be refreshed")
			key, shutdown := ctrl.updateSubnetStatusQueue.Get()
			require.False(t, shutdown)
			require.Equal(t, subnet, key)
			ctrl.updateSubnetStatusQueue.Done(key)
		})
	}
}
