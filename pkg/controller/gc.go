package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnclient "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/typed/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnsb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// lspAllocation identifies the allocation seen by a GC pass. An LSP can be
// updated in place while retaining its UUID.
type lspAllocation struct {
	uuid, name, pod, subnet, addresses string
}

func observedLSPAllocation(lsp ovnnb.LogicalSwitchPort) lspAllocation {
	return lspAllocation{
		uuid: lsp.UUID, name: lsp.Name,
		pod: lsp.ExternalIDs["pod"], subnet: lsp.ExternalIDs[ovs.LogicalSwitchKey],
		addresses: strings.Join(slices.Sorted(slices.Values(lsp.Addresses)), "\x00"),
	}
}

var lastNoPodLSP = set.Of[lspAllocation]()

// orphanIPCleanup records the IP observed before a successful LSP deletion.
type orphanIPCleanup struct {
	ip     *kubeovnv1.IP
	podKey string
}

func (c *Controller) gc() error {
	if c.config.GCInterval == 0 {
		klog.Infof("gc is disabled")
		return nil
	}
	gcFunctions := []func() error{
		c.gcNode,
		c.gcLogicalSwitch,
		c.gcCustomLogicalRouter,
		// The lsp gc is processed periodically by markAndCleanLSP, will not gc lsp when init
		// The chassis gc is processed periodically (with the same run-once-at-startup
		// guarantee from wait.Until), will not gc chassis here.
		c.gcLoadBalancer,
		c.gcNetworkPolicy,
		c.gcAdminNetworkPolicy,
		c.gcDisabledDNSNameResolvers,
		c.gcSecurityGroup,
		c.gcAddressSet,
		c.gcRoutePolicy,
		c.gcStaticRoute,
		c.gcVpcNatGateway,
		c.gcLogicalRouterPort,
		c.gcIP,
		c.gcLbSvcPods,
		c.gcVPCDNS,
		c.gcRouterLBRules,
	}
	for _, gcFunc := range gcFunctions {
		if err := gcFunc(); err != nil {
			klog.Error(err)
			return err
		}
	}
	return nil
}

// periodicGC runs the gc passes that are re-evaluated on every GCInterval
// tick rather than once at startup. gcChassis runs here instead of in
// c.gc()'s gcFunctions so a renamed node's stale chassis is picked up on the
// next tick; wait.Until runs this immediately on the first iteration,
// preserving the previous run-once-at-startup behavior. A failure in one pass
// does not skip the other.
func (c *Controller) periodicGC() {
	if err := c.markAndCleanLSP(); err != nil {
		klog.Errorf("gc lsp error: %v", err)
	}
	if err := c.gcChassis(); err != nil {
		klog.Errorf("gc chassis error: %v", err)
	}
}

func (c *Controller) gcLogicalRouterPort() error {
	klog.Infof("start to gc logical router port")
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc, %v", err)
		return err
	}

	exceptPeerPorts := set.Of[string]()
	for _, vpc := range vpcs {
		for _, peer := range vpc.Status.VpcPeerings {
			exceptPeerPorts.Insert(fmt.Sprintf("%s-%s", vpc.Name, peer))
		}
	}

	if err = c.OVNNbClient.DeleteLogicalRouterPorts(
		map[string]string{"vendor": util.CniTypeName},
		logicalRouterPortFilter(exceptPeerPorts),
	); err != nil {
		klog.Errorf("delete non-existent peer logical router port: %v", err)
		return err
	}
	klog.Infof("finish to gc logical router port")
	return nil
}

func (c *Controller) gcVpcNatGateway() error {
	klog.Infof("start to gc vpc nat gateway")
	gws, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc nat gateway, %v", err)
		return err
	}

	var gwStsNames []string
	for _, gw := range gws {
		_, err = c.vpcsLister.Get(gw.Spec.Vpc)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get vpc, %v", err)
				return err
			}
			if err = c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Delete(context.Background(), gw.Name, metav1.DeleteOptions{}); err != nil {
				if k8serrors.IsNotFound(err) {
					// the gateway is already gone: do not keep its statefulset
					continue
				}
				klog.Errorf("failed to delete vpc nat gateway, %v", err)
				return err
			}
		}
		gwStsNames = append(gwStsNames, util.GenNatGwName(gw.Name))
	}

	stss, err := c.config.KubeClient.AppsV1().StatefulSets(c.config.PodNamespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: labels.Set{util.VpcNatGatewayLabel: "true"}.AsSelector().String(),
	})
	if err != nil {
		klog.Errorf("failed to list vpc nat gateway statefulset, %v", err)
		return err
	}
	for _, sts := range stss.Items {
		if !slices.Contains(gwStsNames, sts.Name) {
			err = c.config.KubeClient.AppsV1().StatefulSets(c.config.PodNamespace).Delete(context.Background(), sts.Name, metav1.DeleteOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to delete vpc nat gateway statefulset, %v", err)
				return err
			}
		}
	}
	klog.Infof("finish to gc vpc nat gateway")
	return nil
}

func (c *Controller) gcLogicalSwitch() error {
	klog.Infof("start to gc logical switch")
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnet, %v", err)
		return err
	}

	lss, err := c.OVNNbClient.ListLogicalSwitchNames(c.config.EnableExternalVpc, nil)
	if err != nil {
		klog.Errorf("failed to list logical switch: %v", err)
		return err
	}

	subnetNames := set.Of[string]()
	subnetMap := make(map[string]*kubeovnv1.Subnet, len(subnets))
	for _, s := range subnets {
		subnetMap[s.Name] = s
		subnetNames.Insert(s.Name)
	}

	klog.Infof("logical switch in ovn: %v", lss)
	klog.Infof("subnet in kubernetes: %v", subnetNames)
	for _, ls := range lss {
		if ls == util.InterconnectionSwitch ||
			ls == util.ExternalGatewaySwitch ||
			ls == c.config.ExternalGatewaySwitch {
			continue
		}
		if s := subnetMap[ls]; s != nil && isOvnSubnet(s) {
			continue
		}

		klog.Infof("gc logical switch %s", ls)
		if err = c.handleDeleteLogicalSwitch(ls); err != nil {
			klog.Errorf("failed to gc logical switch %q: %v", ls, err)
			return err
		}
	}
	klog.Infof("finish to gc logical switch")

	return nil
}

func (c *Controller) gcCustomLogicalRouter() error {
	klog.Infof("start to gc logical router")
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc, %v", err)
		return err
	}

	lrs, err := c.OVNNbClient.ListLogicalRouterNames(c.config.EnableExternalVpc, nil)
	if err != nil {
		klog.Errorf("failed to list logical router, %v", err)
		return err
	}

	vpcNames := set.Of[string]()
	for _, v := range vpcs {
		vpcNames.Insert(v.Name)
	}

	klog.Infof("lr in ovn: %v", lrs)
	klog.Infof("vpc in kubernetes: %v", vpcNames)

	for _, lr := range lrs {
		if lr == c.config.ClusterRouter || vpcNames.Contains(lr) {
			continue
		}

		klog.Infof("gc logical router %s", lr)
		if err = c.deleteVpcRouter(lr); err != nil {
			klog.Errorf("failed to gc logical router %q: %v", lr, err)
			return err
		}
	}
	klog.Infof("finish to gc logical router")
	return nil
}

func (c *Controller) gcNode() error {
	klog.Infof("start to gc nodes")
	ips, err := c.ipsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ip, %v", err)
		return err
	}

	for _, ip := range ips {
		if !strings.HasPrefix(ip.Name, util.NodeLspPrefix) || strings.Contains(ip.Name, ".") {
			continue
		}
		if err := c.gcStaleNode(ip.Name[len(util.NodeLspPrefix):]); err != nil {
			return err
		}
	}

	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(c.config.ClusterRouter, util.NodeRouterPolicyPriority, map[string]string{"vendor": util.CniTypeName}, false)
	if err != nil {
		klog.Errorf("failed to list logical router policies on lr %s: %v", c.config.ClusterRouter, err)
		return err
	}
	gatewayRouterPolicies, err := c.OVNNbClient.ListLogicalRouterPolicies(c.config.ClusterRouter, util.GatewayRouterPolicyPriority, map[string]string{"vendor": util.CniTypeName}, false)
	if err != nil {
		klog.Errorf("failed to list logical router policies priority %d on lr %s: %v", util.GatewayRouterPolicyPriority, c.config.ClusterRouter, err)
		return err
	}
	policies = append(policies, gatewayRouterPolicies...)
	for _, policy := range policies {
		// skip the policy for centralized subnet
		owner, ok := policy.ExternalIDs["node"]
		if !ok {
			continue
		}
		if err := c.gcStaleNodeRouterPolicy(owner, policy); err != nil {
			return err
		}
	}

	klog.Infof("finish to gc nodes")
	return nil
}

