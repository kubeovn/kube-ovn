package controller

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestIsVpcNatGwChanged(t *testing.T) {
	tests := []struct {
		name     string
		gw       *kubeovnv1.VpcNatGateway
		expected bool
	}{
		{
			name: "no changes returns false",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
				},
			},
			expected: false,
		},
		{
			name: "ExternalSubnets changed returns true",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					ExternalSubnets: []string{"subnet2"},
					Selector:        []string{"node=worker1"},
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
				},
			},
			expected: true,
		},
		{
			name: "Selector changed returns true",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker2"},
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
				},
			},
			expected: true,
		},
		{
			name: "Tolerations changed returns true",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
					Tolerations:     []corev1.Toleration{{Key: "new-key"}},
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
				},
			},
			expected: true,
		},
		{
			name: "Affinity changed returns true",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
					Affinity: corev1.Affinity{
						NodeAffinity: &corev1.NodeAffinity{},
					},
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					ExternalSubnets: []string{"subnet1"},
					Selector:        []string{"node=worker1"},
				},
			},
			expected: true,
		},
		{
			name: "InternalSubnets changed returns true",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					InternalSubnets: []string{"subnet1"},
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					InternalSubnets: []string{"subnet2"},
				},
			},
			expected: true,
		},
		{
			name: "InternalCIDRs changed returns true",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					InternalCIDRs: []string{"10.0.0.0/24"},
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					InternalCIDRs: []string{"10.0.1.0/24"},
				},
			},
			expected: true,
		},
		{
			name: "Replicas changed returns true",
			gw: &kubeovnv1.VpcNatGateway{
				Spec: kubeovnv1.VpcNatGatewaySpec{
					Replicas: 2,
				},
				Status: kubeovnv1.VpcNatGatewayStatus{
					Replicas: 1,
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isVpcNatGwChanged(tt.gw)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestVpcNatGatewayStartupReplay(t *testing.T) {
	for _, tc := range []struct {
		name        string
		configFirst bool
		disabled    bool
		deleting    bool
	}{
		{name: "config first", configFirst: true},
		{name: "gateway scan first"},
		{name: "disabled", disabled: true},
		{name: "deleting", configFirst: true, deleting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := &kubeovnv1.VpcNatGateway{
				Name: "gw", UID: "gw-uid",
				Spec: kubeovnv1.VpcNatGatewaySpec{Vpc: util.DefaultVpc, Subnet: "nat-subnet", LanIP: "10.20.0.10", Replicas: 1},
			}
			if tc.deleting {
				now := metav1.Now()
				gw.DeletionTimestamp = &now
				gw.Finalizers = []string{util.KubeOVNControllerFinalizer}
			}
			c := newNatGwStartupController(t, gw, !tc.disabled)
			c.enqueueAddVpcNatGw(gw)
			require.Zero(t, c.initVpcNatGatewayQueue.Len())
			if tc.configFirst {
				c.resyncVpcNatGwConfig()
			}
			require.NoError(t, c.syncVpcNatGatewayCR())
			if !tc.configFirst {
				c.resyncVpcNatGwConfig()
			}

			if tc.disabled || tc.deleting {
				require.Equal(t, 1, c.delVpcNatGatewayQueue.Len())
				require.Zero(t, c.initVpcNatGatewayQueue.Len())
				return
			}
			// The EIP Add handler skips allocated, Ready EIPs. The gateway
			// replay worker must invalidate the previous instance's token.
			require.NoError(t, c.handleAddIptablesEip("eip"))
			require.Equal(t, 1, c.initVpcNatGatewayQueue.Len())
			require.True(t, processNextWorkItem("init", c.initVpcNatGatewayQueue, c.handleInitVpcNatGw, getWorkItemKey))
			require.Equal(t, 1, c.updateVpcFloatingIPQueue.Len())
			require.Equal(t, 1, c.updateVpcDnatQueue.Len())
			require.Equal(t, 1, c.updateVpcSnatQueue.Len())
			require.Equal(t, 1, c.updateVpcSubnetQueue.Len())
			require.Equal(t, 1, c.updateVpcEipQueue.Len())
			require.True(t, processNextWorkItem("redo EIP", c.updateVpcEipQueue, c.handleUpdateVpcEip, getWorkItemKey))

			token, err := c.natGwRedoToken(gw.Name)
			require.NoError(t, err)
			eip, err := c.config.KubeOvnClient.KubeovnV1().IptablesEIPs().Get(t.Context(), "eip", metav1.GetOptions{})
			require.NoError(t, err)
			require.False(t, eip.Status.Ready)
			require.Equal(t, "192.0.2.1", eip.Status.IP)
			require.Equal(t, token, eip.Status.Redo)

			// An ordinary config refresh must not replay every gateway again.
			VpcNatCmVersion = "previous"
			c.resyncVpcNatGwConfig()
			require.Zero(t, c.initVpcNatGatewayQueue.Len())
		})
	}
}

func newNatGwStartupController(t *testing.T, gw *kubeovnv1.VpcNatGateway, enabled bool) *Controller {
	t.Helper()
	const ns = metav1.NamespaceSystem
	sts := &appsv1.StatefulSet{
		Name: util.GenNatGwName(gw.Name), Namespace: ns, UID: "sts-uid",
		OwnerReferences: []metav1.OwnerReference{controllerOwnerReference(kubeovnv1.SchemeGroupVersion.String(), util.KindVpcNatGateway, gw.Name, gw.UID)},
	}
	pod := natGwInstancePod(sts.Name+"-0", ns, gw.Name, gw.Spec.LanIP, util.GenNatGwLabels(gw.Name), sts.UID)
	pod.UID = "replacement"
	pod.Annotations[util.AllocatedAnnotation] = "true"
	pod.Annotations[util.RoutedAnnotation] = "true"
	pod.Annotations[util.VpcNatGatewayInitInstanceAnnotation] = natGwPodInstanceToken(pod)
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		ConfigMaps: []*corev1.ConfigMap{
			{
				Name: util.VpcNatGatewayConfig, Namespace: ns, ResourceVersion: "1",
				Data: map[string]string{"enable-vpc-nat-gw": strconv.FormatBool(enabled)},
			},
			{Name: util.VpcNatConfig, Namespace: ns, Data: map[string]string{"image": "nat-gw"}},
		},
		VpcNatGateways: []*kubeovnv1.VpcNatGateway{gw},
		Subnets: []*kubeovnv1.Subnet{{
			Name: gw.Spec.Subnet,
			Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4},
		}},
		StatefulSets: []*appsv1.StatefulSet{sts},
		Pods:         []*corev1.Pod{pod},
		IptablesEips: []*kubeovnv1.IptablesEIP{{
			Name:   "eip",
			Spec:   kubeovnv1.IptablesEIPSpec{NatGwDp: gw.Name, V4ip: "192.0.2.1"},
			Status: kubeovnv1.IptablesEIPStatus{IP: "192.0.2.1", Ready: true, Redo: "old-instance"},
		}},
	})
	require.NoError(t, err)
	c := fc.fakeController
	needSync, err := c.podNeedSync(pod)
	require.NoError(t, err)
	require.False(t, needSync)
	require.False(t, natGwPodPendingInit(pod))
	setNatGwReplayState(t, c, "unknown")
	c.delVpcNatGatewayQueue = newTypedRateLimitingQueue[string]("", nil)
	t.Cleanup(c.delVpcNatGatewayQueue.ShutDown)
	return c
}

