package controllerruntime

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	legacycontroller "github.com/kubeovn/kube-ovn/pkg/controller"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
)

var (
	ErrSubnetRuntimeReaderMissing        = errors.New("subnet runtime reader is not configured")
	ErrSubnetRuntimeAllocationNotAllowed = legacycontroller.ErrSubnetRuntimeAllocationNotAllowed
)

// SubnetDataPlaneBackend is the explicit seam for the initialized legacy
// Controller. In subnet-writer mode it is the only implementation that may
// touch IPAM and OVN; the legacy Subnet workers are disabled by the mode gate.
type SubnetDataPlaneBackend interface {
	RecoverSubnetRuntime(context.Context, *kubeovnv1.Subnet) error
	ReconcileSubnetRuntime(context.Context, *kubeovnv1.Subnet) error
}

// SubnetGatedDataPlaneBackend is implemented by the real runtime backend. The
// optional seam keeps the pre-existing backend interface source-compatible
// while allowing the runtime writer to pass its dependency readiness grant.
type SubnetGatedDataPlaneBackend interface {
	ReconcileSubnetRuntimeWithGate(context.Context, *kubeovnv1.Subnet, bool) error
}

// SubnetVirtualPortBackend is the legacy OVN operation behind the runtime
// virtual-port queue admission. The runtime adapter supplies a fresh API
// object before invoking it.
type SubnetVirtualPortBackend interface {
	SyncSubnetVirtualPort(context.Context, *kubeovnv1.Subnet) error
}

// SubnetControllerWriterAdapter wires the real Controller domain path into
// the runtime reconciler. The facade carries the immutable API snapshot into
// the existing status, finalizer, IPAM, and OVN sequence.
type SubnetControllerWriterAdapter struct {
	Backend           SubnetDataPlaneBackend
	Client            client.Client
	Reader            client.Reader
	Gate              SubnetWriterGate
	ipamAdapter       *subnetIPAMAdapter
	ovnMarker         SubnetOVNMarkerBackend
	ovnReceipts       subnetOVNMutationReceiptStore
	ovnResolver       SubnetOVNMutationResolver
	ovnIntentProvider subnetRuntimeOVNMutationIntentProvider
	ovnToken          atomic.Uint64
}

type subnetRuntimeWriterInstaller interface {
	SetSubnetRuntimeWriters(
		legacycontroller.SubnetRuntimeStatusWriter,
		legacycontroller.SubnetRuntimeIPStatusWriter,
		legacycontroller.SubnetRuntimeGatewayMACWriter,
		legacycontroller.SubnetRuntimeFinalizerWriter,
		legacycontroller.SubnetRuntimeDomainWriter,
		legacycontroller.SubnetRuntimeDomainWriter,
	) error
}

type subnetRuntimePhaseWriterInstaller interface {
	SetSubnetRuntimePhaseWriter(legacycontroller.SubnetRuntimePhaseWriter) error
}

type subnetRuntimeVirtualPortWriterInstaller interface {
	SetSubnetRuntimeVirtualPortWriter(legacycontroller.SubnetRuntimeVirtualPortWriter) error
}

type subnetRuntimeIPAMMutationWriterInstaller interface {
	SetSubnetRuntimeIPAMMutationWriter(legacycontroller.SubnetRuntimeIPAMMutationWriter) error
}

type subnetRuntimeOVNMutationWriterInstaller interface {
	SetSubnetRuntimeOVNMutationWriter(legacycontroller.SubnetRuntimeOVNMutationWriter) error
}

type subnetRuntimeOVNMarkerTableProvider interface {
	SubnetRuntimeOVNMarkerTableProvider() table.Provider
}

type subnetRuntimeOVNMutationIntentProvider interface {
	SubnetRuntimeOVNMutationIntent(context.Context, *kubeovnv1.Subnet) (legacycontroller.SubnetRuntimeOVNMutationIntent, error)
}

type subnetRuntimeIPAMAddressWriterInstaller interface {
	SetSubnetRuntimeIPAMAddressWriter(legacycontroller.SubnetRuntimeIPAMAddressWriter) error
}

func subnetRuntimePhaseWriteOperation(
	operation legacycontroller.SubnetRuntimeDomainOperation,
	phase legacycontroller.SubnetRuntimePhase,
) SubnetWriteOperation {
	switch phase {
	case legacycontroller.SubnetRuntimeValidationPhase, legacycontroller.SubnetRuntimeNonOVNStatusPhase:
		return SubnetStatusWriteOperation
	case legacycontroller.SubnetRuntimeFinalizerPhase:
		if operation == legacycontroller.SubnetRuntimeOVNCleanupOperation {
			return SubnetFinalizerRemoveOperation
		}
		return SubnetFinalizerAddOperation
	case legacycontroller.SubnetRuntimeIPAMPhase:
		if operation == legacycontroller.SubnetRuntimeOVNCleanupOperation {
			return SubnetIPAMDeleteOperation
		}
		return SubnetIPAMRegisterOperation
	case legacycontroller.SubnetRuntimeOVNPreparePhase, legacycontroller.SubnetRuntimeOVNFinishPhase:
		return SubnetOVNAllocateOperation
	case legacycontroller.SubnetRuntimeDeleteCleanupPhase:
		return SubnetOVNCleanupOperation
	case legacycontroller.SubnetRuntimeDeleteFinalizerPhase:
		return SubnetFinalizerRemoveOperation
	default:
		return ""
	}
}

