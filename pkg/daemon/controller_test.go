package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	listerv1 "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func newLauncherPod(name, namespace, vmiName string, useNewLabel bool) *v1.Pod {
	pod := &v1.Pod{
		Name:      name,
		Namespace: namespace,
		Labels:    map[string]string{},
		Annotations: map[string]string{
			kubevirtv1.DomainAnnotation: vmiName,
		},
	}
	if useNewLabel {
		pod.Labels[kubevirtv1.VirtualMachineInstanceIDLabel] = vmiName
	}
	pod.Labels[kubevirtv1.DeprecatedVirtualMachineNameLabel] = vmiName
	return pod
}

func TestInitVswitchUsesConfiguredProvider(t *testing.T) {
	provider := cniEventProvider{}
	controller := &Controller{config: &Configuration{VswitchTables: provider}}

	require.NoError(t, controller.initVswitch())
	require.Equal(t, provider, controller.vswitchTables)
	qosOperations, ok := controller.podQoSOps.(ovsPodQoSOperations)
	require.True(t, ok)
	require.Equal(t, provider, qosOperations.provider)
}

func TestWatchPodStopsOnTerminationOrDelete(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	pod := &v1.Pod{Name: "pod", Namespace: "ns"}
	require.NoError(t, indexer.Add(pod))
	c := &Controller{podsLister: listerv1.NewPodLister(indexer)}

	deleted, stop := c.watchPod("ns", "pod", "")
	c.notifyPodDeleted(pod)
	select {
	case <-deleted:
	default:
		t.Fatal("pod watcher was not notified")
	}
	stop()

	terminating := pod.DeepCopy()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	require.NoError(t, indexer.Update(terminating))
	deleted, stop = c.watchPod("ns", "pod", "")
	defer stop()
	select {
	case <-deleted:
	default:
		t.Fatal("terminating pod did not immediately notify watcher")
	}
}

func TestWatchPodIgnoresSameNameReplacementDeletion(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	replacement := &v1.Pod{Name: "pod", Namespace: "ns", UID: "replacement"}
	require.NoError(t, indexer.Add(replacement))
	c := &Controller{podsLister: listerv1.NewPodLister(indexer)}

	deleted, stop := c.watchPod("ns", "pod", string(replacement.UID))
	defer stop()
	c.notifyPodDeleted(&v1.Pod{Name: "pod", Namespace: "ns", UID: "old"})
	select {
	case <-deleted:
		t.Fatal("old Pod deletion canceled the replacement Pod watcher")
	default:
	}

	c.notifyPodDeleted(replacement)
	select {
	case <-deleted:
	default:
		t.Fatal("replacement Pod deletion did not cancel its watcher")
	}
}

func TestPodReplacementUpdateCancelsOnlyOldUIDWatcher(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	oldPod := &v1.Pod{Name: "pod", Namespace: "ns", UID: "old"}
	require.NoError(t, indexer.Add(oldPod))
	controller := &Controller{podsLister: listerv1.NewPodLister(indexer)}
	oldDeleted, stopOld := controller.watchPod("ns", "pod", string(oldPod.UID))
	defer stopOld()

	newPod := &v1.Pod{Name: "pod", Namespace: "ns", UID: "new"}
	require.NoError(t, indexer.Update(newPod))
	newDeleted, stopNew := controller.watchPod("ns", "pod", string(newPod.UID))
	defer stopNew()
	controller.handlePodUpdate(oldPod, newPod)

	select {
	case <-oldDeleted:
	default:
		t.Fatal("Pod replacement did not cancel the old UID watcher")
	}
	select {
	case <-newDeleted:
		t.Fatal("Pod replacement canceled the replacement UID watcher")
	default:
	}
}

func TestKeyOnlyPodTombstoneCancelsOnlyObsoleteUIDWatcher(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	oldPod := &v1.Pod{Name: "pod", Namespace: "ns", UID: "old"}
	require.NoError(t, indexer.Add(oldPod))
	controller := &Controller{podsLister: listerv1.NewPodLister(indexer)}
	oldDeleted, stopOld := controller.watchPod("ns", "pod", string(oldPod.UID))
	defer stopOld()

	replacement := &v1.Pod{Name: "pod", Namespace: "ns", UID: "new"}
	require.NoError(t, indexer.Update(replacement))
	replacementDeleted, stopReplacement := controller.watchPod("ns", "pod", string(replacement.UID))
	defer stopReplacement()
	controller.notifyPodDeleted(cache.DeletedFinalStateUnknown{Key: "ns/pod"})

	select {
	case <-oldDeleted:
	default:
		t.Fatal("key-only tombstone did not cancel the obsolete UID watcher")
	}
	select {
	case <-replacementDeleted:
		t.Fatal("key-only tombstone canceled the live replacement watcher")
	default:
	}
}