// TestGetNatGwPodsReadsLivePods pins the Pods rule application works on to the live Pods. Redo
// tokens, which decide whether a rule still has to be re-applied, are computed from live Pods:
// applying the rules to the informer cache can leave a replica the token already counts as
// configured without its rules, and no later event re-applies them. The HA VPC NAT gateway e2e
// spec hit exactly that when it created an EIP right after a replica started, while the informer
// cache still lagged behind that replica.
func TestGetNatGwPodsReadsLivePods(t *testing.T) {
	t.Parallel()

	const (
		gwName    = "gw-live-pods"
		namespace = metav1.NamespaceSystem
	)
	pod := &corev1.Pod{
		Name:      util.GenNatGwName(gwName) + "-7d9f4b6c8d-live",
		Namespace: namespace,
		Labels: map[string]string{
			"app":                   util.GenNatGwName(gwName),
			util.VpcNatGatewayLabel: "true",
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}})
	require.NoError(t, err)
	controller := fakeCtrl.fakeController
	// A replica that has just started is not in the informer cache yet.
	controller.podsLister = corelisters.NewPodLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil))

	pods, err := controller.getNatGwPods(gwName, namespace, false)
	require.NoError(t, err)
	require.Len(t, pods, 1)
	require.Equal(t, pod.Name, pods[0].Name)

	allPods, err := controller.getNatGwPods(gwName, namespace, true)
	require.NoError(t, err)
	require.Len(t, allPods, 1)
	require.Equal(t, pod.Name, allPods[0].Name)
}

