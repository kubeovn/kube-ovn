package controllerruntime

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	legacycontroller "github.com/kubeovn/kube-ovn/pkg/controller"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
)

type subnetRuntimeIPAMBackend struct {
	backend        legacycontroller.SubnetRuntimeIPAMAddressBackend
	owned          legacycontroller.SubnetRuntimeIPAMOwnedAddressBackend
	store          subnetIPAMReceiptStore
	recoveryWriter *subnetSideEffectWriter
}

func newSubnetRuntimeIPAMBackend(backend legacycontroller.SubnetRuntimeIPAMAddressBackend, store subnetIPAMReceiptStore) (*subnetRuntimeIPAMBackend, error) {
	if backend == nil || store == nil {
		return nil, errors.New("subnet runtime IPAM backend requires an address backend and receipt store")
	}
	owned, _ := backend.(legacycontroller.SubnetRuntimeIPAMOwnedAddressBackend)
	return &subnetRuntimeIPAMBackend{backend: backend, owned: owned, store: store}, nil
}

func newStrictSubnetRuntimeIPAMBackend(backend legacycontroller.SubnetRuntimeIPAMAddressBackend, store subnetIPAMReceiptStore) (*subnetRuntimeIPAMBackend, error) {
	runtimeBackend, err := newSubnetRuntimeIPAMBackend(backend, store)
	if err != nil {
		return nil, err
	}
	if runtimeBackend.owned == nil {
		return nil, errors.New("subnet runtime IPAM backend does not provide owner fencing")
	}
	return runtimeBackend, nil
}

func (b *subnetRuntimeIPAMBackend) OwnerFencingEnabled() bool {
	return b.owned != nil
}

func (b *subnetRuntimeIPAMBackend) ExistingAllocation(ctx context.Context, subnetName, podName, nicName string) (subnetIPAMAddress, bool, error) {
	result, found, err := b.backend.ExistingSubnetRuntimeIPAMAddress(ctx, podName, nicName, subnetName)
	return subnetIPAMAddress{v4: result.V4, v6: result.V6, mac: result.MAC}, found, err
}

func (b *subnetRuntimeIPAMBackend) ExistingAllocationOwner(ctx context.Context, subnetName, podName, nicName string) (subnetIPAMAllocation, bool, error) {
	if b.owned == nil {
		return subnetIPAMAllocation{}, false, ErrSubnetIPAMRecoveryUnavailable
	}
	address, found, err := b.ExistingAllocation(ctx, subnetName, podName, nicName)
	if err != nil || !found {
		return subnetIPAMAllocation{}, found, err
	}
	owner, ownerFound, err := b.owned.ExistingSubnetRuntimeIPAMOwner(ctx, podName, nicName, subnetName)
	if err != nil {
		return subnetIPAMAllocation{}, false, err
	}
	if !ownerFound {
		return subnetIPAMAllocation{}, false, ErrSubnetIPAMRecoveryUnsafe
	}
	return subnetIPAMAllocation{
		key:      subnetIPAMKey{subnet: subnetName, pod: podName, nic: nicName},
		token:    owner.Token,
		uid:      owner.SubnetUID,
		address:  address,
		identity: SubnetMutationIdentity{Name: subnetName, UID: types.UID(owner.SubnetUID), Generation: owner.Generation, ResourceVersion: owner.ResourceVersion, Operation: SubnetIPAMAddressAllocateOperation, WriterEpoch: owner.WriterEpoch},
	}, true, nil
}

func (b *subnetRuntimeIPAMBackend) BindIdentity(ctx context.Context, snapshot SubnetWriteSnapshot) error {
	binder, ok := b.backend.(legacycontroller.SubnetRuntimeIPAMIdentityBinder)
	if !ok {
		return ErrSubnetIPAMRecoveryUnavailable
	}
	err := binder.BindSubnetRuntimeIPAMIdentity(ctx, snapshot.Name, string(snapshot.UID))
	if errors.Is(err, ipam.ErrNoSubnet) {
		// New Subnets can arrive after the startup IPAM inventory was built.
		// Recovery still checks durable records before registration proceeds.
		return nil
	}
	return err
}

