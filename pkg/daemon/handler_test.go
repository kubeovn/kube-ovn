package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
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
		ContainerID: "short", IfName: "interface-name-longer-than-twelve",
	}
	require.NotPanics(t, func() {
		handler.recordCNIPodEvent(
			podForCNIEvent(nil, podRequest), podRequest, v1.EventTypeWarning, "PodNetworkConfigureFailed", "stage=configure-nic error=boom",
		)
	})
	require.Contains(t, requireSingleCNIEvent(t, recorder).message, "error=boom")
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

func TestHandleAddWaitsForInterfaceAllocationOnSharedNAD(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			provider    = "attachnet.default.ovn"
			ifName      = "net1"
			primaryIP   = "10.0.0.2"
			secondaryIP = "10.0.0.3"
			cidr        = "10.0.0.0/24"
			subnetName  = "shared-subnet"
		)
		attachment := provider + "." + ifName
		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{Provider: provider, CIDRBlock: cidr},
		}
		pod := &v1.Pod{
			Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot:                                `[{"name":"attachnet","namespace":"default","interface":"net1"}]`,
				util.DefaultNetworkAnnotation:                               "default/attachnet",
				fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
				fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     primaryIP,
				fmt.Sprintf(util.CidrAnnotationTemplate, provider):          cidr,
				fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
			},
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
		time.AfterFunc(time.Millisecond, func() {
			allocatedPod := pod.DeepCopy()
			// The controller publishes interface-scoped annotations only after
			// the base (primary interface) allocation already exists.
			allocatedPod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, attachment)] = "true"
			allocatedPod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, attachment)] = secondaryIP
			allocatedPod.Annotations[fmt.Sprintf(util.CidrAnnotationTemplate, attachment)] = cidr
			allocatedPod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, attachment)] = "00:00:00:00:00:03"
			allocatedPod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, attachment)] = subnetName
			allocatedPod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, attachment)] = "true"
			updateErr = indexer.Update(allocatedPod)
		})

		start := time.Now()
		response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
			CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
			Provider: provider, IfName: ifName, PrepareOnly: true,
		})
		require.GreaterOrEqual(t, time.Since(start), time.Millisecond)
		synctest.Wait()
		require.NoError(t, updateErr)
		plan := requireCNIPlan(t, response)
		require.Equal(t, secondaryIP, plan.IP, "must use the interface-scoped allocation, not the primary interface address")
		require.True(t, plan.AppendIfName)
		require.Equal(t, subnetName, plan.Subnet)
	})
}

func TestHandleAddSingleInterfaceLessSecondaryUsesRequestOffset(t *testing.T) {
	const (
		provider   = "attachnet.default.ovn"
		ifName     = "net1"
		baseIP     = "10.0.0.2"
		cidr       = "10.0.0.0/24"
		subnetName = "shared-subnet"
	)
	subnet := &kubeovnv1.Subnet{
		Name: subnetName,
		Spec: kubeovnv1.SubnetSpec{Provider: provider, CIDRBlock: cidr},
	}
	pod := &v1.Pod{
		Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
		Annotations: map[string]string{
			nadv1.NetworkAttachmentAnnot:                                "default/attachnet",
			fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
			fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     baseIP,
			fmt.Sprintf(util.CidrAnnotationTemplate, provider):          cidr,
			fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
		},
	}
	handler := cniEventTestHandler(t, pod, subnet, &cniEventRecorder{})
	handler.KubeOvnClient = kubeovnfake.NewSimpleClientset(&kubeovnv1.IP{
		Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider),
		Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
	})
	offset := 1
	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
		Provider: provider, IfName: ifName, PrepareOnly: true,
		MultusDelegateOffset: &offset,
	})
	plan := requireCNIPlan(t, response)
	require.Equal(t, baseIP, plan.IP)
	require.False(t, plan.AppendIfName)
}

func TestPodIfNameSuffixDecisionMissingOffset(t *testing.T) {
	const provider = "attachnet.default.ovn"
	pod := &v1.Pod{
		Name: "pod", Namespace: "ns",
		Annotations: map[string]string{nadv1.NetworkAttachmentAnnot: "default/attachnet"},
	}
	decision, err := podIfNameSuffixDecision(pod, provider, "net1", 0)
	require.NoError(t, err)
	require.Equal(t, ifNameSuffixUndetermined, decision)
}

