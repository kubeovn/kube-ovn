package controllerruntime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// subnetIPAMAdapter is an unwired adapter for one IPAM allocation operation.
// Receipt ownership is delegated to a store so fencing survives adapter
// recreation when a durable store is wired in. The default store is
// process-local and is not durable.
type subnetIPAMAdapter struct {
	writer  *subnetSideEffectWriter
	backend subnetIPAMBackend
	store   subnetIPAMReceiptStore
	allocMu sync.Mutex
	next    atomic.Uint64
}

var (
	ErrSubnetIPAMRecoveryUnavailable = errors.New("subnet IPAM durable recovery is not configured")
	ErrSubnetIPAMRecoveryUnsafe      = errors.New("subnet IPAM durable recovery identity is unsafe")
	ErrSubnetIPAMIdentityMismatch    = errors.New("subnet IPAM request targets a different Subnet")
	ErrSubnetIPAMReceiptStale        = errors.New("IPAM allocation receipt is stale or owned by another writer")
	ErrSubnetIPAMReceiptChanged      = errors.New("IPAM allocation owner changed during compensation")
)

// subnetIPAMReceiptStore persists allocation identity for receipt fencing.
// Production wiring must provide a durable implementation; the in-memory
// implementation below only preserves the existing process-local behavior.
type subnetIPAMReceiptStore interface {
	Remember(ctx context.Context, allocation subnetIPAMAllocation) error
	// Rebind atomically replaces a complete receipt with a new owner identity.
	// Implementations must compare every field in previous before publishing
	// replacement; a failed compare must leave the current receipt untouched.
	Rebind(ctx context.Context, previous, replacement subnetIPAMAllocation) error
	Lookup(ctx context.Context, key subnetIPAMKey) (subnetIPAMAllocation, bool, error)
	// Claim changes an active receipt to releasing using a complete CAS compare.
	// A releasing allocation is already claimed and cannot be claimed by a
	// second contender; release retry uses the persisted releasing value.
	Claim(ctx context.Context, allocation subnetIPAMAllocation) (subnetIPAMAllocation, error)
	Delete(ctx context.Context, allocation subnetIPAMAllocation) error
}

// subnetIPAMReceiptLister is the recovery refinement implemented by durable
// stores. Recovery must enumerate persisted ownership before a new adapter can
// admit another address mutation.
type subnetIPAMReceiptLister interface {
	subnetIPAMReceiptStore
	List(ctx context.Context, subnetName string) ([]subnetIPAMAllocation, error)
}

type memorySubnetIPAMReceiptStore struct {
	mu          sync.Mutex
	allocations map[subnetIPAMKey]subnetIPAMAllocation
}

type subnetIPAMReceiptPhase string

const (
	// The zero value is active so receipts written before phase fencing remain
	// comparable with records decoded from the legacy JSON shape.
	subnetIPAMReceiptPhaseActive    subnetIPAMReceiptPhase = ""
	subnetIPAMReceiptPhaseReleasing subnetIPAMReceiptPhase = "releasing"
)

func newMemorySubnetIPAMReceiptStore() *memorySubnetIPAMReceiptStore {
	return &memorySubnetIPAMReceiptStore{allocations: make(map[subnetIPAMKey]subnetIPAMAllocation)}
}

func (s *memorySubnetIPAMReceiptStore) Remember(ctx context.Context, allocation subnetIPAMAllocation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.allocations[allocation.key]; ok && current != allocation {
		return ErrSubnetIPAMReceiptStale
	}
	s.allocations[allocation.key] = allocation
	return nil
}

func (s *memorySubnetIPAMReceiptStore) Rebind(ctx context.Context, previous, replacement subnetIPAMAllocation) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := validateSubnetIPAMAllocation(previous); err != nil {
		return err
	}
	if err := validateSubnetIPAMAllocation(replacement); err != nil {
		return err
	}
	if previous.key != replacement.key || previous.uid != replacement.uid || previous.address != replacement.address {
		return ErrSubnetIPAMReceiptChanged
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.allocations[previous.key]
	if !ok || current != previous {
		return ErrSubnetIPAMReceiptChanged
	}
	s.allocations[previous.key] = replacement
	return nil
}

