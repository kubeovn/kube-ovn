package security

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSelectActiveOVNControllerPods(t *testing.T) {
	t.Parallel()

	pods := []corev1.Pod{
		{Name: "old-node1", Spec: corev1.PodSpec{NodeName: "node1"}},
		{Name: "new-node1", Spec: corev1.PodSpec{NodeName: "node1"}},
		{Name: "active-node2", Spec: corev1.PodSpec{NodeName: "node2"}},
	}
	owners := map[string]bool{"new-node1": true, "active-node2": true}
	active, err := selectActiveOVNControllerPods(pods, func(pod corev1.Pod) (bool, error) {
		return owners[pod.Name], nil
	})
	if err != nil {
		t.Fatalf("select active owners: %v", err)
	}
	var names []string
	for _, pod := range active {
		names = append(names, pod.Name)
	}
	slices.Sort(names)
	if want := []string{"active-node2", "new-node1"}; !slices.Equal(names, want) {
		t.Fatalf("active owners = %v, want %v", names, want)
	}

	if _, err := selectActiveOVNControllerPods(pods, func(corev1.Pod) (bool, error) {
		return false, nil
	}); err == nil {
		t.Fatal("expected an error when no controller owner is active")
	}
	if _, err := selectActiveOVNControllerPods(pods, func(pod corev1.Pod) (bool, error) {
		return pod.Spec.NodeName == "node1", nil
	}); err == nil {
		t.Fatal("expected an error when a node has multiple controller owners")
	}
}

func TestActiveOVSControllerContinuity(t *testing.T) {
	t.Parallel()

	initial := map[string]map[string]int32{"initial-pod": {}}
	if activeOVSControllerContinuity([]corev1.Pod{{Name: "replacement"}}, initial) {
		t.Fatal("all-replacement surge must not prove live TLS reload")
	}
	if !activeOVSControllerContinuity([]corev1.Pod{{Name: "initial-pod"}}, initial) {
		t.Fatal("an initial active controller must retain identity continuity")
	}
}

func TestRestoreKubeOVNTLSStateWaitsForStability(t *testing.T) {
	t.Parallel()

	var steps []string
	restoreKubeOVNTLSState(
		func() { steps = append(steps, "restore") },
		func() { steps = append(steps, "projection") },
		func() { steps = append(steps, "ovn-central") },
		func() { steps = append(steps, "ovs-ovn") },
		func() { steps = append(steps, "connectivity") },
	)

	want := []string{"restore", "projection", "ovn-central", "ovs-ovn", "connectivity"}
	if !slices.Equal(steps, want) {
		t.Fatalf("unexpected TLS restoration steps: got %v, want %v", steps, want)
	}
}

func TestTLSExecArgsSelectsOVNControllerContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pod  corev1.Pod
		want []string
	}{
		{
			name: "split ovs-ovn pod",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "ovs-ovn-node"},
				Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "ovs-vswitchd"},
					{Name: "ovsdb-server"},
					{Name: "ovn-controller"},
				}},
			},
			want: []string{"exec", "ovs-ovn-node", "-c", "ovn-controller", "--", "/bin/sh", "-c", "true"},
		},
		{
			name: "single container pod",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "ovn-central"},
				Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "ovn-central"},
				}},
			},
			want: []string{"exec", "ovn-central", "--", "/bin/sh", "-c", "true"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tlsExecArgs(tt.pod, "/bin/sh", "-c", "true"); !slices.Equal(got, tt.want) {
				t.Fatalf("tlsExecArgs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTLSCommandContainerSelectsLegacySupervisor(t *testing.T) {
	t.Parallel()

	split := corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{Name: "ovs-vswitchd"},
		{Name: "ovsdb-server"},
		{Name: "ovn-controller"},
	}}}
	if got := tlsCommandContainerForLegacy(split, false); got != "ovn-controller" {
		t.Fatalf("new image container = %q, want ovn-controller", got)
	}
	if got := tlsCommandContainerForLegacy(split, true); got != "ovs-vswitchd" {
		t.Fatalf("legacy compatibility container = %q, want ovs-vswitchd", got)
	}

	legacy := corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "openvswitch"}}}}
	if got := tlsCommandContainerForLegacy(legacy, true); got != "" {
		t.Fatalf("single-container legacy pod should use default container, got %q", got)
	}
	for output, want := range map[string]string{"present\n": "ovn-controller", "absent\n": "ovs-vswitchd"} {
		got, err := tlsCommandContainerFromProbe(split, output)
		if err != nil {
			t.Fatalf("probe output %q: %v", output, err)
		}
		if got != want {
			t.Fatalf("probe output %q selected %q, want %q", output, got, want)
		}
	}
	if _, err := tlsCommandContainerFromProbe(split, "garbled"); err == nil {
		t.Fatal("unexpected probe output must not be treated as a legacy image")
	}
}