// gcStaleNode deletes the resources of a node that no longer exists. Workers run while gc lists, so the node
// is read under the lock its handlers hold: a node joining meanwhile keeps what its add handler creates.
func (c *Controller) gcStaleNode(node string) error {
	c.nodeKeyMutex.LockKey(node)
	defer func() { _ = c.nodeKeyMutex.UnlockKey(node) }()

	if _, err := c.nodesLister.Get(node); err == nil {
		return nil
	} else if !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to get node %s: %v", node, err)
		return err
	}
	klog.Infof("gc node %s", node)
	if err := c.deleteNode(node); err != nil {
		klog.Errorf("failed to gc node %s: %v", node, err)
		return err
	}
	return nil
}

// gcStaleNodeRouterPolicy deletes a router policy whose owning node no longer exists. Workers run while gc
// lists, so the owner is read under the lock its handlers hold: a same-name replacement adopts the row with
// the same external IDs, and the unchanged-row guard alone would not keep it.
func (c *Controller) gcStaleNodeRouterPolicy(owner string, policy *ovnnb.LogicalRouterPolicy) error {
	c.nodeKeyMutex.LockKey(owner)
	defer func() { _ = c.nodeKeyMutex.UnlockKey(owner) }()

	if _, err := c.nodesLister.Get(owner); err == nil {
		return nil
	} else if !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to get node %s: %v", owner, err)
		return err
	}
	klog.Infof("gc logical router policy %q priority %d on lr %s", policy.Match, policy.Priority, c.config.ClusterRouter)
	// delete the listed row only: a node reusing the join address may have taken it over since the list
	if _, err := c.OVNNbClient.DeleteLogicalRouterPolicyIfUnchanged(c.config.ClusterRouter, policy); err != nil {
		klog.Errorf("failed to delete logical router policy %q on lr %s: %v", policy.Match, c.config.ClusterRouter, err)
		return err
	}
	return nil
}

func (c *Controller) checkIPOwnerExists(ip *kubeovnv1.IP) (bool, error) {
	// Check if Subnet exists
	if !c.ipam.HasSubnet(ip.Spec.Subnet) {
		return false, nil
	}

	// Check if Node exists
	if ip.Spec.Namespace == metav1.NamespaceNone && ip.Spec.NodeName == ip.Spec.PodName {
		_, err := c.nodesLister.Get(ip.Spec.NodeName)
		if err != nil && k8serrors.IsNotFound(err) {
			return false, nil
		}
		return true, err
	}

	// A VM-owned VMI has a VM; a standalone VMI owns its address directly.
	if ip.Spec.PodType == util.KindVirtualMachine {
		_, err := c.config.KubevirtClient.VirtualMachine(ip.Spec.Namespace).Get(context.Background(), ip.Spec.PodName, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			vmi, vmiErr := c.config.KubevirtClient.VirtualMachineInstance(ip.Spec.Namespace).Get(context.Background(), ip.Spec.PodName, metav1.GetOptions{})
			if vmiErr != nil && !k8serrors.IsNotFound(vmiErr) {
				return false, vmiErr
			}
			if vmiErr == nil && vmi.DeletionTimestamp.IsZero() {
				return true, nil
			}
			pods, listErr := c.podsLister.Pods(ip.Spec.Namespace).List(labels.Everything())
			if listErr != nil {
				return false, listErr
			}
			for _, pod := range pods {
				if isAliveVMPod(pod, ip.Spec.PodName) {
					return true, nil
				}
			}
			return false, nil
		}
		return true, err
	}

	// Check if StatefulSet exists
	if ip.Spec.PodType == util.KindStatefulSet {
		// Extract StatefulSet name from pod name by removing the last part after '-'
		// e.g., "vpc-nat-gw-rg-f6d4e7973976430-default-sto-1-0" -> "vpc-nat-gw-rg-f6d4e7973976430-default-sto-1"
		stsName := ip.Spec.PodName
		if lastDash := strings.LastIndex(stsName, "-"); lastDash != -1 {
			stsName = stsName[:lastDash]
		}

		_, err := c.config.KubeClient.AppsV1().StatefulSets(ip.Spec.Namespace).Get(context.Background(), stsName, metav1.GetOptions{})
		if err != nil && k8serrors.IsNotFound(err) {
			return false, nil
		}
		return true, err
	}

	// check whether the ip belongs to a subnet's u2o ip or mcast query ip
	if owners := ip.GetOwnerReferences(); len(owners) != 0 {
		var err error
		var ownerExists bool
		for owner := range slices.Values(owners) {
			switch owner.Kind {
			case util.KindNode:
				_, err = c.nodesLister.Get(owner.Name)
			case util.KindSubnet:
				_, err = c.subnetsLister.Get(owner.Name)
			default:
				klog.Errorf("unsupported owner kind %s for ip %s", owner.Kind, ip.Name)
				continue
			}
			if err == nil {
				// currently we do not check owner's UID
				ownerExists = true
				break
			}
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get owner %s %s for ip %s: %v", owner.Kind, owner.Name, ip.Name, err)
			}
		}
		return ownerExists, nil
	}

	// Check if Normal Pod exists
	if ip.Spec.PodType == "" {
		pod, err := c.podsLister.Pods(ip.Spec.Namespace).Get(ip.Spec.PodName)
		if err != nil && k8serrors.IsNotFound(err) {
			return false, nil
		}
		return !pod.Spec.HostNetwork, err
	}

	return true, nil
}

func (c *Controller) gcIP() error {
	klog.Infof("start to gc ips")
	ips, err := c.ipsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ip, %v", err)
		return err
	}
	for _, ip := range ips {
		exist, err := c.checkIPOwnerExists(ip)
		if err != nil {
			klog.Errorf("failed to check ip owner exists, %v", err)
			continue
		}
		if !exist {
			klog.Infof("gc ip %s", ip.Name)
			if err := c.config.KubeOvnClient.KubeovnV1().IPs().Delete(context.Background(), ip.Name, metav1.DeleteOptions{}); err != nil {
				klog.Errorf("failed to gc ip %s, %v", ip.Name, err)
			}
		}
	}
	klog.Infof("finish to gc ips")
	return nil
}

func (c *Controller) keepNodeLSPs(nodes []*corev1.Node, ipMap set.Set[string]) map[string]string {
	result := make(map[string]string, len(nodes))
	for _, node := range nodes {
		if node.Annotations[util.AllocatedAnnotation] == "true" {
			portName := util.NodeLspName(node.Name)
			result[portName] = node.Name
			ipMap.Insert(portName)
		}
	}
	return result
}

func (c *Controller) enqueueMissingNodeLSPs(nodes map[string]string, existing set.Set[string]) {
	for portName, nodeName := range nodes {
		if existing.Contains(portName) {
			continue
		}

		klog.Warningf("node logical switch port %s is missing, enqueue node %s for reconciliation", portName, nodeName)
		c.addNodeQueue.Add(nodeName)
	}
}

func (c *Controller) markAndCleanLSP() error {
	klog.V(4).Infof("start to gc logical switch ports")
	pods, err := c.podsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ip, %v", err)
		return err
	}
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list node, %v", err)
		return err
	}
	ipMap := make(set.Set[string], len(pods)+len(nodes))
	for _, pod := range pods {
		if pod.Spec.HostNetwork {
			continue
		}

		if isStsPod, stsName, stsUID := isStatefulSetPod(pod); isStsPod {
			if isStatefulSetPodToGC(c.config.KubeClient, pod, stsName, stsUID) {
				continue
			}
		} else if !isPodAlive(pod) {
			continue
		}
		podName := c.getNameByPod(pod)

		for k, v := range pod.Annotations {
			if !strings.Contains(k, util.AllocatedAnnotationSuffix) || v != "true" {
				continue
			}
			providerName := strings.ReplaceAll(k, util.AllocatedAnnotationSuffix, "")
			isProviderOvn, err := c.isOVNProvided(providerName, pod)
			if err != nil {
				klog.Errorf("determine if provider is ovn failed %v", err)
			}
			if !isProviderOvn {
				continue
			}
			ipMap.Insert(ovs.PodNameToPortName(podName, pod.Namespace, providerName))
		}
	}
	nodeLspMap := c.keepNodeLSPs(nodes, ipMap)

	// The lsp for vm pod should not be deleted if vm still exists.
	// Abort the GC cycle on a list failure so we never delete live VM LSPs based on an incomplete keep-set.
	vmLsps, err := c.getVMLsps()
	if err != nil {
		klog.Errorf("failed to get vm lsps, %v", err)
		return err
	}
	ipMap.UnionWith(set.Of(vmLsps...))

	vipsMap, unmanagedVipLsps, err := c.getVIPLSPsForGC()
	if err != nil {
		return err
	}
	lsps, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(c.config.EnableExternalVpc, nil)
	if err != nil {
		klog.Errorf("failed to list logical switch port, %v", err)
		return err
	}

	pendingErr := c.retryOrphanIPCleanup(func(name string) bool {
		return ipMap.Contains(name) || vipsMap.Contains(name)
	})

	noPodLSP := set.Of[lspAllocation]()
	lspMap := make(set.Set[string], len(lsps))
	for _, lsp := range lsps {
		lspMap.Insert(lsp.Name)
		if ipMap.Contains(lsp.Name) || vipsMap.Contains(lsp.Name) {
			continue
		}
		lspKey := observedLSPAllocation(lsp)
		if !lastNoPodLSP.Contains(lspKey) {
			noPodLSP.Insert(lspKey)
			continue
		}

		if vipName, ok := unmanagedVipLsps[lsp.Name]; ok {
			klog.Warningf("gc logical switch port %s of vip %s: its vip type is no longer supported, "+
				"only switch_lb_vip keeps a logical switch port", lsp.Name, vipName)
		}
		if err := c.gcOrphanLogicalSwitchPort(lsp); err != nil {
			return errors.Join(pendingErr, err)
		}
	}
	c.enqueueMissingNodeLSPs(nodeLspMap, lspMap)
	lastNoPodLSP = noPodLSP

	for ipName := range ipMap {
		if lspMap.Contains(ipName) {
			continue
		}
		if _, ok := nodeLspMap[ipName]; ok {
			continue
		}
		klog.Errorf("lsp lost for pod %s, please delete the pod and retry", ipName)
	}

	klog.V(4).Infof("finish to gc logical switch ports")
	return pendingErr
}