func TestWatchCNIInterfaceStopsWhenOVNInstallationIsRemoved(t *testing.T) {
	provider := cniEventProvider{interfaces: []vswitch.Interface{{
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}}}
	controller := &Controller{vswitchTables: provider}

	removed, stop, err := controller.watchCNIInterfaceRemoved(context.Background(), "host-eth0", "", "")
	require.NoError(t, err)
	defer stop()
	controller.notifyCNIInterfaceRemoved("host-eth0")
	select {
	case <-removed:
	default:
		t.Fatal("interface watcher was not notified")
	}
}

func TestWatchCNIInterfaceStopsImmediatelyWhenNotInstalled(t *testing.T) {
	controller := &Controller{vswitchTables: cniEventProvider{}}

	removed, stop, err := controller.watchCNIInterfaceRemoved(context.Background(), "host-eth0", "", "")
	require.NoError(t, err)
	defer stop()
	select {
	case <-removed:
	default:
		t.Fatal("missing interface did not notify watcher")
	}
}

func TestWaitCNIInterfaceInstalledStopsWhenInstallationCompletes(t *testing.T) {
	controller := &Controller{vswitchTables: cniEventProvider{}}

	installed, stop, err := controller.waitCNIInterfaceInstalled("host-eth0")
	require.NoError(t, err)
	defer stop()
	controller.notifyCNIInterfaceInstalled("host-eth0")
	select {
	case <-installed:
	default:
		t.Fatal("interface installer was not notified")
	}
}

type interfaceTestCache struct {
	handler table.EventHandler
}

func (c *interfaceTestCache) AddEventHandler(handler table.EventHandler) {
	c.handler = handler
}

type interfaceTestProvider struct {
	cniEventProvider
	cache interfaceTestCache
}

func (p *interfaceTestProvider) Cache() table.Cache {
	return &p.cache
}

type blockingInterfaceProvider struct {
	interfaces    []vswitch.Interface
	filterStarted chan struct{}
	filterRelease chan struct{}
}

func (p *blockingInterfaceProvider) Table(model.Model) table.Handle {
	return blockingInterfaceHandle{
		interfaces:    append([]vswitch.Interface(nil), p.interfaces...),
		filterStarted: p.filterStarted,
		filterRelease: p.filterRelease,
	}
}

type blockingInterfaceHandle struct {
	table.Handle
	interfaces    []vswitch.Interface
	filterStarted chan struct{}
	filterRelease chan struct{}
}

func (h blockingInterfaceHandle) Filter(ctx context.Context, _, result any) error {
	if h.filterStarted != nil {
		close(h.filterStarted)
		select {
		case <-h.filterRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if interfaces, ok := result.(*[]vswitch.Interface); ok {
		*interfaces = append(*interfaces, h.interfaces...)
	}
	return nil
}

func TestMonitorCNIInterfacesForwardsRemovalUpdates(t *testing.T) {
	installed := &vswitch.Interface{
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{*installed}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()
	require.NotNil(t, provider.cache.handler)

	removed, stop, err := controller.watchCNIInterfaceRemoved(context.Background(), installed.Name, "", installed.UUID)
	require.NoError(t, err)
	defer stop()
	provider.interfaces = nil
	provider.cache.handler.OnUpdate(vswitch.InterfaceTable, installed, &vswitch.Interface{Name: installed.Name})
	select {
	case <-removed:
	default:
		t.Fatal("cache update did not notify interface watcher")
	}
}

func TestCNIInterfaceStateMatchesLegacyRowForContainerRequest(t *testing.T) {
	controller := &Controller{vswitchTables: cniEventProvider{interfaces: []vswitch.Interface{{
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}}}}
	installed, err := controller.isCNIInterfaceInstalled(context.Background(), "host-eth0", "new-container", "", true)
	require.NoError(t, err)
	require.True(t, installed)
}

func TestCNIInterfaceStateDoesNotTreatInstalledRetryAsNewInterface(t *testing.T) {
	controller := &Controller{vswitchTables: cniEventProvider{interfaces: []vswitch.Interface{
		{UUID: "old", Name: "host-eth0", ExternalIDs: map[string]string{"container_id": "container", "ovn-installed": "true"}},
		{UUID: "new", Name: "host-eth0", ExternalIDs: map[string]string{"container_id": "container"}},
	}}}
	installed, err := controller.isCNIInterfaceInstalled(context.Background(), "host-eth0", "container", "", false)
	require.NoError(t, err)
	require.False(t, installed)
}

func TestWatchExactLegacyInterfaceNotifiesRemoval(t *testing.T) {
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{{UUID: "legacy-interface", Name: "host-eth0"}}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()
	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), "host-eth0", "container", "legacy-interface")
	require.NoError(t, err)
	defer stop()

	provider.interfaces = nil
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "legacy-interface",
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	})
	select {
	case state := <-installed:
		require.False(t, state)
	default:
		t.Fatal("exact UUID removal for a legacy row did not notify the watcher")
	}
}