func TestHandleAddOrUpdateVpcNatGwUpdatesStatefulSetLanIP(t *testing.T) {
	const (
		gwName       = "persisted-gw"
		subnetName   = "nat-subnet"
		externalName = "ovn-vpc-external-network"
		lanIP        = "10.20.0.10"
	)
	namespace := metav1.NamespaceSystem
	stsName := util.GenNatGwName(gwName)
	gwLabels := util.GenNatGwLabels(gwName)
	gw := &kubeovnv1.VpcNatGateway{
		Name: gwName, UID: "gw-uid",
		Spec: kubeovnv1.VpcNatGatewaySpec{
			Vpc:      util.DefaultVpc,
			Subnet:   subnetName,
			Replicas: 1,
			// spec.lanIp has just been persisted from the observed Pod address.
			LanIP: lanIP,
		},
		Status: kubeovnv1.VpcNatGatewayStatus{Replicas: 1},
	}
	// The existing StatefulSet still carries the template generated while the LAN IP
	// was allocated dynamically, i.e. without an IP address annotation.
	sts := &appsv1.StatefulSet{
		Name: stsName, Namespace: namespace, UID: "sts-uid",
		Labels:      map[string]string{"example.com/managed-by": "gitops"},
		Annotations: map[string]string{"example.com/managed-by": "gitops"},
		OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "example.com/v1", Kind: "Other", Name: "other", UID: "other-uid"},
		},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: gwLabels},
			Template: corev1.PodTemplateSpec{Labels: gwLabels, Annotations: map[string]string{util.VpcNatGatewayAnnotation: gwName}},
		},
	}

	// A Running Pod holding the persisted address: it keeps the reconcile on the
	// normal path instead of the 5s back-off getNatGwPods applies when no Pod is active.
	pod := &corev1.Pod{
		Name: stsName + "-0", Namespace: namespace, Labels: gwLabels,
		Annotations:     map[string]string{util.IPAddressAnnotation: lanIP},
		OwnerReferences: []metav1.OwnerReference{controllerOwnerReference(appsv1.SchemeGroupVersion.String(), util.KindStatefulSet, stsName, sts.UID)},
		Status:          corev1.PodStatus{Phase: corev1.PodRunning},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:           []*kubeovnv1.Vpc{{Name: util.DefaultVpc}},
		VpcNatGateways: []*kubeovnv1.VpcNatGateway{gw},
		Subnets: []*kubeovnv1.Subnet{
			{Name: subnetName, Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4, Gateway: "10.20.0.1"}},
			{Name: externalName, Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4, Gateway: "192.168.0.1"}},
		},
		StatefulSets: []*appsv1.StatefulSet{sts},
		Pods:         []*corev1.Pod{pod},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController
	// The missing controller label removes the StatefulSet from the filtered production
	// informer. Mirror that state here while keeping the owner-less object available through
	// the API, so one reconcile must restore both watch and ownership metadata.
	controller.statefulSetsLister = appsv1listers.NewStatefulSetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil))

	vpcNatEnabled = "true"
	t.Cleanup(func() { vpcNatEnabled = "unknown" })
	controller.serviceCIDRStore = util.NewServiceCIDRStore("10.96.0.0/12")
	require.NoError(t, controller.handleAddOrUpdateVpcNatGw(gwName))

	updated, err := controller.config.KubeClient.AppsV1().StatefulSets(namespace).Get(context.Background(), stsName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, lanIP, updated.Spec.Template.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider)],
		"persisted spec.lanIp must be propagated to the existing StatefulSet template")
	require.Len(t, updated.OwnerReferences, 2, "unrelated owner references must survive the update")
	require.Equal(t, gw.UID, metav1.GetControllerOf(updated).UID, "controller owner must be restored")
	require.Equal(t, "true", updated.Labels[util.VpcNatGatewayLabel], "controller label must be restored")
	require.Equal(t, "gitops", updated.Labels["example.com/managed-by"], "third-party labels must survive the update")
	require.Equal(t, "gitops", updated.Annotations["example.com/managed-by"], "third-party metadata must survive the update")
}