func (a *SubnetControllerWriterAdapter) subnetOVNMutationIntent(ctx context.Context, subnet *kubeovnv1.Subnet, snapshot SubnetWriteSnapshot) (SubnetOVNMutationIntent, error) {
	if a == nil {
		return SubnetOVNMutationIntent{}, errors.New("subnet OVN mutation writer adapter is not configured")
	}
	if a.ovnIntentProvider == nil {
		if a.ovnMarker != nil {
			return SubnetOVNMutationIntent{}, errors.New("subnet OVN mutation intent provider is not configured")
		}
		return subnetOVNMutationIntentForSnapshot(snapshot), nil
	}
	legacyIntent, err := a.ovnIntentProvider.SubnetRuntimeOVNMutationIntent(ctx, subnet)
	if err != nil {
		return SubnetOVNMutationIntent{}, err
	}
	intent := subnetOVNMutationIntentFromLegacy(legacyIntent, snapshot.Generation)
	if err := intent.valid(); err != nil {
		return SubnetOVNMutationIntent{}, err
	}
	if intent.LogicalSwitchName != snapshot.Name {
		return SubnetOVNMutationIntent{}, fmt.Errorf("%w: mutation intent targets logical switch %q instead of %q", ErrSubnetOVNReceiptInvalid, intent.LogicalSwitchName, snapshot.Name)
	}
	return intent, nil
}

// InstallRuntimeWriters connects the explicit API writers to the legacy domain
// sequence. The runtime mode owns this installation before manager start; a
// legacy backend that cannot expose the hooks fails closed instead of silently
// falling back to direct status or finalizer patches.
func (a *SubnetControllerWriterAdapter) InstallRuntimeWriters() error {
	if a == nil || a.Backend == nil {
		return errors.New("subnet controller writer backend is not configured")
	}
	if a.Client == nil || a.Reader == nil {
		return ErrSubnetRuntimeReaderMissing
	}
	if provider, ok := a.Backend.(subnetRuntimeOVNMarkerTableProvider); ok {
		if tableProvider := provider.SubnetRuntimeOVNMarkerTableProvider(); tableProvider != nil {
			marker, err := NewOVSDBSubnetOVNMarkerBackend(tableProvider)
			if err != nil {
				return err
			}
			a.ovnMarker = marker
		}
	}
	if provider, ok := a.Backend.(subnetRuntimeOVNMutationIntentProvider); ok {
		a.ovnIntentProvider = provider
	}
	installer, ok := a.Backend.(subnetRuntimeWriterInstaller)
	if !ok {
		return errors.New("subnet controller writer backend does not expose runtime writers")
	}
	virtualPortInstaller, ok := a.Backend.(subnetRuntimeVirtualPortWriterInstaller)
	if !ok {
		return errors.New("subnet controller writer backend does not expose virtual-port writer")
	}
	virtualPortBackend, ok := a.Backend.(SubnetVirtualPortBackend)
	if !ok {
		return errors.New("subnet controller writer backend does not expose virtual-port backend")
	}
	ipamMutationInstaller, ok := a.Backend.(subnetRuntimeIPAMMutationWriterInstaller)
	if !ok {
		return errors.New("subnet controller writer backend does not expose IPAM mutation writer")
	}
	phaseInstaller, hasPhaseWriter := a.Backend.(subnetRuntimePhaseWriterInstaller)
	ovnInstaller, hasOVNWriter := a.Backend.(subnetRuntimeOVNMutationWriterInstaller)
	if hasOVNWriter && !hasPhaseWriter {
		return errors.New("subnet controller OVN mutation writer requires a phase writer")
	}
	addressInstaller, ok := a.Backend.(subnetRuntimeIPAMAddressWriterInstaller)
	if !ok {
		return errors.New("subnet controller writer backend does not expose typed IPAM address writer")
	}
	backendProvider, ok := a.Backend.(legacycontroller.SubnetRuntimeIPAMAddressBackendProvider)
	if !ok {
		return errors.New("subnet controller writer backend does not expose typed IPAM address backend")
	}
	addressBackend := backendProvider.SubnetRuntimeIPAMAddressBackend()
	if addressBackend == nil {
		return errors.New("subnet controller writer typed IPAM address backend is not configured")
	}
	if err := installer.SetSubnetRuntimeWriters(a.writeStatus, a.writeIPStatus, a.writeGatewayMAC, a.writeFinalizer, a.writeDomain, a.writeDomain); err != nil {
		return err
	}
	if hasPhaseWriter {
		if err := phaseInstaller.SetSubnetRuntimePhaseWriter(a.writePhase); err != nil {
			return err
		}
	}
	if hasOVNWriter {
		if err := ovnInstaller.SetSubnetRuntimeOVNMutationWriter(a.writeOVNMutation); err != nil {
			return err
		}
	}
	if err := ipamMutationInstaller.SetSubnetRuntimeIPAMMutationWriter(a.writeIPAMMutation); err != nil {
		return err
	}
	addressWriter := func(ctx context.Context, subnet *kubeovnv1.Subnet, request legacycontroller.SubnetRuntimeIPAMAddressRequest) (legacycontroller.SubnetRuntimeIPAMAddressResult, error) {
		return a.writeIPAMAddress(ctx, addressBackend, subnet, request)
	}
	if a.ipamAdapter != nil {
		addressWriter = a.typedIPAMAddressWriter(a.ipamAdapter)
	}
	if err := addressInstaller.SetSubnetRuntimeIPAMAddressWriter(addressWriter); err != nil {
		return err
	}
	return virtualPortInstaller.SetSubnetRuntimeVirtualPortWriter(func(ctx context.Context, name string) error {
		return a.writeVirtualPort(ctx, virtualPortBackend, name)
	})
}