func (s *memorySubnetIPAMReceiptStore) Lookup(ctx context.Context, key subnetIPAMKey) (subnetIPAMAllocation, bool, error) {
	if err := ctx.Err(); err != nil {
		return subnetIPAMAllocation{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	allocation, ok := s.allocations[key]
	return allocation, ok, nil
}

func (s *memorySubnetIPAMReceiptStore) Claim(ctx context.Context, allocation subnetIPAMAllocation) (subnetIPAMAllocation, error) {
	if err := contextError(ctx); err != nil {
		return subnetIPAMAllocation{}, err
	}
	if err := validateSubnetIPAMAllocation(allocation); err != nil {
		return subnetIPAMAllocation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.allocations[allocation.key]
	if !ok || !sameSubnetIPAMAllocationOwner(current, allocation) {
		return subnetIPAMAllocation{}, ErrSubnetIPAMReceiptChanged
	}
	if current.phase != subnetIPAMReceiptPhaseActive || allocation.phase != subnetIPAMReceiptPhaseActive {
		return subnetIPAMAllocation{}, ErrSubnetIPAMReceiptChanged
	}
	current.phase = subnetIPAMReceiptPhaseReleasing
	s.allocations[allocation.key] = current
	return current, nil
}

func (s *memorySubnetIPAMReceiptStore) Delete(ctx context.Context, allocation subnetIPAMAllocation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.allocations[allocation.key]
	if !ok || current != allocation {
		return ErrSubnetIPAMReceiptChanged
	}
	delete(s.allocations, allocation.key)
	return nil
}

func (s *memorySubnetIPAMReceiptStore) List(ctx context.Context, subnetName string) ([]subnetIPAMAllocation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	allocations := make([]subnetIPAMAllocation, 0)
	for key, allocation := range s.allocations {
		if key.subnet == subnetName {
			allocations = append(allocations, allocation)
		}
	}
	return allocations, nil
}

var _ subnetIPAMReceiptLister = (*memorySubnetIPAMReceiptStore)(nil)

// subnetIPAMBackend is the narrow IPAM seam consumed by the future Subnet
// writer. A production implementation must preserve the same no-op,
// transaction and uncertain-commit semantics before it can be wired in.
type subnetIPAMBackend interface {
	ExistingAllocation(ctx context.Context, subnetName, podName, nicName string) (subnetIPAMAddress, bool, error)
	AllocateRandomWithOptions(ctx context.Context, podName, nicName, subnetName, poolName string, skippedAddrs []string, checkConflict bool) (subnetIPAMAddress, error)
	// Recover returns durable allocations for the Subnet snapshot. A backend
	// that cannot provide durable recovery must fail closed rather than allow a
	// new adapter instance to mutate IPAM without fencing old receipts.
	Recover(ctx context.Context, snapshot SubnetWriteSnapshot) ([]subnetIPAMAllocation, error)
	// ReleaseIfMatches receives the complete allocation identity so a durable
	// backend can fence by key, Subnet UID, and ownership token in addition to
	// the address tuple.
	ReleaseIfMatches(ctx context.Context, allocation subnetIPAMAllocation) error
}

type subnetIPAMAddressBackend interface {
	subnetIPAMBackend
	AllocateStatic(ctx context.Context, podName, nicName, requestedIP string, mac *string, subnetName string, checkConflict bool) (subnetIPAMAddress, error)
	ReleaseByPod(ctx context.Context, podName, subnetName string) error
}

type subnetIPAMExistingAllocationLister interface {
	ListExisting(ctx context.Context, snapshot SubnetWriteSnapshot) ([]subnetIPAMAllocation, error)
}

type subnetIPAMIdentityBinder interface {
	BindIdentity(ctx context.Context, snapshot SubnetWriteSnapshot) error
}

type subnetIPAMOwnedBackend interface {
	OwnerFencingEnabled() bool
	ExistingAllocationOwner(context.Context, string, string, string) (subnetIPAMAllocation, bool, error)
	AllocateRandomOwnedWithOptions(context.Context, subnetIPAMAllocation, string, []string, bool) (subnetIPAMAddress, error)
	AllocateStaticOwned(context.Context, subnetIPAMAllocation, string, *string, bool) (subnetIPAMAddress, error)
	BindOwnerIfUnowned(context.Context, subnetIPAMAllocation) error
	RebindOwner(context.Context, subnetIPAMAllocation, subnetIPAMAllocation) error
}

func ownedSubnetIPAMBackend(backend subnetIPAMBackend) (subnetIPAMOwnedBackend, bool) {
	owned, ok := backend.(subnetIPAMOwnedBackend)
	if !ok || !owned.OwnerFencingEnabled() {
		return nil, false
	}
	return owned, true
}

func (address subnetIPAMAddress) isSkipped(skippedAddrs []string) bool {
	return (address.v4 != "" && slices.Contains(skippedAddrs, address.v4)) ||
		(address.v6 != "" && slices.Contains(skippedAddrs, address.v6))
}

type subnetIPAMAddress struct {
	v4  string
	v6  string
	mac string
}

type transactionalSubnetIPAMBackend struct {
	ipam *ipam.IPAM
}

func (b *transactionalSubnetIPAMBackend) Recover(context.Context, SubnetWriteSnapshot) ([]subnetIPAMAllocation, error) {
	return nil, ErrSubnetIPAMRecoveryUnavailable
}

func (b *transactionalSubnetIPAMBackend) ExistingAllocation(ctx context.Context, subnetName, podName, nicName string) (subnetIPAMAddress, bool, error) {
	if err := ctx.Err(); err != nil {
		return subnetIPAMAddress{}, false, err
	}
	v4, v6, mac, found := b.ipam.GetPodAddressByNic(podName, nicName, subnetName)
	return subnetIPAMAddress{v4: v4, v6: v6, mac: mac}, found, nil
}

func (b *transactionalSubnetIPAMBackend) BindIdentity(ctx context.Context, snapshot SubnetWriteSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.ipam.BindSubnetUID(snapshot.Name, string(snapshot.UID))
}

func (b *transactionalSubnetIPAMBackend) ListExisting(ctx context.Context, snapshot SubnetWriteSnapshot) ([]subnetIPAMAllocation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	allocations := b.ipam.ListSubnetAddressAllocations(snapshot.Name)
	result := make([]subnetIPAMAllocation, 0, len(allocations))
	for _, allocation := range allocations {
		result = append(result, subnetIPAMAllocation{
			key:     subnetIPAMKey{subnet: snapshot.Name, pod: allocation.PodName, nic: allocation.NICName},
			uid:     allocation.SubnetUID,
			address: subnetIPAMAddress{v4: allocation.V4, v6: allocation.V6, mac: allocation.MAC},
		})
	}
	return result, nil
}

func (b *transactionalSubnetIPAMBackend) AllocateRandomWithOptions(ctx context.Context, podName, nicName, subnetName, poolName string, skippedAddrs []string, checkConflict bool) (subnetIPAMAddress, error) {
	var address subnetIPAMAddress
	err := b.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		var err error
		address.v4, address.v6, address.mac, err = tx.GetRandomAddress(podName, nicName, nil, subnetName, poolName, skippedAddrs, checkConflict)
		return err
	})
	return address, err
}

func (b *transactionalSubnetIPAMBackend) AllocateStatic(ctx context.Context, podName, nicName, requestedIP string, mac *string, subnetName string, checkConflict bool) (subnetIPAMAddress, error) {
	var address subnetIPAMAddress
	err := b.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		var err error
		address.v4, address.v6, address.mac, err = tx.GetStaticAddress(podName, nicName, requestedIP, mac, subnetName, checkConflict)
		return err
	})
	return address, err
}

