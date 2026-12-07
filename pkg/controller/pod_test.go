package controller

import (
	"fmt"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/keymutex"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestCheckIsPodVpcNatGw(t *testing.T) {
	tests := []struct {
		name                string
		pod                 *corev1.Pod
		networkAttachments  []*nadv1.NetworkAttachmentDefinition
		subnets             []*kubeovnv1.Subnet
		enableNonPrimaryCNI bool
		expectedIsVpcNatGw  bool
		expectedVpcGwName   string
		description         string
	}{
		{
			name: "Pod with default provider VPC NAT gateway annotation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						util.VpcNatGatewayAnnotation: "test-nat-gw",
					},
				},
			},
			networkAttachments:  []*nadv1.NetworkAttachmentDefinition{},
			subnets:             []*kubeovnv1.Subnet{},
			enableNonPrimaryCNI: false,
			expectedIsVpcNatGw:  true,
			expectedVpcGwName:   "test-nat-gw",
			description:         "Should detect VPC NAT gateway with default provider",
		},
		{
			name: "Pod with custom provider VPC NAT gateway annotation in non-primary CNI mode",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						// Network attachment annotation to indicate this pod uses net1
						nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
						// Custom provider VPC NAT gateway annotation
						util.VpcNatGatewayAnnotation: "test-nat-gw",
						// Kube-OVN annotations for net1 provider
						fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.ovn"): "net1-subnet",
						fmt.Sprintf(util.LogicalRouterAnnotationTemplate, "net1.default.ovn"): "net1-vpc",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.ovn"):     "192.168.1.10",
					},
				},
			},
			networkAttachments: []*nadv1.NetworkAttachmentDefinition{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "net1",
						Namespace: "default",
					},
					Spec: nadv1.NetworkAttachmentDefinitionSpec{
						Config: `{
							"cniVersion": "0.3.1",
							"name": "net1",
							"type": "kube-ovn",
							"server_socket": "/run/openvswitch/kube-ovn-daemon.sock",
							"provider": "net1.default.ovn"
						}`,
					},
				},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "net1-subnet",
					},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "192.168.1.0/24",
						Provider:  "net1.default.ovn",
					},
				},
			},
			enableNonPrimaryCNI: true,
			expectedIsVpcNatGw:  true,
			expectedVpcGwName:   "test-nat-gw",
			description:         "Should detect VPC NAT gateway with custom provider in non-primary CNI mode",
		},
		{
			name: "Pod without VPC NAT gateway annotation or with empty name",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						"other.annotation": "value",
					},
				},
			},
			networkAttachments:  []*nadv1.NetworkAttachmentDefinition{},
			subnets:             []*kubeovnv1.Subnet{},
			enableNonPrimaryCNI: false,
			expectedIsVpcNatGw:  false,
			expectedVpcGwName:   "",
			description:         "Should not detect VPC NAT gateway when annotation is missing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create controller with proper setup
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				NetworkAttachments: tt.networkAttachments,
				Subnets:            tt.subnets,
				Pods:               []*corev1.Pod{tt.pod},
			})
			require.NoError(t, err, "Failed to create fake controller")
			controller := fakeController.fakeController
			// Set the non-primary CNI mode
			controller.config.EnableNonPrimaryCNI = tt.enableNonPrimaryCNI

			// Call the method under test
			isVpcNatGw, vpcGwName := controller.checkIsPodVpcNatGw(tt.pod)

			// Verify results
			assert.Equal(t, tt.expectedIsVpcNatGw, isVpcNatGw, "IsVpcNatGw mismatch: %s", tt.description)
			assert.Equal(t, tt.expectedVpcGwName, vpcGwName, "VpcGwName mismatch: %s", tt.description)
		})
	}

	// Test additional edge cases in a single sub-test for efficiency
	t.Run("Edge cases", func(t *testing.T) {
		fakeController, err := newFakeControllerWithOptions(t, nil)
		require.NoError(t, err)
		controller := fakeController.fakeController
		// Test nil pod
		isVpcNatGw, vpcGwName := controller.checkIsPodVpcNatGw(nil)
		assert.False(t, isVpcNatGw, "Nil pod should not be VPC NAT gateway")
		assert.Equal(t, "", vpcGwName, "Nil pod should have empty gateway name")

		// Test pod with empty VPC NAT gateway name
		podWithEmptyGw := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{util.VpcNatGatewayAnnotation: ""},
			},
		}
		isVpcNatGw, vpcGwName = controller.checkIsPodVpcNatGw(podWithEmptyGw)
		assert.False(t, isVpcNatGw, "Pod with empty gateway name should not be VPC NAT gateway")
		assert.Equal(t, "", vpcGwName, "Pod with empty gateway name should return empty")

		// Test pod with no annotations
		podNoAnnotations := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: nil,
			},
		}
		isVpcNatGw, vpcGwName = controller.checkIsPodVpcNatGw(podNoAnnotations)
		assert.False(t, isVpcNatGw, "Pod with no annotations should not be VPC NAT gateway")
		assert.Equal(t, "", vpcGwName, "Pod with no annotations should return empty")
	})
}

