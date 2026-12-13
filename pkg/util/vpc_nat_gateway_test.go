package util

import (
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestGenNatGwName(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Test case 1",
			input:    "test-nat-gw",
			expected: "vpc-nat-gw-test-nat-gw",
		},
		{
			name:     "Test case 2",
			input:    "my-nat-gateway",
			expected: "vpc-nat-gw-my-nat-gateway",
		},
		{
			name:     "Test case 3",
			input:    "",
			expected: "vpc-nat-gw-",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := GenNatGwName(tc.input)
			if result != tc.expected {
				t.Errorf("Expected %s, but got %s", tc.expected, result)
			}
		})
	}
}

func TestGenNatGwNameWithCustomPrefix(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Test case 1",
			input:    "test-nat-gw",
			expected: "custom-prefix-test-nat-gw",
		},
		{
			name:     "Test case 2",
			input:    "my-nat-gateway",
			expected: "custom-prefix-my-nat-gateway",
		},
		{
			name:     "Test case 3",
			input:    "",
			expected: "custom-prefix-",
		},
	}

	// It is possible to override the default prefix appended to NAT GW statefulsets
	VpcNatGwNamePrefix = "custom-prefix"
	t.Cleanup(func() {
		VpcNatGwNamePrefix = VpcNatGwNameDefaultPrefix
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := GenNatGwName(tc.input)
			if result != tc.expected {
				t.Errorf("Expected %s, but got %s", tc.expected, result)
			}
		})
	}
}

func TestGenNatGwPodName(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Test case 1",
			input:    "test-nat-gw",
			expected: "vpc-nat-gw-test-nat-gw-0",
		},
		{
			name:     "Test case 2",
			input:    "my-nat-gateway",
			expected: "vpc-nat-gw-my-nat-gateway-0",
		},
		{
			name:     "Test case 3",
			input:    "",
			expected: "vpc-nat-gw--0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := GenNatGwPodName(tc.input)
			if result != tc.expected {
				t.Errorf("Expected %s, but got %s", tc.expected, result)
			}
		})
	}
}

func TestGenNatGwPodNameWithCustomPrefix(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Test case 1",
			input:    "test-nat-gw",
			expected: "another-prefix-test-nat-gw-0",
		},
		{
			name:     "Test case 2",
			input:    "my-nat-gateway",
			expected: "another-prefix-my-nat-gateway-0",
		},
		{
			name:     "Test case 3",
			input:    "",
			expected: "another-prefix--0",
		},
	}

	// It is possible to override the default prefix appended to NAT GW pods
	VpcNatGwNamePrefix = "another-prefix"
	t.Cleanup(func() {
		VpcNatGwNamePrefix = VpcNatGwNameDefaultPrefix
	})

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := GenNatGwPodName(tc.input)
			if result != tc.expected {
				t.Errorf("Expected %s, but got %s", tc.expected, result)
			}
		})
	}
}

func TestGetNatGwExternalNetwork(t *testing.T) {
	tests := []struct {
		name         string
		externalNets []string
		expected     string
	}{
		{
			name:         "External network specified",
			externalNets: []string{"custom-external-network"},
			expected:     "custom-external-network",
		},
		{
			name:         "External network not specified",
			externalNets: []string{},
			expected:     vpcExternalNet,
		},
		{
			name:         "Multiple external networks specified",
			externalNets: []string{"custom-external-network1", "custom-external-network2"},
			expected:     "custom-external-network1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := GetNatGwExternalNetwork(tc.externalNets)
			if result != tc.expected {
				t.Errorf("got %v, but want %v", result, tc.expected)
			}
		})
	}
}

func TestGenNatGwLabels(t *testing.T) {
	tests := []struct {
		name     string
		gwName   string
		expected map[string]string
	}{
		{
			name:   "Gateway name filled",
			gwName: "test-gateway",
			expected: map[string]string{
				"app":              "vpc-nat-gw-test-gateway",
				VpcNatGatewayLabel: "true",
			},
		},
		{
			name:   "Gateway label empty",
			gwName: "",
			expected: map[string]string{
				"app":              "vpc-nat-gw-",
				VpcNatGatewayLabel: "true",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := GenNatGwLabels(tc.gwName)
			if !reflect.DeepEqual(tc.expected, result) {
				t.Errorf("got %v, but want %v", result, tc.expected)
			}
		})
	}
}

