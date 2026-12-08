package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	goping "github.com/prometheus-community/pro-bing"
	"golang.org/x/exp/collection/set"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type ErrChassisNotFound struct {
	Chassis string
	Node    string
}

func (e *ErrChassisNotFound) Error() string {
	return fmt.Sprintf("chassis %s not found for node %s", e.Chassis, e.Node)
}

func (c *Controller) enqueueAddNode(obj any) {
	node := obj.(*v1.Node)
	key := cache.MetaObjectToName(node).String()
	klog.V(3).Infof("enqueue add node %s", key)
	c.addNodeQueue.Add(key)
	c.enqueueVpcBFDPortByNodeChange(nil, node)
	c.enqueueCentralizedServiceProxySubnets()
	c.enqueueTrafficDistributionServices()
}

func (c *Controller) enqueueTrafficDistributionServices() {
	if !c.config.EnableOvnLB {
		return
	}
	services, err := c.servicesLister.Services(metav1.NamespaceAll).List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list services for traffic distribution update: %v", err)
		return
	}
	for _, svc := range services {
		if serviceUsesTrafficDistribution(svc) || serviceHasNodePorts(svc) {
			c.enqueueEndpointSliceService(cache.MetaObjectToName(svc).String(), svc)
		}
	}
}

// nodeIsExternalGateway reports whether the node is configured as an external gateway node.
func nodeIsExternalGateway(node *v1.Node) bool {
	return node.Labels[util.ExGatewayLabel] == "true"
}

// enqueueExternalVpcsForReconcile re-queues all custom VPCs that use external subnets
// so their LRP gateway-chassis lists are kept in sync with external-gateway nodes.
func (c *Controller) enqueueExternalVpcsForReconcile() {
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpcs for external reconcile: %v", err)
		return
	}
	for _, vpc := range vpcs {
		if _, ok := vpc.Labels[util.VpcExternalLabel]; ok {
			continue
		}
		if vpc.Spec.EnableExternal || vpc.Status.EnableExternal {
			c.addOrUpdateVpcQueue.Add(vpc.Name)
		}
	}
}

func nodeReady(node *v1.Node) bool {
	var ready, networkUnavailable bool
	for _, c := range node.Status.Conditions {
		switch c.Type {
		case v1.NodeReady:
			ready = c.Status == v1.ConditionTrue
		case v1.NodeNetworkUnavailable:
			networkUnavailable = c.Status == v1.ConditionTrue
		}
	}
	return ready && !networkUnavailable
}

func kubeOvnAnnotationsChanged(oldAnnotations, newAnnotations map[string]string) bool {
	filterKubeOvnAnnotations := func(annotations map[string]string) map[string]string {
		filtered := make(map[string]string)
		for key, value := range annotations {
			if strings.Contains(key, ".kubernetes.io/") {
				filtered[key] = value
			}
		}
		return filtered
	}

	return !maps.Equal(filterKubeOvnAnnotations(oldAnnotations), filterKubeOvnAnnotations(newAnnotations))
}

func (c *Controller) listVpcBFDPorts() ([]*kubeovnv1.Vpc, error) {
	if c.vpcIndexer == nil {
		return c.vpcsLister.List(labels.Everything())
	}

	objs, err := c.vpcIndexer.ByIndex(IndexVpcByBFDPort, IndexVpcBFDPortEnabled)
	if err != nil {
		return nil, err
	}
	vpcs := make([]*kubeovnv1.Vpc, 0, len(objs))
	for _, obj := range objs {
		vpc, ok := obj.(*kubeovnv1.Vpc)
		if !ok {
			klog.Warningf("unexpected object type in VPC BFDPort indexer: %T", obj)
			continue
		}
		vpcs = append(vpcs, vpc)
	}
	return vpcs, nil
}

func (c *Controller) enqueueVpcBFDPortByNodeChange(oldNode, newNode *v1.Node) {
	vpcs, err := c.listVpcBFDPorts()
	if err != nil {
		klog.Errorf("failed to list VPC BFD ports for node update: %v", err)
		return
	}

	for _, vpc := range vpcs {
		if vpc.Labels != nil && vpc.Labels[util.VpcExternalLabel] == "true" {
			continue
		}
		if !vpc.Spec.BFDPort.IsEnabled() {
			continue
		}

		selector := labels.Everything()
		if vpc.Spec.BFDPort.NodeSelector != nil {
			selector, err = metav1.LabelSelectorAsSelector(vpc.Spec.BFDPort.NodeSelector)
			if err != nil {
				klog.Errorf("failed to parse BFD port node selector of vpc %s: %v", vpc.Name, err)
				c.addOrUpdateVpcQueue.Add(vpc.Name)
				continue
			}
		}

		oldMatched := oldNode != nil && selector.Matches(labels.Set(oldNode.Labels))
		newMatched := newNode != nil && selector.Matches(labels.Set(newNode.Labels))
		if oldMatched || newMatched {
			klog.V(3).Infof("enqueue update vpc %s for BFD port triggered by node change", vpc.Name)
			c.addOrUpdateVpcQueue.Add(vpc.Name)
		}
	}
}

func (c *Controller) enqueueUpdateNode(oldObj, newObj any) {
	oldNode := oldObj.(*v1.Node)
	newNode := newObj.(*v1.Node)
	if oldNode.Annotations[util.IPAddressAnnotation] != newNode.Annotations[util.IPAddressAnnotation] {
		c.enqueueCentralizedServiceProxySubnets()
	}
	nodeReadyChanged := nodeReady(oldNode) != nodeReady(newNode)
	nodeLabelsChanged := !maps.Equal(oldNode.Labels, newNode.Labels)
	nodeAddressesChanged := !slices.Equal(oldNode.Status.Addresses, newNode.Status.Addresses)

	key := cache.MetaObjectToName(newNode).String()
	if c.config.EnableDistributedSharedSubnet && c.isLocalNode(newNode.Name) && kubeOvnAnnotationsChanged(oldNode.Annotations, newNode.Annotations) {
		c.addNodeQueue.Add(key)
	}

	if nodeReadyChanged || kubeOvnAnnotationsChanged(oldNode.Annotations, newNode.Annotations) {
		if len(newNode.Annotations) == 0 || newNode.Annotations[util.AllocatedAnnotation] != "true" {
			klog.V(3).Infof("enqueue add node %s", key)
			c.addNodeQueue.Add(key)
		} else {
			klog.V(3).Infof("enqueue update node %s", key)
			c.updateNodeQueue.Add(key)
		}
	} else if nodeLabelsChanged && newNode.Annotations[util.AllocatedAnnotation] == "true" {
		klog.V(3).Infof("enqueue update node %s for label change", key)
		c.updateNodeQueue.Add(key)
	}
	if nodeReadyChanged || nodeLabelsChanged {
		c.enqueueVpcBFDPortByNodeChange(oldNode, newNode)
	}
	if nodeIsExternalGateway(oldNode) != nodeIsExternalGateway(newNode) {
		c.enqueueExternalVpcsForReconcile()
	}
	if (nodeReadyChanged || nodeLabelsChanged || nodeAddressesChanged) && c.config.EnableOvnLB {
		c.enqueueTrafficDistributionServices()
	}
}