func (a *SubnetControllerWriterAdapter) writeStatus(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	return (&subnetStatusWriter{ctx: ctx, client: a.Client, reader: a.Reader, gate: a.Gate}).PatchStatus(subnet)
}

func (a *SubnetControllerWriterAdapter) writeGatewayMAC(ctx context.Context, subnet *kubeovnv1.Subnet, gatewayMAC string) error {
	if subnet == nil {
		return errors.New("subnet gateway MAC writer requires a Subnet")
	}
	updated := subnet.DeepCopy()
	if err := (&subnetStatusWriter{ctx: ctx, client: a.Client, reader: a.Reader, gate: a.Gate}).PatchGatewayMAC(updated, gatewayMAC); err != nil {
		return err
	}
	subnet.ObjectMeta = *updated.ObjectMeta.DeepCopy()
	subnet.Status.GatewayMAC = updated.Status.GatewayMAC
	return nil
}

func (a *SubnetControllerWriterAdapter) writeIPStatus(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if subnet == nil {
		return errors.New("subnet IP status writer requires a Subnet")
	}
	writer := &subnetStatusWriter{ctx: ctx, client: a.Client, reader: a.Reader, gate: a.Gate}
	current, err := writer.current(subnet)
	if err != nil {
		return err
	}
	desired := current.DeepCopy()
	copySubnetIPStatus(&desired.Status, &subnet.Status)
	if err := writer.PatchStatus(desired); err != nil {
		return err
	}
	subnet.ObjectMeta = *desired.ObjectMeta.DeepCopy()
	return nil
}

func (a *SubnetControllerWriterAdapter) writeFinalizer(ctx context.Context, subnet *kubeovnv1.Subnet, remove bool) (*kubeovnv1.Subnet, error) {
	writer := &subnetFinalizerWriter{ctx: ctx, client: a.Client, reader: a.Reader, gate: a.Gate}
	updated := subnet.DeepCopy()
	var err error
	if remove {
		err = writer.RemoveFinalizer(updated)
	} else {
		err = writer.AddFinalizer(updated)
	}
	return updated, err
}

func (a *SubnetControllerWriterAdapter) writeDomain(ctx context.Context, subnet *kubeovnv1.Subnet, operation legacycontroller.SubnetRuntimeDomainOperation, apply func(context.Context) error) error {
	if apply == nil {
		return errors.New("subnet runtime domain operation is not configured")
	}
	allocationAllowed := subnet.DeletionTimestamp.IsZero()
	snapshot, err := NewSubnetWriteSnapshot(subnet, allocationAllowed)
	if err != nil {
		return err
	}
	writer := &subnetSideEffectWriter{ctx: ctx, reader: a.Reader, gate: a.Gate}
	sideEffectOperation := SubnetWriteOperation(operation)
	return writer.Execute(snapshot, sideEffectOperation, SubnetSideEffectPlan{
		Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
			return nil, apply(ctx)
		},
	})
}

func (a *SubnetControllerWriterAdapter) writePhase(ctx context.Context, subnet *kubeovnv1.Subnet, operation legacycontroller.SubnetRuntimeDomainOperation, phase legacycontroller.SubnetRuntimePhase, apply func(context.Context) error) error {
	if subnet == nil {
		return errors.New("subnet runtime phase requires a Subnet")
	}
	if apply == nil {
		return errors.New("subnet runtime phase operation is not configured")
	}
	snapshot, err := NewSubnetWriteSnapshot(subnet, subnet.DeletionTimestamp.IsZero())
	if err != nil {
		return err
	}
	writer := &subnetSideEffectWriter{ctx: ctx, reader: a.Reader, gate: a.Gate}
	if err := writer.Execute(snapshot, subnetRuntimePhaseWriteOperation(operation, phase), SubnetSideEffectPlan{
		Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
			return nil, apply(ctx)
		},
	}); err != nil {
		return fmt.Errorf("subnet %s runtime phase %s: %w", subnet.Name, phase, err)
	}
	return nil
}