func (b *subnetRuntimeIPAMBackend) ListExisting(ctx context.Context, snapshot SubnetWriteSnapshot) ([]subnetIPAMAllocation, error) {
	var allocations []legacycontroller.SubnetRuntimeIPAMAddressAllocation
	var err error
	if b.owned != nil {
		allocations, err = b.owned.ListSubnetRuntimeIPAMOwnedAddresses(ctx, snapshot.Name)
	} else {
		allocations, err = b.backend.ListSubnetRuntimeIPAMAddresses(ctx, snapshot.Name)
	}
	if err != nil {
		return nil, err
	}
	result := make([]subnetIPAMAllocation, 0, len(allocations))
	for _, allocation := range allocations {
		converted := subnetIPAMAllocation{
			key:     subnetIPAMKey{subnet: snapshot.Name, pod: allocation.PodName, nic: allocation.NICName},
			uid:     allocation.SubnetUID,
			address: subnetIPAMAddress{v4: allocation.V4, v6: allocation.V6, mac: allocation.MAC},
		}
		if b.owned != nil {
			converted.token = allocation.Owner.Token
			converted.identity = SubnetMutationIdentity{Name: snapshot.Name, UID: types.UID(allocation.Owner.SubnetUID), Generation: allocation.Owner.Generation, ResourceVersion: allocation.Owner.ResourceVersion, Operation: SubnetIPAMAddressAllocateOperation, WriterEpoch: allocation.Owner.WriterEpoch}
		}
		result = append(result, converted)
	}
	return result, nil
}

func (b *subnetRuntimeIPAMBackend) AllocateRandomWithOptions(ctx context.Context, podName, nicName, subnetName, poolName string, skippedAddrs []string, checkConflict bool) (subnetIPAMAddress, error) {
	result, err := b.backend.AllocateSubnetRuntimeIPAMRandom(ctx, podName, nicName, subnetName, poolName, skippedAddrs, checkConflict)
	return subnetIPAMAddress{v4: result.V4, v6: result.V6, mac: result.MAC}, err
}

func (b *subnetRuntimeIPAMBackend) AllocateRandomOwnedWithOptions(ctx context.Context, allocation subnetIPAMAllocation, poolName string, skippedAddrs []string, checkConflict bool) (subnetIPAMAddress, error) {
	if b.owned == nil {
		return subnetIPAMAddress{}, ErrSubnetIPAMRecoveryUnavailable
	}
	owner := legacycontroller.SubnetRuntimeIPAMOwner{Token: allocation.token, SubnetUID: allocation.uid, Generation: allocation.identity.Generation, ResourceVersion: allocation.identity.ResourceVersion, WriterEpoch: allocation.identity.WriterEpoch}
	result, err := b.owned.AllocateSubnetRuntimeIPAMRandomOwned(ctx, allocation.key.pod, allocation.key.nic, allocation.key.subnet, poolName, skippedAddrs, checkConflict, owner)
	return subnetIPAMAddress{v4: result.V4, v6: result.V6, mac: result.MAC}, err
}

func (b *subnetRuntimeIPAMBackend) AllocateStatic(ctx context.Context, podName, nicName, requestedIP string, mac *string, subnetName string, checkConflict bool) (subnetIPAMAddress, error) {
	result, err := b.backend.AllocateSubnetRuntimeIPAMStatic(ctx, podName, nicName, requestedIP, mac, subnetName, checkConflict)
	return subnetIPAMAddress{v4: result.V4, v6: result.V6, mac: result.MAC}, err
}

func (b *subnetRuntimeIPAMBackend) AllocateStaticOwned(ctx context.Context, allocation subnetIPAMAllocation, requestedIP string, mac *string, checkConflict bool) (subnetIPAMAddress, error) {
	if b.owned == nil {
		return subnetIPAMAddress{}, ErrSubnetIPAMRecoveryUnavailable
	}
	owner := legacycontroller.SubnetRuntimeIPAMOwner{Token: allocation.token, SubnetUID: allocation.uid, Generation: allocation.identity.Generation, ResourceVersion: allocation.identity.ResourceVersion, WriterEpoch: allocation.identity.WriterEpoch}
	result, err := b.owned.AllocateSubnetRuntimeIPAMStaticOwned(ctx, allocation.key.pod, allocation.key.nic, requestedIP, mac, allocation.key.subnet, checkConflict, owner)
	return subnetIPAMAddress{v4: result.V4, v6: result.V6, mac: result.MAC}, err
}