func TestValidateNatGwStatefulSetNameLength(t *testing.T) {
	const explicitPrefix = "vpc-nat-gw"
	maxGwNameLen := NatGwStatefulSetNameMaxLength - len(explicitPrefix) - 1
	validGwName := strings.Repeat("a", maxGwNameLen)
	invalidGwName := strings.Repeat("a", maxGwNameLen+1)

	if err := ValidateNatGwStatefulSetNameLength(explicitPrefix, validGwName); err != nil {
		t.Fatalf("expected valid gateway name length, got error: %v", err)
	}

	err := ValidateNatGwStatefulSetNameLength(explicitPrefix, invalidGwName)
	if err == nil {
		t.Fatalf("expected error for overly long gateway name, got nil")
	}
}

func TestGenNatGwSelectors(t *testing.T) {
	tests := []struct {
		name      string
		selectors []string
		expected  map[string]string
	}{
		{
			name:      "One selector",
			selectors: []string{"kubernetes.io/hostname: kube-ovn-worker"},
			expected: map[string]string{
				"kubernetes.io/hostname": "kube-ovn-worker",
			},
		},
		{
			name:      "Empty selector",
			selectors: []string{},
			expected:  map[string]string{},
		},
		{
			name:      "Multiple selectors",
			selectors: []string{"kubernetes.io/hostname: kube-ovn-worker", "kubernetes.io/os: linux"},
			expected: map[string]string{
				"kubernetes.io/hostname": "kube-ovn-worker",
				"kubernetes.io/os":       "linux",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := GenNatGwSelectors(tc.selectors)
			if !reflect.DeepEqual(tc.expected, result) {
				t.Errorf("got %v, but want %v", result, tc.expected)
			}
		})
	}
}