func (a *SubnetControllerWriterAdapter) writeOVNMutation(ctx context.Context, subnet *kubeovnv1.Subnet, operation legacycontroller.SubnetRuntimeOVNMutationOperation, apply func(context.Context) error) error {
	if subnet == nil {
		return errors.New("subnet OVN mutation writer requires a Subnet")
	}
	if apply == nil {
		return errors.New("subnet OVN mutation operation is not configured")
	}
	allocationAllowed := subnet.DeletionTimestamp.IsZero()
	snapshot, err := NewSubnetWriteSnapshot(subnet, allocationAllowed)
	if err != nil {
		return err
	}
	writeOperation := SubnetWriteOperation(operation)
	finishPhase := operation == legacycontroller.SubnetRuntimeOVNFinishMutationOperation
	if finishPhase {
		writeOperation = SubnetOVNAllocateOperation
	}
	writer := &subnetSideEffectWriter{ctx: ctx, reader: a.Reader, gate: a.Gate}
	if a.ovnMarker == nil {
		return writer.Execute(snapshot, writeOperation, SubnetSideEffectPlan{
			Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
				return nil, apply(ctx)
			},
		})
	}
	return writer.Execute(snapshot, writeOperation, SubnetSideEffectPlan{
		Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
			identity, ok := SubnetMutationIdentityFromContext(ctx)
			if !ok || identity.WriterEpoch == "" {
				return nil, ErrSubnetWriterEpochUnavailable
			}
			intent := subnetOVNFinishIntent(snapshot)
			if !finishPhase {
				var err error
				intent, err = a.subnetOVNMutationIntent(ctx, subnet, snapshot)
				if err != nil {
					return nil, err
				}
			}
			key := subnetOVNMutationKeyForIntent(snapshot, writeOperation, intent)
			key, err = a.validateSubnetOVNMutationAdmission(ctx, snapshot, key, intent)
			if err != nil {
				return nil, err
			}
			marker := SubnetOVNOwnerMarker{Key: key, Owner: SubnetOVNOwner{
				Token: a.ovnToken.Add(1), SubnetUID: identity.UID, Generation: identity.Generation,
				ResourceVersion: identity.ResourceVersion, WriterEpoch: identity.WriterEpoch,
			}}
			if pending, found, err := a.ovnMarker.Read(ctx, key); err != nil {
				return nil, err
			} else if found {
				if pending.Owner.SubnetUID != identity.UID || pending.Owner.Generation != identity.Generation || pending.Owner.WriterEpoch != identity.WriterEpoch {
					return nil, ErrSubnetOVNMarkerChanged
				}
				if pending.Owner.ResourceVersion != identity.ResourceVersion {
					replacement := pending
					replacement.Owner.ResourceVersion = identity.ResourceVersion
					if err := a.ovnMarker.Rebind(ctx, pending, replacement); err != nil {
						return nil, err
					}
					pending = replacement
				}
				marker = pending
			}
			var receipt SubnetOVNMutationReceipt
			if a.ovnReceipts != nil {
				marker, receipt, err = prepareSubnetOVNReceipt(ctx, a.ovnReceipts, marker, identity, intent)
				if err != nil {
					return nil, err
				}
			}
			if err := a.ovnMarker.Acquire(ctx, marker); err != nil {
				return nil, err
			}
			markerReceipt := &subnetOVNMarkerReceipt{backend: a.ovnMarker, marker: marker, identity: identity}
			if err := apply(ctx); err != nil {
				return markerReceipt, err
			}
			if a.ovnReceipts != nil {
				if err := finalizeSubnetOVNReceipt(ctx, a.ovnReceipts, marker, receipt, a.ovnMarker.Release); err != nil {
					return markerReceipt, err
				}
			} else if err := a.ovnMarker.Release(ctx, marker); err != nil {
				return markerReceipt, err
			}
			return nil, nil
		},
		RequireReceiptIdentity: true,
		RetainReceiptOnError:   true,
	})
}

func (a *SubnetControllerWriterAdapter) writeVirtualPort(ctx context.Context, virtualPortBackend SubnetVirtualPortBackend, name string) error {
	if err := a.Gate.WaitForRecovery(ctx); err != nil {
		return err
	}
	current, err := getSubnet(ctx, a.Reader, name, subnetStatusWriteTimeout)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !current.DeletionTimestamp.IsZero() {
		return nil
	}
	snapshot, err := NewSubnetWriteSnapshot(current, false)
	if err != nil {
		return err
	}
	if err := a.Gate.Validate(ctx, snapshot, current, SubnetOVNVirtualPortOperation); err != nil {
		return err
	}
	// Re-read immediately before the backend call so a delayed queue key
	// cannot use an object replaced after the first admission check.
	latest, err := getSubnet(ctx, a.Reader, name, subnetStatusWriteTimeout)
	if err != nil {
		return err
	}
	if err := snapshot.Validate(latest, SubnetOVNVirtualPortOperation); err != nil {
		return err
	}
	return virtualPortBackend.SyncSubnetVirtualPort(ctx, latest)
}

func (a *SubnetControllerWriterAdapter) writeIPAMMutation(ctx context.Context, subnet *kubeovnv1.Subnet, operation legacycontroller.SubnetRuntimeIPAMMutationOperation, apply func(context.Context) error) error {
	if subnet == nil {
		return errors.New("subnet IPAM mutation writer requires a Subnet")
	}
	if apply == nil {
		return errors.New("subnet IPAM mutation operation is not configured")
	}
	allocationAllowed := subnet.DeletionTimestamp.IsZero()
	snapshot, err := NewSubnetWriteSnapshot(subnet, allocationAllowed)
	if err != nil {
		return err
	}
	var sideEffectOperation SubnetWriteOperation
	switch operation {
	case legacycontroller.SubnetRuntimeIPAMRegisterOperation:
		sideEffectOperation = SubnetIPAMRegisterOperation
	case legacycontroller.SubnetRuntimeIPAMDeleteOperation:
		sideEffectOperation = SubnetIPAMDeleteOperation
	case legacycontroller.SubnetRuntimeIPAMAllocateAddressOperation:
		sideEffectOperation = SubnetIPAMAddressAllocateOperation
	case legacycontroller.SubnetRuntimeIPAMReleaseAddressOperation:
		sideEffectOperation = SubnetIPAMAddressReleaseOperation
	default:
		return fmt.Errorf("unsupported Subnet IPAM mutation operation %q", operation)
	}
	writer := &subnetSideEffectWriter{ctx: ctx, reader: a.Reader, gate: a.Gate}
	return writer.Execute(snapshot, sideEffectOperation, SubnetSideEffectPlan{
		Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
			return nil, apply(ctx)
		},
	})
}