func TestHandleAddReturnsClearErrorOnMultusOffsetFailure(t *testing.T) {
	const provider = "attachnet.default.ovn"
	pod := &v1.Pod{
		Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
		Annotations: map[string]string{
			nadv1.NetworkAttachmentAnnot: "default/attachnet",
		},
	}
	recorder := &cniEventRecorder{}
	handler := cniEventTestHandler(t, pod, nil, recorder)
	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
		Provider: provider, IfName: "net1", PrepareOnly: true,
		MultusDelegateOffsetError: "read mount info /proc/self/mountinfo: permission denied",
	})
	require.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "failed to resolve Multus delegate offset")
	require.Contains(t, response.Body.String(), "permission denied")
	require.Contains(t, requireSingleCNIEvent(t, recorder).message, "stage=multus-delegate-offset")
}

func TestHandleAddExplicitInterfaceIgnoresMultusOffsetFailure(t *testing.T) {
	const (
		provider   = "attachnet.default.ovn"
		ifName     = "net1"
		baseIP     = "10.0.0.2"
		cidr       = "10.0.0.0/24"
		subnetName = "shared-subnet"
	)
	subnet := &kubeovnv1.Subnet{Name: subnetName, Spec: kubeovnv1.SubnetSpec{Provider: provider, CIDRBlock: cidr}}
	pod := &v1.Pod{
		Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
		Annotations: map[string]string{
			nadv1.NetworkAttachmentAnnot:                                `[{"name":"attachnet","namespace":"default","interface":"net1"}]`,
			fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
			fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     baseIP,
			fmt.Sprintf(util.CidrAnnotationTemplate, provider):          cidr,
			fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
			fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
		},
	}
	handler := cniEventTestHandler(t, pod, subnet, &cniEventRecorder{})
	handler.KubeOvnClient = kubeovnfake.NewSimpleClientset(&kubeovnv1.IP{
		Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider),
		Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
	})
	response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
		CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
		Provider: provider, IfName: ifName, PrepareOnly: true,
		MultusDelegateOffsetError: "no Multus CNI configuration found in /etc/cni/net.d",
	})
	plan := requireCNIPlan(t, response)
	require.Equal(t, baseIP, plan.IP)
}

type podIfNameSuffixDecisionCase struct {
	name           string
	annotations    map[string]string
	provider       string
	ifName         string
	delegateOffset int
	want           ifNameSuffixDecision
	wantErr        string
}

func runPodIfNameSuffixDecisionCases(t *testing.T, cases []podIfNameSuffixDecisionCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			offset := tc.delegateOffset
			if offset == 0 {
				offset = 1
			}
			pod := &v1.Pod{Name: "pod", Namespace: "ns", Annotations: tc.annotations}
			decision, err := podIfNameSuffixDecision(pod, tc.provider, tc.ifName, offset)
			require.Equal(t, tc.want, decision)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestPodIfNameSuffixDecisionExplicitInterfaces(t *testing.T) {
	const provider = "attachnet.default.ovn"
	runPodIfNameSuffixDecisionCases(t, []podIfNameSuffixDecisionCase{
		{
			name: "default and secondary on same NAD",
			annotations: map[string]string{
				util.DefaultNetworkAnnotation: "default/attachnet",
				nadv1.NetworkAttachmentAnnot:  `[{"name":"attachnet","namespace":"default","interface":"net1"}]`,
			},
			provider: provider, ifName: "net1", want: ifNameSuffixRequired,
		},
		{
			name: "two secondary interfaces on same NAD",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default","interface":"net1"},{"name":"attachnet","namespace":"default","interface":"net2"}]`,
			},
			provider: provider, ifName: "net2", want: ifNameSuffixRequired,
		},
		{
			name: "single secondary interface on its own NAD",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default","interface":"net1"}]`,
			},
			provider: provider, ifName: "net1", want: ifNameSuffixNotRequired,
		},
		{
			name: "primary interface",
			annotations: map[string]string{
				util.DefaultNetworkAnnotation: "default/attachnet",
			},
			provider: provider, ifName: "eth0", want: ifNameSuffixNotRequired,
		},
		{
			name: "non-OVN provider",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default","interface":"net1"}]`,
			},
			provider: "macvlan.default", ifName: "net1", want: ifNameSuffixNotRequired,
		},
	})
}

