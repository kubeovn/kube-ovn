package daemon

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/emicklei/go-restful/v3"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type cniAddState struct {
	podRequest           request.CniRequest
	eventPod             *v1.Pod
	pod                  *v1.Pod
	podSubnet            *kubeovnv1.Subnet
	gatewayCheckMode     int
	macAddr              string
	ip                   string
	ipAddr               string
	cidr                 string
	gw                   string
	subnet               string
	ingress              string
	egress               string
	ingressBurst         string
	egressBurst          string
	providerNetwork      string
	ifName               string
	nicType              string
	podNicName           string
	vmName               string
	latency              string
	limit                string
	loss                 string
	jitter               string
	u2oInterconnectionIP string
	oldPodName           string
	encapIP              string
	localnetSubnet       string
	routes               []request.Route
	isDefaultRoute       bool
	noIPAM               bool
	macOnly              bool
	routedSubnet         bool
	vmMigration          bool
	appendIfName         bool
	mtu                  int
}

type cniHTTPError struct {
	status int
	stage  string
	err    error
}

func writeCNIErrorResponse(resp *restful.Response, status int, err error) {
	if writeErr := resp.WriteHeaderAndEntity(status, request.CniResponse{Err: err.Error()}); writeErr != nil {
		klog.Errorf("failed to write response, %v", writeErr)
	}
}

func writeCNIAddPlanResponse(resp *restful.Response, plan *request.CNIPlan) {
	if err := resp.WriteHeaderAndEntity(http.StatusOK, cniResponseForPlan(plan)); err != nil {
		klog.Errorf("failed to write prepared response: %v", err)
	}
}

func (csh cniServerHandler) recordAddFailure(state *cniAddState, stage string, err error) {
	csh.recordCNIPodEvent(state.eventPod, &state.podRequest, v1.EventTypeWarning, "PodNetworkConfigureFailed", fmt.Sprintf("stage=%s error=%v", stage, err))
}

func (csh cniServerHandler) handleAdd(req *restful.Request, resp *restful.Response) {
	podRequest := request.CniRequest{}
	if err := req.ReadEntity(&podRequest); err != nil {
		errMsg := fmt.Errorf("parse add request failed %w", err)
		klog.Error(errMsg)
		writeCNIErrorResponse(resp, http.StatusBadRequest, errMsg)
		return
	}
	if !podRequest.PrepareOnly {
		_ = resp.WriteHeaderAndEntity(http.StatusUpgradeRequired, request.CniResponse{Err: "unsupported legacy CNI API: PrepareOnly must be true; use the CNI executor"})
		return
	}
	state := &cniAddState{podRequest: podRequest, eventPod: podForCNIEvent(nil, &podRequest)}
	klog.V(5).Infof("request body is %v", state.podRequest)
	klog.Infof("add port request: %v", state.podRequest)
	if err := csh.validatePodRequest(&state.podRequest); err != nil {
		klog.Error(err)
		csh.recordAddFailure(state, "validate-request", err)
		writeCNIErrorResponse(resp, http.StatusBadRequest, err)
		return
	}
	if httpErr := csh.waitForAddPod(state); httpErr != nil {
		klog.Error(httpErr.err)
		csh.recordAddFailure(state, httpErr.stage, httpErr.err)
		writeCNIErrorResponse(resp, httpErr.status, httpErr.err)
		return
	}
	plan, httpErr := csh.completeAddPreparation(state)
	if httpErr != nil {
		if httpErr.stage != "" {
			if httpErr.status != 0 {
				klog.Error(httpErr.err)
			}
			csh.recordAddFailure(state, httpErr.stage, httpErr.err)
		}
		if httpErr.status != 0 {
			writeCNIErrorResponse(resp, httpErr.status, httpErr.err)
		}
		return
	}
	if plan != nil {
		writeCNIAddPlanResponse(resp, plan)
		return
	}
	csh.writeAddResponse(state, resp)
}

type addWaitReason int

const (
	addWaitAddress addWaitReason = iota
	addWaitRoute
)