func (b *transactionalSubnetIPAMBackend) ReleaseIfMatches(ctx context.Context, allocation subnetIPAMAllocation) error {
	return b.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		return tx.ReleaseAddressByNicIfMatches(allocation.key.pod, allocation.key.nic, allocation.key.subnet,
			allocation.address.v4, allocation.address.v6, allocation.address.mac)
	})
}

func (b *transactionalSubnetIPAMBackend) ReleaseByPod(ctx context.Context, podName, subnetName string) error {
	return b.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		return tx.ReleaseAddressByPod(podName, subnetName)
	})
}

type subnetIPAMKey struct {
	subnet string
	pod    string
	nic    string
}

type subnetIPAMAllocation struct {
	key      subnetIPAMKey
	token    uint64
	uid      string
	address  subnetIPAMAddress
	identity SubnetMutationIdentity
	phase    subnetIPAMReceiptPhase
}

func validSubnetIPAMRecoveryIdentity(identity SubnetMutationIdentity, snapshot SubnetWriteSnapshot) bool {
	return identity == (SubnetMutationIdentity{}) ||
		(identity.Validate() == nil && identity.WriterEpoch != "" && identity.Name == snapshot.Name && identity.UID == snapshot.UID &&
			(identity.Generation == snapshot.Generation || snapshot.Deleting && identity.Generation < snapshot.Generation) &&
			identity.Operation == SubnetIPAMAddressAllocateOperation)
}

func isSubnetAuxiliaryIPKey(key subnetIPAMKey, snapshot SubnetWriteSnapshot) bool {
	querier := fmt.Sprintf(util.McastQuerierName, snapshot.Name)
	return (key.pod == querier && key.nic == querier) ||
		(key.pod == fmt.Sprintf(util.U2OInterconnName, snapshot.Spec.Vpc, snapshot.Name) &&
			key.nic == fmt.Sprintf("%s-%s", snapshot.Spec.Vpc, snapshot.Name))
}

