package daemon

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/emicklei/go-restful/v3"
	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	clientset "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	gatewayCheckModeDisabled = iota
	gatewayCheckModePing
	gatewayCheckModeArping
	gatewayCheckModePingNotConcerned
	gatewayCheckModeArpingNotConcerned
)

type cniServerHandler struct {
	Config        *Configuration
	KubeClient    kubernetes.Interface
	KubeOvnClient clientset.Interface
	Controller    *Controller
}

func createCniServerHandler(config *Configuration, controller *Controller) *cniServerHandler {
	csh := &cniServerHandler{KubeClient: config.KubeClient, KubeOvnClient: config.KubeOvnClient, Config: config, Controller: controller}
	return csh
}

func (csh cniServerHandler) handleHostCNIConfDir(_ *restful.Request, resp *restful.Response) {
	if err := resp.WriteHeaderAndEntity(http.StatusOK, request.HostCNIConfDirResponse{HostCNIConfDir: csh.Config.HostCNIConfDir}); err != nil {
		klog.Errorf("failed to write host CNI config directory response, %v", err)
	}
}

func podForCNIEvent(pod *v1.Pod, podRequest *request.CniRequest) *v1.Pod {
	if pod != nil {
		return pod
	}
	return &v1.Pod{
		APIVersion: "v1", Kind: "Pod",
		Namespace: podRequest.PodNamespace,
		Name:      podRequest.PodName,
	}
}

func cniEventInterfaceNames(containerID, ifName string) []string {
	ifNames := []string{ifName}
	if ifName == "" {
		ifNames = append(ifNames, "eth0")
	}

	var names []string
	for _, name := range ifNames {
		if name == "eth0" {
			if len(containerID) >= 12 {
				names = append(names, containerID[:12]+"_h", containerID[:12]+"_c")
			}
			continue
		}
		if strings.HasPrefix(name, "pod") && len(name) == 14 {
			name = name[3 : len(name)-4]
		}
		prefixLen := 12 - len(name)
		if prefixLen < 0 || len(containerID) < prefixLen {
			continue
		}
		prefix := containerID[:prefixLen] + "_" + name
		names = append(names, prefix+"_h", prefix+"_c")
	}
	return names
}

func (csh cniServerHandler) recordCNIPodEvent(pod *v1.Pod, podRequest *request.CniRequest, eventType, reason, message string) {
	ifName := podRequest.IfName
	if ifName == "" {
		ifName = "eth0"
	}
	details := []string{podRequest.ContainerID, podRequest.NetNs, podRequest.DeviceID}
	details = append(details, cniEventInterfaceNames(podRequest.ContainerID, podRequest.IfName)...)
	for _, detail := range details {
		if detail != "" {
			message = strings.ReplaceAll(message, detail, "<redacted>")
		}
	}
	csh.Controller.recorder.Eventf(pod, eventType, reason, "%s provider=%s interface=%s node=%s", message, podRequest.Provider, ifName, csh.Config.NodeName)
}

// gatewayForCNIIPFamily returns only the gateway entries matching the address
// families configured on the container interface. A single-family pod can still
// carry a dual-stack subnet gateway annotation, but CNI route and gateway checks
// must use only gateways that the interface can actually reach.
func gatewayForCNIIPFamily(ipAddr, gateway string) string {
	if ipAddr == "" || gateway == "" || util.CheckProtocol(gateway) != kubeovnv1.ProtocolDual {
		return gateway
	}

	gateways := util.SplitTrimmed(gateway, ",")
	filtered := make([]string, 0, len(gateways))
	for _, ip := range util.SplitTrimmed(ipAddr, ",") {
		ipProtocol := util.CheckProtocol(ip)
		for _, gw := range gateways {
			if util.CheckProtocol(gw) == ipProtocol {
				filtered = append(filtered, gw)
				break
			}
		}
	}
	if len(filtered) == 0 {
		klog.Warningf("failed to match gateway %q with ip address %q, keep original gateway", gateway, ipAddr)
		return gateway
	}
	return strings.Join(filtered, ",")
}