func TestHandleAddOrUpdateVpcNatGwUpdatesStatefulSetLayer2Forward(t *testing.T) {
	const (
		gwName       = "layer2-gw"
		subnetName   = "nat-subnet"
		externalName = "external-subnet"
	)
	namespace := metav1.NamespaceSystem
	gw := &kubeovnv1.VpcNatGateway{
		Name: gwName, UID: "gw-uid",
		Spec: kubeovnv1.VpcNatGatewaySpec{
			Vpc:             util.DefaultVpc,
			Subnet:          subnetName,
			ExternalSubnets: []string{externalName},
			Replicas:        1,
		},
		Status: kubeovnv1.VpcNatGatewayStatus{
			ExternalSubnets: []string{externalName},
			Replicas:        1,
		},
	}
	gwLabels := util.GenNatGwLabels(gwName)
	sts := &appsv1.StatefulSet{
		Name: util.GenNatGwName(gwName), Namespace: namespace,
		Labels: gwLabels,
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: gwLabels},
			Template: corev1.PodTemplateSpec{
				Labels:      gwLabels,
				Annotations: map[string]string{util.VpcNatGatewayAnnotation: gwName},
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Vpcs:           []*kubeovnv1.Vpc{{Name: util.DefaultVpc}},
		VpcNatGateways: []*kubeovnv1.VpcNatGateway{gw},
		Subnets: []*kubeovnv1.Subnet{
			{Name: subnetName, Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4, Gateway: "10.20.0.1"}},
			{Name: externalName, Spec: kubeovnv1.SubnetSpec{Provider: "external.default.ovn", Protocol: kubeovnv1.ProtocolIPv4, Gateway: "192.168.0.1", Vlan: "external-vlan"}},
		},
		StatefulSets: []*appsv1.StatefulSet{sts},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController
	vpcNatEnabled = "true"
	t.Cleanup(func() { vpcNatEnabled = "unknown" })
	controller.serviceCIDRStore = util.NewServiceCIDRStore("10.96.0.0/12")

	require.NoError(t, controller.handleAddOrUpdateVpcNatGw(gwName))

	updated, err := controller.config.KubeClient.AppsV1().StatefulSets(namespace).Get(context.Background(), sts.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", updated.Spec.Template.Annotations["external.default.ovn.kubernetes.io/layer2_forward"])
}

func TestGetSubnetProvider(t *testing.T) {
	tests := []struct {
		name             string
		subnetName       string
		subnets          []*kubeovnv1.Subnet
		expectedProvider string
		expectError      bool
		description      string
	}{
		{
			name:       "Valid OVN subnets with different providers",
			subnetName: "ovn-default",
			subnets: []*kubeovnv1.Subnet{
				{
					Name: "ovn-default",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.244.0.0/24",
						Provider:  util.OvnProvider,
					},
				},
				{
					Name: "net1-subnet",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "192.168.1.0/24",
						Provider:  "net1.default.ovn",
					},
				},
			},
			expectedProvider: util.OvnProvider,
			expectError:      false,
			description:      "Should return correct provider for valid OVN subnet among multiple subnets",
		},
		{
			name:       "Non-existent subnet",
			subnetName: "non-existent",
			subnets: []*kubeovnv1.Subnet{
				{
					Name: "ovn-default",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.244.0.0/24",
						Provider:  util.OvnProvider,
					},
				},
			},
			expectedProvider: "",
			expectError:      true,
			description:      "Should return error for non-existent subnet",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create controller with subnets
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: tt.subnets,
			})
			require.NoError(t, err, "Failed to create fake controller")
			controller := fakeController.fakeController
			// Call the method under test
			provider, err := controller.GetSubnetProvider(tt.subnetName)

			// Check for errors
			if tt.expectError {
				assert.Error(t, err, "Expected an error but got none: %s", tt.description)
				return
			}
			require.NoError(t, err, "Unexpected error: %s", tt.description)

			// Verify provider
			assert.Equal(t, tt.expectedProvider, provider, "Provider mismatch: %s", tt.description)
		})
	}

	// Test multiple provider scenarios in a single comprehensive test
	t.Run("Multiple provider scenarios", func(t *testing.T) {
		subnets := []*kubeovnv1.Subnet{
			{
				Name: "default-subnet",
				Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
			},
			{
				Name: "custom-subnet",
				Spec: kubeovnv1.SubnetSpec{Provider: "custom.provider.ovn"},
			},
		}

		fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
			Subnets: subnets,
		})
		require.NoError(t, err)
		controller := fakeController.fakeController
		// Test default provider
		provider, err := controller.GetSubnetProvider("default-subnet")
		require.NoError(t, err)
		assert.Equal(t, util.OvnProvider, provider)

		// Test custom provider
		provider, err = controller.GetSubnetProvider("custom-subnet")
		require.NoError(t, err)
		assert.Equal(t, "custom.provider.ovn", provider)

		// Test non-existent subnet
		_, err = controller.GetSubnetProvider("missing-subnet")
		assert.Error(t, err, "Should error for missing subnet")
	})
}