func (c *Controller) enqueueDeleteNode(obj any) {
	var node *v1.Node
	switch t := obj.(type) {
	case *v1.Node:
		node = t
	case cache.DeletedFinalStateUnknown:
		n, ok := t.Obj.(*v1.Node)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		node = n
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(node).String()
	klog.V(3).Infof("enqueue delete node %s", key)
	c.deletingNodeObjMap.Store(key, node)
	c.deleteNodeQueue.Add(key)
	c.enqueueVpcBFDPortByNodeChange(node, nil)
	c.enqueueCentralizedServiceProxySubnets()
	c.enqueueTrafficDistributionServices()
}

func nodeUnderlayAddressSetName(node string, af int) string {
	return fmt.Sprintf("node_%s_underlay_v%d", strings.ReplaceAll(node, "-", "_"), af)
}

func (c *Controller) recordNodeReconcileFailure(node *v1.Node, reason string, err error) {
	if err != nil {
		c.recorder.Eventf(node, v1.EventTypeWarning, reason, "%s", err.Error())
	}
}

type nodeJoinNetwork struct {
	subnet   *kubeovnv1.Subnet
	portName string
	ip       string
	mac      string
}

func (c *Controller) handleAddNode(key string) (err error) {
	c.nodeKeyMutex.LockKey(key)
	defer func() { _ = c.nodeKeyMutex.UnlockKey(key) }()

	cachedNode, err := c.nodesLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get node %s: %v", key, err)
		return err
	}
	node := cachedNode.DeepCopy()
	defer func() { c.recordNodeReconcileFailure(node, "AddNodeFailed", err) }()
	klog.Infof("handle add node %s", node.Name)

	// Notify the external VPCs early: the notification only enqueues the VPCs which then converge on
	// their own based on the latest state, and it must not depend on the join network setup below
	// nor on the node chassis being registered yet (the node update handler covers that case).
	if nodeIsExternalGateway(node) {
		c.enqueueExternalVpcsForReconcile()
	}

	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		return err
	}
	c.recordNodeAddressConflict(node, subnets)

	if err = c.handleNodeAnnotationsForProviderNetworks(node); err != nil {
		klog.Errorf("failed to handle annotations of node %s for provider networks: %v", node.Name, err)
		return err
	}

	var joinNetwork *nodeJoinNetwork
	if joinNetwork, err = c.ensureNodeJoinNetwork(node); err != nil {
		return err
	}
	if c.ownsGlobalState() {
		if err = c.patchNodeJoinNetwork(node, joinNetwork); err != nil {
			return err
		}
		if err = c.addNodeJoinPolicyRoutes(node, joinNetwork); err != nil {
			return err
		}
	}
	if !c.isLocalNode(node.Name) {
		return nil
	}
	if err = c.ensureNodePortGroups(node, subnets, joinNetwork); err != nil {
		return err
	}

	if err := c.UpdateChassisTag(node); err != nil {
		klog.Errorf("failed to update chassis tag for node %s: %v", node.Name, err)
		return err
	}
	c.enqueueTrafficDistributionServices()

	if err := c.retryDelDupChassis(util.ChassisRetryMaxTimes, util.ChassisControllerRetryInterval, c.cleanDuplicatedChassis, node); err != nil {
		klog.Errorf("failed to clean duplicated chassis for node %s: %v", node.Name, err)
		return err
	}
	return nil
}

func (c *Controller) recordNodeAddressConflict(node *v1.Node, subnets []*kubeovnv1.Subnet) {
	nodeIPv4, nodeIPv6 := util.GetNodeInternalIP(*node)
	for _, subnet := range subnets {
		if subnet.Spec.Vpc != c.config.ClusterRouter {
			continue
		}
		v4, v6 := util.SplitStringIP(subnet.Spec.CIDRBlock)
		if subnet.Spec.Vlan != "" || (!util.CIDRContainIP(v4, nodeIPv4) && !util.CIDRContainIP(v6, nodeIPv6)) {
			continue
		}
		msg := fmt.Sprintf("internal IP address of node %s is in CIDR of subnet %s, this may result in network issues", node.Name, subnet.Name)
		klog.Warning(msg)
		c.recorder.Eventf(node, v1.EventTypeWarning, "NodeAddressConflictWithSubnet", "%s", msg)
		return
	}
}

func (c *Controller) ensureNodeJoinNetwork(node *v1.Node) (*nodeJoinNetwork, error) {
	subnet, err := c.subnetsLister.Get(c.config.NodeSwitch)
	if err != nil {
		klog.Errorf("failed to get node subnet: %v", err)
		return nil, err
	}

	portName := util.NodeLspName(node.Name)
	var v4IP, v6IP, mac string
	if node.Annotations[util.AllocatedAnnotation] == "true" && node.Annotations[util.IPAddressAnnotation] != "" && node.Annotations[util.MacAddressAnnotation] != "" &&
		(!c.config.EnableDistributedSharedSubnet || node.Annotations[util.LogicalSwitchAnnotation] == c.config.NodeSwitch) {
		macStr := node.Annotations[util.MacAddressAnnotation]
		v4IP, v6IP, mac, err = c.ipam.GetStaticAddress(portName, portName, node.Annotations[util.IPAddressAnnotation], &macStr, node.Annotations[util.LogicalSwitchAnnotation], true)
	} else {
		if !c.ownsGlobalState() {
			return nil, fmt.Errorf("waiting for gateway owner to allocate join network for node %s", node.Name)
		}
		v4IP, v6IP, mac, err = c.ipam.GetRandomAddress(portName, portName, nil, c.config.NodeSwitch, "", nil, true)
		if err == nil && c.isLocalNode(node.Name) {
			err = c.deleteLogicalSwitchPort(portName)
			if err == nil {
				klog.Infof("deleted stale logical switch port %s", portName)
			}
		}
	}
	if err != nil {
		klog.Errorf("failed to allocate join network address for node %s: %v", node.Name, err)
		return nil, err
	}

	ipStr := util.GetStringIP(v4IP, v6IP)
	if !c.isLocalNode(node.Name) {
		return &nodeJoinNetwork{subnet: subnet, portName: portName, ip: ipStr, mac: mac}, nil
	}
	if err = c.createBareLogicalSwitchPort(c.config.NodeSwitch, portName, ipStr, mac); err != nil {
		klog.Errorf("failed to create logical switch port %s: %v", portName, err)
		return nil, err
	}
	return &nodeJoinNetwork{subnet: subnet, portName: portName, ip: ipStr, mac: mac}, nil
}