func (c *Controller) getVIPLSPsForGC() (set.Set[string], map[string]string, error) {
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list virtual ip, %v", err)
		return nil, nil, err
	}
	vipsMap := make(set.Set[string], len(vips))
	// lsps of vip types kube-ovn no longer manages, reclaimed with an explicit warning
	unmanagedVipLsps := make(map[string]string, len(vips))
	for _, vip := range vips {
		if vip.Spec.Type != "" {
			subnetName := vip.Spec.Subnet
			if subnetName == "" {
				klog.Errorf("failed to gc vip '%s', subnet should be set", vip.Name)
				continue
			}

			subnet, err := c.subnetsLister.Get(subnetName)
			if err != nil {
				klog.Errorf("failed to get subnet %s: %v", subnetName, err)
				continue
			}

			portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
			// switch_lb_rule is the only type whose normal lsp kube-ovn creates and keeps in
			// sync. An aap vip has no normal lsp at all, only a virtual one, which
			// ListNormalLogicalSwitchPorts never returns. Any other type is a leftover of the
			// removed kube_host_vm_vip handling: nothing creates or reconciles that lsp
			// anymore, so gc reclaims it.
			if vip.Spec.Type == util.SwitchLBRuleVip {
				vipsMap.Insert(portName)
			} else {
				unmanagedVipLsps[portName] = vip.Name
			}
		}
	}
	return vipsMap, unmanagedVipLsps, nil
}

func (c *Controller) gcOrphanLogicalSwitchPort(lsp ovnnb.LogicalSwitchPort) error {
	ctx := context.Background()
	ips := c.config.KubeOvnClient.KubeovnV1().IPs()
	ipCR, err := ips.Get(ctx, lsp.Name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		ipCR = nil
	} else if err != nil {
		return fmt.Errorf("get ip %s: %w", lsp.Name, err)
	}

	if ipCR != nil && !ipCRMatchesLSP(ipCR, lsp) {
		klog.Infof("skip gc ip %s because its logical switch port describes a different allocation", ipCR.Name)
		ipCR = nil
	}

	klog.Infof("gc logical switch port %s", lsp.Name)
	deleted, err := c.OVNNbClient.DeleteLogicalSwitchPortIfUnchanged(&lsp)
	if err != nil {
		return fmt.Errorf("delete lsp %s: %w", lsp.Name, err)
	}
	if !deleted || ipCR == nil {
		return nil
	}
	if ipCR.Labels[util.IPReservedLabel] == "true" {
		klog.Infof("gc skip reserved ip %s", ipCR.Name)
		return nil
	}

	cleanup := orphanIPCleanup{ip: ipCR, podKey: lsp.ExternalIDs["pod"]}
	if err := c.finishOrphanIPCleanup(cleanup); err != nil {
		if c.pendingOrphanIPs == nil {
			c.pendingOrphanIPs = make(map[string]orphanIPCleanup)
		}
		c.pendingOrphanIPs[ipCR.Name] = cleanup
		return err
	}
	return nil
}

func (c *Controller) retryOrphanIPCleanup(isRetained func(string) bool) error {
	var result error
	for name, cleanup := range c.pendingOrphanIPs {
		if isRetained(name) {
			delete(c.pendingOrphanIPs, name)
			continue
		}
		exists, err := c.OVNNbClient.LogicalSwitchPortExists(name)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		if exists {
			delete(c.pendingOrphanIPs, name)
			continue
		}
		current, err := c.config.KubeOvnClient.KubeovnV1().IPs().Get(context.Background(), name, metav1.GetOptions{})
		switch {
		case k8serrors.IsNotFound(err):
			// The earlier delete may have succeeded despite an API error.
			c.releaseOrphanIPAllocation(cleanup.podKey, cleanup.ip)
		case err != nil:
			result = errors.Join(result, err)
			continue
		case !sameIPCRAllocation(cleanup.ip, current) || current.ResourceVersion != cleanup.ip.ResourceVersion || current.Labels[util.IPReservedLabel] == "true":
			// Across GC passes, require the original version as well as the allocation.
			// Any intervening update may have adopted the IP CR.
		default:
			options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &current.UID, ResourceVersion: &current.ResourceVersion}}
			err := c.config.KubeOvnClient.KubeovnV1().IPs().Delete(context.Background(), name, options)
			if err != nil && !k8serrors.IsNotFound(err) {
				result = errors.Join(result, err)
				continue
			}
			c.releaseOrphanIPAllocation(cleanup.podKey, current)
		}
		delete(c.pendingOrphanIPs, name)
	}
	return result
}

func (c *Controller) finishOrphanIPCleanup(cleanup orphanIPCleanup) error {
	klog.Infof("gc ip %s", cleanup.ip.Name)
	ip, err := deleteOrphanIPCR(context.Background(), c.config.KubeOvnClient.KubeovnV1().IPs(), cleanup.ip)
	if err != nil || ip == nil {
		return err
	}
	c.releaseOrphanIPAllocation(cleanup.podKey, ip)
	return nil
}

func (c *Controller) releaseOrphanIPAllocation(podKey string, ip *kubeovnv1.IP) {
	if ip.Spec.Subnet == "" {
		klog.Errorf("ip %s has no subnet", ip.Name)
		return
	}
	// The IP controller releases allocations for namespaced IPs with a finalizer.
	// Release directly for older IP CRs that are deleted without finalization.
	if ip.Spec.Namespace != "" && (slices.Contains(ip.Finalizers, util.KubeOVNControllerFinalizer) ||
		slices.Contains(ip.Finalizers, util.DeprecatedFinalizerName)) {
		return
	}
	if podKey != "" {
		c.releaseIPCRAllocation(podKey, ip)
	}
}

func ipCRMatchesLSP(ip *kubeovnv1.IP, lsp ovnnb.LogicalSwitchPort) bool {
	podKey, subnet := lsp.ExternalIDs["pod"], lsp.ExternalIDs[ovs.LogicalSwitchKey]
	if subnet != "" && ip.Spec.Subnet != "" && subnet != ip.Spec.Subnet {
		return false
	}
	if ip.Spec.Namespace == "" {
		return true
	}
	if podKey != "" && podKey != cache.NewObjectName(ip.Spec.Namespace, ip.Spec.PodName).String() {
		return false
	}

	v4, v6 := ipCRAddresses(ip)
	var hasStaticAddress, seenV4, seenV6 bool
	for _, address := range lsp.Addresses {
		mac, addresses, _ := strings.Cut(address, " ")
		if _, err := net.ParseMAC(mac); err != nil {
			continue
		}
		hasStaticAddress = true
		if ip.Spec.MacAddress != "" && !strings.EqualFold(mac, ip.Spec.MacAddress) {
			return false
		}
		for value := range strings.FieldsSeq(addresses) {
			address := net.ParseIP(value)
			if address == nil {
				continue
			}
			expected := v6
			if address.To4() != nil {
				expected = v4
				seenV4 = true
			} else {
				seenV6 = true
			}
			if !address.Equal(net.ParseIP(expected)) {
				return false
			}
		}
	}
	// Legacy ports may only carry an OVN address keyword such as "unknown".
	return !hasStaticAddress || (seenV4 == (v4 != "") && seenV6 == (v6 != ""))
}

