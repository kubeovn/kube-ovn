package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type recordedCNIEvent struct {
	object    runtime.Object
	eventType string
	reason    string
	message   string
}

type cniEventRecorder struct {
	events []recordedCNIEvent
}

func (r *cniEventRecorder) Event(object runtime.Object, eventType, reason, message string) {
	r.events = append(r.events, recordedCNIEvent{object: object, eventType: eventType, reason: reason, message: message})
}

func (r *cniEventRecorder) Eventf(object runtime.Object, eventType, reason, messageFmt string, args ...any) {
	r.Event(object, eventType, reason, fmt.Sprintf(messageFmt, args...))
}

func (r *cniEventRecorder) AnnotatedEventf(object runtime.Object, _ map[string]string, eventType, reason, messageFmt string, args ...any) {
	r.Eventf(object, eventType, reason, messageFmt, args...)
}

func TestPodForCNIEvent(t *testing.T) {
	t.Run("real pod", func(t *testing.T) {
		pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("uid")}
		require.Same(t, pod, podForCNIEvent(pod, &request.CniRequest{}))
		require.Equal(t, types.UID("uid"), podForCNIEvent(pod, &request.CniRequest{}).UID)
	})

	t.Run("synthetic pod", func(t *testing.T) {
		pod := podForCNIEvent(nil, &request.CniRequest{PodName: "pod", PodNamespace: "ns"})
		require.Equal(t, "v1", pod.APIVersion)
		require.Equal(t, "Pod", pod.Kind)
		require.Equal(t, "ns", pod.Namespace)
		require.Equal(t, "pod", pod.Name)
	})
}

func TestRecordCNIPodEvent(t *testing.T) {
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, nil, nil, recorder)
	podRequest := &request.CniRequest{PodName: "pod", PodNamespace: "ns", Provider: "provider"}
	handler.recordCNIPodEvent(podForCNIEvent(nil, podRequest), podRequest, v1.EventTypeWarning, "PodNetworkConfigureFailed", "stage=get-pod error=boom")

	event := requireSingleCNIEvent(t, recorder)
	require.Equal(t, v1.EventTypeWarning, event.eventType)
	require.Equal(t, "PodNetworkConfigureFailed", event.reason)
	require.Contains(t, event.message, "stage=get-pod")
	require.Contains(t, event.message, "error=boom")
	require.Contains(t, event.message, "provider=provider")
	require.Contains(t, event.message, "interface=eth0")
	require.Contains(t, event.message, "node=node-a")
}

func TestRecordCNIPodEventRedactsRuntimeDetails(t *testing.T) {
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, nil, nil, recorder)
	podRequest := &request.CniRequest{
		PodName: "pod", PodNamespace: "ns", Provider: "provider",
		ContainerID: "1234567890abcdef", NetNs: "/runtime/netns/pod", DeviceID: "0000:65:00.1",
	}
	handler.recordCNIPodEvent(
		podForCNIEvent(nil, podRequest), podRequest, v1.EventTypeWarning, "PodNetworkConfigureFailed",
		`stage=configure-nic error=failed on device 0000:65:00.1 and 1234567890ab_h in /runtime/netns/pod for 1234567890abcdef: boom`,
	)

	event := requireSingleCNIEvent(t, recorder)
	require.Contains(t, event.message, "stage=configure-nic")
	require.Contains(t, event.message, "boom")
	require.NotContains(t, event.message, "1234567890ab_h")
	require.NotContains(t, event.message, "1234567890ab")
	require.NotContains(t, event.message, podRequest.ContainerID)
	require.NotContains(t, event.message, podRequest.NetNs)
	require.NotContains(t, event.message, podRequest.DeviceID)
}

func TestRecordCNIPodEventHandlesUnsafeDerivedNameInputs(t *testing.T) {
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, nil, nil, recorder)
	podRequest := &request.CniRequest{
		PodName: "pod", PodNamespace: "ns", Provider: "provider",
		ContainerID: "short", IfName: "abcdefghijklmno",
	}
	hostName, containerName := util.GenerateNicName(podRequest.ContainerID, podRequest.IfName)
	require.NotPanics(t, func() {
		handler.recordCNIPodEvent(
			podForCNIEvent(nil, podRequest), podRequest, v1.EventTypeWarning, "PodNetworkConfigureFailed",
			fmt.Sprintf("stage=configure-nic host=%s container=%s error=boom", hostName, containerName),
		)
	})
	event := requireSingleCNIEvent(t, recorder)
	require.Contains(t, event.message, "error=boom")
	require.NotContains(t, event.message, hostName)
	require.NotContains(t, event.message, containerName)
}