func (c *Controller) addNodeJoinPolicyRoutes(node *v1.Node, joinNetwork *nodeJoinNetwork) error {
	if !c.ownsGlobalState() {
		return nil
	}
	nodeIPv4, nodeIPv6 := util.GetNodeInternalIP(*node)
	for ip := range strings.SplitSeq(joinNetwork.ip, ",") {
		if ip == "" {
			continue
		}
		nodeIP, af := nodeIPv4, 4
		protocol := util.CheckProtocol(ip)
		if protocol == kubeovnv1.ProtocolIPv6 {
			nodeIP, af = nodeIPv6, 6
		}
		if nodeIP == "" {
			continue
		}

		match := fmt.Sprintf("ip%d.dst == %s", af, nodeIP)
		externalIDs := map[string]string{"vendor": util.CniTypeName, "node": node.Name, "address-family": strconv.Itoa(af)}
		policy := &kubeovnv1.PolicyRoute{Priority: util.NodeRouterPolicyPriority, Match: match, Action: kubeovnv1.PolicyRouteActionReroute, NextHopIP: ip}
		klog.Infof("add policy route for router: %s, match %s, action %s, nexthop %s, externalID %v", c.config.ClusterRouter, match, policy.Action, ip, externalIDs)
		if err := c.addPolicyRouteToVpc(c.config.ClusterRouter, policy, externalIDs); err != nil {
			klog.Errorf("failed to add logical router policy for node %s: %v", node.Name, err)
			return err
		}

		dnsIPs := make([]string, 0, len(c.config.NodeLocalDNSIPs))
		for _, dnsIP := range c.config.NodeLocalDNSIPs {
			if util.CheckProtocol(dnsIP) == protocol {
				dnsIPs = append(dnsIPs, dnsIP)
			}
		}
		if err := c.addPolicyRouteForLocalDNSCacheOnNode(dnsIPs, joinNetwork.portName, ip, node.Name, af); err != nil {
			klog.Errorf("failed to add policy route for node %s: %v", node.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) patchNodeJoinNetwork(node *v1.Node, joinNetwork *nodeJoinNetwork) error {
	if !c.ownsGlobalState() {
		return nil
	}
	patch := util.KVPatch{
		util.IPAddressAnnotation:     joinNetwork.ip,
		util.MacAddressAnnotation:    joinNetwork.mac,
		util.CidrAnnotation:          joinNetwork.subnet.Spec.CIDRBlock,
		util.GatewayAnnotation:       joinNetwork.subnet.Spec.Gateway,
		util.LogicalSwitchAnnotation: c.config.NodeSwitch,
		util.AllocatedAnnotation:     "true",
		util.PortNameAnnotation:      joinNetwork.portName,
	}
	if err := util.PatchAnnotations(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
		klog.Errorf("failed to update annotations of node %s: %v", node.Name, err)
		return err
	}
	if err := c.createOrUpdateIPCR("", "", joinNetwork.ip, joinNetwork.mac, c.config.NodeSwitch, "", node.Name, ""); err != nil {
		klog.Errorf("failed to create or update IPs %s: %v", joinNetwork.portName, err)
		return err
	}
	return nil
}

func (c *Controller) ensureNodePortGroups(node *v1.Node, subnets []*kubeovnv1.Subnet, joinNetwork *nodeJoinNetwork) error {
	for _, subnet := range subnets {
		if (subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) || subnet.Spec.Vpc != c.config.ClusterRouter || subnet.Name == c.config.NodeSwitch || subnet.Spec.GatewayType != kubeovnv1.GWDistributedType {
			continue
		}
		if err := c.createPortGroupForDistributedSubnet(node, subnet); err != nil {
			klog.Errorf("failed to create port group for node %s and subnet %s: %v", node.Name, subnet.Name, err)
			return err
		}
	}
	c.distributedSubnetNeedSync.Store(true)

	pgName := strings.ReplaceAll(joinNetwork.portName, "-", ".")
	if err := c.createPortGroup(pgName, map[string]string{"node": node.Name, networkPolicyKey: "node" + "/" + node.Name}); err != nil {
		klog.Errorf("create port group %s for node %s: %v", pgName, node.Name, err)
		return err
	}
	if !c.ownsGlobalState() {
		return nil
	}
	if err := c.addPolicyRouteForCentralizedSubnetOnNode(node, joinNetwork.ip); err != nil {
		klog.Errorf("failed to add policy route for node %s, %v", node.Name, err)
		return err
	}
	return nil
}

func (c *Controller) handleNodeAnnotationsForProviderNetworks(node *v1.Node) error {
	if !c.ownsGlobalState() {
		return nil
	}
	providerNetworks, err := c.providerNetworksLister.List(labels.Everything())
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to list provider networks: %v", err)
		return err
	}

	for _, pn := range providerNetworks {
		excludeAnno := fmt.Sprintf(util.ProviderNetworkExcludeTemplate, pn.Name)
		interfaceAnno := fmt.Sprintf(util.ProviderNetworkInterfaceTemplate, pn.Name)

		var newPn *kubeovnv1.ProviderNetwork
		excluded, err := util.IsNodeExcludedFromProviderNetwork(node, pn)
		if err != nil {
			klog.Error(err)
			return err
		}

		// Handle node annotation for exclusion (only when nodeSelector is not set)
		if !excluded && pn.Spec.NodeSelector == nil && len(node.Annotations) != 0 && node.Annotations[excludeAnno] == "true" {
			newPn = pn.DeepCopy()
			newPn.Spec.ExcludeNodes = append(newPn.Spec.ExcludeNodes, node.Name)
			excluded = true
		}

		var customInterface string
		for _, v := range pn.Spec.CustomInterfaces {
			if slices.Contains(v.Nodes, node.Name) {
				customInterface = v.Interface
				break
			}
		}
		if customInterface == "" && len(node.Annotations) != 0 {
			if customInterface = node.Annotations[interfaceAnno]; customInterface != "" {
				if newPn == nil {
					newPn = pn.DeepCopy()
				}
				var index *int
				for i := range newPn.Spec.CustomInterfaces {
					if newPn.Spec.CustomInterfaces[i].Interface == customInterface {
						index = &i
						break
					}
				}
				if index != nil {
					newPn.Spec.CustomInterfaces[*index].Nodes = append(newPn.Spec.CustomInterfaces[*index].Nodes, node.Name)
				} else {
					ci := kubeovnv1.CustomInterface{Interface: customInterface, Nodes: []string{node.Name}}
					newPn.Spec.CustomInterfaces = append(newPn.Spec.CustomInterfaces, ci)
				}
			}
		}

		if newPn != nil {
			if newPn, err = c.config.KubeOvnClient.KubeovnV1().ProviderNetworks().Update(context.Background(), newPn, metav1.UpdateOptions{}); err != nil {
				klog.Errorf("failed to update provider network %s: %v", pn.Name, err)
				return err
			}
		}

		if len(node.Annotations) != 0 {
			patch := util.KVPatch{excludeAnno: nil, interfaceAnno: nil}
			if err = util.PatchAnnotations(c.config.KubeClient.CoreV1().Nodes(), node.Name, patch); err != nil {
				klog.Errorf("failed to patch node %s: %v", node.Name, err)
				return err
			}
		}

		if excluded {
			if newPn == nil {
				newPn = pn.DeepCopy()
			} else {
				newPn = newPn.DeepCopy()
			}

			if newPn.Status.EnsureNodeStandardConditions(node.Name) && !controllerRuntimeVlanEnabled(c.config) {
				_, err = c.config.KubeOvnClient.KubeovnV1().ProviderNetworks().UpdateStatus(context.Background(), newPn, metav1.UpdateOptions{})
				if err != nil {
					klog.Errorf("failed to update status of provider network %s: %v", pn.Name, err)
					return err
				}
			}
		}
	}

	return nil
}

func (c *Controller) handleDeleteNode(key string) (err error) {
	c.nodeKeyMutex.LockKey(key)
	defer func() {
		_ = c.nodeKeyMutex.UnlockKey(key)
		if err == nil {
			c.deletingNodeObjMap.Delete(key)
		}
	}()
	klog.Infof("handle delete node %s", key)

	node, ok := c.deletingNodeObjMap.Load(key)
	if !ok {
		return nil
	}
	defer func() { c.recordNodeReconcileFailure(node, "DeleteNodeFailed", err) }()
	n, _ := c.nodesLister.Get(key)
	if n != nil && n.UID != node.UID {
		klog.Warningf("Node %s is adding, skip the node delete handler, but it may leave some gc resources behind", key)
		return nil
	}
	if err = c.deleteNode(key); err != nil {
		return err
	}
	if nodeIsExternalGateway(node) {
		c.enqueueExternalVpcsForReconcile()
	}
	return nil
}

func (c *Controller) deleteNode(key string) error {
	if c.config.EnableDistributedSharedSubnet && c.ownsGlobalState() && !c.isLocalNode(key) {
		return c.deleteGlobalNodeState(key)
	}

	if !c.ownsGlobalState() {
		if c.isLocalNode(key) {
			return c.OVNNbClient.DeleteLogicalSwitchPort(util.NodeLspName(key))
		}
		return nil
	}

	portName := util.NodeLspName(key)
	klog.Infof("delete logical switch port %s", portName)
	if err := c.deleteLogicalSwitchPort(portName); err != nil {
		klog.Errorf("failed to delete node switch port %s: %v", portName, err)
		return err
	}
	if err := c.deleteChassisByHost(key); err != nil {
		klog.Errorf("failed to delete chassis for node %s: %v", key, err)
		return err
	}

	for _, af := range [...]int{4, 6} {
		if err := c.deletePolicyRouteForLocalDNSCacheOnNode(key, af); err != nil {
			klog.Error(err)
			return err
		}
	}

	// ovn acl doesn't support address_set name with '-', so replace '-' by '.'
	pgName := strings.ReplaceAll(portName, "-", ".")
	if err := c.deletePortGroups(pgName); err != nil {
		klog.Errorf("delete port group %s for node: %v", portName, err)
		return err
	}

	if err := c.deletePolicyRouteForNode(key); err != nil {
		klog.Errorf("failed to delete policy route for node %s: %v", key, err)
		return err
	}

	if err := c.deleteAddressSets(nodeUnderlayAddressSetName(key, 4)); err != nil {
		klog.Errorf("failed to delete address set for node %s: %v", key, err)
		return err
	}
	if err := c.deleteAddressSets(nodeUnderlayAddressSetName(key, 6)); err != nil {
		klog.Errorf("failed to delete address set for node %s: %v", key, err)
		return err
	}

	return c.deleteGlobalNodeState(key)
}

func (c *Controller) deleteGlobalNodeState(key string) error {
	portName := util.NodeLspName(key)
	klog.Infof("release node port %s", portName)
	c.ipam.ReleaseAddressByPod(portName, c.config.NodeSwitch)

	providerNetworks, err := c.providerNetworksLister.List(labels.Everything())
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to list provider networks: %v", err)
		return err
	}

	for _, pn := range providerNetworks {
		if err = c.updateProviderNetworkForNodeDeletion(pn, key); err != nil {
			klog.Error(err)
			return err
		}
	}
	klog.Infof("delete node ip %s", portName)
	if err = c.config.KubeOvnClient.KubeovnV1().IPs().Delete(context.Background(), portName, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		return err
	}

	return nil
}

func (c *Controller) updateProviderNetworkForNodeDeletion(pn *kubeovnv1.ProviderNetwork, node string) error {
	// update provider network status
	var needUpdate bool
	newPn := pn.DeepCopy()
	if slices.Contains(newPn.Status.ReadyNodes, node) {
		newPn.Status.ReadyNodes = util.RemoveString(newPn.Status.ReadyNodes, node)
		needUpdate = true
	}
	if newPn.Status.RemoveNodeConditions(node) {
		needUpdate = true
	}
	if needUpdate && !controllerRuntimeVlanEnabled(c.config) {
		var err error
		newPn, err = c.config.KubeOvnClient.KubeovnV1().ProviderNetworks().UpdateStatus(context.Background(), newPn, metav1.UpdateOptions{})
		if err != nil {
			klog.Errorf("failed to update status of provider network %s: %v", pn.Name, err)
			return err
		}
	}

	// update provider network spec. In runtime modes, ProviderNetwork status is
	// owned by its reconciler, so keep the original status in this spec update.
	if !needUpdate || controllerRuntimeVlanEnabled(c.config) {
		newPn = nil
	} else {
		pn, newPn = newPn, nil
	}
	if excludeNodes := util.RemoveString(pn.Spec.ExcludeNodes, node); len(excludeNodes) != len(pn.Spec.ExcludeNodes) {
		newPn = pn.DeepCopy()
		newPn.Spec.ExcludeNodes = excludeNodes
	}

	var changed bool
	customInterfaces := make([]kubeovnv1.CustomInterface, 0, len(pn.Spec.CustomInterfaces))
	for _, ci := range pn.Spec.CustomInterfaces {
		nodes := util.RemoveString(ci.Nodes, node)
		if !changed {
			changed = len(nodes) == 0 || len(nodes) != len(ci.Nodes)
		}
		if len(nodes) != 0 {
			customInterfaces = append(customInterfaces, kubeovnv1.CustomInterface{Interface: ci.Interface, Nodes: nodes})
		}
	}
	if changed {
		newPn = pn.DeepCopy()
		newPn.Spec.CustomInterfaces = customInterfaces
	}
	if newPn != nil {
		if _, err := c.config.KubeOvnClient.KubeovnV1().ProviderNetworks().Update(context.Background(), newPn, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to update provider network %s: %v", pn.Name, err)
			return err
		}
	}

	return nil
}

func (c *Controller) handleUpdateNode(key string) (err error) {
	c.nodeKeyMutex.LockKey(key)
	defer func() { _ = c.nodeKeyMutex.UnlockKey(key) }()
	klog.Infof("handle update node %s", key)

	node, err := c.nodesLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get node %s: %v", key, err)
		return err
	}
	if !c.ownsGlobalState() && !c.isLocalNode(node.Name) {
		return nil
	}
	defer func() { c.recordNodeReconcileFailure(node, "UpdateNodeFailed", err) }()

	if err = c.handleNodeAnnotationsForProviderNetworks(node); err != nil {
		klog.Errorf("failed to handle annotations of node %s for provider networks: %v", node.Name, err)
		return err
	}

	if !c.isLocalNode(node.Name) {
		return nil
	}

	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to get subnets %v", err)
		return err
	}

	if err := c.UpdateChassisTag(node); err != nil {
		klog.Errorf("failed to update chassis tag for node %s: %v", node.Name, err)
		return err
	}
	c.enqueueTrafficDistributionServices()
	if err := c.retryDelDupChassis(util.ChassisRetryMaxTimes, util.ChassisControllerRetryInterval, c.cleanDuplicatedChassis, node); err != nil {
		klog.Errorf("failed to clean duplicated chassis for node %s: %v", node.Name, err)
		return err
	}

	// A node that joins with the external gateway label already set registers its chassis only
	// after the CNI starts, so the first reconcile may have run before the chassis was available.
	// The chassis annotation is present and UpdateChassisTag verified its SB entry above, so the
	// external VPCs are enqueued to make sure that the LRP chassis lists include this node.
	if node.Annotations[util.ChassisAnnotation] != "" && nodeIsExternalGateway(node) {
		c.enqueueExternalVpcsForReconcile()
	}

	c.distributedSubnetNeedSync.Store(true)

	for _, cachedSubnet := range subnets {
		if cachedSubnet.Spec.GatewayType != kubeovnv1.GWCentralizedType {
			continue
		}

		// For subnets using GatewayNodeSelectors, always trigger reconciliation
		// when node labels change, since the node might have been added or removed
		// from the gateway list
		if cachedSubnet.Spec.GatewayNode == "" && len(cachedSubnet.Spec.GatewayNodeSelectors) > 0 {
			c.enqueueSubnetReconcile(cachedSubnet.Name)
			continue
		}

		if util.GatewayContains(cachedSubnet.Spec.GatewayNode, node.Name) {
			c.subnetKeyMutex.LockKey(cachedSubnet.Name)
			err = func() error {
				defer func() { _ = c.subnetKeyMutex.UnlockKey(cachedSubnet.Name) }()
				return c.reconcileOvnDefaultVpcRoute(cachedSubnet.DeepCopy())
			}()
			if err != nil {
				klog.Error(err)
				return err
			}
		}
	}

	return nil
}