func TestGetPodKubeovnNetsNonPrimaryCNI(t *testing.T) {
	tests := []struct {
		name                string
		pod                 *corev1.Pod
		networkAttachments  []*nadv1.NetworkAttachmentDefinition
		subnets             []*kubeovnv1.Subnet
		enableNonPrimaryCNI bool
		expectedNetCount    int
		expectError         bool
		description         string
	}{
		{
			name: "Non-primary CNI mode with network attachments",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
						// Kube-OVN annotations for net1 provider
						fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.ovn"): "net1-subnet",
						fmt.Sprintf(util.LogicalRouterAnnotationTemplate, "net1.default.ovn"): "net1-vpc",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.ovn"):     "192.168.1.10",
					},
				},
			},
			networkAttachments: []*nadv1.NetworkAttachmentDefinition{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "net1",
						Namespace: "default",
					},
					Spec: nadv1.NetworkAttachmentDefinitionSpec{
						Config: `{
							"cniVersion": "0.3.1",
							"name": "net1",
							"type": "kube-ovn",
							"server_socket": "/run/openvswitch/kube-ovn-daemon.sock",
							"provider": "net1.default.ovn"
						}`,
					},
				},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "net1-subnet",
					},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "192.168.1.0/24",
						Provider:  "net1.default.ovn",
					},
				},
			},
			enableNonPrimaryCNI: true,
			expectedNetCount:    1,
			expectError:         false,
			description:         "Should return only network attachment definitions in non-primary CNI mode",
		},
		{
			name: "Primary CNI mode vs Non-primary CNI behavior",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
						// Both custom and default provider annotations
						fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, "net1.default.ovn"): "net1-subnet",
						fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, util.OvnProvider):   "ovn-default",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, "net1.default.ovn"):     "192.168.1.10",
						fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider):       "10.244.0.5",
					},
				},
			},
			networkAttachments: []*nadv1.NetworkAttachmentDefinition{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "net1",
						Namespace: "default",
					},
					Spec: nadv1.NetworkAttachmentDefinitionSpec{
						Config: `{
							"cniVersion": "0.3.1",
							"name": "net1",
							"type": "kube-ovn",
							"server_socket": "/run/openvswitch/kube-ovn-daemon.sock",
							"provider": "net1.default.ovn"
						}`,
					},
				},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "net1-subnet",
					},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "192.168.1.0/24",
						Provider:  "net1.default.ovn",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ovn-default",
					},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.244.0.0/24",
						Provider:  util.OvnProvider,
						Default:   true,
					},
				},
			},
			enableNonPrimaryCNI: false, // This test will verify both modes
			expectedNetCount:    2,     // Both networks in primary mode
			expectError:         false,
			description:         "Should handle both network attachments and default network differently in primary vs non-primary modes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create controller with proper setup
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				NetworkAttachments: tt.networkAttachments,
				Subnets:            tt.subnets,
				Pods:               []*corev1.Pod{tt.pod},
			})
			require.NoError(t, err, "Failed to create fake controller")
			controller := fakeController.fakeController

			// Set the non-primary CNI mode
			controller.config.EnableNonPrimaryCNI = tt.enableNonPrimaryCNI

			// Call the method under test
			nets, err := controller.getPodKubeovnNets(tt.pod)

			// Check for errors
			if tt.expectError {
				assert.Error(t, err, "Expected an error but got none: %s", tt.description)
				return
			}
			require.NoError(t, err, "Unexpected error: %s", tt.description)

			// Verify network count
			assert.Equal(t, tt.expectedNetCount, len(nets), "Network count mismatch: %s", tt.description)

			// For the comparison test, also test non-primary mode
			if tt.name == "Primary CNI mode vs Non-primary CNI behavior" {
				controller.config.EnableNonPrimaryCNI = true
				netsNonPrimary, err := controller.getPodKubeovnNets(tt.pod)
				require.NoError(t, err, "Unexpected error in non-primary mode")
				assert.Equal(t, 1, len(netsNonPrimary), "Non-primary mode should return only network attachments")
			}
		})
	}
}

