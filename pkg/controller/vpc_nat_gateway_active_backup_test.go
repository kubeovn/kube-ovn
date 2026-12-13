package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// newActiveBackupTestPod returns an initialized, running and ready gateway replica created
// age ago on node, with address ip.
func newActiveBackupTestPod(name, node, ip string, age time.Duration) *corev1.Pod {
	return &corev1.Pod{
		Name:              name,
		CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
		Labels:            map[string]string{util.VpcNatGatewayLabel: "true"},
		Annotations:       map[string]string{util.VpcNatGatewayInitAnnotation: "true"},
		Spec:              corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			PodIPs:     []corev1.PodIP{{IP: ip}},
		},
	}
}

func newActiveBackupTestGateway(mode kubeovnv1.VpcNatGatewayHAMode) *kubeovnv1.VpcNatGateway {
	return &kubeovnv1.VpcNatGateway{
		Name: "gw",
		Spec: kubeovnv1.VpcNatGatewaySpec{Replicas: 2, HAMode: mode},
	}
}

func TestElectNatGwActivePod(t *testing.T) {
	oldest := func() *corev1.Pod { return newActiveBackupTestPod("a", "node-a", "10.0.0.10", 3*time.Hour) }
	middle := func() *corev1.Pod { return newActiveBackupTestPod("b", "node-b", "10.0.0.11", 2*time.Hour) }
	youngest := func() *corev1.Pod { return newActiveBackupTestPod("c", "node-c", "10.0.0.12", time.Hour) }
	active := func(pod *corev1.Pod) *corev1.Pod {
		pod.Annotations[util.VpcNatGatewayActiveAnnotation] = "true"
		return pod
	}
	notReady := func(pod *corev1.Pod) *corev1.Pod {
		pod.Status.Conditions[0].Status = corev1.ConditionFalse
		return pod
	}
	terminating := func(pod *corev1.Pod) *corev1.Pod {
		pod.DeletionTimestamp = new(metav1.Now())
		return pod
	}
	notInitialized := func(pod *corev1.Pod) *corev1.Pod {
		delete(pod.Annotations, util.VpcNatGatewayInitAnnotation)
		return pod
	}

	tests := []struct {
		name     string
		pods     []*corev1.Pod
		bfdUp    set.Set[string]
		expected string
	}{
		{"oldest healthy replica is elected", []*corev1.Pod{youngest(), oldest(), middle()}, nil, "a"},
		{"healthy active replica is kept", []*corev1.Pod{oldest(), active(youngest())}, nil, "c"},
		{"unready active replica is replaced", []*corev1.Pod{notReady(active(oldest())), youngest(), middle()}, nil, "b"},
		{"terminating replica is skipped", []*corev1.Pod{terminating(oldest()), youngest()}, nil, "c"},
		{"uninitialized replica is skipped", []*corev1.Pod{notInitialized(oldest()), youngest()}, nil, "c"},
		{"active replica down over BFD is replaced", []*corev1.Pod{active(oldest()), youngest()}, set.Of("10.0.0.12"), "c"},
		{"replica never seen up over BFD is skipped", []*corev1.Pod{oldest(), youngest()}, set.Of[string](), ""},
		{"no healthy replica", []*corev1.Pod{notReady(oldest())}, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			elected := electNatGwActivePod(tt.pods, tt.bfdUp)
			if tt.expected == "" {
				assert.Nil(t, elected)
				return
			}
			if assert.NotNil(t, elected) {
				assert.Equal(t, tt.expected, elected.Name)
			}
		})
	}
}

func TestNatGwPolicyNextHops(t *testing.T) {
	nextHops := map[string]string{"node-a": "10.0.0.10", "node-b": "10.0.0.11"}
	active := newActiveBackupTestPod("b", "node-b", "10.0.0.11", time.Hour)

	assert.Equal(t, nextHops, natGwPolicyNextHops(newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveActive), nextHops, active),
		"ActiveActive routes to every replica")
	assert.Equal(t, map[string]string{"node-b": "10.0.0.11"},
		natGwPolicyNextHops(newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup), nextHops, active),
		"ActiveBackup routes to the active replica alone")
	assert.Equal(t, nextHops, natGwPolicyNextHops(newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup), nextHops, nil),
		"ActiveBackup without an active replica routes to every replica, so that OVN probes them over BFD")
}