func (csh cniServerHandler) waitForAddPod(state *cniAddState) *cniHTTPError {
	var allocationErr error
	for range 20 {
		done, waitReason, waitErr, httpErr := csh.tryPrepareAddPod(state)
		if httpErr != nil {
			return httpErr
		}
		if done {
			return nil
		}
		allocationErr = waitErr
		if waitReason == addWaitRoute {
			cniWaitRouteResult.WithLabelValues(nodeName).Inc()
		} else {
			cniWaitAddressResult.WithLabelValues(nodeName).Inc()
		}
		time.Sleep(time.Second)
	}
	if allocationErr != nil {
		return &cniHTTPError{status: http.StatusInternalServerError, stage: "wait-address", err: allocationErr}
	}
	return nil
}

func (csh cniServerHandler) tryPrepareAddPod(state *cniAddState) (bool, addWaitReason, error, *cniHTTPError) {
	req := &state.podRequest
	pod, err := csh.Controller.podsLister.Pods(req.PodNamespace).Get(req.PodName)
	if err != nil {
		errMsg := fmt.Errorf("get pod %s/%s failed %w", req.PodNamespace, req.PodName, err)
		return false, addWaitAddress, nil, &cniHTTPError{http.StatusInternalServerError, "get-pod", errMsg}
	}
	state.pod = pod
	state.eventPod = pod
	delegateOffset := 0
	if req.MultusDelegateOffset != nil {
		delegateOffset = *req.MultusDelegateOffset
	}
	decision, decisionErr := resolveIfNameSuffixDecision(pod, req.Provider, req.IfName, delegateOffset)
	if decision == ifNameSuffixRejected {
		return false, addWaitAddress, nil, &cniHTTPError{http.StatusBadRequest, "shared-nad-interface", decisionErr}
	}
	if decisionErr != nil {
		klog.Errorf("failed to determine interface-scoped annotations for pod %s/%s provider %s interface %s: %v",
			pod.Namespace, pod.Name, req.Provider, req.IfName, decisionErr)
		err = fmt.Errorf("failed to determine interface-scoped annotations for pod %s/%s provider %s: %w",
			pod.Namespace, pod.Name, req.Provider, decisionErr)
		return false, addWaitAddress, err, nil
	}
	if decision == ifNameSuffixUndetermined {
		if req.MultusDelegateOffsetError != "" {
			errMsg := fmt.Errorf("failed to resolve Multus delegate offset for pod %s/%s provider %s interface %s: %s",
				pod.Namespace, pod.Name, req.Provider, req.IfName, req.MultusDelegateOffsetError)
			return false, addWaitAddress, nil, &cniHTTPError{http.StatusInternalServerError, "multus-delegate-offset", errMsg}
		}
		klog.Infof("wait for network selection or interface-scoped allocation for pod %s/%s provider %s interface %s",
			pod.Namespace, pod.Name, req.Provider, req.IfName)
		err = fmt.Errorf("no address allocated to pod %s/%s provider %s", pod.Namespace, pod.Name, req.Provider)
		return false, addWaitAddress, err, nil
	}
	state.appendIfName = decision == ifNameSuffixRequired
	var exist bool
	state.podSubnet, exist = csh.providerExists(req.Provider, req.IfName, pod.Annotations, state.appendIfName)
	if !exist {
		errMsg := fmt.Errorf("provider %s is not bound to any subnet", req.Provider)
		return false, addWaitAddress, nil, &cniHTTPError{http.StatusBadRequest, "provider", errMsg}
	}
	if !pod.DeletionTimestamp.IsZero() {
		err := fmt.Errorf("pod %s/%s is terminating", req.PodNamespace, req.PodName)
		return false, addWaitAddress, nil, &cniHTTPError{http.StatusConflict, "prepare-terminating-pod", err}
	}

	state.ip, state.cidr, state.macOnly, err = podNetworkAllocationForCNI(pod, req.Provider, req.IfName, state.appendIfName)
	if err != nil {
		return false, addWaitAddress, err, nil
	}
	if httpErr := csh.loadAddPodDetails(state); httpErr != nil {
		return false, addWaitAddress, nil, httpErr
	}
	if !state.macOnly && state.isDefaultRoute && pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, req.Provider)] != "true" && util.IsOvnProvider(req.Provider) {
		klog.Infof("wait route ready for pod %s/%s provider %s", req.PodNamespace, req.PodName, req.Provider)
		return false, addWaitRoute, nil, nil
	}
	if state.vmName != "" {
		req.PodName = state.vmName
	}
	return true, addWaitAddress, nil, nil
}