func TestEnableNatGwExternalLayer2Forward(t *testing.T) {
	tests := []struct {
		name        string
		subnet      *kubeovnv1.Subnet
		annotations map[string]string
		expected    map[string]string
	}{
		{
			name: "underlay custom provider",
			subnet: &kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{
				Provider: "external.default.ovn",
				Vlan:     "external-vlan",
			}},
			annotations: map[string]string{"example.com/keep": "true"},
			expected: map[string]string{
				"example.com/keep": "true",
				"external.default.ovn.kubernetes.io/layer2_forward": "true",
			},
		},
		{
			name:        "underlay default provider",
			subnet:      &kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{Vlan: "external-vlan"}},
			annotations: map[string]string{},
			expected:    map[string]string{"ovn.kubernetes.io/layer2_forward": "true"},
		},
		{
			name:        "overlay external subnet",
			subnet:      &kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{Provider: "external.default.ovn"}},
			annotations: map[string]string{"example.com/keep": "true"},
			expected:    map[string]string{"example.com/keep": "true"},
		},
		{
			name: "system annotation overrides user value",
			subnet: &kubeovnv1.Subnet{Spec: kubeovnv1.SubnetSpec{
				Provider: "external.default.ovn",
				Vlan:     "external-vlan",
			}},
			annotations: map[string]string{
				"external.default.ovn.kubernetes.io/layer2_forward": "false",
			},
			expected: map[string]string{
				"external.default.ovn.kubernetes.io/layer2_forward": "true",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enableNatGwExternalLayer2Forward(tt.annotations, tt.subnet)
			assert.Equal(t, tt.expected, tt.annotations)
		})
	}
}

func TestGetExternalSubnetNad(t *testing.T) {
	tests := []struct {
		name              string
		gw                *kubeovnv1.VpcNatGateway
		subnets           []*kubeovnv1.Subnet
		podNamespace      string
		expectedNamespace string
		expectedName      string
		expectError       bool
	}{
		{
			name: "provider with 3 parts (name.namespace.ovn)",
			gw: &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{ExternalSubnets: []string{"external-subnet"}},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					Name: "external-subnet",
					Spec: kubeovnv1.SubnetSpec{Provider: "real-eip.kube-system.ovn"},
				},
			},
			podNamespace:      "kube-system",
			expectedNamespace: "kube-system",
			expectedName:      "real-eip",
			expectError:       false,
		},
		{
			name: "provider with 2 parts (name.namespace)",
			gw: &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{ExternalSubnets: []string{"external-subnet"}},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					Name: "external-subnet",
					Spec: kubeovnv1.SubnetSpec{Provider: "my-nad.default"},
				},
			},
			podNamespace:      "kube-system",
			expectedNamespace: "default",
			expectedName:      "my-nad",
			expectError:       false,
		},
		{
			name: "provider is ovn (fallback to subnet name)",
			gw: &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{ExternalSubnets: []string{"ovn-vpc-external-network"}},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					Name: "ovn-vpc-external-network",
					Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
				},
			},
			podNamespace:      "kube-system",
			expectedNamespace: "kube-system",
			expectedName:      "ovn-vpc-external-network",
			expectError:       false,
		},
		{
			name: "empty provider (fallback to subnet name)",
			gw: &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{ExternalSubnets: []string{"my-external-subnet"}},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					Name: "my-external-subnet",
					Spec: kubeovnv1.SubnetSpec{Provider: ""},
				},
			},
			podNamespace:      "kube-system",
			expectedNamespace: "kube-system",
			expectedName:      "my-external-subnet",
			expectError:       false,
		},
		{
			name: "empty ExternalSubnets (use default)",
			gw: &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{ExternalSubnets: []string{}},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					Name: "ovn-vpc-external-network",
					Spec: kubeovnv1.SubnetSpec{Provider: "external.default.ovn"},
				},
			},
			podNamespace:      "kube-system",
			expectedNamespace: "default",
			expectedName:      "external",
			expectError:       false,
		},
		{
			name: "subnet not found",
			gw: &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{ExternalSubnets: []string{"non-existent-subnet"}},
			},
			subnets:      []*kubeovnv1.Subnet{},
			podNamespace: "kube-system",
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: tt.subnets,
			})
			require.NoError(t, err)
			controller := fakeController.fakeController
			controller.config.PodNamespace = tt.podNamespace

			namespace, name, err := controller.getExternalSubnetNad(tt.gw)

			if tt.expectError {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedNamespace, namespace, "namespace mismatch")
			assert.Equal(t, tt.expectedName, name, "name mismatch")
		})
	}
}