func TestGenNatGwPodAnnotations(t *testing.T) {
	tests := []struct {
		name                 string
		gw                   v1.VpcNatGateway
		externalNadNamespace string
		externalNadName      string
		provider             string
		additionalNetworks   string
		enableNonPrimaryCNI  bool
		expected             map[string]string
		expectError          bool
	}{
		{
			name: "Empty provider defaults to ovn",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             "",
			additionalNetworks:   "",
			expected: map[string]string{
				VpcNatGatewayAnnotation:      "test-gateway",
				nadv1.NetworkAttachmentAnnot: "kube-system/external-subnet",
				LogicalSwitchAnnotation:      "internal-subnet",
				IPAddressAnnotation:          "10.20.30.40",
			},
			expectError: false,
		},
		{
			name: "All fields provided with ovn provider",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             OvnProvider,
			additionalNetworks:   "",
			expected: map[string]string{
				VpcNatGatewayAnnotation:      "test-gateway",
				nadv1.NetworkAttachmentAnnot: "kube-system/external-subnet",
				LogicalSwitchAnnotation:      "internal-subnet",
				IPAddressAnnotation:          "10.20.30.40",
			},
			expectError: false,
		},
		{
			name: "Primary CNI with NAD provider overrides default network",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             "subnet.namespace.ovn",
			additionalNetworks:   "",
			expected: map[string]string{
				VpcNatGatewayAnnotation:      "test-gateway",
				nadv1.NetworkAttachmentAnnot: "kube-system/external-subnet",
				fmt.Sprintf(LogicalSwitchAnnotationTemplate, "subnet.namespace.ovn"): "internal-subnet",
				fmt.Sprintf(IPAddressAnnotationTemplate, "subnet.namespace.ovn"):     "10.20.30.40",
				DefaultNetworkAnnotation: "namespace/subnet",
			},
			expectError: false,
		},
		{
			name: "Primary CNI with NAD provider and additional networks",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             "subnet.namespace.ovn",
			additionalNetworks:   "default/extra-net1, default/extra-net2",
			expected: map[string]string{
				VpcNatGatewayAnnotation:      "test-gateway",
				nadv1.NetworkAttachmentAnnot: "default/extra-net1, default/extra-net2, kube-system/external-subnet",
				fmt.Sprintf(LogicalSwitchAnnotationTemplate, "subnet.namespace.ovn"): "internal-subnet",
				fmt.Sprintf(IPAddressAnnotationTemplate, "subnet.namespace.ovn"):     "10.20.30.40",
				DefaultNetworkAnnotation: "namespace/subnet",
			},
			expectError: false,
		},
		{
			name: "Non-primary CNI with NAD provider skips default network override",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             "subnet.namespace.ovn",
			additionalNetworks:   "",
			enableNonPrimaryCNI:  true,
			expected: map[string]string{
				VpcNatGatewayAnnotation:      "test-gateway",
				nadv1.NetworkAttachmentAnnot: "kube-system/external-subnet",
				fmt.Sprintf(LogicalSwitchAnnotationTemplate, "subnet.namespace.ovn"): "internal-subnet",
				fmt.Sprintf(IPAddressAnnotationTemplate, "subnet.namespace.ovn"):     "10.20.30.40",
			},
			expectError: false,
		},
		{
			name: "Non-primary CNI with NAD provider and additional networks",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             "subnet.namespace.ovn",
			additionalNetworks:   "default/tenant-nad",
			enableNonPrimaryCNI:  true,
			expected: map[string]string{
				VpcNatGatewayAnnotation:      "test-gateway",
				nadv1.NetworkAttachmentAnnot: "default/tenant-nad, kube-system/external-subnet",
				fmt.Sprintf(LogicalSwitchAnnotationTemplate, "subnet.namespace.ovn"): "internal-subnet",
				fmt.Sprintf(IPAddressAnnotationTemplate, "subnet.namespace.ovn"):     "10.20.30.40",
			},
			expectError: false,
		},
		{
			name: "No static LAN IP",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             OvnProvider,
			additionalNetworks:   "",
			expected: map[string]string{
				VpcNatGatewayAnnotation:      "test-gateway",
				nadv1.NetworkAttachmentAnnot: "kube-system/external-subnet",
				LogicalSwitchAnnotation:      "internal-subnet",
			},
			expectError: false,
		},
		{
			name: "Invalid provider syntax under primary CNI returns error",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             "invalid-provider",
			additionalNetworks:   "",
			expected:             nil,
			expectError:          true,
		},
		{
			name: "Invalid provider syntax under non-primary CNI still returns error",
			gw: v1.VpcNatGateway{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-gateway",
				},
				Spec: v1.VpcNatGatewaySpec{
					Subnet: "internal-subnet",
					LanIP:  "10.20.30.40",
				},
			},
			externalNadName:      "external-subnet",
			externalNadNamespace: metav1.NamespaceSystem,
			provider:             "invalid-provider",
			additionalNetworks:   "",
			enableNonPrimaryCNI:  true,
			expected:             nil,
			expectError:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := GenNatGwPodAnnotations(nil, &tc.gw, tc.externalNadNamespace, tc.externalNadName, tc.provider, tc.additionalNetworks, tc.enableNonPrimaryCNI)
			if (err != nil) != tc.expectError {
				t.Errorf("expected error: %v, but got: %v", tc.expectError, err)
			}
			if !reflect.DeepEqual(tc.expected, result) {
				t.Errorf("got %v, but want %v", result, tc.expected)
			}
		})
	}
}

