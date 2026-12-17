// Package controllerruntime contains the controller-runtime migration shell.
package controllerruntime

import (
	"context"
	"errors"
	"fmt"

	netattachv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	appsv1 "k8s.io/api/apps/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	coreclient "sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	networkpolicyv1alpha1 "sigs.k8s.io/network-policy-api/apis/v1alpha1"
	networkpolicyv1alpha2 "sigs.k8s.io/network-policy-api/apis/v1alpha2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/controller"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const subnetWriterFenceName = "kube-ovn-subnet-writer"

// NewScheme builds the scheme used by the migration manager. Optional APIs can
// be registered here even when their CRDs are absent; scheme registration does
// not perform discovery or start a list/watch request.
func NewScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	for name, addToScheme := range map[string]func(*runtime.Scheme) error{
		"core/v1":                           corev1.AddToScheme,
		"apps/v1":                           appsv1.AddToScheme,
		"certificates/v1":                   certificatesv1.AddToScheme,
		"discovery/v1":                      discoveryv1.AddToScheme,
		"networking/v1":                     networkingv1.AddToScheme,
		"k8s.cni.cncf.io/v1":                netattachv1.AddToScheme,
		"kube-ovn/v1":                       kubeovnv1.AddToScheme,
		"policy.networking.k8s.io/v1alpha1": networkpolicyv1alpha1.Install,
		"policy.networking.k8s.io/v1alpha2": networkpolicyv1alpha2.Install,
	} {
		if err := addToScheme(scheme); err != nil {
			return nil, fmt.Errorf("add %s to controller-runtime scheme: %w", name, err)
		}
	}
	return scheme, nil
}

// NewManager constructs the migration manager without registering business
// reconcilers. Leader election remains owned by the legacy entrypoint until
// all resources have moved to manager-owned reconcilers.
func NewManager(config *controller.Configuration) (ctrl.Manager, error) {
	if config == nil {
		return nil, errors.New("controller-runtime manager configuration is nil")
	}
	if config.KubeRestConfig == nil {
		return nil, errors.New("controller-runtime manager Kubernetes REST config is nil")
	}

	scheme, err := NewScheme()
	if err != nil {
		return nil, err
	}

	mgr, err := ctrl.NewManager(config.KubeRestConfig, ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			DefaultTransform:            trimCacheObject,
			ReaderFailOnMissingInformer: true,
			DefaultEnableWatchBookmarks: new(true),
		},
		Client: coreclient.Options{
			Scheme: scheme,
		},
		LeaderElection:         false,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		PprofBindAddress:       "0",
	})
	if err != nil {
		return nil, fmt.Errorf("create controller-runtime manager: %w", err)
	}
	return mgr, nil
}

func trimCacheObject(obj any) (any, error) {
	if _, ok := obj.(*corev1.Pod); ok {
		return util.TrimPodForController(obj)
	}
	return util.TrimManagedFields(obj)
}

// Run starts the migration manager under the legacy leader election.
func Run(ctx context.Context, config *controller.Configuration) error {
	return run(ctx, config, nil)
}

// RunWithIPPool starts the manager with the controller that owns the shared
// IPAM backend. In IPPool mode the controller may still be restoring durable
// state; reconcile requests wait on its recovery gate before allocation.
func RunWithIPPool(ctx context.Context, config *controller.Configuration, backend *controller.Controller) error {
	return run(ctx, config, backend)
}

// RunWithSubnetStatus starts the opt-in status-only runtime alongside the
// legacy controller. Legacy producers remain the status writer; this manager
// only receives their fan-out events and computes projections.
func RunWithSubnetStatus(ctx context.Context, config *controller.Configuration, backend *controller.Controller) error {
	return run(ctx, config, backend)
}

// RunWithSubnetWriter starts the explicit Subnet writer mode. It acquires a
// dedicated durable Lease before registering any writer reconciler.
func RunWithSubnetWriter(ctx context.Context, config *controller.Configuration, backend *controller.Controller) error {
	return run(ctx, config, backend)
}

func setupSubnetShadowReconciler(mgr ctrl.Manager) error {
	if mgr == nil {
		return errors.New("controller-runtime manager is nil")
	}
	return (&SubnetShadowReconciler{Reader: mgr.GetAPIReader()}).SetupWithManager(mgr)
}

