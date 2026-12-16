package security

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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