func (a *SubnetControllerWriterAdapter) writeIPAMAddress(ctx context.Context, addressBackend legacycontroller.SubnetRuntimeIPAMAddressBackend, subnet *kubeovnv1.Subnet, request legacycontroller.SubnetRuntimeIPAMAddressRequest) (legacycontroller.SubnetRuntimeIPAMAddressResult, error) {
	if subnet == nil {
		return legacycontroller.SubnetRuntimeIPAMAddressResult{}, errors.New("subnet IPAM address writer requires a Subnet")
	}
	snapshot, err := NewSubnetWriteSnapshot(subnet, subnet.DeletionTimestamp.IsZero())
	if err != nil {
		return legacycontroller.SubnetRuntimeIPAMAddressResult{}, err
	}
	if request.SubnetName != "" && request.SubnetName != snapshot.Name {
		return legacycontroller.SubnetRuntimeIPAMAddressResult{}, fmt.Errorf("subnet IPAM address request targets Subnet %q while snapshot is %q", request.SubnetName, snapshot.Name)
	}
	request.SubnetName = snapshot.Name
	operation := SubnetWriteOperation(request.Operation)
	writer := &subnetSideEffectWriter{ctx: ctx, reader: a.Reader, gate: a.Gate}
	var result legacycontroller.SubnetRuntimeIPAMAddressResult
	_, err = writer.executePlan(snapshot, operation, SubnetSideEffectPlan{
		Apply: func(ctx context.Context) (SubnetSideEffectReceipt, error) {
			switch request.Operation {
			case legacycontroller.SubnetRuntimeIPAMAllocateAddressOperation:
				if existing, found, err := addressBackend.ExistingSubnetRuntimeIPAMAddress(ctx, request.PodName, request.NICName, request.SubnetName); err != nil {
					return nil, err
				} else if found {
					result = existing
					return nil, nil
				}
				if request.RequestedIP != "" {
					result, err = addressBackend.AllocateSubnetRuntimeIPAMStatic(ctx, request.PodName, request.NICName, request.RequestedIP, request.MAC, request.SubnetName, request.CheckConflict)
				} else {
					result, err = addressBackend.AllocateSubnetRuntimeIPAMRandom(ctx, request.PodName, request.NICName, request.SubnetName, request.PoolName, request.SkippedAddrs, request.CheckConflict)
				}
				return nil, err
			case legacycontroller.SubnetRuntimeIPAMReleaseAddressOperation:
				if request.NICName == "" {
					return nil, addressBackend.ReleaseSubnetRuntimeIPAMByPod(ctx, request.PodName, request.SubnetName)
				}
				nicName := request.NICName
				expectedV4, expectedV6, expectedMAC := request.ExpectedV4, request.ExpectedV6, request.ExpectedMAC
				if expectedV4 == "" && expectedV6 == "" && expectedMAC == "" {
					existing, found, readErr := addressBackend.ExistingSubnetRuntimeIPAMAddress(ctx, request.PodName, nicName, request.SubnetName)
					if readErr != nil || !found {
						return nil, readErr
					}
					expectedV4, expectedV6, expectedMAC = existing.V4, existing.V6, existing.MAC
				}
				err = addressBackend.ReleaseSubnetRuntimeIPAMByNicIfMatches(ctx, request.PodName, nicName, request.SubnetName, expectedV4, expectedV6, expectedMAC)
				return nil, err
			default:
				return nil, fmt.Errorf("unsupported Subnet IPAM address operation %q", request.Operation)
			}
		},
	})
	return result, err
}

