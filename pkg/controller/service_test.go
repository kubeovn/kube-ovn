package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/keymutex"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnsb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func Test_getVipIps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		svc      *v1.Service
		expected []string
	}{
		{
			name: "annotation with single IPv4",
			svc: &v1.Service{
				Annotations: map[string]string{
					util.SwitchLBRuleVipsAnnotation: "10.0.0.1",
				},
			},
			expected: []string{"10.0.0.1"},
		},
		{
			name: "annotation with dual-stack IPs",
			svc: &v1.Service{
				Annotations: map[string]string{
					util.SwitchLBRuleVipsAnnotation: "10.0.0.1,fd00::1",
				},
			},
			expected: []string{"10.0.0.1", "fd00::1"},
		},
		{
			name: "annotation with empty value should return no IPs",
			svc: &v1.Service{
				Annotations: map[string]string{
					util.SwitchLBRuleVipsAnnotation: "",
				},
			},
			expected: nil,
		},
		{
			name: "annotation with trailing comma should filter empty elements",
			svc: &v1.Service{
				Annotations: map[string]string{
					util.SwitchLBRuleVipsAnnotation: "10.0.0.1,",
				},
			},
			expected: []string{"10.0.0.1"},
		},
		{
			name: "annotation with leading comma should filter empty elements",
			svc: &v1.Service{
				Annotations: map[string]string{
					util.SwitchLBRuleVipsAnnotation: ",10.0.0.1",
				},
			},
			expected: []string{"10.0.0.1"},
		},
		{
			name: "no annotation falls back to ClusterIPs",
			svc: &v1.Service{
				Annotations: map[string]string{},
				Spec: v1.ServiceSpec{
					ClusterIP:  "10.96.0.1",
					ClusterIPs: []string{"10.96.0.1"},
				},
			},
			expected: []string{"10.96.0.1"},
		},
		{
			name: "no annotation with external IP from subnet",
			svc: &v1.Service{
				Annotations: map[string]string{
					util.ServiceExternalIPFromSubnetAnnotation: "external-subnet",
				},
				Spec: v1.ServiceSpec{
					ClusterIP:  "10.96.0.1",
					ClusterIPs: []string{"10.96.0.1"},
				},
				Status: v1.ServiceStatus{
					LoadBalancer: v1.LoadBalancerStatus{
						Ingress: []v1.LoadBalancerIngress{
							{IP: "192.168.1.1"},
						},
					},
				},
			},
			expected: []string{"10.96.0.1", "192.168.1.1"},
		},
		{
			name: "no annotation with empty ingress IP should be filtered",
			svc: &v1.Service{
				Annotations: map[string]string{
					util.ServiceExternalIPFromSubnetAnnotation: "external-subnet",
				},
				Spec: v1.ServiceSpec{
					ClusterIP:  "10.96.0.1",
					ClusterIPs: []string{"10.96.0.1"},
				},
				Status: v1.ServiceStatus{
					LoadBalancer: v1.LoadBalancerStatus{
						Ingress: []v1.LoadBalancerIngress{
							{IP: "192.168.1.1"},
							{IP: ""},
							{Hostname: "lb.example.com"},
						},
					},
				},
			},
			expected: []string{"10.96.0.1", "192.168.1.1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := getVipIps(tt.svc)
			require.Equal(t, tt.expected, got)
		})
	}
}

func TestHandleDeleteServiceRuleServiceUsesScopedLoadBalancer(t *testing.T) {
	svc := &v1.Service{
		Name:      "slr-rule1",
		Namespace: metav1.NamespaceDefault,
		UID:       types.UID("rule-uid"),
		Annotations: map[string]string{
			util.SwitchLBRuleVipsAnnotation: "10.0.0.10",
		},
		Spec: v1.ServiceSpec{
			ClusterIP: "None",
			Ports:     []v1.ServicePort{{Protocol: v1.ProtocolTCP, Port: 80}},
		},
	}
	setServiceScopedLBOwner(svc, switchLBRuleLBOwnerKind, "rule1", "rule-uid")
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*v1.Service{svc}})
	require.NoError(t, err)
	fakeController.fakeController.svcKeyMutex = keymutex.NewHashed(0)
	fakeController.mockOvnClient.EXPECT().DeleteLoadBalancers(gomock.Any()).Return(nil)

	err = fakeController.fakeController.handleDeleteService(&vpcService{
		Protocol: v1.ProtocolTCP,
		Vpc:      "vpc1",
		Vips:     []string{"10.0.0.10:80"},
		Svc:      svc,
	})
	require.NoError(t, err)
}