// An initialized auxiliary tuple can survive a spec change. Its old receipt
// still has to match that exact tuple before it can be rebound and released.
func validSubnetIPAMRecoveryAllocation(allocation subnetIPAMAllocation, snapshot SubnetWriteSnapshot) bool {
	if isSubnetAuxiliaryIPKey(allocation.key, snapshot) {
		snapshot.Deleting = true
	}
	return validSubnetIPAMRecoveryIdentity(allocation.identity, snapshot)
}

func subnetIPAMRecoveryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), subnetSideEffectCompensationTimeout)
}

func newSubnetIPAMAdapter(writer *subnetSideEffectWriter, allocation *ipam.IPAM) (*subnetIPAMAdapter, error) {
	if allocation == nil {
		return nil, errors.New("subnet IPAM adapter requires an IPAM")
	}
	return newSubnetIPAMAdapterWithBackend(writer, &transactionalSubnetIPAMBackend{ipam: allocation})
}

func newSubnetIPAMAdapterWithBackend(writer *subnetSideEffectWriter, backend subnetIPAMBackend) (*subnetIPAMAdapter, error) {
	return newSubnetIPAMAdapterWithBackendAndStore(writer, backend, newMemorySubnetIPAMReceiptStore())
}

func newSubnetIPAMAdapterWithBackendAndStore(writer *subnetSideEffectWriter, backend subnetIPAMBackend, store subnetIPAMReceiptStore) (*subnetIPAMAdapter, error) {
	if writer == nil || backend == nil || store == nil {
		return nil, errors.New("subnet IPAM adapter requires a writer and backend")
	}
	return &subnetIPAMAdapter{writer: writer, backend: backend, store: store}, nil
}