func TestMonitorCNIInterfacesIgnoresStaleRemovalForReplacementUUID(t *testing.T) {
	name := "host-eth0"
	replacement := vswitch.Interface{
		UUID:        "replacement",
		Name:        name,
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{replacement}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	removed, stop, err := controller.watchCNIInterfaceRemoved(context.Background(), name, "", "replacement")
	require.NoError(t, err)
	defer stop()
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "old",
		Name:        name,
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	})
	select {
	case <-removed:
		t.Fatal("stale delete for the previous interface UUID canceled the replacement watcher")
	default:
	}

	provider.interfaces = nil
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &replacement)
	select {
	case <-removed:
	default:
		t.Fatal("current interface removal did not cancel its watcher")
	}
}

func TestMonitorCNIInterfacesIgnoresStaleRemovalForUninstalledReplacement(t *testing.T) {
	name := "host-eth0"
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{{UUID: "replacement", Name: name, ExternalIDs: map[string]string{"container_id": "new-container"}}}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), name, "new-container", "replacement")
	require.NoError(t, err)
	defer stop()
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "old",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "old-container", "ovn-installed": "true"},
	})
	select {
	case <-installed:
		t.Fatal("stale delete for the previous UUID failed an uninstalled replacement wait")
	default:
	}
}

func TestMonitorCNIInterfacesKeepsCacheLagWaitAfterStaleDelete(t *testing.T) {
	name := "host-eth0"
	provider := &interfaceTestProvider{}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), name, "", "")
	require.NoError(t, err)
	defer stop()
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "old",
		Name:        name,
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	})
	select {
	case <-installed:
		t.Fatal("stale delete canceled a watcher waiting for a not-yet-visible interface")
	default:
	}
}

func TestMonitorCNIInterfacesKeepsNewContainerWaitOnOldContainerDelete(t *testing.T) {
	name := "host-eth0"
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{{
		UUID:        "old-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "old-container"},
	}}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), name, "new-container", "")
	require.NoError(t, err)
	defer stop()
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "old-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "old-container", "ovn-installed": "true"},
	})
	select {
	case <-installed:
		t.Fatal("old container deletion failed the replacement container wait")
	default:
	}
}

func TestMonitorCNIInterfacesKeepsRetryWaitOnSameContainerOldUUIDDelete(t *testing.T) {
	name := "host-eth0"
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{{
		UUID:        "new-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "container"},
	}}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), name, "container", "new-interface")
	require.NoError(t, err)
	defer stop()
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "old-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "container", "ovn-installed": "true"},
	})
	select {
	case <-installed:
		t.Fatal("stale delete for an earlier UUID failed the replacement retry")
	default:
	}
}

func TestMonitorCNIInterfacesKeepsRetryWaitOnSameContainerOldUUIDInstall(t *testing.T) {
	name := "host-eth0"
	replacement := vswitch.Interface{
		UUID:        "new-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "container"},
	}
	oldInterface := vswitch.Interface{
		UUID:        "old-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "container", "ovn-installed": "true"},
	}
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{oldInterface, replacement}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), name, "container", "new-interface")
	require.NoError(t, err)
	defer stop()
	provider.cache.handler.OnAdd(vswitch.InterfaceTable, &oldInterface)
	select {
	case <-installed:
		t.Fatal("stale install event for an earlier UUID woke the replacement retry")
	default:
	}

	replacement.ExternalIDs["ovn-installed"] = "true"
	provider.interfaces = []vswitch.Interface{oldInterface, replacement}
	provider.cache.handler.OnAdd(vswitch.InterfaceTable, &replacement)
	select {
	case <-installed:
	default:
		t.Fatal("installed replacement did not wake its waiter")
	}
}