func (c *Controller) syncDistributedSubnetRoutes() {
	if c.config.EnableDistributedSharedSubnet {
		return
	}
	if !c.distributedSubnetNeedSync.Swap(false) {
		return
	}

	klog.V(3).Infoln("start to sync distributed subnet routes")
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		c.distributedSubnetNeedSync.Store(true)
		return
	}

	for _, subnet := range subnets {
		if subnet.Spec.Vpc != c.config.ClusterRouter ||
			subnet.Name == c.config.NodeSwitch ||
			subnet.Spec.GatewayType != kubeovnv1.GWDistributedType ||
			(subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) {
			continue
		}
		if err := c.reconcileDistributedSubnetRouteInDefaultVpc(subnet); err != nil {
			klog.Errorf("failed to reconcile distributed subnet %s route: %v", subnet.Name, err)
			c.distributedSubnetNeedSync.Store(true)
		}
	}
}

func (c *Controller) checkSubnetGateway() {
	if err := c.checkSubnetGatewayNode(); err != nil {
		klog.Errorf("failed to check subnet gateway node: %v", err)
	}
}

func (c *Controller) checkSubnetGatewayNode() error {
	klog.V(3).Infoln("start to check subnet gateway node")
	subnetList, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		return err
	}
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes: %v", err)
		return err
	}

	for _, subnet := range subnetList {
		if (subnet.Spec.Vlan != "" && (subnet.Spec.U2OInterconnection || !subnet.Spec.LogicalGateway)) ||
			subnet.Spec.Vpc != c.config.ClusterRouter ||
			subnet.Name == c.config.NodeSwitch ||
			subnet.Spec.GatewayNode == "" ||
			subnet.Spec.GatewayType != kubeovnv1.GWCentralizedType ||
			!subnet.Spec.EnableEcmp {
			continue
		}
		gwNodes := strings.Split(subnet.Spec.GatewayNode, ",")
		if len(gwNodes) < 2 {
			continue
		}

		for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
			skipCIDR := false
			for _, node := range nodes {
				if skipCIDR {
					break
				}

				ipStr := node.Annotations[util.IPAddressAnnotation]
				for ip := range strings.SplitSeq(ipStr, ",") {
					if util.CheckProtocol(cidrBlock) != util.CheckProtocol(ip) {
						continue
					}

					isGateway := util.GatewayContains(subnet.Spec.GatewayNode, node.Name)
					pingSucceeded := false
					nodeIsReady := nodeReady(node)
					if isGateway {
						pinger, err := goping.NewPinger(ip)
						if err != nil {
							return fmt.Errorf("failed to init pinger, %w", err)
						}
						pinger.SetPrivileged(true)

						count := 5
						pinger.Count = count
						pinger.Timeout = time.Duration(count) * time.Second
						pinger.Interval = 1 * time.Second

						pinger.OnRecv = func(_ *goping.Packet) {
							pingSucceeded = true
							pinger.Stop()
						}
						if err = pinger.Run(); err != nil {
							klog.Errorf("failed to run pinger for destination %s: %v", ip, err)
							return err
						}
						if pingSucceeded {
							klog.V(3).Infof("succeeded to ping %s ip %s on node %s", util.NodeNic, ip, node.Name)
						}
					}

					err = func() error {
						c.subnetKeyMutex.LockKey(subnet.Name)
						defer func() { _ = c.subnetKeyMutex.UnlockKey(subnet.Name) }()

						nextHops, nameIPMap, err := c.getPolicyRouteParams(cidrBlock, util.GatewayRouterPolicyPriority)
						if err != nil {
							klog.Errorf("failed to get ecmp policy route paras for subnet %s: %v", subnet.Name, err)
							skipCIDR = true
							return nil
						}

						exist := nameIPMap[node.Name] == ip
						if isGateway {
							if !pingSucceeded || !nodeIsReady {
								if exist {
									if !pingSucceeded {
										klog.Warningf("failed to ping %s ip %s on node %s", util.NodeNic, ip, node.Name)
									}
									if !nodeIsReady {
										klog.Warningf("node %s is not ready", node.Name)
									}
									klog.Warningf("delete ecmp policy route for node %s ip %s", node.Name, ip)
									nextHops.Delete(ip)
									delete(nameIPMap, node.Name)
									klog.Infof("update policy route for centralized subnet %s, nextHops %s", subnet.Name, nextHops)
									if err = c.updatePolicyRouteForCentralizedSubnet(subnet.Name, cidrBlock, slices.Sorted(nextHops.All()), nameIPMap); err != nil {
										klog.Errorf("failed to delete ecmp policy route for subnet %s on node %s, %v", subnet.Name, node.Name, err)
										return err
									}
								}
							} else if !exist {
								nextHops.Insert(ip)
								if nameIPMap == nil {
									nameIPMap = make(map[string]string, 1)
								}
								nameIPMap[node.Name] = ip
								klog.Infof("update policy route for centralized subnet %s, nextHops %s", subnet.Name, nextHops)
								if err = c.updatePolicyRouteForCentralizedSubnet(subnet.Name, cidrBlock, slices.Sorted(nextHops.All()), nameIPMap); err != nil {
									klog.Errorf("failed to add ecmp policy route for subnet %s on node %s, %v", subnet.Name, node.Name, err)
									return err
								}
							}
						} else if exist {
							klog.Infof("subnet %s gateway nodes does not contain node %s, delete policy route for node ip %s", subnet.Name, node.Name, ip)
							nextHops.Delete(ip)
							delete(nameIPMap, node.Name)
							klog.Infof("update policy route for centralized subnet %s, nextHops %s", subnet.Name, nextHops)
							if err = c.updatePolicyRouteForCentralizedSubnet(subnet.Name, cidrBlock, slices.Sorted(nextHops.All()), nameIPMap); err != nil {
								klog.Errorf("failed to delete ecmp policy route for subnet %s on node %s, %v", subnet.Name, node.Name, err)
								return err
							}
						}

						return nil
					}()
					if err != nil {
						return err
					}
					if skipCIDR {
						break
					}
				}
			}
		}
	}

	return nil
}

