package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestGenerateStaticEndpointSlices(t *testing.T) {
	service := &corev1.Service{
		Name: "slr-static", Namespace: "default", UID: types.UID("service-uid"),
	}
	ports := []staticEndpointSlicePort{{Name: "dns", Protocol: "UDP", TargetPort: 5353}}

	endpointSlices, err := generateStaticEndpointSlices(service, []string{"10.0.0.2", "fd00::2", "10.0.0.3"}, ports)
	require.NoError(t, err)
	require.Len(t, endpointSlices, 2)

	byFamily := make(map[discoveryv1.AddressType]*discoveryv1.EndpointSlice, len(endpointSlices))
	for _, endpointSlice := range endpointSlices {
		byFamily[endpointSlice.AddressType] = endpointSlice
		assert.LessOrEqual(t, len(endpointSlice.Name), staticEndpointSliceNameMaxLen)
		assert.Equal(t, staticEndpointSliceManagedBy, endpointSlice.Labels[discoveryv1.LabelManagedBy])
		assert.Equal(t, service.Name, endpointSlice.Labels[discoveryv1.LabelServiceName])
		require.Len(t, endpointSlice.OwnerReferences, 1)
		assert.Equal(t, service.UID, endpointSlice.OwnerReferences[0].UID)
		assert.True(t, *endpointSlice.OwnerReferences[0].Controller)
		assert.Nil(t, endpointSlice.OwnerReferences[0].BlockOwnerDeletion)
		require.Len(t, endpointSlice.Ports, 1)
		assert.Equal(t, "dns", *endpointSlice.Ports[0].Name)
		assert.Equal(t, corev1.ProtocolUDP, *endpointSlice.Ports[0].Protocol)
		assert.Equal(t, int32(5353), *endpointSlice.Ports[0].Port)
	}

	require.Contains(t, byFamily, discoveryv1.AddressTypeIPv4)
	assert.Equal(t, []string{"10.0.0.2"}, byFamily[discoveryv1.AddressTypeIPv4].Endpoints[0].Addresses)
	assert.Equal(t, []string{"10.0.0.3"}, byFamily[discoveryv1.AddressTypeIPv4].Endpoints[1].Addresses)
	require.Contains(t, byFamily, discoveryv1.AddressTypeIPv6)
	assert.Equal(t, []string{"fd00::2"}, byFamily[discoveryv1.AddressTypeIPv6].Endpoints[0].Addresses)
	for _, endpointSlice := range endpointSlices {
		for _, endpoint := range endpointSlice.Endpoints {
			require.NotNil(t, endpoint.Conditions.Ready)
			assert.True(t, *endpoint.Conditions.Ready)
			assert.Nil(t, endpoint.TargetRef)
		}
	}
}

func TestGenerateStaticEndpointSlicesChunksEndpoints(t *testing.T) {
	service := &corev1.Service{Name: "rlr-chunked", Namespace: "default"}
	endpointIPs := make([]string, 205)
	for i := range endpointIPs {
		endpointIPs[i] = fmt.Sprintf("10.0.%d.%d", i/254, i%254+1)
	}

	endpointSlices, err := generateStaticEndpointSlices(service, endpointIPs, nil)
	require.NoError(t, err)
	require.Len(t, endpointSlices, 3)
	assert.Len(t, endpointSlices[0].Endpoints, 100)
	assert.Len(t, endpointSlices[1].Endpoints, 100)
	assert.Len(t, endpointSlices[2].Endpoints, 5)
	assert.NotEqual(t, endpointSlices[0].Name, endpointSlices[1].Name)
	assert.NotEqual(t, endpointSlices[1].Name, endpointSlices[2].Name)
}