func TestHandleDeleteServiceLegacyRuleAnnotationSkipsFixedLoadBalancer(t *testing.T) {
	svc := &v1.Service{
		Name:      "rlr-rule1",
		Namespace: metav1.NamespaceDefault,
		Annotations: map[string]string{
			util.RouterLBRuleVipsAnnotation: "192.0.2.10",
		},
		Spec: v1.ServiceSpec{
			ClusterIP: "None",
			Ports:     []v1.ServicePort{{Protocol: v1.ProtocolTCP, Port: 80}},
		},
	}
	fakeController, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*v1.Service{svc}})
	require.NoError(t, err)
	fakeController.fakeController.svcKeyMutex = keymutex.NewHashed(0)

	err = fakeController.fakeController.handleDeleteService(&vpcService{
		Protocol: v1.ProtocolTCP,
		Vpc:      "vpc1",
		Vips:     []string{"192.0.2.10:80"},
		Svc:      svc,
	})
	require.NoError(t, err)
}

func TestHandleDeleteServiceSkipsMissingFixedLoadBalancer(t *testing.T) {
	svc := &v1.Service{
		Name:      "lb-svc",
		Namespace: metav1.NamespaceDefault,
		Spec: v1.ServiceSpec{
			Type:      v1.ServiceTypeLoadBalancer,
			ClusterIP: "10.96.0.10",
			Ports:     []v1.ServicePort{{Protocol: v1.ProtocolTCP, Port: 80}},
		},
	}
	fakeController, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	fakeController.fakeController.svcKeyMutex = keymutex.NewHashed(0)
	fakeController.fakeController.config.EnableOvnLB = true

	vpcLB := fakeController.fakeController.GenVpcLoadBalancer("vpc1")
	fakeController.mockOvnClient.EXPECT().LoadBalancerExists(vpcLB.TCPLoadBalancer).Return(false, nil)
	fakeController.mockOvnClient.EXPECT().LoadBalancerExists(vpcLB.TCPSessLoadBalancer).Return(false, nil)

	err = fakeController.fakeController.handleDeleteService(&vpcService{
		Protocol: v1.ProtocolTCP,
		Vpc:      "vpc1",
		Vips:     []string{"10.96.0.10:80"},
		Svc:      svc,
	})
	require.NoError(t, err)
}

func Test_enqueueServiceUsesSelectedLoadBalancerMode(t *testing.T) {
	t.Parallel()

	newController := func(config *Configuration) *Controller {
		return &Controller{
			config:                        config,
			addServiceQueue:               newTypedRateLimitingQueue[string]("AddService", nil),
			deleteServiceQueue:            newTypedRateLimitingQueue[*vpcService]("DeleteService", nil),
			updateServiceQueue:            newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil),
			addOrUpdateEndpointSliceQueue: newTypedRateLimitingQueue[string]("UpdateEndpointSlice", nil),
		}
	}

	svc := &v1.Service{
		Name:      "svc",
		Namespace: metav1.NamespaceDefault,
		Spec: v1.ServiceSpec{
			ClusterIP:  "10.96.0.10",
			ClusterIPs: []string{"10.96.0.10"},
			Ports:      []v1.ServicePort{{Name: "tcp", Port: 80, Protocol: v1.ProtocolTCP}},
		},
	}
	updatedSvc := svc.DeepCopy()
	updatedSvc.ResourceVersion = "2"
	updatedSvc.Spec.Ports[0].Port = 8080

	eps := &discoveryv1.EndpointSlice{
		Name:      "svc-abc12",
		Namespace: metav1.NamespaceDefault,
		Labels:    map[string]string{discoveryv1.LabelServiceName: "svc"},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.16.0.2"}}},
	}
	updatedEps := eps.DeepCopy()
	updatedEps.ResourceVersion = "2"

	enqueueAll := func(c *Controller) {
		c.enqueueAddService(svc)
		c.enqueueUpdateService(svc, updatedSvc)
		c.enqueueDeleteService(svc)
		c.enqueueAddEndpointSlice(eps)
		c.enqueueUpdateEndpointSlice(eps, updatedEps)
		c.enqueueDeleteEndpointSlice(eps)
	}

	t.Run("all disabled skips enqueueing", func(t *testing.T) {
		t.Parallel()
		c := newController(&Configuration{})
		enqueueAll(c)
		require.Zero(t, c.addServiceQueue.Len())
		require.Zero(t, c.deleteServiceQueue.Len())
		require.Zero(t, c.updateServiceQueue.Len())
		require.Zero(t, c.addOrUpdateEndpointSliceQueue.Len())
	})

	t.Run("OVN mode enqueues only OVN work", func(t *testing.T) {
		t.Parallel()
		c := newController(&Configuration{EnableOvnLB: true})
		enqueueAll(c)
		require.Zero(t, c.addServiceQueue.Len())
		require.Equal(t, 1, c.deleteServiceQueue.Len())
		require.Equal(t, 1, c.updateServiceQueue.Len())
		// the same service key from the service/endpointSlice events is deduplicated
		require.Equal(t, 1, c.addOrUpdateEndpointSliceQueue.Len())
	})

	t.Run("Pod LB feature also enqueues OVN work", func(t *testing.T) {
		t.Parallel()
		c := newController(&Configuration{EnableOvnLB: true, EnablePodLbSvc: true})
		enqueueAll(c)
		require.Equal(t, 1, c.addServiceQueue.Len())
		require.Equal(t, 1, c.deleteServiceQueue.Len())
		require.Equal(t, 1, c.updateServiceQueue.Len())
		require.Equal(t, 1, c.addOrUpdateEndpointSliceQueue.Len())
	})

	t.Run("gateway mode enqueues only gateway work", func(t *testing.T) {
		t.Parallel()
		c := newController(&Configuration{EnableGwNftableLbSvc: true})
		c.addOrUpdateGwNftableLbSvcQueue = newTypedRateLimitingQueue[string]("GwNftableLbService", nil)
		t.Cleanup(c.addOrUpdateGwNftableLbSvcQueue.ShutDown)
		enqueueAll(c)
		require.Zero(t, c.addServiceQueue.Len())
		require.Zero(t, c.deleteServiceQueue.Len())
		require.Zero(t, c.updateServiceQueue.Len())
		require.Equal(t, 1, c.addOrUpdateGwNftableLbSvcQueue.Len())
		require.Zero(t, c.addOrUpdateEndpointSliceQueue.Len())
	})
}