func (c *Controller) cleanDuplicatedChassis(node *v1.Node) error {
	// if multi chassis has the same node name, delete all of them
	_, err := c.getChassisByHost(node.Name)
	if err == nil {
		return nil
	}

	if !errors.Is(err, ovs.ErrOneNodeMultiChassis) {
		klog.Errorf("failed to get chassis for node %s: %v", node.Name, err)
		return err
	}

	klog.Warningf("node %s has multiple chassis, deleting all", node.Name)
	if err := c.deleteChassisByHost(node.Name); err != nil {
		klog.Errorf("failed to delete chassis for node %s: %v", node.Name, err)
		return err
	}
	return nil
}

func (c *Controller) retryDelDupChassis(attempts, sleep int, f func(node *v1.Node) error, node *v1.Node) error {
	for i := range attempts {
		err := f(node)
		if err == nil {
			return nil
		}
		klog.Errorf("failed to delete duplicated chassis for node %s: %v", node.Name, err)
		if i < attempts-1 {
			time.Sleep(time.Duration(sleep) * time.Second)
		}
	}
	errMsg := errors.New("exhausting all attempts")
	klog.Error(errMsg)
	return errMsg
}

func (c *Controller) fetchPodsOnNode(nodeName string) ([]string, error) {
	objs, err := c.podIndexer.ByIndex(IndexPodByNode, nodeName)
	if err != nil {
		return nil, err
	}
	ports := make([]string, 0, len(objs))
	for _, obj := range objs {
		pod := obj.(*v1.Pod)
		if pod.Spec.HostNetwork || !isPodAlive(pod) {
			continue
		}

		podName := c.getNameByPod(pod)

		podNets, err := c.getPodKubeovnNets(pod)
		if err != nil {
			klog.Errorf("failed to get pod nets %v", err)
			return nil, err
		}

		for _, podNet := range podNets {
			if !isOvnSubnet(podNet.Subnet) {
				continue
			}
			// Select each NIC independently: a custom-VPC primary network can
			// coexist with a default-VPC secondary network that needs node routing.
			// Keep VLAN ports for the existing node network-policy rules.
			if podNet.Subnet.Spec.Vpc != c.config.ClusterRouter && podNet.Subnet.Spec.Vlan == "" {
				continue
			}

			if pod.Annotations != nil && pod.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, podNet.ProviderName)] == "true" {
				ports = append(ports, ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName))
			}
		}
	}
	return ports, nil
}