func TestGetPodKubeovnNetsReturnsErrorWhenAttachmentProviderHasNoSubnet(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "attachnet-a"}]`,
			},
		},
	}
	nad := &nadv1.NetworkAttachmentDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "attachnet-a",
			Namespace: "default",
		},
		Spec: nadv1.NetworkAttachmentDefinitionSpec{
			Config: `{
				"cniVersion": "0.3.1",
				"name": "attachnet-a",
				"type": "kube-ovn",
				"server_socket": "/run/openvswitch/kube-ovn-daemon.sock",
				"provider": "attachnet-a.default.ovn"
			}`,
		},
	}
	subnets := []*kubeovnv1.Subnet{
		{
			ObjectMeta: metav1.ObjectMeta{Name: util.DefaultSubnet},
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "10.3.0.0/16",
				Provider:  util.OvnProvider,
				Default:   true,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "mismatch-subnet"},
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "10.244.0.0/24",
				Provider:  "attachnet-b.default.ovn",
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{nad},
		Subnets:            subnets,
		Pods:               []*corev1.Pod{pod},
	})
	require.NoError(t, err)

	nets, err := fakeController.fakeController.getPodKubeovnNets(pod)

	require.Error(t, err)
	require.Nil(t, nets)
	require.Contains(t, err.Error(), "provider attachnet-a.default.ovn is not bound to any subnet")
}

func TestAcquireAddressWithSpecifiedSubnet(t *testing.T) {
	tests := []struct {
		name           string
		pod            *corev1.Pod
		namespaces     []*corev1.Namespace
		subnets        []*kubeovnv1.Subnet
		setupIPAM      func(*Controller)
		expectError    bool
		expectedSubnet string
		description    string
	}{
		{
			name: "User specifies subnet - should succeed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						util.LogicalSwitchAnnotation: "subnet1",
						util.IPAddressAnnotation:     "10.0.1.10",
					},
				},
			},
			namespaces: []*corev1.Namespace{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
						Annotations: map[string]string{
							util.LogicalSwitchAnnotation: "subnet1,subnet2",
						},
					},
				},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet1"},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  kubeovnv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: kubeovnv1.SubnetStatus{V4AvailableIPs: 100},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet2"},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  kubeovnv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: kubeovnv1.SubnetStatus{V4AvailableIPs: 100},
				},
			},
			expectError:    false,
			expectedSubnet: "subnet1",
			description:    "Should allocate from specified subnet",
		},
		{
			name: "User specifies subnet but IP occupied - should NOT fallback",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						util.LogicalSwitchAnnotation: "subnet1",
						util.IPAddressAnnotation:     "10.0.1.10",
					},
				},
			},
			namespaces: []*corev1.Namespace{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
						Annotations: map[string]string{
							util.LogicalSwitchAnnotation: "subnet1,subnet2",
						},
					},
				},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet1"},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  kubeovnv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: kubeovnv1.SubnetStatus{V4AvailableIPs: 100},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet2"},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  kubeovnv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: kubeovnv1.SubnetStatus{V4AvailableIPs: 100},
				},
			},
			setupIPAM: func(c *Controller) {
				_, _, _, _ = c.ipam.GetStaticAddress("other-pod.default", "other-pod.default", "10.0.1.10", nil, "subnet1", true)
			},
			expectError: true,
			description: "Should NOT fallback to subnet2 when IP is occupied in specified subnet1",
		},
		{
			name: "No subnet specified - should try all namespace subnets",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Annotations: map[string]string{
						util.IPAddressAnnotation: "10.0.2.10",
					},
				},
			},
			namespaces: []*corev1.Namespace{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "default",
						Annotations: map[string]string{
							util.LogicalSwitchAnnotation: "subnet1,subnet2",
						},
					},
				},
			},
			subnets: []*kubeovnv1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet1"},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.1.0/24",
						Protocol:  kubeovnv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: kubeovnv1.SubnetStatus{V4AvailableIPs: 100},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet2"},
					Spec: kubeovnv1.SubnetSpec{
						CIDRBlock: "10.0.2.0/24",
						Protocol:  kubeovnv1.ProtocolIPv4,
						Provider:  util.OvnProvider,
					},
					Status: kubeovnv1.SubnetStatus{V4AvailableIPs: 100},
				},
			},
			expectError:    false,
			expectedSubnet: "subnet2",
			description:    "Should try all subnets and find matching one when no subnet specified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Namespaces: tt.namespaces,
				Subnets:    tt.subnets,
				Pods:       []*corev1.Pod{tt.pod},
			})
			require.NoError(t, err)
			controller := fakeController.fakeController
			controller.ipam = newIPAMForTest(tt.subnets)

			if tt.setupIPAM != nil {
				tt.setupIPAM(controller)
			}

			podNets, err := controller.getPodKubeovnNets(tt.pod)
			require.NoError(t, err)
			require.Greater(t, len(podNets), 0)

			_, _, _, subnet, err := controller.acquireAddress(tt.pod, podNets[0])

			if tt.expectError {
				assert.Error(t, err, tt.description)
			} else {
				require.NoError(t, err, tt.description)
				assert.Equal(t, tt.expectedSubnet, subnet.Name, tt.description)
			}
		})
	}
}

func TestHandleDeletePodReleasesIPAMAddressWithoutIPCR(t *testing.T) {
	pod, subnet := podEventFixture()
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	fc.fakeController.ipam = newIPAMForTest([]*kubeovnv1.Subnet{subnet})
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	_, _, _, err = fc.fakeController.ipam.GetStaticAddress("default/test-pod", portName, "10.0.0.2", nil, subnet.Name, false)
	require.NoError(t, err)

	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-pod"}).Return([]ovnnb.LogicalSwitchPort{{Name: portName}}, nil)
	fc.mockOvnClient.EXPECT().DeleteLogicalSwitchPort(portName).Return(nil)
	storeDeletingPod(fc.fakeController, pod)
	client := fc.fakeController.config.KubeOvnClient.(*kubeovnfake.Clientset)
	client.ClearActions()

	err = fc.fakeController.handleDeletePod("default/test-pod")

	require.NoError(t, err)
	actions := client.Actions()
	require.Len(t, actions, 1)
	require.True(t, actions[0].Matches("get", "ips"))
	assert.Equal(t, portName, actions[0].(k8stesting.GetAction).GetName())
	assert.Empty(t, fc.fakeController.ipam.GetPodAddress("default/test-pod"))
}

func TestHandleDeletePodReleasesIPAMAddressAfterVlanFailure(t *testing.T) {
	pod, subnet := podEventFixture()
	subnet.Spec.Vlan = "missing-vlan"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, nil))

	_, err = fc.fakeController.reconcileAllocateSubnets(pod, []*kubeovnNet{{
		Type:         providerTypeOriginal,
		ProviderName: util.OvnProvider,
		Subnet:       subnet,
		IsDefault:    true,
	}})
	require.Error(t, err)
	assertPodWarning(t, fc.fakeController, "GetVlanInfoFailed")
	require.Len(t, fc.fakeController.ipam.GetPodAddress("default/test-pod"), 1)

	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/test-pod"}).Return(nil, nil)
	storeDeletingPod(fc.fakeController, pod)

	require.NoError(t, fc.fakeController.handleDeletePod("default/test-pod"))
	assert.Empty(t, fc.fakeController.ipam.GetPodAddress("default/test-pod"))
}

func TestHandleDeletePodPreservesSameNameVIPAfterAllocationFailure(t *testing.T) {
	pod, subnet := podEventFixture()
	pod.Name = "app-vip"
	subnet.Spec.Vlan = "missing-vlan"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: []*kubeovnv1.Subnet{subnet}})
	require.NoError(t, err)
	require.NoError(t, fc.fakeController.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, []string{subnet.Spec.Gateway}))

	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
	vipV4, _, vipMac, err := fc.fakeController.ipam.GetRandomAddress(pod.Name, portName, nil, subnet.Name, "", nil, true)
	require.NoError(t, err)

	_, err = fc.fakeController.reconcileAllocateSubnets(pod, []*kubeovnNet{{
		Type:         providerTypeOriginal,
		ProviderName: util.OvnProvider,
		Subnet:       subnet,
		IsDefault:    true,
	}})
	require.Error(t, err)
	assertPodWarning(t, fc.fakeController, "GetVlanInfoFailed")

	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": "default/app-vip"}).Return(nil, nil)
	storeDeletingPod(fc.fakeController, pod)
	client := fc.fakeController.config.KubeOvnClient.(*kubeovnfake.Clientset)
	client.ClearActions()

	require.NoError(t, fc.fakeController.handleDeletePod("default/app-vip"))

	actions := client.Actions()
	require.Len(t, actions, 1)
	assert.True(t, actions[0].Matches("get", "ips"))
	ipamSubnet := fc.fakeController.ipam.Subnets[subnet.Name]
	assert.Equal(t, pod.Name, ipamSubnet.V4IPToPod[vipV4])
	assert.Equal(t, pod.Name, ipamSubnet.MacToPod[vipMac])
	assert.Equal(t, []string{portName}, ipamSubnet.PodToNicList[pod.Name])
	assert.Equal(t, 1, ipamSubnet.V4Using.Len())
	assert.Empty(t, fc.fakeController.recorder.(*record.FakeRecorder).Events)
}

func TestHandleDeletePodReclaimsFallbackIPAfterVlanFailure(t *testing.T) {
	const addr = "10.1.0.12"
	first := &kubeovnv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "subnet-a"},
		Spec:       kubeovnv1.SubnetSpec{Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4, CIDRBlock: "10.0.0.0/24"},
		Status:     kubeovnv1.SubnetStatus{V4AvailableIPs: 1},
	}
	second := first.DeepCopy()
	second.Name, second.Spec.CIDRBlock, second.Spec.Vlan = "subnet-b", "10.1.0.0/24", "missing-vlan"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:        "default",
		Annotations: map[string]string{util.LogicalSwitchAnnotation: first.Name + "," + second.Name},
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "test-pod", Namespace: ns.Name, Annotations: map[string]string{util.IPAddressAnnotation: addr},
	}}
	subnets := []*kubeovnv1.Subnet{first, second}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, Subnets: subnets, Namespaces: []*corev1.Namespace{ns}})
	require.NoError(t, err)
	c := fc.fakeController
	c.ipam = newIPAMForTest(subnets)
	nets, err := c.getPodKubeovnNets(pod)
	require.NoError(t, err)
	require.Len(t, nets, 1)
	require.Equal(t, first.Name, nets[0].Subnet.Name)
	_, err = c.reconcileAllocateSubnets(pod, nets)
	require.True(t, k8serrors.IsNotFound(err))
	require.ErrorContains(t, err, second.Spec.Vlan)
	require.True(t, c.ipam.ContainAddress(addr))

	key := ns.Name + "/" + pod.Name
	c.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()
	c.deletingPodObjMap.Store(key, pod)
	c.podKeyMutex = keymutex.NewHashed(0)
	fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": key}).Return(nil, nil)
	require.NoError(t, c.handleDeletePod(key))
	_, _, _, err = c.ipam.GetStaticAddress("default/replacement", "replacement.default", addr, nil, second.Name, true)
	require.NoError(t, err)
	require.Equal(t, 1, c.updateSubnetStatusQueue.Len())
	queuedSubnet, _ := c.updateSubnetStatusQueue.Get()
	c.updateSubnetStatusQueue.Done(queuedSubnet)
	require.Equal(t, second.Name, queuedSubnet)
}

func TestHandleDeletePodChecksLiveIPCR(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cacheHit bool
		reserved string
		getErr   error
	}{
		{name: "cached Pod IP CR", reserved: "false", cacheHit: true},
		{name: "ordinary IP CR", reserved: "false"},
		{name: "reserved IP CR", reserved: "true"},
		{name: "API server unavailable", getErr: k8serrors.NewServiceUnavailable("IP lookup unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subnet := &kubeovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet"}, Spec: kubeovnv1.SubnetSpec{
				Provider: util.OvnProvider, Protocol: kubeovnv1.ProtocolIPv4, CIDRBlock: "10.0.0.0/24",
			}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "test-pod", Namespace: "default", Annotations: map[string]string{util.LogicalSwitchAnnotation: subnet.Name},
			}}
			nic := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
			ip := &kubeovnv1.IP{
				ObjectMeta: metav1.ObjectMeta{Name: nic, Labels: map[string]string{util.IPReservedLabel: tc.reserved}},
				Spec:       kubeovnv1.IPSpec{Namespace: pod.Namespace, PodName: pod.Name, Subnet: subnet.Name},
			}
			subnets := []*kubeovnv1.Subnet{subnet}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*corev1.Pod{pod}, IPs: []*kubeovnv1.IP{ip}, Subnets: subnets})
			require.NoError(t, err)
			c := fc.fakeController
			if !tc.cacheHit {
				c.ipsLister = kubeovnlister.NewIPLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
			}
			client := c.config.KubeOvnClient.(*kubeovnfake.Clientset)
			if tc.getErr != nil {
				client.PrependReactor("get", "ips", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tc.getErr
				})
			}
			key := pod.Namespace + "/" + pod.Name
			c.ipam = newIPAMForTest(subnets)
			addr, _, _, err := c.ipam.GetRandomAddress(key, nic, nil, subnet.Name, "", nil, true)
			require.NoError(t, err)
			c.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()
			c.deletingPodObjMap.Store(key, pod)
			c.podKeyMutex = keymutex.NewHashed(0)
			fc.mockOvnClient.EXPECT().ListNormalLogicalSwitchPorts(true, map[string]string{"pod": key}).Return(nil, nil)
			client.ClearActions()
			require.ErrorIs(t, c.handleDeletePod(key), tc.getErr)
			actions := client.Actions()
			if !tc.cacheHit {
				require.NotEmpty(t, actions)
				require.True(t, actions[0].Matches("get", "ips"))
				require.Equal(t, nic, actions[0].(k8stesting.GetAction).GetName())
				actions = actions[1:]
			}
			if tc.reserved == "true" || tc.getErr != nil {
				require.Empty(t, actions)
				require.True(t, c.ipam.ContainAddress(addr))
			} else {
				require.Len(t, actions, 1)
				require.True(t, actions[0].Matches("delete", "ips"))
				require.Equal(t, nic, actions[0].(k8stesting.DeleteAction).GetName())
				require.False(t, c.ipam.ContainAddress(addr))
			}
		})
	}
}

func TestGetPodDefaultSubnetUsesNamedIPPoolSubnet(t *testing.T) {
	const (
		namespaceName   = "test-ns"
		namespaceSubnet = "namespace-subnet"
		poolName        = "pool-a"
		poolSubnet      = "pool-subnet"
	)

	ippool := &kubeovnv1.IPPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName},
		Spec:       kubeovnv1.IPPoolSpec{Subnet: poolSubnet},
	}
	ctrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Namespaces: []*corev1.Namespace{{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespaceName,
				Annotations: map[string]string{
					util.LogicalSwitchAnnotation: namespaceSubnet,
				},
			},
		}},
		Subnets: []*kubeovnv1.Subnet{
			{ObjectMeta: metav1.ObjectMeta{Name: namespaceSubnet}},
			{ObjectMeta: metav1.ObjectMeta{Name: poolSubnet}},
		},
	})
	require.NoError(t, err)
	ippoolIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, ippoolIndexer.Add(ippool))
	ctrl.fakeController.ippoolLister = kubeovnlister.NewIPPoolLister(ippoolIndexer)

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-pod",
		Namespace: namespaceName,
		Annotations: map[string]string{
			util.IPPoolAnnotation: poolName,
		},
	}}

	subnet, err := ctrl.fakeController.getPodDefaultSubnet(pod)
	require.NoError(t, err)
	require.NotNil(t, subnet)
	assert.Equal(t, poolSubnet, subnet.Name)

	for _, staticPool := range []string{
		"10.0.0.10",
		"10.0.0.10,10.0.0.11",
		"10.0.0.10;10.0.0.11",
	} {
		t.Run("legacy static pool "+staticPool, func(t *testing.T) {
			pod.Annotations[util.IPPoolAnnotation] = staticPool
			subnet, err := ctrl.fakeController.getPodDefaultSubnet(pod)
			require.NoError(t, err)
			require.NotNil(t, subnet)
			assert.Equal(t, namespaceSubnet, subnet.Name)
		})
	}
}

func TestAcquireStaticAddressHelperReturnsConflictForGatewayLiteralIPPool(t *testing.T) {
	subnetName := "test-subnet"
	staticIP := "10.0.0.2"
	testSubnet := &kubeovnv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: subnetName},
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock:  "10.0.0.0/30",
			Gateway:    staticIP,
			Protocol:   kubeovnv1.ProtocolIPv4,
			Provider:   util.OvnProvider,
			ExcludeIps: []string{staticIP},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Annotations: map[string]string{
				util.IPPoolAnnotation: staticIP,
			},
		},
	}
	podNet := &kubeovnNet{
		Subnet:       testSubnet,
		ProviderName: util.OvnProvider,
	}

	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*kubeovnv1.Subnet{testSubnet},
		Pods:    []*corev1.Pod{pod},
	})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController
	ctrl.ipam = newIPAMForTest([]*kubeovnv1.Subnet{testSubnet})
	ctrl.ipam.Subnets[subnetName].V4Gw = staticIP

	_, _, _, _, err = ctrl.acquireStaticAddressHelper(
		pod,
		podNet,
		"default.test-pod",
		nil,
		staticIP,
		[]*kubeovnNet{podNet},
		false,
		"default/test-pod",
	)
	require.ErrorIs(t, err, ipam.ErrConflict)
}

func podEventFixture() (*corev1.Pod, *kubeovnv1.Subnet) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "test-pod", Namespace: metav1.NamespaceDefault, UID: "pod-uid",
		Annotations: map[string]string{util.LogicalSwitchAnnotation: "subnet-a"},
	}}
	subnet := &kubeovnv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "subnet-a"},
		Spec: kubeovnv1.SubnetSpec{
			CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1", Protocol: kubeovnv1.ProtocolIPv4,
			Provider: util.OvnProvider, Vpc: util.DefaultVpc, Default: true,
		},
		Status: kubeovnv1.SubnetStatus{V4AvailableIPs: 253},
	}
	return pod, subnet
}

func storeDeletingPod(c *Controller, pod *corev1.Pod) {
	c.podKeyMutex = keymutex.NewHashed(0)
	c.deletingPodObjMap = xsync.NewMap[string, *corev1.Pod]()
	c.deletingPodObjMap.Store(pod.Namespace+"/"+pod.Name, pod)
}

func assertPodWarning(t *testing.T, c *Controller, reason string) {
	t.Helper()
	events := c.recorder.(*record.FakeRecorder).Events
	require.Len(t, events, 1)
	assert.Contains(t, <-events, "Warning "+reason)
}

func newIPAMForTest(subnets []*kubeovnv1.Subnet) *ipam.IPAM {
	ipamInstance := ipam.NewIPAM()
	for _, subnet := range subnets {
		excludeIPs := subnet.Spec.ExcludeIps
		if len(excludeIPs) == 0 {
			excludeIPs = []string{}
		}
		s, err := ipam.NewSubnet(subnet.Name, subnet.Spec.CIDRBlock, excludeIPs)
		if err != nil {
			panic(err)
		}
		ipamInstance.Subnets[subnet.Name] = s
	}
	return ipamInstance
}

func TestGetNamedPortByNsReturnsCopy(t *testing.T) {
	np := NewNamedPort()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "test-pod",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Ports: []corev1.ContainerPort{
						{Name: "http", ContainerPort: 80},
					},
				},
			},
		},
	}

	np.AddNamedPortByPod(pod)

	result := np.GetNamedPortByNs("test-ns")
	require.NotNil(t, result)
	assert.Contains(t, result, "http")

	// Mutating the returned map should not affect internal state
	delete(result, "http")

	result2 := np.GetNamedPortByNs("test-ns")
	require.NotNil(t, result2)
	assert.Contains(t, result2, "http", "internal map should not be affected by mutation of returned copy")
}

func TestDeleteNamedPortByPodWithRestartableInitContainers(t *testing.T) {
	restartAlways := corev1.ContainerRestartPolicyAlways
	np := NewNamedPort()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test-ns",
			Name:      "test-pod",
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name:          "sidecar",
					RestartPolicy: &restartAlways,
					Ports: []corev1.ContainerPort{
						{Name: "metrics", ContainerPort: 9090},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Ports: []corev1.ContainerPort{
						{Name: "http", ContainerPort: 80},
					},
				},
			},
		},
	}

	np.AddNamedPortByPod(pod)
	result := np.GetNamedPortByNs("test-ns")
	require.NotNil(t, result)
	assert.Contains(t, result, "http")
	assert.Contains(t, result, "metrics")

	np.DeleteNamedPortByPod(pod)
	result = np.GetNamedPortByNs("test-ns")
	assert.Empty(t, result, "both regular and sidecar init container named ports should be deleted")
}

func TestHasAliveSiblingVMPod(t *testing.T) {
	vmiOwner := func(vmName string) []metav1.OwnerReference {
		return []metav1.OwnerReference{
			{
				APIVersion: kubevirtv1.SchemeGroupVersion.String(),
				Kind:       util.KindVirtualMachineInstance,
				Name:       vmName,
			},
		}
	}
	vmPod := func(name, vmName string, phase corev1.PodPhase, deleted bool) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "ns",
				Name:            name,
				OwnerReferences: vmiOwner(vmName),
			},
			Status: corev1.PodStatus{Phase: phase},
		}
		if deleted {
			now := metav1.Now()
			p.DeletionTimestamp = &now
			grace := int64(0)
			p.DeletionGracePeriodSeconds = &grace
		}
		return p
	}

	tests := []struct {
		name           string
		pods           []*corev1.Pod
		vmName         string
		excludePodName string
		want           bool
	}{
		{
			name:           "no siblings",
			pods:           []*corev1.Pod{vmPod("virt-launcher-vm-aaa", "vm", corev1.PodRunning, false)},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "alive sibling exists",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-vm-aaa", "vm", corev1.PodSucceeded, true),
				vmPod("virt-launcher-vm-bbb", "vm", corev1.PodRunning, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           true,
		},
		{
			name: "only completed siblings",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-vm-aaa", "vm", corev1.PodSucceeded, true),
				vmPod("virt-launcher-vm-bbb", "vm", corev1.PodSucceeded, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "sibling belongs to different vm",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-other-xxx", "other", corev1.PodRunning, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "non-vm pod ignored",
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "plain-pod"},
					Status:     corev1.PodStatus{Phase: corev1.PodRunning},
				},
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
		{
			name: "excluded pod ignored even when alive",
			pods: []*corev1.Pod{
				vmPod("virt-launcher-vm-aaa", "vm", corev1.PodRunning, false),
			},
			vmName:         "vm",
			excludePodName: "virt-launcher-vm-aaa",
			want:           false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasAliveSiblingVMPod(tt.pods, tt.vmName, tt.excludePodName)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestGetPodAttachmentNetDefaultSubnetGone guards against a nil pointer panic:
// for a terminating pod whose OVN attachment network resolves to no subnet
// (no per-provider logical_switch annotation and no matching Subnet.Spec.Provider),
// getPodAttachmentNet falls back to getPodDefaultSubnet, which returns (nil, nil)
// when the pod's top-level logical_switch annotation points at an already-deleted
// subnet. The attachment must be skipped so gc can clean its ip cr.
func TestGetPodAttachmentNetDefaultSubnetGone(t *testing.T) {
	now := metav1.Now()
	grace := int64(0)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:                       "test-pod",
			Namespace:                  metav1.NamespaceDefault,
			DeletionTimestamp:          &now,
			DeletionGracePeriodSeconds: &grace,
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
				// top-level default subnet points at a subnet that no longer exists
				util.LogicalSwitchAnnotation: "deleted-subnet",
				// no per-provider net1.default.ovn logical_switch annotation, so the
				// attachment cannot resolve a subnet and falls back to the default
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		// NAD is an OVN network but no Subnet has Provider == net1.default.ovn
		NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "net1",
					Namespace: metav1.NamespaceDefault,
				},
				Spec: nadv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion": "0.3.1", "name": "net1", "type": "kube-ovn"}`,
				},
			},
		},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController

	// must not panic; the unresolvable attachment is skipped
	nets, err := controller.getPodAttachmentNet(pod)
	require.NoError(t, err)
	assert.Empty(t, nets)
}