func (csh cniServerHandler) providerExists(provider, ifName string, annotations map[string]string, appendIfName bool) (*kubeovnv1.Subnet, bool) {
	if provider == "" || provider == util.OvnProvider {
		return nil, true
	}
	providerName, providerHasIfName := strings.CutSuffix(provider, fmt.Sprintf(".%s", ifName))
	// The v1.15 multi-NIC contract allows a named OVN attachment to select a
	// legacy provider=ovn subnet explicitly through its logical_switch annotation.
	if util.IsOvnProvider(providerName) {
		logicalSwitch := logicalSwitchAnnotation(annotations, providerName, ifName, appendIfName || providerHasIfName)
		if logicalSwitch == "" && !appendIfName && !providerHasIfName {
			// The controller may publish logical_switch before the IP annotation.
			logicalSwitch = logicalSwitchAnnotation(annotations, providerName, ifName, true)
		}
		if logicalSwitch != "" {
			subnet, err := csh.Controller.subnetsLister.Get(logicalSwitch)
			if err != nil {
				klog.Errorf("failed to get subnet %s while checking provider %s: %v", logicalSwitch, provider, err)
				return nil, false
			}
			if subnet.Spec.Provider == "" || subnet.Spec.Provider == util.OvnProvider || subnet.Spec.Provider == providerName {
				return subnet.DeepCopy(), true
			}
			return nil, false
		}
	}
	subnets, err := csh.Controller.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets while checking provider %s: %v", provider, err)
		return nil, true
	}
	// for multi interface attachments the ifname is included in provider, for example, vm-overlay.default.ovn.net1
	// as a result if ifname is set, we need to append it to subnet provider when comparing with request provider
	// else no subnet will be found
	for _, subnet := range subnets {
		if subnet.Spec.Provider == providerName {
			return subnet.DeepCopy(), true
		}
	}
	return nil, false
}

func logicalSwitchAnnotation(annotations map[string]string, provider, ifName string, appendIfName bool) string {
	if annotations == nil {
		return ""
	}
	return util.GetAnnotationWithIfNameOverride(annotations, provider, ifName, util.LogicalSwitchAnnotationTemplate, appendIfName)
}

func appendIfNameForAnnotations(annotations map[string]string, provider, ifName string) bool {
	if annotations == nil || ifName == "" || strings.HasSuffix(provider, "."+ifName) {
		return false
	}
	providerWithIfName := fmt.Sprintf("%s.%s", provider, ifName)
	for _, template := range []string{util.IPAddressAnnotationTemplate, util.LogicalSwitchAnnotationTemplate} {
		if _, ok := annotations[fmt.Sprintf(template, providerWithIfName)]; ok {
			return true
		}
	}
	return false
}

type ifNameSuffixDecision int

const (
	ifNameSuffixNotRequired ifNameSuffixDecision = iota
	ifNameSuffixRequired
	ifNameSuffixUndetermined
	ifNameSuffixRejected
)

func resolveIfNameSuffixDecision(pod *v1.Pod, provider, ifName string, delegateOffset int) (ifNameSuffixDecision, error) {
	if appendIfNameForAnnotations(pod.Annotations, provider, ifName) {
		return ifNameSuffixRequired, nil
	}
	return podIfNameSuffixDecision(pod, provider, ifName, delegateOffset)
}

func parsePodNetworkAttachments(pod *v1.Pod, annotation string) ([]*nadv1.NetworkSelectionElement, error) {
	value := pod.Annotations[annotation]
	if value == "" {
		return nil, nil
	}
	attachments, err := nadutils.ParseNetworkAnnotation(value, pod.Namespace)
	if err != nil {
		return nil, err
	}
	return attachments, nil
}