func (a *SubnetControllerWriterAdapter) validateSubnetOVNMutationAdmission(ctx context.Context, snapshot SubnetWriteSnapshot, key SubnetOVNMutationKey, intent SubnetOVNMutationIntent) (SubnetOVNMutationKey, error) {
	if a == nil {
		return SubnetOVNMutationKey{}, errors.New("subnet OVN mutation writer adapter is not configured")
	}
	effectiveKey := key
	var coarseReceipt *SubnetOVNMutationReceipt
	var currentReceipt bool
	if a.ovnReceipts != nil {
		lister, ok := a.ovnReceipts.(subnetOVNMutationReceiptLister)
		if !ok {
			return SubnetOVNMutationKey{}, errors.New("subnet OVN mutation admission requires a receipt lister")
		}
		receipts, err := lister.List(ctx, snapshot.Name)
		if err != nil {
			return SubnetOVNMutationKey{}, err
		}
		for _, receipt := range receipts {
			if receipt.Key.UID == snapshot.UID && receipt.Generation == snapshot.Generation {
				if receipt.Key == key {
					if !receipt.Intent.equal(intent) {
						return SubnetOVNMutationKey{}, ErrSubnetOVNReceiptChanged
					}
					currentReceipt = true
					continue
				}
				if receipt.Key.Operation == SubnetOVNAllocateOperation && key.Operation == SubnetOVNAllocateOperation && receipt.Intent.FinishPhase && !intent.FinishPhase {
					continue
				}
				if !snapshot.Deleting && receipt.Key.Operation == key.Operation && receipt.Phase == SubnetOVNReceiptPhaseActive && isCoarseOrLegacySubnetOVNMutationKey(receipt.Key, snapshot.Generation) {
					if coarseReceipt != nil {
						return SubnetOVNMutationKey{}, ErrSubnetOVNReceiptStale
					}
					state, resolveErr := a.resolveSubnetOVNReceipt(ctx, snapshot, receipt)
					if resolveErr != nil {
						return SubnetOVNMutationKey{}, resolveErr
					}
					if state == SubnetOVNMutationStateAbsent {
						marker, found, readErr := a.ovnMarker.Read(ctx, receipt.Key)
						if readErr != nil {
							return SubnetOVNMutationKey{}, readErr
						}
						if releaseErr := a.releaseRecoveredSubnetOVNReceipt(ctx, receipt, marker, found); releaseErr != nil {
							return SubnetOVNMutationKey{}, releaseErr
						}
						continue
					}
					if state != SubnetOVNMutationStateCommitted {
						return SubnetOVNMutationKey{}, ErrSubnetOVNResolverPending
					}
					candidate := receipt
					coarseReceipt = &candidate
					continue
				}
				if snapshot.Deleting && key.Operation == SubnetOVNCleanupOperation && receipt.Key.Operation == SubnetOVNAllocateOperation {
					continue
				}
				return SubnetOVNMutationKey{}, ErrSubnetOVNReceiptStale
			}
		}
	}
	if currentReceipt && coarseReceipt != nil {
		return SubnetOVNMutationKey{}, ErrSubnetOVNReceiptStale
	}
	if coarseReceipt != nil {
		effectiveKey = coarseReceipt.Key
	}
	if lister, ok := a.ovnMarker.(SubnetOVNMarkerLister); ok {
		markers, err := lister.List(ctx, snapshot.Name, snapshot.UID)
		if err != nil {
			return SubnetOVNMutationKey{}, err
		}
		finishKey := subnetOVNMutationKeyForIntent(snapshot, SubnetOVNAllocateOperation, subnetOVNFinishIntent(snapshot))
		for _, marker := range markers {
			if marker.Owner.Generation == snapshot.Generation && marker.Key != effectiveKey {
				if marker.Key.Operation == SubnetOVNAllocateOperation && effectiveKey.Operation == SubnetOVNAllocateOperation &&
					marker.Key == finishKey && !intent.FinishPhase {
					continue
				}
				if snapshot.Deleting && effectiveKey.Operation == SubnetOVNCleanupOperation && marker.Key.Operation == SubnetOVNAllocateOperation {
					continue
				}
				return SubnetOVNMutationKey{}, ErrSubnetOVNMarkerChanged
			}
		}
	}
	return effectiveKey, nil
}

func (a *SubnetControllerWriterAdapter) typedIPAMAddressWriter(adapter *subnetIPAMAdapter) legacycontroller.SubnetRuntimeIPAMAddressWriter {
	return func(ctx context.Context, subnet *kubeovnv1.Subnet, request legacycontroller.SubnetRuntimeIPAMAddressRequest) (legacycontroller.SubnetRuntimeIPAMAddressResult, error) {
		if subnet == nil {
			return legacycontroller.SubnetRuntimeIPAMAddressResult{}, errors.New("subnet IPAM address writer requires a Subnet")
		}
		snapshot, err := NewSubnetWriteSnapshot(subnet, subnet.DeletionTimestamp.IsZero())
		if err != nil {
			return legacycontroller.SubnetRuntimeIPAMAddressResult{}, err
		}
		if request.SubnetName != "" && request.SubnetName != snapshot.Name {
			return legacycontroller.SubnetRuntimeIPAMAddressResult{}, fmt.Errorf("subnet IPAM address request targets Subnet %q while snapshot is %q", request.SubnetName, snapshot.Name)
		}
		request.SubnetName = snapshot.Name
		switch request.Operation {
		case legacycontroller.SubnetRuntimeIPAMAllocateAddressOperation:
			var v4, v6, mac string
			if request.RequestedIP != "" {
				v4, v6, mac, _, err = adapter.AllocateStaticWithContext(ctx, snapshot, request.PodName, request.NICName, request.RequestedIP, request.MAC, request.SubnetName, request.CheckConflict)
			} else {
				v4, v6, mac, _, err = adapter.AllocateRandomWithContextAndOptions(ctx, snapshot, request.PodName, request.NICName, request.PoolName, request.SkippedAddrs, request.CheckConflict)
			}
			return legacycontroller.SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}, err
		case legacycontroller.SubnetRuntimeIPAMReleaseAddressOperation:
			if request.NICName == "" {
				return legacycontroller.SubnetRuntimeIPAMAddressResult{}, adapter.ReleaseByPodWithContext(ctx, snapshot, request.PodName)
			}
			return legacycontroller.SubnetRuntimeIPAMAddressResult{}, adapter.ReleaseByNicWithContext(ctx, snapshot, request.PodName, request.NICName, request.ExpectedV4, request.ExpectedV6, request.ExpectedMAC)
		default:
			return legacycontroller.SubnetRuntimeIPAMAddressResult{}, fmt.Errorf("unsupported Subnet IPAM address operation %q", request.Operation)
		}
	}
}