func TestMonitorCNIInterfacesStillNotifiesOldContainerRemovalWithReplacement(t *testing.T) {
	name := "host-eth0"
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{{
		UUID:        "new-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "new-container", "ovn-installed": "true"},
	}}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	removed, stop, err := controller.watchCNIInterfaceRemoved(context.Background(), name, "old-container", "")
	require.NoError(t, err)
	defer stop()
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "old-interface",
		Name:        name,
		ExternalIDs: map[string]string{"container_id": "old-container", "ovn-installed": "true"},
	})
	select {
	case <-removed:
	default:
		t.Fatal("removal of the old container was suppressed by an unrelated replacement")
	}
}

func TestMonitorCNIInterfacesReconcilesRemovalAfterCacheRepopulation(t *testing.T) {
	installed := &vswitch.Interface{
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{*installed}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()
	require.NotNil(t, provider.cache.handler)

	removed, stop, err := controller.watchCNIInterfaceRemoved(context.Background(), installed.Name, "", "")
	require.NoError(t, err)
	defer stop()

	// A reconnect purges and repopulates surviving rows as adds. The removed
	// interface produces no delete event, but a different add must reconcile it.
	provider.interfaces = nil
	provider.cache.handler.OnAdd(vswitch.OpenvSwitchTable, &vswitch.OpenvSwitch{})
	require.Eventually(t, func() bool {
		select {
		case <-removed:
			return true
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond, "cache repopulation did not reconcile interface removal")
}

func TestMonitorCNIInterfacesReconcilesStateRemovalAfterCacheRepopulation(t *testing.T) {
	name := "host-eth0"
	provider := &interfaceTestProvider{interfaces: []vswitch.Interface{{Name: name}}}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), name, "", "")
	require.NoError(t, err)
	defer stop()

	provider.interfaces = nil
	provider.cache.handler.OnAdd(vswitch.OpenvSwitchTable, &vswitch.OpenvSwitch{})
	select {
	case state := <-installed:
		require.False(t, state)
	case <-time.After(2 * time.Second):
		t.Fatal("cache repopulation did not reconcile pre-install state watcher")
	}
}

func TestMonitorCNIInterfacesDoesNotTreatCacheLagAsRemoval(t *testing.T) {
	provider := &interfaceTestProvider{}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()

	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), "host-eth0", "", "")
	require.NoError(t, err)
	defer stop()
	controller.reconcileCNIInterfaceWatchers()
	select {
	case <-installed:
		t.Fatal("missing interface during installation wait was treated as removal")
	default:
	}
}

func TestReconcileCNIInterfaceWatchersRejectsStaleSnapshot(t *testing.T) {
	name := "host-eth0"
	provider := &blockingInterfaceProvider{interfaces: []vswitch.Interface{{Name: name}}}
	controller := &Controller{vswitchTables: provider}
	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), name, "", "")
	require.NoError(t, err)
	defer stop()

	provider.interfaces = nil
	provider.filterStarted = make(chan struct{})
	provider.filterRelease = make(chan struct{})
	done := make(chan struct{})
	go func() {
		controller.reconcileCNIInterfaceWatchers()
		close(done)
	}()
	<-provider.filterStarted
	controller.markCNIInterfacePresent(name, interfaceWatchTarget{})
	close(provider.filterRelease)
	<-done

	select {
	case <-installed:
		t.Fatal("reconciliation applied a stale absent snapshot after a newer add event")
	default:
	}
}

func TestReconcileCNIInterfaceWatchersRecoversInstalledCacheLag(t *testing.T) {
	provider := &interfaceTestProvider{}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()
	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), "host-eth0", "container", "interface")
	require.NoError(t, err)
	defer stop()

	provider.interfaces = []vswitch.Interface{{
		UUID:        "interface",
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"container_id": "container", "ovn-installed": "true"},
	}}
	controller.reconcileCNIInterfaceWatchers()
	select {
	case <-installed:
	default:
		t.Fatal("reconciliation did not recover the installed interface")
	}
}