// TestGetPodAttachmentNetIPAMOnlyNADGone reproduces issue #6943: when an IPAM-only
// attachment (e.g. ipvlan with ipam.type kube-ovn) is deleted after its NAD has
// already been removed, the cleanup path must still resolve the attachment to its
// subnet so the IP is released. The subnet provider is "<nad>.<namespace>" without
// the ".ovn" suffix, so the returned net must carry that exact provider name so the
// released IP CR name matches what was allocated.
func TestGetPodAttachmentNetIPAMOnlyNADGone(t *testing.T) {
	now := metav1.Now()
	grace := int64(0)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:                       "test-pod",
			Namespace:                  metav1.NamespaceDefault,
			DeletionTimestamp:          &now,
			DeletionGracePeriodSeconds: &grace,
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name": "net1"}]`,
			},
		},
	}

	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		// NAD intentionally absent: it was deleted before the pod.
		Subnets: []*kubeovnv1.Subnet{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "ipam-net1"},
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock: "10.1.0.0/16",
					// IPAM-only provider: no ".ovn" suffix
					Provider: "net1.default",
				},
			},
		},
	})
	require.NoError(t, err)
	controller := fakeController.fakeController

	nets, err := controller.getPodAttachmentNet(pod)
	require.NoError(t, err)
	require.Len(t, nets, 1)
	assert.Equal(t, "net1.default", nets[0].ProviderName)
	assert.Equal(t, "ipam-net1", nets[0].Subnet.Name)
}