func (c *Controller) CheckNodePortGroup() {
	if err := c.checkAndUpdateNodePortGroup(); err != nil {
		klog.Errorf("check node port group status: %v", err)
	}
}

func (c *Controller) checkAndUpdateNodePortGroup() error {
	klog.V(3).Infoln("start to check node port-group status")
	var networkPolicyExists bool
	if c.config.EnableNP {
		networkPolicyExists = len(c.npIndexer.ListKeys()) != 0
	}

	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("list nodes: %v", err)
		return err
	}

	for _, node := range nodes {
		if !c.isLocalNode(node.Name) {
			continue
		}
		// The port-group should already created when add node
		pgName := strings.ReplaceAll(node.Annotations[util.PortNameAnnotation], "-", ".")
		if pgName == "" {
			klog.V(2).Infof("node %s does not have port name annotation, skip port group update", node.Name)
			continue
		}

		// use join IP only when no internal IP exists
		nodeIPv4, nodeIPv6 := util.GetNodeInternalIP(*node)
		joinIP := node.Annotations[util.IPAddressAnnotation]
		joinIPv4, joinIPv6 := util.SplitStringIP(joinIP)
		if nodeIPv4 == "" {
			nodeIPv4 = joinIPv4
		}
		if nodeIPv6 == "" {
			nodeIPv6 = joinIPv6
		}
		nodeIP := strings.Trim(fmt.Sprintf("%s,%s", nodeIPv4, nodeIPv6), ",")

		nodePorts, err := c.fetchPodsOnNode(node.Name)
		if err != nil {
			klog.Errorf("fetch pods for node %v: %v", node.Name, err)
			return err
		}

		if err = c.setPortGroupPorts(pgName, nodePorts); err != nil {
			klog.Errorf("failed to set ports of port group %s: %v", pgName, err)
			return err
		}

		if networkPolicyExists {
			if err := c.createNodeACL(pgName, nodeIP, joinIP); err != nil {
				klog.Errorf("create node acl for node pg %s: %v", pgName, err)
			}
		} else {
			// clear all acl
			if err = c.deletePortGroupACLs(pgName, "", nil); err != nil {
				klog.Errorf("delete node acl for node pg %s: %v", pgName, err)
			}
		}
	}

	return c.syncServiceProxyFallbackPortGroups()
}