func TestNatGwActivePodName(t *testing.T) {
	standby := newActiveBackupTestPod("a", "node-a", "10.0.0.10", 2*time.Hour)
	active := newActiveBackupTestPod("b", "node-b", "10.0.0.11", time.Hour)
	active.Annotations[util.VpcNatGatewayActiveAnnotation] = "true"
	pods := []*corev1.Pod{standby, active}

	assert.Equal(t, "b", natGwActivePodName(newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup), pods))
	assert.Empty(t, natGwActivePodName(newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveActive), pods),
		"a leftover role is not reported once the gateway is ActiveActive")

	active.DeletionTimestamp = new(metav1.Now())
	assert.Empty(t, natGwActivePodName(newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup), pods),
		"a terminating replica is not reported as active")
}

func TestGetNatGwNextHops(t *testing.T) {
	ready := newActiveBackupTestPod("a", "node-a", "10.0.0.10", time.Hour)
	unready := newActiveBackupTestPod("b", "node-b", "10.0.0.11", time.Hour)
	unready.Status.Conditions[0].Status = corev1.ConditionFalse
	uninitialized := newActiveBackupTestPod("c", "node-c", "10.0.0.12", time.Hour)
	delete(uninitialized.Annotations, util.VpcNatGatewayInitAnnotation)
	pods := []*corev1.Pod{ready, unready, uninitialized}

	gw := newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveActive)
	nextHops, err := getNatGwNextHops(gw, pods)
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"node-a": "10.0.0.10", "node-c": "10.0.0.12"}, nextHops,
		"without BFD the ready replicas are routed to")

	gw.Spec.BFD.Enabled = true
	nextHops, err = getNatGwNextHops(gw, pods)
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"node-a": "10.0.0.10", "node-b": "10.0.0.11"}, nextHops,
		"with BFD the initialized replicas are routed to whatever their readiness, BFD judges them")
}

// newActiveBackupTestController returns a fake controller holding the given gateway replicas and
// no EIP, so that the role transitions run without executing anything in the replicas.
func newActiveBackupTestController(t *testing.T, pods ...*corev1.Pod) *Controller {
	for _, pod := range pods {
		pod.Namespace = metav1.NamespaceSystem
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: pods})
	require.NoError(t, err)
	return fake.fakeController
}