// Recover restores receipt ownership after a process restart. The backend is
// responsible for reading a durable record; this adapter validates every
// identity before publishing any owner so stale or replacement Subnets fail
// closed without partially restoring receipts.
func (a *subnetIPAMAdapter) Recover(ctx context.Context, snapshot SubnetWriteSnapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.allocMu.Lock()
	defer a.allocMu.Unlock()
	if binder, ok := a.backend.(subnetIPAMIdentityBinder); ok {
		if err := binder.BindIdentity(ctx, snapshot); err != nil {
			return err
		}
	}
	allocations, err := a.backend.Recover(ctx, snapshot)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	byKey := make(map[subnetIPAMKey]subnetIPAMAllocation, len(allocations))
	for _, allocation := range allocations {
		if allocation.key.subnet != snapshot.Name || allocation.key.pod == "" || allocation.key.nic == "" ||
			allocation.uid != string(snapshot.UID) || allocation.token == 0 ||
			(allocation.address.v4 == "" && allocation.address.v6 == "" && allocation.address.mac == "") {
			return ErrSubnetIPAMRecoveryUnsafe
		}
		if !validSubnetIPAMRecoveryAllocation(allocation, snapshot) {
			return ErrSubnetIPAMRecoveryUnsafe
		}
		byKey[allocation.key] = allocation
	}
	identity, err := newSubnetMutationIdentity(ctx, snapshot, SubnetIPAMAddressAllocateOperation, a.writer.gate.Fence)
	if err != nil {
		return err
	}
	if identity.WriterEpoch == "" {
		return ErrSubnetWriterEpochUnavailable
	}
	for i := range allocations {
		if allocations[i].identity == (SubnetMutationIdentity{}) {
			allocations[i].identity = identity
		}
	}
	if lister, ok := a.backend.(subnetIPAMExistingAllocationLister); ok {
		ownedBackend, owned := ownedSubnetIPAMBackend(a.backend)
		existing, err := lister.ListExisting(ctx, snapshot)
		if err != nil {
			return err
		}
		for _, allocation := range existing {
			if allocation.key.subnet != snapshot.Name || allocation.key.pod == "" || allocation.key.nic == "" ||
				(allocation.address.v4 == "" && allocation.address.v6 == "" && allocation.address.mac == "") {
				return ErrSubnetIPAMRecoveryUnsafe
			}
			if allocation.token == 0 {
				allocation.uid = string(snapshot.UID)
				allocation.token = a.next.Add(1)
				allocation.identity = identity
				if owned {
					if err := ownedBackend.BindOwnerIfUnowned(ctx, allocation); err != nil {
						return err
					}
				}
			}
			if allocation.uid != string(snapshot.UID) {
				return ErrSubnetIPAMRecoveryUnsafe
			}
			if durable, found := byKey[allocation.key]; found {
				if durable.address != allocation.address {
					return ErrSubnetIPAMRecoveryUnsafe
				}
				if owned && (allocation.token != durable.token || allocation.identity != durable.identity) {
					if err := ownedBackend.RebindOwner(ctx, allocation, durable); err != nil {
						return err
					}
				}
				continue
			}
			current, found, err := a.store.Lookup(ctx, allocation.key)
			if err != nil {
				return err
			}
			if found {
				if current.address != allocation.address || current.uid != string(snapshot.UID) ||
					!validSubnetIPAMRecoveryAllocation(current, snapshot) {
					return ErrSubnetIPAMRecoveryUnsafe
				}
				if owned && (allocation.token != current.token || allocation.identity != current.identity) {
					if err := ownedBackend.RebindOwner(ctx, allocation, current); err != nil {
						return err
					}
				}
				byKey[allocation.key] = current
				continue
			}
			replacement := allocation
			replacement.uid = string(snapshot.UID)
			replacement.token = a.next.Add(1)
			replacement.identity = identity
			if owned {
				if err := ownedBackend.RebindOwner(ctx, allocation, replacement); err != nil {
					return err
				}
			}
			allocations = append(allocations, replacement)
			byKey[replacement.key] = replacement
		}
	}
	existing := make(map[subnetIPAMKey]bool, len(allocations))
	seen := make(map[subnetIPAMKey]subnetIPAMAllocation, len(allocations))
	for _, allocation := range allocations {
		if previous, ok := seen[allocation.key]; ok && previous != allocation {
			return ErrSubnetIPAMRecoveryUnsafe
		}
		seen[allocation.key] = allocation
		current, ok, err := a.store.Lookup(ctx, allocation.key)
		if err != nil {
			return err
		}
		if ok && current != allocation {
			return ErrSubnetIPAMRecoveryUnsafe
		}
		existing[allocation.key] = ok
	}
	for i, allocation := range allocations {
		if !existing[allocation.key] || allocation.identity.Validate() != nil || allocation.identity.WriterEpoch == "" {
			continue
		}
		if allocation.identity.Equal(identity) {
			continue
		}
		replacement := allocation
		replacement.token = a.next.Add(1)
		replacement.identity = identity
		if err := a.store.Rebind(ctx, allocation, replacement); err != nil {
			return err
		}
		if ownedBackend, ok := ownedSubnetIPAMBackend(a.backend); ok {
			if err := ownedBackend.RebindOwner(ctx, allocation, replacement); err != nil {
				return err
			}
		}
		allocations[i] = replacement
	}
	remembered := make([]subnetIPAMAllocation, 0, len(allocations))
	for _, allocation := range allocations {
		if err := a.store.Remember(ctx, allocation); err != nil {
			rollbackCtx, cancel := subnetIPAMRecoveryContext(ctx)
			for _, candidate := range append(remembered, allocation) {
				if !existing[candidate.key] {
					err = errors.Join(err, a.store.Delete(rollbackCtx, candidate))
				}
			}
			cancel()
			return err
		}
		if !existing[allocation.key] {
			remembered = append(remembered, allocation)
		}
	}
	return nil
}

// AllocateRandom allocates one IPAM address through an atomic IPAM
// transaction. Existing allocations are returned as a no-op without a
// compensation receipt.
func (a *subnetIPAMAdapter) AllocateRandom(snapshot SubnetWriteSnapshot, podName, nicName, poolName string) (string, string, string, SubnetSideEffectReceipt, error) {
	return a.allocateRandomWithOptions(a.writer.ctx, snapshot, podName, nicName, poolName, SubnetIPAMAllocateOperation, nil, true)
}

func (a *subnetIPAMAdapter) AllocateRandomWithContext(ctx context.Context, snapshot SubnetWriteSnapshot, podName, nicName, poolName string) (string, string, string, SubnetSideEffectReceipt, error) {
	return a.AllocateRandomWithContextAndOptions(ctx, snapshot, podName, nicName, poolName, nil, true)
}

func (a *subnetIPAMAdapter) AllocateRandomWithContextAndOptions(ctx context.Context, snapshot SubnetWriteSnapshot, podName, nicName, poolName string, skippedAddrs []string, checkConflict bool) (string, string, string, SubnetSideEffectReceipt, error) {
	return a.allocateRandomWithOptions(ctx, snapshot, podName, nicName, poolName, SubnetIPAMAddressAllocateOperation, skippedAddrs, checkConflict)
}