func TestGenNatGwStatefulSetImagePullSecrets(t *testing.T) {
	tests := []struct {
		name           string
		pullSecret     string
		expectedResult []corev1.LocalObjectReference
	}{
		{
			name:           "empty pull secret results in nil",
			pullSecret:     "",
			expectedResult: nil,
		},
		{
			name:       "non-empty pull secret is injected",
			pullSecret: "pull-secret",
			expectedResult: []corev1.LocalObjectReference{
				{Name: "pull-secret"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "internal-subnet",
					ExternalSubnets: []string{"external-subnet"},
					Replicas:        1,
				},
			}

			subnets := []*kubeovnv1.Subnet{
				{
					Name: "internal-subnet",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.0.0/24",
						Gateway:   "10.0.0.1",
						Provider:  "internal.default.ovn",
					},
				},
				{
					Name: "external-subnet",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "192.168.0.0/24",
						Gateway:   "192.168.0.1",
						Provider:  "external.default.ovn",
						Vlan:      "external-vlan",
					},
				},
			}

			vpcs := []*kubeovnv1.Vpc{
				{
					Name: "test-vpc",
					Status: kubeovnv1.VpcStatus{
						Subnets: []string{"internal-subnet"},
					},
				},
			}

			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: subnets,
				Vpcs:    vpcs,
			})
			require.NoError(t, err)
			controller := fakeController.fakeController

			oldPullSecret := vpcNatImagePullSecret
			vpcNatImagePullSecret = tt.pullSecret
			t.Cleanup(func() { vpcNatImagePullSecret = oldPullSecret })

			sts, err := controller.genNatGwStatefulSet(gw)
			require.NoError(t, err)

			assert.Equal(t, tt.expectedResult, sts.Spec.Template.Spec.ImagePullSecrets)
			assert.Equal(t, "true", sts.Spec.Template.Annotations["external.default.ovn.kubernetes.io/layer2_forward"])
		})
	}
}

func TestGenNatGwDeploymentImagePullSecrets(t *testing.T) {
	tests := []struct {
		name           string
		pullSecret     string
		expectedResult []corev1.LocalObjectReference
	}{
		{
			name:           "empty pull secret results in nil",
			pullSecret:     "",
			expectedResult: nil,
		},
		{
			name:       "non-empty pull secret is injected",
			pullSecret: "pull-secret",
			expectedResult: []corev1.LocalObjectReference{
				{Name: "pull-secret"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "internal-subnet",
					ExternalSubnets: []string{"external-subnet"},
					Replicas:        2, // HA mode
				},
			}

			subnets := []*kubeovnv1.Subnet{
				{
					Name: "internal-subnet",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.0.0/24",
						Gateway:   "10.0.0.1",
						Provider:  "internal.default.ovn",
					},
				},
				{
					Name: "external-subnet",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "192.168.0.0/24",
						Gateway:   "192.168.0.1",
						Provider:  "external.default.ovn",
						Vlan:      "external-vlan",
					},
				},
			}

			vpcs := []*kubeovnv1.Vpc{
				{
					Name: "test-vpc",
					Status: kubeovnv1.VpcStatus{
						Subnets: []string{"internal-subnet"},
					},
				},
			}

			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: subnets,
				Vpcs:    vpcs,
			})
			require.NoError(t, err)
			controller := fakeController.fakeController

			oldPullSecret := vpcNatImagePullSecret
			vpcNatImagePullSecret = tt.pullSecret
			t.Cleanup(func() { vpcNatImagePullSecret = oldPullSecret })

			deploy, err := controller.genNatGwDeployment(gw)
			require.NoError(t, err)

			assert.Equal(t, tt.expectedResult, deploy.Spec.Template.Spec.ImagePullSecrets)
			assert.Equal(t, "true", deploy.Spec.Template.Annotations["external.default.ovn.kubernetes.io/layer2_forward"])
		})
	}
}