func Test_enqueueUpdateServiceSkipsIrrelevantUpdates(t *testing.T) {
	t.Parallel()

	newController := func() *Controller {
		return &Controller{
			config:             &Configuration{EnableOvnLB: true},
			updateServiceQueue: newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil),
		}
	}

	baseSvc := &v1.Service{
		Name:            "svc",
		Namespace:       metav1.NamespaceDefault,
		ResourceVersion: "1",
		Spec: v1.ServiceSpec{
			ClusterIP:  "10.96.0.10",
			ClusterIPs: []string{"10.96.0.10"},
			Ports:      []v1.ServicePort{{Name: "tcp", Port: 80, Protocol: v1.ProtocolTCP}},
		},
	}

	tests := []struct {
		name      string
		mutateOld func(svc *v1.Service)
		mutate    func(svc *v1.Service)
		enqueued  bool
	}{
		{
			name: "third-party annotation churn is skipped",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{"third-party/annotation": "changed"}
			},
			enqueued: false,
		},
		{
			name: "status-only update is skipped",
			mutate: func(svc *v1.Service) {
				svc.Status.Conditions = []metav1.Condition{{Type: "Foo", Status: metav1.ConditionTrue}}
			},
			enqueued: false,
		},
		{
			name: "managed ingress update skips the service worker",
			mutateOld: func(svc *v1.Service) {
				svc.Finalizers = []string{util.KubeOVNControllerFinalizer}
				svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.10"}}
			},
			mutate: func(svc *v1.Service) {
				svc.Finalizers = []string{util.KubeOVNControllerFinalizer}
			},
			enqueued: false,
		},
		{
			name: "port change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Spec.Ports[0].Port = 8080
			},
			enqueued: true,
		},
		{
			name: "vpc annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{util.VpcAnnotation: "custom-vpc"}
			},
			enqueued: true,
		},
		{
			name: "logical router annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{util.LogicalRouterAnnotation: "custom-vpc"}
			},
			enqueued: true,
		},
		{
			name: "logical switch annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{util.LogicalSwitchAnnotation: "custom-subnet"}
			},
			enqueued: true,
		},
		{
			name: "switch lb rule vip annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{util.SwitchLBRuleVipsAnnotation: "10.0.0.1"}
			},
			enqueued: true,
		},
		{
			// The nftable LB service feature is driven by these two annotations, so a change to
			// them has to reconcile even when nothing else about the Service changed: that is all
			// a ClusterIP Service does when it opts in or out.
			name: "nftable lb gateway annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{util.VpcNatGatewayAnnotation: "gw0"}
			},
			enqueued: true,
		},
		{
			name: "nftable lb eip annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{util.EipAnnotation: "eip0"}
			},
			enqueued: true,
		},
		{
			name: "topology mode annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{v1.AnnotationTopologyMode: "Auto"}
			},
			enqueued: true,
		},
		{
			name: "legacy topology hints annotation change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Annotations = map[string]string{v1.DeprecatedAnnotationTopologyAwareHints: "Auto"}
			},
			enqueued: true,
		},
		{
			name: "cluster ip change is enqueued",
			mutate: func(svc *v1.Service) {
				svc.Spec.ClusterIP = "10.96.0.11"
				svc.Spec.ClusterIPs = []string{"10.96.0.11"}
			},
			enqueued: true,
		},
		{
			name: "removing the nftable lb gateway annotation is enqueued",
			mutateOld: func(svc *v1.Service) {
				svc.Annotations = map[string]string{util.VpcNatGatewayAnnotation: "gw0"}
			},
			mutate:   func(*v1.Service) {},
			enqueued: true,
		},
		{
			name: "deletion timestamp change is enqueued",
			mutate: func(svc *v1.Service) {
				now := metav1.Now()
				svc.DeletionTimestamp = &now
			},
			enqueued: true,
		},
		{
			name: "loadbalancer service is enqueued even on annotation churn",
			mutateOld: func(svc *v1.Service) {
				svc.Spec.Type = v1.ServiceTypeLoadBalancer
			},
			mutate: func(svc *v1.Service) {
				svc.Spec.Type = v1.ServiceTypeLoadBalancer
				svc.Annotations = map[string]string{"third-party/annotation": "changed"}
			},
			enqueued: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			oldSvc := baseSvc.DeepCopy()
			newSvc := baseSvc.DeepCopy()
			newSvc.ResourceVersion = "2"
			if tt.mutateOld != nil {
				tt.mutateOld(oldSvc)
			}
			tt.mutate(newSvc)

			c := newController()
			c.enqueueUpdateService(oldSvc, newSvc)
			if tt.enqueued {
				require.Equal(t, 1, c.updateServiceQueue.Len())
			} else {
				require.Zero(t, c.updateServiceQueue.Len())
			}
		})
	}
}