func (csh cniServerHandler) loadAddPodDetails(state *cniAddState) *cniHTTPError {
	req := &state.podRequest
	annotations := state.pod.Annotations
	state.gw = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.GatewayAnnotationTemplate, state.appendIfName)
	state.subnet = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.LogicalSwitchAnnotationTemplate, state.appendIfName)
	state.ingress = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.IngressRateAnnotationTemplate, state.appendIfName)
	state.egress = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.EgressRateAnnotationTemplate, state.appendIfName)
	state.ingressBurst = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.IngressBurstAnnotationTemplate, state.appendIfName)
	state.egressBurst = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.EgressBurstAnnotationTemplate, state.appendIfName)
	state.latency = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.NetemQosLatencyAnnotationTemplate, state.appendIfName)
	state.limit = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.NetemQosLimitAnnotationTemplate, state.appendIfName)
	state.loss = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.NetemQosLossAnnotationTemplate, state.appendIfName)
	state.jitter = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.NetemQosJitterAnnotationTemplate, state.appendIfName)
	state.providerNetwork = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.ProviderNetworkTemplate, state.appendIfName)
	state.vmName = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.VMAnnotationTemplate, state.appendIfName)
	state.routedSubnet = util.GetAnnotationWithIfNameOverride(annotations, req.Provider, req.IfName, util.RoutedSubnetAnnotationTemplate, state.appendIfName) == "true"

	var err error
	state.ipAddr, state.noIPAM, err = util.GetIPAddrWithMaskForCNIHostMask(state.ip, state.cidr, state.routedSubnet)
	if err != nil {
		errMsg := fmt.Errorf("failed to get ip address with mask, %w", err)
		return &cniHTTPError{http.StatusInternalServerError, "parse-address", errMsg}
	}
	state.gw = gatewayForCNIIPFamily(state.ipAddr, state.gw)

	state.oldPodName = req.PodName
	if s := annotations[fmt.Sprintf(util.RoutesAnnotationTemplate, req.Provider)]; s != "" {
		if err = json.Unmarshal([]byte(s), &state.routes); err != nil {
			errMsg := fmt.Errorf("invalid routes for pod %s/%s: %w", state.pod.Namespace, state.pod.Name, err)
			return &cniHTTPError{http.StatusInternalServerError, "parse-routes", errMsg}
		}
	}
	if state.ifName = req.IfName; state.ifName == "" {
		state.ifName = "eth0"
	}
	// To support KubeVirt hotplug dpdk nic, forbidden set the volume name
	if req.VhostUserSocketConsumption == util.ConsumptionKubevirt {
		req.VhostUserSocketVolumeName = util.VhostUserSocketVolumeName
	}
	if httpErr := csh.resolveAddNicType(state); httpErr != nil {
		return httpErr
	}
	switch annotations[fmt.Sprintf(util.DefaultRouteAnnotationTemplate, req.Provider)] {
	case "true":
		state.isDefaultRoute = true
	case "false":
		state.isDefaultRoute = false
	default:
		state.isDefaultRoute = state.ifName == "eth0"
	}
	return nil
}