func TestHandleAddOrUpdateVpcNatGwImagePullSecretsOnCreate(t *testing.T) {
	tests := []struct {
		name           string
		pullSecret     string
		replicas       int32
		expectedResult []corev1.LocalObjectReference
	}{
		{
			name:           "STS mode: no pull secret configured",
			pullSecret:     "",
			replicas:       1,
			expectedResult: nil,
		},
		{
			name:       "STS mode: pull secret configured",
			pullSecret: "pull-secret",
			replicas:   1,
			expectedResult: []corev1.LocalObjectReference{
				{Name: "pull-secret"},
			},
		},
		{
			name:           "Deployment mode (HA): no pull secret configured",
			pullSecret:     "",
			replicas:       2,
			expectedResult: nil,
		},
		{
			name:       "Deployment mode (HA): pull secret configured",
			pullSecret: "pull-secret",
			replicas:   2,
			expectedResult: []corev1.LocalObjectReference{
				{Name: "pull-secret"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &kubeovnv1.VpcNatGateway{
				Name: "test-gw",
				Spec: kubeovnv1.VpcNatGatewaySpec{
					Vpc:             "test-vpc",
					Subnet:          "internal-subnet",
					ExternalSubnets: []string{"external-subnet"},
					Replicas:        tt.replicas,
				},
			}

			subnets := []*kubeovnv1.Subnet{
				{
					Name: "internal-subnet",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.0.0/24",
						Gateway:   "10.0.0.1",
						Provider:  "internal.default.ovn",
					},
				},
				{
					Name: "external-subnet",
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "192.168.0.0/24",
						Gateway:   "192.168.0.1",
						Provider:  "external.default.ovn",
					},
				},
			}

			vpcs := []*kubeovnv1.Vpc{
				{
					Name: "test-vpc",
					Status: kubeovnv1.VpcStatus{
						Subnets: []string{"internal-subnet"},
					},
				},
			}

			// patchNatGwStatus (called after Create) needs at least one active/running
			// pod for HA mode (Deployment) to compute LanIP via getNatGwPods.
			// Selector used by getNatGwPods: app=<GenNatGwName>, util.VpcNatGatewayLabel=true
			var pods []*corev1.Pod
			if tt.replicas > 1 {
				pods = []*corev1.Pod{
					{
						Name:      util.GenNatGwName(gw.Name) + "-0",
						Namespace: "kube-system",
						Labels: map[string]string{
							"app":                   util.GenNatGwName(gw.Name),
							util.VpcNatGatewayLabel: "true",
						},
						Annotations: map[string]string{
							fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider): "10.0.0.2",
						},
						Status: corev1.PodStatus{
							Phase: corev1.PodRunning,
							Conditions: []corev1.PodCondition{
								{Type: corev1.PodReady, Status: corev1.ConditionTrue},
							},
						},
					},
				}
			}

			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets:        subnets,
				Vpcs:           vpcs,
				VpcNatGateways: []*kubeovnv1.VpcNatGateway{gw},
				Pods:           pods,
			})
			require.NoError(t, err)
			controller := fakeController.fakeController

			// ensure the "iptables nat gw enabled" gate is set so handleAddOrUpdateVpcNatGw proceeds
			oldEnabled := vpcNatEnabled
			vpcNatEnabled = "true"
			t.Cleanup(func() { vpcNatEnabled = oldEnabled })

			oldSecret := vpcNatImagePullSecret
			vpcNatImagePullSecret = tt.pullSecret
			t.Cleanup(func() { vpcNatImagePullSecret = oldSecret })

			err = controller.handleAddOrUpdateVpcNatGw(gw.Name)
			require.NoError(t, err)

			if tt.replicas > 1 {
				deploy, err := controller.config.KubeClient.AppsV1().Deployments(controller.natGwNamespace(gw)).
					Get(context.Background(), util.GenNatGwName(gw.Name), metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, tt.expectedResult, deploy.Spec.Template.Spec.ImagePullSecrets)
			} else {
				sts, err := controller.config.KubeClient.AppsV1().StatefulSets(controller.natGwNamespace(gw)).
					Get(context.Background(), util.GenNatGwName(gw.Name), metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, tt.expectedResult, sts.Spec.Template.Spec.ImagePullSecrets)
			}
		})
	}
}

type natGwReplayWorker struct {
	name    string
	queue   workqueue.TypedRateLimitingInterface[string]
	handler func(string) error
}