// natGwTestRoles returns the role and deletion cost annotations of the stored replicas.
func natGwTestRoles(t *testing.T, c *Controller, pods ...*corev1.Pod) map[string][2]string {
	roles := make(map[string][2]string, len(pods))
	for _, pod := range pods {
		stored, err := c.config.KubeClient.CoreV1().Pods(pod.Namespace).Get(t.Context(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		roles[pod.Name] = [2]string{stored.Annotations[util.VpcNatGatewayActiveAnnotation], stored.Annotations[corev1.PodDeletionCost]}
	}
	return roles
}

func TestSetNatGwRole(t *testing.T) {
	pod := newActiveBackupTestPod("a", "node-a", "10.0.0.10", time.Hour)
	c := newActiveBackupTestController(t, pod)

	require.NoError(t, c.setNatGwRole(pod, natGwRoleActive))
	assert.Equal(t, map[string][2]string{"a": {"true", natGwActiveDeletionCost}}, natGwTestRoles(t, c, pod),
		"the active replica is the last one the ReplicaSet deletes")
	assert.True(t, isNatGwActivePod(pod), "the role is reflected on the given Pod")

	require.NoError(t, c.setNatGwRole(pod, natGwRoleStandby))
	assert.Equal(t, map[string][2]string{"a": {"false", ""}}, natGwTestRoles(t, c, pod))
	assert.True(t, natGwPodHasRole(pod))
	assert.NotContains(t, pod.Annotations, corev1.PodDeletionCost)

	require.NoError(t, c.setNatGwRole(pod, ""))
	assert.Equal(t, map[string][2]string{"a": {"", ""}}, natGwTestRoles(t, c, pod))
	assert.False(t, natGwPodHasRole(pod))
}

func TestNatGwActiveBackupTransitions(t *testing.T) {
	oldest := newActiveBackupTestPod("a", "node-a", "10.0.0.10", 2*time.Hour)
	youngest := newActiveBackupTestPod("b", "node-b", "10.0.0.11", time.Hour)
	pending := newActiveBackupTestPod("c", "node-c", "10.0.0.12", time.Minute)
	delete(pending.Annotations, util.VpcNatGatewayInitAnnotation)
	pods := []*corev1.Pod{youngest, oldest, pending}
	c := newActiveBackupTestController(t, pods...)
	activeBackup := newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup)
	activeActive := newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveActive)

	// ActiveActive without any role left: nothing to restore
	active, err := c.reconcileNatGwActiveBackup(activeActive, pods)
	require.NoError(t, err)
	assert.Nil(t, active)
	require.NoError(t, c.demoteNatGwStandbyPods(activeActive, pods, active))
	assert.Equal(t, map[string][2]string{"a": {}, "b": {}, "c": {}}, natGwTestRoles(t, c, pods...))

	// Switch to ActiveBackup: the oldest replica is elected, the initialized standby is demoted
	active, err = c.reconcileNatGwActiveBackup(activeBackup, pods)
	require.NoError(t, err)
	require.Equal(t, oldest, active)
	assert.Equal(t, map[string][2]string{"a": {"true", natGwActiveDeletionCost}, "b": {}, "c": {}}, natGwTestRoles(t, c, pods...),
		"the standby keeps its EIPs until the routes moved")
	require.NoError(t, c.demoteNatGwStandbyPods(activeBackup, pods, active))
	assert.Equal(t, map[string][2]string{"a": {"true", natGwActiveDeletionCost}, "b": {"false", ""}, "c": {}}, natGwTestRoles(t, c, pods...),
		"a replica that is not initialized yet holds no EIP and is left alone")

	// The active replica goes away: the standby takes over
	oldest.DeletionTimestamp = new(metav1.Now())
	active, err = c.reconcileNatGwActiveBackup(activeBackup, pods)
	require.NoError(t, err)
	require.Equal(t, youngest, active)
	require.NoError(t, c.demoteNatGwStandbyPods(activeBackup, pods, active))
	assert.Equal(t, [2]string{"true", natGwActiveDeletionCost}, natGwTestRoles(t, c, youngest)["b"])

	// The new active replica goes away as well before the switch back to ActiveActive: the role
	// left on the former standby still triggers the restoration, which clears every role
	youngest.DeletionTimestamp = new(metav1.Now())
	survivor := newActiveBackupTestPod("d", "node-d", "10.0.0.13", time.Minute)
	survivor.Namespace = metav1.NamespaceSystem
	survivor.Annotations[util.VpcNatGatewayActiveAnnotation] = natGwRoleStandby
	_, err = c.config.KubeClient.CoreV1().Pods(survivor.Namespace).Create(t.Context(), survivor, metav1.CreateOptions{})
	require.NoError(t, err)
	pods = []*corev1.Pod{survivor, pending}
	active, err = c.reconcileNatGwActiveBackup(activeActive, pods)
	require.NoError(t, err)
	assert.Nil(t, active)
	assert.Equal(t, map[string][2]string{"d": {}, "c": {}}, natGwTestRoles(t, c, pods...))
}

func TestNatGwStandbyNextHops(t *testing.T) {
	nextHops := map[string]string{"node-a": "10.0.0.5", "node-b": "10.0.0.6"}
	require.Equal(t, map[string]string{"node-a": "10.0.0.5"}, natGwStandbyNextHops(nextHops, map[string]string{"node-b": "10.0.0.6"}))
	require.Empty(t, natGwStandbyNextHops(nextHops, nextHops))
	require.Empty(t, natGwStandbyNextHops(nil, nil))
}