func (csh cniServerHandler) resolveAddNicType(state *cniAddState) *cniHTTPError {
	req := &state.podRequest
	var err error
	switch {
	case req.DeviceID != "":
		state.nicType = util.OffloadType
	case req.VhostUserSocketVolumeName != "":
		state.nicType = util.DpdkType
		if req.PrepareOnly {
			_, err = shortSharedDirOrigin(state.pod, req.VhostUserSocketVolumeName, csh.Config.KubeletDir)
		} else {
			err = createShortSharedDir(state.pod, req.VhostUserSocketVolumeName, req.VhostUserSocketConsumption, csh.Config.KubeletDir)
		}
		if err != nil {
			return &cniHTTPError{http.StatusInternalServerError, "prepare-dpdk", err}
		}
	default:
		state.nicType = state.pod.Annotations[fmt.Sprintf(util.PodNicAnnotationTemplate, req.Provider)]
	}
	return nil
}

func (csh cniServerHandler) completeAddPreparation(state *cniAddState) (*request.CNIPlan, *cniHTTPError) {
	req := &state.podRequest
	if state.subnet == "" && state.podSubnet != nil {
		state.subnet = state.podSubnet.Name
	}
	if !state.noIPAM {
		if err := csh.UpdateIPCR(*req, state.subnet, state.ip, state.appendIfName); err != nil {
			return nil, &cniHTTPError{http.StatusInternalServerError, "update-ip-cr", err}
		}
	}
	if !state.macOnly && state.isDefaultRoute && state.pod.Annotations[fmt.Sprintf(util.RoutedAnnotationTemplate, req.Provider)] != "true" && util.IsOvnProvider(req.Provider) {
		err := fmt.Errorf("route is not ready for pod %s/%s provider %s, please see kube-ovn-controller logs to find errors", state.pod.Namespace, state.pod.Name, req.Provider)
		return nil, &cniHTTPError{http.StatusInternalServerError, "wait-route", err}
	}

	state.routes = append(req.Routes, state.routes...)
	if strings.HasSuffix(req.Provider, util.OvnProvider) && state.subnet != "" {
		return csh.configureAddOVN(state)
	}
	return csh.configureAddNonOVN(state)
}

func (csh cniServerHandler) configureAddOVN(state *cniAddState) (*request.CNIPlan, *cniHTTPError) {
	if httpErr := csh.loadAddOVNSubnet(state); httpErr != nil {
		return nil, httpErr
	}
	if httpErr := csh.populateAddOVNLink(state); httpErr != nil {
		return nil, httpErr
	}
	plan, httpErr := csh.configureAddOVNNIC(state)
	if httpErr != nil {
		return nil, httpErr
	}
	if plan != nil {
		return plan, nil
	}
	if httpErr := csh.finishAddOVN(state); httpErr != nil {
		return nil, httpErr
	}
	return nil, nil
}

func (csh cniServerHandler) loadAddOVNSubnet(state *cniAddState) *cniHTTPError {
	req := &state.podRequest
	subnet, err := csh.Controller.subnetsLister.Get(state.subnet)
	if err != nil {
		errMsg := fmt.Errorf("failed to get subnet %s: %w", state.subnet, err)
		return &cniHTTPError{http.StatusInternalServerError, "get-subnet", errMsg}
	}
	state.podSubnet = subnet

	if subnet.Status.U2OInterconnectionIP == "" && subnet.Spec.U2OInterconnection {
		errMsg := fmt.Errorf("failed to generate u2o ip on subnet %s", subnet.Name)
		klog.Error(errMsg)
		return &cniHTTPError{stage: "u2o-address", err: errMsg}
	}
	if subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection {
		state.u2oInterconnectionIP = subnet.Status.U2OInterconnectionIP
	}

	// skip ping check gateway for pods during live migration
	if state.pod.Annotations[kubevirtv1.MigrationJobNameAnnotation] == "" {
		if subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway {
			if subnet.Spec.DisableGatewayCheck {
				state.gatewayCheckMode = gatewayCheckModeArpingNotConcerned
			} else {
				state.gatewayCheckMode = gatewayCheckModeArping
			}
		} else if subnet.Spec.DisableGatewayCheck {
			state.gatewayCheckMode = gatewayCheckModePingNotConcerned
		} else {
			state.gatewayCheckMode = gatewayCheckModePing
		}
	} else {
		state.vmMigration = true
	}
	if state.pod.Annotations[fmt.Sprintf(util.ActivationStrategyTemplate, req.Provider)] != "" {
		state.gatewayCheckMode = gatewayCheckModeDisabled
	}

	if subnet.Spec.Mtu > 0 {
		state.mtu = int(subnet.Spec.Mtu)
	} else if httpErr := csh.resolveAddOVNMTU(state); httpErr != nil {
		return httpErr
	}

	// Warn but keep the configured value: the provider-network or subnet
	// MTU reflects the real link MTU, and inflating it would push pods
	// to emit packets that the underlay cannot carry, breaking IPv4 too.
	if state.mtu > 0 && state.mtu < util.IPv6MinMTU {
		subnetProtocol := util.CheckProtocol(subnet.Spec.CIDRBlock)
		if subnetProtocol == kubeovnv1.ProtocolIPv6 || subnetProtocol == kubeovnv1.ProtocolDual {
			klog.Warningf("subnet %s mtu %d is below the IPv6 minimum %d; IPv6 traffic on pod %s/%s will be dropped", subnet.Name, state.mtu, util.IPv6MinMTU, state.pod.Namespace, state.pod.Name)
		}
	}
	return nil
}