func Test_enqueueUpdateServiceGatewaySkipsIrrelevantUpdates(t *testing.T) {
	t.Parallel()

	baseSvc := &v1.Service{
		Name: "svc", Namespace: metav1.NamespaceDefault, ResourceVersion: "1",
		Annotations: map[string]string{
			util.VpcNatGatewayAnnotation: "gw0",
			util.EipAnnotation:           "eip0",
		},
		Spec: v1.ServiceSpec{
			Type:       v1.ServiceTypeLoadBalancer,
			ClusterIP:  "10.96.0.10",
			ClusterIPs: []string{"10.96.0.10"},
			Ports:      []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP}},
		},
	}

	tests := []struct {
		name   string
		mutate func(*v1.Service)
		want   bool
	}{
		{name: "resource version only", want: false},
		{name: "third party annotation", mutate: func(svc *v1.Service) {
			svc.Annotations["example.com/irrelevant"] = "changed"
		}, want: false},
		{name: "status only", mutate: func(svc *v1.Service) {
			svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.10"}}
		}, want: false},
		{name: "port change", mutate: func(svc *v1.Service) {
			svc.Spec.Ports[0].Port = 8080
		}, want: true},
		{name: "gateway change", mutate: func(svc *v1.Service) {
			svc.Annotations[util.VpcNatGatewayAnnotation] = "gw1"
		}, want: true},
		{name: "eip change", mutate: func(svc *v1.Service) {
			svc.Annotations[util.EipAnnotation] = "eip1"
		}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldSvc := baseSvc.DeepCopy()
			newSvc := baseSvc.DeepCopy()
			newSvc.ResourceVersion = "2"
			if tt.mutate != nil {
				tt.mutate(newSvc)
			}
			queue := newTypedRateLimitingQueue[string]("GwNftableLbService", nil)
			defer queue.ShutDown()
			// The OVN load balancer still serves the ClusterIP of a gateway-served Service, so its
			// queue is fed as usual; only the gateway queue is asserted here.
			updateQueue := newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil)
			defer updateQueue.ShutDown()
			c := &Controller{
				config:                         &Configuration{EnableOvnLB: true, EnableGwNftableLbSvc: true},
				addOrUpdateGwNftableLbSvcQueue: queue,
				updateServiceQueue:             updateQueue,
			}
			c.enqueueUpdateService(oldSvc, newSvc)
			if tt.want {
				require.Equal(t, 1, queue.Len())
			} else {
				require.Zero(t, queue.Len())
			}
		})
	}
}