func TestReconcileRouteSubnetsEIPUsesPerFamilyPolicyMatch(t *testing.T) {
	const (
		nodeName   = "node1"
		podIPv4    = "10.40.0.13"
		podIPv6    = "2001:db8:1:801:1::d"
		dualPodIP  = podIPv4 + "," + podIPv6
		v4OnlyIP   = "10.42.0.6"
		nextHop    = "203.0.113.62"
		eipV4      = "203.0.113.26"
		macAddress = "00:00:00:00:00:01"
	)

	tests := []struct {
		name          string
		podIP         string
		nextHop       string
		snat          bool
		wantPolicies  []policyRouteMatch
		wantLegacyDel string
	}{
		{
			name:    "dual-stack pod with IPv4 external gateway",
			podIP:   dualPodIP,
			nextHop: nextHop + "/26",
			wantPolicies: []policyRouteMatch{
				{match: "ip4.src == " + podIPv4, nextHopIP: nextHop},
			},
			wantLegacyDel: "ip4.src == " + dualPodIP,
		},
		{
			name:    "IPv4-only pod keeps a single ip4.src match",
			podIP:   v4OnlyIP,
			nextHop: nextHop,
			wantPolicies: []policyRouteMatch{
				{match: "ip4.src == " + v4OnlyIP, nextHopIP: nextHop},
			},
		},
		{
			name:    "dual-stack pod with IPv6 external gateway",
			podIP:   dualPodIP,
			nextHop: "2001:db8:2::1",
			wantPolicies: []policyRouteMatch{
				{match: "ip6.src == " + podIPv6, nextHopIP: "2001:db8:2::1"},
			},
			wantLegacyDel: "ip4.src == " + dualPodIP,
		},
		{
			name:    "dual-stack pod with dual-stack external gateway",
			podIP:   dualPodIP,
			nextHop: nextHop + "/26,2001:db8:2::1/64",
			wantPolicies: []policyRouteMatch{
				{match: "ip4.src == " + podIPv4, nextHopIP: nextHop},
				{match: "ip6.src == " + podIPv6, nextHopIP: "2001:db8:2::1"},
			},
			wantLegacyDel: "ip4.src == " + dualPodIP,
		},
		{
			name:    "IPv4-only SNAT pod keeps a single ip4.src match",
			podIP:   v4OnlyIP,
			nextHop: nextHop,
			snat:    true,
			wantPolicies: []policyRouteMatch{
				{match: "ip4.src == " + v4OnlyIP, nextHopIP: nextHop},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			annotations := map[string]string{
				util.AllocatedAnnotation:     "true",
				util.IPAddressAnnotation:     tc.podIP,
				util.MacAddressAnnotation:    macAddress,
				util.LogicalSwitchAnnotation: "ovn-default",
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "repro-dualstack",
					Namespace:   metav1.NamespaceDefault,
					UID:         "pod-uid",
					Annotations: annotations,
				},
				Spec: corev1.PodSpec{NodeName: nodeName},
			}
			subnet := &kubeovnv1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "ovn-default"},
				Spec: kubeovnv1.SubnetSpec{
					CIDRBlock: "10.40.0.0/16,2001:db8:1:801:1::/80",
					Gateway:   "10.40.0.1,2001:db8:1:801:1::1",
					Protocol:  kubeovnv1.ProtocolDual,
					Provider:  util.OvnProvider,
					Vpc:       util.DefaultVpc,
					Default:   true,
				},
			}
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
					Annotations: map[string]string{
						util.PortNameAnnotation: nodeName,
					},
				},
			}
			gwCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      util.ExternalGatewayConfig,
					Namespace: metav1.NamespaceSystem,
				},
				Data: map[string]string{
					"external-gw-addr": tc.nextHop,
				},
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Pods:       []*corev1.Pod{pod},
				Nodes:      []*corev1.Node{node},
				Subnets:    []*kubeovnv1.Subnet{subnet},
				ConfigMaps: []*corev1.ConfigMap{gwCM},
			})
			require.NoError(t, err)
			fc.fakeController.config.EnableEipSnat = true
			fc.fakeController.config.ExternalGatewayConfigNS = metav1.NamespaceSystem

			portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)
			fc.mockOvnClient.EXPECT().ListPortGroups(gomock.Any()).Return(nil, nil).AnyTimes()
			fc.mockOvnClient.EXPECT().PortGroupAddPorts(gomock.Any(), portName).Return(nil)
			fc.mockOvnClient.EXPECT().PortGroupRemovePorts(gomock.Any(), portName).Return(nil)
			if tc.snat {
				pod.Annotations[util.SnatAnnotation] = eipV4
			} else {
				pod.Annotations[util.EipAnnotation] = eipV4
			}
			fc.mockOvnClient.EXPECT().UpdateDnatAndSnat(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			fc.mockOvnClient.EXPECT().UpdateSnat(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			fc.mockOvnClient.EXPECT().DeleteNats(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			if tc.wantLegacyDel != "" {
				fc.mockOvnClient.EXPECT().DeleteLogicalRouterPolicy(util.DefaultVpc, util.NorthGatewayRoutePolicyPriority, tc.wantLegacyDel).Return(nil)
			}
			for _, policy := range tc.wantPolicies {
				fc.mockOvnClient.EXPECT().AddLogicalRouterPolicy(
					util.DefaultVpc,
					util.NorthGatewayRoutePolicyPriority,
					policy.match,
					string(kubeovnv1.PolicyRouteActionReroute),
					[]string{policy.nextHopIP},
					([]string)(nil),
					map[string]string{"vendor": util.CniTypeName, "subnet": subnet.Name},
				).Return(nil)
			}

			err = fc.fakeController.reconcileRouteSubnets(pod, []*kubeovnNet{{
				ProviderName: util.OvnProvider,
				Subnet:       subnet,
				IsDefault:    true,
			}})
			require.NoError(t, err)
		})
	}
}