func (a *subnetIPAMAdapter) allocateRandomWithOptions(ctx context.Context, snapshot SubnetWriteSnapshot, podName, nicName, poolName string, operation SubnetWriteOperation, skippedAddrs []string, checkConflict bool) (string, string, string, SubnetSideEffectReceipt, error) {
	return a.allocateAddress(ctx, snapshot, podName, nicName, operation, skippedAddrs,
		func(ctx context.Context) (subnetIPAMAddress, error) {
			return a.backend.AllocateRandomWithOptions(ctx, podName, nicName, snapshot.Name, poolName, skippedAddrs, checkConflict)
		}, func(ctx context.Context, allocation subnetIPAMAllocation) (subnetIPAMAddress, error) {
			owned, ok := ownedSubnetIPAMBackend(a.backend)
			if !ok {
				return subnetIPAMAddress{}, ErrSubnetIPAMRecoveryUnavailable
			}
			return owned.AllocateRandomOwnedWithOptions(ctx, allocation, poolName, skippedAddrs, checkConflict)
		})
}

func (a *subnetIPAMAdapter) AllocateStaticWithContext(ctx context.Context, snapshot SubnetWriteSnapshot, podName, nicName, requestedIP string, mac *string, subnetName string, checkConflict bool) (string, string, string, SubnetSideEffectReceipt, error) {
	if subnetName != snapshot.Name {
		return "", "", "", nil, ErrSubnetIPAMIdentityMismatch
	}
	backend, ok := a.backend.(subnetIPAMAddressBackend)
	if !ok {
		return "", "", "", nil, ErrSubnetIPAMRecoveryUnavailable
	}
	return a.allocateAddress(ctx, snapshot, podName, nicName, SubnetIPAMAddressAllocateOperation, nil,
		func(ctx context.Context) (subnetIPAMAddress, error) {
			return backend.AllocateStatic(ctx, podName, nicName, requestedIP, mac, subnetName, checkConflict)
		}, func(ctx context.Context, allocation subnetIPAMAllocation) (subnetIPAMAddress, error) {
			owned, ok := ownedSubnetIPAMBackend(backend)
			if !ok {
				return subnetIPAMAddress{}, ErrSubnetIPAMRecoveryUnavailable
			}
			return owned.AllocateStaticOwned(ctx, allocation, requestedIP, mac, checkConflict)
		})
}

func (a *subnetIPAMAdapter) allocateAddress(ctx context.Context, snapshot SubnetWriteSnapshot, podName, nicName string, operation SubnetWriteOperation, skippedAddrs []string, allocate func(context.Context) (subnetIPAMAddress, error), allocateOwned func(context.Context, subnetIPAMAllocation) (subnetIPAMAddress, error)) (string, string, string, SubnetSideEffectReceipt, error) {
	if allocate == nil {
		return "", "", "", nil, errors.New("subnet IPAM allocation function is not configured")
	}
	// Serialize the precheck, backend transaction, and owner publication. This
	// closes the gap where concurrent callers could both observe no allocation
	// and race before one of them publishes its receipt owner.
	a.allocMu.Lock()
	defer a.allocMu.Unlock()

	key := subnetIPAMKey{subnet: snapshot.Name, pod: podName, nic: nicName}
	allocation := subnetIPAMAllocation{key: key, uid: string(snapshot.UID)}
	var noOp bool
	plan := SubnetSideEffectPlan{Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
		identity, ok := SubnetMutationIdentityFromContext(ctx)
		if !ok {
			return nil, ErrSubnetMutationIdentityMissing
		}
		allocation.identity = identity
		allocation.token = a.next.Add(1)
		var err error
		if owned, ok := ownedSubnetIPAMBackend(a.backend); ok {
			var existing subnetIPAMAllocation
			existing, noOp, err = owned.ExistingAllocationOwner(ctx, snapshot.Name, podName, nicName)
			if noOp {
				allocation.address = existing.address
				allocation.uid = existing.uid
				allocation.token = existing.token
				allocation.identity = existing.identity
			}
		} else {
			allocation.address, noOp, err = a.backend.ExistingAllocation(ctx, snapshot.Name, podName, nicName)
		}
		if err != nil {
			return nil, err
		}
		if noOp {
			_, found, err := a.store.Lookup(ctx, key)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, ErrSubnetIPAMRecoveryUnsafe
			}
			if allocation.address.isSkipped(skippedAddrs) {
				// Releasing before obtaining a replacement would leave the caller
				// without an address when the pool has no safe candidate. Keep the
				// owner and let the caller report the conflict for a later retry.
				return nil, ipam.ErrConflict
			}
			return nil, nil
		}
		if _, ok := ownedSubnetIPAMBackend(a.backend); ok && allocateOwned != nil {
			allocation.address, err = allocateOwned(ctx, allocation)
		} else if _, ok := ownedSubnetIPAMBackend(a.backend); ok {
			return nil, ErrSubnetIPAMRecoveryUnavailable
		} else {
			allocation.address, err = allocate(ctx)
		}
		if err != nil {
			if !errors.Is(err, ipam.ErrTransactionCommittedUncertain) {
				return nil, err
			}
			return a.confirmUncertainAllocation(ctx, &allocation, err)
		}
		receipt := &subnetIPAMReceipt{adapter: a, allocation: allocation}
		if err := a.store.Remember(ctx, allocation); err != nil {
			rollbackCtx, cancel := subnetIPAMRecoveryContext(ctx)
			defer cancel()
			releaseErr := a.backend.ReleaseIfMatches(rollbackCtx, allocation)
			if releaseErr == nil {
				releaseErr = a.store.Delete(rollbackCtx, allocation)
			}
			return nil, errors.Join(err, releaseErr)
		}
		return receipt, nil
	}}
	plan.RequireReceiptIdentity = true
	receipt, err := a.writerForContext(ctx).executePlan(snapshot, operation, plan)
	if err != nil {
		if receipt != nil {
			return allocation.address.v4, allocation.address.v6, allocation.address.mac, receipt, err
		}
		return "", "", "", nil, err
	}
	if receipt == nil || noOp {
		return allocation.address.v4, allocation.address.v6, allocation.address.mac, nil, nil
	}
	return allocation.address.v4, allocation.address.v6, allocation.address.mac, receipt, nil
}