func setupSubnetStatusReconciler(mgr ctrl.Manager, backend *controller.Controller, writerGate *SubnetWriterGate) error {
	if mgr == nil {
		return errors.New("controller-runtime manager is nil")
	}
	if backend == nil {
		return errors.New("subnet status runtime backend is nil")
	}
	reconciler := &SubnetStatusReconciler{
		Reader:    mgr.GetAPIReader(),
		Events:    NewLegacySubnetStatusEventSource(backend),
		Projector: NewSubnetStatusCalculatorProjector(backend.CalculateSubnetStatusIP),
	}
	if writerGate != nil {
		reconciler.writerForContext = func(ctx context.Context) SubnetStatusWriter {
			return &subnetStatusWriter{ctx: ctx, client: mgr.GetClient(), reader: mgr.GetAPIReader(), gate: *writerGate}
		}
		reconciler.waitForRecovery = writerGate.WaitForRecovery
		reconciler.onTerminating = backend.RequeueTerminatingSubnet
		reconciler.refreshIPPoolUse = backend.EnqueueSubnetIPPoolStatus
	}
	return reconciler.SetupWithManager(mgr)
}

func newSubnetWriterOVNResolver(backend *controller.Controller) (SubnetOVNMutationResolver, error) {
	if backend == nil {
		return nil, errors.New("subnet writer runtime backend is nil")
	}
	return NewOVSDBSubnetOVNMutationResolver(backend.SubnetRuntimeOVNMarkerTableProvider())
}

func setupSubnetWriterReconciler(mgr ctrl.Manager, backend *controller.Controller, lease SubnetWriterLease, fence SubnetWriterFence, ipamAdapter *subnetIPAMAdapter, ovnReceipts subnetOVNMutationReceiptStore, ovnResolver SubnetOVNMutationResolver) error {
	if mgr == nil {
		return errors.New("controller-runtime manager is nil")
	}
	if backend == nil {
		return errors.New("subnet writer runtime backend is nil")
	}
	if ovnReceipts == nil {
		return errors.New("subnet writer OVN receipt store is not configured")
	}
	if ovnResolver == nil {
		return ErrSubnetOVNResolverMissing
	}
	adapter := &SubnetControllerWriterAdapter{
		Backend:     backend,
		Client:      mgr.GetClient(),
		Reader:      mgr.GetAPIReader(),
		Gate:        SubnetWriterGate{Recovery: backend.WaitForSubnetRuntimeRecovery, Fence: fence},
		ipamAdapter: ipamAdapter,
		ovnReceipts: ovnReceipts,
		ovnResolver: ovnResolver,
	}
	if err := adapter.InstallRuntimeWriters(); err != nil {
		return err
	}
	return (&SubnetReconciler{
		Reader:       mgr.GetAPIReader(),
		RecoveryGate: backend.WaitForSubnetRuntimeRecovery,
		Adapter:      adapter,
		Lease:        lease,
		Events:       backend,
		Fence:        fence,
	}).SetupWithManager(mgr)
}

// newSubnetWriterFence creates the durable writer fence used by the opt-in
// Subnet writer. It is intentionally a construction seam: the legacy modes
// do not acquire this Lease until their runtime writer is explicitly enabled.
func newSubnetWriterFence(config *controller.Configuration) (*KubernetesSubnetWriterFence, error) {
	if config == nil || config.KubeClient == nil || config.PodNamespace == "" || config.PodName == "" {
		return nil, errors.New("subnet writer fence configuration is incomplete")
	}
	return NewKubernetesSubnetWriterFence(
		config.KubeClient.CoordinationV1().Leases(config.PodNamespace),
		subnetWriterFenceName,
		config.PodName,
		config.LeaderElection.LeaseDuration,
	)
}