// podIfNameSuffixDecision reports whether the controller allocates the
// requested interface under a provider suffixed with the interface name.
// Kube-OVN appends the requested pod interface name when an OVN NAD is
// referenced more than once by the pod. If the cached pod selection does not
// yet show the requested attachment, the required provider key is not
// determinable yet and the caller must wait for the selection or
// interface-scoped allocation to arrive. A missing selection does not prove
// that the request is the base attachment.
func podIfNameSuffixDecision(pod *v1.Pod, provider, ifName string, delegateOffset int) (ifNameSuffixDecision, error) {
	if pod == nil || ifName == "" || strings.HasSuffix(provider, "."+ifName) || !util.IsOvnProvider(provider) {
		return ifNameSuffixNotRequired, nil
	}
	providerNadName, providerNadNamespace, ok := util.GetNadBySubnetProvider(provider)
	if !ok {
		return ifNameSuffixNotRequired, nil
	}
	defaultAttachments, err := parsePodNetworkAttachments(pod, util.DefaultNetworkAnnotation)
	if err != nil {
		return ifNameSuffixUndetermined, fmt.Errorf("parse default network annotation: %w", err)
	}
	attachAttachments, err := parsePodNetworkAttachments(pod, nadv1.NetworkAttachmentAnnot)
	if err != nil {
		return ifNameSuffixUndetermined, fmt.Errorf("parse network attachment annotation: %w", err)
	}

	providerRef := util.NADReference{Namespace: providerNadNamespace, Name: providerNadName}
	var (
		refCount     util.NADReferenceCount
		requestSeen  bool
		ordinalMatch bool
	)
	for _, attach := range defaultAttachments {
		if attach.Namespace != providerRef.Namespace || attach.Name != providerRef.Name {
			continue
		}
		refCount.Add(attach)
		if attach.InterfaceRequest == ifName {
			requestSeen = true
		}
	}
	for idx, attach := range attachAttachments {
		if attach.Namespace != providerRef.Namespace || attach.Name != providerRef.Name {
			continue
		}
		refCount.Add(attach)
		if attach.InterfaceRequest == "" {
			if delegateOffset > 0 && util.MultusDefaultInterfaceName(idx, delegateOffset) == ifName {
				ordinalMatch = true
			}
			continue
		}
		if attach.InterfaceRequest == ifName {
			requestSeen = true
		}
	}
	if refCount.HasAmbiguousBaseProviders() {
		return ifNameSuffixRejected, providerRef.AmbiguousBaseProviderError()
	}
	if requestSeen {
		if refCount.Total > 1 {
			return ifNameSuffixRequired, nil
		}
		return ifNameSuffixNotRequired, nil
	}
	if ordinalMatch || ifName == "eth0" {
		return ifNameSuffixNotRequired, nil
	}
	return ifNameSuffixUndetermined, nil
}

func podNetworkAllocationForCNI(pod *v1.Pod, provider, ifName string, appendIfName bool) (ip, cidr string, macOnly bool, err error) {
	annotation := func(template string) string {
		return util.GetAnnotationWithIfNameOverride(pod.Annotations, provider, ifName, template, appendIfName)
	}
	ip = annotation(util.IPAddressAnnotationTemplate)
	cidr = annotation(util.CidrAnnotationTemplate)
	// A static IP can appear before allocation. External DHCP can complete with only a MAC.
	macOnly = ip == "" && cidr == "" && annotation(util.MacAddressAnnotationTemplate) != ""
	if annotation(util.AllocatedAnnotationTemplate) != "true" || (ip == "" && !macOnly) {
		klog.Infof("wait address for pod %s/%s provider %s", pod.Namespace, pod.Name, provider)
		return "", "", false, fmt.Errorf("no address allocated to pod %s/%s provider %s, please see kube-ovn-controller logs to find errors", pod.Namespace, pod.Name, provider)
	}
	if err := util.ValidatePodNetwork(pod.Annotations); err != nil {
		klog.Errorf("validate pod %s/%s failed, %v", pod.Namespace, pod.Name, err)
		return "", "", false, fmt.Errorf("invalid network annotations for pod %s/%s provider %s: %w", pod.Namespace, pod.Name, provider, err)
	}
	return ip, cidr, macOnly, nil
}