func (csh cniServerHandler) resolveAddOVNMTU(state *cniAddState) *cniHTTPError {
	subnet := state.podSubnet
	if state.providerNetwork != "" && !subnet.Spec.LogicalGateway && !subnet.Spec.U2OInterconnection {
		node, err := csh.Controller.nodesLister.Get(csh.Config.NodeName)
		if err != nil {
			errMsg := fmt.Errorf("failed to get node %s: %w", csh.Config.NodeName, err)
			return &cniHTTPError{http.StatusInternalServerError, "get-node", errMsg}
		}
		mtuStr := node.Labels[fmt.Sprintf(util.ProviderNetworkMtuTemplate, state.providerNetwork)]
		if mtuStr == "" {
			return nil
		}
		var errMsg error
		if state.mtu, err = strconv.Atoi(mtuStr); err != nil {
			errMsg = fmt.Errorf("failed to parse provider network MTU %s: %w", mtuStr, err)
		} else if state.mtu <= 0 {
			errMsg = fmt.Errorf("invalid provider network MTU %q: must be a positive integer", mtuStr)
		}
		if errMsg != nil {
			return &cniHTTPError{http.StatusInternalServerError, "mtu", errMsg}
		}
		return nil
	}
	state.mtu = csh.Config.MTU
	return nil
}

func (csh cniServerHandler) populateAddOVNLink(state *cniAddState) *cniHTTPError {
	req := &state.podRequest
	state.macAddr = util.GetAnnotationWithIfNameOverride(state.pod.Annotations, req.Provider, req.IfName, util.MacAddressAnnotationTemplate, state.appendIfName)
	klog.Infof("create container interface %s mac %s, ip %s, cidr %s, gw %s, custom routes %v", state.ifName, state.macAddr, state.ipAddr, state.cidr, state.gw, state.routes)
	state.podNicName = state.ifName

	if state.podSubnet.Spec.NodeNetwork != "" {
		encapIP, err := csh.Config.GetEncapIPByNetwork(state.podSubnet.Spec.NodeNetwork)
		if err != nil {
			errMsg := fmt.Errorf("failed to get encap IP for node network %s: %w", state.podSubnet.Spec.NodeNetwork, err)
			return &cniHTTPError{http.StatusInternalServerError, "encap-ip", errMsg}
		}
		state.encapIP = encapIP
	}

	if state.podSubnet.Spec.Vlan != "" && !state.podSubnet.Spec.LogicalGateway {
		state.localnetSubnet = state.subnet
	}
	return nil
}