func TestEnqueueUpdateRuleServiceReconcilesEndpointSliceOnAttachmentChange(t *testing.T) {
	for _, annotation := range []string{util.VpcAnnotation, util.LogicalRouterAnnotation, util.LogicalSwitchAnnotation} {
		t.Run(annotation, func(t *testing.T) {
			oldSvc := &v1.Service{
				Name:            "slr-rule",
				Namespace:       metav1.NamespaceDefault,
				ResourceVersion: "1",
				Annotations: map[string]string{
					util.SwitchLBRuleVipsAnnotation: "10.0.0.10",
					annotation:                      "old",
				},
				Spec: v1.ServiceSpec{ClusterIP: v1.ClusterIPNone},
			}
			newSvc := oldSvc.DeepCopy()
			newSvc.ResourceVersion = "2"
			newSvc.Annotations[annotation] = "new"
			controller := &Controller{
				config:                        &Configuration{EnableOvnLB: true},
				updateServiceQueue:            newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil),
				addOrUpdateEndpointSliceQueue: newTypedRateLimitingQueue[string]("UpdateEndpointSlice", nil),
			}
			t.Cleanup(controller.updateServiceQueue.ShutDown)
			t.Cleanup(controller.addOrUpdateEndpointSliceQueue.ShutDown)

			controller.enqueueUpdateService(oldSvc, newSvc)

			require.Equal(t, 1, controller.updateServiceQueue.Len())
			require.Equal(t, 1, controller.addOrUpdateEndpointSliceQueue.Len())
		})
	}
}

func TestEnqueueUpdateServiceReconcilesEndpointSliceOnExternalTrafficPolicyChange(t *testing.T) {
	oldSvc := &v1.Service{
		Name:            "svc",
		Namespace:       metav1.NamespaceDefault,
		ResourceVersion: "1",
		Spec: v1.ServiceSpec{
			Type:                  v1.ServiceTypeLoadBalancer,
			ClusterIP:             "10.96.0.10",
			ClusterIPs:            []string{"10.96.0.10"},
			ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyTypeLocal,
			Ports:                 []v1.ServicePort{{Name: "tcp", Port: 80, Protocol: v1.ProtocolTCP}},
		},
	}
	newSvc := oldSvc.DeepCopy()
	newSvc.ResourceVersion = "2"
	newSvc.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyTypeCluster

	c := &Controller{
		config:                        &Configuration{EnableOvnLB: true},
		updateServiceQueue:            newTypedRateLimitingQueue[*updateSvcObject]("UpdateService", nil),
		addOrUpdateEndpointSliceQueue: newTypedRateLimitingQueue[string]("UpdateEndpointSlice", nil),
	}
	t.Cleanup(c.updateServiceQueue.ShutDown)
	t.Cleanup(c.addOrUpdateEndpointSliceQueue.ShutDown)

	c.enqueueUpdateService(oldSvc, newSvc)

	require.Equal(t, 1, c.updateServiceQueue.Len())
	require.Equal(t, 1, c.addOrUpdateEndpointSliceQueue.Len())
	key, shutdown := c.addOrUpdateEndpointSliceQueue.Get()
	require.False(t, shutdown)
	require.Equal(t, "default/svc", key)
	c.addOrUpdateEndpointSliceQueue.Done(key)
}