func TestGenNatGwBgpSpeakerContainer(t *testing.T) {
	tests := []struct {
		name          string
		speakerImage  string
		gatewayName   string
		speakerParams v1.VpcBgpSpeaker
		mustError     bool
	}{
		{
			name:          "Speaker with missing params",
			speakerImage:  "kubeovn.io/fake/image:latest",
			gatewayName:   "test-gateway",
			speakerParams: v1.VpcBgpSpeaker{},
			mustError:     true,
		},
		{
			name:         "Speaker dualstack neighbors",
			speakerImage: "kubeovn.io/fake/image:latest",
			gatewayName:  "working-fw",
			speakerParams: v1.VpcBgpSpeaker{
				ASN:       123456,
				RemoteASN: 213219,
				Neighbors: []string{"10.10.10.10", "fd00::a", "1.2.3.4", "fd00:c00f:ee::"},
			},
			mustError: false,
		},
		{
			name:         "Only v6 neighbors",
			speakerImage: "kubeovn.io/fake/image:latest",
			gatewayName:  "working-fw",
			speakerParams: v1.VpcBgpSpeaker{
				ASN:       123456,
				RemoteASN: 213219,
				Neighbors: []string{"fd00::a", "fd00:c00f:ee::"},
			},
			mustError: false,
		},
		{
			name:         "Only v4 neighbors",
			speakerImage: "kubeovn.io/fake/image:latest",
			gatewayName:  "working-fw",
			speakerParams: v1.VpcBgpSpeaker{
				ASN:       123456,
				RemoteASN: 213219,
				Neighbors: []string{"10.10.10.10", "1.2.3.4"},
			},
			mustError: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := GenNatGwBgpSpeakerContainer(tc.speakerParams, tc.speakerImage, tc.gatewayName)
			if !tc.mustError && err != nil {
				t.Errorf("generation returned error: %s", err.Error())
			} else if tc.mustError && err != nil {
				return
			}

			if result.Name != "vpc-nat-gw-speaker" {
				t.Errorf("speaker container doesn't have the right name, expected vpc-nat-gw-speaker, got %s", result.Name)
			}

			if result.Image != tc.speakerImage {
				t.Errorf("speaker container has wrong image, expected %s, got %s", tc.speakerImage, result.Image)
			}

			// Speaker MUST be in NAT GW mode
			if result.Args[0] != "--nat-gw-mode" {
				t.Errorf("speaker not running in NAT gateway mode")
			}

			// Check we inject the gateway name correctly, used by the speaker to retrieve EIPs by ownership
			firstEnv := result.Env[0]
			if firstEnv.Name != EnvGatewayName || firstEnv.Value != tc.gatewayName {
				t.Errorf("gateway name env injection is faulty, got %v", firstEnv)
			}
		})
	}
}

