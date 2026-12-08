package controller

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/keymutex"
	"sigs.k8s.io/network-policy-api/apis/v1beta1"
	cnplister "sigs.k8s.io/network-policy-api/pkg/client/listers/apis/v1beta1"

	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
)

func TestCnpRejectsUnsupportedRulesBeforeOVNChanges(t *testing.T) {
	for _, tt := range []struct {
		name      string
		protocols []v1beta1.ClusterNetworkPolicyProtocol
		peers     []v1beta1.ClusterNetworkPolicyEgressPeer
		wantError string
	}{
		{
			name:      "disabled DNS resolver",
			peers:     []v1beta1.ClusterNetworkPolicyEgressPeer{{DomainNames: []v1beta1.DomainName{"example.test."}}},
			wantError: "DNSNameResolver is disabled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeController(t)
			c := fake.fakeController
			c.config.EnableDNSNameResolver = false
			c.cnpKeyMutex = keymutex.NewHashed(1)
			c.anpPrioNameMap = map[int32]string{55: "existing"}
			c.cnpPriorityByName = map[string]cnpPriorityEntry{"existing": {tier: v1beta1.AdminTier, priority: 55}}
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			policy := &v1beta1.ClusterNetworkPolicy{
				Name: "existing",
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier: v1beta1.AdminTier, Priority: 56,
					Subject: v1beta1.ClusterNetworkPolicySubject{Namespaces: &metav1.LabelSelector{}},
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{{
						Action: v1beta1.ClusterNetworkPolicyRuleActionDeny,
						From:   []v1beta1.ClusterNetworkPolicyIngressPeer{{Namespaces: &metav1.LabelSelector{}}},
					}},
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{{
						Action: v1beta1.ClusterNetworkPolicyRuleActionAccept, Protocols: tt.protocols, To: tt.peers,
					}},
				},
			}
			require.NoError(t, indexer.Add(policy))
			c.cnpsLister = cnplister.NewClusterNetworkPolicyLister(indexer)
			// No OVN expectations: rejection must precede changes to either direction.
			require.ErrorContains(t, c.handleAddCnp(policy.Name), tt.wantError)
			require.Equal(t, map[int32]string{55: "existing"}, c.anpPrioNameMap)
			require.Equal(t, cnpPriorityEntry{tier: v1beta1.AdminTier, priority: 55}, c.cnpPriorityByName["existing"])
		})
	}
}

func TestCnpAllowsSamePriorityCnp(t *testing.T) {
	fake := newFakeController(t)
	c := fake.fakeController
	c.anpPrioNameMap = make(map[int32]string)
	c.cnpPriorityByName = make(map[string]cnpPriorityEntry)
	existing := &v1beta1.ClusterNetworkPolicy{
		Name: "existing",
		Spec: v1beta1.ClusterNetworkPolicySpec{
			Tier:     v1beta1.AdminTier,
			Priority: 10,
		},
	}
	require.NoError(t, c.updateCnpPriorityMapEntries(existing))

	candidate := &v1beta1.ClusterNetworkPolicy{
		Name: "candidate",
		Spec: v1beta1.ClusterNetworkPolicySpec{
			Tier:     v1beta1.AdminTier,
			Priority: 10,
		},
	}
	require.NoError(t, c.validateCnpConfig(candidate))
}

func TestCnpPriorityMapRestoresSharedPriorityAfterDelete(t *testing.T) {
	fake := newFakeController(t)
	c := fake.fakeController
	c.anpPrioNameMap = map[int32]string{10: "first"}
	c.cnpPriorityByName = map[string]cnpPriorityEntry{
		"first":  {tier: v1beta1.AdminTier, priority: 10},
		"second": {tier: v1beta1.AdminTier, priority: 10},
	}

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	first := &v1beta1.ClusterNetworkPolicy{
		Name: "first",
		Spec: v1beta1.ClusterNetworkPolicySpec{Tier: v1beta1.AdminTier, Priority: 10},
	}
	second := &v1beta1.ClusterNetworkPolicy{
		Name: "second",
		Spec: v1beta1.ClusterNetworkPolicySpec{Tier: v1beta1.AdminTier, Priority: 10},
	}
	require.NoError(t, indexer.Add(first))
	require.NoError(t, indexer.Add(second))
	c.cnpsLister = cnplister.NewClusterNetworkPolicyLister(indexer)

	// Reprocessing the second policy must preserve the shared priority entry.
	require.NoError(t, c.updateCnpPriorityMapEntries(second))
	require.Equal(t, "second", c.anpPrioNameMap[10])

	// The informer may already show a pending priority update while the update worker has not reconciled it.
	updatedFirst := first.DeepCopy()
	updatedFirst.Spec.Priority = 12
	updatedFirst.Spec.Tier = v1beta1.BaselineTier
	require.NoError(t, indexer.Update(updatedFirst))

	// The informer removes the object before the delete queue handles it. The
	// remaining CNP must become the representative for the last reconciled priority.
	deleted := second.DeepCopy()
	deleted.Spec.Priority = 11
	require.NoError(t, indexer.Update(deleted))
	require.NoError(t, indexer.Delete(deleted))
	require.NoError(t, c.removeCnpPriorityMapEntry(deleted.Name))
	require.Equal(t, "first", c.anpPrioNameMap[10])
	require.Equal(t, cnpPriorityEntry{tier: v1beta1.AdminTier, priority: 10}, c.cnpPriorityByName[first.Name])
	require.NotContains(t, c.cnpPriorityByName, second.Name)
	candidate := first.DeepCopy()
	candidate.Name = "candidate"
	require.NoError(t, c.validateCnpConfig(candidate))

	require.NoError(t, indexer.Delete(first))
	require.NoError(t, c.removeCnpPriorityMapEntry(first.Name))
	require.NotContains(t, c.anpPrioNameMap, int32(10))
}