func TestHandleAddPrepareOnlyReturnsPlanWithoutExecutingHostNetworking(t *testing.T) {
	const (
		provider = "macvlan.default"
		subnet   = "underlay"
	)
	pod := &v1.Pod{
		Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
		Annotations: map[string]string{
			fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
			fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     "10.0.0.2",
			fmt.Sprintf(util.CidrAnnotationTemplate, provider):          "10.0.0.0/24",
			fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnet,
		},
	}
	handler := cniEventTestHandler(t, pod, &kubeovnv1.Subnet{Name: subnet, Spec: kubeovnv1.SubnetSpec{Provider: provider}}, &cniEventRecorder{})
	handler.KubeOvnClient = kubeovnfake.NewSimpleClientset(&kubeovnv1.IP{
		Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider),
		Spec: kubeovnv1.IPSpec{NodeName: "node-a"},
	})

	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
		Provider: provider, IfName: "net1", ContainerID: "1234567890abcdef",
		NetNs: "/missing/netns", PrepareOnly: true,
	})
	plan := requireCNIPlan(t, response)
	require.Equal(t, "net1", plan.IfName)
	require.Equal(t, "10.0.0.2", plan.IP)
	require.Empty(t, plan.Subnet)
	// A Pod waiting for IP allocation can start terminating before prepare
	// returns. It must never receive another executable attachment plan.
	pod.DeletionTimestamp = new(metav1.Now())
	response = serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
		Provider: provider, IfName: "net1", ContainerID: "1234567890abcdef",
		NetNs: "/missing/netns", PrepareOnly: true,
	})
	require.Equal(t, http.StatusConflict, response.Code)
	require.Contains(t, response.Body.String(), "terminating")
}

func TestHandleAddWaitsForStaticIPAllocation(t *testing.T) {
	const provider = "attachnet.default.ovn"
	for _, tc := range []struct {
		name, provider, ifName string
		publishCIDR            bool
		allocate               bool
	}{
		{name: "primary allocation arrives", provider: util.OvnProvider, ifName: "eth0", allocate: true},
		{name: "interface allocation arrives with CIDR already set", provider: provider, ifName: "net1", publishCIDR: true, allocate: true},
		{name: "interface allocation times out with CIDR already set", provider: provider, ifName: "net1", publishCIDR: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const (
					ip   = "2001:db8::2"
					cidr = "2001:db8::/64"
				)
				attachment := tc.provider
				subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Provider: tc.provider, CIDRBlock: cidr}}
				pod := &v1.Pod{Name: "pod", Namespace: "ns", Annotations: map[string]string{}}
				if tc.provider != util.OvnProvider {
					attachment += "." + tc.ifName
					// A provider-level allocation must not satisfy the interface-level wait.
					pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, tc.provider)] = "true"
					pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, attachment)] = subnet.Name
				}
				pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, attachment)] = ip
				if tc.publishCIDR {
					pod.Annotations[fmt.Sprintf(util.CidrAnnotationTemplate, attachment)] = cidr
				}

				recorder := &cniEventRecorder{}
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				require.NoError(t, indexer.Add(pod))
				handler := cniEventTestHandlerWithPodIndexer(t, indexer, subnet, recorder)
				client := kubeovnfake.NewSimpleClientset(&kubeovnv1.IP{
					Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, attachment),
					Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
				})
				handler.KubeOvnClient = client

				var updateErr error
				if tc.allocate {
					allocatedPod := pod.DeepCopy()
					allocatedPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, attachment)] = "true"
					allocatedPod.Annotations[fmt.Sprintf(util.CidrAnnotationTemplate, attachment)] = cidr
					allocatedPod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, attachment)] = subnet.Name
					allocatedPod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, attachment)] = "true"
					time.AfterFunc(time.Millisecond, func() { updateErr = indexer.Update(allocatedPod) })
				}
				start := time.Now()
				response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
					CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
					Provider: tc.provider, IfName: tc.ifName, PrepareOnly: true,
				})
				if !tc.allocate {
					require.Equal(t, http.StatusInternalServerError, response.Code)
					require.Contains(t, response.Body.String(), "no address allocated")
					require.Contains(t, requireSingleCNIEvent(t, recorder).message, "stage=wait-address")
					require.Empty(t, client.Actions())
					return
				}
				require.GreaterOrEqual(t, time.Since(start), time.Millisecond)
				synctest.Wait()
				require.NoError(t, updateErr)
				plan := requireCNIPlan(t, response)
				require.Equal(t, ip+"/64", plan.IPAddr)
				require.Equal(t, subnet.Name, plan.Subnet)
				require.False(t, plan.IPAMOnly)
			})
		})
	}
}

