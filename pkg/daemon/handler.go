package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/emicklei/go-restful/v3"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	clientset "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned"
	cniexec "github.com/kubeovn/kube-ovn/pkg/cni"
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

	names := make([]string, 0, len(ifNames)*2)
	for _, name := range ifNames {
		hostName, containerName := util.GenerateNicName(containerID, name)
		names = append(names, hostName, containerName)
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

func (csh cniServerHandler) handleAdd(req *restful.Request, resp *restful.Response) {
	podRequest := request.CniRequest{}
	if err := req.ReadEntity(&podRequest); err != nil {
		errMsg := fmt.Errorf("parse add request failed %w", err)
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
		csh.recordCNIPodEvent(eventPod, &podRequest, v1.EventTypeWarning, "PodNetworkConfigureFailed", fmt.Sprintf("stage=%s error=%v", stage, err))
	}
	klog.V(5).Infof("request body is %v", podRequest)
	var podSubnet *kubeovnv1.Subnet

	klog.Infof("add port request: %v", podRequest)
	if err := csh.validatePodRequest(&podRequest); err != nil {
		klog.Error(err)
		recordFailure("validate-request", err)
		if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: err.Error()}); err != nil {
			klog.Errorf("failed to write response, %v", err)
		}
		return
	}

	var gatewayCheckMode int
	var macAddr, ip, ipAddr, cidr, gw, subnet, ingress, egress, ingressBurst, egressBurst, providerNetwork, ifName, nicType, podNicName, vmName, latency, limit, loss, jitter, u2oInterconnectionIP, oldPodName string
	var routes []request.Route
	var isDefaultRoute, noIPAM, macOnly, routedSubnet bool
	var pod *v1.Pod
	var err, allocationErr error

	var appendIfName bool

	for range 20 {
		if pod, err = csh.Controller.podsLister.Pods(podRequest.PodNamespace).Get(podRequest.PodName); err != nil {
			errMsg := fmt.Errorf("get pod %s/%s failed %w", podRequest.PodNamespace, podRequest.PodName, err)
			klog.Error(errMsg)
			recordFailure("get-pod", errMsg)
			if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}
		if podRequest.PodUID != "" && string(pod.UID) != podRequest.PodUID {
			errMsg := fmt.Errorf("pod %s/%s was replaced before CNI prepare", podRequest.PodNamespace, podRequest.PodName)
			klog.Error(errMsg)
			recordFailure("get-pod", errMsg)
			_ = resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: errMsg.Error()})
			return
		}
		eventPod = pod
		// Match the effective annotation key used below when building the plan.
		// This must happen before providerExists so stale interface-specific
		// annotations cannot select a different subnet for validation.
		appendIfName = appendIfNameForAnnotations(pod.Annotations, podRequest.Provider, podRequest.IfName)
		var exist bool
		podSubnet, exist = csh.providerExists(podRequest.Provider, podRequest.IfName, pod.Annotations, appendIfName)
		if !exist {
			errMsg := fmt.Errorf("provider %s is not bound to any subnet", podRequest.Provider)
			klog.Error(errMsg)
			recordFailure("provider", errMsg)
			if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}
		if !pod.DeletionTimestamp.IsZero() {
			err := fmt.Errorf("pod %s/%s is terminating", podRequest.PodNamespace, podRequest.PodName)
			recordFailure("prepare-terminating-pod", err)
			if err := resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: err.Error()}); err != nil {
				klog.Errorf("failed to write response: %v", err)
			}
			return
		}

		ip, cidr, macOnly, allocationErr = podNetworkAllocationForCNI(pod, podRequest.Provider, podRequest.IfName, appendIfName)
		if allocationErr != nil {
			cniWaitAddressResult.WithLabelValues(nodeName).Inc()
			time.Sleep(time.Second)
			continue
		}

		gw = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.GatewayAnnotationTemplate, appendIfName)
		subnet = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.LogicalSwitchAnnotationTemplate, appendIfName)
		ingress = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.IngressRateAnnotationTemplate, appendIfName)
		egress = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.EgressRateAnnotationTemplate, appendIfName)
		ingressBurst = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.IngressBurstAnnotationTemplate, appendIfName)
		egressBurst = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.EgressBurstAnnotationTemplate, appendIfName)
		latency = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosLatencyAnnotationTemplate, appendIfName)
		limit = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosLimitAnnotationTemplate, appendIfName)
		loss = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosLossAnnotationTemplate, appendIfName)
		jitter = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosJitterAnnotationTemplate, appendIfName)
		providerNetwork = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.ProviderNetworkTemplate, appendIfName)
		vmName = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.VMAnnotationTemplate, appendIfName)
		routedSubnet = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.RoutedSubnetAnnotationTemplate, appendIfName) == "true"
		ipAddr, noIPAM, err = util.GetIPAddrWithMaskForCNIHostMask(ip, cidr, routedSubnet)
		if err != nil {
			errMsg := fmt.Errorf("failed to get ip address with mask, %w", err)
			klog.Error(errMsg)
			recordFailure("parse-address", errMsg)
			if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}
		gw = gatewayForCNIIPFamily(ipAddr, gw)

		oldPodName = podRequest.PodName
		if s := pod.Annotations[fmt.Sprintf(util.RoutesAnnotationTemplate, podRequest.Provider)]; s != "" {
			if err = json.Unmarshal([]byte(s), &routes); err != nil {
				errMsg := fmt.Errorf("invalid routes for pod %s/%s: %w", pod.Namespace, pod.Name, err)
				klog.Error(errMsg)
				recordFailure("parse-routes", errMsg)
				if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
					klog.Errorf("failed to write response: %v", err)
				}
				return
			}
		}
		if ifName = podRequest.IfName; ifName == "" {
			ifName = "eth0"
		}

		// To support KubeVirt hotplug dpdk nic, forbidden set the volume name
		if podRequest.VhostUserSocketConsumption == util.ConsumptionKubevirt {
			podRequest.VhostUserSocketVolumeName = util.VhostUserSocketVolumeName
		}

		switch {
		case podRequest.DeviceID != "":
			nicType = util.OffloadType
		case podRequest.VhostUserSocketVolumeName != "":
			nicType = util.DpdkType
			if podRequest.PrepareOnly {
				_, err = shortSharedDirOrigin(pod, podRequest.VhostUserSocketVolumeName, csh.Config.KubeletDir)
			} else {
				err = createShortSharedDir(pod, podRequest.VhostUserSocketVolumeName, podRequest.VhostUserSocketConsumption, csh.Config.KubeletDir)
			}
			if err != nil {
				klog.Error(err.Error())
				recordFailure("prepare-dpdk", err)
				if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()}); err != nil {
					klog.Errorf("failed to write response: %v", err)
				}
				return
			}
		default:
			nicType = pod.Annotations[fmt.Sprintf(util.PodNicAnnotationTemplate, podRequest.Provider)]
		}

		switch pod.Annotations[fmt.Sprintf(util.DefaultRouteAnnotationTemplate, podRequest.Provider)] {
		case "true":
			isDefaultRoute = true
		case "false":
			isDefaultRoute = false
		default:
			isDefaultRoute = ifName == "eth0"
		}

		if !macOnly && isDefaultRoute && pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podRequest.Provider)] != "true" && util.IsOvnProvider(podRequest.Provider) {
			klog.Infof("wait route ready for pod %s/%s provider %s", podRequest.PodNamespace, podRequest.PodName, podRequest.Provider)
			cniWaitRouteResult.WithLabelValues(nodeName).Inc()
			time.Sleep(1 * time.Second)
			continue
		}

		if vmName != "" {
			podRequest.PodName = vmName
		}

		break
	}

	if allocationErr != nil {
		klog.Error(allocationErr)
		recordFailure("wait-address", allocationErr)
		if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: allocationErr.Error()}); err != nil {
			klog.Errorf("failed to write response, %v", err)
		}
		return
	}

	if subnet == "" && podSubnet != nil {
		subnet = podSubnet.Name
	}
	if !noIPAM {
		if err := csh.UpdateIPCR(podRequest, subnet, ip, appendIfName); err != nil {
			recordFailure("update-ip-cr", err)
			if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}
	}

	if !macOnly && isDefaultRoute && pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podRequest.Provider)] != "true" && util.IsOvnProvider(podRequest.Provider) {
		err := fmt.Errorf("route is not ready for pod %s/%s provider %s, please see kube-ovn-controller logs to find errors", pod.Namespace, pod.Name, podRequest.Provider)
		klog.Error(err)
		recordFailure("wait-route", err)
		if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()}); err != nil {
			klog.Errorf("failed to write response, %v", err)
		}
		return
	}

	var mtu int
	routes = append(podRequest.Routes, routes...)
	// The OVN and chained-CNI paths have different ownership and execution semantics.
	//nolint:gocritic // keep the plan branches explicit
	if strings.HasSuffix(podRequest.Provider, util.OvnProvider) && subnet != "" {
		podSubnet, err := csh.Controller.subnetsLister.Get(subnet)
		if err != nil {
			errMsg := fmt.Errorf("failed to get subnet %s: %w", subnet, err)
			klog.Error(errMsg)
			recordFailure("get-subnet", errMsg)
			if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response: %v", err)
			}
			return
		}

		if podSubnet.Status.U2OInterconnectionIP == "" && podSubnet.Spec.U2OInterconnection {
			errMsg := fmt.Errorf("failed to generate u2o ip on subnet %s", podSubnet.Name)
			klog.Error(errMsg)
			recordFailure("u2o-address", errMsg)
			return
		}

		if podSubnet.Status.U2OInterconnectionIP != "" && podSubnet.Spec.U2OInterconnection {
			u2oInterconnectionIP = podSubnet.Status.U2OInterconnectionIP
		}

		var vmMigration bool
		subnetHasVlan := podSubnet.Spec.Vlan != ""
		// skip ping check gateway for pods during live migration
		if pod.Annotations[kubevirtv1.MigrationJobNameAnnotation] == "" {
			if subnetHasVlan && !podSubnet.Spec.LogicalGateway {
				if podSubnet.Spec.DisableGatewayCheck {
					gatewayCheckMode = gatewayCheckModeArpingNotConcerned
				} else {
					gatewayCheckMode = gatewayCheckModeArping
				}
			} else {
				if podSubnet.Spec.DisableGatewayCheck {
					gatewayCheckMode = gatewayCheckModePingNotConcerned
				} else {
					gatewayCheckMode = gatewayCheckModePing
				}
			}
		} else {
			vmMigration = true
		}
		if pod.Annotations[fmt.Sprintf(util.ActivationStrategyTemplate, podRequest.Provider)] != "" {
			gatewayCheckMode = gatewayCheckModeDisabled
		}

		if podSubnet.Spec.Mtu > 0 {
			mtu = int(podSubnet.Spec.Mtu)
		} else {
			if providerNetwork != "" && !podSubnet.Spec.LogicalGateway && !podSubnet.Spec.U2OInterconnection {
				node, err := csh.Controller.nodesLister.Get(csh.Config.NodeName)
				if err != nil {
					errMsg := fmt.Errorf("failed to get node %s: %w", csh.Config.NodeName, err)
					klog.Error(errMsg)
					recordFailure("get-node", errMsg)
					if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
						klog.Errorf("failed to write response: %v", err)
					}
					return
				}
				mtuStr := node.Labels[fmt.Sprintf(util.ProviderNetworkMtuTemplate, providerNetwork)]
				if mtuStr != "" {
					var errMsg error
					if mtu, err = strconv.Atoi(mtuStr); err != nil {
						errMsg = fmt.Errorf("failed to parse provider network MTU %s: %w", mtuStr, err)
					} else if mtu <= 0 {
						errMsg = fmt.Errorf("invalid provider network MTU %q: must be a positive integer", mtuStr)
					}
					if errMsg != nil {
						klog.Error(errMsg)
						recordFailure("mtu", errMsg)
						if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
							klog.Errorf("failed to write response: %v", err)
						}
						return
					}
				}
			} else {
				mtu = csh.Config.MTU
			}
		}

		// Warn but keep the configured value: the provider-network or subnet
		// MTU reflects the real link MTU, and inflating it would push pods
		// to emit packets that the underlay cannot carry, breaking IPv4 too.
		if mtu > 0 && mtu < util.IPv6MinMTU {
			subnetProtocol := util.CheckProtocol(podSubnet.Spec.CIDRBlock)
			if subnetProtocol == kubeovnv1.ProtocolIPv6 || subnetProtocol == kubeovnv1.ProtocolDual {
				klog.Warningf("subnet %s mtu %d is below the IPv6 minimum %d; IPv6 traffic on pod %s/%s will be dropped", podSubnet.Name, mtu, util.IPv6MinMTU, pod.Namespace, pod.Name)
			}
		}

		macAddr = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.MacAddressAnnotationTemplate, appendIfName)
		klog.Infof("create container interface %s mac %s, ip %s, cidr %s, gw %s, custom routes %v", ifName, macAddr, ipAddr, cidr, gw, routes)
		podNicName = ifName

		var encapIP string
		if podSubnet.Spec.NodeNetwork != "" {
			encapIP, err = csh.Config.GetEncapIPByNetwork(podSubnet.Spec.NodeNetwork)
			if err != nil {
				errMsg := fmt.Errorf("failed to get encap IP for node network %s: %w", podSubnet.Spec.NodeNetwork, err)
				klog.Error(errMsg)
				recordFailure("encap-ip", errMsg)
				if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
					klog.Errorf("failed to write response: %v", err)
				}
				return
			}
		}

		var localnetSubnet string
		if subnetHasVlan && !podSubnet.Spec.LogicalGateway {
			localnetSubnet = subnet
		}

		switch nicType {
		case util.DpdkType:
			if routedSubnet {
				errMsg := fmt.Errorf("routed subnet mode is not supported with DPDK/vhost-user NICs for pod %s/%s", podRequest.PodNamespace, podRequest.PodName)
				klog.Error(errMsg)
				recordFailure("configure-nic", errMsg)
				if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg.Error()}); err != nil {
					klog.Errorf("failed to write response, %v", err)
				}
				return
			}
			if len(routes) > 0 {
				errMsg := fmt.Errorf("route annotations are not supported with DPDK/vhost-user NICs for pod %s/%s", podRequest.PodNamespace, podRequest.PodName)
				klog.Error(errMsg)
				recordFailure("configure-nic", errMsg)
				if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg.Error()}); err != nil {
					klog.Errorf("failed to write response, %v", err)
				}
				return
			}
			if podRequest.PrepareOnly {
				plan := newCNIPlan(podRequest, nicType, getShortSharedDir(pod.UID, podRequest.VhostUserSocketVolumeName), macAddr, ip, ipAddr, cidr, gw, mtu, isDefaultRoute, vmMigration, routedSubnet, false, gatewayCheckMode, u2oInterconnectionIP, oldPodName, encapIP, localnetSubnet, appendIfName, routes, ingress, egress, ingressBurst, egressBurst, latency, limit, loss, jitter)
				plan.PodUID = string(pod.UID)
				plan.IfName = ifName
				plan.Subnet = subnet
				plan.OriginSharedDir = fmt.Sprintf("%s/pods/%s/volumes/kubernetes.io~empty-dir/%s", csh.Config.KubeletDir, pod.UID, podRequest.VhostUserSocketVolumeName)
				plan.MirrorEnabled = csh.Config.EnableMirror
				plan.MirrorControl = pod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, podRequest.Provider)]
				plan.EnableArpDetectIPConflict = csh.Config.EnableArpDetectIPConflict
				if err = resp.WriteHeaderAndEntity(http.StatusOK, cniResponseForPlan(plan)); err != nil {
					klog.Errorf("failed to write prepared response: %v", err)
				}
				return
			}
			err = csh.configureDpdkNic(podRequest.PodName, podRequest.PodNamespace, podRequest.Provider, podRequest.NetNs, podRequest.ContainerID, ifName, macAddr, mtu, ipAddr, gw, ingress, egress, ingressBurst, egressBurst, getShortSharedDir(pod.UID, podRequest.VhostUserSocketVolumeName), podRequest.VhostUserSocketName, podRequest.VhostUserSocketConsumption)
			routes = nil
		default:
			if podRequest.PrepareOnly {
				plan := newCNIPlan(podRequest, nicType, "", macAddr, ip, ipAddr, cidr, gw, mtu, isDefaultRoute, vmMigration, routedSubnet, false, gatewayCheckMode, u2oInterconnectionIP, oldPodName, encapIP, localnetSubnet, appendIfName, routes, ingress, egress, ingressBurst, egressBurst, latency, limit, loss, jitter)
				plan.PodUID = string(pod.UID)
				plan.IfName = ifName
				plan.Subnet = subnet
				plan.MirrorEnabled = csh.Config.EnableMirror
				plan.MirrorControl = pod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, podRequest.Provider)]
				plan.EnableArpDetectIPConflict = csh.Config.EnableArpDetectIPConflict
				if err = resp.WriteHeaderAndEntity(http.StatusOK, cniResponseForPlan(plan)); err != nil {
					klog.Errorf("failed to write prepared response: %v", err)
				}
				return
			}
			routes, err = csh.configureNic(podRequest.PodName, podRequest.PodNamespace, podRequest.Provider, podRequest.NetNs, podRequest.ContainerID, podRequest.VfDriver, ifName, macAddr, mtu, ipAddr, gw, isDefaultRoute, vmMigration, routes, podRequest.DNS.Nameservers, podRequest.DNS.Search, ingress, egress, ingressBurst, egressBurst, podRequest.DeviceID, latency, limit, loss, jitter, gatewayCheckMode, u2oInterconnectionIP, oldPodName, encapIP, localnetSubnet, appendIfName, routedSubnet, nil)
		}
		if err != nil {
			errMsg := fmt.Errorf("configure nic %s for pod %s/%s failed: %w", ifName, podRequest.PodName, podRequest.PodNamespace, err)
			klog.Error(errMsg)
			recordFailure("configure-nic", errMsg)
			if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}

		ifaceID := ovs.PodNameToPortName(podRequest.PodName, podRequest.PodNamespace, podRequest.Provider)
		if err = ovs.ConfigInterfaceMirror(csh.Config.EnableMirror, pod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, podRequest.Provider)], ifaceID, csh.Config.VswitchTables); err != nil {
			klog.Errorf("failed mirror to mirror0, %v", err)
			recordFailure("mirror", err)
			return
		}

		if err = csh.Controller.addEgressConfig(podSubnet, ip); err != nil {
			errMsg := fmt.Errorf("failed to add egress configuration: %w", err)
			klog.Error(errMsg)
			recordFailure("egress", errMsg)
			if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}
	} else if len(routes) != 0 {
		if podRequest.PrepareOnly {
			plan := newCNIPlan(podRequest, nicType, "", "", ip, ipAddr, cidr, gw, 0, false, false, routedSubnet, true, gatewayCheckModeDisabled, "", oldPodName, "", "", false, routes, "", "", "", "", "", "", "", "")
			plan.PodUID = string(pod.UID)
			plan.IfName = ifName
			plan.Subnet = subnet
			if err = resp.WriteHeaderAndEntity(http.StatusOK, cniResponseForPlan(plan)); err != nil {
				klog.Errorf("failed to write prepared response: %v", err)
			}
			return
		}
		hasDefaultRoute := make(map[string]bool, 2)
		for _, r := range routes {
			if r.Destination == "" {
				hasDefaultRoute[util.CheckProtocol(r.Gateway)] = true
				continue
			}
			if _, cidr, err := net.ParseCIDR(r.Destination); err == nil {
				if ones, _ := cidr.Mask.Size(); ones == 0 {
					hasDefaultRoute[util.CheckProtocol(r.Gateway)] = true
				}
			}
		}
		if len(hasDefaultRoute) != 0 {
			// remove existing default route so other CNI plugins, such as macvlan, can add the new default route correctly
			if err = csh.removeDefaultRoute(podRequest.NetNs, hasDefaultRoute[kubeovnv1.ProtocolIPv4], hasDefaultRoute[kubeovnv1.ProtocolIPv6]); err != nil {
				errMsg := fmt.Errorf("failed to remove existing default route for interface %s of pod %s/%s: %w", podRequest.IfName, podRequest.PodNamespace, podRequest.PodName, err)
				klog.Error(errMsg)
				recordFailure("remove-default-route", errMsg)
				if err = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
					klog.Errorf("failed to write response: %v", err)
				}
				return
			}
		}
	} else if podRequest.PrepareOnly {
		plan := newCNIPlan(podRequest, nicType, "", "", ip, ipAddr, cidr, gw, 0, false, false, routedSubnet, true, gatewayCheckModeDisabled, "", oldPodName, "", "", false, nil, "", "", "", "", "", "", "", "")
		plan.PodUID = string(pod.UID)
		plan.IfName = ifName
		if err = resp.WriteHeaderAndEntity(http.StatusOK, cniResponseForPlan(plan)); err != nil {
			klog.Errorf("failed to write prepared response: %v", err)
		}
		return
	}

	v4IP, v6IP := util.SplitStringIP(ip)
	v4CIDR, v6CIDR := util.SplitStringIP(cidr)
	if routedSubnet && ipAddr != "" {
		// Report host masks (/32|/128) so the CNI result matches the container interface.
		v4Addr, v6Addr := util.SplitStringIP(ipAddr)
		if v4Addr != "" {
			v4CIDR = v4Addr
		}
		if v6Addr != "" {
			v6CIDR = v6Addr
		}
	}
	v4GW, v6GW := util.SplitStringIP(gw)

	var ips []request.IPConfig
	if v4IP != "" {
		cfg := request.IPConfig{Protocol: kubeovnv1.ProtocolIPv4, IP: v4IP, CIDR: v4CIDR}
		if isDefaultRoute {
			cfg.Gateway = v4GW
		}
		ips = append(ips, cfg)
	}
	if v6IP != "" {
		cfg := request.IPConfig{Protocol: kubeovnv1.ProtocolIPv6, IP: v6IP, CIDR: v6CIDR}
		if isDefaultRoute {
			cfg.Gateway = v6GW
		}
		ips = append(ips, cfg)
	}

	response := &request.CniResponse{
		IPs:        ips,
		MacAddress: macAddr,
		PodNicName: podNicName,
		Routes:     routes,
		Mtu:        mtu,
	}
	eventMAC := macAddr
	if eventMAC == "" {
		eventMAC = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.MacAddressAnnotationTemplate, appendIfName)
	}
	csh.recordCNIPodEvent(eventPod, &podRequest, v1.EventTypeNormal, "PodNetworkConfigured", fmt.Sprintf("subnet=%s ip=%s mac=%s", subnet, ip, eventMAC))
	if err := resp.WriteHeaderAndEntity(http.StatusOK, response); err != nil {
		klog.Errorf("failed to write response, %v", err)
	}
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
			ipCR.Spec.AttachIPs = []string{}
			ipCR.Labels[subnet] = ""
			ipCR.Labels[util.NodeNameLabel] = csh.Config.NodeName
			ipCR.Spec.AttachSubnets = []string{}
			ipCR.Spec.AttachMacs = []string{}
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
	if pod != nil && podRequest.PodUID != "" && string(pod.UID) != podRequest.PodUID {
		pod = nil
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
	if nicType == "" {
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
		plan.PodUID = podRequest.PodUID
		if pod != nil {
			if plan.PodUID == "" {
				plan.PodUID = string(pod.UID)
			}
			plan.MacAddress = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.MacAddressAnnotationTemplate, appendIfName)
			plan.Subnet = subnetName
			plan.IP = ipAddress
			plan.NicType = nicType
			if nicType == util.DpdkType {
				shortSharedDirUID := pod.UID
				if podRequest.PodUID != "" {
					shortSharedDirUID = k8stypes.UID(podRequest.PodUID)
				}
				plan.ShortSharedDir = getShortSharedDir(shortSharedDirUID, podRequest.VhostUserSocketVolumeName)
				plan.OriginSharedDir = fmt.Sprintf("%s/pods/%s/volumes/kubernetes.io~empty-dir/%s", csh.Config.KubeletDir, shortSharedDirUID, podRequest.VhostUserSocketVolumeName)
			}
		}
		if nicType == util.DpdkType && podRequest.VhostUserSocketConsumption == util.ConsumptionKubevirt {
			owner := cniexec.ShortSharedDirOwner(podRequest.ContainerID, plan.IfName, podRequest.Provider)
			sharedDir, findErr := cniexec.FindShortSharedDirForUser(util.DefaultHostVhostuserBaseDir, podRequest.VhostUserSocketVolumeName, owner)
			err = findErr
			if err != nil {
				errMsg := fmt.Errorf("find DPDK shared directory: %w", err)
				klog.Error(errMsg)
				recordFailure("find-dpdk-shared-dir", errMsg)
				_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()})
				return
			}
			if sharedDir != "" {
				plan.ShortSharedDir = sharedDir
			}
		}
		if nicType == util.DpdkType && plan.ShortSharedDir == "" && podRequest.PodUID != "" {
			plan.ShortSharedDir = getShortSharedDir(k8stypes.UID(podRequest.PodUID), podRequest.VhostUserSocketVolumeName)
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
	lookupName := plan.PodName
	if plan.OldPodName != "" && plan.OldPodName != plan.PodName {
		lookupName = plan.OldPodName
	}
	pod, err := csh.Controller.podsLister.Pods(plan.PodNamespace).Get(lookupName)
	if k8serrors.IsNotFound(err) && lookupName != plan.PodName {
		pod, err = csh.Controller.podsLister.Pods(plan.PodNamespace).Get(plan.PodName)
	}
	if err != nil && !k8serrors.IsNotFound(err) {
		_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
		return
	}
	if plan.Delete && pod != nil && plan.PodUID != "" && string(pod.UID) != plan.PodUID {
		pod = nil
	}
	if !plan.Delete && pod != nil && !pod.DeletionTimestamp.IsZero() {
		_ = resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: fmt.Sprintf("pod %s/%s was deleted before CNI commit", plan.PodNamespace, plan.PodName)})
		return
	}
	if !plan.Delete && pod == nil && plan.PodUID != "" {
		_ = resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: fmt.Sprintf("pod %s/%s was deleted before CNI commit", plan.PodNamespace, plan.PodName)})
		return
	}
	if !plan.Delete && pod != nil && plan.PodUID != "" && string(pod.UID) != plan.PodUID {
		_ = resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: fmt.Sprintf("pod %s/%s was replaced before CNI commit", plan.PodNamespace, plan.PodName)})
		return
	}
	waitForInstall := plan.NicType == util.VethType || plan.NicType == util.OffloadType && plan.VfDriver != "vfio-pci"
	if !plan.Delete && waitForInstall && podRequest.Execution != nil && podRequest.Execution.HostNicName != "" {
		installed, err := csh.Controller.waitCNIInterfaceInstalledAtCommit(req.Request.Context(), podRequest.Execution.HostNicName, plan.ContainerID, podRequest.Execution.InterfaceUUID)
		if err != nil {
			_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
			return
		}
		if !installed {
			_ = resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: fmt.Sprintf("OVS interface %s was removed before CNI commit", podRequest.Execution.HostNicName)})
			return
		}
	}
	if !plan.Delete && pod != nil {
		currentPod, podErr := csh.Controller.podsLister.Pods(plan.PodNamespace).Get(pod.Name)
		if podErr != nil {
			status := http.StatusInternalServerError
			if k8serrors.IsNotFound(podErr) {
				status = http.StatusConflict
			}
			_ = resp.WriteHeaderAndEntity(status, request.CniResponse{Err: podErr.Error()})
			return
		}
		if !currentPod.DeletionTimestamp.IsZero() || plan.PodUID != "" && string(currentPod.UID) != plan.PodUID {
			_ = resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: fmt.Sprintf("pod %s/%s changed before CNI commit", plan.PodNamespace, plan.PodName)})
			return
		}
		pod = currentPod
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
		if plan.PodUID != "" {
			matched, patchErr := patchPodAnnotationsByUID(req.Request.Context(), csh.Config.KubeClient, pod.Namespace, pod.Name, plan.PodUID, patch)
			if patchErr != nil {
				_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: patchErr.Error()})
				return
			}
			if !matched {
				_ = resp.WriteHeaderAndEntity(http.StatusConflict, request.CniResponse{Err: fmt.Sprintf("pod %s/%s was replaced before CNI commit", plan.PodNamespace, plan.PodName)})
				return
			}
		} else if err = util.PatchAnnotations(csh.Config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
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

func patchPodAnnotationsByUID(ctx context.Context, client kubernetes.Interface, namespace, name, uid string, patch util.KVPatch) (bool, error) {
	pod, err := client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(pod.UID) != uid {
		return false, nil
	}
	annotations := make(map[string]string, len(pod.Annotations)+len(patch))
	maps.Copy(annotations, pod.Annotations)
	for key, value := range patch {
		annotations[key] = fmt.Sprint(value)
	}
	patchData, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid":             pod.UID,
			"resourceVersion": pod.ResourceVersion,
			"annotations":     annotations,
		},
	})
	if err != nil {
		return false, err
	}
	_, err = client.CoreV1().Pods(namespace).Patch(ctx, name, k8stypes.MergePatchType, patchData, metav1.PatchOptions{})
	if k8serrors.IsConflict(err) || k8serrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (csh cniServerHandler) handleWatch(req *restful.Request, resp *restful.Response) {
	var watchRequest request.PodWatchRequest
	if err := req.ReadEntity(&watchRequest); err != nil || watchRequest.PodName == "" || watchRequest.PodNamespace == "" {
		errMsg := "watch requires pod_name and pod_namespace"
		if err != nil {
			errMsg = fmt.Sprintf("parse watch request failed: %v", err)
		}
		_ = resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg})
		return
	}

	deleted, stop := csh.Controller.watchPod(watchRequest.PodNamespace, watchRequest.PodName, watchRequest.PodUID)
	defer stop()
	select {
	case <-deleted:
		_ = resp.WriteHeaderAndEntity(http.StatusGone, request.CniResponse{Err: request.ErrPodDeleted.Error()})
	case <-req.Request.Context().Done():
		// The CNI process normally reaches this branch after it has completed
		// execution and cancels its watch request.
		resp.WriteHeader(http.StatusNoContent)
	}
}