func (b *subnetRuntimeIPAMBackend) ReleaseIfMatches(ctx context.Context, allocation subnetIPAMAllocation) error {
	if b.owned != nil {
		owner := legacycontroller.SubnetRuntimeIPAMOwner{Token: allocation.token, SubnetUID: allocation.uid, Generation: allocation.identity.Generation, ResourceVersion: allocation.identity.ResourceVersion, WriterEpoch: allocation.identity.WriterEpoch}
		return b.owned.ReleaseSubnetRuntimeIPAMByNicIfMatchesOwned(ctx, allocation.key.pod, allocation.key.nic, allocation.key.subnet, allocation.address.v4, allocation.address.v6, allocation.address.mac, owner)
	}
	return b.backend.ReleaseSubnetRuntimeIPAMByNicIfMatches(ctx, allocation.key.pod, allocation.key.nic, allocation.key.subnet, allocation.address.v4, allocation.address.v6, allocation.address.mac)
}

func (b *subnetRuntimeIPAMBackend) BindOwnerIfUnowned(ctx context.Context, allocation subnetIPAMAllocation) error {
	if b.owned == nil {
		return ErrSubnetIPAMRecoveryUnavailable
	}
	owner := legacycontroller.SubnetRuntimeIPAMOwner{Token: allocation.token, SubnetUID: allocation.uid, Generation: allocation.identity.Generation, ResourceVersion: allocation.identity.ResourceVersion, WriterEpoch: allocation.identity.WriterEpoch}
	return b.owned.BindSubnetRuntimeIPAMOwnerIfUnowned(ctx, allocation.key.pod, allocation.key.nic, allocation.key.subnet, allocation.address.v4, allocation.address.v6, allocation.address.mac, owner)
}

func (b *subnetRuntimeIPAMBackend) RebindOwner(ctx context.Context, previous, replacement subnetIPAMAllocation) error {
	if b.owned == nil {
		return ErrSubnetIPAMRecoveryUnavailable
	}
	oldOwner := legacycontroller.SubnetRuntimeIPAMOwner{Token: previous.token, SubnetUID: previous.uid, Generation: previous.identity.Generation, ResourceVersion: previous.identity.ResourceVersion, WriterEpoch: previous.identity.WriterEpoch}
	newOwner := legacycontroller.SubnetRuntimeIPAMOwner{Token: replacement.token, SubnetUID: replacement.uid, Generation: replacement.identity.Generation, ResourceVersion: replacement.identity.ResourceVersion, WriterEpoch: replacement.identity.WriterEpoch}
	return b.owned.RebindSubnetRuntimeIPAMOwner(ctx, previous.key.pod, previous.key.nic, previous.key.subnet, previous.address.v4, previous.address.v6, previous.address.mac, oldOwner, newOwner)
}

func (b *subnetRuntimeIPAMBackend) ReleaseByPod(ctx context.Context, podName, subnetName string) error {
	return b.backend.ReleaseSubnetRuntimeIPAMByPod(ctx, podName, subnetName)
}

// Startup reserves unpublished receipts before other controller workers can
// allocate their addresses. Normal reconciliation still rebinds ownership.
func (b *subnetRuntimeIPAMBackend) reserveStartupAuxiliaryAllocations(ctx context.Context, store *kubernetesSubnetIPAMReceiptStore) error {
	allocations, err := store.listAll(ctx)
	if err != nil {
		return err
	}
	for _, allocation := range allocations {
		if allocation.phase != subnetIPAMReceiptPhaseActive {
			continue
		}
		current, found, err := b.ExistingAllocation(ctx, allocation.key.subnet, allocation.key.pod, allocation.key.nic)
		if err != nil {
			return err
		}
		if found && current == allocation.address {
			continue
		}
		live, err := getSubnet(ctx, b.recoveryWriter.reader, allocation.key.subnet, subnetSideEffectReadTimeout)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		snapshot, err := NewSubnetWriteSnapshot(live, true)
		if err != nil {
			return err
		}
		if snapshot.Deleting || !validSubnetIPAMRecoveryIdentity(allocation.identity, snapshot) || !isSubnetAuxiliaryIPKey(allocation.key, snapshot) {
			continue
		}
		if err := b.restoreAuxiliaryAllocation(ctx, snapshot, live, allocation); err != nil {
			if errors.Is(err, ipam.ErrConflict) || errors.Is(err, ipam.ErrOutOfRange) || errors.Is(err, ipam.ErrAddressOwnershipChanged) {
				klog.ErrorS(err, "Failed to reserve Subnet auxiliary IP during startup", "subnet", snapshot.Name)
				continue
			}
			return err
		}
	}
	return nil
}