func (csh cniServerHandler) UpdateIPCR(podRequest request.CniRequest, subnet, ip string, appendIfName bool) error {
	klog.V(4).Infof("found subnet %s", subnet)
	ipCRName := ovs.PodNameToPortName(podRequest.PodName, podRequest.PodNamespace, podRequest.Provider)

	// for backward compatibility we will check if annotation ip address exists with ifName first and subsequently with ifname
	if appendIfName {
		ipCRName = fmt.Sprintf("%s.%s", ipCRName, podRequest.IfName)
	}
	for range 20 {
		ipCR, err := csh.KubeOvnClient.KubeovnV1().IPs().Get(context.Background(), ipCRName, metav1.GetOptions{})
		if err != nil {
			err = fmt.Errorf("failed to get ip crd for %s, %w", ip, err)
			// maybe create a backup pod with previous annotations
			klog.Error(err)
		} else if ipCR.Spec.NodeName != csh.Config.NodeName {
			ipCR := ipCR.DeepCopy()
			if ipCR.Labels == nil {
				ipCR.Labels = map[string]string{}
			}
			ipCR.Spec.NodeName = csh.Config.NodeName
			ipCR.Labels[subnet] = ""
			ipCR.Labels[util.NodeNameLabel] = csh.Config.NodeName
			if _, err := csh.KubeOvnClient.KubeovnV1().IPs().Update(context.Background(), ipCR, metav1.UpdateOptions{}); err != nil {
				err = fmt.Errorf("failed to update ip crd for %s, %w", ip, err)
				klog.Error(err)
			} else {
				return nil
			}
		}
		if err != nil {
			klog.Warningf("wait pod ip %s to be ready", ipCRName)
			time.Sleep(1 * time.Second)
		} else {
			return nil
		}
	}
	// update ip spec node is not that necessary, so we just log the error
	return nil
}