func TestHandleAddRejectsInvalidNetworkAnnotationsAfterWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const provider = util.OvnProvider
		subnet := &kubeovnv1.Subnet{Name: "subnet", Spec: kubeovnv1.SubnetSpec{Provider: provider}}
		pod := &v1.Pod{Name: "pod", Namespace: "ns", Annotations: map[string]string{
			fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):   "true",
			util.IPAddressAnnotation:                                  "192.0.2.2",
			util.CidrAnnotation:                                       "192.0.2.0/24",
			util.LogicalSwitchAnnotation:                              subnet.Name,
			fmt.Sprintf(util.IngressRateAnnotationTemplate, provider): "-1",
		}}
		recorder := &cniEventRecorder{}
		handler := cniEventTestHandler(t, pod, subnet, recorder)
		client := kubeovnfake.NewSimpleClientset(&kubeovnv1.IP{
			Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider),
			Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
		})
		handler.KubeOvnClient = client

		start := time.Now()
		response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
			CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
			Provider: provider, IfName: "eth0", PrepareOnly: true,
		})
		require.GreaterOrEqual(t, time.Since(start), time.Second)
		require.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), "invalid network annotations")
		require.Contains(t, response.Body.String(), "ingress_rate")
		require.Contains(t, requireSingleCNIEvent(t, recorder).message, "stage=wait-address")
		require.Empty(t, client.Actions())
	})
}

func TestHandleAddAllowsMACOnlyAllocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mac = "00:00:00:00:00:02"
		subnet := &kubeovnv1.Subnet{Name: "external-dhcp", Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider}}
		pod := &v1.Pod{Name: "pod", Namespace: "ns", Annotations: map[string]string{
			fmt.Sprintf(util.AllocatedAnnotationTemplate, util.OvnProvider): "true",
			util.LogicalSwitchAnnotation:                                    subnet.Name,
			util.MacAddressAnnotation:                                       mac,
		}}
		handler := cniEventTestHandler(t, pod, subnet, &cniEventRecorder{})
		client := kubeovnfake.NewSimpleClientset()
		handler.KubeOvnClient = client

		response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
			CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
			Provider: util.OvnProvider, IfName: "eth0", PrepareOnly: true,
		})
		plan := requireCNIPlan(t, response)
		require.Equal(t, mac, plan.MacAddress)
		require.Empty(t, plan.IP)
		require.Empty(t, client.Actions())
	})
}

func TestHandleAddAllowsLegacyOvnProviderWithLogicalSwitch(t *testing.T) {
	const (
		provider = "attachnet.default.ovn"
		subnet   = "legacy-attachment"
	)
	pod := &v1.Pod{
		Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
		Annotations: map[string]string{
			fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
			fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     "10.0.0.2",
			fmt.Sprintf(util.CidrAnnotationTemplate, provider):          "10.0.0.0/24",
			fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnet,
		},
	}
	handler := cniEventTestHandler(t, pod, &kubeovnv1.Subnet{
		Name: subnet,
		Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider},
	}, &cniEventRecorder{})
	handler.KubeOvnClient = kubeovnfake.NewSimpleClientset(&kubeovnv1.IP{
		Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider),
		Spec: kubeovnv1.IPSpec{NodeName: "node-a"},
	})

	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
		Provider: provider, IfName: "net1", ContainerID: "1234567890abcdef",
		NetNs: "/missing/netns", PrepareOnly: true,
	})
	plan := requireCNIPlan(t, response)
	require.Equal(t, subnet, plan.Subnet)
}

func TestHandleCommitRecordsSuccessEvent(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("real-uid")}
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, pod, nil, recorder)

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{Plan: &request.CNIPlan{
		PodName: pod.Name, PodNamespace: pod.Namespace, Provider: util.OvnProvider,
		IfName: "net1", IP: "10.0.0.2", MacAddress: "00:00:00:00:00:02",
	}})
	require.Equal(t, http.StatusNoContent, response.Code)
	event := requireSingleCNIEvent(t, recorder)
	require.Equal(t, v1.EventTypeNormal, event.eventType)
	require.Equal(t, "PodNetworkConfigured", event.reason)
	require.Same(t, pod, event.object)
	require.Contains(t, event.message, "ip=10.0.0.2")
}

func TestHandleCommitEnqueuesUnderlayServicesAfterExecution(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("real-uid")}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	serviceIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	matching := &v1.Service{
		Namespace: "ns",
		Name:      "underlay-service",
		Annotations: map[string]string{
			util.ServiceExternalIPFromSubnetAnnotation: "underlay",
		},
	}
	require.NoError(t, serviceIndexer.Add(matching))
	handler.Controller.servicesLister = listerv1.NewServiceLister(serviceIndexer)
	handler.Controller.serviceQueue = newTypedRateLimitingQueue[*serviceEvent]("Service", nil)

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:        pod.Name,
			PodNamespace:   pod.Namespace,
			Provider:       "underlay.default",
			LocalnetSubnet: "underlay",
		},
		Execution: &request.CNIExecutionResult{},
	})
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(t, 1, handler.Controller.serviceQueue.Len())
}