func Test_enqueueUpdateEndpointSliceSkipsContentlessUpdates(t *testing.T) {
	t.Parallel()

	newController := func() *Controller {
		return &Controller{
			config:                        &Configuration{EnableOvnLB: true},
			addOrUpdateEndpointSliceQueue: newTypedRateLimitingQueue[string]("UpdateEndpointSlice", nil),
		}
	}

	ready := true
	baseEps := &discoveryv1.EndpointSlice{
		Name:            "svc-abc12",
		Namespace:       metav1.NamespaceDefault,
		ResourceVersion: "1",
		Labels:          map[string]string{discoveryv1.LabelServiceName: "svc"},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.16.0.2"},
			Conditions: discoveryv1.EndpointConditions{Ready: &ready},
		}},
		Ports: []discoveryv1.EndpointPort{{Port: &[]int32{80}[0]}},
	}

	tests := []struct {
		name     string
		mutate   func(eps *discoveryv1.EndpointSlice)
		enqueued bool
	}{
		{
			name: "trigger-time annotation churn is skipped",
			mutate: func(eps *discoveryv1.EndpointSlice) {
				eps.Annotations = map[string]string{"endpoints.kubernetes.io/last-change-trigger-time": "changed"}
			},
			enqueued: false,
		},
		{
			name: "endpoint ready condition change is enqueued",
			mutate: func(eps *discoveryv1.EndpointSlice) {
				notReady := false
				eps.Endpoints[0].Conditions.Ready = &notReady
			},
			enqueued: true,
		},
		{
			name: "endpoint address change is enqueued",
			mutate: func(eps *discoveryv1.EndpointSlice) {
				eps.Endpoints[0].Addresses = []string{"10.16.0.3"}
			},
			enqueued: true,
		},
		{
			name: "port change is enqueued",
			mutate: func(eps *discoveryv1.EndpointSlice) {
				eps.Ports[0].Port = &[]int32{8080}[0]
			},
			enqueued: true,
		},
		{
			name: "service-name label change is enqueued",
			mutate: func(eps *discoveryv1.EndpointSlice) {
				eps.Labels[discoveryv1.LabelServiceName] = "svc2"
			},
			enqueued: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			oldEps := baseEps.DeepCopy()
			newEps := baseEps.DeepCopy()
			newEps.ResourceVersion = "2"
			tt.mutate(newEps)

			c := newController()
			c.enqueueUpdateEndpointSlice(oldEps, newEps)
			if tt.enqueued {
				require.Equal(t, 1, c.addOrUpdateEndpointSliceQueue.Len())
			} else {
				require.Zero(t, c.addOrUpdateEndpointSliceQueue.Len())
			}
		})
	}
}

func Test_checkServiceLBIPBelongToSubnet(t *testing.T) {
	const (
		ns         = metav1.NamespaceDefault
		svcName    = "svc1"
		subnetName = "ext-subnet"
	)

	newSvc := func(annotations map[string]string, ingressIPs ...string) *v1.Service {
		var ingress []v1.LoadBalancerIngress
		for _, ip := range ingressIPs {
			ingress = append(ingress, v1.LoadBalancerIngress{IP: ip})
		}
		return &v1.Service{
			Name:        svcName,
			Namespace:   ns,
			Annotations: annotations,
			Status: v1.ServiceStatus{
				LoadBalancer: v1.LoadBalancerStatus{Ingress: ingress},
			},
		}
	}

	countSvcUpdates := func(c *fake.Clientset) int {
		n := 0
		for _, a := range c.Actions() {
			if a.Matches("update", "services") {
				n++
			}
		}
		return n
	}

	tests := []struct {
		name        string
		svc         *v1.Service
		wantUpdate  bool
		wantSubnet  string // expected annotation value after reconcile when wantPresent is true
		wantPresent bool   // whether the annotation key should exist after reconcile
	}{
		{
			name:        "external IP belongs to subnet sets annotation",
			svc:         newSvc(nil, "192.168.1.10"),
			wantUpdate:  true,
			wantSubnet:  subnetName,
			wantPresent: true,
		},
		{
			name:        "annotation already correct is a no-op",
			svc:         newSvc(map[string]string{util.ServiceExternalIPFromSubnetAnnotation: subnetName}, "192.168.1.10"),
			wantUpdate:  false,
			wantSubnet:  subnetName,
			wantPresent: true,
		},
		{
			name:        "external IP outside any subnet without annotation is a no-op",
			svc:         newSvc(nil, "10.0.0.10"),
			wantUpdate:  false,
			wantPresent: false,
		},
		{
			name:        "no ingress without annotation is a no-op",
			svc:         newSvc(nil),
			wantUpdate:  false,
			wantPresent: false,
		},
		{
			name:        "hostname-only ingress without annotation is a no-op",
			svc:         newSvc(nil, ""),
			wantUpdate:  false,
			wantPresent: false,
		},
		{
			name:        "stale annotation removed when external IP no longer matches",
			svc:         newSvc(map[string]string{util.ServiceExternalIPFromSubnetAnnotation: subnetName}, "10.0.0.10"),
			wantUpdate:  true,
			wantPresent: false,
		},
		{
			name:        "explicit empty annotation removed when no subnet matches",
			svc:         newSvc(map[string]string{util.ServiceExternalIPFromSubnetAnnotation: ""}, "10.0.0.10"),
			wantUpdate:  true,
			wantPresent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
				Subnets: []*kubeovnv1.Subnet{{
					Name: subnetName,
					Spec: kubeovnv1.SubnetSpec{CIDRBlock: "192.168.1.0/24"},
				}},
			})
			require.NoError(t, err)
			ctrl := fakeCtrl.fakeController
			kubeClient := ctrl.config.KubeClient.(*fake.Clientset)

			created, err := kubeClient.CoreV1().Services(ns).Create(context.Background(), tt.svc, metav1.CreateOptions{})
			require.NoError(t, err)
			kubeClient.ClearActions()

			require.NoError(t, ctrl.checkServiceLBIPBelongToSubnet(created))

			if tt.wantUpdate {
				require.Positive(t, countSvcUpdates(kubeClient), "expected the service to be updated")
			} else {
				require.Zero(t, countSvcUpdates(kubeClient), "expected no service update")
			}

			got, err := kubeClient.CoreV1().Services(ns).Get(context.Background(), svcName, metav1.GetOptions{})
			require.NoError(t, err)
			val, ok := got.Annotations[util.ServiceExternalIPFromSubnetAnnotation]
			require.Equal(t, tt.wantPresent, ok, "unexpected annotation presence, value=%q", val)
			if tt.wantPresent {
				require.Equal(t, tt.wantSubnet, val)
			}
		})
	}
}