func (a *subnetIPAMAdapter) confirmUncertainAllocation(ctx context.Context, allocated *subnetIPAMAllocation, uncertainErr error) (SubnetSideEffectReceipt, error) {
	allocation := *allocated
	// The transaction may have committed before observing cancellation.
	// Read back without the canceled context before publishing a receipt;
	// otherwise the committed address would have no owner to recover.
	readCtx, cancel := subnetIPAMRecoveryContext(ctx)
	defer cancel()
	address, found, err := a.backend.ExistingAllocation(readCtx, allocation.key.subnet, allocation.key.pod, allocation.key.nic)
	if err != nil {
		return nil, errors.Join(uncertainErr, err)
	}
	if !found {
		return nil, uncertainErr
	}
	allocation.address = address
	if owned, ok := ownedSubnetIPAMBackend(a.backend); ok {
		var recovered subnetIPAMAllocation
		recovered, found, err = owned.ExistingAllocationOwner(readCtx, allocation.key.subnet, allocation.key.pod, allocation.key.nic)
		if err != nil {
			return nil, errors.Join(uncertainErr, err)
		}
		if !found || recovered.token != allocation.token || recovered.identity != allocation.identity {
			return nil, errors.Join(uncertainErr, ErrSubnetIPAMReceiptChanged)
		}
		allocation.address = recovered.address
	} else {
		allocation.token = a.next.Add(1)
	}
	receipt := &subnetIPAMReceipt{adapter: a, allocation: allocation}
	if err := a.store.Remember(readCtx, allocation); err != nil {
		releaseErr := a.backend.ReleaseIfMatches(readCtx, allocation)
		if releaseErr == nil {
			releaseErr = a.store.Delete(readCtx, allocation)
		}
		return nil, errors.Join(uncertainErr, err, releaseErr)
	}
	*allocated = allocation
	return receipt, uncertainErr
}

func (a *subnetIPAMAdapter) writerForContext(ctx context.Context) *subnetSideEffectWriter {
	if ctx == nil {
		ctx = context.Background()
	}
	return &subnetSideEffectWriter{ctx: ctx, reader: a.writer.reader, gate: a.writer.gate}
}

