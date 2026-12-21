package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	staticEndpointSliceManagedBy    = "kube-ovn-controller"
	staticEndpointSliceMaxEndpoints = 100
	staticEndpointSliceNameMaxLen   = 63
)

type staticEndpointSlicePort struct {
	Name       string
	Protocol   string
	TargetPort int32
}

func (c *Controller) reconcileStaticEndpointSlices(service *corev1.Service, endpointIPs []string, ports []staticEndpointSlicePort) error {
	desired, err := generateStaticEndpointSlices(service, endpointIPs, ports)
	if err != nil {
		return fmt.Errorf("generate static EndpointSlices for service %s/%s: %w", service.Namespace, service.Name, err)
	}

	selector := labels.Set{
		discoveryv1.LabelServiceName: service.Name,
		discoveryv1.LabelManagedBy:   staticEndpointSliceManagedBy,
	}.AsSelector().String()
	endpointSlices, err := c.config.KubeClient.DiscoveryV1().EndpointSlices(service.Namespace).List(
		context.Background(), metav1.ListOptions{LabelSelector: selector},
	)
	if err != nil {
		return fmt.Errorf("list static EndpointSlices for service %s/%s: %w", service.Namespace, service.Name, err)
	}

	existing := make(map[string]*discoveryv1.EndpointSlice, len(endpointSlices.Items))
	for i := range endpointSlices.Items {
		endpointSlice := &endpointSlices.Items[i]
		existing[endpointSlice.Name] = endpointSlice
	}
	desiredNames := make(map[string]struct{}, len(desired))
	for _, endpointSlice := range desired {
		desiredNames[endpointSlice.Name] = struct{}{}
		current := existing[endpointSlice.Name]
		if current == nil {
			if _, err := c.config.KubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Create(context.Background(), endpointSlice, metav1.CreateOptions{}); err != nil {
				return fmt.Errorf("create static EndpointSlice %s/%s: %w", service.Namespace, endpointSlice.Name, err)
			}
			continue
		}

		updated := current.DeepCopy()
		updated.AddressType = endpointSlice.AddressType
		updated.Endpoints = endpointSlice.Endpoints
		updated.Ports = endpointSlice.Ports
		if updated.Labels == nil {
			updated.Labels = make(map[string]string, len(endpointSlice.Labels))
		}
		maps.Copy(updated.Labels, endpointSlice.Labels)
		updated.OwnerReferences = endpointSlice.OwnerReferences
		if reflect.DeepEqual(current.Labels, updated.Labels) &&
			reflect.DeepEqual(current.OwnerReferences, updated.OwnerReferences) &&
			reflect.DeepEqual(current.AddressType, updated.AddressType) &&
			reflect.DeepEqual(current.Endpoints, updated.Endpoints) &&
			reflect.DeepEqual(current.Ports, updated.Ports) {
			continue
		}
		if _, err := c.config.KubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Update(context.Background(), updated, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("update static EndpointSlice %s/%s: %w", service.Namespace, endpointSlice.Name, err)
		}
	}

	for name := range existing {
		if _, ok := desiredNames[name]; ok {
			continue
		}
		if err := c.config.KubeClient.DiscoveryV1().EndpointSlices(service.Namespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("delete stale static EndpointSlice %s/%s: %w", service.Namespace, name, err)
		}
	}

	// Endpoints written by older releases are left behind after an in-place
	// upgrade. Remove them after the replacement EndpointSlices are in place so
	// the mirroring controller cannot continue producing duplicate backends.
	// Selector-based Services continue to use the Kubernetes-managed Endpoints
	// object as well as selector-managed EndpointSlices.
	if !serviceHasSelector(service) {
		if err := c.config.KubeClient.CoreV1().Endpoints(service.Namespace).Delete(context.Background(), service.Name, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("delete legacy Endpoints for service %s/%s: %w", service.Namespace, service.Name, err)
		}
	}
	return nil
}

