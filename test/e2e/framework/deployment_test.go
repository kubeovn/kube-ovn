package framework

import (
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestDeploymentClientSetScaleRetriesConflict(t *testing.T) {
	clientSet := fake.NewClientset()
	var gets, updates int
	clientSet.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" {
			return false, nil, nil
		}
		gets++
		return true, &autoscalingv1.Scale{
			ResourceVersion: strconv.Itoa(gets),
			Spec:            autoscalingv1.ScaleSpec{Replicas: 2},
		}, nil
	})
	clientSet.PrependReactor("update", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" {
			return false, nil, nil
		}
		updates++
		if updates == 1 {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "test", errors.New("object has been modified"))
		}
		scale := action.(ktesting.UpdateAction).GetObject().(*autoscalingv1.Scale)
		require.Equal(t, "2", scale.ResourceVersion)
		require.Equal(t, int32(0), scale.Spec.Replicas)
		return true, scale, nil
	})

	client := NewDeploymentClient(clientSet, "default")
	require.NoError(t, client.SetScaleContext(t.Context(), "test", 0))
	require.Equal(t, 2, gets)
	require.Equal(t, 2, updates)
}