func TestReconcileCNIInterfaceWatchersRecordsUninstalledPresence(t *testing.T) {
	provider := &interfaceTestProvider{}
	controller := &Controller{vswitchTables: provider}
	controller.monitorCNIInterfaces()
	installed, stop, err := controller.watchCNIInterfaceState(context.Background(), "host-eth0", "container", "interface")
	require.NoError(t, err)
	defer stop()

	provider.interfaces = []vswitch.Interface{{
		UUID:        "interface",
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"container_id": "container"},
	}}
	controller.reconcileCNIInterfaceWatchers()
	provider.interfaces = nil
	provider.cache.handler.OnDelete(vswitch.InterfaceTable, &vswitch.Interface{
		UUID:        "interface",
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"container_id": "container", "ovn-installed": "true"},
	})
	select {
	case state := <-installed:
		require.False(t, state)
	default:
		t.Fatal("reconciled presence was not retained for a later removal")
	}
}

func TestWatchCNIInterfaceStatePropagatesRequestCancellation(t *testing.T) {
	provider := &blockingInterfaceProvider{
		filterStarted: make(chan struct{}),
		filterRelease: make(chan struct{}),
	}
	controller := &Controller{vswitchTables: provider}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := controller.watchCNIInterfaceState(ctx, "host-eth0", "", "")
		done <- err
	}()

	<-provider.filterStarted
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cache read ignored request cancellation")
	}
	if !controller.interfaceWatchMutex.TryLock() {
		t.Fatal("watcher mutex remained locked after canceled cache read")
	}
	controller.interfaceWatchMutex.Unlock()
}

func TestIsVMLauncherPodAlive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		pods      []*v1.Pod
		vmiName   string
		namespace string
		expected  bool
	}{
		{
			name:      "no pods in namespace",
			pods:      nil,
			vmiName:   "test-vm",
			namespace: "default",
			expected:  false,
		},
		{
			name: "found by new label (VirtualMachineInstanceIDLabel)",
			pods: []*v1.Pod{
				newLauncherPod("virt-launcher-test-vm-abc", "default", "test-vm", true),
			},
			vmiName:   "test-vm",
			namespace: "default",
			expected:  true,
		},
		{
			name: "found by deprecated label only (old KubeVirt)",
			pods: []*v1.Pod{
				newLauncherPod("virt-launcher-test-vm-abc", "default", "test-vm", false),
			},
			vmiName:   "test-vm",
			namespace: "default",
			expected:  true,
		},
		{
			name: "found by domain annotation (long VMI name with hashed label)",
			pods: []*v1.Pod{
				{
					Name:      "virt-launcher-long-vm-abc",
					Namespace: "default",
					Labels: map[string]string{
						// Hashed label value doesn't match the full VMI name
						kubevirtv1.VirtualMachineInstanceIDLabel:     "this-is-a-very-long-vmi-name-that-exceeds-63-chars-so-it-abc123",
						kubevirtv1.DeprecatedVirtualMachineNameLabel: "this-is-a-very-long-vmi-name-that-exceeds-63-chars-so-it-abc123",
					},
					Annotations: map[string]string{
						// Domain annotation always has the full VMI name
						kubevirtv1.DomainAnnotation: "this-is-a-very-long-vmi-name-that-exceeds-63-characters-and-gets-hashed-in-the-label",
					},
				},
			},
			vmiName:   "this-is-a-very-long-vmi-name-that-exceeds-63-characters-and-gets-hashed-in-the-label",
			namespace: "default",
			expected:  true,
		},
		{
			name: "not found - different VM name",
			pods: []*v1.Pod{
				newLauncherPod("virt-launcher-other-vm-abc", "default", "other-vm", true),
			},
			vmiName:   "test-vm",
			namespace: "default",
			expected:  false,
		},
		{
			name: "not found - different namespace",
			pods: []*v1.Pod{
				newLauncherPod("virt-launcher-test-vm-abc", "other-ns", "test-vm", true),
			},
			vmiName:   "test-vm",
			namespace: "default",
			expected:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			for _, pod := range tt.pods {
				require.NoError(t, indexer.Add(pod))
			}

			c := &Controller{
				podsLister: listerv1.NewPodLister(indexer),
			}

			result := c.isVMLauncherPodAlive(tt.namespace, tt.vmiName, "test-iface")
			require.Equal(t, tt.expected, result)
		})
	}
}