func deleteOrphanIPCR(ctx context.Context, ips kubeovnclient.IPInterface, observed *kubeovnv1.IP) (*kubeovnv1.IP, error) {
	var deleted *kubeovnv1.IP
	current := observed
	retriable := func(err error) bool {
		return k8serrors.IsConflict(err) || k8serrors.IsServiceUnavailable(err) ||
			k8serrors.IsTimeout(err) || k8serrors.IsServerTimeout(err) || k8serrors.IsTooManyRequests(err)
	}
	err := retry.OnError(retry.DefaultBackoff, retriable, func() error {
		if current == nil {
			latest, err := ips.Get(ctx, observed.Name, metav1.GetOptions{})
			if k8serrors.IsNotFound(err) {
				deleted = observed
				return nil
			}
			if err != nil {
				return err
			}
			current = latest
			if !sameIPCRAllocation(observed, current) || current.Labels[util.IPReservedLabel] == "true" {
				return nil
			}
		}
		options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &current.UID, ResourceVersion: &current.ResourceVersion}}
		if err := ips.Delete(ctx, current.Name, options); err != nil && !k8serrors.IsNotFound(err) {
			current = nil
			return err
		}
		deleted = current
		return nil
	})
	if err != nil && !k8serrors.IsNotFound(err) {
		return nil, fmt.Errorf("delete ip %s: %w", observed.Name, err)
	}
	return deleted, nil
}

func sameIPCRAllocation(a, b *kubeovnv1.IP) bool {
	v4, v6 := ipCRAddresses(a)
	otherV4, otherV6 := ipCRAddresses(b)
	return a.UID == b.UID && a.Spec.Namespace == b.Spec.Namespace && a.Spec.PodName == b.Spec.PodName &&
		a.Spec.NodeName == b.Spec.NodeName && a.Spec.Subnet == b.Spec.Subnet &&
		a.Spec.MacAddress == b.Spec.MacAddress && v4 == otherV4 && v6 == otherV6
}

func (c *Controller) gcLoadBalancer() error {
	klog.Infof("start to gc load balancers")

	dnats, err := c.ovnDnatRulesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list dnats, %v", err)
		return err
	}

	vpcLbs := make(set.Set[string], len(dnats))
	dnatOwnerKeys := make(set.Set[string], len(dnats))
	for _, dnat := range dnats {
		vpcLbs.Insert(dnat.Name)
		vpcName := cmp.Or(dnat.Status.Vpc, dnat.Spec.Vpc)
		if ownerKey := dnatLoadBalancerOwnerKey(dnat, vpcName); ownerKey != "" {
			dnatOwnerKeys.Insert(ownerKey)
		}
	}

	if !c.config.EnableOvnLB {
		return c.gcLoadBalancersDisabled(vpcLbs, dnatOwnerKeys)
	}
	return c.gcLoadBalancersEnabled(vpcLbs, dnatOwnerKeys)
}

func (c *Controller) gcLoadBalancersDisabled(vpcLbs, dnatOwnerKeys set.Set[string]) error {
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Error(err)
		return err
	}
	for _, cachedVpc := range vpcs {
		vpc := cachedVpc.DeepCopy()
		legacyLBs, protectedLBs, err := c.legacyVpcLoadBalancerAttachmentNames(vpc)
		if err != nil {
			return err
		}
		// Keep names observed after the initial DNAT list as well.
		for _, name := range protectedLBs {
			vpcLbs.Insert(name)
		}
		legacyLBs = slices.DeleteFunc(legacyLBs, vpcLbs.Contains)
		for _, subnetName := range vpc.Status.Subnets {
			subnet, err := c.subnetsLister.Get(subnetName)
			if err != nil {
				if k8serrors.IsNotFound(err) {
					continue
				}
				klog.Error(err)
				return err
			}
			if !isOvnSubnet(subnet) {
				continue
			}
			if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancersWithLegacy(subnetName, ovsdb.MutateOperationDelete, nil, legacyLBs); err != nil {
				klog.Error(err)
				return err
			}
		}

		vpc.Status.TCPLoadBalancer = ""
		vpc.Status.TCPSessionLoadBalancer = ""
		vpc.Status.UDPLoadBalancer = ""
		vpc.Status.UDPSessionLoadBalancer = ""
		vpc.Status.SctpLoadBalancer = ""
		vpc.Status.SctpSessionLoadBalancer = ""
		bytes, err := vpc.Status.Bytes()
		if err != nil {
			klog.Error(err)
			return err
		}
		if _, err = c.config.KubeOvnClient.KubeovnV1().Vpcs().Patch(context.Background(), vpc.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
			klog.Error(err)
			return err
		}
	}

	if err := c.deleteGarbageCollectedLoadBalancers(c.garbageCollectsLoadBalancer(vpcLbs, dnatOwnerKeys)); err != nil {
		klog.Errorf("delete all load balancers: %v", err)
		return err
	}
	if err := c.gcServiceNodePortIngressGuards(nil); err != nil {
		return err
	}
	if err := c.gcServiceTrafficDistributionVariables(nil); err != nil {
		return err
	}
	klog.Infof("finish to gc load balancers")
	return nil
}

func (c *Controller) gcLoadBalancersEnabled(vpcLbs, dnatOwnerKeys set.Set[string]) error {
	svcs, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list svc, %v", err)
		return err
	}
	if err := c.gcServiceNodePortIngressGuards(svcs); err != nil {
		return err
	}
	if err := c.gcServiceTrafficDistributionVariables(svcs); err != nil {
		return err
	}

	for _, svc := range svcs {
		if serviceUsesScopedLB(svc) {
			vpcLbs.UnionWith(set.Of(serviceScopedLBNames(svc)...))
		}
	}

	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc, %v", err)
		return err
	}
	for _, vpc := range vpcs {
		// Retain all configured names independently of the DNAT cache reads
		// made during cleanup. The GC snapshot can predate a DNAT addition.
		regular, session := c.configuredLegacyVpcLoadBalancerNames(vpc)
		for _, loadBalancers := range []map[corev1.Protocol]string{regular, session} {
			for _, name := range loadBalancers {
				if name != "" {
					vpcLbs.Insert(name)
				}
			}
		}
		if err := c.cleanupLegacyVpcLoadBalancers(vpc); err != nil {
			if k8serrors.IsConflict(err) {
				klog.Warningf("preserving newer VPC %s status after legacy load balancer cleanup conflict: %v", vpc.Name, err)
				continue
			}
			return err
		}
	}

	if err := c.deleteGarbageCollectedLoadBalancers(c.garbageCollectsLoadBalancer(vpcLbs, dnatOwnerKeys)); err != nil {
		klog.Errorf("delete load balancers: %v", err)
		return err
	}
	klog.Infof("finish to gc load balancers")
	return nil
}

func (c *Controller) garbageCollectsLoadBalancer(vpcLbs, dnatOwnerKeys set.Set[string]) func(*ovnnb.LoadBalancer) bool {
	return func(lb *ovnnb.LoadBalancer) bool {
		if lb.ExternalIDs["vendor"] != util.CniTypeName {
			return false
		}
		if ownerKey := dnatLoadBalancerExternalIDOwnerKey(lb); ownerKey != "" {
			return !dnatOwnerKeys.Contains(ownerKey)
		}
		return !vpcLbs.Contains(lb.Name)
	}
}

func (c *Controller) deleteGarbageCollectedLoadBalancers(filter func(*ovnnb.LoadBalancer) bool) error {
	lbs, err := c.OVNNbClient.ListLoadBalancers(filter)
	if err != nil {
		return err
	}
	for i := range lbs {
		lb := &lbs[i]
		live, err := c.loadBalancerOwnerPreventsGC(lb)
		if err != nil {
			return err
		}
		if live {
			continue
		}
		if _, err := c.OVNNbClient.DeleteLoadBalancerIfUnchanged(lb); err != nil {
			return err
		}
	}
	return nil
}

// Workers can create an owned row after startup GC lists its informer objects.
func (c *Controller) loadBalancerOwnerPreventsGC(lb *ovnnb.LoadBalancer) (bool, error) {
	ids := lb.ExternalIDs
	name, uid := ids[serviceLBNameExternalID], ids[serviceLBOwnerExternalID]
	if name == "" || uid == "" {
		return false, nil
	}
	kind := ids[serviceLBOwnerKindID]
	if kind != dnatLBOwnerKind && !c.config.EnableOvnLB {
		return false, nil
	}

	ctx := context.Background()
	var owner metav1.Object
	var err error
	switch kind {
	case dnatLBOwnerKind:
		if dnatLoadBalancerExternalIDOwnerKey(lb) == "" {
			return false, nil
		}
		owner, err = c.config.KubeOvnClient.KubeovnV1().OvnDnatRules().Get(ctx, name, metav1.GetOptions{})
	case serviceLBOwnerKind:
		owner, err = c.config.KubeClient.CoreV1().Services(ids[serviceLBNamespaceID]).Get(ctx, name, metav1.GetOptions{})
	case switchLBRuleLBOwnerKind:
		owner, err = c.config.KubeOvnClient.KubeovnV1().SwitchLBRules().Get(ctx, name, metav1.GetOptions{})
	case routerLBRuleLBOwnerKind:
		owner, err = c.config.KubeOvnClient.KubeovnV1().RouterLBRules().Get(ctx, name, metav1.GetOptions{})
	default:
		return false, nil
	}
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get %s %s before garbage collecting load balancer %s: %w", kind, name, lb.Name, err)
	}
	if svc, ok := owner.(*corev1.Service); ok {
		return serviceUsesScopedLB(svc) && serviceOwnsScopedLB(svc, lb), nil
	}
	return string(owner.GetUID()) == uid, nil
}