func (csh cniServerHandler) handleDel(req *restful.Request, resp *restful.Response) {
	var podRequest request.CniRequest
	var appendIfName bool

	if err := req.ReadEntity(&podRequest); err != nil {
		errMsg := fmt.Errorf("parse del request failed %w", err)
		klog.Error(errMsg)
		if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg.Error()}); err != nil {
			klog.Errorf("failed to write response, %v", err)
		}
		return
	}
	if !podRequest.PrepareOnly {
		_ = resp.WriteHeaderAndEntity(http.StatusUpgradeRequired, request.CniResponse{Err: "unsupported legacy CNI API: PrepareOnly must be true; use the CNI executor"})
		return
	}
	eventPod := podForCNIEvent(nil, &podRequest)
	recordFailure := func(stage string, err error) {
		csh.recordCNIPodEvent(eventPod, &podRequest, v1.EventTypeWarning, "PodNetworkRemoveFailed", fmt.Sprintf("stage=%s error=%v", stage, err))
	}

	// Try to get the Pod, but if it fails due to not being found, log a warning and continue.
	pod, err := csh.Controller.podsLister.Pods(podRequest.PodNamespace).Get(podRequest.PodName)
	if err != nil && !k8serrors.IsNotFound(err) {
		errMsg := fmt.Errorf("failed to retrieve Pod %s/%s: %w", podRequest.PodNamespace, podRequest.PodName, err)
		klog.Error(errMsg)
		recordFailure("get-pod", errMsg)
		if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg.Error()}); err != nil {
			klog.Errorf("failed to write response, %v", err)
		}
		return
	}
	if pod != nil {
		eventPod = pod
	}

	providerWithIfName := fmt.Sprintf("%s.%s", podRequest.Provider, podRequest.IfName)
	if podRequest.NetNs == "" && !podRequest.PrepareOnly {
		klog.Infof("skip del port request: %v", podRequest)
		resp.WriteHeader(http.StatusNoContent)
		return
	}

	klog.Infof("del port request: %v", podRequest)
	if err := csh.validatePodRequest(&podRequest); err != nil {
		klog.Error(err)
		recordFailure("validate-request", err)
		if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: err.Error()}); err != nil {
			klog.Errorf("failed to write response, %v", err)
		}
		return
	}

	var nicType string
	var vmName string
	var subnetName, ipAddress string
	oldPodName := podRequest.PodName

	// To support KubeVirt hotplug dpdk nic, use the fixed volume name before
	// determining the NIC type from the Pod request.
	if podRequest.VhostUserSocketConsumption == util.ConsumptionKubevirt {
		podRequest.VhostUserSocketVolumeName = util.VhostUserSocketVolumeName
	}

	// If the Pod was found, process its annotations and labels.
	if pod != nil {
		if pod.Annotations != nil && (util.IsOvnProvider(podRequest.Provider) || podRequest.CniType == util.CniTypeName) {
			_, ok := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, providerWithIfName)]
			if ok {
				appendIfName = true
			}
			subnet := util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.LogicalSwitchAnnotationTemplate, appendIfName)
			if subnet != "" {
				ipAddress = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.IPAddressAnnotationTemplate, appendIfName)
				subnetName = subnet
			}
			if !podRequest.PrepareOnly && subnetName != "" {
				if err = csh.Controller.removeEgressConfig(subnetName, ipAddress); err != nil {
					errMsg := fmt.Errorf("failed to remove egress configuration: %w", err)
					klog.Error(errMsg)
					recordFailure("remove-egress", errMsg)
					if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
						klog.Errorf("failed to write response, %v", err)
					}
					return
				}
			}

			switch {
			case podRequest.DeviceID != "":
				nicType = util.OffloadType
			case podRequest.VhostUserSocketVolumeName != "":
				nicType = util.DpdkType
				if !podRequest.PrepareOnly {
					err = removeShortSharedDir(pod, podRequest.VhostUserSocketVolumeName, podRequest.VhostUserSocketConsumption)
				}
				if err != nil {
					klog.Error(err.Error())
					recordFailure("remove-dpdk-dir", err)
					if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()}); err != nil {
						klog.Errorf("failed to write response: %v", err)
					}
					return
				}
			default:
				nicType = pod.Annotations[fmt.Sprintf(util.PodNicAnnotationTemplate, podRequest.Provider)]
			}

			vmName = pod.Annotations[fmt.Sprintf(util.VMAnnotationTemplate, podRequest.Provider)]
			if vmName != "" {
				podRequest.PodName = vmName
			}
		}
	} else {
		// If the Pod is not found, assign a default value.
		klog.Warningf("Pod %s not found, proceeding with NIC deletion using ContainerID and NetNs", podRequest.PodName)
		switch {
		case podRequest.DeviceID != "":
			nicType = util.OffloadType
		case podRequest.VhostUserSocketVolumeName != "":
			nicType = util.DpdkType
		default:
			nicType = util.VethType
		}
	}

	// Proceed to delete the NIC regardless of whether the Pod was found or not.
	if podRequest.PrepareOnly {
		plan := newCNIPlan(podRequest, nicType, "", "", "", "", "", "", 0, false, false, false, !strings.HasSuffix(podRequest.Provider, util.OvnProvider), gatewayCheckModeDisabled, "", oldPodName, "", "", false, nil, "", "", "", "", "", "", "", "")
		plan.IfName = podRequest.IfName
		if plan.IfName == "" {
			plan.IfName = "eth0"
		}
		plan.Delete = true
		if pod != nil {
			plan.MacAddress = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.MacAddressAnnotationTemplate, appendIfName)
			plan.Subnet = subnetName
			plan.IP = ipAddress
			plan.NicType = nicType
			if nicType == util.DpdkType {
				plan.ShortSharedDir = getShortSharedDir(pod.UID, podRequest.VhostUserSocketVolumeName)
				plan.OriginSharedDir = fmt.Sprintf("%s/pods/%s/volumes/kubernetes.io~empty-dir/%s", csh.Config.KubeletDir, pod.UID, podRequest.VhostUserSocketVolumeName)
			}
		}
		if err := resp.WriteHeaderAndEntity(http.StatusOK, request.CniResponse{Plan: plan}); err != nil {
			klog.Errorf("failed to write prepared delete response: %v", err)
		}
		return
	}
	err = csh.deleteNic(podRequest.PodName, podRequest.PodNamespace, podRequest.ContainerID, podRequest.NetNs, podRequest.DeviceID, podRequest.IfName, nicType)
	if err != nil {
		errMsg := fmt.Errorf("del nic failed %w", err)
		klog.Error(errMsg)
		recordFailure("delete-nic", errMsg)
		if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
			klog.Errorf("failed to write response, %v", err)
		}
		return
	}
	csh.recordCNIPodEvent(eventPod, &podRequest, v1.EventTypeNormal, "PodNetworkRemoved", "removed pod network")
	resp.WriteHeader(http.StatusNoContent)
}