func (a *subnetIPAMAdapter) ReleaseByNicWithContext(ctx context.Context, snapshot SubnetWriteSnapshot, podName, nicName, expectedV4, expectedV6, expectedMAC string) error {
	a.allocMu.Lock()
	defer a.allocMu.Unlock()
	return a.writerForContext(ctx).Execute(snapshot, SubnetIPAMAddressReleaseOperation, SubnetSideEffectPlan{
		Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
			key := subnetIPAMKey{subnet: snapshot.Name, pod: podName, nic: nicName}
			stored, found, err := a.store.Lookup(ctx, key)
			if err != nil {
				return nil, err
			}
			if !found {
				_, allocated, err := a.backend.ExistingAllocation(ctx, snapshot.Name, podName, nicName)
				if err != nil {
					return nil, err
				}
				if allocated {
					return nil, ErrSubnetIPAMRecoveryUnsafe
				}
				return nil, nil
			}
			if identity, ok := SubnetMutationIdentityFromContext(ctx); !ok || !sameSubnetResourceIdentity(stored.identity, identity) {
				return nil, ErrSubnetIPAMReceiptStale
			}
			if expectedV4 == "" && expectedV6 == "" && expectedMAC == "" {
				address, found, err := a.backend.ExistingAllocation(ctx, snapshot.Name, podName, nicName)
				if err != nil {
					return nil, err
				}
				if !found {
					return nil, a.releaseClaim(ctx, stored)
				}
				expectedV4, expectedV6, expectedMAC = address.v4, address.v6, address.mac
			}
			if stored.address != (subnetIPAMAddress{v4: expectedV4, v6: expectedV6, mac: expectedMAC}) {
				return nil, ErrSubnetIPAMReceiptChanged
			}
			return nil, a.releaseClaim(ctx, stored)
		},
	})
}

func (a *subnetIPAMAdapter) ReleaseByPodWithContext(ctx context.Context, snapshot SubnetWriteSnapshot, podName string) error {
	a.allocMu.Lock()
	defer a.allocMu.Unlock()
	lister, ok := a.store.(subnetIPAMReceiptLister)
	if !ok {
		return ErrSubnetIPAMRecoveryUnavailable
	}
	return a.writerForContext(ctx).Execute(snapshot, SubnetIPAMAddressReleaseOperation, SubnetSideEffectPlan{
		Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
			identity, identityOK := SubnetMutationIdentityFromContext(ctx)
			if !identityOK {
				return nil, ErrSubnetMutationIdentityMissing
			}
			allocations, err := lister.List(ctx, snapshot.Name)
			if err != nil {
				return nil, err
			}
			owned := make([]subnetIPAMAllocation, 0, len(allocations))
			for _, allocation := range allocations {
				if allocation.key.pod == podName {
					if !sameSubnetResourceIdentity(allocation.identity, identity) {
						return nil, ErrSubnetIPAMReceiptStale
					}
					owned = append(owned, allocation)
				}
			}
			if len(owned) == 0 {
				return nil, ErrSubnetIPAMRecoveryUnsafe
			}
			for _, allocation := range owned {
				if err := a.releaseClaim(ctx, allocation); err != nil {
					return nil, err
				}
			}
			return nil, nil
		},
	})
}

type subnetIPAMReceipt struct {
	adapter    *subnetIPAMAdapter
	allocation subnetIPAMAllocation
}

func (r *subnetIPAMReceipt) SubnetMutationIdentity() SubnetMutationIdentity {
	return r.allocation.identity
}

func (r *subnetIPAMReceipt) Compensate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.adapter.allocMu.Lock()
	defer r.adapter.allocMu.Unlock()
	current, ok, err := r.adapter.store.Lookup(ctx, r.allocation.key)
	if err != nil {
		return err
	}
	if !ok || !sameSubnetIPAMAllocationOwner(current, r.allocation) {
		return ErrSubnetIPAMReceiptStale
	}
	return r.adapter.releaseClaim(ctx, current)
}

func sameSubnetIPAMAllocationOwner(left, right subnetIPAMAllocation) bool {
	left.phase = subnetIPAMReceiptPhaseActive
	right.phase = subnetIPAMReceiptPhaseActive
	return left == right
}

func sameSubnetResourceIdentity(left, right SubnetMutationIdentity) bool {
	return left.Name == right.Name && left.UID == right.UID && left.Generation == right.Generation &&
		left.WriterEpoch == right.WriterEpoch
}

func (a *subnetIPAMAdapter) releaseClaim(ctx context.Context, allocation subnetIPAMAllocation) error {
	claimed := allocation
	if allocation.phase != subnetIPAMReceiptPhaseReleasing {
		var err error
		claimed, err = a.store.Claim(ctx, allocation)
		if err != nil {
			return err
		}
	}
	if err := a.backend.ReleaseIfMatches(ctx, claimed); err != nil {
		if !errors.Is(err, ipam.ErrAddressOwnershipChanged) {
			return err
		}
		readCtx, cancel := subnetIPAMRecoveryContext(ctx)
		defer cancel()
		current, found, lookupErr := a.backend.ExistingAllocation(readCtx, claimed.key.subnet, claimed.key.pod, claimed.key.nic)
		if lookupErr != nil {
			return errors.Join(err, lookupErr)
		}
		if found || current != (subnetIPAMAddress{}) {
			return err
		}
		return a.store.Delete(readCtx, claimed)
	}
	return a.store.Delete(ctx, claimed)
}