func (c *Controller) gcAddressSet() error {
	klog.Infof("start to gc address set")
	// Only list address sets that belong to kube-ovn (vendor=kube-ovn)
	// This prevents deleting address sets managed by external systems like OpenStack Neutron
	addressSets, err := c.OVNNbClient.ListAddressSets(map[string]string{"vendor": util.CniTypeName})
	if err != nil {
		klog.Errorf("failed to list address set,%v", err)
		return err
	}

	asList := make([]string, 0)
	u2oAddressSetsByVpc := make(map[string][]string)
	for _, as := range addressSets {
		if as.ExternalIDs[u2oOverlayCIDRsKey] == "true" {
			vpcName := as.ExternalIDs[u2oOverlayCIDRsVpcKey]
			if vpcName == "" {
				continue
			}
			u2oAddressSetsByVpc[vpcName] = append(u2oAddressSetsByVpc[vpcName], as.Name)
			continue
		}

		sg := as.ExternalIDs[sgKey]
		if sg == "" {
			continue
		}
		// if address set not found associated port group, delete it
		if pg, err := c.OVNNbClient.GetPortGroup(ovs.GetSgPortGroupName(sg), true); err == nil && pg == nil {
			klog.Infof("ready to gc address set %s", as.Name)
			asList = append(asList, as.Name)
		}
	}

	for vpcName, names := range u2oAddressSetsByVpc {
		c.vpcKeyMutex.LockKey(vpcName)
		_, err := c.vpcsLister.Get(vpcName)
		if err == nil {
			_ = c.vpcKeyMutex.UnlockKey(vpcName)
			continue
		}
		if !k8serrors.IsNotFound(err) {
			_ = c.vpcKeyMutex.UnlockKey(vpcName)
			return err
		}
		klog.Infof("ready to gc address sets %v for deleted vpc %s", names, vpcName)
		if err := c.OVNNbClient.DeleteAddressSet(names...); err != nil {
			_ = c.vpcKeyMutex.UnlockKey(vpcName)
			return err
		}
		_ = c.vpcKeyMutex.UnlockKey(vpcName)
	}

	if len(asList) == 0 {
		klog.Infof("finish to gc address set")
		return nil
	}

	if err = c.OVNNbClient.DeleteAddressSet(asList...); err != nil {
		klog.Errorf("failed to delete address set %v: %v", asList, err)
		return err
	}

	klog.Infof("finish to gc address set")
	return nil
}

func (c *Controller) gcSecurityGroup() error {
	klog.Infof("start to gc security group residual port groups")
	// get security group
	sgs, err := c.config.KubeOvnClient.KubeovnV1().SecurityGroups().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		klog.Errorf("failed to list security group,%v", err)
		return err
	}
	sgSet := make(set.Set[string], len(sgs.Items))
	for _, sg := range sgs.Items {
		sgSet.Insert(sg.Name)
	}

	// Only list port groups that belong to kube-ovn (vendor=kube-ovn)
	// This prevents deleting port groups managed by external systems like OpenStack Neutron
	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{"vendor": util.CniTypeName})
	if err != nil {
		klog.Errorf("failed to list port group,%v", err)
		return err
	}

	needToDelPgs := make([]string, 0)
	denyAllPg := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	defaultPg := ovs.GetSgPortGroupName(util.DefaultSecurityGroupName)
	for _, pg := range pgs {
		if pg.Name == denyAllPg || pg.Name == defaultPg || pg.ExternalIDs[networkPolicyKey] != "" {
			continue
		}
		sg := pg.ExternalIDs[sgKey]
		if sg == "" {
			continue
		}
		// if port group not exist in security group, delete it
		if !sgSet.Contains(sg) {
			klog.Infof("ready to gc port group %s", pg.Name)
			needToDelPgs = append(needToDelPgs, pg.Name)
		}
	}
	if len(needToDelPgs) == 0 {
		klog.Infof("finish to gc security group residual port groups")
		return nil
	}
	if err = c.OVNNbClient.DeletePortGroup(needToDelPgs...); err != nil {
		klog.Errorf("failed to gc port group list,%v", err)
		return err
	}
	klog.Infof("finish to gc security group residual port groups")
	return nil
}

func (c *Controller) gcNetworkPolicy() error {
	klog.Infof("start to gc network policy")

	npNames := set.Of[string]()
	delPgNames := set.Of[string]()

	if c.config.EnableNP {
		nps, err := c.npsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list network policy, %v", err)
			return err
		}

		for _, np := range nps {
			npNames.Insert(cache.MetaObjectToName(np).String())
			// Keep port groups written by older controllers, which stored the
			// normalized OVN resource name instead of the Kubernetes object name.
			npNames.Insert(fmt.Sprintf("%s/%s", np.Namespace, networkPolicyResourceName(np.Name)))
		}
	}

	// append node port group to npNames to avoid gc node port group
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes, %v", err)
		return err
	}

	for _, node := range nodes {
		npNames.Insert(fmt.Sprintf("%s/%s", "node", node.Name))
	}

	// append overlay subnets port group to npNames to avoid gc distributed subnets port group
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets %v", err)
		return err
	}
	for _, subnet := range subnets {
		if subnet.Spec.Vpc != c.config.ClusterRouter || (subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) || subnet.Name == c.config.NodeSwitch || subnet.Spec.GatewayType != kubeovnv1.GWDistributedType {
			continue
		}

		for _, node := range nodes {
			npNames.Insert(fmt.Sprintf("%s/%s", subnet.Name, node.Name))
		}
	}

	// list all np port groups which externalIDs[np]!=""
	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{networkPolicyKey: ""})
	if err != nil {
		klog.Errorf("list np port group: %v", err)
		return err
	}

	for _, pg := range pgs {
		np := strings.Split(pg.ExternalIDs[networkPolicyKey], "/")
		if len(np) != 2 {
			// not np port group
			continue
		}
		if !npNames.Contains(pg.ExternalIDs[networkPolicyKey]) {
			klog.Infof("gc port group '%s' network policy '%s'", pg.Name, pg.ExternalIDs[networkPolicyKey])
			if c.config.EnableNP {
				c.deleteNpQueue.Add(networkPolicyDeleteRequest{
					key:           pg.ExternalIDs[networkPolicyKey],
					portGroupName: pg.Name,
				})
			} else {
				delPgNames.Insert(pg.Name)
			}
		}
	}
	// gc port group
	// the pgName in the network policy is generated differently from the node/subnet pgName
	// so processes port group gc separately
	// ensure that the port group can be correctly gc
	delNames := slices.Sorted(delPgNames.All())
	if err := c.OVNNbClient.DeletePortGroup(delNames...); err != nil {
		klog.Errorf("failed to gc port group %v: %v", delNames, err)
		return err
	}

	if !c.config.EnableNP {
		if err := c.gcDisabledNetworkPolicyResources(delNames); err != nil {
			return err
		}
	}

	klog.Infof("finish to gc network policy")
	return nil
}

func (c *Controller) gcDisabledNetworkPolicyResources(pgNames []string) error {
	meterPGs := set.Of[string](pgNames...)
	addressSets, err := c.OVNNbClient.ListAddressSets(map[string]string{networkPolicyKey: ""})
	if err != nil {
		klog.Errorf("failed to list network policy address sets: %v", err)
		return err
	}
	for _, as := range addressSets {
		parts := strings.Split(as.ExternalIDs[networkPolicyKey], "/")
		if len(parts) != 3 {
			continue
		}
		meterPGs.Insert(npPortGroupName(parts[0], parts[1]))
	}
	for _, pgName := range slices.Sorted(meterPGs.All()) {
		for _, meterName := range networkPolicyMeterNames(pgName) {
			if err := c.OVNNbClient.DeleteMeter(meterName); err != nil {
				klog.Errorf("failed to gc network policy meter %s: %v", meterName, err)
				return err
			}
		}
	}
	if err := c.OVNNbClient.DeleteAddressSets(map[string]string{networkPolicyKey: ""}); err != nil {
		klog.Errorf("failed to gc network policy address sets: %v", err)
		return err
	}
	return nil
}