func TestIsNatGwHAMode(t *testing.T) {
	tests := []struct {
		name string
		gw   *v1.VpcNatGateway
		want bool
	}{
		{
			name: "HA mode (replicas > 1)",
			gw: &v1.VpcNatGateway{
				Spec: v1.VpcNatGatewaySpec{
					Replicas: 2,
				},
			},
			want: true,
		},
		{
			name: "Non-HA mode (replicas = 1)",
			gw: &v1.VpcNatGateway{
				Spec: v1.VpcNatGatewaySpec{
					Replicas: 1,
				},
			},
			want: false,
		},
		{
			name: "Non-HA mode (replicas = 0, which defaults to 1)",
			gw: &v1.VpcNatGateway{
				Spec: v1.VpcNatGatewaySpec{
					Replicas: 0,
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNatGwHAMode(tt.gw); got != tt.want {
				t.Errorf("IsNatGwHAMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGroupInternalCIDRsAndNextHops(t *testing.T) {
	internalCIDRs := []string{"10.0.0.0/24", "fd00::/64", "10.0.1.0/24"}
	nextHops := map[string]string{
		"node1": "192.168.1.1",
		"node2": "fd00:1::1",
		"node3": "192.168.1.2",
	}

	cidrsByAF, nextHopsByAF := GroupInternalCIDRsAndNextHops(internalCIDRs, nextHops)

	require.Equal(t, []string{"10.0.0.0/24", "10.0.1.0/24"}, cidrsByAF[4])
	require.Equal(t, []string{"fd00::/64"}, cidrsByAF[6])

	require.Equal(t, map[string]string{"node1": "192.168.1.1", "node3": "192.168.1.2"}, nextHopsByAF[4])
	require.Equal(t, map[string]string{"node2": "fd00:1::1"}, nextHopsByAF[6])
}

func TestGetImagePullSecrets(t *testing.T) {
	tests := []struct {
		name       string
		secretName string
		expected   []corev1.LocalObjectReference
	}{
		{
			name:       "empty secret name",
			secretName: "",
			expected:   nil,
		},
		{
			name:       "whitespace only",
			secretName: "   ",
			expected:   nil,
		},
		{
			name:       "secret name",
			secretName: "my-secret",
			expected: []corev1.LocalObjectReference{
				{Name: "my-secret"},
			},
		},
		{
			name:       "secret name with leading and trailing whitespace",
			secretName: "  my-secret  ",
			expected: []corev1.LocalObjectReference{
				{Name: "my-secret"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetImagePullSecrets(tt.secretName)

			if !reflect.DeepEqual(got, tt.expected) {
				t.Errorf("GetImagePullSecrets(%q) = %v, want %v",
					tt.secretName, got, tt.expected)
			}
		})
	}
}

func TestIsNatGwConntrackSyncEnabled(t *testing.T) {
	testCases := []struct {
		name     string
		replicas int32
		enabled  bool
		expected bool
	}{
		{name: "enabled in HA mode", replicas: 2, enabled: true, expected: true},
		{name: "disabled in HA mode", replicas: 2, enabled: false, expected: false},
		{name: "enabled without HA", replicas: 1, enabled: true, expected: false},
		{name: "enabled without replicas", replicas: 0, enabled: true, expected: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gw := &v1.VpcNatGateway{
				Spec: v1.VpcNatGatewaySpec{
					Replicas:      tc.replicas,
					ConntrackSync: v1.VpcNatGatewayConntrackSyncConfig{Enabled: tc.enabled},
				},
			}
			require.Equal(t, tc.expected, IsNatGwConntrackSyncEnabled(gw))
		})
	}
}

func TestGenNatGwConntrackSyncGroup(t *testing.T) {
	const uid = "0a3b2f06-5f6e-4f5c-8f60-9f5f3a2b1c4d"

	group := GenNatGwConntrackSyncGroup(uid)
	require.Equal(t, group, GenNatGwConntrackSyncGroup(uid), "the group of a gateway must not change between reconciliations")

	ip := net.ParseIP(group)
	require.NotNil(t, ip, "group %s is not an IP address", group)
	require.NotNil(t, ip.To4(), "group %s is not an IPv4 address", group)
	require.True(t, ip.IsMulticast(), "group %s is not a multicast address", group)
	require.False(t, ip.IsLinkLocalMulticast(), "group %s is reserved for link-local control traffic", group)
	require.True(t, strings.HasPrefix(group, "239."), "group %s is outside the administratively scoped block", group)

	// Two gateways sharing a subnet must not exchange their conntrack entries.
	groups := make(map[string]string, 1000)
	for i := range 1000 {
		other := fmt.Sprintf("%s-%d", uid, i)
		group := GenNatGwConntrackSyncGroup(other)
		require.NotContains(t, groups, group, "uid %s and %s derive the same group %s", other, groups[group], group)
		groups[group] = other

		octets := strings.Split(group, ".")
		require.Len(t, octets, 4)
		require.NotEqual(t, "255", octets[1], "group %s is in the local scope block 239.255.0.0/16", group)
		require.NotContains(t, []string{"0", "255"}, octets[3], "group %s uses a reserved host octet", group)
	}
}

func TestNatGwConntrackSyncGroupAndPort(t *testing.T) {
	gw := &v1.VpcNatGateway{
		UID:  "0a3b2f06-5f6e-4f5c-8f60-9f5f3a2b1c4d",
		Spec: v1.VpcNatGatewaySpec{Replicas: 2},
	}

	// Nothing configured: the group is derived from the UID and the port is the default one.
	require.Equal(t, GenNatGwConntrackSyncGroup(string(gw.UID)), NatGwConntrackSyncGroup(gw))
	require.Equal(t, int32(NatGwConntrackSyncDefaultPort), NatGwConntrackSyncPort(gw))

	gw.Spec.ConntrackSync.MulticastGroup = "239.1.2.3"
	gw.Spec.ConntrackSync.Port = 4000
	require.Equal(t, "239.1.2.3", NatGwConntrackSyncGroup(gw))
	require.Equal(t, int32(4000), NatGwConntrackSyncPort(gw))
}

func TestIsNatGwActiveBackup(t *testing.T) {
	gw := &v1.VpcNatGateway{Spec: v1.VpcNatGatewaySpec{Replicas: 2, HAMode: v1.VpcNatGatewayHAModeActiveBackup}}
	require.True(t, IsNatGwActiveBackup(gw))

	gw.Spec.Replicas = 1
	require.False(t, IsNatGwActiveBackup(gw), "a single replica has no backup")

	gw.Spec.Replicas, gw.Spec.HAMode = 2, ""
	require.False(t, IsNatGwActiveBackup(gw), "ActiveActive is the default")
}
