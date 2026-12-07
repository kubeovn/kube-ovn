package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// newActiveBackupTestPod returns an initialized, running and ready gateway replica created
// age ago on node, with address ip.
func newActiveBackupTestPod(name, node, ip string, age time.Duration) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
			Labels:            map[string]string{util.VpcNatGatewayLabel: "true"},
			Annotations:       map[string]string{util.VpcNatGatewayInitAnnotation: "true"},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			PodIPs:     []corev1.PodIP{{IP: ip}},
		},
	}
}

func newActiveBackupTestGateway(mode kubeovnv1.VpcNatGatewayHAMode) *kubeovnv1.VpcNatGateway {
	return &kubeovnv1.VpcNatGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw"},
		Spec:       kubeovnv1.VpcNatGatewaySpec{Replicas: 2, HAMode: mode},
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
	assert.Empty(t, natGwPolicyNextHops(newActiveBackupTestGateway(kubeovnv1.VpcNatGatewayHAModeActiveBackup), nextHops, nil),
		"ActiveBackup without an active replica routes nowhere")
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