// TestVpcNatGatewayOVNRoutesStandbyProbing checks that every replica of an ActiveBackup gateway
// is a next hop of a policy, so that OVN probes it over BFD, across failovers and mode changes.
func TestVpcNatGatewayOVNRoutesStandbyProbing(t *testing.T) {
	client := newInMemoryOVNNbClient(t)
	c := &Controller{OVNNbClient: client, OVNNbTables: client}
	const vpc, bfdLrp, bfdIP = "vpc1", "bfd@vpc1", "10.255.255.255"
	require.NoError(t, client.CreateLogicalRouter(vpc))
	gw := &kubeovnv1.VpcNatGateway{
		Name: "gw1",
		Spec: kubeovnv1.VpcNatGatewaySpec{
			Vpc: vpc, Replicas: 2, HAMode: kubeovnv1.VpcNatGatewayHAModeActiveBackup,
			BFD: kubeovnv1.VpcNatGatewayBFDConfig{Enabled: true, MinTX: 100, MinRX: 100, Multiplier: 3},
		},
	}
	cidrs := []string{"10.200.0.0/24"}
	all := map[string]string{"node-a": "10.200.0.5", "node-b": "10.200.0.6"}
	externalIDs := map[string]string{ovs.ExternalIDVpcNatGateway: gw.Name, "af": "4"}

	type state struct{ main, standby, drop []string }
	nextHopsAt := func(priority int) []string {
		policies, err := client.ListLogicalRouterPolicies(vpc, priority, externalIDs, false)
		require.NoError(t, err)
		if len(policies) == 0 {
			return nil
		}
		require.Len(t, policies, 1)
		hops := slices.Sorted(slices.Values(policies[0].Nexthops))
		if hops == nil {
			hops = []string{}
		}
		return hops
	}
	current := func() state {
		return state{
			main:    nextHopsAt(util.NatGatewayPolicyPriority),
			standby: nextHopsAt(util.NatGatewayStandbyPolicyPriority),
			drop:    nextHopsAt(util.NatGatewayDropPolicyPriority),
		}
	}
	reconcile := func(nextHops, policyNextHops map[string]string, want state) {
		t.Helper()
		require.NoError(t, c.reconcileVpcNatGatewayOVNRoutesAF(gw, 4, bfdLrp, bfdIP, cidrs, nextHops, policyNextHops))
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			assert.Equal(ct, want, current())
		}, 2*time.Second, time.Millisecond)
	}

	// ActiveBackup: the traffic goes to the active replica, the standby one is probed only
	reconcile(all, map[string]string{"node-b": "10.200.0.6"},
		state{main: []string{"10.200.0.6"}, standby: []string{"10.200.0.5"}, drop: []string{}})
	bfds, err := client.FindBFD(externalIDs)
	require.NoError(t, err)
	require.Len(t, bfds, 2, "every replica keeps its BFD session")
	standby, err := client.ListLogicalRouterPolicies(vpc, util.NatGatewayStandbyPolicyPriority, externalIDs, false)
	require.NoError(t, err)
	require.Len(t, standby, 1)
	require.ElementsMatch(t, []string{bfds[0].UUID, bfds[1].UUID}, standby[0].BFDSessions,
		"OVN probes the standby replica through the BFD sessions of the standby policy")

	// Failover
	reconcile(all, map[string]string{"node-a": "10.200.0.5"},
		state{main: []string{"10.200.0.5"}, standby: []string{"10.200.0.6"}, drop: []string{}})

	// ActiveActive: every replica carries traffic
	gw.Spec.HAMode = kubeovnv1.VpcNatGatewayHAModeActiveActive
	reconcile(all, all, state{main: []string{"10.200.0.5", "10.200.0.6"}, drop: []string{}})

	// BFD disabled: no drop policy, so no standby policy either
	gw.Spec.HAMode = kubeovnv1.VpcNatGatewayHAModeActiveBackup
	gw.Spec.BFD.Enabled = false
	reconcile(all, map[string]string{"node-b": "10.200.0.6"}, state{main: []string{"10.200.0.6"}})

	// Gateway deletion: everything is cleaned up
	gw.Spec.BFD.Enabled = true
	reconcile(all, map[string]string{"node-b": "10.200.0.6"},
		state{main: []string{"10.200.0.6"}, standby: []string{"10.200.0.5"}, drop: []string{}})
	reconcile(nil, nil, state{})
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		bfds, err := client.FindBFD(externalIDs)
		assert.NoError(ct, err)
		assert.Empty(ct, bfds)
	}, 2*time.Second, time.Millisecond)
}

