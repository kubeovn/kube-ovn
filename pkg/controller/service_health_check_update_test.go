package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

// A cloud provider may turn off a RouterLBRule health check without changing its backends.
// The annotation change alone must reach the VIP reconcile that updates the NB health check.
func Test_enqueueUpdateServiceHealthCheckChange(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"false", "true", ""} {
		t.Run(value, func(t *testing.T) {
			oldValue := "true"
			if value == "true" {
				oldValue = "false"
			}
			oldSvc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default", Name: "rlr-web", ResourceVersion: "1",
					Annotations: map[string]string{util.RouterLBRuleVipsAnnotation: "192.0.2.10", util.ServiceHealthCheck: oldValue},
				},
				Spec: v1.ServiceSpec{ClusterIP: v1.ClusterIPNone},
			}
			current := oldSvc.DeepCopy()
			current.ResourceVersion = "2"
			current.Annotations[util.ServiceHealthCheck] = value
			c := &Controller{
				config:                        &Configuration{EnableOvnLB: true},
				updateServiceQueue:            newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil),
				addOrUpdateEndpointSliceQueue: newTypedRateLimitingQueue[string]("UpdateEndpointSlice", nil),
			}
			t.Cleanup(c.updateServiceQueue.ShutDown)
			t.Cleanup(c.addOrUpdateEndpointSliceQueue.ShutDown)
			c.enqueueUpdateService(oldSvc, current)
			require.Equal(t, 1, c.updateServiceQueue.Len())
			require.Equal(t, 1, c.addOrUpdateEndpointSliceQueue.Len())
			key, shutdown := c.addOrUpdateEndpointSliceQueue.Get()
			require.False(t, shutdown)
			require.Equal(t, "default/rlr-web", key)
			c.addOrUpdateEndpointSliceQueue.Done(key)
		})
	}
}