func TestHandleUpdateServiceScopedLoadBalancerAnnotatesExternalSubnet(t *testing.T) {
	const (
		ns         = metav1.NamespaceDefault
		svcName    = "lb-svc"
		subnetName = "ext-subnet"
	)

	svc := &v1.Service{
		Name:      svcName,
		Namespace: ns,
		Spec: v1.ServiceSpec{
			Type:      v1.ServiceTypeLoadBalancer,
			ClusterIP: "10.96.0.80",
			Ports:     []v1.ServicePort{{Name: "http", Port: 80, Protocol: v1.ProtocolTCP}},
		},
		Status: v1.ServiceStatus{
			LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "192.168.1.10"}}},
		},
	}
	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Services: []*v1.Service{svc},
		Subnets: []*kubeovnv1.Subnet{{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{CIDRBlock: "192.168.1.0/24"},
		}},
	})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController
	ctrl.svcKeyMutex = keymutex.NewHashed(0)
	ctrl.config.EnableOvnLB = true

	require.NoError(t, ctrl.handleUpdateService(&updateSvcObject{key: ns + "/" + svcName}))

	got, err := ctrl.config.KubeClient.CoreV1().Services(ns).Get(context.Background(), svcName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, subnetName, got.Annotations[util.ServiceExternalIPFromSubnetAnnotation])
}

func TestHandleUpdateHeadlessServiceDoesNotReadLegacyLoadBalancer(t *testing.T) {
	svc := &v1.Service{
		Name: "headless", Namespace: metav1.NamespaceDefault,
		Spec: v1.ServiceSpec{
			ClusterIP: v1.ClusterIPNone,
			Ports:     []v1.ServicePort{{Name: "http", Port: 80, Protocol: v1.ProtocolTCP}},
		},
	}
	for _, tc := range []struct {
		name string
		vpcs []*kubeovnv1.Vpc
	}{
		{name: "VPC absent"},
		{name: "legacy LB configured", vpcs: []*kubeovnv1.Vpc{{
			Name: util.DefaultVpc, Status: kubeovnv1.VpcStatus{TCPLoadBalancer: "cluster-tcp-loadbalancer"},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*v1.Service{svc}, Vpcs: tc.vpcs})
			require.NoError(t, err)
			ctrl := fakeCtrl.fakeController
			ctrl.svcKeyMutex = keymutex.NewHashed(0)
			ctrl.config.EnableOvnLB = true

			// The strict OVN mock fails the test if the update reads a load balancer.
			require.NoError(t, ctrl.handleUpdateService(&updateSvcObject{key: "default/headless"}))
		})
	}
}