func (csh cniServerHandler) handleWatchInterface(req *restful.Request, resp *restful.Response) {
	var watchRequest request.InterfaceWatchRequest
	if err := req.ReadEntity(&watchRequest); err != nil || watchRequest.InterfaceName == "" {
		errMsg := "watch interface requires interface_name"
		if err != nil {
			errMsg = fmt.Sprintf("parse interface watch request failed: %v", err)
		}
		_ = resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg})
		return
	}

	removed, stop, err := csh.Controller.watchCNIInterfaceRemoved(req.Request.Context(), watchRequest.InterfaceName, watchRequest.ContainerID, watchRequest.InterfaceUUID)
	if err != nil {
		_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
		return
	}
	defer stop()
	select {
	case <-removed:
		_ = resp.WriteHeaderAndEntity(http.StatusGone, request.CniResponse{Err: request.ErrCNIInterfaceRemoved.Error()})
	case <-req.Request.Context().Done():
		resp.WriteHeader(http.StatusNoContent)
	}
}

func (csh cniServerHandler) handleWaitInterfaceInstalled(req *restful.Request, resp *restful.Response) {
	var watchRequest request.InterfaceWatchRequest
	if err := req.ReadEntity(&watchRequest); err != nil || watchRequest.InterfaceName == "" {
		errMsg := "interface wait requires interface_name"
		if err != nil {
			errMsg = fmt.Sprintf("parse interface wait request failed: %v", err)
		}
		_ = resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg})
		return
	}

	installed, stop, err := csh.Controller.watchCNIInterfaceState(req.Request.Context(), watchRequest.InterfaceName, watchRequest.ContainerID, watchRequest.InterfaceUUID)
	if err != nil {
		_ = resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: err.Error()})
		return
	}
	defer stop()
	select {
	case installed := <-installed:
		if !installed {
			_ = resp.WriteHeaderAndEntity(http.StatusGone, request.CniResponse{Err: request.ErrCNIInterfaceRemoved.Error()})
			return
		}
		resp.WriteHeader(http.StatusNoContent)
	case <-req.Request.Context().Done():
		resp.WriteHeader(http.StatusNoContent)
	}
}

func (csh cniServerHandler) handleHealth(_ *restful.Request, resp *restful.Response) {
	resp.WriteHeader(http.StatusNoContent)
}