// natGwExecRecorder records the gateway script commands run in the replicas, and fails them in
// the replicas listed in failing.
type natGwExecRecorder struct {
	mu       sync.Mutex
	calls    []string
	failing  set.Set[string]
	executed chan struct{}
}

func (r *natGwExecRecorder) exec(pod *corev1.Pod, operation string, rules []string) error {
	r.mu.Lock()
	r.calls = append(r.calls, fmt.Sprintf("%s %s %s", pod.Name, operation, strings.Join(rules, ",")))
	r.mu.Unlock()
	if r.executed != nil {
		r.executed <- struct{}{}
	}
	if r.failing != nil && r.failing.Contains(pod.Name) {
		return errors.New("replica unreachable")
	}
	return nil
}

func (r *natGwExecRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.calls
	r.calls = nil
	return calls
}

// newActiveBackupEipTestController returns a fake controller holding the given gateway replicas,
// the gateway and one of its EIPs, whose script commands are recorded.
func newActiveBackupEipTestController(t *testing.T, gw *kubeovnv1.VpcNatGateway, pods ...*corev1.Pod) (*Controller, *natGwExecRecorder) {
	t.Helper()
	for _, pod := range pods {
		pod.Namespace = metav1.NamespaceSystem
		pod.Labels["app"] = util.GenNatGwName(gw.Name)
	}
	fake, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Pods:           pods,
		VpcNatGateways: []*kubeovnv1.VpcNatGateway{gw},
		Subnets:        []*kubeovnv1.Subnet{{Name: "ext", Spec: kubeovnv1.SubnetSpec{CIDRBlock: "192.0.2.0/24"}}},
		IptablesEips: []*kubeovnv1.IptablesEIP{{
			Name:   "eip",
			Spec:   kubeovnv1.IptablesEIPSpec{NatGwDp: gw.Name, ExternalSubnet: "ext", V4ip: "192.0.2.10"},
			Status: kubeovnv1.IptablesEIPStatus{IP: "192.0.2.10", Ready: true},
		}},
	})
	require.NoError(t, err)
	recorder := &natGwExecRecorder{}
	fake.fakeController.natGwExecHook = recorder.exec
	return fake.fakeController, recorder
}

func TestNatGwActiveBackupEipMoves(t *testing.T) {
	const eip = "192.0.2.10/24"
	a := newActiveBackupTestPod("a", "node-a", "10.0.0.10", 2*time.Hour)
	b := newActiveBackupTestPod("b", "node-b", "10.0.0.11", time.Hour)
	pods := []*corev1.Pod{a, b}
	gw := newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup)
	c, recorder := newActiveBackupEipTestController(t, gw, pods...)
	reconcile := func() {
		t.Helper()
		active, err := c.reconcileNatGwActiveBackup(gw, pods)
		require.NoError(t, err)
		require.NoError(t, c.demoteNatGwStandbyPods(gw, pods, active))
	}

	// From ActiveActive, both replicas held the EIP and answered ARP for it: the oldest one is
	// elected and announces the EIP again once the other one released it
	reconcile()
	assert.Equal(t, []string{"a eip-add " + eip, "b eip-del " + eip, "a eip-garp " + eip}, recorder.take())

	// Steady state: the active replica is made sure to hold the EIP, the standby not to, and
	// nothing is announced
	reconcile()
	assert.Equal(t, []string{"a eip-add " + eip, "b eip-del " + eip}, recorder.take())

	// Failover: the new active replica takes the EIP before the former one releases it, then
	// announces it again, as the former one may have answered ARP requests meanwhile
	a.Status.Conditions[0].Status = corev1.ConditionFalse
	reconcile()
	assert.Equal(t, []string{"b eip-add " + eip, "a eip-del " + eip, "b eip-garp " + eip}, recorder.take())
	assert.Equal(t, map[string][2]string{"a": {"false", ""}, "b": {"true", natGwActiveDeletionCost}}, natGwTestRoles(t, c, pods...))

	// Failover to a replica while the former active one cannot release the EIP: it is fenced,
	// and the EIP is announced again all the same
	a.Status.Conditions[0].Status = corev1.ConditionTrue
	b.Status.Conditions[0].Status = corev1.ConditionFalse
	recorder.failing = set.Of("b")
	reconcile()
	assert.Equal(t, []string{"a eip-add " + eip, "b eip-del " + eip, "a eip-garp " + eip}, recorder.take())
	_, err := c.config.KubeClient.CoreV1().Pods(b.Namespace).Get(t.Context(), b.Name, metav1.GetOptions{})
	assert.True(t, k8serrors.IsNotFound(err), "the former active replica is fenced")
}