func TestHandleUpdateServiceExternalTrafficPolicyChangeRequeuesEndpointReconcileAfterCleanup(t *testing.T) {
	svc := &v1.Service{
		Name:      "lb-svc",
		Namespace: metav1.NamespaceDefault,
		UID:       types.UID("lb-svc-uid"),
		Spec: v1.ServiceSpec{
			Type:                  v1.ServiceTypeLoadBalancer,
			ClusterIP:             "10.96.0.80",
			ClusterIPs:            []string{"10.96.0.80"},
			ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster,
			Ports:                 []v1.ServicePort{{Name: "http", Port: 80, Protocol: v1.ProtocolTCP}},
		},
		Status: v1.ServiceStatus{
			LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "172.19.0.100"}}},
		},
	}
	fakeCtrl, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Services: []*v1.Service{svc}})
	require.NoError(t, err)
	ctrl := fakeCtrl.fakeController
	ctrl.svcKeyMutex = keymutex.NewHashed(0)
	ctrl.config.EnableOvnLB = true
	ctrl.addOrUpdateEndpointSliceQueue = newTypedRateLimitingQueue[string]("test-endpoint-slice-policy", nil)
	ctrl.priorityEndpointSliceQueue = newTypedRateLimitingQueue[string]("test-priority-endpoint-slice-policy", nil)
	t.Cleanup(ctrl.addOrUpdateEndpointSliceQueue.ShutDown)
	t.Cleanup(ctrl.priorityEndpointSliceQueue.ShutDown)

	fakeCtrl.mockOvnClient.EXPECT().ListLoadBalancers(gomock.Any()).Return(nil, nil)
	fakeCtrl.mockOvnSbClient.EXPECT().ListChassis().Return(&[]ovnsb.Chassis{}, nil)
	require.NoError(t, ctrl.handleUpdateService(&updateSvcObject{
		key:                      "default/lb-svc",
		oldExternalLocalTemplate: true,
	}))

	require.Equal(t, 1, ctrl.addOrUpdateEndpointSliceQueue.Len())
	require.Zero(t, ctrl.priorityEndpointSliceQueue.Len())
}

func TestPodLbSvcEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		podLb, ovnLb, gwCIP bool
		want                bool
	}{
		{name: "disabled"},
		{name: "pod lb with ovn lb", podLb: true, ovnLb: true, want: true},
		{name: "pod lb with gateway cluster ip", podLb: true, gwCIP: true, want: true},
		{name: "pod lb with both cluster ip planes", podLb: true, ovnLb: true, gwCIP: true, want: true},
		{name: "pod lb without a cluster ip plane", podLb: true},
		{name: "gateway cluster ip without pod lb", gwCIP: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &Controller{config: &Configuration{
				EnablePodLbSvc:              tt.podLb,
				EnableOvnLB:                 tt.ovnLb,
				EnableGwNftableSvcClusterIP: tt.gwCIP,
			}}
			require.Equal(t, tt.want, c.podLbSvcEnabled())
		})
	}
}

// TestEnqueuePodLbServiceWithoutOvnLb pins that the forwarding Pod worker is fed by Service events
// even when the OVN LB data plane is off, which is what the gateway ClusterIP pairing needs.
func TestEnqueuePodLbServiceWithoutOvnLb(t *testing.T) {
	t.Parallel()

	addQueue := newTypedRateLimitingQueue[string]("AddService", nil)
	gwQueue := newTypedRateLimitingQueue[string]("GwNftableLbService", nil)
	t.Cleanup(addQueue.ShutDown)
	t.Cleanup(gwQueue.ShutDown)
	c := &Controller{
		config: &Configuration{
			EnablePodLbSvc:              true,
			EnableGwNftableSvcClusterIP: true,
		},
		addServiceQueue:                addQueue,
		addOrUpdateGwNftableLbSvcQueue: gwQueue,
	}
	svc := &v1.Service{
		Namespace:   "default",
		Name:        "web",
		Annotations: map[string]string{util.VpcNatGatewayAnnotation: "gw0"},
		Spec:        v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	c.enqueueAddService(svc)
	require.Equal(t, 1, addQueue.Len(), "the forwarding Pod worker must be fed without the OVN LB gate")
}

func TestServiceLBAnnotationsChanged(t *testing.T) {
	keys := []string{
		util.VpcAnnotation,
		util.LogicalRouterAnnotation,
		util.LogicalSwitchAnnotation,
		util.SwitchLBRuleVipsAnnotation,
		util.RouterLBRuleVipsAnnotation,
		util.VpcNatGatewayAnnotation,
		util.EipAnnotation,
		v1.AnnotationTopologyMode,
		v1.DeprecatedAnnotationTopologyAwareHints,
	}
	newService := func(annotations map[string]string) *v1.Service {
		return &v1.Service{Annotations: annotations}
	}

	require.False(t, serviceLBAnnotationsChanged(newService(nil), newService(nil)))
	require.False(t, serviceLBAnnotationsChanged(
		newService(map[string]string{"unrelated": "a"}), newService(map[string]string{"unrelated": "b"}),
	))
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			require.True(t, serviceLBAnnotationsChanged(newService(nil), newService(map[string]string{key: "value"})))
			require.True(t, serviceLBAnnotationsChanged(newService(map[string]string{key: "value"}), newService(nil)))
			require.False(t, serviceLBAnnotationsChanged(
				newService(map[string]string{key: "value"}), newService(map[string]string{key: "value"}),
			))
		})
	}
}
