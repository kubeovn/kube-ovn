package ko

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadBalancerOwnersUsesStableMetadata(t *testing.T) {
	inventory := loadBalancerInventory{ExternalIDs: map[string]string{
		lbOwnerKindKey: lbOwnerService, lbOwnerNamespaceKey: "default", lbOwnerNameKey: "web", lbOwnerUIDKey: "service-uid",
	}}
	owners := loadBalancerOwners(inventory, []loadBalancerServiceCandidate{{namespace: "default", name: "web", uid: "service-uid"}}, nil)
	require.Equal(t, []loadBalancerOwnerEvidence{{Kind: lbOwnerService, Namespace: "default", Name: "web", UID: "service-uid", Source: "external_ids"}}, owners)
}

func TestLoadBalancerOwnersReportsAmbiguousLegacyVIP(t *testing.T) {
	inventory := loadBalancerInventory{VIPs: map[string]string{"10.96.0.10:80": "10.0.0.2:8080"}}
	services := []loadBalancerServiceCandidate{
		{namespace: "default", name: "web", uid: "web-uid", vips: []string{"10.96.0.10"}},
		{namespace: "other", name: "web", uid: "other-uid", vips: []string{"10.96.0.10"}},
	}
	owners := loadBalancerOwners(inventory, services, nil)
	require.Len(t, owners, 2)
	require.Equal(t, "default", owners[0].Namespace)
	require.Equal(t, "other", owners[1].Namespace)
}

func TestLoadBalancerOwnersReportsMissingStableOwner(t *testing.T) {
	inventory := loadBalancerInventory{ExternalIDs: map[string]string{lbOwnerKindKey: lbOwnerDnat, lbOwnerNameKey: "dnat", lbOwnerUIDKey: "missing"}}
	owners := loadBalancerOwners(inventory, nil, []loadBalancerDnatCandidate{{name: "dnat", uid: "current"}})
	require.Empty(t, owners)
}

func TestLegacySharedLoadBalancerName(t *testing.T) {
	require.True(t, isLegacySharedLoadBalancer("cluster-tcp-loadbalancer"))
	require.True(t, isLegacySharedLoadBalancer("vpc-blue-tcp-load"))
	require.False(t, isLegacySharedLoadBalancer("service:default/web:tcp:internal"))
}

func TestOVSUUIDParsing(t *testing.T) {
	value := []any{"set", []any{[]any{"uuid", "uuid-a"}, []any{"uuid", "uuid-b"}}}
	require.Equal(t, []string{"uuid-a", "uuid-b"}, ovsUUIDs(value))
	require.Equal(t, "uuid-a", rowUUID([]any{"uuid", "uuid-a"}))
}