func (csh cniServerHandler) handleCommit(req *restful.Request, resp *restful.Response) {
	var podRequest request.CniRequest
	if err := req.ReadEntity(&podRequest); err != nil || podRequest.Plan == nil {
		errMsg := "commit requires a prepared CNI plan"
		if err != nil {
			errMsg = fmt.Sprintf("parse commit request failed: %v", err)
		}
		_ = resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg})
		return
	}
	plan := podRequest.Plan
	pod, err := csh.Controller.podsLister.Pods(plan.PodNamespace).Get(plan.PodName)
	if k8serrors.IsNotFound(err) && plan.OldPodName != "" && plan.OldPodName != plan.PodName {
		pod, err = csh.Controller.podsLister.Pods(plan.PodNamespace).Get(plan.OldPodName)
	}
	if err != nil && !k8serrors.IsNotFound(err) {
		_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
		return
	}

	shouldUpdateEgress := plan.Subnet != "" && strings.HasSuffix(plan.Provider, util.OvnProvider)
	if plan.Delete && plan.Subnet != "" && (util.IsOvnProvider(plan.Provider) || plan.CniType == util.CniTypeName) {
		shouldUpdateEgress = true
	}
	if shouldUpdateEgress {
		subnet, subnetErr := csh.Controller.subnetsLister.Get(plan.Subnet)
		if subnetErr != nil {
			_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: subnetErr.Error()})
			return
		}
		if plan.Delete {
			if err = csh.Controller.removeEgressConfig(plan.Subnet, plan.IP); err != nil {
				_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
				return
			}
		} else if err = csh.Controller.addEgressConfig(subnet, plan.IP); err != nil {
			_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
			return
		}
	}

	if !plan.Delete && plan.DeviceID != "" && pod != nil && csh.Config.KubeClient != nil && podRequest.Execution != nil && podRequest.Execution.HostNicName != "" {
		patch := util.KVPatch{
			fmt.Sprintf(util.VfRepresentorNameTemplate, plan.Provider): podRequest.Execution.HostNicName,
			fmt.Sprintf(util.VfNameTemplate, plan.Provider):            podRequest.Execution.ContainerNicName,
			fmt.Sprintf(util.PodNicAnnotationTemplate, plan.Provider):  util.SriovNicType,
		}
		if err = util.PatchAnnotations(csh.Config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
			_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
			return
		}
	}

	if !plan.Delete && plan.LocalnetSubnet != "" && podRequest.Execution != nil {
		csh.Controller.enqueueServicesForUnderlaySubnet(plan.LocalnetSubnet)
	}

	if pod != nil {
		reason := "PodNetworkConfigured"
		message := fmt.Sprintf("subnet=%s ip=%s mac=%s", plan.Subnet, plan.IP, plan.MacAddress)
		if plan.Delete {
			reason = "PodNetworkRemoved"
			message = "removed pod network"
		}
		requestCopy := request.CniRequest{PodName: pod.Name, PodNamespace: pod.Namespace, Provider: plan.Provider, IfName: plan.IfName, ContainerID: plan.ContainerID, NetNs: plan.NetNs, DeviceID: plan.DeviceID}
		csh.recordCNIPodEvent(pod, &requestCopy, v1.EventTypeNormal, reason, message)
	}
	resp.WriteHeader(http.StatusNoContent)
}