func (c *Controller) gcAdminNetworkPolicy() error {
	if c.config.EnableANP {
		return nil
	}

	klog.Infof("start to gc admin network policy")
	for _, key := range []string{adminNetworkPolicyKey, baselineAdminNetworkPolicyKey, clusterNetworkPolicyKey} {
		if err := c.gcPortGroupsAndAddressSetsByExternalID(key); err != nil {
			return err
		}
	}
	klog.Infof("finish to gc admin network policy")
	return nil
}

func (c *Controller) gcDisabledDNSNameResolvers() error {
	if c.config.EnableANP && c.config.EnableDNSNameResolver {
		return nil
	}
	if c.config.EnableANP {
		if err := c.gcPoliciesWithDisabledDNSNameResolver(); err != nil {
			return err
		}
	}

	resolvers, err := c.config.KubeOvnClient.KubeovnV1().DNSNameResolvers().List(
		context.TODO(), metav1.ListOptions{LabelSelector: adminNetworkPolicyKey},
	)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("list disabled admin network policy DNSNameResolvers: %v", err)
		return err
	}

	for i := range resolvers.Items {
		resolver := &resolvers.Items[i]
		if err := c.config.KubeOvnClient.KubeovnV1().DNSNameResolvers().Delete(
			context.TODO(), resolver.Name, metav1.DeleteOptions{},
		); err != nil && !k8serrors.IsNotFound(err) {
			klog.Errorf("delete disabled admin network policy DNSNameResolver %s: %v", resolver.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) gcPoliciesWithDisabledDNSNameResolver() error {
	activePortGroupIDs := map[string]set.Set[string]{
		adminNetworkPolicyKey:   {},
		clusterNetworkPolicyKey: {},
	}
	activeAddressSetIDs := map[string]set.Set[string]{
		adminNetworkPolicyKey:   {},
		clusterNetworkPolicyKey: {},
	}

	anps, err := c.anpsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list admin network policies for disabled DNS resolver: %w", err)
	}
	for _, anp := range anps {
		anpName := getAnpName(anp.Name)
		activePortGroupIDs[adminNetworkPolicyKey][anpName] = struct{}{}
		activeAddressSetIDs[adminNetworkPolicyKey][anpName] = struct{}{}
		if hasAnpDomainNames(anp) {
			if err := c.gcPolicyOVNResources(adminNetworkPolicyKey, anpName, anpName); err != nil {
				return err
			}
		}
	}

	cnps, err := c.cnpsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list cluster network policies for disabled DNS resolver: %w", err)
	}
	for _, cnp := range cnps {
		cnpName := getCnpName(cnp.Name)
		activePortGroupIDs[clusterNetworkPolicyKey][getCnpPortGroupName(cnp)] = struct{}{}
		activeAddressSetIDs[clusterNetworkPolicyKey][cnpName] = struct{}{}
		if hasCnpDomainNames(cnp) {
			if err := c.gcPolicyOVNResources(clusterNetworkPolicyKey, cnpName, getCnpPortGroupName(cnp)); err != nil {
				return err
			}
		}
	}

	for _, externalIDKey := range []string{adminNetworkPolicyKey, clusterNetworkPolicyKey} {
		if err := c.gcOrphanedPolicyOVNResources(
			externalIDKey,
			activePortGroupIDs[externalIDKey],
			activeAddressSetIDs[externalIDKey],
		); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) gcOrphanedPolicyOVNResources(
	externalIDKey string,
	activePortGroupIDs, activeAddressSetIDs set.Set[string],
) error {
	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{externalIDKey: ""})
	if err != nil {
		return fmt.Errorf("list orphaned port groups for %s: %w", externalIDKey, err)
	}
	for _, pg := range pgs {
		if _, ok := activePortGroupIDs[pg.ExternalIDs[externalIDKey]]; ok {
			continue
		}
		if err := c.OVNNbClient.DeletePortGroup(pg.Name); err != nil {
			return fmt.Errorf("delete orphaned port group %s for %s: %w", pg.Name, externalIDKey, err)
		}
	}

	addressSets, err := c.OVNNbClient.ListAddressSets(map[string]string{externalIDKey: ""})
	if err != nil {
		return fmt.Errorf("list orphaned address sets for %s: %w", externalIDKey, err)
	}
	addressSetExternalIDs := set.Set[string]{}
	for _, addressSet := range addressSets {
		policyID, direction, ok := strings.Cut(addressSet.ExternalIDs[externalIDKey], "/")
		if !ok || (direction != "ingress" && direction != "egress") {
			continue
		}
		if _, ok := activeAddressSetIDs[policyID]; ok {
			continue
		}
		addressSetExternalIDs[addressSet.ExternalIDs[externalIDKey]] = struct{}{}
	}
	for externalID := range addressSetExternalIDs {
		if err := c.OVNNbClient.DeleteAddressSets(map[string]string{externalIDKey: externalID}); err != nil {
			return fmt.Errorf("delete orphaned address sets for %s %s: %w", externalIDKey, externalID, err)
		}
	}
	return nil
}

func (c *Controller) gcPolicyOVNResources(externalIDKey, policyName, portGroupID string) error {
	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{externalIDKey: portGroupID})
	if err != nil {
		return fmt.Errorf("list port groups for %s %s: %w", externalIDKey, policyName, err)
	}
	for _, pg := range pgs {
		if err := c.OVNNbClient.DeletePortGroup(pg.Name); err != nil {
			return fmt.Errorf("delete port group %s for %s %s: %w", pg.Name, externalIDKey, policyName, err)
		}
	}
	for _, direction := range []string{"ingress", "egress"} {
		externalIDs := map[string]string{externalIDKey: policyName + "/" + direction}
		if err := c.OVNNbClient.DeleteAddressSets(externalIDs); err != nil {
			return fmt.Errorf("delete %s address sets for %s %s: %w", direction, externalIDKey, policyName, err)
		}
	}
	return nil
}

func (c *Controller) gcPortGroupsAndAddressSetsByExternalID(externalIDKey string) error {
	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{externalIDKey: ""})
	if err != nil {
		klog.Errorf("list port groups with external id %s: %v", externalIDKey, err)
		return err
	}
	pgNames := make([]string, 0, len(pgs))
	for _, pg := range pgs {
		klog.Infof("gc port group %s with external id %s=%s", pg.Name, externalIDKey, pg.ExternalIDs[externalIDKey])
		pgNames = append(pgNames, pg.Name)
	}
	if err := c.OVNNbClient.DeletePortGroup(pgNames...); err != nil {
		klog.Errorf("failed to gc port groups %v: %v", pgNames, err)
		return err
	}
	if err := c.OVNNbClient.DeleteAddressSets(map[string]string{externalIDKey: ""}); err != nil {
		klog.Errorf("failed to gc address sets with external id %s: %v", externalIDKey, err)
		return err
	}
	return nil
}

func (c *Controller) gcRoutePolicy() error {
	klog.Infof("start to gc route policy")

	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(c.config.ClusterRouter, util.NorthGatewayRoutePolicyPriority, nil, true)
	if err != nil {
		klog.Errorf("failed to list route policy, %v", err)
		return err
	}

	pods, err := c.podsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list pods, %v", err)
		return err
	}
	podIPs := make(set.Set[string])
	for _, pod := range pods {
		if pod.Annotations != nil && pod.Annotations[util.NorthGatewayAnnotation] != "" {
			for ip := range strings.SplitSeq(pod.Annotations[util.IPAddressAnnotation], ",") {
				podIPs[ip] = struct{}{}
			}
		}
	}

	for _, policy := range policies {
		parts := strings.Split(policy.Match, "==")
		if len(parts) != 2 {
			continue
		}
		srcIP := strings.TrimSpace(parts[1])
		if _, ok := podIPs[srcIP]; !ok {
			klog.Infof("gc route policy %s", policy.Match)
			if err := c.OVNNbClient.DeleteLogicalRouterPolicy(c.config.ClusterRouter, policy.Priority, policy.Match); err != nil {
				klog.Errorf("failed to delete route policy %s: %v", policy.Match, err)
				return err
			}
		}
	}

	klog.Infof("finish to gc route policy")
	return nil
}