func TestPolicyRouteSrcMatches(t *testing.T) {
	tests := []struct {
		name    string
		podIP   string
		nextHop string
		want    []policyRouteMatch
	}{
		{
			name:    "dual-stack pod with IPv4 next hop",
			podIP:   "10.40.0.13,2001:db8:1:801:1::d",
			nextHop: "203.0.113.62",
			want:    []policyRouteMatch{{match: "ip4.src == 10.40.0.13", nextHopIP: "203.0.113.62"}},
		},
		{
			name:    "dual-stack pod with IPv6 next hop",
			podIP:   "10.40.0.13,2001:db8:1:801:1::d",
			nextHop: "2001:db8:2::1",
			want:    []policyRouteMatch{{match: "ip6.src == 2001:db8:1:801:1::d", nextHopIP: "2001:db8:2::1"}},
		},
		{
			name:    "IPv4-only pod",
			podIP:   "10.42.0.6",
			nextHop: "203.0.113.62",
			want:    []policyRouteMatch{{match: "ip4.src == 10.42.0.6", nextHopIP: "203.0.113.62"}},
		},
		{
			name:    "IPv6-only pod",
			podIP:   "2001:db8:1:801:1::d",
			nextHop: "2001:db8:2::1",
			want:    []policyRouteMatch{{match: "ip6.src == 2001:db8:1:801:1::d", nextHopIP: "2001:db8:2::1"}},
		},
		{
			name:    "family mismatch yields no match",
			podIP:   "2001:db8:1:801:1::d",
			nextHop: "203.0.113.62",
		},
		{
			name:    "dual-stack pod with dual-stack next hop",
			podIP:   "10.40.0.13,2001:db8:1:801:1::d",
			nextHop: "203.0.113.62,2001:db8:2::1",
			want: []policyRouteMatch{
				{match: "ip4.src == 10.40.0.13", nextHopIP: "203.0.113.62"},
				{match: "ip6.src == 2001:db8:1:801:1::d", nextHopIP: "2001:db8:2::1"},
			},
		},
		{
			name:    "dual-stack CIDR next hop strips prefixes per family",
			podIP:   "10.40.0.13,2001:db8:1:801:1::d",
			nextHop: "203.0.113.62/26,2001:db8:2::1/64",
			want: []policyRouteMatch{
				{match: "ip4.src == 10.40.0.13", nextHopIP: "203.0.113.62"},
				{match: "ip6.src == 2001:db8:1:801:1::d", nextHopIP: "2001:db8:2::1"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, policyRouteSrcMatches(tc.podIP, tc.nextHop))
		})
	}
}