// setNatGwReplayState sets the feature state for one test and returns the replay workers of c.
func setNatGwReplayState(t *testing.T, c *Controller, enabled string) []natGwReplayWorker {
	t.Helper()
	oldEnabled, oldVersion := vpcNatEnabled, VpcNatCmVersion
	t.Cleanup(func() { vpcNatEnabled, VpcNatCmVersion = oldEnabled, oldVersion })
	vpcNatEnabled, VpcNatCmVersion = enabled, ""

	newQueue := func() workqueue.TypedRateLimitingInterface[string] {
		queue := newTypedRateLimitingQueue[string]("", nil)
		t.Cleanup(queue.ShutDown)
		return queue
	}
	c.updateVpcEipQueue, c.updateVpcFloatingIPQueue = newQueue(), newQueue()
	c.updateVpcDnatQueue, c.updateVpcSnatQueue = newQueue(), newQueue()
	c.updateVpcSubnetQueue = newQueue()
	return []natGwReplayWorker{
		{"eip", c.updateVpcEipQueue, c.handleUpdateVpcEip},
		{"fip", c.updateVpcFloatingIPQueue, c.handleUpdateVpcFloatingIP},
		{"dnat", c.updateVpcDnatQueue, c.handleUpdateVpcDnat},
		{"snat", c.updateVpcSnatQueue, c.handleUpdateVpcSnat},
		{"subnet route", c.updateVpcSubnetQueue, c.handleUpdateNatGwSubnetRoute},
	}
}

func TestNatGwReplayRetry(t *testing.T) {
	for _, tt := range []struct {
		name       string
		enabled    string
		deleted    bool
		podListErr error
		requeues   int
	}{
		{name: "gateway deleted", enabled: "true", deleted: true},
		{name: "feature disabled", enabled: "false"},
		{name: "feature state unknown", enabled: "unknown", requeues: 1},
		{name: "waiting for a pod", enabled: "true", requeues: 1},
		// Only a missing gateway makes a replay obsolete, not a NotFound of a later request.
		{name: "pod list failed", enabled: "true", podListErr: k8serrors.NewNotFound(corev1.Resource("pods"), ""), requeues: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := &FakeControllerOptions{}
			if !tt.deleted {
				opts.VpcNatGateways = []*kubeovnv1.VpcNatGateway{{Name: "gw"}}
			}
			fakeController, err := newFakeControllerWithOptions(t, opts)
			require.NoError(t, err)
			if tt.podListErr != nil {
				fakeController.kubeClient.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.podListErr
				})
			}
			for _, w := range setNatGwReplayState(t, fakeController.fakeController, tt.enabled) {
				w.queue.Add("gw")
				require.True(t, processNextWorkItem(w.name, w.queue, w.handler, getWorkItemKey))
				assert.Equal(t, tt.requeues, w.queue.NumRequeues("gw"), w.name)
			}
		})
	}
}

func TestNatGwReplayAfterReenable(t *testing.T) {
	readyPod := func(name string) *corev1.Pod {
		pod := natGwInstancePod(name, metav1.NamespaceSystem, "gw", "10.20.0.10", util.GenNatGwLabels("gw"), "owner-uid")
		pod.Annotations[util.VpcNatGatewayInitInstanceAnnotation] = natGwPodInstanceToken(pod)
		return pod
	}
	pendingPod := readyPod("pending")
	pendingPod.Annotations, pendingPod.Status = nil, corev1.PodStatus{Phase: corev1.PodPending}

	for _, tt := range []struct {
		name     string
		replicas int32
		pods     []*corev1.Pod
		replays  int
	}{
		// The replays must not wait for the init, which fails as long as one replica cannot start.
		{name: "HA gateway with a pending replica", replicas: 2, pods: []*corev1.Pod{readyPod("ready"), pendingPod}, replays: 1},
		{name: "StatefulSet not deleted yet", replicas: 1, pods: []*corev1.Pod{readyPod("ready")}, replays: 1},
		{name: "StatefulSet deleted", replicas: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				ConfigMaps: []*corev1.ConfigMap{{
					Name: util.VpcNatGatewayConfig, Namespace: metav1.NamespaceSystem, ResourceVersion: "1",
					Data: map[string]string{"enable-vpc-nat-gw": "true"},
				}},
				VpcNatGateways: []*kubeovnv1.VpcNatGateway{{Name: "gw", Spec: kubeovnv1.VpcNatGatewaySpec{Replicas: tt.replicas}}},
				Pods:           tt.pods,
			})
			require.NoError(t, err)
			c := fakeController.fakeController
			workers := setNatGwReplayState(t, c, "false")

			c.resyncVpcNatGwConfig()
			require.Equal(t, "true", vpcNatEnabled)
			require.Zero(t, c.initVpcNatGatewayQueue.Len())
			for _, w := range workers {
				require.Equal(t, tt.replays, w.queue.Len(), w.name)
				if tt.replays > 0 {
					w.queue.Get()
					w.queue.Done("gw")
				}
			}

			// A config change while the feature stays enabled replays nothing.
			VpcNatCmVersion = "0"
			c.resyncVpcNatGwConfig()
			for _, w := range workers {
				assert.Zero(t, w.queue.Len(), w.name)
			}
		})
	}
}