func (csh cniServerHandler) newAddPlan(state *cniAddState, nicType, shortSharedDir string) *request.CNIPlan {
	req := state.podRequest
	plan := newCNIPlan(req, nicType, shortSharedDir, state.macAddr, state.ip, state.ipAddr, state.cidr, state.gw, state.mtu, state.isDefaultRoute, state.vmMigration, state.routedSubnet, false, state.gatewayCheckMode, state.u2oInterconnectionIP, state.oldPodName, state.encapIP, state.localnetSubnet, state.appendIfName, state.routes, state.ingress, state.egress, state.ingressBurst, state.egressBurst, state.latency, state.limit, state.loss, state.jitter)
	plan.IfName = state.ifName
	plan.Subnet = state.subnet
	plan.MirrorEnabled = csh.Config.EnableMirror
	plan.MirrorControl = state.pod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, req.Provider)]
	plan.EnableArpDetectIPConflict = csh.Config.EnableArpDetectIPConflict
	return plan
}

func (csh cniServerHandler) configureAddOVNNIC(state *cniAddState) (*request.CNIPlan, *cniHTTPError) {
	req := &state.podRequest
	var err error
	switch state.nicType {
	case util.DpdkType:
		if state.routedSubnet {
			errMsg := fmt.Errorf("routed subnet mode is not supported with DPDK/vhost-user NICs for pod %s/%s", req.PodNamespace, req.PodName)
			return nil, &cniHTTPError{http.StatusBadRequest, "configure-nic", errMsg}
		}
		if len(state.routes) > 0 {
			errMsg := fmt.Errorf("route annotations are not supported with DPDK/vhost-user NICs for pod %s/%s", req.PodNamespace, req.PodName)
			return nil, &cniHTTPError{http.StatusBadRequest, "configure-nic", errMsg}
		}
		if req.PrepareOnly {
			plan := csh.newAddPlan(state, state.nicType, getShortSharedDir(state.pod.UID, req.VhostUserSocketVolumeName))
			plan.OriginSharedDir = fmt.Sprintf("%s/pods/%s/volumes/kubernetes.io~empty-dir/%s", csh.Config.KubeletDir, state.pod.UID, req.VhostUserSocketVolumeName)
			return plan, nil
		}
		err = csh.configureDpdkNic(req.PodName, req.PodNamespace, req.Provider, req.NetNs, req.ContainerID, state.ifName, state.macAddr, state.mtu, state.ipAddr, state.gw, state.ingress, state.egress, state.ingressBurst, state.egressBurst, getShortSharedDir(state.pod.UID, req.VhostUserSocketVolumeName), req.VhostUserSocketName, req.VhostUserSocketConsumption)
		state.routes = nil
	default:
		if req.PrepareOnly {
			return csh.newAddPlan(state, state.nicType, ""), nil
		}
		state.routes, err = csh.configureNic(req.PodName, req.PodNamespace, req.Provider, req.NetNs, req.ContainerID, req.VfDriver, state.ifName, state.macAddr, state.mtu, state.ipAddr, state.gw, state.isDefaultRoute, state.vmMigration, state.routes, req.DNS.Nameservers, req.DNS.Search, state.ingress, state.egress, state.ingressBurst, state.egressBurst, req.DeviceID, state.latency, state.limit, state.loss, state.jitter, state.gatewayCheckMode, state.u2oInterconnectionIP, state.oldPodName, state.encapIP, state.localnetSubnet, state.appendIfName, state.routedSubnet, nil)
	}
	if err != nil {
		errMsg := fmt.Errorf("configure nic %s for pod %s/%s failed: %w", state.ifName, req.PodName, req.PodNamespace, err)
		return nil, &cniHTTPError{http.StatusInternalServerError, "configure-nic", errMsg}
	}
	return nil, nil
}

func (csh cniServerHandler) finishAddOVN(state *cniAddState) *cniHTTPError {
	req := &state.podRequest
	ifaceID := ovs.PodNameToPortName(req.PodName, req.PodNamespace, req.Provider)
	if err := ovs.ConfigInterfaceMirror(csh.Config.EnableMirror, state.pod.Annotations[fmt.Sprintf(util.MirrorControlAnnotationTemplate, req.Provider)], ifaceID, csh.Config.VswitchTables); err != nil {
		klog.Errorf("failed mirror to mirror0, %v", err)
		return &cniHTTPError{stage: "mirror", err: err}
	}

	if err := csh.Controller.addEgressConfig(state.podSubnet, state.ip); err != nil {
		errMsg := fmt.Errorf("failed to add egress configuration: %w", err)
		return &cniHTTPError{http.StatusInternalServerError, "egress", errMsg}
	}
	return nil
}