// parsePatchLabels extracts the metadata.labels map from a merge-patch JSON.
// Each key maps to a *string (nil means the label is being removed).
func parsePatchLabels(t *testing.T, patchBytes []byte) map[string]*string {
	t.Helper()
	var raw struct {
		Metadata struct {
			Labels map[string]*string `json:"labels"`
		} `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal(patchBytes, &raw))
	return raw.Metadata.Labels
}

func TestCleanProviderNetworkLabelConsistency(t *testing.T) {
	t.Parallel()

	pnName := "test-pn"

	// All labels that handleDeleteProviderNetwork cleans (except ExcludeTemplate
	// which is set to "true" in cleanProviderNetwork instead of nil).
	expectedCleanedLabels := []string{
		fmt.Sprintf(util.ProviderNetworkReadyTemplate, pnName),
		fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pnName),
		fmt.Sprintf(util.ProviderNetworkMtuTemplate, pnName),
	}

	labels := make(map[string]string)
	for _, key := range expectedCleanedLabels {
		labels[key] = "true"
	}
	node := &v1.Node{Name: "node1", Labels: labels}
	fakeClient := fake.NewSimpleClientset(node)

	c := &Controller{config: &Configuration{KubeClient: fakeClient}}
	pn := &kubeovnv1.ProviderNetwork{
		Name: pnName,
		Spec: kubeovnv1.ProviderNetworkSpec{DefaultInterface: "eth0"},
	}

	_ = c.cleanProviderNetwork(pn, node)

	var patchFound bool
	for _, action := range fakeClient.Actions() {
		pa, ok := action.(k8stesting.PatchAction)
		if !ok {
			continue
		}
		patchFound = true
		patchLabels := parsePatchLabels(t, pa.GetPatch())
		for _, key := range expectedCleanedLabels {
			val, exists := patchLabels[key]
			require.True(t, exists,
				"cleanProviderNetwork should clean label %s (consistent with handleDeleteProviderNetwork)", key)
			require.Nil(t, val,
				"label %s should be set to null (removal)", key)
		}
	}
	require.True(t, patchFound, "expected at least one PatchAction to be recorded")
}

func TestRecordProviderNetworkErrUsesHostNetworkPod(t *testing.T) {
	t.Parallel()

	pnName := "test-pn"
	errKey := fmt.Sprintf(util.ProviderNetworkErrMessageTemplate, pnName)

	tests := []struct {
		name        string
		annotations map[string]string
		errMsg      string
		expected    map[string]string
		expectPatch bool
	}{
		{
			name:        "record error",
			errMsg:      "failed to add nic eth1 to external bridge br-test-pn",
			expected:    map[string]string{errKey: "failed to add nic eth1 to external bridge br-test-pn"},
			expectPatch: true,
		},
		{
			name:        "clear error",
			annotations: map[string]string{errKey: "old error"},
			expected:    map[string]string{},
			expectPatch: true,
		},
		{
			name:        "unchanged error",
			annotations: map[string]string{errKey: "same error"},
			errMsg:      "same error",
			expected:    map[string]string{errKey: "same error"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pod := &v1.Pod{
				Name:        "kube-ovn-cni-test",
				Namespace:   "kube-system",
				Annotations: tt.annotations,
				Spec:        v1.PodSpec{NodeName: "test-node", HostNetwork: true},
			}
			fakeClient := fake.NewSimpleClientset(pod)
			// Same content as the daemon's pod informer, which filters out hostNetwork pods.
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			c := &Controller{
				config:     &Configuration{KubeClient: fakeClient, PodName: pod.Name, PodNamespace: pod.Namespace},
				podsLister: listerv1.NewPodLister(indexer),
			}

			c.recordProviderNetworkErr(pnName, tt.errMsg)

			var patched bool
			for _, action := range fakeClient.Actions() {
				if _, ok := action.(k8stesting.PatchAction); ok {
					patched = true
				}
			}
			require.Equal(t, tt.expectPatch, patched)

			got, err := fakeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
			require.NoError(t, err)
			annotations := got.Annotations
			if annotations == nil {
				annotations = map[string]string{}
			}
			require.Equal(t, tt.expected, annotations)
		})
	}
}