func generateStaticEndpointSlices(service *corev1.Service, endpointIPs []string, ports []staticEndpointSlicePort) ([]*discoveryv1.EndpointSlice, error) {
	if service == nil {
		return nil, errors.New("service is nil")
	}

	endpointsByAddressType := map[discoveryv1.AddressType][]string{
		discoveryv1.AddressTypeIPv4: nil,
		discoveryv1.AddressTypeIPv6: nil,
	}
	for _, endpointIP := range endpointIPs {
		ip := net.ParseIP(strings.TrimSpace(endpointIP))
		if ip == nil {
			return nil, fmt.Errorf("invalid endpoint IP %q", endpointIP)
		}
		addressType := discoveryv1.AddressTypeIPv6
		if ip.To4() != nil {
			addressType = discoveryv1.AddressTypeIPv4
		}
		endpointsByAddressType[addressType] = append(endpointsByAddressType[addressType], ip.String())
	}

	endpointPorts := make([]discoveryv1.EndpointPort, 0, len(ports))
	for _, port := range ports {
		targetPort := port.TargetPort
		protocol := corev1.ProtocolTCP
		if port.Protocol != "" {
			protocol = corev1.Protocol(port.Protocol)
		}
		endpointPort := discoveryv1.EndpointPort{
			Protocol: &protocol,
			Port:     &targetPort,
		}
		if port.Name != "" {
			name := port.Name
			endpointPort.Name = &name
		}
		endpointPorts = append(endpointPorts, endpointPort)
	}

	var endpointSlices []*discoveryv1.EndpointSlice
	for _, addressType := range []discoveryv1.AddressType{discoveryv1.AddressTypeIPv4, discoveryv1.AddressTypeIPv6} {
		addresses := endpointsByAddressType[addressType]
		for start, index := 0, 0; start < len(addresses); start, index = start+staticEndpointSliceMaxEndpoints, index+1 {
			end := min(start+staticEndpointSliceMaxEndpoints, len(addresses))
			endpoints := make([]discoveryv1.Endpoint, 0, end-start)
			for _, address := range addresses[start:end] {
				ready := true
				endpoints = append(endpoints, discoveryv1.Endpoint{
					Addresses:  []string{address},
					Conditions: discoveryv1.EndpointConditions{Ready: &ready},
				})
			}
			ownerReferences := staticEndpointSliceOwnerReferences(service)
			endpointSlices = append(endpointSlices, &discoveryv1.EndpointSlice{
				Name:            staticEndpointSliceName(service.Name, addressType, index),
				Namespace:       service.Namespace,
				Labels:          staticEndpointSliceLabels(service),
				OwnerReferences: ownerReferences,
				AddressType:     addressType,
				Endpoints:       endpoints,
				Ports:           append([]discoveryv1.EndpointPort(nil), endpointPorts...),
			})
		}
	}
	return endpointSlices, nil
}

func staticEndpointSliceLabels(service *corev1.Service) map[string]string {
	return map[string]string{
		discoveryv1.LabelServiceName: service.Name,
		discoveryv1.LabelManagedBy:   staticEndpointSliceManagedBy,
	}
}

func staticEndpointSliceOwnerReferences(service *corev1.Service) []metav1.OwnerReference {
	if service.UID == "" {
		return nil
	}
	controller := true
	return []metav1.OwnerReference{{
		APIVersion: corev1.SchemeGroupVersion.String(),
		Kind:       "Service",
		Name:       service.Name,
		UID:        service.UID,
		Controller: &controller,
	}}
}

func staticEndpointSliceName(serviceName string, addressType discoveryv1.AddressType, index int) string {
	sum := sha256.Sum256([]byte(serviceName))
	family := strings.ToLower(string(addressType))
	suffix := fmt.Sprintf("-%s-%s-%06d", hex.EncodeToString(sum[:6]), family, index)
	prefixLength := min(len(serviceName), staticEndpointSliceNameMaxLen-len(suffix))
	prefix := strings.TrimRight(serviceName[:prefixLength], "-.")
	if prefix == "" {
		prefix = "service"
	}
	return prefix + suffix
}