func (a *SubnetControllerWriterAdapter) RecoverSubnet(ctx context.Context, snapshot SubnetWriteSnapshot) error {
	if a == nil || a.Backend == nil {
		return errors.New("subnet controller writer backend is not configured")
	}
	if _, err := a.recoverSubnetOVNMarkers(ctx, snapshot); err != nil {
		return err
	}
	if err := a.recoverSubnetOVNReceipts(ctx, snapshot); err != nil {
		return err
	}
	if a.ipamAdapter != nil {
		if snapshot.Deleting {
			if a.Reader == nil {
				return ErrSubnetRuntimeReaderMissing
			}
			current, err := getSubnet(ctx, a.Reader, snapshot.Name, subnetSideEffectReadTimeout)
			if err != nil {
				return err
			}
			if err := a.Gate.Validate(ctx, snapshot, current, SubnetIPAMReleaseOperation); err != nil {
				return err
			}
			snapshot.deletionConfirmed = true
		}
		if err := a.ipamAdapter.Recover(ctx, snapshot); err != nil {
			return err
		}
	}
	return a.Backend.RecoverSubnetRuntime(ctx, subnetFromSnapshot(snapshot))
}

func (a *SubnetControllerWriterAdapter) recoverSubnetOVNMarkers(ctx context.Context, snapshot SubnetWriteSnapshot) ([]SubnetOVNOwnerMarker, error) {
	if a.ovnMarker == nil {
		return nil, nil
	}
	operation := subnetOVNMarkerRecoveryOperation(snapshot)
	identity, err := newSubnetMutationIdentity(ctx, snapshot, operation, a.Gate.Fence)
	if err != nil {
		return nil, err
	}
	if identity.WriterEpoch == "" {
		return nil, ErrSubnetWriterEpochUnavailable
	}
	markers, err := a.listSubnetOVNMarkersForRecovery(ctx, snapshot, operation)
	if err != nil {
		return nil, err
	}
	return a.rebindSubnetOVNRecoveryMarkers(ctx, snapshot, identity, markers)
}

func subnetOVNMarkerRecoveryOperation(snapshot SubnetWriteSnapshot) SubnetWriteOperation {
	if snapshot.Deleting {
		return SubnetOVNCleanupOperation
	}
	return SubnetOVNAllocateOperation
}

func (a *SubnetControllerWriterAdapter) listSubnetOVNMarkersForRecovery(ctx context.Context, snapshot SubnetWriteSnapshot, operation SubnetWriteOperation) ([]SubnetOVNOwnerMarker, error) {
	markers := make([]SubnetOVNOwnerMarker, 0, 1)
	var receiptKeys map[SubnetOVNMutationKey]struct{}
	if !snapshot.Deleting && a.ovnReceipts != nil {
		receiptLister, ok := a.ovnReceipts.(subnetOVNMutationReceiptLister)
		if !ok {
			return nil, errors.New("subnet OVN live marker recovery requires a receipt lister")
		}
		receipts, listErr := receiptLister.List(ctx, snapshot.Name)
		if listErr != nil {
			return nil, listErr
		}
		receiptKeys = make(map[SubnetOVNMutationKey]struct{}, len(receipts))
		for _, receipt := range receipts {
			if receipt.Key.UID != snapshot.UID {
				return nil, ErrSubnetOVNReceiptStale
			}
			receiptKeys[receipt.Key] = struct{}{}
		}
	}
	if lister, ok := a.ovnMarker.(SubnetOVNMarkerLister); ok {
		var err error
		if snapshot.Deleting {
			markers, err = lister.List(ctx, snapshot.Name, snapshot.UID)
		} else {
			listed, listErr := lister.List(ctx, snapshot.Name, snapshot.UID)
			err = listErr
			for _, marker := range listed {
				// A live Subnet may retain a marker whose intent hash was
				// computed from an earlier status snapshot, but a cleanup marker
				// belongs to a terminating object and must fail closed here.
				if marker.Key.Operation != SubnetOVNAllocateOperation {
					err = fmt.Errorf("%w: stale marker for Subnet %s", ErrSubnetOVNMarkerChanged, snapshot.Name)
					break
				}
			}
			if err == nil {
				markers = listed
			}
		}
		if err != nil {
			return nil, err
		}
	} else if snapshot.Deleting {
		return nil, errors.New("subnet OVN marker deletion recovery requires a marker lister")
	}
	if len(markers) == 0 {
		key := subnetOVNMutationKey(snapshot, operation)
		previous, found, readErr := a.ovnMarker.Read(ctx, key)
		if readErr != nil {
			return nil, readErr
		}
		if found {
			markers = append(markers, previous)
		}
	}
	if receiptKeys != nil {
		for _, marker := range markers {
			if _, found := receiptKeys[marker.Key]; !found {
				return nil, ErrSubnetOVNReceiptStale
			}
		}
	}
	return markers, nil
}

func (a *SubnetControllerWriterAdapter) rebindSubnetOVNRecoveryMarkers(ctx context.Context, snapshot SubnetWriteSnapshot, identity SubnetMutationIdentity, markers []SubnetOVNOwnerMarker) ([]SubnetOVNOwnerMarker, error) {
	for index, previous := range markers {
		if previous.Owner.Generation != snapshot.Generation {
			// A delete cleanup supersedes every generation of this UID. Keep an
			// older marker under its original owner until cleanup succeeds, then
			// release it with the same CAS tuple.
			if !snapshot.Deleting {
				return nil, fmt.Errorf("%w: stale marker for Subnet %s", ErrSubnetOVNMarkerChanged, snapshot.Name)
			}
			continue
		}
		replacement := SubnetOVNOwnerMarker{
			Key: previous.Key,
			Owner: SubnetOVNOwner{
				Token:           previous.Owner.Token,
				SubnetUID:       identity.UID,
				Generation:      identity.Generation,
				ResourceVersion: identity.ResourceVersion,
				WriterEpoch:     identity.WriterEpoch,
			},
		}
		if err := a.ovnMarker.Rebind(ctx, previous, replacement); err != nil {
			return nil, err
		}
		markers[index] = replacement
	}
	return markers, nil
}