func (c *Controller) gcStaticRoute() error {
	klog.Infof("start to gc static routes")
	routes, err := c.OVNNbClient.ListLogicalRouterStaticRoutes(c.config.ClusterRouter, nil, nil, "", nil)
	if err != nil {
		klog.Errorf("failed to list static route %v", err)
		return err
	}
	defaultVpc, err := c.vpcsLister.Get(c.config.ClusterRouter)
	if err != nil {
		klog.Errorf("failed to get default vpc, %v", err)
		return err
	}
	var keepStaticRoute bool
	for _, route := range routes {
		keepStaticRoute = false
		for _, item := range defaultVpc.Spec.StaticRoutes {
			if route.IPPrefix == item.CIDR && route.Nexthop == item.NextHopIP && route.RouteTable == item.RouteTable {
				keepStaticRoute = true
				break
			}
		}
		if keepStaticRoute {
			continue
		}
		if route.IPPrefix != "0.0.0.0/0" && route.IPPrefix != "::/0" && c.ipam.ContainAddress(route.IPPrefix) {
			exist, err := c.OVNNbClient.NatExists(c.config.ClusterRouter, "", "", route.IPPrefix)
			if err != nil {
				klog.Errorf("failed to get NatRule by LogicalIP %s, %v", route.IPPrefix, err)
				continue
			}
			if exist {
				continue
			}
			// policy is optional in the OVN schema; an unset value defaults to dst-ip
			policy := ovnnb.LogicalRouterStaticRoutePolicyDstIP
			if route.Policy != nil {
				policy = *route.Policy
			}
			klog.Infof("gc static route %s %v %s %s", route.RouteTable, policy, route.IPPrefix, route.Nexthop)
			if err = c.deleteStaticRouteFromVpc(
				c.config.ClusterRouter,
				route.RouteTable,
				route.IPPrefix,
				route.Nexthop,
				reversePolicy(policy),
			); err != nil {
				klog.Errorf("failed to delete stale route %s %v %s %s: %v", route.RouteTable, policy, route.IPPrefix, route.Nexthop, err)
			}
		}
	}
	klog.Infof("finish to gc static routes")
	return nil
}

// gcChassisCandidates applies the --enable-external-vpc vendor filter and
// returns the chassis/hostname pairs gcChassis's caller should consider for
// deletion. An untagged chassis is normally treated as externally managed
// (e.g. a non-k8s KVM hypervisor bridged into this OVN deployment) and never
// a candidate - except when its hostname matches a *current* k8s Node that
// has not already claimed a different chassis via its ChassisAnnotation. In
// that narrow case it's treated as a kube-ovn chassis that predates vendor
// tagging (an upgrade) or raced initNodeChassis/UpdateChassisTag, and is
// self-healed (tagged) and included like any other kube-ovn chassis instead
// of being permanently excluded from GC.
//
// A hostname match is not, by itself, proof of ownership: a genuinely
// external OVN host can coincidentally share a Node's hostname. Once a Node
// has an authoritative claim - its ChassisAnnotation names a chassis that
// exists with a matching hostname - any other untagged chassis sharing that
// hostname is left completely untouched (no tag, no deletion) rather than
// assumed to be a stale kube-ovn duplicate.
func (c *Controller) gcChassisCandidates(chassises []ovnsb.Chassis, nodes []*corev1.Node) (map[string]string, error) {
	nodeNames := make(set.Set[string], len(nodes))
	for _, node := range nodes {
		nodeNames[node.Name] = struct{}{}
	}
	chassisByName := make(map[string]ovnsb.Chassis, len(chassises))
	for _, chassis := range chassises {
		chassisByName[chassis.Name] = chassis
	}
	// claimedChassis maps a live node's name to the chassis name its
	// ChassisAnnotation authoritatively claims - computed from the raw
	// chassis list so a chassis self-healed below can never retroactively
	// count as claiming its own node's slot.
	claimedChassis := make(map[string]string, len(nodes))
	for _, node := range nodes {
		chassisName := node.Annotations[util.ChassisAnnotation]
		if chassisName == "" {
			continue
		}
		if chassis, ok := chassisByName[chassisName]; ok && chassis.Hostname == node.Name {
			claimedChassis[node.Name] = chassisName
		}
	}

	chassisNodes := make(map[string]string, len(chassises))
	for _, chassis := range chassises {
		if c.config.EnableExternalVpc && (chassis.ExternalIDs == nil || chassis.ExternalIDs["vendor"] != util.CniTypeName) {
			if _, isLiveNode := nodeNames[chassis.Hostname]; !isLiveNode {
				continue
			}
			if claimed, ok := claimedChassis[chassis.Hostname]; ok && claimed != chassis.Name {
				klog.Infof("chassis %s shares hostname %s with a node that already claims a different chassis, leaving it untouched", chassis.Name, chassis.Hostname)
				continue
			}
			klog.Infof("chassis %s matches live node %s but is missing the vendor tag, tagging it", chassis.Name, chassis.Hostname)
			if err := c.OVNSbClient.UpdateChassisTag(chassis.Name, chassis.Hostname); err != nil {
				klog.Errorf("failed to tag chassis %s for node %s: %v", chassis.Name, chassis.Hostname, err)
				return nil, err
			}
		}
		chassisNodes[chassis.Name] = chassis.Hostname
	}
	return chassisNodes, nil
}

func (c *Controller) gcChassis() error {
	if c.config.GCInterval == 0 {
		// Same contract as gc(): GCInterval=0 disables GC entirely. Checked
		// here, not at each call site, so the periodic ticker, the reactive
		// call from UpdateChassisTag, and initNodeChassis's startup flush all
		// honor it without having to remember to guard it themselves.
		klog.Infof("skip gc chassis: gc is disabled")
		return nil
	}
	if !c.nodeChassisInitialized.Load() {
		// The periodic GC ticker starts (and fires once immediately) before
		// initResourceOnce's initNodeChassis pass has tagged every live
		// node's chassis and before kube-ovn-cni may have even patched a
		// just-ready node's ChassisAnnotation. Running the full sweep this
		// early can treat a live node's not-yet-recognized chassis as an
		// orphan and delete it. Skip this tick; the next one (GCInterval
		// later) runs well after initNodeChassis has completed.
		klog.Infof("skip gc chassis: node chassis not initialized yet")
		return nil
	}
	// gcChassis now runs from both the periodic GC ticker and the reactive
	// UpdateChassisTag path; serialize them so they don't race on
	// ListChassis/DeleteChassis.
	c.gcChassisMu.Lock()
	defer c.gcChassisMu.Unlock()

	klog.Infof("start to gc chassis")
	chassises, err := c.OVNSbClient.ListChassis()
	if err != nil {
		klog.Errorf("failed to get all chassis, %v", err)
		return err
	}
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes, %v", err)
		return err
	}
	chassisNodes, err := c.gcChassisCandidates(*chassises, nodes)
	if err != nil {
		return err
	}
	liveNodeNames := make(set.Set[string], len(nodes))
	// claimedNodes holds live nodes whose ChassisAnnotation already resolves
	// to an existing chassis with a matching hostname.
	claimedNodes := make(set.Set[string], len(nodes))
	for _, node := range nodes {
		liveNodeNames[node.Name] = struct{}{}
		chassisName := node.Annotations[util.ChassisAnnotation]
		if chassisName == "" {
			// kube-ovn-cni not ready to set chassis annotation
			continue
		}
		if hostname, exist := chassisNodes[chassisName]; exist {
			if hostname == node.Name {
				// node is alive, matched chassis should be alive
				delete(chassisNodes, chassisName)
				claimedNodes[node.Name] = struct{}{}
				continue
			}
			// maybe node name changed, delete chassis
			klog.Infof("gc node %s chassis %s", node.Name, chassisName)
			if err := c.OVNSbClient.DeleteChassis(chassisName); err != nil {
				klog.Errorf("failed to delete node %s chassis %s %v", node.Name, chassisName, err)
				return err
			}
		}
	}

	for chassisName, hostname := range chassisNodes {
		_, isLiveNode := liveNodeNames[hostname]
		_, isClaimed := claimedNodes[hostname]
		if isLiveNode && !isClaimed {
			// This chassis's hostname is a current k8s Node that has not yet
			// claimed any chassis - the node is either not yet annotated or
			// still carries a stale annotation pointing elsewhere. Deleting
			// here could remove a live node's own chassis mid-convergence
			// (an upgrade/migration race), so defer instead; it's picked up
			// on a later tick once the annotation catches up.
			//
			// Once the node has claimed a different chassis, any other
			// chassis reaching this point still shares its hostname - but
			// gcChassisCandidates only lets that survive here if it already
			// carried the kube-ovn vendor tag (an untagged one is left
			// completely untouched once a claim exists, since a hostname
			// match alone can't prove it's kube-ovn's - an external OVN host
			// can coincidentally share a Node's hostname). A confirmed
			// kube-ovn chassis no longer claimed by its node is a stale
			// duplicate (ErrOneNodeMultiChassis) and falls through to
			// deletion below.
			klog.Infof("defer gc of chassis %s: hostname %s matches a live node pending chassis annotation convergence", chassisName, hostname)
			continue
		}
		klog.Infof("gc node %s chassis %s", hostname, chassisName)
		if err := c.OVNSbClient.DeleteChassis(chassisName); err != nil {
			klog.Errorf("failed to delete node %s chassis %s %v", hostname, chassisName, err)
			return err
		}
	}

	klog.Infof("finish to gc chassis")
	return nil
}