func (csh cniServerHandler) configureAddNonOVN(state *cniAddState) (*request.CNIPlan, *cniHTTPError) {
	req := &state.podRequest
	if len(state.routes) != 0 {
		if req.PrepareOnly {
			plan := newCNIPlan(*req, state.nicType, "", "", state.ip, state.ipAddr, state.cidr, state.gw, 0, false, false, state.routedSubnet, true, gatewayCheckModeDisabled, "", req.PodName, "", "", false, state.routes, "", "", "", "", "", "", "", "")
			plan.IfName = state.ifName
			plan.Subnet = state.subnet
			return plan, nil
		}
		hasDefaultRoute := make(map[string]bool, 2)
		for _, r := range state.routes {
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
			if err := csh.removeDefaultRoute(req.NetNs, hasDefaultRoute[kubeovnv1.ProtocolIPv4], hasDefaultRoute[kubeovnv1.ProtocolIPv6]); err != nil {
				errMsg := fmt.Errorf("failed to remove existing default route for interface %s of pod %s/%s: %w", req.IfName, req.PodNamespace, req.PodName, err)
				return nil, &cniHTTPError{http.StatusInternalServerError, "remove-default-route", errMsg}
			}
		}
	} else if req.PrepareOnly {
		plan := newCNIPlan(*req, state.nicType, "", "", state.ip, state.ipAddr, state.cidr, state.gw, 0, false, false, state.routedSubnet, true, gatewayCheckModeDisabled, "", req.PodName, "", "", false, nil, "", "", "", "", "", "", "", "")
		plan.IfName = state.ifName
		return plan, nil
	}
	return nil, nil
}

func (csh cniServerHandler) writeAddResponse(state *cniAddState, resp *restful.Response) {
	v4IP, v6IP := util.SplitStringIP(state.ip)
	v4CIDR, v6CIDR := util.SplitStringIP(state.cidr)
	if state.routedSubnet && state.ipAddr != "" {
		// Report host masks (/32|/128) so the CNI result matches the container interface.
		v4Addr, v6Addr := util.SplitStringIP(state.ipAddr)
		if v4Addr != "" {
			v4CIDR = v4Addr
		}
		if v6Addr != "" {
			v6CIDR = v6Addr
		}
	}
	v4GW, v6GW := util.SplitStringIP(state.gw)

	var ips []request.IPConfig
	if v4IP != "" {
		cfg := request.IPConfig{Protocol: kubeovnv1.ProtocolIPv4, IP: v4IP, CIDR: v4CIDR}
		if state.isDefaultRoute {
			cfg.Gateway = v4GW
		}
		ips = append(ips, cfg)
	}
	if v6IP != "" {
		cfg := request.IPConfig{Protocol: kubeovnv1.ProtocolIPv6, IP: v6IP, CIDR: v6CIDR}
		if state.isDefaultRoute {
			cfg.Gateway = v6GW
		}
		ips = append(ips, cfg)
	}

	response := &request.CniResponse{
		IPs:        ips,
		MacAddress: state.macAddr,
		PodNicName: state.podNicName,
		Routes:     state.routes,
		Mtu:        state.mtu,
	}
	eventMAC := state.macAddr
	if eventMAC == "" {
		eventMAC = util.GetAnnotationWithIfNameOverride(state.pod.Annotations, state.podRequest.Provider, state.podRequest.IfName, util.MacAddressAnnotationTemplate, state.appendIfName)
	}
	csh.recordCNIPodEvent(state.eventPod, &state.podRequest, v1.EventTypeNormal, "PodNetworkConfigured", fmt.Sprintf("subnet=%s ip=%s mac=%s", state.subnet, state.ip, eventMAC))
	if err := resp.WriteHeaderAndEntity(http.StatusOK, response); err != nil {
		klog.Errorf("failed to write response, %v", err)
	}
}