func TestReconcileStaticEndpointSlices(t *testing.T) {
	service := &corev1.Service{Name: "slr-static", Namespace: "default", UID: types.UID("service-uid")}
	unrelated := &discoveryv1.EndpointSlice{
		Name:      "unrelated",
		Namespace: service.Namespace,
		Labels: map[string]string{
			discoveryv1.LabelServiceName: service.Name,
			discoveryv1.LabelManagedBy:   "another-controller",
		},
		AddressType: discoveryv1.AddressTypeIPv4,
	}
	legacyEndpoints := &corev1.Endpoints{Name: service.Name, Namespace: service.Namespace}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services:       []*corev1.Service{service},
		EndpointSlices: []*discoveryv1.EndpointSlice{unrelated},
	})
	require.NoError(t, err)
	_, err = fc.kubeClient.CoreV1().Endpoints(service.Namespace).Create(context.Background(), legacyEndpoints, metav1.CreateOptions{})
	require.NoError(t, err)
	firstReconcileAction := len(fc.kubeClient.Actions())

	ports := []staticEndpointSlicePort{{Name: "http", Protocol: "TCP", TargetPort: 8080}}
	require.NoError(t, fc.fakeController.reconcileStaticEndpointSlices(service, []string{"10.0.0.2"}, ports))

	managed := listStaticEndpointSlices(t, fc, service)
	require.Len(t, managed, 1)
	created := managed[0]
	created.Labels["custom"] = "keep"
	created.Annotations = map[string]string{"custom": "keep"}
	_, err = fc.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Update(context.Background(), created, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, fc.fakeController.reconcileStaticEndpointSlices(service, []string{"10.0.0.9"}, ports))
	managed = listStaticEndpointSlices(t, fc, service)
	require.Len(t, managed, 1)
	assert.Equal(t, created.Name, managed[0].Name)
	assert.Equal(t, []string{"10.0.0.9"}, managed[0].Endpoints[0].Addresses)
	assert.Equal(t, "keep", managed[0].Labels["custom"])
	assert.Equal(t, "keep", managed[0].Annotations["custom"])

	require.NoError(t, fc.fakeController.reconcileStaticEndpointSlices(service, nil, ports))
	assert.Empty(t, listStaticEndpointSlices(t, fc, service))
	for _, action := range fc.kubeClient.Actions()[firstReconcileAction:] {
		if action.GetResource().Resource != "endpoints" {
			continue
		}
		assert.NotContains(t, []string{"get", "create", "update"}, action.GetVerb(), "legacy Endpoints must only be deleted")
	}
	_, err = fc.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Get(context.Background(), unrelated.Name, metav1.GetOptions{})
	require.NoError(t, err)
	_, err = fc.kubeClient.CoreV1().Endpoints(service.Namespace).Get(context.Background(), service.Name, metav1.GetOptions{})
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestGenerateStaticEndpointSlicesRejectsInvalidIP(t *testing.T) {
	service := &corev1.Service{Name: "slr-static", Namespace: "default"}
	_, err := generateStaticEndpointSlices(service, []string{"not-an-ip"}, nil)
	require.ErrorContains(t, err, "invalid endpoint IP")
}

func TestReconcileStaticEndpointSlicesKeepsSelectorServiceEndpoints(t *testing.T) {
	service := &corev1.Service{
		Name: "slr-selected", Namespace: "default",
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "backend"}},
	}
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	_, err = fc.kubeClient.CoreV1().Endpoints(service.Namespace).Create(context.Background(), &corev1.Endpoints{
		Name: service.Name, Namespace: service.Namespace,
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	require.NoError(t, fc.fakeController.reconcileStaticEndpointSlices(service, nil, nil))
	_, err = fc.kubeClient.CoreV1().Endpoints(service.Namespace).Get(context.Background(), service.Name, metav1.GetOptions{})
	require.NoError(t, err)
}

func listStaticEndpointSlices(t *testing.T, fc *fakeController, service *corev1.Service) []*discoveryv1.EndpointSlice {
	t.Helper()
	list, err := fc.kubeClient.DiscoveryV1().EndpointSlices(service.Namespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var result []*discoveryv1.EndpointSlice
	for i := range list.Items {
		endpointSlice := &list.Items[i]
		if endpointSlice.Labels[discoveryv1.LabelServiceName] == service.Name &&
			endpointSlice.Labels[discoveryv1.LabelManagedBy] == staticEndpointSliceManagedBy {
			result = append(result, endpointSlice)
		}
	}
	return result
}