func run(ctx context.Context, config *controller.Configuration, backend *controller.Controller) error {
	mgr, err := NewManager(config)
	if err != nil {
		return err
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeIPPool && backend == nil {
		return errors.New("IPPool runtime mode requires an initialized controller backend")
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeSubnetStatus && backend == nil {
		return errors.New("subnet status runtime mode requires an initialized controller backend")
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeSubnetWriter && backend == nil {
		return errors.New("subnet writer runtime mode requires an initialized controller backend")
	}
	var recoveryGate func(context.Context) error
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeIPPool {
		recoveryGate = backend.WaitForIPPoolRuntimeRecovery
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeVlan ||
		config.ControllerRuntimeMode == controller.ControllerRuntimeModeIPPool {
		if err := setupVlanReconcilers(mgr, config, recoveryGate); err != nil {
			return err
		}
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeIPPool {
		if err := backend.SetIPPoolWriter(&ipPoolWriter{ctx: ctx, client: mgr.GetClient(), reader: mgr.GetAPIReader()}); err != nil {
			return err
		}
		r := &IPPoolReconciler{Events: backend, Adapter: backend}
		if err := r.SetupWithManager(mgr); err != nil {
			return err
		}
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeSubnetShadow {
		if err := setupSubnetShadowReconciler(mgr); err != nil {
			return err
		}
		if err := setupSubnetShadowCacheReadiness(mgr); err != nil {
			return err
		}
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeSubnetStatus {
		if err := setupSubnetStatusReconciler(mgr, backend, nil); err != nil {
			return err
		}
	}
	if config.ControllerRuntimeMode == controller.ControllerRuntimeModeSubnetWriter {
		if backend.SubnetRuntimeOVNMarkerTableProvider() == nil {
			return errors.New("subnet writer runtime requires an initialized OVN NB table provider")
		}
		fence, err := newSubnetWriterFence(config)
		if err != nil {
			return err
		}
		if err := fence.Start(ctx); err != nil {
			return err
		}
		defer fence.Stop()
		if err := backend.WaitForSubnetRuntimeRecovery(ctx); err != nil {
			return err
		}
		if err := backend.SetSubnetRuntimeFence(fence.Check); err != nil {
			return err
		}
		if err := setupSubnetStatusReconciler(mgr, backend, &SubnetWriterGate{
			Recovery: backend.WaitForSubnetRuntimeRecovery, Fence: fence,
		}); err != nil {
			return err
		}
		if config.KubeClient == nil || config.PodNamespace == "" {
			return errors.New("subnet writer durable receipt configuration is incomplete")
		}
		receiptStore, err := newKubernetesSubnetIPAMReceiptStore(config.KubeClient.CoreV1().ConfigMaps(config.PodNamespace))
		if err != nil {
			return err
		}
		ovnReceiptStore, err := newKubernetesSubnetOVNMutationReceiptStore(config.KubeClient.CoreV1().ConfigMaps(config.PodNamespace))
		if err != nil {
			return err
		}
		ovnResolver, err := newSubnetWriterOVNResolver(backend)
		if err != nil {
			return err
		}
		ipamBackend, err := newStrictSubnetRuntimeIPAMBackend(backend.SubnetRuntimeIPAMAddressBackend(), receiptStore)
		if err != nil {
			return err
		}
		ipamWriter := &subnetSideEffectWriter{
			ctx:    ctx,
			reader: mgr.GetAPIReader(),
			gate:   SubnetWriterGate{Recovery: backend.WaitForSubnetRuntimeRecovery, Fence: fence},
		}
		ipamBackend.recoveryWriter = ipamWriter
		ipamAdapter, err := newSubnetIPAMAdapterWithBackendAndStore(ipamWriter, ipamBackend, receiptStore)
		if err != nil {
			return err
		}
		ownership := &SubnetWriterOwnership{}
		lease, err := ownership.ClaimWithFence(ctx, SubnetWriterOwnerRuntime, fence)
		if err != nil {
			return err
		}
		defer func() { _ = lease.Release(context.WithoutCancel(ctx)) }()
		if err := setupSubnetWriterReconciler(mgr, backend, lease, fence, ipamAdapter, ovnReceiptStore, ovnResolver); err != nil {
			return err
		}
		if err := ipamBackend.reserveStartupAuxiliaryAllocations(ctx, receiptStore); err != nil {
			return err
		}
		backend.FinishSubnetRuntimeIPAMRecovery()
	}
	return mgr.Start(ctx)
}