func TestHandleCommitRejectsRemovedInterface(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("uid")}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	handler.Controller.vswitchTables = cniEventProvider{}

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:      pod.Name,
			PodNamespace: pod.Namespace,
			PodUID:       string(pod.UID),
			Provider:     util.OvnProvider,
			NicType:      util.VethType,
		},
		Execution: &request.CNIExecutionResult{HostNicName: "removed-host-nic"},
	})
	require.Equal(t, http.StatusConflict, response.Code)
	require.Contains(t, response.Body.String(), "was removed before CNI commit")
}

func TestHandleCommitDoesNotRequireVethInstallationForOffload(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("uid")}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	handler.Controller.vswitchTables = cniEventProvider{}

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:      pod.Name,
			PodNamespace: pod.Namespace,
			PodUID:       string(pod.UID),
			Provider:     util.OvnProvider,
			NicType:      util.OffloadType,
			VfDriver:     "vfio-pci",
		},
		Execution: &request.CNIExecutionResult{HostNicName: "offload-host-nic"},
	})
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
}

func TestHandleCommitRejectsDifferentContainerInterface(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("uid")}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	handler.Controller.vswitchTables = cniEventProvider{interfaces: []vswitch.Interface{{
		Name:        "host-selected",
		ExternalIDs: map[string]string{"container_id": "replacement", "ovn-installed": "true"},
	}}}

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:      pod.Name,
			PodNamespace: pod.Namespace,
			PodUID:       string(pod.UID),
			ContainerID:  "original",
			Provider:     util.OvnProvider,
			NicType:      util.VethType,
		},
		Execution: &request.CNIExecutionResult{HostNicName: "host-selected"},
	})
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
}

func TestHandleCommitDoesNotPatchReplacementPodByUID(t *testing.T) {
	oldPod := &v1.Pod{Name: "pod", Namespace: "ns", UID: "old"}
	replacement := &v1.Pod{Name: "pod", Namespace: "ns", UID: "new", Annotations: map[string]string{"keep": "value"}}
	handler := cniEventTestHandler(t, oldPod, nil, &cniEventRecorder{})
	client := k8sfake.NewSimpleClientset(replacement)
	handler.KubeClient = client
	handler.Config.KubeClient = client

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:      oldPod.Name,
			PodNamespace: oldPod.Namespace,
			PodUID:       string(oldPod.UID),
			Provider:     util.OvnProvider,
			DeviceID:     "0000:01:00.0",
			NicType:      util.OffloadType,
			VfDriver:     "vfio-pci",
		},
		Execution: &request.CNIExecutionResult{HostNicName: "representor", ContainerNicName: "vf"},
	})
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	updated, err := client.CoreV1().Pods("ns").Get(context.Background(), "pod", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"keep": "value"}, updated.Annotations)
}

func TestHandleCommitPatchesUIDMatchedPod(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: "uid"}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	client := k8sfake.NewSimpleClientset(pod)
	handler.KubeClient = client
	handler.Config.KubeClient = client

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:      pod.Name,
			PodNamespace: pod.Namespace,
			PodUID:       string(pod.UID),
			Provider:     util.OvnProvider,
			DeviceID:     "0000:01:00.0",
			NicType:      util.OffloadType,
			VfDriver:     "vfio-pci",
		},
		Execution: &request.CNIExecutionResult{HostNicName: "representor", ContainerNicName: "vf"},
	})
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	updated, err := client.CoreV1().Pods("ns").Get(context.Background(), "pod", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "representor", updated.Annotations[fmt.Sprintf(util.VfRepresentorNameTemplate, util.OvnProvider)])
}

func TestHandleCommitWaitsForInterfaceCacheLag(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("uid")}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	provider := &laggingInterfaceProvider{interfaces: []vswitch.Interface{{
		Name:        "host-selected",
		ExternalIDs: map[string]string{"container_id": "container", "ovn-installed": "true"},
	}}}
	handler.Controller.vswitchTables = provider

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:      pod.Name,
			PodNamespace: pod.Namespace,
			PodUID:       string(pod.UID),
			ContainerID:  "container",
			Provider:     util.OvnProvider,
			NicType:      util.VethType,
		},
		Execution: &request.CNIExecutionResult{HostNicName: "host-selected"},
	})
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	require.Greater(t, provider.calls, 1)
}

func TestHandleCommitRechecksPodAfterInterfaceWait(t *testing.T) {
	oldPod := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("old")}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(oldPod))
	handler := cniEventTestHandlerWithPodIndexer(t, indexer, nil, &cniEventRecorder{})
	provider := &blockingInterfaceProvider{
		interfaces: []vswitch.Interface{{
			UUID:        "interface",
			Name:        "host-selected",
			ExternalIDs: map[string]string{"container_id": "container", "ovn-installed": "true"},
		}},
		filterStarted: make(chan struct{}),
		filterRelease: make(chan struct{}),
	}
	handler.Controller.vswitchTables = provider

	body, err := json.Marshal(request.CniRequest{
		Plan: &request.CNIPlan{
			PodName:      oldPod.Name,
			PodNamespace: oldPod.Namespace,
			PodUID:       string(oldPod.UID),
			ContainerID:  "container",
			Provider:     util.OvnProvider,
			NicType:      util.VethType,
		},
		Execution: &request.CNIExecutionResult{HostNicName: "host-selected", InterfaceUUID: "interface"},
	})
	require.NoError(t, err)
	httpRequest := httptest.NewRequest(http.MethodPost, "/api/v1/commit", bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		createHandler(handler).ServeHTTP(response, httpRequest)
		close(done)
	}()

	<-provider.filterStarted
	require.NoError(t, indexer.Update(&v1.Pod{Name: oldPod.Name, Namespace: oldPod.Namespace, UID: "new"}))
	close(provider.filterRelease)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("commit did not return after interface wait")
	}
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
}