func TestPodIfNameSuffixDecisionInterfaceLess(t *testing.T) {
	const provider = "attachnet.default.ovn"
	sharedDefault := map[string]string{
		util.DefaultNetworkAnnotation: "default/attachnet",
		nadv1.NetworkAttachmentAnnot:  "default/attachnet",
	}
	runPodIfNameSuffixDecisionCases(t, []podIfNameSuffixDecisionCase{
		{
			name: "mixed selection suffixes explicit interface",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default"},{"name":"attachnet","namespace":"default","interface":"net2"}]`,
			},
			provider: provider, ifName: "net2", want: ifNameSuffixRequired,
		},
		{
			name: "mixed selection keeps interface-less ordinal on base provider",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default"},{"name":"attachnet","namespace":"default","interface":"net2"}]`,
			},
			provider: provider, ifName: "net1", want: ifNameSuffixNotRequired,
		},
		{
			name: "only interface-less reference cached while net2 is pending",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default"}]`,
			},
			provider: provider, ifName: "net2", want: ifNameSuffixUndetermined,
		},
		{
			name: "secondary interface annotation not yet visible",
			annotations: map[string]string{
				util.DefaultNetworkAnnotation: "default/attachnet",
			},
			provider: provider, ifName: "pod7e0055a6880", want: ifNameSuffixUndetermined,
		},
		{
			name:        "secondary interface selection not in cache",
			annotations: map[string]string{},
			provider:    provider, ifName: "net1", want: ifNameSuffixUndetermined,
		},
		{
			name:        "primary interface selection not in cache",
			annotations: map[string]string{},
			provider:    provider, ifName: "eth0", want: ifNameSuffixNotRequired,
		},
		{
			name: "second secondary interface annotation not yet visible",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default","interface":"pod7e0055a6880"}]`,
			},
			provider: provider, ifName: "pod48802102d24", want: ifNameSuffixUndetermined,
		},
		{
			name: "single interface-less secondary on its own NAD",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: "default/attachnet",
			},
			provider: provider, ifName: "net1", want: ifNameSuffixNotRequired,
		},
		{
			name:        "interface-less secondary shares default network NAD",
			annotations: sharedDefault,
			provider:    provider, ifName: "net1", want: ifNameSuffixRejected,
			wantErr: "specify interface in " + nadv1.NetworkAttachmentAnnot,
		},
		{
			name:        "interface-less secondary with non-zero Multus delegate offset",
			annotations: sharedDefault,
			provider:    provider, ifName: "net2", delegateOffset: 2, want: ifNameSuffixRejected,
			wantErr: "specify interface in " + nadv1.NetworkAttachmentAnnot,
		},
		{
			name: "two interface-less secondaries on same NAD",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default"},{"name":"attachnet","namespace":"default"}]`,
			},
			provider: provider, ifName: "net2", want: ifNameSuffixRejected,
			wantErr: "specify interface in " + nadv1.NetworkAttachmentAnnot,
		},
	})
}

func TestPodIfNameSuffixDecisionNonZeroDelegateOffset(t *testing.T) {
	const provider = "attachnet.default.ovn"
	runPodIfNameSuffixDecisionCases(t, []podIfNameSuffixDecisionCase{
		{
			name: "single interface-less secondary with defaultNetworks offset",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: "default/attachnet",
			},
			provider: provider, ifName: "net2", delegateOffset: 2, want: ifNameSuffixNotRequired,
		},
		{
			name: "mixed selection interface-less ordinal with defaultNetworks offset",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default"},{"name":"attachnet","namespace":"default","interface":"custom0"}]`,
			},
			provider: provider, ifName: "net2", delegateOffset: 2, want: ifNameSuffixNotRequired,
		},
		{
			name: "mixed selection explicit interface with defaultNetworks offset",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: `[{"name":"attachnet","namespace":"default"},{"name":"attachnet","namespace":"default","interface":"custom0"}]`,
			},
			provider: provider, ifName: "custom0", delegateOffset: 2, want: ifNameSuffixRequired,
		},
	})
}

func TestPodIfNameSuffixDecisionAnnotationErrors(t *testing.T) {
	const provider = "attachnet.default.ovn"
	runPodIfNameSuffixDecisionCases(t, []podIfNameSuffixDecisionCase{
		{
			name: "invalid network attachment annotation",
			annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot: "[",
			},
			provider: provider, ifName: "net1", want: ifNameSuffixUndetermined, wantErr: "parse network attachment annotation",
		},
		{
			name: "invalid default network annotation",
			annotations: map[string]string{
				util.DefaultNetworkAnnotation: "[",
			},
			provider: provider, ifName: "eth0", want: ifNameSuffixUndetermined, wantErr: "parse default network annotation",
		},
	})
}