func (c *Controller) isOVNProvided(providerName string, pod *corev1.Pod) (bool, error) {
	if ls, ok := pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, providerName)]; ok {
		subnet, err := c.subnetsLister.Get(ls)
		if err != nil {
			klog.Errorf("parse annotation logical switch %s error %v", ls, err)
			return false, err
		}
		if !isOvnSubnet(subnet) {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

func (c *Controller) getVMLsps() ([]string, error) {
	var vmLsps []string

	if !c.config.EnableKeepVMIP {
		return vmLsps, nil
	}

	// A single cluster-wide list avoids a per-namespace apiserver round-trip every GC cycle.
	// On clusters without the KubeVirt CRD the request returns NotFound, which is treated as
	// "no VMs" rather than an error. Any other failure is returned so the caller can skip the
	// GC cycle instead of deleting live VM LSPs based on an incomplete keep-set.
	vms, err := c.config.KubevirtClient.VirtualMachine(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return vmLsps, nil
		}
		return nil, fmt.Errorf("failed to list vms: %w", err)
	}

	for _, vm := range vms.Items {
		defaultMultus := false
		for _, network := range vm.Spec.Template.Spec.Networks {
			if network.Multus != nil && network.Multus.Default {
				defaultMultus = true
				break
			}
		}
		// In non-primary CNI mode the VM's default network belongs to the primary CNI, so
		// Kube-OVN never creates a port for the default provider.
		if !defaultMultus && !c.config.EnableNonPrimaryCNI {
			vmLsp := ovs.PodNameToPortName(vm.Name, vm.Namespace, util.OvnProvider)
			vmLsps = append(vmLsps, vmLsp)
		}

		nadAnnotation := vm.Spec.Template.ObjectMeta.Annotations[nadv1.NetworkAttachmentAnnot]
		if nadAnnotation != "" {
			attachNets, err := nadutils.ParseNetworkAnnotation(nadAnnotation, vm.Namespace)
			if err != nil {
				klog.Errorf("failed to get attachment subnet of vm %s, %v", vm.Name, err)
				continue
			}
			for _, multiNet := range attachNets {
				provider := fmt.Sprintf("%s.%s.%s", multiNet.Name, multiNet.Namespace, util.OvnProvider)
				vmLsp := ovs.PodNameToPortName(vm.Name, vm.Namespace, provider)
				vmLsps = append(vmLsps, vmLsp)
			}
		}

		for _, network := range vm.Spec.Template.Spec.Networks {
			if network.Multus != nil && network.Multus.NetworkName != "" {
				items := strings.Split(network.Multus.NetworkName, "/")
				if len(items) != 2 {
					items = []string{vm.GetNamespace(), items[0]}
				}
				provider := fmt.Sprintf("%s.%s.%s", items[1], items[0], util.OvnProvider)
				vmLsp := ovs.PodNameToPortName(vm.Name, vm.Namespace, provider)
				vmLsps = append(vmLsps, vmLsp)
			}
		}
	}

	return vmLsps, nil
}

func (c *Controller) gcLbSvcPods() error {
	klog.Infof("start to gc lb svc pods")
	nss, err := c.namespacesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list namespaces, %v", err)
		return err
	}

	for _, ns := range nss {
		dps, err := c.config.KubeClient.AppsV1().Deployments(ns.Name).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to list lb svc deployment in namespace %s, %v", ns.Name, err)
			}
			continue
		}

		for _, dp := range dps.Items {
			if !strings.HasPrefix(dp.Name, "lb-svc-") {
				continue
			}
			if _, ok := dp.Spec.Template.Labels["service"]; !ok {
				continue
			}

			svcName := strings.TrimPrefix(dp.Name, "lb-svc-")
			_, err := c.servicesLister.Services(ns.Name).Get(svcName)
			if err != nil && k8serrors.IsNotFound(err) {
				klog.Infof("gc lb svc deployment %s in ns %s", dp.Name, ns.Name)
				if err := c.config.KubeClient.AppsV1().Deployments(ns.Name).Delete(context.Background(), dp.Name, metav1.DeleteOptions{}); err != nil {
					if !k8serrors.IsNotFound(err) {
						klog.Errorf("failed to delete lb svc deployment in namespace %s, %v", ns.Name, err)
					}
				}
			}
		}
	}
	klog.Infof("finish to gc lb svc pods")
	return nil
}

func (c *Controller) gcVPCDNS() error {
	klog.Infof("start to gc vpc dns")
	vds, err := c.vpcDNSLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vpc-dns, %v", err)
		return err
	}

	labelSelector := labels.Set{util.VpcDNSNameLabel: "true"}.AsSelector()
	deps, err := c.config.KubeClient.AppsV1().Deployments(c.config.PodNamespace).List(context.Background(), metav1.ListOptions{
		LabelSelector: labelSelector.String(),
	})
	if err != nil {
		klog.Errorf("failed to list vpc-dns deployment, %s", err)
		return err
	}
	expectedVpcDNS := vds
	if !c.config.EnableOvnLB {
		// The CRs are retained so the feature can be re-enabled, but their
		// generated resources must not survive while the feature is disabled.
		expectedVpcDNS = nil
	}

	for _, dep := range deps.Items {
		canFind := false
		for _, vd := range expectedVpcDNS {
			name := genVpcDNSDpName(vd.Name)
			if dep.Name == name {
				canFind = true
				break
			}
		}
		if !canFind {
			err := c.config.KubeClient.AppsV1().Deployments(c.config.PodNamespace).Delete(context.Background(),
				dep.Name, metav1.DeleteOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to delete vpc-dns deployment, %s", err)
				return err
			}
		}
	}

	slrs, err := c.switchLBRuleLister.List(labelSelector)
	if err != nil {
		klog.Errorf("failed to list vpc-dns SwitchLBRules, %s", err)
		return err
	}

	for _, slr := range slrs {
		canFind := false
		for _, vd := range expectedVpcDNS {
			name := genVpcDNSDpName(vd.Name)
			if slr.Name == name {
				canFind = true
				break
			}
		}
		if !canFind {
			err := c.config.KubeOvnClient.KubeovnV1().SwitchLBRules().Delete(context.Background(),
				slr.Name, metav1.DeleteOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to delete vpc-dns SwitchLBRule, %s", err)
				return err
			}
		}
	}
	klog.Infof("finish to gc vpc dns")
	return nil
}

func (c *Controller) gcRouterLBRules() error {
	klog.Infof("start to gc router lb rules")

	rlrs, err := c.routerLBRuleLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list RouterLBRules: %v", err)
		return err
	}

	expectedSvcs := make(set.Set[string], len(rlrs))
	if c.config.EnableOvnLB {
		for _, rlr := range rlrs {
			namespace := rlr.Spec.Namespace
			if namespace == "" {
				namespace = metav1.NamespaceDefault
			}
			expectedSvcs[namespace+"/"+generateRlrSvcName(rlr.Name)] = struct{}{}
		}
	}

	svcs, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list services for RouterLBRule gc: %v", err)
		return err
	}

	for _, svc := range svcs {
		if svc.Annotations[util.RouterLBRuleVipsAnnotation] == "" {
			continue
		}
		if _, ok := expectedSvcs[svc.Namespace+"/"+svc.Name]; ok {
			continue
		}

		klog.Infof("gc: cleaning up orphaned RouterLBRule service %s/%s", svc.Namespace, svc.Name)
		ports := make([]int32, 0, len(svc.Spec.Ports))
		for _, p := range svc.Spec.Ports {
			ports = append(ports, p.Port)
		}
		info := &RouterLBRuleInfo{
			Name:      strings.TrimPrefix(svc.Name, "rlr-"),
			Namespace: svc.Namespace,
			Ports:     ports,
		}
		if err = c.handleDelRouterLBRule(info); err != nil {
			klog.Errorf("gc: failed to cleanup orphaned RouterLBRule service %s/%s: %v", svc.Namespace, svc.Name, err)
			return err
		}
	}

	klog.Infof("finish to gc router lb rules")
	return nil
}

func logicalRouterPortFilter(exceptPeerPorts set.Set[string]) func(lrp *ovnnb.LogicalRouterPort) bool {
	return func(lrp *ovnnb.LogicalRouterPort) bool {
		// Only delete logical router ports that belong to kube-ovn (vendor=kube-ovn)
		// This prevents deleting LRPs managed by external systems like OpenStack Neutron
		if lrp.ExternalIDs["vendor"] != util.CniTypeName {
			return false
		}

		if exceptPeerPorts.Contains(lrp.Name) {
			return false // ignore except lrp
		}

		return lrp.Peer != nil && len(*lrp.Peer) != 0
	}
}