func TestHandleCommitPrefersKubeVirtLauncherPodOverVMName(t *testing.T) {
	launcher := &v1.Pod{Name: "virt-launcher-vm", Namespace: "ns", UID: types.UID("launcher-uid")}
	vm := &v1.Pod{Name: "vm", Namespace: "ns", UID: types.UID("vm-uid")}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(launcher))
	require.NoError(t, indexer.Add(vm))
	handler := cniEventTestHandlerWithPodIndexer(t, indexer, nil, &cniEventRecorder{})

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{Plan: &request.CNIPlan{
		PodName:      vm.Name,
		PodNamespace: vm.Namespace,
		OldPodName:   launcher.Name,
		PodUID:       string(launcher.UID),
		Provider:     util.OvnProvider,
		IPAMOnly:     true,
	}})
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
}

func TestHandleCommitAllowsLegacyKubeVirtPlanWithoutKnownPod(t *testing.T) {
	launcher := &v1.Pod{Name: "virt-launcher-vm", Namespace: "ns", UID: types.UID("launcher-uid")}
	handler := cniEventTestHandler(t, launcher, nil, &cniEventRecorder{})

	response := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{Plan: &request.CNIPlan{
		PodName:      "vm",
		PodNamespace: "ns",
		OldPodName:   "vm",
		Provider:     util.OvnProvider,
		IPAMOnly:     true,
	}})
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
}

func TestHandleAddFailureEvent(t *testing.T) {
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, nil, nil, recorder)

	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		PodName: "missing", PodNamespace: "ns", Provider: util.OvnProvider, PrepareOnly: true,
	})
	require.Equal(t, http.StatusInternalServerError, response.Code)
	event := requireSingleCNIEvent(t, recorder)
	require.Equal(t, v1.EventTypeWarning, event.eventType)
	require.Equal(t, "PodNetworkConfigureFailed", event.reason)
	require.Contains(t, event.message, "stage=get-pod")
	require.Contains(t, event.message, `pod "missing" not found`)
	pod, ok := event.object.(*v1.Pod)
	require.True(t, ok)
	require.Equal(t, "missing", pod.Name)
	require.Equal(t, "ns", pod.Namespace)
}

func TestLegacyCNIAddIsRejectedBeforeNetworkChanges(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{PodName: "pod", PodNamespace: "ns"})
	require.Equal(t, http.StatusUpgradeRequired, response.Code)
	require.Contains(t, response.Body.String(), "unsupported legacy CNI API")
}

func TestPrepareDeleteInfersDPDKFromRequestWhenReplacementPodHasNoAnnotations(t *testing.T) {
	replacement := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("replacement")}
	handler := cniEventTestHandler(t, replacement, nil, &cniEventRecorder{})
	response := serveCNIRequest(t, handler, "/api/v1/del", request.CniRequest{
		PodName:                    replacement.Name,
		PodNamespace:               replacement.Namespace,
		PodUID:                     "old-uid",
		Provider:                   util.OvnProvider,
		ContainerID:                "old-container",
		IfName:                     "net1",
		VhostUserSocketVolumeName:  "volume",
		VhostUserSocketConsumption: util.ConsumptionKubevirt,
		PrepareOnly:                true,
	})
	plan := requireCNIPlan(t, response)
	require.Equal(t, util.DpdkType, plan.NicType)
	require.Equal(t, filepath.Join(util.DefaultHostVhostuserBaseDir, "old-uid", util.VhostUserSocketVolumeName), plan.ShortSharedDir)
}

func TestHandleAddRejectsReplacementPodUID(t *testing.T) {
	replacement := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("replacement")}
	handler := cniEventTestHandler(t, replacement, nil, &cniEventRecorder{})
	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		CniType:      util.CniTypeName,
		PodName:      replacement.Name,
		PodNamespace: replacement.Namespace,
		PodUID:       "old",
		Provider:     util.OvnProvider,
		IfName:       "eth0",
		ContainerID:  "container",
		NetNs:        "/missing/netns",
		PrepareOnly:  true,
	})
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
}

