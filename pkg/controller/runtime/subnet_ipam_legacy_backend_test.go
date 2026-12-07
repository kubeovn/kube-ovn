package controllerruntime

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	legacycontroller "github.com/kubeovn/kube-ovn/pkg/controller"
)

type ownedSubnetIPAMBackendStub struct {
	recordingSubnetIPAMAddressBackend
	owner        legacycontroller.SubnetRuntimeIPAMOwner
	ownerCalls   int
	releaseOwner legacycontroller.SubnetRuntimeIPAMOwner
}

func (b *ownedSubnetIPAMBackendStub) OwnerFencingEnabled() bool { return true }

func (b *ownedSubnetIPAMBackendStub) ExistingSubnetRuntimeIPAMOwner(context.Context, string, string, string) (legacycontroller.SubnetRuntimeIPAMOwner, bool, error) {
	return b.owner, b.owner.Token != 0, nil
}

func (b *ownedSubnetIPAMBackendStub) ListSubnetRuntimeIPAMOwnedAddresses(context.Context, string) ([]legacycontroller.SubnetRuntimeIPAMAddressAllocation, error) {
	return nil, nil
}

func (b *ownedSubnetIPAMBackendStub) AllocateSubnetRuntimeIPAMRandomOwned(_ context.Context, podName, nicName, _, poolName string, skippedAddrs []string, checkConflict bool, owner legacycontroller.SubnetRuntimeIPAMOwner) (legacycontroller.SubnetRuntimeIPAMAddressResult, error) {
	b.lastPodName = podName
	b.lastNICName = nicName
	b.lastPoolName = poolName
	b.lastSkipped = slices.Clone(skippedAddrs)
	b.lastConflict = checkConflict
	b.owner = owner
	return b.allocateResult, nil
}

func (b *ownedSubnetIPAMBackendStub) AllocateSubnetRuntimeIPAMStaticOwned(context.Context, string, string, string, *string, string, bool, legacycontroller.SubnetRuntimeIPAMOwner) (legacycontroller.SubnetRuntimeIPAMAddressResult, error) {
	return b.allocateResult, nil
}

func (b *ownedSubnetIPAMBackendStub) ReleaseSubnetRuntimeIPAMByNicIfMatchesOwned(_ context.Context, _, _, _, _, _, _ string, owner legacycontroller.SubnetRuntimeIPAMOwner) error {
	b.releaseOwner = owner
	return nil
}

func (b *ownedSubnetIPAMBackendStub) BindSubnetRuntimeIPAMOwnerIfUnowned(context.Context, string, string, string, string, string, string, legacycontroller.SubnetRuntimeIPAMOwner) error {
	b.ownerCalls++
	return nil
}

func (b *ownedSubnetIPAMBackendStub) RebindSubnetRuntimeIPAMOwner(context.Context, string, string, string, string, string, string, legacycontroller.SubnetRuntimeIPAMOwner, legacycontroller.SubnetRuntimeIPAMOwner) error {
	b.ownerCalls++
	return nil
}

func TestSubnetRuntimeIPAMBackendRecoveryDropsReleasedReceipt(t *testing.T) {
	_, _, _, snapshot := newSubnetSideEffectWriterAPI(t, false)
	allocation := testDurableSubnetIPAMAllocation()
	allocation.uid = string(snapshot.UID)
	allocation.key.subnet = snapshot.Name
	allocation.identity = SubnetMutationIdentity{
		Name:            snapshot.Name,
		UID:             snapshot.UID,
		Generation:      snapshot.Generation,
		ResourceVersion: snapshot.ResourceVersion,
		Operation:       SubnetIPAMAddressAllocateOperation,
		WriterEpoch:     "old-epoch",
	}
	allocation.phase = subnetIPAMReceiptPhaseReleasing

	store := newMemorySubnetIPAMReceiptStore()
	require.NoError(t, store.Remember(t.Context(), allocation))
	backend, err := newSubnetRuntimeIPAMBackend(&recordingSubnetIPAMAddressBackend{}, store)
	require.NoError(t, err)

	recovered, err := backend.Recover(t.Context(), snapshot)
	require.NoError(t, err)
	require.Empty(t, recovered)
	_, found, err := store.Lookup(t.Context(), allocation.key)
	require.NoError(t, err)
	require.False(t, found)
}

func TestStrictSubnetRuntimeIPAMBackendRequiresOwnerFencing(t *testing.T) {
	store := newMemorySubnetIPAMReceiptStore()
	_, err := newStrictSubnetRuntimeIPAMBackend(&recordingSubnetIPAMAddressBackend{}, store)
	require.EqualError(t, err, "subnet runtime IPAM backend does not provide owner fencing")
	owned := &ownedSubnetIPAMBackendStub{}
	backend, err := newStrictSubnetRuntimeIPAMBackend(owned, store)
	require.NoError(t, err)
	require.NotNil(t, backend)
}

func TestSubnetRuntimeIPAMBackendPassesOwnerToRelease(t *testing.T) {
	owned := &ownedSubnetIPAMBackendStub{}
	backend, err := newSubnetRuntimeIPAMBackend(owned, newMemorySubnetIPAMReceiptStore())
	require.NoError(t, err)
	allocation := testDurableSubnetIPAMAllocation()
	require.NoError(t, backend.ReleaseIfMatches(t.Context(), allocation))
	require.Equal(t, legacycontroller.SubnetRuntimeIPAMOwner{
		Token: allocation.token, SubnetUID: allocation.uid,
		Generation: allocation.identity.Generation, ResourceVersion: allocation.identity.ResourceVersion,
		WriterEpoch: allocation.identity.WriterEpoch,
	}, owned.releaseOwner)
}

func TestSubnetRuntimeIPAMBackendPassesRandomOptionsToOwnedAllocation(t *testing.T) {
	owned := &ownedSubnetIPAMBackendStub{
		allocateResult: legacycontroller.SubnetRuntimeIPAMAddressResult{V4: "10.0.0.3"},
	}
	store := newMemorySubnetIPAMReceiptStore()
	backend, err := newStrictSubnetRuntimeIPAMBackend(owned, store)
	require.NoError(t, err)
	writer, _, _, snapshot := newSubnetSideEffectWriterAPI(t, false)
	adapter, err := newSubnetIPAMAdapterWithBackendAndStore(writer, backend, store)
	require.NoError(t, err)

	v4, _, _, receipt, err := adapter.AllocateRandomWithContextAndOptions(t.Context(), snapshot, "pod", "nic", "pool", []string{"10.0.0.1", "10.0.0.2"}, false)
	require.NoError(t, err)
	require.Equal(t, "10.0.0.3", v4)
	require.Equal(t, []string{"10.0.0.1", "10.0.0.2"}, owned.lastSkipped)
	require.False(t, owned.lastConflict)
	require.Equal(t, "pool", owned.lastPoolName)
	require.Equal(t, "nic", owned.lastNICName)
	require.NotZero(t, owned.owner.Token)
	require.Equal(t, receipt.(*subnetIPAMReceipt).allocation.token, owned.owner.Token)
}