func TestCreateEipInPodFollowsActiveReplica(t *testing.T) {
	const eip = "192.0.2.20/24"
	a := newActiveBackupTestPod("a", "node-a", "10.0.0.10", 2*time.Hour)
	b := newActiveBackupTestPod("b", "node-b", "10.0.0.11", time.Hour)
	a.Annotations[util.VpcNatGatewayActiveAnnotation] = natGwRoleActive
	b.Annotations[util.VpcNatGatewayActiveAnnotation] = natGwRoleStandby
	gw := newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup)
	c, recorder := newActiveBackupEipTestController(t, gw, a, b)

	// The EIP goes to the active replica alone
	require.NoError(t, c.createEipInPod(gw.Name, eip, metav1.NamespaceSystem))
	assert.Equal(t, []string{"a eip-add " + eip}, recorder.take())

	// A failover in progress holds the role lock: the EIP is added once it is over, to the
	// replica that is active then, never to the former one
	locked, release := make(chan struct{}), make(chan struct{})
	failover := make(chan error)
	go func() {
		failover <- c.withNatGwRoleLock(gw.Name, func() error {
			close(locked)
			<-release
			if err := c.setNatGwRole(a, natGwRoleStandby); err != nil {
				return err
			}
			return c.setNatGwRole(b, natGwRoleActive)
		})
	}()
	<-locked
	recorder.executed = make(chan struct{}, 1)
	added := make(chan error)
	go func() { added <- c.createEipInPod(gw.Name, eip, metav1.NamespaceSystem) }()
	select {
	case <-recorder.executed:
		t.Fatal("the EIP was added during the failover")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-failover)
	require.NoError(t, <-added)
	assert.Equal(t, []string{"b eip-add " + eip}, recorder.take())
}

func TestCreateEipInPodActiveActive(t *testing.T) {
	const eip = "192.0.2.20/24"
	a := newActiveBackupTestPod("a", "node-a", "10.0.0.10", 2*time.Hour)
	b := newActiveBackupTestPod("b", "node-b", "10.0.0.11", time.Hour)
	// A role left from ActiveBackup mode, before the restoration: the mode decides, not the role
	b.Annotations[util.VpcNatGatewayActiveAnnotation] = natGwRoleStandby
	gw := newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveActive)
	c, recorder := newActiveBackupEipTestController(t, gw, a, b)

	require.NoError(t, c.createEipInPod(gw.Name, eip, metav1.NamespaceSystem))
	assert.ElementsMatch(t, []string{"a eip-add " + eip, "b eip-add " + eip}, recorder.take())
}

func TestEnqueueNatGwActiveBackup(t *testing.T) {
	for _, mode := range []kubeovnv1.VpcNatGatewayHAMode{kubeovnv1.VpcNatGatewayHAModeActiveBackup, kubeovnv1.VpcNatGatewayHAModeActiveActive} {
		t.Run(string(mode), func(t *testing.T) {
			gw := newActiveBackupTestGateway(mode)
			c, _ := newActiveBackupEipTestController(t, gw)
			c.enqueueNatGwActiveBackup(gw.Name)
			c.enqueueNatGwActiveBackup("unknown")
			want := 0
			if mode == kubeovnv1.VpcNatGatewayHAModeActiveBackup {
				want = 1
			}
			assert.Equal(t, want, c.addOrUpdateVpcNatGatewayQueue.Len())
		})
	}
}