func TestPrepareDeleteIgnoresReplacementPodAnnotations(t *testing.T) {
	replacement := &v1.Pod{Name: "pod", Namespace: "ns", UID: types.UID("replacement"), Annotations: map[string]string{
		fmt.Sprintf(util.IPAddressAnnotationTemplate, util.OvnProvider): "10.0.0.9",
		util.LogicalSwitchAnnotation:                                    "replacement-subnet",
	}}
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, replacement, nil, recorder)
	response := serveCNIRequest(t, handler, "/api/v1/del", request.CniRequest{
		CniType:      util.CniTypeName,
		PodName:      replacement.Name,
		PodNamespace: replacement.Namespace,
		PodUID:       "old",
		Provider:     util.OvnProvider,
		IfName:       "eth0",
		ContainerID:  "old-container",
		NetNs:        "/missing/netns",
		PrepareOnly:  true,
	})
	plan := requireCNIPlan(t, response)
	require.Empty(t, plan.Subnet)
	require.Empty(t, plan.IP)
	require.Equal(t, "old", plan.PodUID)
	commitResponse := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{Plan: plan})
	require.Equal(t, http.StatusNoContent, commitResponse.Code, commitResponse.Body.String())
	require.Empty(t, recorder.events)
}

func TestPrepareDeleteUsesRequestUIDForMissingNonKubeVirtDPDKPod(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	response := serveCNIRequest(t, handler, "/api/v1/del", request.CniRequest{
		PodName:                    "pod",
		PodNamespace:               "ns",
		PodUID:                     "old-uid",
		Provider:                   util.OvnProvider,
		IfName:                     "net1",
		ContainerID:                "old-container",
		VhostUserSocketVolumeName:  "volume",
		VhostUserSocketConsumption: "cni",
		PrepareOnly:                true,
	})
	plan := requireCNIPlan(t, response)
	require.Equal(t, util.DpdkType, plan.NicType)
	require.Equal(t, filepath.Join(util.DefaultHostVhostuserBaseDir, "old-uid", "volume"), plan.ShortSharedDir)
}

func TestLegacyDeletePlanRetainsResolvedPodUID(t *testing.T) {
	oldPod := &v1.Pod{Name: "pod", Namespace: "ns", UID: "old"}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, indexer.Add(oldPod))
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandlerWithPodIndexer(t, indexer, nil, recorder)

	response := serveCNIRequest(t, handler, "/api/v1/del", request.CniRequest{
		PodName:      oldPod.Name,
		PodNamespace: oldPod.Namespace,
		Provider:     util.OvnProvider,
		IfName:       "eth0",
		ContainerID:  "old-container",
		PrepareOnly:  true,
	})
	plan := requireCNIPlan(t, response)
	require.Equal(t, string(oldPod.UID), plan.PodUID)

	require.NoError(t, indexer.Update(&v1.Pod{Name: oldPod.Name, Namespace: oldPod.Namespace, UID: "new"}))
	commitResponse := serveCNIRequest(t, handler, "/api/v1/commit", request.CniRequest{Plan: plan})
	require.Equal(t, http.StatusNoContent, commitResponse.Code, commitResponse.Body.String())
	require.Empty(t, recorder.events)
}

func TestLegacyCNIDelIsRejectedBeforeNetworkChanges(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	response := serveCNIRequest(t, handler, "/api/v1/del", request.CniRequest{PodName: "pod", PodNamespace: "ns"})
	require.Equal(t, http.StatusUpgradeRequired, response.Code)
	require.Contains(t, response.Body.String(), "unsupported legacy CNI API")
}

func TestHandleDelPlanExecutesOVNCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, provider string
		pod            *v1.Pod
		ipamOnly       bool
	}{
		{name: "OVN missing pod", provider: util.OvnProvider},
		{name: "OVN existing pod", provider: util.OvnProvider, pod: &v1.Pod{Name: "pod", Namespace: "ns"}},
		{name: "chained IPAM", provider: "macvlan.ns", ipamOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := cniEventTestHandler(t, tc.pod, nil, &cniEventRecorder{})
			response := serveCNIRequest(t, handler, "/api/v1/del", request.CniRequest{
				PodName: "pod", PodNamespace: "ns", Provider: tc.provider, CniType: util.CniTypeName,
				ContainerID: "container", IfName: "eth0", PrepareOnly: true,
			})
			require.Equal(t, http.StatusOK, response.Code)
			var reply request.CniResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &reply))
			require.NotNil(t, reply.Plan)
			require.True(t, reply.Plan.Delete)
			require.Equal(t, tc.ipamOnly, reply.Plan.IPAMOnly)
		})
	}
}

func TestHandleDelNoNetNSHasNoEvent(t *testing.T) {
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, nil, nil, recorder)

	response := serveCNIRequest(t, handler, "/api/v1/del", request.CniRequest{
		PodName: "deleted", PodNamespace: "ns", Provider: util.OvnProvider, PrepareOnly: true,
	})
	require.Equal(t, http.StatusOK, response.Code)
	require.Empty(t, recorder.events)
}