func TestCnpDeleteReleasesLastReconciledPriority(t *testing.T) {
	for _, tier := range []v1beta1.Tier{v1beta1.AdminTier, v1beta1.BaselineTier} {
		t.Run(string(tier), func(t *testing.T) {
			fake := newFakeController(t)
			c := fake.fakeController
			c.cnpKeyMutex = keymutex.NewHashed(1)
			c.anpPrioNameMap = make(map[int32]string)
			c.cnpPriorityByName = make(map[string]cnpPriorityEntry)
			c.bnpPrioNameMap = make(map[int32]string)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			c.cnpsLister = cnplister.NewClusterNetworkPolicyLister(indexer)

			original := &v1beta1.ClusterNetworkPolicy{
				Name: "original",
				Spec: v1beta1.ClusterNetworkPolicySpec{Tier: v1beta1.AdminTier, Priority: 10},
			}
			require.NoError(t, indexer.Add(original))
			require.NoError(t, c.updateCnpPriorityMapEntries(original))

			deleted := original.DeepCopy()
			deleted.Spec.Tier = tier
			deleted.Spec.Priority = 11
			require.NoError(t, indexer.Update(deleted))
			require.NoError(t, indexer.Delete(deleted))
			// The queued update observes NotFound and leaves the last reconciled index intact.
			require.NoError(t, c.handleAddCnp(deleted.Name))

			fake.expectCnpDelete(original.Name)
			require.NoError(t, c.handleDeleteCnp(deleted))

			require.NotContains(t, c.anpPrioNameMap, int32(10))
			require.NotContains(t, c.cnpPriorityByName, original.Name)

			candidate := original.DeepCopy()
			candidate.Name = "candidate"
			candidate.UID = "candidate-uid"
			require.NoError(t, indexer.Add(candidate))
			fake.expectEmptyCnpReconcile(candidate.Name, nil)
			require.NoError(t, c.handleAddCnp(candidate.Name))
			require.Equal(t, candidate.Name, c.anpPrioNameMap[10])
			require.Equal(t, candidate.UID, c.cnpPriorityByName[candidate.Name].uid)
		})
	}
}

func TestCnpPriorityCleanupPreservesSameNameAnp(t *testing.T) {
	c := &Controller{
		anpPrioNameMap:    map[int32]string{10: "shared"},
		anpNamePrioMap:    map[string]int32{"shared": 10},
		cnpPriorityByName: map[string]cnpPriorityEntry{"shared": {uid: "cnp", tier: v1beta1.AdminTier, priority: 10}},
	}

	require.NoError(t, c.removeCnpPriorityMapEntry("shared"))
	require.Empty(t, c.cnpPriorityByName)
	require.Equal(t, map[int32]string{10: "shared"}, c.anpPrioNameMap)
	require.Equal(t, map[string]int32{"shared": 10}, c.anpNamePrioMap)
}

func TestCnpEnqueueUpdateRecreatesPolicyOnUIDChange(t *testing.T) {
	c := &Controller{
		addCnpQueue:    workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		deleteCnpQueue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[*v1beta1.ClusterNetworkPolicy]()),
	}
	t.Cleanup(c.addCnpQueue.ShutDown)
	t.Cleanup(c.deleteCnpQueue.ShutDown)
	old := &v1beta1.ClusterNetworkPolicy{
		Name: "example", UID: "old",
		Spec: v1beta1.ClusterNetworkPolicySpec{Tier: v1beta1.AdminTier, Priority: 10},
	}
	replacement := old.DeepCopy()
	replacement.UID = "new"

	c.enqueueUpdateCnp(old, replacement)
	require.Equal(t, 1, c.deleteCnpQueue.Len())
	deleted, shutdown := c.deleteCnpQueue.Get()
	defer c.deleteCnpQueue.Done(deleted)
	require.False(t, shutdown)
	require.Same(t, old, deleted)
	require.Equal(t, 1, c.addCnpQueue.Len())
	added, shutdown := c.addCnpQueue.Get()
	defer c.addCnpQueue.Done(added)
	require.False(t, shutdown)
	require.Equal(t, replacement.Name, added)
}

