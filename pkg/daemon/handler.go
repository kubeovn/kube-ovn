package daemon

import (
	"context"
	"encoding/json"
	"fmt"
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
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	kubevirtv1 "kubevirt.io/api/core/v1"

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

func (csh cniServerHandler) providerExists(provider, ifName string, annotations map[string]string) (*kubeovnv1.Subnet, bool) {
	if provider == "" || provider == util.OvnProvider {
		return nil, true
	}
	providerName, _ := strings.CutSuffix(provider, fmt.Sprintf(".%s", ifName))
	if util.IsOvnProvider(providerName) {
		logicalSwitch := logicalSwitchAnnotation(annotations, providerName, ifName)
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

func logicalSwitchAnnotation(annotations map[string]string, provider, ifName string) string {
	if annotations == nil {
		return ""
	}
	if ifName != "" {
		if subnet := annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider+"."+ifName)]; subnet != "" {
			return subnet
		}
	}
	return annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)]
}

func podNetworkAllocationForCNI(pod *v1.Pod, provider, ifName string, appendIfName bool) (string, error) {
	ip := util.GetAnnotationWithIfNameOverride(pod.Annotations, provider, ifName, util.IPAddressAnnotationTemplate, appendIfName)
	allocated := util.GetAnnotationWithIfNameOverride(pod.Annotations, provider, ifName, util.AllocatedAnnotationTemplate, appendIfName)
	// A static IP can appear before the controller publishes the allocation.
	if allocated != "true" || ip == "" {
		klog.Infof("wait address for pod %s/%s provider %s", pod.Namespace, pod.Name, provider)
		return "", fmt.Errorf("no address allocated to pod %s/%s provider %s, please see kube-ovn-controller logs to find errors", pod.Namespace, pod.Name, provider)
	}
	if err := util.ValidatePodNetwork(pod.Annotations); err != nil {
		klog.Errorf("validate pod %s/%s failed, %v", pod.Namespace, pod.Name, err)
		return "", fmt.Errorf("invalid network annotations for pod %s/%s provider %s: %w", pod.Namespace, pod.Name, provider, err)
	}
	return ip, nil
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
	var macAddr, ip, ipAddr, cidr, gw, subnet, ingress, egress, providerNetwork, ifName, nicType, podNicName, vmName, latency, limit, loss, jitter, u2oInterconnectionIP, oldPodName string
	var routes []request.Route
	var isDefaultRoute, noIPAM bool
	var pod *v1.Pod
	var err, allocationErr error

	providerWithIfName := fmt.Sprintf("%s.%s", podRequest.Provider, podRequest.IfName)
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
		eventPod = pod
		var exist bool
		podSubnet, exist = csh.providerExists(podRequest.Provider, podRequest.IfName, pod.Annotations)
		if !exist {
			errMsg := fmt.Errorf("provider %s is not bound to any subnet", podRequest.Provider)
			klog.Error(errMsg)
			recordFailure("provider", errMsg)
			if err := resp.WriteHeaderAndEntity(http.StatusBadRequest, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}

		// in case of multiple nics from same subnet
		_, ok := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, providerWithIfName)]
		if ok {
			appendIfName = true
		}

		ip, allocationErr = podNetworkAllocationForCNI(pod, podRequest.Provider, podRequest.IfName, appendIfName)
		if allocationErr != nil {
			cniWaitAddressResult.WithLabelValues(nodeName).Inc()
			time.Sleep(time.Second)
			continue
		}

		cidr = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.CidrAnnotationTemplate, appendIfName)
		gw = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.GatewayAnnotationTemplate, appendIfName)
		subnet = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.LogicalSwitchAnnotationTemplate, appendIfName)
		ingress = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.IngressRateAnnotationTemplate, appendIfName)
		egress = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.EgressRateAnnotationTemplate, appendIfName)
		latency = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosLatencyAnnotationTemplate, appendIfName)
		limit = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosLimitAnnotationTemplate, appendIfName)
		loss = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosLossAnnotationTemplate, appendIfName)
		jitter = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.NetemQosJitterAnnotationTemplate, appendIfName)
		providerNetwork = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.ProviderNetworkTemplate, appendIfName)
		vmName = util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.VMAnnotationTemplate, appendIfName)
		ipAddr, noIPAM, err = util.GetIPAddrWithMaskForCNI(ip, cidr)
		if err != nil {
			errMsg := fmt.Errorf("failed to get ip address with mask, %w", err)
			klog.Error(errMsg)
			recordFailure("parse-address", errMsg)
			if err := resp.WriteHeaderAndEntity(http.StatusInternalServerError, request.CniResponse{Err: errMsg.Error()}); err != nil {
				klog.Errorf("failed to write response, %v", err)
			}
			return
		}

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
			if err = createShortSharedDir(pod, podRequest.VhostUserSocketVolumeName, podRequest.VhostUserSocketConsumption, csh.Config.KubeletDir); err != nil {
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

		if isDefaultRoute && pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podRequest.Provider)] != "true" && util.IsOvnProvider(podRequest.Provider) {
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

	if isDefaultRoute && pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, podRequest.Provider)] != "true" && util.IsOvnProvider(podRequest.Provider) {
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
					if mtu, err = strconv.Atoi(mtuStr); err != nil || mtu <= 0 {
						errMsg := fmt.Errorf("failed to parse provider network MTU %s: %w", mtuStr, err)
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
			err = csh.configureDpdkNic(podRequest.PodName, podRequest.PodNamespace, podRequest.Provider, podRequest.NetNs, podRequest.ContainerID, ifName, macAddr, mtu, ipAddr, gw, ingress, egress, getShortSharedDir(pod.UID, podRequest.VhostUserSocketVolumeName), podRequest.VhostUserSocketName, podRequest.VhostUserSocketConsumption)
			routes = nil
		default:
			routes, err = csh.configureNic(podRequest.PodName, podRequest.PodNamespace, podRequest.Provider, podRequest.NetNs, podRequest.ContainerID, podRequest.VfDriver, ifName, macAddr, mtu, ipAddr, gw, isDefaultRoute, vmMigration, routes, podRequest.DNS.Nameservers, podRequest.DNS.Search, ingress, egress, podRequest.DeviceID, latency, limit, loss, jitter, gatewayCheckMode, u2oInterconnectionIP, oldPodName, encapIP, localnetSubnet, appendIfName)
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
		if err = ovs.ConfigInterfaceMirror(csh.Config.EnableMirror, pod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, podRequest.Provider)], ifaceID); err != nil {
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
	}

	v4IP, v6IP := util.SplitStringIP(ip)
	v4CIDR, v6CIDR := util.SplitStringIP(cidr)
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
	if podRequest.NetNs == "" {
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

	// If the Pod was found, process its annotations and labels.
	if pod != nil {
		if pod.Annotations != nil && (util.IsOvnProvider(podRequest.Provider) || podRequest.CniType == util.CniTypeName) {
			_, ok := pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, providerWithIfName)]
			if ok {
				appendIfName = true
			}
			subnet := util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.LogicalSwitchAnnotationTemplate, appendIfName)
			if subnet != "" {
				ip := util.GetAnnotationWithIfNameOverride(pod.Annotations, podRequest.Provider, podRequest.IfName, util.IPAddressAnnotationTemplate, appendIfName)
				if err = csh.Controller.removeEgressConfig(subnet, ip); err != nil {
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
				if err = removeShortSharedDir(pod, podRequest.VhostUserSocketVolumeName, podRequest.VhostUserSocketConsumption); err != nil {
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

	// To support KubeVirt hotplug dpdk nic, forbidden set the volume name
	if podRequest.VhostUserSocketConsumption == util.ConsumptionKubevirt {
		podRequest.VhostUserSocketVolumeName = util.VhostUserSocketVolumeName
	}

	// Proceed to delete the NIC regardless of whether the Pod was found or not.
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