func TestHandleWatchReturnsWhenPodIsDeleted(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns"}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	body, err := json.Marshal(request.PodWatchRequest{PodName: pod.Name, PodNamespace: pod.Namespace})
	require.NoError(t, err)
	httpRequest := httptest.NewRequest(http.MethodPost, "/api/v1/watch", bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		createHandler(handler).ServeHTTP(response, httpRequest)
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		handler.Controller.podWatchMutex.Lock()
		watching := len(handler.Controller.podWatchers) != 0
		handler.Controller.podWatchMutex.Unlock()
		if watching {
			break
		}
		time.Sleep(time.Millisecond)
	}
	handler.Controller.notifyPodDeleted(pod)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Pod watch request did not return")
	}
	require.Equal(t, http.StatusGone, response.Code)
}

func TestHandleWatchInterfaceReturnsWhenOVNInstallationIsRemoved(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	provider := cniEventProvider{interfaces: []vswitch.Interface{{
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}}}
	handler.Controller.vswitchTables = provider
	handler.Config.VswitchTables = provider

	body, err := json.Marshal(request.InterfaceWatchRequest{InterfaceName: "host-eth0"})
	require.NoError(t, err)
	httpRequest := httptest.NewRequest(http.MethodPost, "/api/v1/watch-interface", bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		createHandler(handler).ServeHTTP(response, httpRequest)
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		handler.Controller.interfaceWatchMutex.Lock()
		watching := len(handler.Controller.interfaceRemoveWatchers) != 0
		handler.Controller.interfaceWatchMutex.Unlock()
		if watching {
			break
		}
		time.Sleep(time.Millisecond)
	}
	handler.Controller.notifyCNIInterfaceRemoved("host-eth0")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("interface watch request did not return")
	}
	require.Equal(t, http.StatusGone, response.Code)
}

func TestHandleWaitInterfaceInstalledReturnsWhenOVNInstalled(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	provider := &cniEventProvider{}
	handler.Controller.vswitchTables = provider
	handler.Config.VswitchTables = provider

	body, err := json.Marshal(request.InterfaceWatchRequest{InterfaceName: "host-eth0"})
	require.NoError(t, err)
	httpRequest := httptest.NewRequest(http.MethodPost, "/api/v1/wait-interface-installed", bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		createHandler(handler).ServeHTTP(response, httpRequest)
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		handler.Controller.interfaceWatchMutex.Lock()
		watching := len(handler.Controller.interfaceStateWatchers["host-eth0"]) != 0
		handler.Controller.interfaceWatchMutex.Unlock()
		if watching {
			break
		}
		time.Sleep(time.Millisecond)
	}
	provider.interfaces = []vswitch.Interface{{
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}}
	handler.Controller.notifyCNIInterfaceInstalled("host-eth0")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("interface wait request did not return")
	}
	require.Equal(t, http.StatusNoContent, response.Code)
}

func TestHandleWaitInterfaceInstalledReturnsGoneWhenOVNInterfaceIsRemoved(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	provider := cniEventProvider{interfaces: []vswitch.Interface{{Name: "host-eth0"}}}
	handler.Controller.vswitchTables = provider
	handler.Config.VswitchTables = provider

	body, err := json.Marshal(request.InterfaceWatchRequest{InterfaceName: "host-eth0"})
	require.NoError(t, err)
	httpRequest := httptest.NewRequest(http.MethodPost, "/api/v1/wait-interface-installed", bytes.NewReader(body))
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		createHandler(handler).ServeHTTP(response, httpRequest)
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		handler.Controller.interfaceWatchMutex.Lock()
		watching := len(handler.Controller.interfaceStateWatchers["host-eth0"]) != 0
		handler.Controller.interfaceWatchMutex.Unlock()
		if watching {
			break
		}
		time.Sleep(time.Millisecond)
	}
	handler.Controller.notifyCNIInterfaceRemoved("host-eth0")
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("interface wait request did not return after removal")
	}
	require.Equal(t, http.StatusGone, response.Code)
}

func TestHandleHealth(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	request := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	response := httptest.NewRecorder()
	createHandler(handler).ServeHTTP(response, request)
	require.Equal(t, http.StatusNoContent, response.Code)
}

func TestHandleWatchReturnsNoContentWhenCanceled(t *testing.T) {
	pod := &v1.Pod{Name: "pod", Namespace: "ns"}
	handler := cniEventTestHandler(t, pod, nil, &cniEventRecorder{})
	body, err := json.Marshal(request.PodWatchRequest{PodName: pod.Name, PodNamespace: pod.Namespace})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	httpRequest := httptest.NewRequest(http.MethodPost, "/api/v1/watch", bytes.NewReader(body)).WithContext(ctx)
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		createHandler(handler).ServeHTTP(response, httpRequest)
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		handler.Controller.podWatchMutex.Lock()
		watching := len(handler.Controller.podWatchers) != 0
		handler.Controller.podWatchMutex.Unlock()
		if watching {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled Pod watch request did not return")
	}
	require.Equal(t, http.StatusNoContent, response.Code)
}