func (c *Controller) UpdateChassisTag(node *v1.Node) error {
	annoChassisName := node.Annotations[util.ChassisAnnotation]
	if annoChassisName == "" {
		// kube-ovn-cni not ready to set chassis
		return nil
	}
	chassis, err := c.getChassis(annoChassisName, true)
	if err != nil {
		klog.Errorf("failed to get chassis %s for node %s: %v", annoChassisName, node.Name, err)
		return err
	}
	if chassis == nil {
		klog.Infof("chassis %q not registered for node %s, do chassis gc once", annoChassisName, node.Name)
		// chassis name conflict, do GC
		if err = c.gcChassis(); err != nil {
			klog.Errorf("failed to gc chassis: %v", err)
			return err
		}
		err = &ErrChassisNotFound{Chassis: annoChassisName, Node: node.Name}
		klog.Error(err)
		return err
	}

	if chassis.ExternalIDs == nil || chassis.ExternalIDs["vendor"] != util.CniTypeName {
		klog.Infof("init tag %s for node %s chassis %s", util.CniTypeName, node.Name, chassis.Name)
		if err = c.updateChassisTag(chassis.Name, node.Name); err != nil {
			err := fmt.Errorf("failed to init chassis tag, %w", err)
			klog.Error(err)
			return err
		}
	}
	return nil
}

func (c *Controller) getPolicyRouteParams(cidr string, priority int) (set.Set[string], map[string]string, error) {
	ipSuffix := "ip4"
	if util.CheckProtocol(cidr) == kubeovnv1.ProtocolIPv6 {
		ipSuffix = "ip6"
	}
	match := fmt.Sprintf("%s.src == %s", ipSuffix, cidr)
	policyList, err := c.getLogicalRouterPolicy(c.config.ClusterRouter, priority, match, true)
	if err != nil {
		klog.Errorf("failed to get logical router policy: %v", err)
		return nil, nil, err
	}
	if len(policyList) == 0 {
		return set.Of[string](), map[string]string{}, nil
	}
	return set.Of[string](policyList[0].Nexthops...), maps.Clone(policyList[0].ExternalIDs), nil
}

