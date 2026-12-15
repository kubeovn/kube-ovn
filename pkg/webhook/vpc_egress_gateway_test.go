package webhook

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestVpcEgressGatewayConntrackAdmission(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, ovnv1.AddToScheme(scheme))
	defaultVPC := &ovnv1.Vpc{
		Name:   "custom-default-vpc",
		Status: ovnv1.VpcStatus{Default: true, DefaultLogicalSwitch: "default-internal"},
	}
	gateway := &ovnv1.VpcEgressGateway{
		Name: "gateway", Namespace: "ns",
		Spec: ovnv1.VpcEgressGatewaySpec{
			Replicas:       2,
			BgpConf:        "router",
			ExternalSubnet: "external",
			ExternalVIPs:   []string{"198.51.100.10"},
			Policies:       []ovnv1.VpcEgressGatewayPolicy{{SNAT: true, Subnets: []string{"default-internal"}}},
			ConntrackSync: &ovnv1.VpcEgressGatewayConntrackSyncConfig{
				Enabled: true, MulticastGroup: "239.33.0.1",
			},
		},
	}
	peer := gateway.DeepCopy()
	peer.Name, peer.Namespace = "peer", "other"
	peerIPv6 := peer.DeepCopy()
	peerIPv6.Spec.ConntrackSync.MulticastGroup = "FF15:0::42"
	peerWithUniqueChannel := peer.DeepCopy()
	peerWithUniqueChannel.Spec.ConntrackSync.MulticastGroup = "239.33.0.2"
	nat := &ovnv1.VpcNatGateway{
		Name: "nat",
		Spec: ovnv1.VpcNatGatewaySpec{
			Replicas: 2,
			Subnet:   "default-internal",
			ConntrackSync: ovnv1.VpcNatGatewayConntrackSyncConfig{
				Enabled: true, MulticastGroup: "239.33.0.1",
			},
		},
	}
	for _, tc := range []struct {
		name, cidr, group, message string
		other                      client.Object
	}{
		{name: "default dual-stack", cidr: "10.0.0.0/24,fd00::/64"},
		{name: "default IPv6-only", cidr: "fd00::/64"},
		{name: "IPv4 channel on IPv6-only subnet", cidr: "fd00::/64", group: "239.33.0.1", message: "requires IPv4 on internal subnet"},
		{name: "IPv6 channel on IPv4-only subnet", cidr: "10.0.0.0/24", group: "ff15::42", message: "requires IPv6 on internal subnet"},
		{name: "egress gateway channel conflict", cidr: "10.0.0.0/24", group: "239.33.0.1", message: "VpcEgressGateway other/peer uses conntrack sync channel", other: peer},
		{name: "equivalent IPv6 channel conflict", cidr: "fd00::/64", group: "ff15::42", message: "VpcEgressGateway other/peer uses conntrack sync channel [ff15::42]:3780", other: peerIPv6},
		{name: "duplicate external VIP", cidr: "10.0.0.0/24", other: peerWithUniqueChannel, message: "overlaps addresses"},
		{name: "NAT gateway channel conflict", cidr: "10.0.0.0/24", group: "239.33.0.1", message: "VpcNatGateway nat uses conntrack sync channel", other: nat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := gateway.DeepCopy()
			candidate.Spec.ConntrackSync.MulticastGroup = tc.group
			raw, err := json.Marshal(candidate)
			require.NoError(t, err)
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultVPC, &ovnv1.Subnet{
				Name: "default-internal", Spec: ovnv1.SubnetSpec{CIDRBlock: tc.cidr},
			}, &ovnv1.Subnet{Name: "external", Spec: ovnv1.SubnetSpec{
				CIDRBlock: "198.51.100.0/24", ExcludeIps: []string{"198.51.100.10"},
			}})
			if tc.other != nil {
				builder.WithObjects(tc.other)
			}
			hook := &ValidatingHook{decoder: admission.NewDecoder(scheme), apiReader: builder.Build()}
			res := hook.VpcEgressGatewayCreateOrUpdateHook(t.Context(), admission.Request{
				Object: runtime.RawExtension{Raw: raw},
			})
			if tc.message != "" {
				require.False(t, res.Allowed)
				require.Contains(t, res.Result.Message, tc.message)
			} else {
				require.True(t, res.Allowed, "%v", res.Result)
			}
		})
	}
}
