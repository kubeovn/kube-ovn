package v2alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestSchemeRegistersOnlyTheV2TopologyResources(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, AddToScheme(scheme))

	for _, kind := range []string{"NetworkFabric", "RoutingDomain", "NetworkSegment", "OvnZone", "SegmentSlice"} {
		gvk := SchemeGroupVersion.WithKind(kind)
		obj, err := scheme.New(gvk)
		require.NoError(t, err, kind)
		kinds, _, err := scheme.ObjectKinds(obj)
		require.NoError(t, err, kind)
		require.Contains(t, kinds, gvk, kind)
	}
}

func TestNodePartitionedHostRouteSegmentRoundTrips(t *testing.T) {
	original := &NetworkSegment{
		TypeMeta:   metav1.TypeMeta{APIVersion: SchemeGroupVersion.String(), Kind: "NetworkSegment"},
		ObjectMeta: metav1.ObjectMeta{Name: "payments"},
		Spec: NetworkSegmentSpec{
			RoutingDomainRef: "production",
			Topology:         SegmentTopologyNodePartition,
			PodInterface:     PodInterfaceModeHostRoute,
			AddressPools:     AddressPools{IPv4CIDR: "10.30.0.0/24", IPv6CIDR: "2001:db8:30::/64"},
			ChildPrefixLengths: &PrefixLengths{
				IPv4: 26,
				IPv6: 80,
			},
			GatewayPolicy: GatewayPolicy{Mode: "PerZone"},
		},
	}

	copy := original.DeepCopy()
	require.Equal(t, original, copy)
	require.Equal(t, SchemeGroupVersion.String(), original.APIVersion)
	require.Equal(t, "NetworkSegment", original.Kind)
}