func (c *Controller) deletePolicyRouteForNode(nodeName string) error {
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("get subnets: %v", err)
		return err
	}

	// Delete the node's policies by owner, not by join address: IPAM may no longer hold the address, and
	// a node reusing it has policies with the same nexthop. Each listed row is deleted only if it still
	// belongs to this node: a node reusing the address may take the row over meanwhile.
	externalIDs := map[string]string{"vendor": util.CniTypeName, "node": nodeName}
	policies, err := c.listLogicalRouterPolicies(c.config.ClusterRouter, util.NodeRouterPolicyPriority, externalIDs, false)
	if err != nil {
		klog.Errorf("failed to list logical router policies of node %s on %s: %v", nodeName, c.config.ClusterRouter, err)
		return err
	}
	for _, policy := range policies {
		if _, err = c.deleteLogicalRouterPolicyIfUnchanged(c.config.ClusterRouter, policy); err != nil {
			klog.Errorf("failed to delete logical router policy %q of node %s from %s: %v", policy.Match, nodeName, c.config.ClusterRouter, err)
			return err
		}
	}

	for _, subnet := range subnets {
		if (subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) || subnet.Spec.Vpc != c.config.ClusterRouter || subnet.Name == c.config.NodeSwitch {
			continue
		}

		if subnet.Spec.GatewayType == kubeovnv1.GWDistributedType {
			pgName := getOverlaySubnetsPortGroupName(subnet.Name, nodeName)
			if err = c.deletePortGroups(pgName); err != nil {
				klog.Errorf("delete port group for subnet %s and node %s: %v", subnet.Name, nodeName, err)
				return err
			}

			klog.Infof("delete policy route for distributed subnet %s, node %s", subnet.Name, nodeName)
			if err = c.deletePolicyRouteForDistributedSubnet(subnet, nodeName); err != nil {
				klog.Errorf("delete policy route for subnet %s and node %s: %v", subnet.Name, nodeName, err)
				return err
			}
		}

		if subnet.Spec.GatewayType == kubeovnv1.GWCentralizedType {
			if err = c.deletePolicyRouteForCentralizedSubnetOnNode(subnet, nodeName); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Controller) deletePolicyRouteForCentralizedSubnetOnNode(subnet *kubeovnv1.Subnet, nodeName string) error {
	c.subnetKeyMutex.LockKey(subnet.Name)
	defer func() { _ = c.subnetKeyMutex.UnlockKey(subnet.Name) }()

	if !subnet.Spec.EnableEcmp {
		klog.Infof("reconcile policy route for centralized subnet %s", subnet.Name)
		if err := c.reconcileDefaultCentralizedSubnetRouteInDefaultVpc(subnet); err != nil {
			klog.Errorf("failed to delete policy route for centralized subnet %s, %v", subnet.Name, err)
			return err
		}
		return nil
	}

	for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		nextHops, nameIPMap, err := c.getPolicyRouteParams(cidrBlock, util.GatewayRouterPolicyPriority)
		if err != nil {
			klog.Errorf("get ecmp policy route paras for subnet %v, error %v", subnet.Name, err)
			continue
		}
		if _, ok := nameIPMap[nodeName]; !ok {
			continue
		}

		nextHops.Delete(nameIPMap[nodeName])
		delete(nameIPMap, nodeName)

		if nextHops.Len() == 0 {
			klog.Infof("delete policy route for centralized subnet %s, nextHops %s", subnet.Name, nextHops)
			if err := c.deletePolicyRouteForCentralizedSubnet(subnet); err != nil {
				klog.Errorf("failed to delete policy route for centralized subnet %s, %v", subnet.Name, err)
				return err
			}
		} else {
			klog.Infof("update policy route for centralized subnet %s, nextHops %s", subnet.Name, nextHops)
			if err = c.updatePolicyRouteForCentralizedSubnet(subnet.Name, cidrBlock, slices.Sorted(nextHops.All()), nameIPMap); err != nil {
				klog.Errorf("failed to update policy route for subnet %s on node %s, %v", subnet.Name, nodeName, err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) addPolicyRouteForCentralizedSubnetOnNode(node *v1.Node, nodeIP string) error {
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to get subnets %v", err)
		return err
	}

	for _, subnet := range subnets {
		if (subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) || subnet.Spec.Vpc != c.config.ClusterRouter || subnet.Name == c.config.NodeSwitch || subnet.Spec.GatewayType != kubeovnv1.GWCentralizedType {
			continue
		}
		c.subnetKeyMutex.LockKey(subnet.Name)
		err = func() error {
			defer func() { _ = c.subnetKeyMutex.UnlockKey(subnet.Name) }()
			nodeName := node.Name
			if subnet.Spec.EnableEcmp {
				if !util.GatewayContains(subnet.Spec.GatewayNode, nodeName) &&
					(subnet.Spec.GatewayNode != "" || !util.MatchLabelSelectors(subnet.Spec.GatewayNodeSelectors, node.Labels)) {
					return nil
				}

				for nextHop := range strings.SplitSeq(nodeIP, ",") {
					for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
						if util.CheckProtocol(cidrBlock) != util.CheckProtocol(nextHop) {
							continue
						}

						nextHops, nameIPMap, err := c.getPolicyRouteParams(cidrBlock, util.GatewayRouterPolicyPriority)
						if err != nil {
							klog.Errorf("get ecmp policy route paras for subnet %v, error %v", subnet.Name, err)
							continue
						}
						if nameIPMap[nodeName] == nextHop {
							continue
						}

						nextHops.Insert(nextHop)
						if nameIPMap == nil {
							nameIPMap = make(map[string]string, 1)
						}
						nameIPMap[nodeName] = nextHop
						klog.Infof("update policy route for centralized subnet %s, nextHops %s", subnet.Name, nextHops)
						if err = c.updatePolicyRouteForCentralizedSubnet(subnet.Name, cidrBlock, slices.Sorted(nextHops.All()), nameIPMap); err != nil {
							klog.Errorf("failed to update policy route for subnet %s on node %s, %v", subnet.Name, nodeName, err)
							return err
						}
					}
				}
			} else {
				if subnet.Status.ActivateGateway != nodeName {
					return nil
				}
				klog.Infof("add policy route for centralized subnet %s, on node %s, ip %s", subnet.Name, nodeName, nodeIP)
				if err = c.addPolicyRouteForCentralizedSubnet(subnet, nodeName, nil, strings.Split(nodeIP, ",")); err != nil {
					klog.Errorf("failed to add active-backup policy route for centralized subnet %s: %v", subnet.Name, err)
					return err
				}
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) addPolicyRouteForLocalDNSCacheOnNode(dnsIPs []string, nodePortName, nodeIP, nodeName string, af int) error {
	if len(dnsIPs) == 0 {
		return c.deletePolicyRouteForLocalDNSCacheOnNode(nodeName, af)
	}

	var (
		externalIDs = map[string]string{
			"vendor":          util.CniTypeName,
			"node":            nodeName,
			"address-family":  strconv.Itoa(af),
			"isLocalDnsCache": "true",
		}
		pgAs     = strings.ReplaceAll(fmt.Sprintf("%s_ip%d", nodePortName, af), "-", ".")
		action   = kubeovnv1.PolicyRouteActionReroute
		nextHops = []string{nodeIP}
	)
	matches := make(set.Set[string], len(dnsIPs))
	for _, ip := range dnsIPs {
		matches.Insert(fmt.Sprintf("ip%d.src == $%s && ip%d.dst == %s", af, pgAs, af, ip))
	}

	policies, err := c.listLogicalRouterPolicies(c.config.ClusterRouter, -1, externalIDs, true)
	if err != nil {
		klog.Errorf("failed to list logical router policies for node %q af %d: %v", nodeName, af, err)
		return err
	}

	for _, policy := range policies {
		if policy.Priority == util.NodeRouterPolicyPriority && policy.Action == string(action) && slices.Equal(policy.Nexthops, nextHops) && matches.Contains(policy.Match) {
			matches.Delete(policy.Match)
			continue
		}
		// delete unused policy router policy
		klog.Infof("deleting logical router policy by UUID %s", policy.UUID)
		if err = c.deleteLogicalRouterPolicyByUUID(c.config.ClusterRouter, policy.UUID); err != nil {
			klog.Errorf("failed to delete logical router policy by UUID %s: %v", policy.UUID, err)
			return err
		}
	}

	for _, match := range slices.Sorted(matches.All()) {
		klog.Infof("add node local dns cache policy route for router %s: match %q, action %q, nexthop %q, externalID %v", c.config.ClusterRouter, match, action, nodeIP, externalIDs)
		if err := c.addPolicyRouteToVpc(
			c.config.ClusterRouter,
			&kubeovnv1.PolicyRoute{
				Priority:  util.NodeRouterPolicyPriority,
				Match:     match,
				Action:    action,
				NextHopIP: nodeIP,
			},
			externalIDs,
		); err != nil {
			klog.Errorf("failed to add logical router policy for node %s: %v", nodeName, err)
			return err
		}
	}

	return nil
}

func (c *Controller) deletePolicyRouteForLocalDNSCacheOnNode(nodeName string, af int) error {
	policies, err := c.listLogicalRouterPolicies(c.config.ClusterRouter, -1, map[string]string{
		"vendor":          util.CniTypeName,
		"node":            nodeName,
		"address-family":  strconv.Itoa(af),
		"isLocalDnsCache": "true",
	}, true)
	if err != nil {
		klog.Errorf("failed to list logical router policies: %v", err)
		return err
	}
	if len(policies) == 0 {
		return nil
	}

	for _, policy := range policies {
		klog.Infof("delete node local dns cache policy route for router %s with match %s", c.config.ClusterRouter, policy.Match)
		// delete the listed row only if it still belongs to this node: another node may take it over after the list
		if _, err := c.deleteLogicalRouterPolicyIfUnchanged(c.config.ClusterRouter, policy); err != nil {
			klog.Errorf("failed to delete policy route for node local dns in router %s with match %s: %v", c.config.ClusterRouter, policy.Match, err)
			return err
		}
	}
	return nil
}