func TestHandleWatchInterfaceReturnsNoContentWhenCanceled(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	provider := cniEventProvider{interfaces: []vswitch.Interface{{
		Name:        "host-eth0",
		ExternalIDs: map[string]string{"ovn-installed": "true"},
	}}}
	handler.Controller.vswitchTables = provider
	handler.Config.VswitchTables = provider

	body, err := json.Marshal(request.InterfaceWatchRequest{InterfaceName: "host-eth0"})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	httpRequest := httptest.NewRequest(http.MethodPost, "/api/v1/watch-interface", bytes.NewReader(body)).WithContext(ctx)
	httpRequest.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		createHandler(handler).ServeHTTP(response, httpRequest)
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		handler.Controller.interfaceWatchMutex.Lock()
		watching := len(handler.Controller.interfaceRemoveWatchers) != 0
		handler.Controller.interfaceWatchMutex.Unlock()
		if watching {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled interface watch request did not return")
	}
	require.Equal(t, http.StatusNoContent, response.Code)
}

func TestHandleAddAndDelInvalidRequestHaveNoEvent(t *testing.T) {
	for _, path := range []string{"/api/v1/add", "/api/v1/del"} {
		t.Run(path, func(t *testing.T) {
			recorder := &cniEventRecorder{}
			handler := cniEventTestHandler(t, nil, nil, recorder)
			request := httptest.NewRequest(http.MethodPost, path, nil)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()

			createHandler(handler).ServeHTTP(response, request)

			require.Equal(t, http.StatusBadRequest, response.Code)
			require.Empty(t, recorder.events)
		})
	}
}

func cniEventTestHandler(t *testing.T, pod *v1.Pod, subnet *kubeovnv1.Subnet, recorder *cniEventRecorder) *cniServerHandler {
	t.Helper()
	podIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if pod != nil {
		require.NoError(t, podIndexer.Add(pod))
	}
	return cniEventTestHandlerWithPodIndexer(t, podIndexer, subnet, recorder)
}

func cniEventTestHandlerWithPodIndexer(t *testing.T, podIndexer cache.Indexer, subnet *kubeovnv1.Subnet, recorder *cniEventRecorder) *cniServerHandler {
	t.Helper()
	subnetIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if subnet != nil {
		require.NoError(t, subnetIndexer.Add(subnet))
	}
	config := &Configuration{NodeName: "node-a", VswitchTables: cniEventProvider{}}
	controller := &Controller{
		config:        config,
		podsLister:    listerv1.NewPodLister(podIndexer),
		subnetsLister: kubeovnlister.NewSubnetLister(subnetIndexer),
		recorder:      recorder,
	}
	return createCniServerHandler(config, controller)
}

type cniEventProvider struct {
	filterErr  error
	interfaces []vswitch.Interface
}

type laggingInterfaceProvider struct {
	interfaces []vswitch.Interface
	calls      int
}

func (p *laggingInterfaceProvider) Table(model.Model) table.Handle {
	return laggingInterfaceHandle{provider: p}
}

type laggingInterfaceHandle struct {
	table.Handle
	provider *laggingInterfaceProvider
}

func (h laggingInterfaceHandle) Filter(_ context.Context, _, result any) error {
	h.provider.calls++
	if h.provider.calls == 1 {
		return nil
	}
	if interfaces, ok := result.(*[]vswitch.Interface); ok {
		*interfaces = append(*interfaces, h.provider.interfaces...)
	}
	return nil
}

func (p cniEventProvider) Table(model.Model) table.Handle {
	return cniEventHandle{filterErr: p.filterErr, interfaces: p.interfaces}
}

type cniEventHandle struct {
	table.Handle
	filterErr  error
	interfaces []vswitch.Interface
}

func (h cniEventHandle) Filter(_ context.Context, _, result any) error {
	if h.filterErr != nil {
		return h.filterErr
	}
	if interfaces, ok := result.(*[]vswitch.Interface); ok {
		*interfaces = append(*interfaces, h.interfaces...)
	}
	return nil
}

func serveCNIRequest(t *testing.T, handler *cniServerHandler, path string, podRequest request.CniRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(podRequest)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	createHandler(handler).ServeHTTP(response, request)
	return response
}

func requireCNIPlan(t *testing.T, response *httptest.ResponseRecorder) *request.CNIPlan {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var cniResponse request.CniResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &cniResponse))
	require.NotNil(t, cniResponse.Plan)
	return cniResponse.Plan
}

func requireSingleCNIEvent(t *testing.T, recorder *cniEventRecorder) recordedCNIEvent {
	t.Helper()
	require.Len(t, recorder.events, 1)
	return recorder.events[0]
}