func TestCnpDeleteDuringSameNameRecreation(t *testing.T) {
	for _, tt := range []struct {
		name  string
		apply bool
		fail  bool
	}{
		{name: "before replacement reconcile"},
		{name: "after failed replacement reconcile", fail: true},
		{name: "after successful replacement reconcile", apply: true},
		{name: "after successful replacement reconcile and failed update", apply: true, fail: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeController(t)
			c := fake.fakeController
			c.cnpKeyMutex = keymutex.NewHashed(1)
			c.anpPrioNameMap = map[int32]string{10: "example"}
			c.bnpPrioNameMap = make(map[int32]string)
			c.cnpPriorityByName = map[string]cnpPriorityEntry{
				"example": {uid: "old", tier: v1beta1.AdminTier, priority: 10, applied: true},
			}
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			c.cnpsLister = cnplister.NewClusterNetworkPolicyLister(indexer)
			deleted := &v1beta1.ClusterNetworkPolicy{
				Name: "example", UID: "old",
				Spec: v1beta1.ClusterNetworkPolicySpec{Tier: v1beta1.AdminTier, Priority: 10},
			}
			replacement := deleted.DeepCopy()
			replacement.UID = "new"
			replacement.Spec.Tier = v1beta1.BaselineTier
			replacement.Spec.Priority = 20
			require.NoError(t, indexer.Add(replacement))

			if tt.apply {
				fake.expectEmptyCnpReconcile(replacement.Name, nil)
				require.NoError(t, c.handleAddCnp(replacement.Name))
			}
			if tt.fail {
				ovnErr := errors.New("read port group for egress ACLs failed")
				fake.expectEmptyCnpReconcile(replacement.Name, ovnErr)
				require.ErrorIs(t, c.handleAddCnp(replacement.Name), ovnErr)
			}
			if !tt.apply {
				fake.expectCnpDelete(deleted.Name)
			}
			require.NoError(t, c.handleDeleteCnp(deleted))
			require.NotContains(t, c.anpPrioNameMap, int32(10))
			if tt.apply || tt.fail {
				require.Equal(t, replacement.Name, c.bnpPrioNameMap[20])
				require.Equal(t, cnpPriorityEntry{
					uid: replacement.UID, tier: v1beta1.BaselineTier, priority: 20, applied: tt.apply,
				}, c.cnpPriorityByName[replacement.Name])
			}
			if !tt.apply {
				fake.expectEmptyCnpReconcile(replacement.Name, nil)
				require.NoError(t, c.handleAddCnp(replacement.Name))
				// A retried delete cannot undo the replacement's successful reconcile.
				require.NoError(t, c.handleDeleteCnp(deleted))
				require.Equal(t, replacement.Name, c.bnpPrioNameMap[20])
			}
		})
	}
}

func TestCnpAppliesWithoutDomainsWhenResolverListFails(t *testing.T) {
	fake := newFakeController(t)
	c := fake.fakeController
	client := kubeovnfake.NewSimpleClientset()
	listErr := errors.New("list DNSNameResolvers failed")
	client.PrependReactor("list", "dnsnameresolvers", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, listErr
	})
	c.config.KubeOvnClient = client
	c.config.EnableDNSNameResolver = true
	c.cnpKeyMutex = keymutex.NewHashed(1)
	c.anpPrioNameMap = make(map[int32]string)
	c.cnpPriorityByName = make(map[string]cnpPriorityEntry)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c.cnpsLister = cnplister.NewClusterNetworkPolicyLister(indexer)
	cnp := &v1beta1.ClusterNetworkPolicy{
		Name: "example", UID: "policy",
		Spec: v1beta1.ClusterNetworkPolicySpec{Tier: v1beta1.AdminTier, Priority: 10},
	}
	require.NoError(t, indexer.Add(cnp))

	fake.expectEmptyCnpReconcile(cnp.Name, nil)
	require.ErrorIs(t, c.handleAddCnp(cnp.Name), listErr)
	require.True(t, c.cnpPriorityByName[cnp.Name].applied)
}

func (fake *fakeController) expectEmptyCnpReconcile(name string, egressErr error) {
	fake.mockOvnClient.EXPECT().CreatePortGroup(name, map[string]string{clusterNetworkPolicyKey: name}).Return(nil)
	fake.mockOvnClient.EXPECT().PortGroupSetPorts(name, nil).Return(nil)
	fake.mockOvnClient.EXPECT().ListPortGroups(gomock.Any()).Return(nil, nil)
	fake.mockOvnClient.EXPECT().ListAddressSets(gomock.Any()).Return(nil, nil).Times(2)
	pg := &ovnnb.PortGroup{Name: name}
	gomock.InOrder(
		fake.mockOvnClient.EXPECT().GetPortGroup(name, false).Return(pg, nil),
		fake.mockOvnClient.EXPECT().GetPortGroup(name, false).Return(pg, egressErr),
	)
}

func (fake *fakeController) expectCnpDelete(name string) {
	fake.mockOvnClient.EXPECT().DeletePortGroup(name).Return(nil)
	fake.mockOvnClient.EXPECT().ListPortGroups(gomock.Any()).Return(nil, nil)
	fake.mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{clusterNetworkPolicyKey: name + "/ingress"}).Return(nil)
	fake.mockOvnClient.EXPECT().DeleteAddressSets(map[string]string{clusterNetworkPolicyKey: name + "/egress"}).Return(nil)
}