func (a *SubnetControllerWriterAdapter) releaseSubnetOVNMarkers(ctx context.Context, markers []SubnetOVNOwnerMarker) error {
	if a.ovnMarker == nil {
		return nil
	}
	for _, marker := range markers {
		_, found, err := a.ovnMarker.Read(ctx, marker.Key)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if err := a.ovnMarker.Release(ctx, marker); err != nil {
			return err
		}
	}
	return nil
}

func (a *SubnetControllerWriterAdapter) ReconcileSubnet(ctx context.Context, snapshot SubnetWriteSnapshot, _ SubnetShadowObservation) error {
	if a == nil || a.Backend == nil {
		return errors.New("subnet controller writer backend is not configured")
	}
	if a.Reader == nil {
		return ErrSubnetRuntimeReaderMissing
	}
	if err := a.Gate.WaitForRecovery(ctx); err != nil {
		return err
	}
	live := &kubeovnv1.Subnet{}
	if err := a.Reader.Get(ctx, client.ObjectKey{Name: snapshot.Name}, live); err != nil {
		return err
	}
	operation := SubnetStatusWriteOperation
	if snapshot.Deleting {
		operation = SubnetFinalizerRemoveOperation
	}
	if err := snapshot.Validate(live, operation); err != nil {
		return err
	}
	allocationAllowed := snapshot.AllocationAllowed
	if !snapshot.Deleting {
		// ProviderNetwork readiness can change between the shadow observation
		// and this writer admission, so re-read dependencies after checking
		// the Subnet identity.
		freshObservation, err := observeSubnet(ctx, a.Reader, live)
		if err != nil {
			return err
		}
		allocationAllowed = allocationAllowed && freshObservation.AllocationAllowed
		// The legacy runtime backend performs status, finalizer, IPAM, and OVN
		// work as one operation. Until those phases have separate writer seams,
		// fail closed before entering it when dependency readiness denies new
		// allocation.
		if !allocationAllowed {
			return fmt.Errorf("%w: subnet %s", ErrSubnetRuntimeAllocationNotAllowed, snapshot.Name)
		}
	}
	return a.reconcileRuntime(ctx, snapshot, allocationAllowed)
}

func (a *SubnetControllerWriterAdapter) ReconcileDeletedSubnet(ctx context.Context, snapshot SubnetWriteSnapshot) error {
	if a == nil || a.Backend == nil {
		return errors.New("subnet controller writer backend is not configured")
	}
	if !snapshot.Deleting {
		return errors.New("subnet delete snapshot is not terminating")
	}
	if a.Reader == nil {
		return ErrSubnetRuntimeReaderMissing
	}
	if err := a.Gate.WaitForRecovery(ctx); err != nil {
		return err
	}
	live, err := getSubnet(ctx, a.Reader, snapshot.Name, subnetSideEffectReadTimeout)
	if err == nil {
		if live.UID != snapshot.UID {
			return apierrors.NewConflict(schema.GroupResource{Group: kubeovnv1.SchemeGroupVersion.Group, Resource: "subnets"}, snapshot.Name, errors.New("replacement subnet has a different UID"))
		}
		return errors.New("deleting subnet snapshot still has a live API object")
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	snapshot.deletionConfirmed = true
	markers, err := a.recoverSubnetOVNMarkers(ctx, snapshot)
	if err != nil {
		return err
	}
	if err := a.recoverSubnetOVNReceipts(ctx, snapshot); err != nil {
		return err
	}
	if a.ipamAdapter != nil {
		if err := a.ipamAdapter.Recover(ctx, snapshot); err != nil {
			return err
		}
	}
	if err := a.reconcileRuntime(ctx, snapshot, snapshot.AllocationAllowed); err != nil {
		return err
	}
	if err := a.releaseSubnetOVNMarkers(ctx, markers); err != nil {
		return err
	}
	return a.releaseSubnetOVNReceipts(ctx, snapshot)
}

func (a *SubnetControllerWriterAdapter) reconcileRuntime(ctx context.Context, snapshot SubnetWriteSnapshot, allocationAllowed bool) error {
	subnet := subnetFromSnapshot(snapshot)
	if gated, ok := a.Backend.(SubnetGatedDataPlaneBackend); ok {
		return gated.ReconcileSubnetRuntimeWithGate(ctx, subnet, allocationAllowed)
	}
	// The adapter has already performed active dependency admission. Keep the
	// old backend interface as a compatibility fallback for external
	// implementations that predate the gated seam.
	return a.Backend.ReconcileSubnetRuntime(ctx, subnet)
}

func subnetFromSnapshot(snapshot SubnetWriteSnapshot) *kubeovnv1.Subnet {
	subnet := &kubeovnv1.Subnet{
		Name:            snapshot.Name,
		UID:             snapshot.UID,
		Generation:      snapshot.Generation,
		ResourceVersion: snapshot.ResourceVersion,
		Finalizers:      append([]string(nil), snapshot.Finalizers...),
		Spec:            *snapshot.Spec.DeepCopy(),
		Status:          *snapshot.Status.DeepCopy(),
	}
	if snapshot.Deleting {
		subnet.DeletionTimestamp = new(metav1.Time)
		subnet.DeletionTimestamp.Time = metav1.Now().Time
	}
	return subnet
}

var _ SubnetWriterAdapter = (*SubnetControllerWriterAdapter)(nil)