func (b *subnetRuntimeIPAMBackend) Recover(ctx context.Context, snapshot SubnetWriteSnapshot) ([]subnetIPAMAllocation, error) {
	lister, ok := b.store.(subnetIPAMReceiptLister)
	if !ok {
		return nil, ErrSubnetIPAMRecoveryUnavailable
	}
	allocations, err := lister.List(ctx, snapshot.Name)
	if err != nil {
		return nil, err
	}
	for _, allocation := range allocations {
		if allocation.uid != string(snapshot.UID) || allocation.key.subnet != snapshot.Name || allocation.key.pod == "" ||
			allocation.key.nic == "" || allocation.token == 0 || allocation.identity == (SubnetMutationIdentity{}) ||
			!validSubnetIPAMRecoveryAllocation(allocation, snapshot) {
			return nil, ErrSubnetIPAMRecoveryUnsafe
		}
	}
	recovered := make([]subnetIPAMAllocation, 0, len(allocations))
	for _, allocation := range allocations {
		current, found, err := b.ExistingAllocation(ctx, allocation.key.subnet, allocation.key.pod, allocation.key.nic)
		if err != nil {
			return nil, err
		}
		if !found || current != allocation.address {
			discard := !found && (allocation.phase == subnetIPAMReceiptPhaseReleasing || snapshot.deletionConfirmed)
			if found && snapshot.deletionConfirmed && b.owned != nil && isSubnetAuxiliaryIPKey(allocation.key, snapshot) {
				// The unpublished tuple is gone. Allow deletion to adopt and
				// release the different, unowned tuple restored at startup.
				_, owned, err := b.owned.ExistingSubnetRuntimeIPAMOwner(ctx, allocation.key.pod, allocation.key.nic, snapshot.Name)
				if err != nil {
					return nil, err
				}
				discard = !owned
			}
			if discard {
				if err := lister.Delete(ctx, allocation); err != nil {
					return nil, err
				}
				continue
			}
			if b.recoveryWriter == nil || snapshot.Deleting || allocation.phase != subnetIPAMReceiptPhaseActive ||
				allocation.identity.Generation != snapshot.Generation || !isSubnetAuxiliaryIPKey(allocation.key, snapshot) {
				return nil, ErrSubnetIPAMRecoveryUnsafe
			}
			live, err := getSubnet(ctx, b.recoveryWriter.reader, snapshot.Name, subnetSideEffectReadTimeout)
			if err != nil {
				return nil, err
			}
			if err := b.restoreAuxiliaryAllocation(ctx, snapshot, live, allocation); err != nil {
				return nil, err
			}
		}
		recovered = append(recovered, allocation)
	}
	return recovered, nil
}

// A durable auxiliary allocation may precede its IP CR. Recover its exact
// tuple before the adapter rebinds the receipt to the current writer epoch.
func (b *subnetRuntimeIPAMBackend) restoreAuxiliaryAllocation(ctx context.Context, snapshot SubnetWriteSnapshot, live *kubeovnv1.Subnet, allocation subnetIPAMAllocation) error {
	restorer, ok := b.backend.(legacycontroller.SubnetRuntimeAuxiliaryIPRestorer)
	if !ok {
		return ErrSubnetIPAMRecoveryUnsafe
	}
	if err := b.recoveryWriter.gate.Validate(ctx, snapshot, live, SubnetIPAMAddressAllocateOperation); err != nil {
		return err
	}
	owner := legacycontroller.SubnetRuntimeIPAMOwner{Token: allocation.token, SubnetUID: allocation.uid, Generation: allocation.identity.Generation, ResourceVersion: allocation.identity.ResourceVersion, WriterEpoch: allocation.identity.WriterEpoch}
	address := legacycontroller.SubnetRuntimeIPAMAddressResult{V4: allocation.address.v4, V6: allocation.address.v6, MAC: allocation.address.mac}
	if err := restorer.RestoreSubnetRuntimeAuxiliaryIP(ctx, live, allocation.key.pod, allocation.key.nic, address, owner); err != nil {
		return fmt.Errorf("restore Subnet %s auxiliary allocation %s: %w", snapshot.Name, allocation.key.pod, errors.Join(ErrSubnetIPAMRecoveryUnsafe, err))
	}
	return nil
}

var _ subnetIPAMAddressBackend = (*subnetRuntimeIPAMBackend)(nil)