func TestHandleAddRejectsInterfaceLessSharedNAD(t *testing.T) {
	const provider = "attachnet.default.ovn"
	pod := &v1.Pod{
		Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
		Annotations: map[string]string{
			util.DefaultNetworkAnnotation: "default/attachnet",
			nadv1.NetworkAttachmentAnnot:  "default/attachnet",
		},
	}
	subnet := &kubeovnv1.Subnet{Name: "shared-subnet", Spec: kubeovnv1.SubnetSpec{Provider: provider}}
	for _, ifName := range []string{"net1", "net2"} {
		t.Run(ifName, func(t *testing.T) {
			recorder := &cniEventRecorder{}
			handler := cniEventTestHandler(t, pod, subnet, recorder)
			handler.KubeOvnClient = kubeovnfake.NewSimpleClientset()
			response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
				CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
				Provider: provider, IfName: ifName, PrepareOnly: true,
			})
			require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "without explicit interface names")
			require.Contains(t, response.Body.String(), nadv1.NetworkAttachmentAnnot)
			require.Contains(t, requireSingleCNIEvent(t, recorder).message, "stage=shared-nad-interface")
			require.Empty(t, handler.KubeOvnClient.(*kubeovnfake.Clientset).Actions())
		})
	}
}

func TestHandleAddWaitsForMixedSharedNADSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			provider    = "attachnet.default.ovn"
			ifName      = "net2"
			primaryIP   = "10.0.0.2"
			secondaryIP = "10.0.0.3"
			cidr        = "10.0.0.0/24"
			subnetName  = "shared-subnet"
		)
		attachment := provider + "." + ifName
		const interfaceLessSelection = `[{"name":"attachnet","namespace":"default"}]`
		const mixedSelection = `[{"name":"attachnet","namespace":"default"},{"name":"attachnet","namespace":"default","interface":"net2"}]`
		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{Provider: provider, CIDRBlock: cidr},
		}
		pod := &v1.Pod{
			Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot:                                interfaceLessSelection,
				fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
				fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     primaryIP,
				fmt.Sprintf(util.CidrAnnotationTemplate, provider):          cidr,
				fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
			},
		}
		recorder := &cniEventRecorder{}
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, indexer.Add(pod))
		handler := cniEventTestHandlerWithPodIndexer(t, indexer, subnet, recorder)
		handler.KubeOvnClient = kubeovnfake.NewSimpleClientset(
			&kubeovnv1.IP{
				Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider),
				Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
			},
			&kubeovnv1.IP{
				Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, attachment),
				Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
			},
		)

		var selectionErr, allocationErr error
		time.AfterFunc(time.Millisecond, func() {
			selected := pod.DeepCopy()
			selected.Annotations[nadv1.NetworkAttachmentAnnot] = mixedSelection
			selectionErr = indexer.Update(selected)
		})
		time.AfterFunc(1500*time.Millisecond, func() {
			allocated := pod.DeepCopy()
			allocated.Annotations[nadv1.NetworkAttachmentAnnot] = mixedSelection
			allocated.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, attachment)] = "true"
			allocated.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, attachment)] = secondaryIP
			allocated.Annotations[fmt.Sprintf(util.CidrAnnotationTemplate, attachment)] = cidr
			allocated.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, attachment)] = "00:00:00:00:00:03"
			allocated.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, attachment)] = subnetName
			allocated.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, attachment)] = "true"
			allocationErr = indexer.Update(allocated)
		})

		start := time.Now()
		response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
			CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
			Provider: provider, IfName: ifName, PrepareOnly: true,
		})
		require.GreaterOrEqual(t, time.Since(start), 2*time.Second)
		synctest.Wait()
		require.NoError(t, selectionErr)
		require.NoError(t, allocationErr)
		plan := requireCNIPlan(t, response)
		require.Equal(t, secondaryIP, plan.IP, "must wait for the scoped net2 allocation, not reuse the cached base allocation")
		require.True(t, plan.AppendIfName)
		require.Equal(t, subnetName, plan.Subnet)
	})
}

func TestHandleAddWaitsWhenSelectionNotCached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			provider    = "attachnet.default.ovn"
			ifName      = "net2"
			primaryIP   = "10.0.0.2"
			secondaryIP = "10.0.0.3"
			cidr        = "10.0.0.0/24"
			subnetName  = "shared-subnet"
		)
		attachment := provider + "." + ifName
		const explicitSelection = `[{"name":"attachnet","namespace":"default","interface":"net2"}]`
		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{Provider: provider, CIDRBlock: cidr},
		}
		pod := &v1.Pod{
			Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
			Annotations: map[string]string{
				fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
				fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     primaryIP,
				fmt.Sprintf(util.CidrAnnotationTemplate, provider):          cidr,
				fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
			},
		}
		recorder := &cniEventRecorder{}
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, indexer.Add(pod))
		handler := cniEventTestHandlerWithPodIndexer(t, indexer, subnet, recorder)
		handler.KubeOvnClient = kubeovnfake.NewSimpleClientset(
			&kubeovnv1.IP{
				Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, provider),
				Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
			},
			&kubeovnv1.IP{
				Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, attachment),
				Spec: kubeovnv1.IPSpec{NodeName: handler.Config.NodeName},
			},
		)

		var selectionErr, allocationErr error
		time.AfterFunc(time.Millisecond, func() {
			selected := pod.DeepCopy()
			selected.Annotations[util.DefaultNetworkAnnotation] = "default/attachnet"
			selected.Annotations[nadv1.NetworkAttachmentAnnot] = explicitSelection
			selectionErr = indexer.Update(selected)
		})
		time.AfterFunc(1500*time.Millisecond, func() {
			allocated := pod.DeepCopy()
			allocated.Annotations[util.DefaultNetworkAnnotation] = "default/attachnet"
			allocated.Annotations[nadv1.NetworkAttachmentAnnot] = explicitSelection
			allocated.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, attachment)] = "true"
			allocated.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, attachment)] = secondaryIP
			allocated.Annotations[fmt.Sprintf(util.CidrAnnotationTemplate, attachment)] = cidr
			allocated.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, attachment)] = "00:00:00:00:00:03"
			allocated.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, attachment)] = subnetName
			allocated.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, attachment)] = "true"
			allocationErr = indexer.Update(allocated)
		})

		start := time.Now()
		response := serveCNIRequest(t, handler, "/api/v1/add", request.CniRequest{
			CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
			Provider: provider, IfName: ifName, PrepareOnly: true,
		})
		require.GreaterOrEqual(t, time.Since(start), 2*time.Second)
		synctest.Wait()
		require.NoError(t, selectionErr)
		require.NoError(t, allocationErr)
		plan := requireCNIPlan(t, response)
		require.Equal(t, secondaryIP, plan.IP, "must wait for selection and scoped allocation, not reuse the primary base allocation")
		require.True(t, plan.AppendIfName)
	})
}

func TestHandleAddWaitsOnInvalidNetworkAnnotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			provider   = "attachnet.default.ovn"
			primaryIP  = "10.0.0.2"
			cidr       = "10.0.0.0/24"
			subnetName = "shared-subnet"
		)
		subnet := &kubeovnv1.Subnet{
			Name: subnetName,
			Spec: kubeovnv1.SubnetSpec{Provider: provider, CIDRBlock: cidr},
		}
		pod := &v1.Pod{
			Name: "pod", Namespace: "ns", UID: types.UID("real-uid"),
			Annotations: map[string]string{
				nadv1.NetworkAttachmentAnnot:                                "[",
				fmt.Sprintf(util.AllocatedAnnotationTemplate, provider):     "true",
				fmt.Sprintf(util.IPAddressAnnotationTemplate, provider):     primaryIP,
				fmt.Sprintf(util.CidrAnnotationTemplate, provider):          cidr,
				fmt.Sprintf(util.MacAddressAnnotationTemplate, provider):    "00:00:00:00:00:02",
				fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider): subnetName,
			},
		}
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
			Provider: provider, IfName: "net1", PrepareOnly: true,
		})
		require.GreaterOrEqual(t, time.Since(start), time.Second)
		require.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
		require.Contains(t, response.Body.String(), "failed to determine interface-scoped annotations")
		event := requireSingleCNIEvent(t, recorder)
		require.Contains(t, event.message, "stage=wait-address")
		require.Empty(t, client.Actions())
	})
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
			nadv1.NetworkAttachmentAnnot:                                `[{"name":"attachnet","namespace":"default","interface":"net1"}]`,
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
	filterErr error
}

func (p cniEventProvider) Table(model.Model) table.Handle {
	return cniEventHandle{filterErr: p.filterErr}
}

type cniEventHandle struct {
	table.Handle
	filterErr error
}

func (h cniEventHandle) Filter(context.Context, any, any) error {
	return h.filterErr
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

func TestHostCNIConfDirEndpoint(t *testing.T) {
	handler := cniEventTestHandler(t, nil, nil, &cniEventRecorder{})
	handler.Config.HostCNIConfDir = "/custom/cni/net.d"
	req := httptest.NewRequest(http.MethodGet, "/api/v1/host-cni-conf-dir", nil)
	response := httptest.NewRecorder()
	createHandler(handler).ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var got request.HostCNIConfDirResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &got))
	require.Equal(t, "/custom/cni/net.d", got.HostCNIConfDir)
}
