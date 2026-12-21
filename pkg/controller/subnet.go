package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueAddSubnet(obj any) {
	c.invalidatePolicySelectorCache()
	key := cache.MetaObjectToName(obj.(*kubeovnv1.Subnet)).String()
	klog.V(3).Infof("enqueue add subnet %s", key)
	if controllerRuntimeSubnetWriterEnabled(c.config) {
		return
	}
	c.enqueueSubnetReconcile(key)
}

func (c *Controller) enqueueDeleteSubnet(obj any) {
	c.invalidatePolicySelectorCache()
	var subnet *kubeovnv1.Subnet
	switch t := obj.(type) {
	case *kubeovnv1.Subnet:
		subnet = t
	case cache.DeletedFinalStateUnknown:
		s, ok := t.Obj.(*kubeovnv1.Subnet)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		subnet = s
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	if controllerRuntimeSubnetWriterEnabled(c.config) {
		klog.V(3).Infof("skip legacy delete queue for subnet %s in runtime writer mode", subnet.Name)
		if c.subnetRuntimeEvents != nil {
			c.subnetRuntimeEvents.publishDelete(subnet)
		}
		return
	}
	klog.V(3).Infof("enqueue delete subnet %s", subnet.Name)
	c.deleteSubnetQueue.Add(subnet)
}

func readyToRemoveFinalizer(subnet *kubeovnv1.Subnet) bool {
	if subnet.DeletionTimestamp.IsZero() {
		return false
	}

	if subnet.Status.V4UsingIPs.EqualInt64(0) && subnet.Status.V6UsingIPs.EqualInt64(0) {
		return true
	}

	usingIPs := subnet.Status.V4UsingIPs.Add(subnet.Status.V6UsingIPs)

	if subnet.Status.U2OInterconnectionIP != "" {
		return usingIPs.EqualInt64(int64(len(strings.Split(subnet.Status.U2OInterconnectionIP, ","))))
	}

	return false
}

func u2oOverlayOnlyRoutingEnabled(subnet *kubeovnv1.Subnet) bool {
	return subnet != nil && subnet.Spec.U2OFeatures.OverlayOnlyRouting
}

func (c *Controller) enqueueUpdateSubnet(oldObj, newObj any) {
	oldSubnet := oldObj.(*kubeovnv1.Subnet)
	newSubnet := newObj.(*kubeovnv1.Subnet)
	key := cache.MetaObjectToName(newSubnet).String()

	if oldSubnet.DeletionTimestamp.IsZero() && !newSubnet.DeletionTimestamp.IsZero() {
		klog.Infof("enqueue update subnet %s triggered by deletion timestamp", key)
		if !controllerRuntimeSubnetWriterEnabled(c.config) {
			c.enqueueSubnetReconcile(key)
		}
		return
	}

	if readyToRemoveFinalizer(newSubnet) {
		klog.Infof("enqueue update subnet %s triggered by ready to remove finalizer", key)
		// A status-only usage update does not satisfy the runtime controller's
		// generation/finalizer predicate. Preserve this explicit fanout, while
		// letting native runtime watches handle updates that already change the
		// generation, deletion timestamp, or finalizers.
		statusOnly := oldSubnet.Generation == newSubnet.Generation &&
			oldSubnet.DeletionTimestamp.IsZero() == newSubnet.DeletionTimestamp.IsZero() &&
			slices.Equal(oldSubnet.Finalizers, newSubnet.Finalizers)
		if !controllerRuntimeSubnetWriterEnabled(c.config) || statusOnly {
			c.enqueueSubnetReconcile(key)
		}
		return
	}

	if !reflect.DeepEqual(oldSubnet.Spec, newSubnet.Spec) {
		c.invalidatePolicySelectorCache()
		klog.V(3).Infof("enqueue update subnet %s", key)

		if oldSubnet.Spec.U2OInterconnection != newSubnet.Spec.U2OInterconnection {
			klog.Infof("enqueue update vpc %s to update always-lear-from-arp option triggered by u2o interconnection change of subnet %s", newSubnet.Spec.Vpc, key)
			c.addOrUpdateVpcQueue.Add(newSubnet.Spec.Vpc)
		}

		if oldSubnet.Spec.GatewayType != newSubnet.Spec.GatewayType {
			c.recordResourceEvent(newSubnet, v1.EventTypeNormal, "SubnetGatewayTypeChanged",
				fmt.Sprintf("subnet gateway type changes from %q to %q", oldSubnet.Spec.GatewayType, newSubnet.Spec.GatewayType))
		}

		if oldSubnet.Spec.GatewayNode != newSubnet.Spec.GatewayNode {
			c.recordResourceEvent(newSubnet, v1.EventTypeNormal, "SubnetGatewayNodeChanged",
				fmt.Sprintf("gateway node changes from %q to %q", oldSubnet.Spec.GatewayNode, newSubnet.Spec.GatewayNode))
		}

		if !controllerRuntimeSubnetWriterEnabled(c.config) {
			c.enqueueSubnetReconcile(key)
		}
	}
}

func (c *Controller) formatSubnet(subnet *kubeovnv1.Subnet) (*kubeovnv1.Subnet, error) {
	return c.formatSubnetWithContext(context.Background(), subnet)
}

func (c *Controller) formatSubnetWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) (*kubeovnv1.Subnet, error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return nil, err
	}
	newSubnet := subnet.DeepCopy()
	if err := formatAddress(newSubnet); err != nil {
		klog.Error(err)
		return nil, err
	}

	if newSubnet.Spec.Provider == "" {
		newSubnet.Spec.Provider = util.OvnProvider
	}

	if newSubnet.Spec.Vpc == "" {
		if isOvnSubnet(newSubnet) {
			newSubnet.Spec.Vpc = c.config.ClusterRouter
		}
	}

	if newSubnet.Spec.Vpc == c.config.ClusterRouter && newSubnet.Name != c.config.NodeSwitch {
		// Some format only needed in the default VPC
		if newSubnet.Spec.GatewayType == "" {
			newSubnet.Spec.GatewayType = kubeovnv1.GWDistributedType
		}
		if newSubnet.Spec.Default && newSubnet.Name != c.config.DefaultLogicalSwitch {
			newSubnet.Spec.Default = false
		}
	}

	if newSubnet.Spec.EnableLb == nil && newSubnet.Name != c.config.NodeSwitch {
		newSubnet.Spec.EnableLb = &c.config.EnableOvnLB
	}
	// set join subnet Spec.EnableLb to nil
	if newSubnet.Spec.EnableLb != nil && newSubnet.Name == c.config.NodeSwitch {
		newSubnet.Spec.EnableLb = nil
	}

	if newSubnet.Spec.U2OInterconnectionIP != "" && !newSubnet.Spec.U2OInterconnection {
		newSubnet.Spec.U2OInterconnectionIP = ""
	}

	if newSubnet.Spec.Vlan == "" && newSubnet.Spec.U2OInterconnection {
		newSubnet.Spec.U2OInterconnection = false
	}

	changed := !reflect.DeepEqual(subnet, newSubnet)
	klog.Infof("format subnet %v, changed %v", subnet.Name, changed)
	if changed {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return nil, err
		}
		ret, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Update(ctx, newSubnet, metav1.UpdateOptions{})
		if err != nil {
			klog.Errorf("failed to update subnet %s, %v", subnet.Name, err)
			return nil, err
		}
		return ret, nil
	}
	return subnet, nil
}

// errVlanNotReady is returned when the vlan has not been fully processed by
// the vlan handler yet. The caller should requeue silently without patching
// the subnet status as failed.
var errVlanNotReady = errors.New("vlan not ready")

func (c *Controller) validateSubnetVlan(subnet *kubeovnv1.Subnet) error {
	if subnet.Spec.Vlan == "" {
		return nil
	}

	vlan, err := c.vlansLister.Get(subnet.Spec.Vlan)
	if err != nil {
		err = fmt.Errorf("failed to get vlan %s: %w", subnet.Spec.Vlan, err)
		klog.Error(err)
		return err
	}

	if vlan.Status.Conflict {
		err = fmt.Errorf("subnet %s has invalid conflict vlan %s", subnet.Name, vlan.Name)
		klog.Error(err)
		return err
	}

	// Ensure the vlan has been fully processed by the vlan handler before
	// allowing the subnet to proceed. A newly created vlan has Conflict=false
	// (zero value) which is indistinguishable from a processed non-conflicting
	// vlan. Use pn.Status.Vlans as a "vlan ready" signal — only set after
	// the vlan handler completes successfully (including conflict check).
	// This prevents a race where the subnet allocates IPAM before the vlan's
	// conflict status is determined.
	if vlan.Spec.Provider == "" {
		return fmt.Errorf("vlan %s provider not yet set, deferring subnet %s: %w", vlan.Name, subnet.Name, errVlanNotReady)
	}
	pn, err := c.providerNetworksLister.Get(vlan.Spec.Provider)
	if err != nil {
		return fmt.Errorf("vlan %s not yet ready (provider network %s not found): %w", vlan.Name, vlan.Spec.Provider, errVlanNotReady)
	}
	if !slices.Contains(pn.Status.Vlans, vlan.Name) {
		return fmt.Errorf("vlan %s not yet processed by vlan handler, deferring subnet %s: %w", vlan.Name, subnet.Name, errVlanNotReady)
	}

	return nil
}

func formatAddress(subnet *kubeovnv1.Subnet) error {
	// Underlay subnets without a CIDR (BYO-DHCP / external DHCP) have no address
	// to normalize - skip CIDR/gateway/excludeIPs formatting which would fail on
	// an empty CIDRBlock.
	if subnet.Spec.CIDRBlock != "" {
		if err := formatCIDR(subnet); err != nil {
			klog.Error(err)
			return err
		}

		if err := formatGateway(subnet); err != nil {
			klog.Error(err)
			return err
		}

		formatExcludeIPs(subnet)
	}

	if subnet.Spec.Vlan != "" && subnet.Spec.CIDRBlock == "" {
		// Underlay subnet without a CIDR (BYO-DHCP / external DHCP): it allocates only
		// a MAC address per pod NIC, so it gets its own protocol.
		subnet.Spec.Protocol = kubeovnv1.ProtocolMac
	} else {
		subnet.Spec.Protocol = util.CheckProtocol(subnet.Spec.CIDRBlock)
	}

	return nil
}

func formatCIDR(subnet *kubeovnv1.Subnet) error {
	var cidrBlocks []string

	for cidr := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		_, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			klog.Error(err)
			return fmt.Errorf("subnet %s cidr %s is invalid", subnet.Name, cidr)
		}
		cidrBlocks = append(cidrBlocks, ipNet.String())
	}
	subnet.Spec.CIDRBlock = strings.Join(cidrBlocks, ",")
	return nil
}

func formatGateway(subnet *kubeovnv1.Subnet) error {
	var (
		gw  string
		err error
	)

	switch {
	case subnet.Spec.Gateway == "":
		gw, err = util.GetGwByCidr(subnet.Spec.CIDRBlock)
	case subnet.Spec.Protocol == kubeovnv1.ProtocolDual && util.CheckProtocol(subnet.Spec.Gateway) != util.CheckProtocol(subnet.Spec.CIDRBlock):
		gw, err = util.AppendGwByCidr(subnet.Spec.Gateway, subnet.Spec.CIDRBlock)
	default:
		gw = subnet.Spec.Gateway
	}
	if err != nil {
		klog.Error(err)
		return err
	}
	subnet.Spec.Gateway = gw

	return nil
}

func formatExcludeIPs(subnet *kubeovnv1.Subnet) {
	var excludeIPs []string
	excludeIPs = append(excludeIPs, strings.Split(subnet.Spec.Gateway, ",")...)
	sort.Strings(excludeIPs)
	if len(subnet.Spec.ExcludeIps) == 0 {
		subnet.Spec.ExcludeIps = excludeIPs
	} else {
		formatExcludeIPRanges(subnet)
		for _, gw := range excludeIPs {
			gwExists := false
			for _, excludeIP := range subnet.Spec.ExcludeIps {
				if util.ContainsIPs(excludeIP, gw) {
					gwExists = true
					break
				}
			}
			if !gwExists {
				subnet.Spec.ExcludeIps = append(subnet.Spec.ExcludeIps, gw)
				sort.Strings(subnet.Spec.ExcludeIps)
			}
		}
	}
}

func (c *Controller) syncSubnetFinalizer(cl client.Client) error {
	// migrate deprecated finalizer to new finalizer
	subnets := &kubeovnv1.SubnetList{}
	return migrateFinalizers(cl, subnets, func(i int) (client.Object, client.Object) {
		if i < 0 || i >= len(subnets.Items) {
			return nil, nil
		}
		return subnets.Items[i].DeepCopy(), subnets.Items[i].DeepCopy()
	})
}

func (c *Controller) deleteSubnetHealthCheckVip(subnet *kubeovnv1.Subnet) error {
	return c.deleteSubnetHealthCheckVipWithContext(context.Background(), subnet)
}

func (c *Controller) deleteSubnetHealthCheckVipWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if c.config == nil || c.config.KubeOvnClient == nil {
		return nil
	}
	vip, err := c.config.KubeOvnClient.KubeovnV1().Vips().Get(ctx, subnet.Name, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get health check vip %s: %w", subnet.Name, err)
	}
	if vip.Spec.Subnet != subnet.Name || (controllerRuntimeSubnetWriterEnabled(c.config) && !hasSubnetOwner(subnet, vip.OwnerReferences)) {
		return nil
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
		UID:             new(vip.UID),
		ResourceVersion: new(vip.ResourceVersion),
	}}
	if err := c.config.KubeOvnClient.KubeovnV1().Vips().Delete(ctx, subnet.Name, options); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("delete health check vip %s: %w", subnet.Name, err)
	}
	return nil
}

func (c *Controller) handleSubnetFinalizerWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) (*kubeovnv1.Subnet, bool, error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return subnet, false, err
	}
	if subnet.DeletionTimestamp.IsZero() && !slices.Contains(subnet.GetFinalizers(), util.KubeOVNControllerFinalizer) {
		newSubnet := subnet.DeepCopy()
		controllerutil.RemoveFinalizer(newSubnet, util.DeprecatedFinalizerName)
		controllerutil.AddFinalizer(newSubnet, util.KubeOVNControllerFinalizer)
		patch, err := util.GenerateMergePatchPayload(subnet, newSubnet)
		if err != nil {
			klog.Errorf("failed to generate patch payload for subnet '%s', %v", subnet.Name, err)
			return newSubnet, false, err
		}
		if c.subnetRuntimeFinalizerWriter != nil {
			patchedSubnet, err := c.subnetRuntimeFinalizerWriter(ctx, subnet, false)
			if err != nil {
				return patchedSubnet, false, err
			}
			return patchedSubnet, false, nil
		}
		patchSubnet, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Patch(ctx, subnet.Name, types.MergePatchType, patch, metav1.PatchOptions{}, "")
		if err != nil {
			klog.Errorf("failed to add finalizer to subnet %s, %v", subnet.Name, err)
			return patchSubnet, false, err
		}

		return patchSubnet, false, nil
	}

	if !subnet.DeletionTimestamp.IsZero() {
		if err := c.cleanupTerminatingSubnetDependents(ctx, subnet, false); err != nil {
			return subnet, false, err
		}
	}
	return c.removeSubnetFinalizerWithContext(ctx, subnet)
}

func (c *Controller) cleanupTerminatingSubnetDependents(ctx context.Context, subnet *kubeovnv1.Subnet, runtimeCleanup bool) error {
	// Disable the OVN querier before releasing its IP, even when other IPs
	// still hold the finalizer. Their deletion events requeue the Subnet.
	querierName := fmt.Sprintf(util.McastQuerierName, subnet.Name)
	if runtimeCleanup {
		querier, err := c.config.KubeOvnClient.KubeovnV1().IPs().Get(ctx, querierName, metav1.GetOptions{})
		if err != nil && !k8serrors.IsNotFound(err) {
			return err
		}
		if err == nil && !subnetOwnsAuxiliaryIP(subnet, querier) {
			return fmt.Errorf("querier IP %s is not owned by Subnet %s", querierName, subnet.Name)
		}
		if err == nil || subnet.Status.McastQuerierIP != "" {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if err := c.disableSubnetMulticast(subnet.Name); err != nil {
				return err
			}
		}
		if err == nil {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: new(querier.UID), ResourceVersion: new(querier.ResourceVersion)}}
			if err := c.config.KubeOvnClient.KubeovnV1().IPs().Delete(ctx, querierName, options); err != nil && !k8serrors.IsNotFound(err) {
				return err
			}
		}
		if err := c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, querierName, querierName, subnet.Name); err != nil {
			return err
		}
	} else if !subnet.Spec.EnableMulticastSnoop && subnet.Status.McastQuerierIP != "" {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		if err := c.disableSubnetMulticast(subnet.Name); err != nil {
			return err
		}
		if _, err := c.releaseMcastQuerierIPWithContext(ctx, subnet.DeepCopy()); err != nil {
			return err
		}
	}
	return c.deleteSubnetHealthCheckVipWithContext(ctx, subnet)
}

func subnetOwnsAuxiliaryIP(subnet *kubeovnv1.Subnet, ip *kubeovnv1.IP) bool {
	if ip.Spec.Subnet != subnet.Name || ip.Spec.PodName != ip.Name {
		return false
	}
	return hasSubnetOwner(subnet, ip.OwnerReferences)
}

func subnetOwnerReference(subnet *kubeovnv1.Subnet) *metav1.OwnerReference {
	return &metav1.OwnerReference{
		APIVersion: kubeovnv1.SchemeGroupVersion.String(), Kind: util.KindSubnet, Name: subnet.Name, UID: subnet.UID,
	}
}

func hasSubnetOwner(subnet *kubeovnv1.Subnet, owners []metav1.OwnerReference) bool {
	return subnet.UID != "" && slices.ContainsFunc(owners, func(owner metav1.OwnerReference) bool {
		return owner.Kind == util.KindSubnet && owner.Name == subnet.Name && owner.UID == subnet.UID
	})
}

func (c *Controller) removeSubnetFinalizerWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) (*kubeovnv1.Subnet, bool, error) {
	if readyToRemoveFinalizer(subnet) {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return subnet, false, err
		}
		newSubnet := subnet.DeepCopy()
		controllerutil.RemoveFinalizer(newSubnet, util.DeprecatedFinalizerName)
		controllerutil.RemoveFinalizer(newSubnet, util.KubeOVNControllerFinalizer)
		patch, err := util.GenerateMergePatchPayload(subnet, newSubnet)
		if err != nil {
			klog.Errorf("failed to generate patch payload for subnet '%s', %v", subnet.Name, err)
			return newSubnet, false, err
		}
		if c.subnetRuntimeFinalizerWriter != nil {
			patchedSubnet, err := c.subnetRuntimeFinalizerWriter(ctx, subnet, true)
			return patchedSubnet, err == nil, err
		}
		if _, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Patch(ctx, subnet.Name,
			types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
			klog.Errorf("failed to remove finalizer from subnet %s, %v", subnet.Name, err)
			return newSubnet, false, err
		}
		return newSubnet, true, nil
	}
	return subnet, false, nil
}

func (c *Controller) validateVpcBySubnet(subnet *kubeovnv1.Subnet) (*kubeovnv1.Vpc, error) {
	vpc, err := c.vpcsLister.Get(subnet.Spec.Vpc)
	if err != nil {
		klog.Errorf("failed to get subnet's vpc '%s', %v", subnet.Spec.Vpc, err)
		return vpc, err
	}

	if !vpc.Status.Standby {
		err = fmt.Errorf("the vpc '%s' not standby yet", vpc.Name)
		klog.Error(err)
		return vpc, err
	}

	if !vpc.Status.Default {
		for _, ns := range subnet.Spec.Namespaces {
			if !slices.Contains(vpc.Spec.Namespaces, ns) {
				err = fmt.Errorf("namespace '%s' is out of range to custom vpc '%s'", ns, vpc.Name)
				klog.Error(err)
				return vpc, err
			}
		}
	} else {
		vpcs, err := c.vpcsLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list vpc, %v", err)
			return vpc, err
		}

		for _, vpc := range vpcs {
			if subnet.Spec.Vpc != vpc.Name &&
				!vpc.Status.Default && util.IsStringsOverlap(vpc.Spec.Namespaces, subnet.Spec.Namespaces) {
				err = fmt.Errorf("namespaces %v are overlap with vpc '%s'", subnet.Spec.Namespaces, vpc.Name)
				klog.Error(err)
				return vpc, err
			}
		}
	}
	return vpc, nil
}

func (c *Controller) checkSubnetConflict(subnet *kubeovnv1.Subnet) error {
	return c.checkSubnetConflictWithContext(context.Background(), subnet)
}

func (c *Controller) checkSubnetConflictWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	subnetList, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets %v", err)
		return err
	}

	for _, sub := range subnetList {
		if sub.Spec.Vpc != subnet.Spec.Vpc || sub.Spec.Vlan != subnet.Spec.Vlan || sub.Name == subnet.Name {
			continue
		}

		if util.CIDROverlap(sub.Spec.CIDRBlock, subnet.Spec.CIDRBlock) {
			conflictErr := fmt.Errorf("subnet %s cidr %s is conflict with subnet %s cidr %s", subnet.Name, subnet.Spec.CIDRBlock, sub.Name, sub.Spec.CIDRBlock)
			klog.Error(conflictErr)
			if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "ValidateLogicalSwitchFailed", conflictErr.Error()); patchErr != nil {
				klog.Error(patchErr)
				return errors.Join(conflictErr, patchErr)
			}
			return conflictErr
		}

		if subnet.Spec.ExternalEgressGateway != "" && sub.Spec.ExternalEgressGateway != "" &&
			subnet.Spec.PolicyRoutingTableID == sub.Spec.PolicyRoutingTableID {
			conflictErr := fmt.Errorf("subnet %s policy routing table ID %d is conflict with subnet %s policy routing table ID %d", subnet.Name, subnet.Spec.PolicyRoutingTableID, sub.Name, sub.Spec.PolicyRoutingTableID)
			klog.Error(conflictErr)
			if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "ValidateLogicalSwitchFailed", conflictErr.Error()); patchErr != nil {
				klog.Error(patchErr)
				return errors.Join(conflictErr, patchErr)
			}
			return conflictErr
		}
	}

	if subnet.Spec.Vlan == "" && subnet.Spec.Vpc == c.config.ClusterRouter {
		nodes, err := c.nodesLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list nodes: %v", err)
			return err
		}
		for _, node := range nodes {
			for _, addr := range node.Status.Addresses {
				if addr.Type == v1.NodeInternalIP && util.CIDRContainIP(subnet.Spec.CIDRBlock, addr.Address) {
					conflictErr := fmt.Errorf("subnet %s cidr %s conflict with node %s address %s", subnet.Name, subnet.Spec.CIDRBlock, node.Name, addr.Address)
					klog.Error(conflictErr)
					if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "ValidateLogicalSwitchFailed", conflictErr.Error()); patchErr != nil {
						klog.Error(patchErr)
						return errors.Join(conflictErr, patchErr)
					}
					return conflictErr
				}
			}
		}
	}
	return nil
}

func subnetManagesCustomVPCRoutes(subnet *kubeovnv1.Subnet) bool {
	return subnet.Spec.Vlan == "" || subnet.Spec.LogicalGateway || subnet.Spec.U2OInterconnection
}

type subnetRouteOwnership struct {
	policyV4, policyV6 bool
	staticV4, staticV6 bool
}

func subnetRouteOwnershipForLiveSuccessors(subnet *kubeovnv1.Subnet, subnets []*kubeovnv1.Subnet) subnetRouteOwnership {
	var ownership subnetRouteOwnership
	v4CIDR, v6CIDR := util.SplitStringIP(subnet.Spec.CIDRBlock)
	v4Gateway, v6Gateway := util.SplitStringIP(subnet.Spec.Gateway)
	for _, candidate := range subnets {
		if (candidate.Name == subnet.Name && (candidate.UID == subnet.UID || candidate.UID == "" || subnet.UID == "")) ||
			!candidate.DeletionTimestamp.IsZero() ||
			candidate.Spec.Vpc != subnet.Spec.Vpc || !subnetManagesCustomVPCRoutes(candidate) {
			continue
		}

		candidateV4CIDR, candidateV6CIDR := util.SplitStringIP(candidate.Spec.CIDRBlock)
		candidateV4Gateway, candidateV6Gateway := util.SplitStringIP(candidate.Spec.Gateway)
		if v4CIDR != "" && v4CIDR == candidateV4CIDR {
			ownership.policyV4 = true
			ownership.staticV4 = ownership.staticV4 || v4Gateway != "" && subnet.Spec.RouteTable == candidate.Spec.RouteTable && v4Gateway == candidateV4Gateway
		}
		if v6CIDR != "" && v6CIDR == candidateV6CIDR {
			ownership.policyV6 = true
			ownership.staticV6 = ownership.staticV6 || v6Gateway != "" && subnet.Spec.RouteTable == candidate.Spec.RouteTable && v6Gateway == candidateV6Gateway
		}
	}
	return ownership
}

func (c *Controller) routeOwnershipForLiveSuccessors(subnet *kubeovnv1.Subnet) (subnetRouteOwnership, error) {
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		return subnetRouteOwnership{}, err
	}
	return subnetRouteOwnershipForLiveSuccessors(subnet, subnets), nil
}

// getSubnetMTU returns the effective MTU for DHCP options of the given subnet.
func (c *Controller) getSubnetMTU(subnet *kubeovnv1.Subnet) (int, error) {
	var mtu int
	if subnet.Spec.Mtu > 0 {
		mtu = int(subnet.Spec.Mtu)
	} else {
		mtu = util.DefaultMTU
		if subnet.Spec.Vlan == "" {
			switch c.config.NetworkType {
			case util.NetworkTypeVlan:
				// default to geneve
				fallthrough
			case util.NetworkTypeGeneve:
				mtu -= util.GeneveHeaderLength
			case util.NetworkTypeVxlan:
				mtu -= util.VxlanHeaderLength
			case util.NetworkTypeStt:
				mtu -= util.SttHeaderLength
			default:
				return 0, fmt.Errorf("invalid network type: %s", c.config.NetworkType)
			}
		}
	}
	// Surface IPv6 MTU misconfiguration without rewriting the value: the path
	// MTU is set by the underlying link, so silently raising it would only
	// shift the failure to fragmentation/blackholing of IPv4 traffic. The
	// webhook rejects new subnets that violate the floor; this branch warns
	// for upgraded subnets and auto-computed values that can no longer carry
	// IPv6.
	if mtu < util.IPv6MinMTU {
		protocol := util.CheckProtocol(subnet.Spec.CIDRBlock)
		if protocol == kubeovnv1.ProtocolIPv6 || protocol == kubeovnv1.ProtocolDual {
			klog.Warningf("subnet %s mtu %d is below the IPv6 minimum %d; IPv6 traffic will be dropped on pod interfaces", subnet.Name, mtu, util.IPv6MinMTU)
		}
	}
	return mtu, nil
}

func (c *Controller) updateSubnetDHCPOption(ctx context.Context, subnet *kubeovnv1.Subnet, needRouter bool) error {
	mtu, err := c.getSubnetMTU(subnet)
	if err != nil {
		return err
	}

	vpc, err := c.vpcsLister.Get(subnet.Spec.Vpc)
	if err != nil {
		klog.Errorf("failed to get subnet's vpc '%s', %v", subnet.Spec.Vpc, err)
		return err
	}

	var routerPortNames []string
	if needRouter {
		routerPortNames = append(routerPortNames, fmt.Sprintf("%s-%s", vpc.Status.Router, subnet.Name))
	}
	dhcpOptionsUUIDs, err := c.OVNNbClient.UpdateDHCPOptions(subnet, mtu, routerPortNames...)
	if err != nil {
		klog.Errorf("failed to update DHCP and RA options for switch %s: %v", subnet.Name, err)
		return err
	}

	if subnet.Status.DHCPv4OptionsUUID != dhcpOptionsUUIDs.DHCPv4OptionsUUID || subnet.Status.DHCPv6OptionsUUID != dhcpOptionsUUIDs.DHCPv6OptionsUUID {
		subnet.Status.DHCPv4OptionsUUID = dhcpOptionsUUIDs.DHCPv4OptionsUUID
		subnet.Status.DHCPv6OptionsUUID = dhcpOptionsUUIDs.DHCPv6OptionsUUID
		bytes, err := subnet.Status.Bytes()
		if err != nil {
			klog.Error(err)
			return err
		}
		if c.subnetRuntimeStatusWriter != nil {
			if err := c.subnetRuntimeStatusWriter(ctx, subnet); err != nil {
				klog.Errorf("patch subnet %s dhcp options through runtime writer failed: %v", subnet.Name, err)
				return err
			}
			return nil
		}
		if _, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Patch(ctx, subnet.Name, types.MergePatchType, bytes, metav1.PatchOptions{}, "status"); err != nil {
			klog.Errorf("patch subnet %s dhcp options failed: %v", subnet.Name, err)
			return err
		}
	}

	return nil
}

func (c *Controller) handleAddOrUpdateSubnet(key string) error {
	c.subnetKeyMutex.LockKey(key)
	defer func() { _ = c.subnetKeyMutex.UnlockKey(key) }()

	cachedSubnet, err := c.subnetsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return c.recordSubnetKeyError(key, "GetSubnetFailed", err)
	}
	return c.reconcileSubnetObject(context.Background(), cachedSubnet)
}

// ReconcileSubnetRuntime applies the existing Subnet domain path to an
// uncached API snapshot supplied by controller-runtime. The runtime writer
// mode disables the legacy Subnet workers, so this explicit facade is the only
// path that performs the IPAM, OVN, status, and finalizer mutations there.
func (c *Controller) ReconcileSubnetRuntime(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	return c.ReconcileSubnetRuntimeWithGate(ctx, subnet, true)
}

// Active snapshots must carry a dependency readiness grant before entering
// the combined legacy path; terminating snapshots use the cleanup path and do
// not require allocation readiness.
func (c *Controller) ReconcileSubnetRuntimeWithGate(ctx context.Context, subnet *kubeovnv1.Subnet, allocationAllowed bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	// Invalidate selector-derived policy state at the writer ingress for every
	// object event, including reconciles triggered by direct runtime watches.
	c.invalidatePolicySelectorCache()
	if subnet == nil {
		return errors.New("runtime Subnet reconcile requires a Subnet")
	}
	if subnet.DeletionTimestamp.IsZero() && !allocationAllowed {
		return ErrSubnetRuntimeAllocationNotAllowed
	}
	if !subnet.DeletionTimestamp.IsZero() {
		return c.reconcileDeletingSubnetRuntime(ctx, subnet)
	}
	reconcile := func(ctx context.Context) error {
		c.subnetKeyMutex.LockKey(subnet.Name)
		defer func() {
			if unlockErr := c.subnetKeyMutex.UnlockKey(subnet.Name); unlockErr != nil {
				klog.Errorf("failed to unlock Subnet %s: %v", subnet.Name, unlockErr)
			}
		}()
		return c.reconcileSubnetObjectWithPhase(ctx, subnet, func(ctx context.Context, current *kubeovnv1.Subnet, phase SubnetRuntimePhase, operation func(context.Context) error) error {
			return c.runSubnetRuntimePhase(ctx, current, phase, operation)
		})
	}
	if c.subnetRuntimePhaseWriter == nil {
		return c.runSubnetRuntimeDomainWriters(ctx, subnet, reconcile)
	}
	return reconcile(ctx)
}

var errSubnetRuntimeDeletionBlocked = errors.New("subnet still has IPs in use")

func (c *Controller) reconcileDeletingSubnetRuntime(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	cleanup := func(ctx context.Context) error {
		live, err := c.readSubnetRuntimeDeleteTarget(ctx, subnet)
		if err != nil {
			return err
		}
		if live == nil && c.subnetRuntimePhaseWriter != nil {
			querier := fmt.Sprintf(util.McastQuerierName, subnet.Name)
			if err := c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, querier, querier, subnet.Name); err != nil {
				return err
			}
		}
		if live != nil && c.subnetRuntimePhaseWriter != nil {
			if err := c.cleanupTerminatingSubnetDependents(ctx, live, true); err != nil {
				return err
			}
			projected, err := c.projectTerminatingSubnetUsage(live)
			if err != nil {
				return err
			}
			if !readyToRemoveFinalizer(projected) {
				return errSubnetRuntimeDeletionBlocked
			}
		}
		return c.handleDeleteSubnetWithContext(ctx, subnet, true)
	}
	if c.subnetRuntimePhaseWriter == nil {
		return c.runSubnetRuntimeDomainWriters(ctx, subnet, func(ctx context.Context) error {
			if err := cleanup(ctx); err != nil {
				return err
			}
			live, err := c.readSubnetRuntimeDeleteTarget(ctx, subnet)
			if err != nil || live == nil {
				return err
			}
			_, _, err = c.handleSubnetFinalizerWithContext(ctx, live)
			return err
		})
	}
	if err := c.runSubnetRuntimePhase(ctx, subnet, SubnetRuntimeDeleteCleanupPhase, cleanup); err != nil {
		if errors.Is(err, errSubnetRuntimeDeletionBlocked) && ctx.Err() == nil {
			return nil
		}
		return err
	}
	live, err := c.readSubnetRuntimeDeleteTarget(ctx, subnet)
	if err != nil || live == nil {
		return err
	}
	return c.runSubnetRuntimePhase(ctx, live, SubnetRuntimeDeleteFinalizerPhase, func(ctx context.Context) error {
		projected, err := c.projectTerminatingSubnetUsage(live)
		if err != nil {
			return err
		}
		_, _, err = c.removeSubnetFinalizerWithContext(ctx, projected)
		return err
	})
}

func (c *Controller) readSubnetRuntimeDeleteTarget(ctx context.Context, subnet *kubeovnv1.Subnet) (*kubeovnv1.Subnet, error) {
	live, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Get(ctx, subnet.Name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := validateSubnetRuntimeDeleteTarget(subnet, live); err != nil {
		return nil, err
	}
	return live, nil
}

func (c *Controller) projectTerminatingSubnetUsage(subnet *kubeovnv1.Subnet) (*kubeovnv1.Subnet, error) {
	if subnet.Spec.CIDRBlock == "" {
		return subnet, nil
	}
	u2o := fmt.Sprintf(util.U2OInterconnName, subnet.Spec.Vpc, subnet.Name)
	projected, err := c.projectSubnetStatusIPWithIgnoredOwnedIP(subnet, u2o)
	if err != nil {
		return nil, err
	}
	// The usage projection already excludes the owned U2O IP by object
	// identity. The legacy status-based numerical exemption is unnecessary.
	projected.Status.U2OInterconnectionIP = ""
	return projected, nil
}

// runSubnetRuntimeDomainWriters gives the explicit runtime OVN and IPAM
// writers one fenced boundary around the existing domain calculation. The
// calculation remains shared with legacy mode, while runtime mode supplies
// uncached identity checks and durable receipts before any backend mutation.
func (c *Controller) runSubnetRuntimeDomainWriters(ctx context.Context, subnet *kubeovnv1.Subnet, operation func(context.Context) error) error {
	if operation == nil {
		return errors.New("subnet runtime domain operation is nil")
	}
	if c.subnetRuntimeOVNWriter == nil && c.subnetRuntimeOVNMutationWriter == nil && c.subnetRuntimeIPAMWriter == nil {
		return operation(ctx)
	}
	if c.subnetRuntimeOVNMutationWriter != nil && c.subnetRuntimePhaseWriter == nil {
		return errors.New("subnet runtime OVN mutation writer requires a phase writer")
	}
	operationKind := SubnetRuntimeOVNAllocateOperation
	if !subnet.DeletionTimestamp.IsZero() {
		operationKind = SubnetRuntimeOVNCleanupOperation
	}
	wrapped := operation
	if c.subnetRuntimeIPAMWriter != nil {
		ipamKind := SubnetRuntimeIPAMAllocateOperation
		if !subnet.DeletionTimestamp.IsZero() {
			ipamKind = SubnetRuntimeIPAMReleaseOperation
		}
		previous := wrapped
		wrapped = func(ctx context.Context) error {
			return c.subnetRuntimeIPAMWriter(ctx, subnet, ipamKind, previous)
		}
	}
	if c.subnetRuntimeOVNMutationWriter != nil {
		previous := wrapped
		ovnKind := SubnetRuntimeOVNAllocateMutationOperation
		if !subnet.DeletionTimestamp.IsZero() {
			ovnKind = SubnetRuntimeOVNCleanupMutationOperation
		}
		wrapped = func(ctx context.Context) error {
			return c.subnetRuntimeOVNMutationWriter(ctx, subnet, ovnKind, previous)
		}
	} else if c.subnetRuntimeOVNWriter != nil {
		previous := wrapped
		wrapped = func(ctx context.Context) error {
			return c.subnetRuntimeOVNWriter(ctx, subnet, operationKind, previous)
		}
	}
	return wrapped(ctx)
}

func (c *Controller) runSubnetRuntimePhase(ctx context.Context, subnet *kubeovnv1.Subnet, phase SubnetRuntimePhase, operation func(context.Context) error) error {
	if operation == nil {
		return errors.New("subnet runtime phase operation is nil")
	}
	if c.subnetRuntimePhaseWriter == nil {
		if c.subnetRuntimeOVNMutationWriter != nil {
			return errors.New("subnet runtime OVN mutation writer requires a phase writer")
		}
		return operation(ctx)
	}
	operationKind := SubnetRuntimeOVNAllocateOperation
	if subnet != nil && !subnet.DeletionTimestamp.IsZero() {
		operationKind = SubnetRuntimeOVNCleanupOperation
	}
	phaseOperation := func(ctx context.Context) error {
		return c.subnetRuntimePhaseWriter(ctx, subnet, operationKind, phase, operation)
	}
	if c.subnetRuntimeOVNMutationWriter == nil || !subnetRuntimePhaseUsesOVNMutation(phase) {
		return phaseOperation(ctx)
	}
	mutationOperation := SubnetRuntimeOVNAllocateMutationOperation
	switch phase {
	case SubnetRuntimeOVNFinishPhase:
		mutationOperation = SubnetRuntimeOVNFinishMutationOperation
	case SubnetRuntimeDeleteCleanupPhase:
		mutationOperation = SubnetRuntimeOVNCleanupMutationOperation
	}
	return c.subnetRuntimeOVNMutationWriter(ctx, subnet, mutationOperation, phaseOperation)
}

func subnetRuntimePhaseUsesOVNMutation(phase SubnetRuntimePhase) bool {
	switch phase {
	case SubnetRuntimeOVNPreparePhase, SubnetRuntimeOVNFinishPhase, SubnetRuntimeDeleteCleanupPhase:
		return true
	default:
		return false
	}
}

// validateSubnetRuntimeDeleteTarget prevents a stale deletion snapshot from
// removing the finalizer from a replacement Subnet with the same name. The
// resource version may advance while cleanup releases dependent objects, so
// UID and generation are the stable identity checks for this hand-off.
func validateSubnetRuntimeDeleteTarget(snapshot, live *kubeovnv1.Subnet) error {
	if snapshot == nil || live == nil {
		return errors.New("subnet runtime deletion target is nil")
	}
	if snapshot.Name != live.Name {
		return k8serrors.NewConflict(
			schema.GroupResource{Group: kubeovnv1.SchemeGroupVersion.Group, Resource: "subnets"},
			snapshot.Name,
			fmt.Errorf("live subnet name %q differs from snapshot %q", live.Name, snapshot.Name),
		)
	}
	if snapshot.UID != "" && live.UID != snapshot.UID {
		return k8serrors.NewConflict(
			schema.GroupResource{Group: kubeovnv1.SchemeGroupVersion.Group, Resource: "subnets"},
			snapshot.Name,
			fmt.Errorf("live subnet UID %q differs from snapshot UID %q", live.UID, snapshot.UID),
		)
	}
	if snapshot.Generation != 0 && live.Generation != snapshot.Generation {
		return k8serrors.NewConflict(
			schema.GroupResource{Group: kubeovnv1.SchemeGroupVersion.Group, Resource: "subnets"},
			snapshot.Name,
			fmt.Errorf("live subnet generation %d differs from snapshot generation %d", live.Generation, snapshot.Generation),
		)
	}
	if snapshot.DeletionTimestamp.IsZero() != live.DeletionTimestamp.IsZero() {
		return k8serrors.NewConflict(
			schema.GroupResource{Group: kubeovnv1.SchemeGroupVersion.Group, Resource: "subnets"},
			snapshot.Name,
			errors.New("live subnet terminating state differs from snapshot"),
		)
	}
	return nil
}

// SetSubnetRuntimeFence installs the durable check used by the opt-in runtime
// Subnet writer. Legacy workers leave this unset and retain their existing
// ownership path.
func (c *Controller) SetSubnetRuntimeFence(check func(context.Context) error) error {
	if c == nil || check == nil {
		return errors.New("subnet runtime fence is not configured")
	}
	if c.subnetRuntimeFence != nil {
		return errors.New("subnet runtime fence is already configured")
	}
	c.subnetRuntimeFence = check
	return nil
}

// SubnetRuntimeOVNMarkerTableProvider exposes the initialized OVN NB table
// provider to the opt-in runtime marker adapter. Legacy workers never call
// this seam, and an uninitialized controller returns nil so tests and legacy
// construction paths retain their existing behavior.
func (c *Controller) SubnetRuntimeOVNMarkerTableProvider() table.Provider {
	if c == nil {
		return nil
	}
	return c.OVNNbTables
}

// SubnetRuntimeStatusWriter persists a complete status projection for the
// runtime-owned Subnet writer. The callback receives the same context and
// object that the legacy domain path is about to mutate.
type SubnetRuntimeStatusWriter func(context.Context, *kubeovnv1.Subnet) error

// SubnetRuntimeGatewayMACWriter persists the gateway MAC status field for the
// runtime-owned Subnet writer.
type SubnetRuntimeGatewayMACWriter func(context.Context, *kubeovnv1.Subnet, string) error

// SubnetRuntimeIPStatusWriter persists only the IP usage and range fields of a
// runtime-owned Subnet status, preserving fields updated by other handlers.
type SubnetRuntimeIPStatusWriter func(context.Context, *kubeovnv1.Subnet) error

// SubnetRuntimeFinalizerWriter applies one runtime-owned finalizer transition.
// The bool is true when the finalizer must be removed; the returned object is
// the API-confirmed copy used by the remaining domain path.
type SubnetRuntimeFinalizerWriter func(context.Context, *kubeovnv1.Subnet, bool) (*kubeovnv1.Subnet, error)

// SubnetRuntimeDomainWriter wraps one complete Subnet domain operation. The
// operation callback contains the legacy domain calculation while the
// installed writer supplies the uncached identity check and durable fence
// immediately before OVN or IPAM side effects.
type SubnetRuntimeDomainWriter func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeDomainOperation, func(context.Context) error) error

// SubnetRuntimePhase identifies one independently fenced part of a Subnet
// reconcile. Runtime mode uses these boundaries to avoid treating a complete
// legacy domain pass as one opaque mutation.
type SubnetRuntimePhase string

const (
	SubnetRuntimeValidationPhase      SubnetRuntimePhase = "validation"
	SubnetRuntimeIPAMPhase            SubnetRuntimePhase = "ipam"
	SubnetRuntimeFinalizerPhase       SubnetRuntimePhase = "finalizer"
	SubnetRuntimeOVNPreparePhase      SubnetRuntimePhase = "ovn-prepare"
	SubnetRuntimeOVNFinishPhase       SubnetRuntimePhase = "ovn-finish"
	SubnetRuntimeNonOVNStatusPhase    SubnetRuntimePhase = "non-ovn-status"
	SubnetRuntimeDeleteCleanupPhase   SubnetRuntimePhase = "delete-cleanup"
	SubnetRuntimeDeleteFinalizerPhase SubnetRuntimePhase = "delete-finalizer"
)

// SubnetRuntimePhaseWriter wraps one phase with the runtime identity and
// durable fence. The phase value is intentionally separate from the broad
// allocation/cleanup operation so receipts can become phase-specific without
// changing the legacy domain callback.
type SubnetRuntimePhaseWriter func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeDomainOperation, SubnetRuntimePhase, func(context.Context) error) error

// SubnetRuntimeOVNMutationWriter is the explicit OVN adapter seam used by the
// opt-in Subnet writer. It separates OVN admission from the generic domain
// wrapper so a later adapter can return per-mutation receipts and enforce
// backend ownership without changing the legacy callback.
type SubnetRuntimeOVNMutationWriter func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeOVNMutationOperation, func(context.Context) error) error

// SubnetRuntimeOVNMutationIntent describes the OVN rows and stable values
// owned by one Subnet mutation. Dynamic gateway allocation and generated MACs
// remain unconstrained so recovery does not compare values it could not know
// before the mutation ran.
type SubnetRuntimeOVNMutationIntent struct {
	LogicalSwitchName     string
	LogicalRouterName     string
	LogicalRouterPortName string
	LogicalSwitchPortName string
	LogicalRouterNetworks []string
	GatewayMAC            string
	RequirePatchPorts     bool
}

// SubnetRuntimeOVNMutationIntentProvider supplies the concrete intent used by
// the runtime receipt and resolver. Legacy workers do not call this seam.
type SubnetRuntimeOVNMutationIntentProvider interface {
	SubnetRuntimeOVNMutationIntent(context.Context, *kubeovnv1.Subnet) (SubnetRuntimeOVNMutationIntent, error)
}

// SubnetRuntimeOVNMutationIntent derives the rows created by
// CreateLogicalSwitch without performing any OVN write.
func (c *Controller) SubnetRuntimeOVNMutationIntent(ctx context.Context, subnet *kubeovnv1.Subnet) (SubnetRuntimeOVNMutationIntent, error) {
	if ctx == nil {
		return SubnetRuntimeOVNMutationIntent{}, errors.New("subnet OVN mutation intent context is nil")
	}
	if err := ctx.Err(); err != nil {
		return SubnetRuntimeOVNMutationIntent{}, err
	}
	if c == nil || c.config == nil || subnet == nil {
		return SubnetRuntimeOVNMutationIntent{}, errors.New("subnet OVN mutation intent requires an initialized Controller and Subnet")
	}
	var vpc *kubeovnv1.Vpc
	if subnet.DeletionTimestamp.IsZero() {
		var err error
		vpc, err = c.validateVpcBySubnet(subnet)
		if err != nil {
			return SubnetRuntimeOVNMutationIntent{}, err
		}
	} else {
		var err error
		vpc, err = c.vpcsLister.Get(subnet.Spec.Vpc)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				return SubnetRuntimeOVNMutationIntent{}, fmt.Errorf("failed to get subnet's vpc %q: %w", subnet.Spec.Vpc, err)
			}
			vpc = &kubeovnv1.Vpc{}
		}
	}
	intent := SubnetRuntimeOVNMutationIntent{
		LogicalSwitchName: subnet.Name,
	}
	needRouter := subnet.Spec.CIDRBlock != "" &&
		(subnet.Spec.Vlan == "" || subnet.Spec.LogicalGateway || subnet.Spec.U2OInterconnection)
	randomAllocateGW := !subnet.Spec.LogicalGateway && vpc.Spec.EnableExternal && subnet.Name == c.config.ExternalGatewaySwitch
	if !needRouter {
		return intent, nil
	}
	intent.LogicalRouterName = vpc.Status.Router
	if intent.LogicalRouterName == "" {
		intent.LogicalRouterName = c.config.ClusterRouter
	}
	intent.RequirePatchPorts = true
	intent.LogicalRouterPortName = ovs.LogicalRouterPortName(intent.LogicalRouterName, subnet.Name)
	intent.LogicalSwitchPortName = ovs.LogicalSwitchPortName(intent.LogicalRouterName, subnet.Name)
	// U2O acquisition can fill the gateway and MAC after this provider runs.
	// Leave both unconstrained until the status has recorded the acquired tuple.
	if subnet.Spec.U2OInterconnection && subnet.Status.U2OInterconnectionIP == "" {
		return intent, nil
	}
	gateway := subnet.Spec.Gateway
	if subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection {
		gateway = subnet.Status.U2OInterconnectionIP
		intent.GatewayMAC = subnet.Status.U2OInterconnectionMAC
	}
	if randomAllocateGW || gateway == "" || subnet.Spec.CIDRBlock == "" {
		return intent, nil
	}
	networks, err := util.GetIPAddrWithMask(gateway, subnet.Spec.CIDRBlock)
	if err != nil {
		return SubnetRuntimeOVNMutationIntent{}, err
	}
	intent.LogicalRouterNetworks = strings.Split(networks, ",")
	return intent, nil
}

// SubnetRuntimeIPAMMutationWriter wraps one concrete Subnet-owned IPAM
// registration, address allocation/release, or deletion. It is deliberately narrower than
// SubnetRuntimeDomainWriter so a later receipt can identify one mutation
// instead of claiming the whole reconcile phase.
type SubnetRuntimeIPAMMutationWriter func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeIPAMMutationOperation, func(context.Context) error) error

// SubnetRuntimeIPAMAddressRequest identifies one Subnet-owned address
// allocation or release. The runtime writer uses the key and expected
// address tuple to make release conditional and retry-safe.
type SubnetRuntimeIPAMAddressRequest struct {
	Operation     SubnetRuntimeIPAMMutationOperation
	SubnetName    string
	PodName       string
	NICName       string
	PoolName      string
	RequestedIP   string
	MAC           *string
	SkippedAddrs  []string
	CheckConflict bool
	ExpectedV4    string
	ExpectedV6    string
	ExpectedMAC   string
}

// SubnetRuntimeIPAMAddressResult contains the address tuple returned by an
// allocation. Release operations return the zero value.
type SubnetRuntimeIPAMAddressResult struct {
	V4  string
	V6  string
	MAC string
}

// SubnetRuntimeIPAMOwner is the primitive ownership identity passed to the
// initialized IPAM backend by the opt-in runtime writer.
type SubnetRuntimeIPAMOwner struct {
	Token           uint64
	SubnetUID       string
	Generation      int64
	ResourceVersion string
	WriterEpoch     string
}

// SubnetRuntimeIPAMAddressAllocation is one existing Subnet-owned Pod/NIC
// allocation discovered during startup recovery.
type SubnetRuntimeIPAMAddressAllocation struct {
	SubnetUID string
	PodName   string
	NICName   string
	V4        string
	V6        string
	MAC       string
	Owner     SubnetRuntimeIPAMOwner
}

// SubnetRuntimeIPAMAddressWriter owns one typed Subnet IPAM address mutation.
// It replaces the generic error-only hook for address operations so a runtime
// adapter can persist and conditionally compensate a concrete allocation.
type SubnetRuntimeIPAMAddressWriter func(context.Context, *kubeovnv1.Subnet, SubnetRuntimeIPAMAddressRequest) (SubnetRuntimeIPAMAddressResult, error)

// SubnetRuntimeIPAMAddressBackend is the narrow initialized IPAM backend used
// by the typed runtime address writer. It deliberately carries primitive
// tuples so the runtime package does not depend on the controller's IPAM
// implementation.
type SubnetRuntimeIPAMAddressBackend interface {
	ExistingSubnetRuntimeIPAMAddress(context.Context, string, string, string) (SubnetRuntimeIPAMAddressResult, bool, error)
	ListSubnetRuntimeIPAMAddresses(context.Context, string) ([]SubnetRuntimeIPAMAddressAllocation, error)
	AllocateSubnetRuntimeIPAMRandom(context.Context, string, string, string, string, []string, bool) (SubnetRuntimeIPAMAddressResult, error)
	AllocateSubnetRuntimeIPAMStatic(context.Context, string, string, string, *string, string, bool) (SubnetRuntimeIPAMAddressResult, error)
	ReleaseSubnetRuntimeIPAMByNicIfMatches(context.Context, string, string, string, string, string, string) error
	ReleaseSubnetRuntimeIPAMByPod(context.Context, string, string) error
}

// SubnetRuntimeIPAMOwnedAddressBackend provides atomic backend ownership
// fencing for the opt-in runtime address path. Legacy tuple methods remain
// available for the legacy writer and older test doubles.
type SubnetRuntimeIPAMOwnedAddressBackend interface {
	SubnetRuntimeIPAMAddressBackend
	ExistingSubnetRuntimeIPAMOwner(context.Context, string, string, string) (SubnetRuntimeIPAMOwner, bool, error)
	ListSubnetRuntimeIPAMOwnedAddresses(context.Context, string) ([]SubnetRuntimeIPAMAddressAllocation, error)
	AllocateSubnetRuntimeIPAMRandomOwned(context.Context, string, string, string, string, []string, bool, SubnetRuntimeIPAMOwner) (SubnetRuntimeIPAMAddressResult, error)
	AllocateSubnetRuntimeIPAMStaticOwned(context.Context, string, string, string, *string, string, bool, SubnetRuntimeIPAMOwner) (SubnetRuntimeIPAMAddressResult, error)
	ReleaseSubnetRuntimeIPAMByNicIfMatchesOwned(context.Context, string, string, string, string, string, string, SubnetRuntimeIPAMOwner) error
	BindSubnetRuntimeIPAMOwnerIfUnowned(context.Context, string, string, string, string, string, string, SubnetRuntimeIPAMOwner) error
	RebindSubnetRuntimeIPAMOwner(context.Context, string, string, string, string, string, string, SubnetRuntimeIPAMOwner, SubnetRuntimeIPAMOwner) error
}

// SubnetRuntimeAuxiliaryIPRestorer replays an exact durable U2O or querier
// allocation when the IP CR and Subnet status have not caught up.
type SubnetRuntimeAuxiliaryIPRestorer interface {
	RestoreSubnetRuntimeAuxiliaryIP(context.Context, *kubeovnv1.Subnet, string, string, SubnetRuntimeIPAMAddressResult, SubnetRuntimeIPAMOwner) error
}

// SubnetRuntimeIPAMIdentityBinder binds initialized IPAM state to the current
// Subnet UID before runtime recovery can adopt existing allocations.
type SubnetRuntimeIPAMIdentityBinder interface {
	BindSubnetRuntimeIPAMIdentity(context.Context, string, string) error
}

// SubnetRuntimeIPAMAddressBackendProvider exposes the initialized IPAM backend
// to the opt-in runtime writer without importing runtime types into the
// legacy controller package.
type SubnetRuntimeIPAMAddressBackendProvider interface {
	SubnetRuntimeIPAMAddressBackend() SubnetRuntimeIPAMAddressBackend
}

// SubnetRuntimeIPAMMutationOperation identifies one concrete Subnet-owned
// IPAM registration, address allocation/release, or deletion.
type SubnetRuntimeIPAMMutationOperation string

const (
	SubnetRuntimeIPAMRegisterOperation        SubnetRuntimeIPAMMutationOperation = "ipam-register"
	SubnetRuntimeIPAMDeleteOperation          SubnetRuntimeIPAMMutationOperation = "ipam-delete"
	SubnetRuntimeIPAMAllocateAddressOperation SubnetRuntimeIPAMMutationOperation = "ipam-address-allocate"
	SubnetRuntimeIPAMReleaseAddressOperation  SubnetRuntimeIPAMMutationOperation = "ipam-address-release"
)

// SubnetRuntimeVirtualPortWriter owns the fresh-snapshot admission for queued
// virtual-port parent updates. The runtime mode installs it so the legacy
// queue cannot write OVN from an informer-only object.
type SubnetRuntimeVirtualPortWriter func(context.Context, string) error

// SubnetRuntimeDomainOperation identifies the backend side-effect class being
// fenced. A single reconcile may contain multiple concrete OVN/IPAM calls, so
// the wrapper surrounds the complete domain phase and preserves one owner for
// the whole operation.
type SubnetRuntimeDomainOperation string

// SubnetRuntimeOVNMutationOperation identifies one OVN data-plane mutation
// phase. Legacy mode never installs this writer.
type SubnetRuntimeOVNMutationOperation string

const (
	SubnetRuntimeOVNAllocateOperation         SubnetRuntimeDomainOperation      = "ovn-allocate"
	SubnetRuntimeOVNCleanupOperation          SubnetRuntimeDomainOperation      = "ovn-cleanup"
	SubnetRuntimeIPAMAllocateOperation        SubnetRuntimeDomainOperation      = "ipam-allocate"
	SubnetRuntimeIPAMReleaseOperation         SubnetRuntimeDomainOperation      = "ipam-release"
	SubnetRuntimeOVNAllocateMutationOperation SubnetRuntimeOVNMutationOperation = "ovn-allocate"
	SubnetRuntimeOVNFinishMutationOperation   SubnetRuntimeOVNMutationOperation = "ovn-finish"
	SubnetRuntimeOVNCleanupMutationOperation  SubnetRuntimeOVNMutationOperation = "ovn-cleanup"
)

// SetSubnetRuntimeWriters installs the explicit API status and finalizer
// and OVN/IPAM domain writers used by subnet-writer mode. Legacy mode leaves
// these hooks unset.
func (c *Controller) SetSubnetRuntimeWriters(statusWriter SubnetRuntimeStatusWriter, ipStatusWriter SubnetRuntimeIPStatusWriter, gatewayMACWriter SubnetRuntimeGatewayMACWriter, finalizerWriter SubnetRuntimeFinalizerWriter, ovnWriter, ipamWriter SubnetRuntimeDomainWriter) error {
	if c == nil || statusWriter == nil || ipStatusWriter == nil || gatewayMACWriter == nil || finalizerWriter == nil || ovnWriter == nil || ipamWriter == nil {
		return errors.New("subnet runtime writers are not configured")
	}
	if c.subnetRuntimeStatusWriter != nil || c.subnetRuntimeIPStatusWriter != nil || c.subnetRuntimeGatewayMACWriter != nil || c.subnetRuntimeFinalizerWriter != nil || c.subnetRuntimeOVNWriter != nil || c.subnetRuntimeOVNMutationWriter != nil || c.subnetRuntimeIPAMWriter != nil {
		return errors.New("subnet runtime writers are already configured")
	}
	c.subnetRuntimeStatusWriter = statusWriter
	c.subnetRuntimeIPStatusWriter = ipStatusWriter
	c.subnetRuntimeGatewayMACWriter = gatewayMACWriter
	c.subnetRuntimeFinalizerWriter = finalizerWriter
	c.subnetRuntimeOVNWriter = ovnWriter
	c.subnetRuntimeIPAMWriter = ipamWriter
	return nil
}

// SetSubnetRuntimePhaseWriter installs the phase-aware runtime boundary.
// Legacy workers leave it unset and retain the single domain callback path.
func (c *Controller) SetSubnetRuntimePhaseWriter(writer SubnetRuntimePhaseWriter) error {
	if c == nil || writer == nil {
		return errors.New("subnet runtime phase writer is not configured")
	}
	if c.subnetRuntimePhaseWriter != nil {
		return errors.New("subnet runtime phase writer is already configured")
	}
	c.subnetRuntimePhaseWriter = writer
	return nil
}

// SetSubnetRuntimeOVNMutationWriter installs the explicit OVN adapter seam for
// the opt-in runtime writer. Existing generic domain writers remain available
// as a compatibility fallback for older backends and tests.
func (c *Controller) SetSubnetRuntimeOVNMutationWriter(writer SubnetRuntimeOVNMutationWriter) error {
	if c == nil || writer == nil {
		return errors.New("subnet runtime OVN mutation writer is not configured")
	}
	if c.subnetRuntimeOVNMutationWriter != nil {
		return errors.New("subnet runtime OVN mutation writer is already configured")
	}
	c.subnetRuntimeOVNMutationWriter = writer
	return nil
}

// SetSubnetRuntimeIPAMMutationWriter installs the concrete IPAM mutation seam
// used by the opt-in runtime Subnet writer. Legacy workers leave it unset.
func (c *Controller) SetSubnetRuntimeIPAMMutationWriter(writer SubnetRuntimeIPAMMutationWriter) error {
	if c == nil || writer == nil {
		return errors.New("subnet runtime IPAM mutation writer is not configured")
	}
	if c.subnetRuntimeIPAMMutationWriter != nil {
		return errors.New("subnet runtime IPAM mutation writer is already configured")
	}
	c.subnetRuntimeIPAMMutationWriter = writer
	return nil
}

// SetSubnetRuntimeIPAMAddressWriter installs the typed address mutation seam
// used by the opt-in runtime Subnet writer. Legacy workers leave it unset.
func (c *Controller) SetSubnetRuntimeIPAMAddressWriter(writer SubnetRuntimeIPAMAddressWriter) error {
	if c == nil || writer == nil {
		return errors.New("subnet runtime IPAM address writer is not configured")
	}
	if c.subnetRuntimeIPAMAddressWriter != nil {
		return errors.New("subnet runtime IPAM address writer is already configured")
	}
	c.subnetRuntimeIPAMAddressWriter = writer
	return nil
}

func (c *Controller) SubnetRuntimeIPAMAddressBackend() SubnetRuntimeIPAMAddressBackend {
	if c == nil {
		return nil
	}
	return c
}

func (c *Controller) ExistingSubnetRuntimeIPAMAddress(ctx context.Context, podName, nicName, subnetName string) (SubnetRuntimeIPAMAddressResult, bool, error) {
	if err := ctx.Err(); err != nil {
		return SubnetRuntimeIPAMAddressResult{}, false, err
	}
	if c == nil || c.ipam == nil {
		return SubnetRuntimeIPAMAddressResult{}, false, errors.New("subnet runtime IPAM backend is not initialized")
	}
	v4, v6, mac, found := c.ipam.GetPodAddressByNic(podName, nicName, subnetName)
	return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}, found, nil
}

func (c *Controller) ExistingSubnetRuntimeIPAMOwner(ctx context.Context, podName, nicName, subnetName string) (SubnetRuntimeIPAMOwner, bool, error) {
	if err := ctx.Err(); err != nil {
		return SubnetRuntimeIPAMOwner{}, false, err
	}
	if c == nil || c.ipam == nil {
		return SubnetRuntimeIPAMOwner{}, false, errors.New("subnet runtime IPAM backend is not initialized")
	}
	owner, found := c.ipam.GetPodAddressOwner(podName, nicName, subnetName)
	return SubnetRuntimeIPAMOwner{Token: owner.Token, SubnetUID: owner.SubnetUID, Generation: owner.Generation, ResourceVersion: owner.ResourceVersion, WriterEpoch: owner.WriterEpoch}, found, nil
}

// ListSubnetRuntimeIPAMAddresses returns existing initialized allocations for
// one Subnet so runtime recovery can bootstrap durable ownership receipts.
func (c *Controller) ListSubnetRuntimeIPAMAddresses(ctx context.Context, subnetName string) ([]SubnetRuntimeIPAMAddressAllocation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || c.ipam == nil {
		return nil, errors.New("subnet runtime IPAM backend is not initialized")
	}
	allocations := c.ipam.ListSubnetAddressAllocations(subnetName)
	result := make([]SubnetRuntimeIPAMAddressAllocation, 0, len(allocations))
	querier := fmt.Sprintf(util.McastQuerierName, subnetName)
	for _, allocation := range allocations {
		vpc, hasSubnetSuffix := strings.CutSuffix(allocation.NICName, "-"+subnetName)
		isU2O := hasSubnetSuffix && allocation.PodName == fmt.Sprintf(util.U2OInterconnName, vpc, subnetName)
		isQuerier := allocation.PodName == querier && allocation.NICName == querier
		if !isU2O && !isQuerier {
			continue
		}
		result = append(result, SubnetRuntimeIPAMAddressAllocation{
			SubnetUID: allocation.SubnetUID,
			PodName:   allocation.PodName,
			NICName:   allocation.NICName,
			V4:        allocation.V4,
			V6:        allocation.V6,
			MAC:       allocation.MAC,
			Owner:     SubnetRuntimeIPAMOwner{Token: allocation.Owner.Token, SubnetUID: allocation.Owner.SubnetUID, Generation: allocation.Owner.Generation, ResourceVersion: allocation.Owner.ResourceVersion, WriterEpoch: allocation.Owner.WriterEpoch},
		})
	}
	return result, nil
}

func (c *Controller) ListSubnetRuntimeIPAMOwnedAddresses(ctx context.Context, subnetName string) ([]SubnetRuntimeIPAMAddressAllocation, error) {
	return c.ListSubnetRuntimeIPAMAddresses(ctx, subnetName)
}

// BindSubnetRuntimeIPAMIdentity records the current Subnet UID in initialized
// IPAM state and rejects same-name replacement ownership changes.
func (c *Controller) BindSubnetRuntimeIPAMIdentity(ctx context.Context, subnetName, uid string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.ipam == nil {
		return errors.New("subnet runtime IPAM backend is not initialized")
	}
	return c.ipam.BindSubnetUID(subnetName, uid)
}

func (c *Controller) AllocateSubnetRuntimeIPAMRandom(ctx context.Context, podName, nicName, subnetName, poolName string, skippedAddrs []string, checkConflict bool) (SubnetRuntimeIPAMAddressResult, error) {
	if err := ctx.Err(); err != nil {
		return SubnetRuntimeIPAMAddressResult{}, err
	}
	if c == nil || c.ipam == nil {
		return SubnetRuntimeIPAMAddressResult{}, errors.New("subnet runtime IPAM backend is not initialized")
	}
	v4, v6, mac, err := c.ipam.GetRandomAddress(podName, nicName, nil, subnetName, poolName, skippedAddrs, checkConflict)
	return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}, err
}

func (c *Controller) AllocateSubnetRuntimeIPAMRandomOwned(ctx context.Context, podName, nicName, subnetName, poolName string, skippedAddrs []string, checkConflict bool, owner SubnetRuntimeIPAMOwner) (SubnetRuntimeIPAMAddressResult, error) {
	if err := ctx.Err(); err != nil {
		return SubnetRuntimeIPAMAddressResult{}, err
	}
	if c == nil || c.ipam == nil {
		return SubnetRuntimeIPAMAddressResult{}, errors.New("subnet runtime IPAM backend is not initialized")
	}
	result := ipam.AllocationOwner{Token: owner.Token, SubnetUID: owner.SubnetUID, Generation: owner.Generation, ResourceVersion: owner.ResourceVersion, WriterEpoch: owner.WriterEpoch}
	var v4, v6, mac string
	err := c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		var err error
		v4, v6, mac, err = tx.GetRandomAddressOwned(podName, nicName, nil, subnetName, poolName, skippedAddrs, checkConflict, result)
		return err
	})
	return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}, err
}

func (c *Controller) AllocateSubnetRuntimeIPAMStatic(ctx context.Context, podName, nicName, requestedIP string, mac *string, subnetName string, checkConflict bool) (SubnetRuntimeIPAMAddressResult, error) {
	if err := ctx.Err(); err != nil {
		return SubnetRuntimeIPAMAddressResult{}, err
	}
	if c == nil || c.ipam == nil {
		return SubnetRuntimeIPAMAddressResult{}, errors.New("subnet runtime IPAM backend is not initialized")
	}
	v4, v6, resultMAC, err := c.ipam.GetStaticAddress(podName, nicName, requestedIP, mac, subnetName, checkConflict)
	return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: resultMAC}, err
}

func (c *Controller) AllocateSubnetRuntimeIPAMStaticOwned(ctx context.Context, podName, nicName, requestedIP string, mac *string, subnetName string, checkConflict bool, owner SubnetRuntimeIPAMOwner) (SubnetRuntimeIPAMAddressResult, error) {
	if err := ctx.Err(); err != nil {
		return SubnetRuntimeIPAMAddressResult{}, err
	}
	if c == nil || c.ipam == nil {
		return SubnetRuntimeIPAMAddressResult{}, errors.New("subnet runtime IPAM backend is not initialized")
	}
	result := ipam.AllocationOwner{Token: owner.Token, SubnetUID: owner.SubnetUID, Generation: owner.Generation, ResourceVersion: owner.ResourceVersion, WriterEpoch: owner.WriterEpoch}
	var v4, v6, resultMAC string
	err := c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		var err error
		v4, v6, resultMAC, err = tx.GetStaticAddressOwned(podName, nicName, requestedIP, mac, subnetName, checkConflict, result)
		return err
	})
	return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: resultMAC}, err
}

func (c *Controller) RestoreSubnetRuntimeAuxiliaryIP(ctx context.Context, subnet *kubeovnv1.Subnet, pod, nic string, address SubnetRuntimeIPAMAddressResult, owner SubnetRuntimeIPAMOwner) error {
	if c.ipam == nil || subnet.UID == "" || owner.SubnetUID != string(subnet.UID) || owner.Generation != subnet.Generation {
		return ipam.ErrAddressOwnershipChanged
	}
	ipAddress := util.GetStringIP(address.V4, address.V6)
	var statusIP, statusMAC string
	switch {
	case pod == fmt.Sprintf(util.U2OInterconnName, subnet.Spec.Vpc, subnet.Name) && nic == fmt.Sprintf("%s-%s", subnet.Spec.Vpc, subnet.Name):
		if subnet.Spec.U2OInterconnectionIP != "" && !matchesRequestedU2OIP(subnet.Spec.U2OInterconnectionIP, address.V4, address.V6) {
			return ipam.ErrAddressOwnershipChanged
		}
		statusIP, statusMAC = subnet.Status.U2OInterconnectionIP, subnet.Status.U2OInterconnectionMAC
	case pod == fmt.Sprintf(util.McastQuerierName, subnet.Name) && nic == pod:
		statusIP, statusMAC = subnet.Status.McastQuerierIP, subnet.Status.McastQuerierMAC
	default:
		return ipam.ErrAddressOwnershipChanged
	}
	published, err := c.config.KubeOvnClient.KubeovnV1().IPs().Get(ctx, pod, metav1.GetOptions{})
	switch {
	case k8serrors.IsNotFound(err):
		published = nil
	case err != nil:
		return err
	case !subnetOwnsAuxiliaryIP(subnet, published):
		return ipam.ErrAddressOwnershipChanged
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	wanted := ipam.AllocationOwner{Token: owner.Token, SubnetUID: owner.SubnetUID, Generation: owner.Generation, ResourceVersion: owner.ResourceVersion, WriterEpoch: owner.WriterEpoch}
	return c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		v4, v6, mac, found, err := tx.GetPodAddressByNic(pod, nic, subnet.Name)
		if err != nil {
			return err
		}
		if found && (SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}) != address {
			oldIP := util.GetStringIP(v4, v6)
			matchesStatus := oldIP == statusIP && (mac == statusMAC || statusMAC == "")
			matchesPublished := published != nil && oldIP == published.Spec.IPAddress && mac == published.Spec.MacAddress
			if !matchesStatus && !matchesPublished {
				return ipam.ErrAddressOwnershipChanged
			}
			if err := tx.ReleaseUnownedAddressByNicIfMatches(pod, nic, subnet.Name, v4, v6, mac); err != nil {
				return err
			}
		}
		v4, v6, mac, err = tx.GetStaticAddressOwned(pod, nic, ipAddress, &address.MAC, subnet.Name, true, wanted)
		if err != nil {
			return err
		}
		if (SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}) != address {
			return ipam.ErrAddressOwnershipChanged
		}
		return nil
	})
}

func (c *Controller) ReleaseSubnetRuntimeIPAMByNicIfMatches(ctx context.Context, podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.ipam == nil {
		return errors.New("subnet runtime IPAM backend is not initialized")
	}
	return c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		return tx.ReleaseAddressByNicIfMatches(podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC)
	})
}

func (c *Controller) ReleaseSubnetRuntimeIPAMByNicIfMatchesOwned(ctx context.Context, podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC string, owner SubnetRuntimeIPAMOwner) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.ipam == nil {
		return errors.New("subnet runtime IPAM backend is not initialized")
	}
	wanted := ipam.AllocationOwner{Token: owner.Token, SubnetUID: owner.SubnetUID, Generation: owner.Generation, ResourceVersion: owner.ResourceVersion, WriterEpoch: owner.WriterEpoch}
	return c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		return tx.ReleaseAddressByNicIfMatchesOwned(podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC, wanted)
	})
}

func (c *Controller) BindSubnetRuntimeIPAMOwnerIfUnowned(ctx context.Context, podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC string, owner SubnetRuntimeIPAMOwner) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.ipam == nil {
		return errors.New("subnet runtime IPAM backend is not initialized")
	}
	wanted := ipam.AllocationOwner{Token: owner.Token, SubnetUID: owner.SubnetUID, Generation: owner.Generation, ResourceVersion: owner.ResourceVersion, WriterEpoch: owner.WriterEpoch}
	return c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		return tx.BindAddressOwnerIfUnowned(podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC, wanted)
	})
}

func (c *Controller) RebindSubnetRuntimeIPAMOwner(ctx context.Context, podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC string, previous, replacement SubnetRuntimeIPAMOwner) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.ipam == nil {
		return errors.New("subnet runtime IPAM backend is not initialized")
	}
	oldOwner := ipam.AllocationOwner{Token: previous.Token, SubnetUID: previous.SubnetUID, Generation: previous.Generation, ResourceVersion: previous.ResourceVersion, WriterEpoch: previous.WriterEpoch}
	newOwner := ipam.AllocationOwner{Token: replacement.Token, SubnetUID: replacement.SubnetUID, Generation: replacement.Generation, ResourceVersion: replacement.ResourceVersion, WriterEpoch: replacement.WriterEpoch}
	return c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		return tx.RebindAddressOwnerIfMatches(podName, nicName, subnetName, expectedV4, expectedV6, expectedMAC, oldOwner, newOwner)
	})
}

func (c *Controller) ReleaseSubnetRuntimeIPAMByPod(ctx context.Context, podName, subnetName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.ipam == nil {
		return errors.New("subnet runtime IPAM backend is not initialized")
	}
	return c.ipam.WithTransactionContext(ctx, func(tx *ipam.Transaction) error {
		return tx.ReleaseAddressByPod(podName, subnetName)
	})
}

func (c *Controller) runSubnetRuntimeIPAMMutation(ctx context.Context, subnet *kubeovnv1.Subnet, operation SubnetRuntimeIPAMMutationOperation, apply func(context.Context) error) error {
	if apply == nil {
		return errors.New("subnet runtime IPAM mutation is nil")
	}
	if c.subnetRuntimeIPAMMutationWriter != nil {
		return c.subnetRuntimeIPAMMutationWriter(ctx, subnet, operation, apply)
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	return apply(ctx)
}

func (c *Controller) runSubnetRuntimeIPAMAddressMutation(ctx context.Context, subnet *kubeovnv1.Subnet, request SubnetRuntimeIPAMAddressRequest, apply func(context.Context) (SubnetRuntimeIPAMAddressResult, error)) (SubnetRuntimeIPAMAddressResult, error) {
	if apply == nil {
		return SubnetRuntimeIPAMAddressResult{}, errors.New("subnet runtime IPAM address mutation is nil")
	}
	if subnet != nil && c.subnetRuntimeIPAMAddressWriter != nil {
		return c.subnetRuntimeIPAMAddressWriter(ctx, subnet, request)
	}
	if subnet == nil {
		return apply(ctx)
	}
	var result SubnetRuntimeIPAMAddressResult
	err := c.runSubnetRuntimeIPAMMutation(ctx, subnet, request.Operation, func(ctx context.Context) error {
		var err error
		result, err = apply(ctx)
		return err
	})
	return result, err
}

func (c *Controller) releaseSubnetRuntimeIPAMByNic(ctx context.Context, subnet *kubeovnv1.Subnet, podName, nicName, subnetName string) error {
	_, err := c.runSubnetRuntimeIPAMAddressMutation(ctx, subnet, SubnetRuntimeIPAMAddressRequest{
		Operation:  SubnetRuntimeIPAMReleaseAddressOperation,
		SubnetName: subnetName,
		PodName:    podName,
		NICName:    nicName,
	}, func(context.Context) (SubnetRuntimeIPAMAddressResult, error) {
		c.ipam.ReleaseAddressByNic(podName, nicName, subnetName)
		return SubnetRuntimeIPAMAddressResult{}, nil
	})
	return err
}

func (c *Controller) releaseSubnetRuntimeIPAMByPod(ctx context.Context, subnet *kubeovnv1.Subnet, podName, subnetName string) error {
	_, err := c.runSubnetRuntimeIPAMAddressMutation(ctx, subnet, SubnetRuntimeIPAMAddressRequest{
		Operation:  SubnetRuntimeIPAMReleaseAddressOperation,
		SubnetName: subnetName,
		PodName:    podName,
	}, func(context.Context) (SubnetRuntimeIPAMAddressResult, error) {
		c.ipam.ReleaseAddressByPod(podName, subnetName)
		return SubnetRuntimeIPAMAddressResult{}, nil
	})
	return err
}

// SetSubnetRuntimeVirtualPortWriter installs the runtime admission hook for
// the dedicated virtual-port worker. Legacy mode leaves it unset.
func (c *Controller) SetSubnetRuntimeVirtualPortWriter(writer SubnetRuntimeVirtualPortWriter) error {
	if c == nil || writer == nil {
		return errors.New("subnet runtime virtual-port writer is not configured")
	}
	if c.subnetRuntimeVirtualPortWriter != nil {
		return errors.New("subnet runtime virtual-port writer is already configured")
	}
	c.subnetRuntimeVirtualPortWriter = writer
	return nil
}

func (c *Controller) checkSubnetRuntimeFence(ctx context.Context) error {
	if ctx == nil {
		return errors.New("subnet runtime context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil || c.subnetRuntimeFence == nil {
		return nil
	}
	return c.subnetRuntimeFence(ctx)
}

// RecoverSubnetRuntime verifies that the initialized domain backends are
// available before the runtime writer accepts its first request. IPAM and OVN
// are initialized before the runtime manager starts; a missing backend fails
// closed instead of allowing a partial writer to mutate API state.
func (c *Controller) RecoverSubnetRuntime(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if c == nil {
		return errors.New("subnet runtime domain backends are not initialized")
	}
	if ctx == nil {
		return errors.New("subnet runtime context is nil")
	}
	if err := c.waitForSubnetRuntimeRecovery(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if subnet == nil {
		return errors.New("subnet runtime recovery requires a Subnet")
	}
	if c.ipam == nil || c.OVNNbClient == nil {
		return errors.New("subnet runtime domain backends are not initialized")
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if !subnet.DeletionTimestamp.IsZero() {
		return nil
	}
	u2oName := fmt.Sprintf(util.U2OInterconnName, subnet.Spec.Vpc, subnet.Name)
	u2oNicName := fmt.Sprintf("%s-%s", subnet.Spec.Vpc, subnet.Name)
	// Startup may already have recovered a newer published tuple from its IP CR.
	_, _, _, hasU2OAddress := c.ipam.GetPodAddressByNic(u2oName, u2oNicName, subnet.Name)
	recoverU2OFromStatus := !hasU2OAddress && subnet.Status.U2OInterconnectionIP != ""
	var u2oMAC *string
	if recoverU2OFromStatus {
		if subnet.Status.U2OInterconnectionMAC != "" {
			u2oMAC = new(subnet.Status.U2OInterconnectionMAC)
		} else {
			lrp, err := c.OVNNbClient.GetLogicalRouterPort(u2oNicName, true)
			if err != nil {
				return fmt.Errorf("failed to recover subnet %s U2O router port: %w", subnet.Name, err)
			}
			if lrp == nil || lrp.MAC == "" {
				return fmt.Errorf("failed to recover subnet %s U2O router port: MAC is unavailable", subnet.Name)
			}
			u2oMAC = new(lrp.MAC)
		}
	}
	if err := c.runSubnetRuntimeIPAMMutation(ctx, subnet, SubnetRuntimeIPAMRegisterOperation, func(context.Context) error {
		if err := c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, subnet.Spec.ExcludeIps); err != nil {
			return err
		}
		if subnet.UID != "" {
			return c.ipam.BindSubnetUID(subnet.Name, string(subnet.UID))
		}
		return nil
	}); err != nil {
		return fmt.Errorf("failed to recover subnet %s in IPAM: %w", subnet.Name, err)
	}
	if recoverU2OFromStatus {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		if _, err := c.runSubnetRuntimeIPAMAddressMutation(ctx, subnet, SubnetRuntimeIPAMAddressRequest{
			Operation:     SubnetRuntimeIPAMAllocateAddressOperation,
			SubnetName:    subnet.Name,
			PodName:       u2oName,
			NICName:       u2oNicName,
			RequestedIP:   subnet.Status.U2OInterconnectionIP,
			MAC:           u2oMAC,
			CheckConflict: true,
		}, func(_ context.Context) (SubnetRuntimeIPAMAddressResult, error) {
			v4, v6, mac, err := c.ipam.GetStaticAddress(u2oName, u2oNicName, subnet.Status.U2OInterconnectionIP, u2oMAC, subnet.Name, true)
			return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}, err
		}); err != nil {
			return fmt.Errorf("failed to recover subnet %s U2O address: %w", subnet.Name, err)
		}
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	return nil
}

func (c *Controller) reconcileSubnetObject(ctx context.Context, cachedSubnet *kubeovnv1.Subnet) error {
	return c.reconcileSubnetObjectWithPhase(ctx, cachedSubnet, nil)
}

type subnetRuntimePhaseRunner func(context.Context, *kubeovnv1.Subnet, SubnetRuntimePhase, func(context.Context) error) error

func (c *Controller) reconcileSubnetObjectWithPhase(ctx context.Context, cachedSubnet *kubeovnv1.Subnet, phaseRunner subnetRuntimePhaseRunner) error {
	phase := func(current *kubeovnv1.Subnet, name SubnetRuntimePhase, operation func(context.Context) error) error {
		if phaseRunner == nil {
			return operation(ctx)
		}
		return phaseRunner(ctx, current, name, operation)
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	klog.V(3).Infof("handle add or update subnet %s", cachedSubnet.Name)
	subnet, err := c.formatSubnetWithContext(ctx, cachedSubnet)
	if err != nil {
		err := fmt.Errorf("failed to format subnet %s, %w", cachedSubnet.Name, err)
		klog.Error(err)
		return c.recordResourceError(cachedSubnet, "FormatSubnetFailed", err)
	}

	if err := c.validateSubnetForReconcile(ctx, subnet); err != nil {
		return err
	}
	if err = phase(subnet, SubnetRuntimeValidationPhase, func(ctx context.Context) error {
		return c.patchSubnetStatusWithContext(ctx, subnet, "ValidateLogicalSwitchSuccess", "")
	}); err != nil {
		klog.Error(err)
		return c.recordResourceError(subnet, "UpdateStatusFailed", err)
	}

	if err := phase(subnet, SubnetRuntimeIPAMPhase, func(ctx context.Context) error {
		return c.registerReconciledSubnetInIPAM(ctx, subnet)
	}); err != nil {
		klog.Error(err)
		return c.recordResourceError(subnet, "UpdateIPAMFailed", err)
	}
	if subnet.Spec.CIDRBlock != "" {
		// Available ranges come from IPAM, so write them after registration.
		updatedSubnet, err := c.calcSubnetStatusIPWithContext(ctx, subnet)
		if err != nil {
			klog.Errorf("calculate subnet %s used ip failed, %v", cachedSubnet.Name, err)
			return c.recordResourceError(subnet, "CalculateStatusFailed", err)
		}
		subnet = updatedSubnet
	} else {
		klog.Infof("registered mac-only subnet %s in IPAM (no cidrBlock, BYO-DHCP / external DHCP)", subnet.Name)
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}

	var updatedSubnet *kubeovnv1.Subnet
	var deleted bool
	if err := phase(subnet, SubnetRuntimeFinalizerPhase, func(ctx context.Context) error {
		var err error
		updatedSubnet, deleted, err = c.handleSubnetFinalizerWithContext(ctx, subnet)
		return err
	}); err != nil {
		klog.Errorf("handle subnet finalizer failed %v", err)
		return c.recordResourceError(subnet, "UpdateFinalizerFailed", err)
	}
	subnet = updatedSubnet
	if deleted || !subnet.DeletionTimestamp.IsZero() {
		return nil
	}

	if !isOvnSubnet(subnet) {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		return phase(subnet, SubnetRuntimeNonOVNStatusPhase, func(ctx context.Context) error {
			return c.finishNonOvnSubnetReconcile(ctx, subnet)
		})
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}

	var vpc *kubeovnv1.Vpc
	err = phase(subnet, SubnetRuntimeOVNPreparePhase, func(ctx context.Context) error {
		var err error
		vpc, err = c.prepareOvnSubnet(ctx, subnet)
		return err
	})
	if err != nil {
		return err
	}
	return phase(subnet, SubnetRuntimeOVNFinishPhase, func(ctx context.Context) error {
		return c.finishOvnSubnetReconcile(ctx, subnet, vpc)
	})
}

func (c *Controller) validateSubnetForReconcile(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	// A missing, conflicting or unprocessed VLAN must not prevent deletion.
	// Keep the IP usage refresh and finalizer checks below for occupied subnets.
	var err error
	if subnet.DeletionTimestamp.IsZero() {
		err = c.validateSubnetVlan(subnet)
	}
	if err != nil {
		if errors.Is(err, errVlanNotReady) {
			// vlan hasn't been processed yet, requeue silently without
			// marking the subnet as failed
			klog.Infof("deferring subnet %s: %v", subnet.Name, err)
			return err
		}
		err = fmt.Errorf("failed to validate vlan for subnet %s, %w", subnet.Name, err)
		klog.Error(err)
		if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "ValidateSubnetVlanFailed", err.Error()); patchErr != nil {
			klog.Error(patchErr)
			return c.recordResourceError(subnet, "UpdateStatusFailed", patchErr)
		}
		return err
	}

	if err := util.ValidateSubnet(*subnet); err != nil {
		klog.Errorf("failed to validate subnet %s, %v", subnet.Name, err)
		if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "ValidateLogicalSwitchFailed", err.Error()); patchErr != nil {
			klog.Error(patchErr)
			return c.recordResourceError(subnet, "UpdateStatusFailed", patchErr)
		}
		return err
	}
	return nil
}

func (c *Controller) registerReconciledSubnetInIPAM(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	return c.runSubnetRuntimeIPAMMutation(ctx, subnet, SubnetRuntimeIPAMRegisterOperation, func(context.Context) error {
		// A mac-only subnet still tracks allocations for garbage collection.
		if subnet.Spec.CIDRBlock == "" {
			return c.ipam.AddOrUpdateSubnet(subnet.Name, "", "", nil)
		}
		return c.ipam.AddOrUpdateSubnet(subnet.Name, subnet.Spec.CIDRBlock, subnet.Spec.Gateway, subnet.Spec.ExcludeIps)
	})
}

func (c *Controller) finishNonOvnSubnetReconcile(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	// subnet provider is not ovn, and vpc is empty, should not reconcile
	if err := c.patchSubnetStatusWithContext(ctx, subnet, "SetNonOvnSubnetSuccess", ""); err != nil {
		klog.Error(err)
		return c.recordResourceError(subnet, "UpdateStatusFailed", err)
	}

	subnet.Status.EnsureStandardConditions()
	klog.Infof("non ovn subnet %s is ready", subnet.Name)
	c.recordResourceEvent(subnet, v1.EventTypeNormal, "ReconcileSuccess", fmt.Sprintf("Subnet %s reconciled successfully", subnet.Name))
	return nil
}

func (c *Controller) prepareOvnSubnet(ctx context.Context, subnet *kubeovnv1.Subnet) (*kubeovnv1.Vpc, error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return nil, err
	}
	// This validate should be processed after isOvnSubnet, since maybe there's no vpc for subnet not managed by kube-ovn
	vpc, err := c.validateVpcBySubnet(subnet)
	if err != nil {
		klog.Errorf("failed to get subnet's vpc '%s', %v", subnet.Spec.Vpc, err)
		return nil, c.recordResourceError(subnet, "ValidateVpcFailed", err)
	}
	_, isMcastQuerierChanged, err := c.reconcileSubnetSpecialIPsWithContext(ctx, subnet)
	if err != nil {
		klog.Errorf("failed to reconcile subnet %s Custom IPs %v", subnet.Name, err)
		return nil, c.recordResourceError(subnet, "ReconcileSpecialIPsFailed", err)
	}

	needRouter := subnet.Spec.Vlan == "" || subnet.Spec.LogicalGateway ||
		(subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection)
	// 1. overlay subnet, should add lrp, lrp ip is subnet gw
	// 2. underlay subnet use logical gw, should add lrp, lrp ip is subnet gw
	randomAllocateGW := !subnet.Spec.LogicalGateway && vpc.Spec.EnableExternal && subnet.Name == c.config.ExternalGatewaySwitch
	// 3. underlay subnet use physical gw, vpc has eip, lrp managed in vpc process, lrp ip is random allocation, not subnet gw

	gateway := subnet.Spec.Gateway
	var gatewayMAC string
	if subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection {
		gateway = subnet.Status.U2OInterconnectionIP
		gatewayMAC = subnet.Status.U2OInterconnectionMAC
	}

	if err := c.clearOldU2OResource(subnet); err != nil {
		klog.Errorf("clear subnet %s old u2o resource failed: %v", subnet.Name, err)
		return nil, c.recordResourceError(subnet, "ClearU2OResourcesFailed", err)
	}

	// Lock VPC to prevent CIDR conflict between concurrent subnet creations in the same VPC
	if err := func() error {
		c.vpcKeyMutex.LockKey(subnet.Spec.Vpc)
		defer func() { _ = c.vpcKeyMutex.UnlockKey(subnet.Spec.Vpc) }()

		if err := c.checkSubnetConflictWithContext(ctx, subnet); err != nil {
			klog.Errorf("failed to check subnet %s, %v", subnet.Name, err)
			return err
		}
		// create or update logical switch
		if err := c.OVNNbClient.CreateLogicalSwitch(subnet.Name, vpc.Status.Router, subnet.Spec.CIDRBlock, gateway, gatewayMAC, needRouter, randomAllocateGW); err != nil {
			klog.Errorf("create logical switch %s: %v", subnet.Name, err)
			return err
		}
		return nil
	}(); err != nil {
		return nil, c.recordResourceError(subnet, "CreateLogicalSwitchFailed", err)
	}

	if needRouter {
		routerPortName := ovs.LogicalRouterPortName(vpc.Status.Router, subnet.Name)
		if err := c.recordSubnetGatewayMACWithContext(ctx, subnet, routerPortName); err != nil {
			return nil, c.recordResourceError(subnet, "UpdateGatewayMACStatusFailed", err)
		}
	}

	if isMcastQuerierChanged {
		if err := c.handleMcastQuerierChange(subnet); err != nil {
			klog.Errorf("failed to handle mcast querier IP change for subnet %s: %v", subnet.Name, err)
			return nil, c.recordResourceError(subnet, "UpdateMcastQuerierFailed", err)
		}
	}

	subnet.Status.EnsureStandardConditions()
	if err := c.updateSubnetDHCPOption(ctx, subnet, needRouter); err != nil {
		klog.Errorf("failed to update subnet %s dhcpOptions: %v", subnet.Name, err)
		return nil, c.recordResourceError(subnet, "UpdateDHCPOptionsFailed", err)
	}
	if err := c.updateSubnetLoadBalancersWithContext(ctx, subnet, vpc); err != nil {
		return nil, err
	}
	return vpc, nil
}

func (c *Controller) updateSubnetLoadBalancers(subnet *kubeovnv1.Subnet, vpc *kubeovnv1.Vpc) error {
	return c.updateSubnetLoadBalancersWithContext(context.Background(), subnet, vpc)
}

func (c *Controller) updateSubnetLoadBalancersWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, vpc *kubeovnv1.Vpc) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if !c.config.EnableOvnLB || subnet.Name == c.config.NodeSwitch {
		return nil
	}
	lbs, err := c.serviceScopedLoadBalancerNamesForVPC(vpc.Name)
	if err != nil {
		return c.recordResourceError(subnet, "ListServiceLoadBalancersFailed", err)
	}
	// NodePort LBs need an atomic Service reconcile to attach their ingress
	// guards at the same time. The generic attachment path excludes them.
	c.enqueueTrafficDistributionServices()
	if subnetEnablesServiceLB(subnet, c.config.EnableOvnLB) {
		if lbErr := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(subnet.Name, ovsdb.MutateOperationInsert, lbs...); lbErr != nil {
			klog.Error(lbErr)
			if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "AddLbToLogicalSwitchFailed", lbErr.Error()); patchErr != nil {
				klog.Error(patchErr)
				return c.recordResourceError(subnet, "UpdateStatusFailed", errors.Join(lbErr, patchErr))
			}
			return lbErr
		}
		return nil
	}
	if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(subnet.Name, ovsdb.MutateOperationDelete, lbs...); err != nil {
		klog.Errorf("remove load-balancer from subnet %s failed: %v", subnet.Name, err)
		return c.recordResourceError(subnet, "RemoveLbFromLogicalSwitchFailed", err)
	}
	return nil
}

func (c *Controller) finishOvnSubnetReconcile(ctx context.Context, subnet *kubeovnv1.Subnet, vpc *kubeovnv1.Vpc) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if err := c.reconcileSubnetWithContext(ctx, subnet); err != nil {
		klog.Errorf("reconcile subnet for %s failed, %v", subnet.Name, err)
		return c.recordResourceError(subnet, "ReconcileSubnetFailed", err)
	}

	subnet.Status.U2OInterconnectionVPC = ""
	if subnet.Spec.U2OInterconnection {
		subnet.Status.U2OInterconnectionVPC = vpc.Status.Router
	}

	if err := c.updateNatOutgoingPolicyRulesStatus(subnet); err != nil {
		klog.Errorf("failed to update NAT outgoing policy status for subnet %s: %v", subnet.Name, err)
		return c.recordResourceError(subnet, "UpdateNatOutgoingPolicyStatusFailed", err)
	}

	if err := c.reconcileSubnetBaseACLsWithContext(ctx, subnet, vpc.Status.Router); err != nil {
		return err
	}

	allowEWTraffic := subnet.Spec.AllowEWTraffic && !subnet.Spec.Routed
	subnetAcls := subnet.Spec.Acls
	if subnet.Spec.Routed {
		// Routed mode installs an allow-list / default-deny policy that must
		// not be overridden by Spec.Acls (also rejected in ValidateSubnet).
		subnetAcls = nil
	}
	if aclErr := c.OVNNbClient.UpdateLogicalSwitchACL(subnet.Name, subnet.Spec.CIDRBlock, subnetAcls, allowEWTraffic); aclErr != nil {
		klog.Error(aclErr)
		if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "SetLogicalSwitchAclsFailed", aclErr.Error()); patchErr != nil {
			klog.Error(patchErr)
			return c.recordResourceError(subnet, "UpdateStatusFailed", errors.Join(aclErr, patchErr))
		}
		return aclErr
	}

	c.updateVpcStatusQueue.Add(subnet.Spec.Vpc)

	ippools, err := c.ippoolLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list ippools: %v", err)
		return c.recordResourceError(subnet, "ListIPPoolsFailed", err)
	}

	for _, p := range ippools {
		if p.Spec.Subnet == subnet.Name {
			c.addOrUpdateIPPoolQueue.Add(p.Name)
		}
	}

	c.recordResourceEvent(subnet, v1.EventTypeNormal, "ReconcileSuccess", fmt.Sprintf("Subnet %s reconciled successfully", subnet.Name))
	return nil
}

func (c *Controller) reconcileSubnetBaseACLsWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, router string) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	switch {
	case subnet.Spec.Routed:
		gateway := subnet.Spec.Gateway
		if subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection {
			gateway = subnet.Status.U2OInterconnectionIP
		}
		routerPortName := ovs.LogicalRouterPortName(router, subnet.Name)
		lrp, lrpErr := c.OVNNbClient.GetLogicalRouterPort(routerPortName, false)
		if lrpErr != nil {
			klog.Error(lrpErr)
			if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "SetRoutedLogicalSwitchFailed", lrpErr.Error()); patchErr != nil {
				klog.Error(patchErr)
				return errors.Join(lrpErr, c.recordResourceError(subnet, "UpdateStatusFailed", patchErr))
			}
			return lrpErr
		}
		if routedErr := c.OVNNbClient.SetLogicalSwitchRouted(subnet.Name, router, subnet.Spec.CIDRBlock, gateway, lrp.MAC, c.config.NodeSwitchCIDR, subnet.Spec.AllowSubnets, subnet.Spec.Private); routedErr != nil {
			klog.Error(routedErr)
			if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "SetRoutedLogicalSwitchFailed", routedErr.Error()); patchErr != nil {
				klog.Error(patchErr)
				return errors.Join(routedErr, c.recordResourceError(subnet, "UpdateStatusFailed", patchErr))
			}
			return routedErr
		}
		if err := c.patchSubnetStatusWithContext(ctx, subnet, "SetRoutedLogicalSwitchSuccess", ""); err != nil {
			return c.recordResourceError(subnet, "UpdateStatusFailed", err)
		}
		return nil
	case subnet.Spec.Private:
		if privErr := c.OVNNbClient.SetLogicalSwitchPrivate(subnet.Name, subnet.Spec.CIDRBlock, c.config.NodeSwitchCIDR, subnet.Spec.AllowSubnets); privErr != nil {
			klog.Error(privErr)
			if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "SetPrivateLogicalSwitchFailed", privErr.Error()); patchErr != nil {
				klog.Error(patchErr)
				return errors.Join(privErr, c.recordResourceError(subnet, "UpdateStatusFailed", patchErr))
			}
			return privErr
		}
		if err := c.patchSubnetStatusWithContext(ctx, subnet, "SetPrivateLogicalSwitchSuccess", ""); err != nil {
			return c.recordResourceError(subnet, "UpdateStatusFailed", err)
		}
		return nil
	default:
		if aclErr := c.OVNNbClient.DeleteAcls(subnet.Name, logicalSwitchKey, "", nil); aclErr != nil {
			klog.Error(aclErr)
			if patchErr := c.patchSubnetStatusWithContext(ctx, subnet, "ResetLogicalSwitchAclFailed", aclErr.Error()); patchErr != nil {
				klog.Error(patchErr)
				return errors.Join(aclErr, c.recordResourceError(subnet, "UpdateStatusFailed", patchErr))
			}
			return aclErr
		}
		if err := c.patchSubnetStatusWithContext(ctx, subnet, "ResetLogicalSwitchAclSuccess", ""); err != nil {
			return c.recordResourceError(subnet, "UpdateStatusFailed", err)
		}
		return nil
	}
}

func (c *Controller) handleDeleteLogicalSwitch(key string, routerPortNames ...string) error {
	return c.handleDeleteLogicalSwitchWithContext(context.Background(), key, routerPortNames...)
}

func (c *Controller) handleDeleteLogicalSwitchWithContext(ctx context.Context, key string, routerPortNames ...string) (err error) {
	return c.handleDeleteLogicalSwitchForSubnetWithContext(ctx, nil, key, routerPortNames...)
}

func (c *Controller) handleDeleteLogicalSwitchForSubnetWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, key string, routerPortNames ...string) (err error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	deleteSubnet := func(context.Context) error {
		c.ipam.DeleteSubnet(key)
		return nil
	}
	if subnet != nil {
		if err := c.runSubnetRuntimeIPAMMutation(ctx, subnet, SubnetRuntimeIPAMDeleteOperation, deleteSubnet); err != nil {
			return err
		}
	} else {
		if err := deleteSubnet(ctx); err != nil {
			return err
		}
	}

	exist, err := c.OVNNbClient.LogicalSwitchExists(key)
	if err != nil {
		klog.Errorf("check logical switch %s exist: %v", key, err)
		return err
	}

	// not found, skip
	if !exist && len(routerPortNames) == 0 {
		return nil
	}

	if err = c.OVNNbClient.DeleteLogicalSwitchResources(key, kubeovnv1.ProtocolDual, routerPortNames...); err != nil {
		klog.Errorf("delete logical switch %s: %v", key, err)
		return err
	}

	nss, err := c.namespacesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list namespaces, %v", err)
		return err
	}

	// re-annotate namespace
	for _, ns := range nss {
		annotations := ns.GetAnnotations()
		if annotations == nil {
			continue
		}

		if slices.Contains(strings.Split(annotations[util.LogicalSwitchAnnotation], ","), key) {
			c.enqueueAddNamespace(ns)
		}
	}

	return c.delLocalnet(key)
}

func (c *Controller) handleDeleteSubnet(subnet *kubeovnv1.Subnet) (err error) {
	return c.handleDeleteSubnetWithContext(context.Background(), subnet, false)
}

// handleDeleteSubnetWithContext is the context-aware deletion path used by
// the fenced runtime writer. The legacy queue keeps the wrapper above, while
// runtime deletion rechecks cancellation and durable ownership before each
// externally visible side effect.
func (c *Controller) handleDeleteSubnetWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, runtimeWriter bool) (err error) {
	c.subnetKeyMutex.LockKey(subnet.Name)
	defer func() {
		if unlockErr := c.subnetKeyMutex.UnlockKey(subnet.Name); unlockErr != nil {
			klog.Errorf("failed to unlock Subnet %s: %v", subnet.Name, unlockErr)
		}
	}()
	checkDeleteTarget := func() error { return c.checkSubnetDeleteTarget(ctx, subnet, runtimeWriter) }
	if !runtimeWriter {
		live, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Get(ctx, subnet.Name, metav1.GetOptions{})
		if err != nil && !k8serrors.IsNotFound(err) {
			return err
		}
		if err == nil && live.UID != subnet.UID {
			return c.deleteSubnetRoutesWithReplacement(subnet, live)
		}
	}
	if err := checkDeleteTarget(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = c.recordResourceError(subnet, "DeleteFailed", fmt.Errorf("failed to delete subnet %s: %w", subnet.Name, err))
		}
	}()

	c.updateVpcStatusQueue.Add(subnet.Spec.Vpc)
	klog.Infof("delete u2o interconnection policy route for subnet %s", subnet.Name)
	if err := checkDeleteTarget(); err != nil {
		return err
	}
	if err := c.deletePolicyRouteForU2OInterconn(subnet); err != nil {
		klog.Errorf("failed to delete policy route for underlay to overlay subnet interconnection %s, %v", subnet.Name, err)
		return err
	}
	ownership, err := c.routeOwnershipForLiveSuccessors(subnet)
	if err != nil {
		klog.Errorf("failed to check successor subnet for %s, %v", subnet.Name, err)
		return err
	}
	if subnet.Spec.Vpc != c.config.ClusterRouter {
		if err := checkDeleteTarget(); err != nil {
			return err
		}
		if err := c.deleteStaticRouteForU2OInterconnExcept(subnet, ownership.staticV4, ownership.staticV6); err != nil {
			klog.Errorf("failed to delete static route for underlay to overlay subnet interconnection %s, %v", subnet.Name, err)
			return err
		}
	}

	u2oInterconnName := fmt.Sprintf(util.U2OInterconnName, subnet.Spec.Vpc, subnet.Name)
	u2oInterconnLrpName := fmt.Sprintf("%s-%s", subnet.Spec.Vpc, subnet.Name)
	if err := checkDeleteTarget(); err != nil {
		return err
	}
	if err := c.deleteSubnetAuxiliaryIP(ctx, subnet, u2oInterconnName, runtimeWriter); err != nil {
		return err
	}
	if err := checkDeleteTarget(); err != nil {
		return err
	}
	if err := c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, u2oInterconnName, u2oInterconnLrpName, subnet.Name); err != nil {
		return err
	}

	if subnet.Spec.Vpc != c.config.ClusterRouter {
		if err := checkDeleteTarget(); err != nil {
			return err
		}
		if err := c.deleteCustomVPCPolicyRoutesForSubnetExcept(subnet, ownership.policyV4, ownership.policyV6); err != nil {
			klog.Errorf("failed to delete custom vpc routes subnet %s, %v", subnet.Name, err)
			return err
		}
	}

	if subnet.Spec.Vlan == "" {
		if err := checkDeleteTarget(); err != nil {
			return err
		}
		if _, _, err := c.syncU2OOverlayCIDRsAddressSet(subnet.Spec.Vpc, subnet.Name); err != nil {
			klog.Errorf("failed to sync u2o overlay cidrs after deleting subnet %s, %v", subnet.Name, err)
			return err
		}
	}

	klog.Infof("delete policy route for %s subnet %s", subnet.Spec.GatewayType, subnet.Name)
	if err := checkDeleteTarget(); err != nil {
		return err
	}
	if err := c.deletePolicyRouteByGatewayType(subnet, subnet.Spec.GatewayType, true); err != nil {
		klog.Errorf("failed to delete policy route for overlay subnet %s, %v", subnet.Name, err)
		return err
	}

	if err := c.deleteSubnetSwitchAndVlanMembership(ctx, subnet, checkDeleteTarget); err != nil {
		return err
	}
	c.recordResourceEvent(subnet, v1.EventTypeNormal, "DeleteSuccess", fmt.Sprintf("Subnet %s deleted successfully", subnet.Name))
	return nil
}

func (c *Controller) checkSubnetDeleteTarget(ctx context.Context, subnet *kubeovnv1.Subnet, runtimeWriter bool) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	live, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Get(ctx, subnet.Name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !runtimeWriter && live.UID == subnet.UID {
		return nil
	}
	return validateSubnetRuntimeDeleteTarget(subnet, live)
}

func (c *Controller) deleteSubnetSwitchAndVlanMembership(ctx context.Context, subnet *kubeovnv1.Subnet, checkDeleteTarget func() error) error {
	var router string
	vpc, err := c.vpcsLister.Get(subnet.Spec.Vpc)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			klog.Errorf("get vpc %s: %v", subnet.Spec.Vpc, err)
			return err
		}
		router = c.config.ClusterRouter
	} else {
		router = vpc.Status.Router
	}

	lrpName := fmt.Sprintf("%s-%s", router, subnet.Name)
	if err := checkDeleteTarget(); err != nil {
		return err
	}
	if err := c.handleDeleteLogicalSwitchForSubnetWithContext(ctx, subnet, subnet.Name, lrpName); err != nil {
		klog.Errorf("failed to delete logical switch %s resources: %v", subnet.Name, err)
		return err
	}

	vlans, err := c.vlansLister.List(labels.Everything())
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to list vlans: %v", err)
		return err
	}

	for _, vlan := range vlans {
		if err := checkDeleteTarget(); err != nil {
			return err
		}
		if err := c.updateVlanStatusForSubnetDeletionWithContext(ctx, vlan, subnet.Name); err != nil {
			klog.Error(err)
			return err
		}
	}

	return nil
}

// A legacy tombstone can retire its custom VPC routes after name reuse.
// Named resources still belong to the replacement's reconcile.
func (c *Controller) deleteSubnetRoutesWithReplacement(subnet, replacement *kubeovnv1.Subnet) error {
	if subnet.Spec.Vpc == c.config.ClusterRouter {
		return nil
	}
	others, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		return err
	}
	others = slices.DeleteFunc(others, func(candidate *kubeovnv1.Subnet) bool { return candidate.Name == replacement.Name })
	ownership := subnetRouteOwnershipForLiveSuccessors(subnet, append(others, replacement))
	if err := c.deleteStaticRouteForU2OInterconnExcept(subnet, ownership.staticV4, ownership.staticV6); err != nil {
		return err
	}
	return c.deleteCustomVPCPolicyRoutesForSubnetExcept(subnet, ownership.policyV4, ownership.policyV6)
}

func (c *Controller) updateVlanStatusForSubnetDeletionWithContext(ctx context.Context, vlan *kubeovnv1.Vlan, subnet string) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if !slices.Contains(vlan.Status.Subnets, subnet) {
		return nil
	}

	newVlan := vlan.DeepCopy()
	newVlan.Status.Subnets = util.RemoveString(newVlan.Status.Subnets, subnet)
	_, err := c.config.KubeOvnClient.KubeovnV1().Vlans().UpdateStatus(ctx, newVlan, metav1.UpdateOptions{})
	if err != nil {
		klog.Errorf("failed to update status of vlan %s: %v", vlan.Name, err)
		return err
	}

	return nil
}

func (c *Controller) reconcileSubnetWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if err := c.reconcileNamespaces(subnet); err != nil {
		klog.Errorf("reconcile namespaces for subnet %s failed, %v", subnet.Name, err)
		return err
	}

	if err := c.reconcileRouteTableForSubnet(subnet); err != nil {
		klog.Errorf("reconcile route table for subnet %s failed, %v", subnet.Name, err)
		return err
	}

	if subnet.Spec.Vpc == c.config.ClusterRouter {
		if err := c.reconcileOvnDefaultVpcRouteWithContext(ctx, subnet); err != nil {
			klog.Errorf("reconcile default vpc ovn route for subnet %s failed: %v", subnet.Name, err)
			return err
		}
	} else if err := c.reconcileCustomVpcStaticRoute(subnet); err != nil {
		klog.Errorf("reconcile custom vpc ovn route for subnet %s failed: %v", subnet.Name, err)
		return err
	}

	if subnet.Spec.Vlan == "" {
		if _, _, err := c.syncU2OOverlayCIDRsAddressSet(subnet.Spec.Vpc, ""); err != nil {
			klog.Errorf("sync u2o overlay cidrs for subnet %s failed: %v", subnet.Name, err)
			return err
		}
	}

	if err := c.reconcileVlanWithContext(ctx, subnet); err != nil {
		klog.Errorf("reconcile vlan for subnet %s failed, %v", subnet.Name, err)
		return err
	}

	if err := c.reconcileVips(subnet); err != nil {
		klog.Errorf("reconcile vips for subnet %s failed, %v", subnet.Name, err)
		return err
	}
	return nil
}

func (c *Controller) reconcileVips(subnet *kubeovnv1.Subnet) error {
	// VIP virtual-port reconciliation is an OVN write phase of the runtime
	// Subnet writer. Keep direct callers fenced as well as the enclosing domain
	// wrapper so a lost Lease cannot start a new OVN read/write sequence.
	if err := c.checkSubnetRuntimeFence(context.Background()); err != nil {
		return err
	}
	/* get all virtual port belongs to this logical switch */
	lsps, err := c.OVNNbClient.ListLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: subnet.Name}, func(lsp *ovnnb.LogicalSwitchPort) bool {
		return lsp.Type == "virtual"
	})
	if err != nil {
		klog.Errorf("failed to find virtual port for subnet %s: %v", subnet.Name, err)
		return err
	}

	/* filter all invalid virtual port */
	existVips := make(map[string]string) // key is vip, value is port name
	validVips := make(set.Set[string])
	virtualPortPrefix := subnet.Name + "-vip-"
	for _, lsp := range lsps {
		// only the ports CreateVirtualLogicalSwitchPorts made for subnet.Spec.Vips; a Vip CR's
		// virtual ports (vip:<name>:ipv4/ipv6) belong to the vip controller
		vip, ok := strings.CutPrefix(lsp.Name, virtualPortPrefix)
		if !ok {
			continue
		}

		if net.ParseIP(vip) == nil {
			continue // ignore invalid vip
		}

		existVips[vip] = lsp.Name
		if lsp.Options["virtual-ip"] != vip {
			continue // recreate ports with stale or missing virtual-ip options
		}
		validVips[vip] = struct{}{}
	}

	/* filter virtual port to be added and old virtual port to be deleted */
	var newVips []string
	for _, vip := range subnet.Spec.Vips {
		if _, ok := validVips[vip]; !ok {
			// new virtual port to be added
			newVips = append(newVips, vip)
		} else {
			// delete old virtual port that do not need to be deleted
			delete(existVips, vip)
		}
	}

	// delete old virtual ports
	for _, lspName := range existVips {
		if err = c.checkSubnetRuntimeFence(context.Background()); err != nil {
			return err
		}
		if err = c.OVNNbClient.DeleteLogicalSwitchPort(lspName); err != nil {
			klog.Errorf("delete virtual port %s lspName from logical switch %s: %v", lspName, subnet.Name, err)
			return err
		}
	}

	// add new virtual port
	if err = c.checkSubnetRuntimeFence(context.Background()); err != nil {
		return err
	}
	if err = c.OVNNbClient.CreateVirtualLogicalSwitchPorts(subnet.Name, newVips...); err != nil {
		klog.Errorf("create virtual port with vips %v from logical switch %s: %v", newVips, subnet.Name, err)
		return err
	}

	c.syncVirtualPortsQueue.Add(subnet.Name)
	return nil
}

func (c *Controller) syncVirtualPort(key string) error {
	// syncVirtualPort runs on a dedicated worker because VIP parent updates can
	// arrive after the Subnet reconcile has queued them. In subnet-writer mode
	// the runtime installer replaces the lister path with a fresh API snapshot
	// before it reaches this backend operation.
	ctx := context.Background()
	if c.subnetRuntimeVirtualPortWriter != nil {
		return c.subnetRuntimeVirtualPortWriter(ctx, key)
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	subnet, err := c.subnetsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get subnet %s, %v", key, err)
		return err
	}
	return c.syncVirtualPortForSubnet(ctx, subnet)
}

// SyncSubnetVirtualPort applies the queued virtual-port parent update after
// the runtime writer has authorized a fresh API snapshot. It is the only
// backend entry used by the runtime virtual-port hook.
func (c *Controller) SyncSubnetVirtualPort(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if ctx == nil {
		return errors.New("subnet virtual-port context is nil")
	}
	if subnet == nil {
		return errors.New("subnet virtual-port Subnet is nil")
	}
	if err := c.waitForSubnetRuntimeRecovery(ctx); err != nil {
		return err
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if c.config == nil || c.config.KubeOvnClient == nil {
		return errors.New("subnet runtime API client is not configured")
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	live, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Get(readCtx, subnet.Name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := validateSubnetRuntimeVirtualPortSnapshot(subnet, live); err != nil {
		return err
	}
	if !live.DeletionTimestamp.IsZero() {
		return nil
	}
	return c.syncVirtualPortForSubnet(readCtx, live)
}

func validateSubnetRuntimeVirtualPortSnapshot(expected, current *kubeovnv1.Subnet) error {
	if expected == nil || current == nil {
		return errors.New("subnet virtual-port snapshot is nil")
	}
	if expected.Name != current.Name || expected.UID != current.UID || expected.Generation != current.Generation ||
		expected.ResourceVersion != current.ResourceVersion || !reflect.DeepEqual(expected.Spec, current.Spec) ||
		(!expected.DeletionTimestamp.IsZero()) != (!current.DeletionTimestamp.IsZero()) {
		return k8serrors.NewConflict(
			schema.GroupResource{Group: kubeovnv1.SchemeGroupVersion.Group, Resource: "subnets"},
			expected.Name,
			errors.New("subnet changed since the virtual-port snapshot"),
		)
	}
	return nil
}

func (c *Controller) syncVirtualPortForSubnet(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if len(subnet.Spec.Vips) == 0 {
		return nil
	}

	externalIDs := map[string]string{
		logicalSwitchKey: subnet.Name,
		"attach-vips":    "true",
	}

	lsps, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(true, externalIDs)
	if err != nil {
		klog.Errorf("list logical switch %s ports: %v", subnet.Name, err)
		return err
	}

	for _, vip := range subnet.Spec.Vips {
		if !util.CIDRContainIP(subnet.Spec.CIDRBlock, vip) {
			klog.Errorf("vip %s is out of range to subnet %s", vip, subnet.Name)
			continue
		}

		var virtualParents []string
		for _, lsp := range lsps {
			vips, ok := lsp.ExternalIDs["vips"]
			if !ok {
				continue // ignore vips which is empty
			}

			if slices.Contains(strings.Split(vips, ","), vip) {
				virtualParents = append(virtualParents, lsp.Name)
			}
		}

		// logical switch port has no valid vip
		if len(virtualParents) == 0 {
			continue
		}

		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		if err = c.OVNNbClient.SetLogicalSwitchPortVirtualParents(subnet.Name, strings.Join(virtualParents, ","), vip); err != nil {
			klog.Errorf("set vip %s virtual parents %v: %v", vip, virtualParents, err)
			return err
		}
	}

	return nil
}

func (c *Controller) reconcileNamespaces(subnet *kubeovnv1.Subnet) error {
	var (
		namespaces []*v1.Namespace
		err        error
	)

	// 1. get all namespaces should be updated
	expectNss, err := c.getNamespacesBySelector(subnet.Spec.NamespaceSelectors)
	if err != nil {
		klog.Errorf("failed to list namespaces by selector, %v", err)
		return err
	}
	for _, ns := range subnet.Spec.Namespaces {
		if !slices.Contains(expectNss, ns) {
			expectNss = append(expectNss, ns)
		}
	}

	// 2. update namespaces
	for _, expectNs := range expectNss {
		checkNs, err := c.namespacesLister.Get(expectNs)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			klog.Error(err)
			return err
		}
		if checkNs.Annotations != nil && slices.Contains(strings.Split(checkNs.Annotations[util.LogicalSwitchAnnotation], ","), subnet.Name) {
			// when subnet cidr changed, the ns annotation with the subnet should be updated
			if !slices.Contains(strings.Split(checkNs.Annotations[util.CidrAnnotation], ";"), subnet.Spec.CIDRBlock) {
				c.addNamespaceQueue.Add(checkNs.Name)
			}
			continue
		}
		c.addNamespaceQueue.Add(expectNs)
	}

	// 3. update unbind namespace annotation
	if namespaces, err = c.namespacesLister.List(labels.Everything()); err != nil {
		klog.Errorf("failed to list namespaces, %v", err)
		return err
	}

	for _, ns := range namespaces {
		if ns.Annotations != nil && slices.Contains(strings.Split(ns.Annotations[util.LogicalSwitchAnnotation], ","), subnet.Name) {
			if slices.Contains(expectNss, ns.Name) {
				continue
			}
			// ns deleted from subnet.Spec.Namespaces or subnet delete namespaceSelectors which match the checked namespace
			c.addNamespaceQueue.Add(ns.Name)
		}
	}

	return nil
}

func (c *Controller) getNamespacesBySelector(nsSelectors []metav1.LabelSelector) ([]string, error) {
	var expectNss []string
	for _, nsSelector := range nsSelectors {
		matchSelector, err := metav1.LabelSelectorAsSelector(&nsSelector)
		if err != nil {
			klog.Errorf("failed to convert label selector, %v", err)
			return expectNss, err
		}

		nss, err := c.namespacesLister.List(matchSelector)
		if err != nil {
			klog.Errorf("failed to list namespaces by selector, %v", err)
			return expectNss, err
		}
		for _, ns := range nss {
			expectNss = append(expectNss, ns.Name)
		}
	}
	return expectNss, nil
}

func (c *Controller) reconcileDistributedSubnetRouteInDefaultVpc(subnet *kubeovnv1.Subnet) error {
	return c.reconcileDistributedSubnetRouteInDefaultVpcWithContext(context.Background(), subnet)
}

func (c *Controller) reconcileDistributedSubnetRouteInDefaultVpcWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if subnet.Spec.GatewayNode != "" || subnet.Status.ActivateGateway != "" {
		klog.Infof("delete old centralized policy route for subnet %s", subnet.Name)
		if err := c.deletePolicyRouteForCentralizedSubnet(subnet); err != nil {
			klog.Errorf("failed to delete policy route for subnet %s, %v", subnet.Name, err)
			return err
		}

		subnet.Spec.GatewayNode = ""
		if _, err := c.config.KubeOvnClient.KubeovnV1().Subnets().Update(ctx, subnet, metav1.UpdateOptions{}); err != nil {
			klog.Errorf("failed to remove gatewayNode or activateGateway from subnet %s, %v", subnet.Name, err)
			return err
		}
		subnet.Status.ActivateGateway = ""
		if err := c.patchSubnetStatusWithContext(ctx, subnet, "ChangeToDistributedGw", ""); err != nil {
			klog.Error(err)
			return c.recordResourceError(subnet, "UpdateStatusFailed", err)
		}
	}

	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes: %v", err)
		return err
	}
	for _, node := range nodes {
		if err = c.createPortGroupForDistributedSubnet(node, subnet); err != nil {
			klog.Errorf("failed to create port group %v", err)
			return err
		}
		if node.Annotations[util.AllocatedAnnotation] != "true" {
			klog.Warningf("node %s has not been successfully initialized, skip adding policy route for subnet %s", node.Name, subnet.Name)
			continue
		}
		nodeIP, err := getNodeTunlIP(node)
		if err != nil {
			klog.Errorf("failed to get node %s tunnel ip, %v", node.Name, err)
			return err
		}
		nextHop := getNextHopByTunnelIP(nodeIP)
		v4IP, v6IP := util.SplitStringIP(nextHop)
		if err = c.addPolicyRouteForDistributedSubnet(subnet, node.Name, v4IP, v6IP); err != nil {
			klog.Errorf("failed to add policy router for node %s and subnet %s: %v", node.Name, subnet.Name, err)
			return err
		}
	}

	return c.syncDistributedSubnetPortGroupMembers(subnet.Name)
}

func (c *Controller) syncDistributedSubnetPortGroupMembers(subnet string) error {
	portGroups, err := c.OVNNbClient.ListPortGroups(map[string]string{"subnet": subnet, "node": "", networkPolicyKey: ""})
	if err != nil {
		return fmt.Errorf("list port groups for subnet %s: %w", subnet, err)
	}
	groupsByPort := make(map[string]set.Set[string])
	for _, group := range portGroups {
		for _, uuid := range group.Ports {
			groups := groupsByPort[uuid]
			if groups == nil {
				groups = set.Of[string]()
				groupsByPort[uuid] = groups
			}
			groups.Insert(group.Name)
		}
	}

	pods, err := c.podsLister.Pods(metav1.NamespaceAll).List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list pods for subnet %s: %w", subnet, err)
	}
	for _, pod := range pods {
		if err := c.syncPodPortGroupMembers(subnet, pod.Namespace, pod.Name, groupsByPort); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) syncPodPortGroupMembers(subnet, namespace, name string, groupsByPort map[string]set.Set[string]) error {
	// The pod list is a snapshot too. Serialize with the pod worker and reread the
	// pod, or a pod rescheduled since the list puts its retained LSP back into the
	// old node's port group.
	key := namespace + "/" + name
	c.podKeyMutex.LockKey(key)
	defer func() { _ = c.podKeyMutex.UnlockKey(key) }()

	pod, err := c.podsLister.Pods(namespace).Get(name)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get pod %s: %w", key, err)
	}
	if !isPodAlive(pod) || pod.Spec.NodeName == "" {
		return nil
	}

	podNets, err := c.getPodKubeovnNets(pod)
	if err != nil {
		klog.Errorf("failed to get pod nets for %s: %v", key, err)
		return nil
	}

	target := getOverlaySubnetsPortGroupName(subnet, pod.Spec.NodeName)
	podName := c.getNameByPod(pod)
	ports := make([]string, 0, len(podNets))
	var portsByOldGroup map[string][]string
	for _, podNet := range podNets {
		provider := podNet.ProviderName
		if !isOvnSubnet(podNet.Subnet) || pod.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)] == "" ||
			pod.Annotations[fmt.Sprintf(util.LogicalSwitchAnnotationTemplate, provider)] != subnet {
			continue
		}
		port := ovs.PodNameToPortName(podName, pod.Namespace, provider)
		lsp, err := c.OVNNbClient.GetLogicalSwitchPort(port, true)
		if err != nil {
			return err
		}
		if lsp == nil {
			klog.Errorf("lsp %s does not exist for pod %s/%s", port, pod.Namespace, pod.Name)
			continue
		}

		groups := groupsByPort[lsp.UUID]
		for group := range groups {
			if group == target {
				continue
			}
			if portsByOldGroup == nil {
				portsByOldGroup = make(map[string][]string)
			}
			portsByOldGroup[group] = append(portsByOldGroup[group], port)
		}
		ports = append(ports, port)
		// The add below must succeed before the next Pod can use this
		// index. VM launchers can share an LSP across Pods.
		if len(groups) != 1 || !groups.Contains(target) {
			groupsByPort[lsp.UUID] = set.Of(target)
		}
	}
	for group, oldPorts := range portsByOldGroup {
		if err := c.OVNNbClient.PortGroupRemovePorts(group, oldPorts...); err != nil {
			return fmt.Errorf("remove ports %v from port group %s: %w", oldPorts, group, err)
		}
	}
	// Reassert the target even if the monitor snapshot already has
	// these members. Skipping this write could leave a port unassigned.
	if len(ports) != 0 {
		if err := c.OVNNbClient.PortGroupAddPorts(target, ports...); err != nil {
			return fmt.Errorf("add ports %v to port group %s: %w", ports, target, err)
		}
	}
	return nil
}

func (c *Controller) reconcileDefaultCentralizedSubnetRouteInDefaultVpc(subnet *kubeovnv1.Subnet) error {
	return c.reconcileDefaultCentralizedSubnetRouteInDefaultVpcWithContext(context.Background(), subnet)
}

func (c *Controller) reconcileDefaultCentralizedSubnetRouteInDefaultVpcWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	gatewayNodes, err := c.getGatewayNodes(subnet)
	if err != nil {
		klog.Errorf("failed to get gateway nodes for subnet %s: %v", subnet.Name, err)
		return err
	}

	// check if activateGateway still ready
	if subnet.Status.ActivateGateway != "" && slices.Contains(gatewayNodes, subnet.Status.ActivateGateway) {
		node, err := c.nodesLister.Get(subnet.Status.ActivateGateway)
		if err == nil && nodeReady(node) {
			klog.Infof("subnet %s uses the old activate gw %s", subnet.Name, node.Name)

			nodeTunlIPAddr, err := getNodeTunlIP(node)
			if err != nil {
				klog.Errorf("failed to get gatewayNode tunnel ip for subnet %s", subnet.Name)
				return err
			}
			nextHop := getNextHopByTunnelIP(nodeTunlIPAddr)
			if err = c.addPolicyRouteForCentralizedSubnet(subnet, subnet.Status.ActivateGateway, nil, strings.Split(nextHop, ",")); err != nil {
				klog.Errorf("failed to add active-backup policy route for centralized subnet %s: %v", subnet.Name, err)
				return err
			}
			return nil
		}
	}

	klog.Info("find a new activate node")
	// need a new activate gateway
	newActivateNode := ""
	var nodeTunlIPAddr []net.IP
	for _, gw := range gatewayNodes {
		node, err := c.nodesLister.Get(gw)
		if err == nil && nodeReady(node) {
			newActivateNode = node.Name
			nodeTunlIPAddr, err = getNodeTunlIP(node)
			if err != nil {
				klog.Error(err)
				return err
			}
			klog.Infof("subnet %s uses a new activate gw %s", subnet.Name, node.Name)
			break
		}
	}
	if newActivateNode == "" {
		klog.Warningf("all gateways of subnet %s are not ready", subnet.Name)
		subnet.Status.ActivateGateway = newActivateNode
		if err := c.patchSubnetStatusWithContext(ctx, subnet, "NoActiveGatewayFound", fmt.Sprintf("subnet %s gws are not ready", subnet.Name)); err != nil {
			klog.Error(err)
			return err
		}

		return fmt.Errorf("subnet %s gws are not ready", subnet.Name)
	}

	nextHop := getNextHopByTunnelIP(nodeTunlIPAddr)
	klog.Infof("subnet %s configure new gateway node, nextHop %s", subnet.Name, nextHop)
	if err := c.addPolicyRouteForCentralizedSubnet(subnet, newActivateNode, nil, strings.Split(nextHop, ",")); err != nil {
		klog.Errorf("failed to add policy route for active-backup centralized subnet %s: %v", subnet.Name, err)
		return err
	}
	subnet.Status.ActivateGateway = newActivateNode
	if err := c.patchSubnetStatusWithContext(ctx, subnet, "ReconcileCentralizedGatewaySuccess", ""); err != nil {
		klog.Error(err)
		return c.recordResourceError(subnet, "UpdateStatusFailed", err)
	}

	klog.Infof("delete old distributed policy route for subnet %s", subnet.Name)
	if err := c.deletePolicyRouteByGatewayType(subnet, kubeovnv1.GWDistributedType, false); err != nil {
		klog.Errorf("failed to delete policy route for overlay subnet %s, %v", subnet.Name, err)
		return err
	}
	return nil
}

func (c *Controller) reconcileEcmpCentralizedSubnetRouteInDefaultVpcWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	gatewayNodes, err := c.getGatewayNodes(subnet)
	if err != nil {
		klog.Errorf("failed to get gateway nodes for subnet %s: %v", subnet.Name, err)
		return err
	}

	nodeIPs := [2][]string{make([]string, 0, len(gatewayNodes)), make([]string, 0, len(gatewayNodes))}
	nameIPMaps := [2]map[string]string{make(map[string]string, len(gatewayNodes)), make(map[string]string, len(gatewayNodes))}

	for _, gw := range gatewayNodes {
		node, err := c.nodesLister.Get(gw)
		if err != nil {
			klog.Errorf("failed to get gw node %s, %v", gw, err)
			continue
		}
		if !nodeReady(node) {
			klog.Errorf("gateway node %v is not ready", gw)
			continue
		}
		nexthopNodeIP := strings.TrimSpace(node.Annotations[util.IPAddressAnnotation])
		if nexthopNodeIP == "" {
			klog.Errorf("gateway node %v has no ip annotation", node.Name)
			continue
		}
		nexthopV4, nexthopV6 := util.SplitStringIP(nexthopNodeIP)
		if nexthopV4 != "" {
			nameIPMaps[0][node.Name] = nexthopV4
			nodeIPs[0] = append(nodeIPs[0], nexthopV4)
		}
		if nexthopV6 != "" {
			nameIPMaps[1][node.Name] = nexthopV6
			nodeIPs[1] = append(nodeIPs[1], nexthopV6)
		}
	}

	v4CIDR, v6CIDR := util.SplitStringIP(subnet.Spec.CIDRBlock)
	cidrs := [2]string{v4CIDR, v6CIDR}
	for i, cidr := range cidrs {
		if len(nodeIPs[i]) == 0 || cidr == "" { // #nosec G602
			continue
		}
		klog.Infof("delete old distributed policy route for subnet %s", subnet.Name)
		if err := c.deletePolicyRouteByGatewayType(subnet, kubeovnv1.GWDistributedType, false); err != nil {
			klog.Errorf("failed to delete policy route for overlay subnet %s, %v", subnet.Name, err)
			return err
		}
		klog.Infof("subnet %s configure ecmp policy route, nexthops %v", subnet.Name, nodeIPs[i])                     // #nosec G602
		if err := c.updatePolicyRouteForCentralizedSubnet(subnet.Name, cidr, nodeIPs[i], nameIPMaps[i]); err != nil { // #nosec G602
			klog.Errorf("failed to add ecmp policy route for centralized subnet %s: %v", subnet.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) reconcileOvnDefaultVpcRoute(subnet *kubeovnv1.Subnet) error {
	return c.reconcileOvnDefaultVpcRouteWithContext(context.Background(), subnet)
}

func (c *Controller) reconcileOvnDefaultVpcRouteWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if subnet.Name == c.config.NodeSwitch {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		if err := c.addCommonRoutesForSubnet(subnet); err != nil {
			klog.Error(err)
			return err
		}
		return nil
	}

	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if err := c.reconcileServiceProxyFallbackDropPolicy(subnet); err != nil {
		klog.Error(err)
		return err
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if err := c.reconcileServiceProxyFallbackReroutePolicy(subnet); err != nil {
		klog.Error(err)
		return err
	}

	if subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway {
		// physical switch provide gw for this underlay subnet
		pods, err := c.podsLister.Pods(metav1.NamespaceAll).List(labels.Everything())
		if err != nil {
			klog.Errorf("failed to list pods %v", err)
			return err
		}
		for _, pod := range pods {
			if pod.Annotations[util.LogicalSwitchAnnotation] == subnet.Name && pod.Annotations[util.IPAddressAnnotation] != "" {
				if err := c.checkSubnetRuntimeFence(ctx); err != nil {
					return err
				}
				if err := c.deleteStaticRoute(
					pod.Annotations[util.IPAddressAnnotation], c.config.ClusterRouter, subnet.Spec.RouteTable,
				); err != nil {
					klog.Errorf("failed to delete static route %v", err)
					return err
				}
			}
		}

		if !subnet.Spec.LogicalGateway && subnet.Name != c.config.ExternalGatewaySwitch && !subnet.Spec.U2OInterconnection {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			lspName := fmt.Sprintf("%s-%s", subnet.Name, c.config.ClusterRouter)
			klog.Infof("delete logical switch port %s", lspName)
			if err := c.OVNNbClient.DeleteLogicalSwitchPort(lspName); err != nil {
				klog.Errorf("failed to delete lsp %s-%s, %v", subnet.Name, c.config.ClusterRouter, err)
				return err
			}
			lrpName := fmt.Sprintf("%s-%s", c.config.ClusterRouter, subnet.Name)
			klog.Infof("delete logical router port %s", lrpName)
			if err := c.OVNNbClient.DeleteLogicalRouterPort(lrpName); err != nil {
				klog.Errorf("failed to delete lrp %s: %v", lrpName, err)
				return err
			}
		}

		if subnet.Spec.U2OInterconnection && subnet.Status.U2OInterconnectionIP != "" {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if err := c.addPolicyRouteForU2OInterconn(subnet); err != nil {
				klog.Errorf("failed to add policy route for underlay to overlay subnet interconnection %s %v", subnet.Name, err)
				return err
			}
		} else {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if err := c.deletePolicyRouteForU2OInterconn(subnet); err != nil {
				klog.Errorf("failed to delete policy route for underlay to overlay subnet interconnection %s, %v", subnet.Name, err)
				return err
			}
		}

		if (!c.config.EnableOvnLB || (subnet.Spec.EnableLb == nil || !*subnet.Spec.EnableLb)) &&
			subnet.Spec.U2OInterconnection && subnet.Status.U2OInterconnectionIP != "" {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if err := c.addPolicyRouteForU2ONoLoadBalancer(subnet); err != nil {
				klog.Errorf("failed to add policy route for underlay to overlay subnet interconnection without enabling loadbalancer %s %v", subnet.Name, err)
				return err
			}
		} else {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if err := c.deletePolicyRouteForU2ONoLoadBalancer(subnet); err != nil {
				klog.Errorf("failed to delete policy route for underlay to overlay subnet interconnection without enabling loadbalancer %s, %v", subnet.Name, err)
				return err
			}
		}
	} else {
		// It's difficult to update policy route when subnet cidr is changed, add check for cidr changed situation
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		if err := c.reconcilePolicyRouteForCidrChangedSubnet(subnet, true); err != nil {
			klog.Error(err)
			return err
		}

		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		if err := c.addCommonRoutesForSubnet(subnet); err != nil {
			klog.Error(err)
			return err
		}

		// distributed subnet, only add distributed policy route
		if subnet.Spec.GatewayType == kubeovnv1.GWDistributedType {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if err := c.reconcileDistributedSubnetRouteInDefaultVpcWithContext(ctx, subnet); err != nil {
				klog.Error(err)
				return err
			}
		} else {
			// centralized subnet
			if subnet.Spec.GatewayNode == "" && len(subnet.Spec.GatewayNodeSelectors) == 0 {
				subnet.Status.NotReady("NoReadyGateway", "")
				if err := c.patchSubnetStatusWithContext(ctx, subnet, "NoReadyGateway", ""); err != nil {
					klog.Error(err)
					return c.recordResourceError(subnet, "UpdateStatusFailed", err)
				}
				err := fmt.Errorf("subnet %s Spec.GatewayNode or Spec.GatewayNodeSelectors must be specified for centralized gateway type", subnet.Name)
				klog.Error(err)
				return err
			}

			gwNodeExists := c.checkSubnetGwNodesExist(subnet)
			if !gwNodeExists {
				klog.Errorf("failed to init centralized gateway for subnet %s, no gateway node exists", subnet.Name)
				return errors.New("failed to add ecmp policy route, no gateway node exists")
			}

			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if err := c.reconcilePolicyRouteForCidrChangedSubnet(subnet, false); err != nil {
				klog.Error(err)
				return err
			}

			if subnet.Spec.EnableEcmp {
				if err := c.checkSubnetRuntimeFence(ctx); err != nil {
					return err
				}
				if err := c.reconcileEcmpCentralizedSubnetRouteInDefaultVpcWithContext(ctx, subnet); err != nil {
					klog.Error(err)
					return err
				}
			} else {
				if err := c.checkSubnetRuntimeFence(ctx); err != nil {
					return err
				}
				if err := c.reconcileDefaultCentralizedSubnetRouteInDefaultVpcWithContext(ctx, subnet); err != nil {
					klog.Error(err)
					return err
				}
			}
		}
	}
	return nil
}

func (c *Controller) reconcileCustomVpcStaticRoute(subnet *kubeovnv1.Subnet) error {
	// in custom vpc, subnet gw type is unmeaning
	// 1. vpc out to public network through vpc nat gw pod, the static route is auto managed by admin user
	// 2. vpc out to public network through ovn nat lrp, the vpc spec static route is auto managed here

	if subnet.Spec.Vlan == "" || subnet.Spec.LogicalGateway || subnet.Spec.U2OInterconnection {
		if err := c.addCustomVPCStaticRouteForSubnet(subnet); err != nil {
			klog.Errorf("failed to add static route for underlay to overlay subnet interconnection %s %v", subnet.Name, err)
			return err
		}
		if err := c.addCommonRoutesForSubnet(subnet); err != nil {
			klog.Error(err)
			return err
		}
	}

	if subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway && subnet.Spec.U2OInterconnection && subnet.Status.U2OInterconnectionIP != "" {
		if err := c.addPolicyRouteForU2OInterconn(subnet); err != nil {
			klog.Errorf("failed to add policy route for underlay to overlay subnet interconnection %s %v", subnet.Name, err)
			return err
		}
	}

	return nil
}

func (c *Controller) deleteStaticRoute(ip, router, routeTable string) error {
	for ipStr := range strings.SplitSeq(ip, ",") {
		if err := c.deleteStaticRouteFromVpc(
			router,
			routeTable,
			ipStr,
			"",
			kubeovnv1.PolicyDst,
		); err != nil {
			klog.Errorf("failed to delete static route %s, %v", ipStr, err)
			return err
		}
	}

	return nil
}

func (c *Controller) reconcileVlanWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if subnet.Spec.Vlan == "" {
		return nil
	}
	klog.Infof("reconcile vlan %v", subnet.Spec.Vlan)

	vlan, err := c.vlansLister.Get(subnet.Spec.Vlan)
	if err != nil {
		klog.Errorf("failed to get vlan %s: %v", subnet.Spec.Vlan, err)
		return err
	}
	if vlan.Status.Conflict {
		err = fmt.Errorf("subnet %s has invalid conflict vlan %s", subnet.Name, vlan.Name)
		klog.Error(err)
		return err
	}

	localnetPort := ovs.GetLocalnetName(subnet.Name)
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if err := c.OVNNbClient.CreateLocalnetLogicalSwitchPort(subnet.Name, localnetPort, vlan.Spec.Provider, subnet.Spec.CIDRBlock, vlan.Spec.ID); err != nil {
		klog.Errorf("create localnet port for subnet %s: %v", subnet.Name, err)
		return err
	}

	if !slices.Contains(vlan.Status.Subnets, subnet.Name) {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		newVlan := vlan.DeepCopy()
		newVlan.Status.Subnets = append(newVlan.Status.Subnets, subnet.Name)
		_, err = c.config.KubeOvnClient.KubeovnV1().Vlans().UpdateStatus(ctx, newVlan, metav1.UpdateOptions{})
		if err != nil {
			klog.Errorf("failed to update status of vlan %s: %v", vlan.Name, err)
			return err
		}
	}

	return nil
}

func (c *Controller) reconcileSubnetSpecialIPsWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) (bool, bool, error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return false, false, err
	}
	isU2OIPChanged := false
	isMcastQuerierIPChanged := false
	var err error

	// reconcile u2o IP
	if subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway {
		u2oInterconnName := fmt.Sprintf(util.U2OInterconnName, subnet.Spec.Vpc, subnet.Name)
		u2oInterconnLrpName := fmt.Sprintf("%s-%s", subnet.Spec.Vpc, subnet.Name)
		var v4ip, v6ip string
		if subnet.Spec.U2OInterconnection {
			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return isU2OIPChanged, isMcastQuerierIPChanged, err
			}
			v4ip, v6ip, _, err = c.acquireU2OIPWithContext(ctx, subnet, u2oInterconnName, u2oInterconnLrpName)
			if err != nil {
				return isU2OIPChanged, isMcastQuerierIPChanged, err
			}

			if v4ip != "" || v6ip != "" {
				isU2OIPChanged = true
			}
		} else if subnet.Status.U2OInterconnectionIP != "" {
			err = c.releaseU2OIPWithContext(ctx, subnet, u2oInterconnName)
			if err != nil {
				return isU2OIPChanged, isMcastQuerierIPChanged, err
			}
			isU2OIPChanged = true
		}

		if isU2OIPChanged {
			klog.Infof("reconcile underlay subnet %s to overlay interconnection with U2OInterconnection %v U2OInterconnectionIP %s",
				subnet.Name, subnet.Spec.U2OInterconnection, subnet.Status.U2OInterconnectionIP)
		}
	}

	// reconcile mcast querier IP
	if subnet.Spec.EnableMulticastSnoop {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return isU2OIPChanged, isMcastQuerierIPChanged, err
		}
		isMcastQuerierIPChanged, err = c.acquireMcastQuerierIPWithContext(ctx, subnet)
		if err != nil {
			return isU2OIPChanged, isMcastQuerierIPChanged, err
		}
	} else {
		isMcastQuerierIPChanged, err = c.releaseMcastQuerierIPWithContext(ctx, subnet)
		if err != nil {
			return isU2OIPChanged, isMcastQuerierIPChanged, err
		}
	}

	// calculate subnet status
	if (isU2OIPChanged || isMcastQuerierIPChanged) && subnet.Spec.CIDRBlock != "" {
		if _, err := c.calcSubnetStatusIPWithContext(ctx, subnet); err != nil {
			klog.Error(err)
			return isU2OIPChanged, isMcastQuerierIPChanged, err
		}
	}

	return isU2OIPChanged, isMcastQuerierIPChanged, nil
}

// IPAM can complete an unspecified address family in a dual-stack Subnet.
func matchesRequestedU2OIP(requested, v4, v6 string) bool {
	wantV4, wantV6 := util.SplitStringIP(requested)
	return (wantV4 != "" || wantV6 != "") &&
		(wantV4 == "" || net.ParseIP(wantV4).Equal(net.ParseIP(v4))) &&
		(wantV6 == "" || net.ParseIP(wantV6).Equal(net.ParseIP(v6)))
}

func (c *Controller) acquireU2OIPWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, u2oInterconnName, u2oInterconnLrpName string) (string, string, string, error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return "", "", "", err
	}
	var v4ip, v6ip, mac string
	var err error
	allocated := false
	previousV4, previousV6, previousMAC, hadAllocation := c.ipam.GetPodAddressByNic(u2oInterconnName, u2oInterconnLrpName, subnet.Name)
	previousIP := util.GetStringIP(previousV4, previousV6)
	statusV4, statusV6 := util.SplitStringIP(subnet.Status.U2OInterconnectionIP)
	statusNeedsAddress := subnet.Status.U2OInterconnectionIP == "" || subnet.Status.U2OInterconnectionMAC == ""
	runtimeAddress := c.subnetRuntimeIPAMAddressWriter != nil && hadAllocation
	if runtimeAddress && (previousIP != subnet.Status.U2OInterconnectionIP || previousMAC != subnet.Status.U2OInterconnectionMAC) {
		statusNeedsAddress = true
	}
	if subnet.Spec.U2OInterconnectionIP == "" && statusNeedsAddress {
		v4ip, v6ip, mac, err = c.acquireIPAddressWithContext(ctx, subnet, subnet.Name, u2oInterconnName, u2oInterconnLrpName)
		if err != nil {
			klog.Errorf("failed to acquire underlay to overlay interconnection ip address for subnet %s, %v", subnet.Name, err)
			return "", "", "", err
		}
		allocated = !hadAllocation || (c.subnetRuntimeIPAMAddressWriter != nil &&
			(previousV4 != v4ip || previousV6 != v6ip || previousMAC != mac))
	} else if subnet.Spec.U2OInterconnectionIP != "" && (statusNeedsAddress || !matchesRequestedU2OIP(subnet.Spec.U2OInterconnectionIP, statusV4, statusV6)) {
		releasePrevious := subnet.Status.U2OInterconnectionIP != ""
		if runtimeAddress {
			releasePrevious = !matchesRequestedU2OIP(subnet.Spec.U2OInterconnectionIP, previousV4, previousV6)
		}
		if releasePrevious {
			klog.Infof("release underlay to overlay interconnection ip address %s for subnet %s", subnet.Status.U2OInterconnectionIP, subnet.Name)
			if releaseErr := c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, u2oInterconnName, u2oInterconnLrpName, subnet.Name); releaseErr != nil {
				return "", "", "", releaseErr
			}
			hadAllocation = false
		}
		v4ip, v6ip, mac, err = c.acquireStaticIPAddressWithContext(ctx, subnet, subnet.Name, u2oInterconnName, u2oInterconnLrpName, subnet.Spec.U2OInterconnectionIP, nil)
		if err != nil {
			klog.Errorf("failed to acquire static underlay to overlay interconnection ip address for subnet %s, %v", subnet.Name, err)
			return "", "", "", err
		}
		allocated = !hadAllocation
	}
	if v4ip != "" || v6ip != "" {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			if allocated {
				if releaseErr := c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, u2oInterconnName, u2oInterconnLrpName, subnet.Name); releaseErr != nil {
					err = errors.Join(err, releaseErr)
				}
			}
			return "", "", "", err
		}
		oldIP, oldMAC, oldVPC := subnet.Status.U2OInterconnectionIP, subnet.Status.U2OInterconnectionMAC, subnet.Status.U2OInterconnectionVPC
		switch subnet.Spec.Protocol {
		case kubeovnv1.ProtocolIPv4:
			subnet.Status.U2OInterconnectionIP = v4ip
		case kubeovnv1.ProtocolIPv6:
			subnet.Status.U2OInterconnectionIP = v6ip
		case kubeovnv1.ProtocolDual:
			subnet.Status.U2OInterconnectionIP = fmt.Sprintf("%s,%s", v4ip, v6ip)
		}
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			if allocated {
				if releaseErr := c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, u2oInterconnName, u2oInterconnLrpName, subnet.Name); releaseErr != nil {
					err = errors.Join(err, releaseErr)
				}
			}
			subnet.Status.U2OInterconnectionIP, subnet.Status.U2OInterconnectionMAC, subnet.Status.U2OInterconnectionVPC = oldIP, oldMAC, oldVPC
			return "", "", "", err
		}
		address := SubnetRuntimeIPAMAddressResult{V4: v4ip, V6: v6ip, MAC: mac}
		if err := c.publishSubnetAuxiliaryIP(ctx, subnet, u2oInterconnName, u2oInterconnLrpName, address, allocated); err != nil {
			subnet.Status.U2OInterconnectionIP, subnet.Status.U2OInterconnectionMAC, subnet.Status.U2OInterconnectionVPC = oldIP, oldMAC, oldVPC
			klog.Errorf("failed to create or update IPs of %s : %v", u2oInterconnLrpName, err)
			return "", "", "", err
		}
		subnet.Status.U2OInterconnectionMAC = mac
	}
	return v4ip, v6ip, mac, nil
}

// A failed write can still have published the allocation. Read the IP CR
// before compensating, and keep the durable allocation on uncertain errors.
func (c *Controller) publishSubnetAuxiliaryIP(ctx context.Context, subnet *kubeovnv1.Subnet, name, nic string, address SubnetRuntimeIPAMAddressResult, newlyAllocated bool) error {
	ipAddress := util.GetStringIP(address.V4, address.V6)
	var expectedSubnet *kubeovnv1.Subnet
	if c.subnetRuntimeIPAMAddressWriter != nil {
		expectedSubnet = subnet
	}
	publishErr := c.createOrUpdateIPCRWithContext(ctx, "", name, ipAddress, address.MAC, subnet.Name, metav1.NamespaceDefault, "", "", expectedSubnet)
	if publishErr == nil {
		return nil
	}
	if expectedSubnet == nil {
		if !newlyAllocated {
			return publishErr
		}
		if name == nic {
			return errors.Join(publishErr, c.releaseSubnetRuntimeIPAMByPod(ctx, subnet, name, subnet.Name))
		}
		return errors.Join(publishErr, c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, name, nic, subnet.Name))
	}
	current, readErr := c.config.KubeOvnClient.KubeovnV1().IPs().Get(ctx, name, metav1.GetOptions{})
	if readErr != nil && !k8serrors.IsNotFound(readErr) {
		return errors.Join(publishErr, fmt.Errorf("confirm auxiliary IP %s: %w", name, readErr))
	}
	if readErr == nil {
		if current.Spec.IPAddress == ipAddress && current.Spec.MacAddress == address.MAC &&
			subnetOwnsAuxiliaryIP(subnet, current) && current.DeletionTimestamp.IsZero() {
			if err := ctx.Err(); err != nil {
				return err
			}
			c.enqueueSubnetStatus(subnet.Name, "IP")
			return nil
		}
		v4, v6 := util.SplitStringIP(current.Spec.IPAddress)
		if (v4 != "" && v4 == address.V4) || (v6 != "" && v6 == address.V6) {
			return publishErr
		}
	}
	rejected := k8serrors.IsInvalid(publishErr) || k8serrors.IsForbidden(publishErr) ||
		k8serrors.IsBadRequest(publishErr) || k8serrors.IsUnauthorized(publishErr) ||
		k8serrors.IsConflict(publishErr) || k8serrors.IsAlreadyExists(publishErr)
	if !newlyAllocated || !rejected {
		return publishErr
	}
	_, releaseErr := c.subnetRuntimeIPAMAddressWriter(ctx, subnet, SubnetRuntimeIPAMAddressRequest{
		Operation: SubnetRuntimeIPAMReleaseAddressOperation, SubnetName: subnet.Name, PodName: name, NICName: nic,
		ExpectedV4: address.V4, ExpectedV6: address.V6, ExpectedMAC: address.MAC,
	})
	return errors.Join(publishErr, releaseErr)
}

func (c *Controller) deleteSubnetAuxiliaryIP(ctx context.Context, subnet *kubeovnv1.Subnet, name string, requireOwner bool) error {
	ips := c.config.KubeOvnClient.KubeovnV1().IPs()
	options := metav1.DeleteOptions{}
	if requireOwner {
		ip, err := ips.Get(ctx, name, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get IP %s: %w", name, err)
		}
		if !subnetOwnsAuxiliaryIP(subnet, ip) {
			return fmt.Errorf("IP %s is not owned by Subnet %s", name, subnet.Name)
		}
		options.Preconditions = &metav1.Preconditions{UID: new(ip.UID), ResourceVersion: new(ip.ResourceVersion)}
	}
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	if err := ips.Delete(ctx, name, options); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("delete IP %s: %w", name, err)
	}
	return nil
}

func (c *Controller) releaseU2OIPWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, u2oInterconnName string) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	klog.Infof("release underlay to overlay interconnection ip address %s for subnet %s", subnet.Status.U2OInterconnectionIP, subnet.Name)
	if err := c.deleteSubnetAuxiliaryIP(ctx, subnet, u2oInterconnName, c.subnetRuntimeIPAMAddressWriter != nil); err != nil {
		return err
	}
	u2oInterconnLrpName := fmt.Sprintf("%s-%s", subnet.Spec.Vpc, subnet.Name)
	if err := c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, u2oInterconnName, u2oInterconnLrpName, subnet.Name); err != nil {
		return err
	}
	subnet.Status.U2OInterconnectionIP = ""
	subnet.Status.U2OInterconnectionMAC = ""
	subnet.Status.U2OInterconnectionVPC = ""

	return nil
}

func (c *Controller) acquireMcastQuerierIPWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) (bool, error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return false, err
	}
	isMcastQuerierChanged := false
	mcastQuerierLspName := fmt.Sprintf(util.McastQuerierName, subnet.Name)
	var v4ip, v6ip, mac string
	var err error
	allocated := false

	if subnet.Status.McastQuerierIP == "" || subnet.Status.McastQuerierMAC == "" {
		previousV4, previousV6, previousMAC, hadAllocation := c.ipam.GetPodAddressByNic(mcastQuerierLspName, mcastQuerierLspName, subnet.Name)
		v4ip, v6ip, mac, err = c.acquireIPAddressWithContext(ctx, subnet, subnet.Name, mcastQuerierLspName, mcastQuerierLspName)
		if err != nil {
			klog.Errorf("failed to acquire mcast querier ip address for subnet %s, %v", subnet.Name, err)
			return isMcastQuerierChanged, err
		}
		allocated = !hadAllocation || (c.subnetRuntimeIPAMAddressWriter != nil &&
			(previousV4 != v4ip || previousV6 != v6ip || previousMAC != mac))
	}

	if v4ip != "" || v6ip != "" {
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			if allocated {
				if releaseErr := c.releaseSubnetRuntimeIPAMByPod(ctx, subnet, mcastQuerierLspName, subnet.Name); releaseErr != nil {
					err = errors.Join(err, releaseErr)
				}
			}
			return false, err
		}
		oldIP, oldMAC := subnet.Status.McastQuerierIP, subnet.Status.McastQuerierMAC
		switch subnet.Spec.Protocol {
		case kubeovnv1.ProtocolIPv4:
			subnet.Status.McastQuerierIP = v4ip
		case kubeovnv1.ProtocolIPv6:
			subnet.Status.McastQuerierIP = v6ip
		case kubeovnv1.ProtocolDual:
			subnet.Status.McastQuerierIP = fmt.Sprintf("%s,%s", v4ip, v6ip)
		}
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			if allocated {
				if releaseErr := c.releaseSubnetRuntimeIPAMByPod(ctx, subnet, mcastQuerierLspName, subnet.Name); releaseErr != nil {
					err = errors.Join(err, releaseErr)
				}
			}
			subnet.Status.McastQuerierIP, subnet.Status.McastQuerierMAC = oldIP, oldMAC
			return false, err
		}

		address := SubnetRuntimeIPAMAddressResult{V4: v4ip, V6: v6ip, MAC: mac}
		if err := c.publishSubnetAuxiliaryIP(ctx, subnet, mcastQuerierLspName, mcastQuerierLspName, address, allocated); err != nil {
			subnet.Status.McastQuerierIP, subnet.Status.McastQuerierMAC = oldIP, oldMAC
			klog.Errorf("failed to create or update IPs of %s : %v", mcastQuerierLspName, err)
			return isMcastQuerierChanged, err
		}

		subnet.Status.McastQuerierMAC = mac
		klog.Infof("reconcile subnet %s mcast querier IP %s mac %s",
			subnet.Name, subnet.Status.McastQuerierIP, subnet.Status.McastQuerierMAC)
		isMcastQuerierChanged = true
	}

	return isMcastQuerierChanged, nil
}

func (c *Controller) releaseMcastQuerierIPWithContext(ctx context.Context, subnet *kubeovnv1.Subnet) (bool, error) {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return false, err
	}
	isMcastQuerierChanged := false
	if subnet.Status.McastQuerierIP != "" {
		mcastQuerierLspName := fmt.Sprintf(util.McastQuerierName, subnet.Name)
		klog.Infof("release mcast querier ip address %s for subnet %s", subnet.Status.McastQuerierIP, subnet.Name)
		if err := c.deleteSubnetAuxiliaryIP(ctx, subnet, mcastQuerierLspName, c.subnetRuntimeIPAMAddressWriter != nil); err != nil {
			return isMcastQuerierChanged, err
		}
		var err error
		if c.subnetRuntimeIPAMAddressWriter != nil {
			err = c.releaseSubnetRuntimeIPAMByNic(ctx, subnet, mcastQuerierLspName, mcastQuerierLspName, subnet.Name)
		} else {
			err = c.releaseSubnetRuntimeIPAMByPod(ctx, subnet, mcastQuerierLspName, subnet.Name)
		}
		if err != nil {
			return isMcastQuerierChanged, err
		}
		subnet.Status.McastQuerierIP = ""
		subnet.Status.McastQuerierMAC = ""
		isMcastQuerierChanged = true
		klog.Infof("reconcile subnet %s mcast querier IP %s mac %s",
			subnet.Name, subnet.Status.McastQuerierIP, subnet.Status.McastQuerierMAC)
	}
	return isMcastQuerierChanged, nil
}

func isOvnSubnet(subnet *kubeovnv1.Subnet) bool {
	return subnet != nil && util.IsOvnProvider(subnet.Spec.Provider)
}

func formatExcludeIPRanges(subnet *kubeovnv1.Subnet) {
	var excludeIPs []string
	mapIPs := make(map[string]*ipam.IPRange, len(subnet.Spec.ExcludeIps))
	for _, excludeIP := range subnet.Spec.ExcludeIps {
		if _, ok := mapIPs[excludeIP]; !ok {
			ips := strings.Split(excludeIP, "..")
			start, _ := ipam.NewIP(ips[0])
			end := start
			if len(ips) != 1 {
				end, _ = ipam.NewIP(ips[1])
			}
			mapIPs[excludeIP] = ipam.NewIPRange(start, end)
		}
	}
	newMap := filterRepeatIPRange(mapIPs)
	for _, v := range newMap {
		if v.Start().Equal(v.End()) {
			excludeIPs = append(excludeIPs, v.Start().String())
		} else {
			excludeIPs = append(excludeIPs, v.Start().String()+".."+v.End().String())
		}
	}
	sort.Strings(excludeIPs)
	if !slices.Equal(subnet.Spec.ExcludeIps, excludeIPs) {
		klog.V(3).Infof("excludeips before format is %v, after format is %v", subnet.Spec.ExcludeIps, excludeIPs)
		subnet.Spec.ExcludeIps = excludeIPs
	}
}

func filterRepeatIPRange(mapIPs map[string]*ipam.IPRange) map[string]*ipam.IPRange {
	for ka, a := range mapIPs {
		for kb, b := range mapIPs {
			if ka == kb && a == b {
				continue
			}

			if b.End().LessThan(a.Start()) || b.Start().GreaterThan(a.End()) {
				continue
			}

			if (a.Start().Equal(b.Start()) || a.Start().GreaterThan(b.Start())) &&
				(a.End().Equal(b.End()) || a.End().LessThan(b.End())) {
				delete(mapIPs, ka)
				continue
			}

			if (a.Start().Equal(b.Start()) || a.Start().GreaterThan(b.Start())) &&
				a.End().GreaterThan(b.End()) {
				delete(mapIPs, ka)
				mapIPs[kb] = ipam.NewIPRange(b.Start(), a.End())
				continue
			}

			if (a.End().Equal(b.End()) || a.End().LessThan(b.End())) &&
				a.Start().LessThan(b.Start()) {
				delete(mapIPs, ka)
				mapIPs[kb] = ipam.NewIPRange(a.Start(), b.End())
				continue
			}

			// a contains b
			mapIPs[kb] = a
			delete(mapIPs, ka)
		}
	}
	return mapIPs
}

func (c *Controller) checkGwNodeExists(gatewayNode string) bool {
	found := false
	for gwName := range strings.SplitSeq(gatewayNode, ",") {
		// the format of gatewayNode can be like 'kube-ovn-worker:172.18.0.2, kube-ovn-control-plane:172.18.0.3', which consists of node name and designative egress ip
		if strings.Contains(gwName, ":") {
			gwName = strings.TrimSpace(strings.Split(gwName, ":")[0])
		} else {
			gwName = strings.TrimSpace(gwName)
		}

		gwNode, err := c.nodesLister.Get(gwName)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				klog.Errorf("gw node %s does not exist, %v", gwName, err)
				continue
			}
		}
		if gwNode != nil {
			found = true
			break
		}
	}
	return found
}

func (c *Controller) getGatewayNodes(subnet *kubeovnv1.Subnet) ([]string, error) {
	if subnet.Spec.GatewayNode != "" {
		var nodes []string
		for gw := range strings.SplitSeq(subnet.Spec.GatewayNode, ",") {
			if strings.Contains(gw, ":") {
				gw = strings.TrimSpace(strings.Split(gw, ":")[0])
			} else {
				gw = strings.TrimSpace(gw)
			}
			if gw != "" {
				nodes = append(nodes, gw)
			}
		}
		return nodes, nil
	}

	if len(subnet.Spec.GatewayNodeSelectors) > 0 {
		return c.getNodesBySelectors(subnet.Spec.GatewayNodeSelectors)
	}

	return nil, nil
}

func (c *Controller) getNodesBySelectors(selectors []metav1.LabelSelector) ([]string, error) {
	nodeSet := make(set.Set[string])
	for _, selector := range selectors {
		labelSelector, err := metav1.LabelSelectorAsSelector(&selector)
		if err != nil {
			klog.Errorf("failed to convert label selector: %v", err)
			continue
		}
		nodes, err := c.nodesLister.List(labelSelector)
		if err != nil {
			return nil, fmt.Errorf("failed to list nodes with selector %s: %w", labelSelector.String(), err)
		}
		for _, node := range nodes {
			nodeSet[node.Name] = struct{}{}
		}
	}

	matchedNodes := make([]string, 0, len(nodeSet))
	for name := range nodeSet {
		matchedNodes = append(matchedNodes, name)
	}
	return matchedNodes, nil
}

func (c *Controller) checkSubnetGwNodesExist(subnet *kubeovnv1.Subnet) bool {
	if subnet.Spec.GatewayNode != "" {
		return c.checkGwNodeExists(subnet.Spec.GatewayNode)
	}

	if len(subnet.Spec.GatewayNodeSelectors) > 0 {
		nodes, err := c.getNodesBySelectors(subnet.Spec.GatewayNodeSelectors)
		if err != nil {
			klog.Errorf("failed to get nodes by selectors: %v", err)
			return false
		}
		return len(nodes) > 0
	}

	return false
}

func getIPSuffix(protocol string) string {
	if protocol == kubeovnv1.ProtocolIPv6 {
		return "ip6"
	}
	return "ip4"
}

func buildPolicyRouteExternalIDs(subnetName string, extraIDs map[string]string) map[string]string {
	externalIDs := map[string]string{
		"vendor": util.CniTypeName,
		"subnet": subnetName,
	}
	maps.Copy(externalIDs, extraIDs)
	return externalIDs
}

func (c *Controller) logicalRouterExists(vpcName string) bool {
	lr, err := c.OVNNbClient.GetLogicalRouter(vpcName, true)
	if err == nil && lr == nil {
		klog.Infof("logical router %s already deleted", vpcName)
		return false
	}
	return true
}

func (c *Controller) addCommonRoutesForSubnet(subnet *kubeovnv1.Subnet) error {
	for cidr := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		if cidr == "" {
			continue
		}

		var gateway string
		protocol := util.CheckProtocol(cidr)
		for gw := range strings.SplitSeq(subnet.Spec.Gateway, ",") {
			if util.CheckProtocol(gw) == protocol {
				gateway = gw
				break
			}
		}
		if gateway == "" {
			return fmt.Errorf("failed to get gateway of CIDR %s", cidr)
		}

		ipSuffix := getIPSuffix(protocol)
		match := fmt.Sprintf("%s.dst == %s", ipSuffix, cidr)
		action := kubeovnv1.PolicyRouteActionAllow
		externalIDs := buildPolicyRouteExternalIDs(subnet.Name, nil)

		klog.Infof("add common policy route for router: %s, match %s, action %s, externalID %v", subnet.Spec.Vpc, match, action, externalIDs)
		if err := c.addPolicyRouteToVpc(
			subnet.Spec.Vpc,
			&kubeovnv1.PolicyRoute{
				Priority: util.SubnetRouterPolicyPriority,
				Match:    match,
				Action:   action,
			},
			externalIDs,
		); err != nil {
			klog.Errorf("failed to add logical router policy for CIDR %s of subnet %s: %v", cidr, subnet.Name, err)
			return err
		}
	}
	return nil
}

func getOverlaySubnetsPortGroupName(subnetName, nodeName string) string {
	return strings.ReplaceAll(fmt.Sprintf("%s.%s", subnetName, nodeName), "-", ".")
}

func (c *Controller) createPortGroupForDistributedSubnet(node *v1.Node, subnet *kubeovnv1.Subnet) error {
	if subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway {
		return nil
	}
	if subnet.Spec.Vpc != c.config.ClusterRouter || subnet.Name == c.config.NodeSwitch {
		return nil
	}

	pgName := getOverlaySubnetsPortGroupName(subnet.Name, node.Name)
	externalIDs := map[string]string{
		"subnet":         subnet.Name,
		"node":           node.Name,
		"vendor":         util.CniTypeName,
		networkPolicyKey: subnet.Name + "/" + node.Name,
	}
	if err := c.OVNNbClient.CreatePortGroup(pgName, externalIDs); err != nil {
		klog.Errorf("create port group for subnet %s and node %s: %v", subnet.Name, node.Name, err)
		return err
	}

	return nil
}

func (c *Controller) updatePolicyRouteForCentralizedSubnet(subnetName, cidr string, nextHops []string, nameIPMap map[string]string) error {
	if err := c.checkSubnetRuntimeFence(context.Background()); err != nil {
		return err
	}
	ipSuffix := getIPSuffix(util.CheckProtocol(cidr))
	match := fmt.Sprintf("%s.src == %s", ipSuffix, cidr)
	action := kubeovnv1.PolicyRouteActionReroute
	externalIDs := buildPolicyRouteExternalIDs(subnetName, nameIPMap)

	klog.Infof("add policy route for router: %s, match %s, action %s, nexthops %v, externalID %s", c.config.ClusterRouter, match, action, nextHops, externalIDs)
	if err := c.addPolicyRouteToVpc(
		c.config.ClusterRouter,
		&kubeovnv1.PolicyRoute{
			Priority:  util.GatewayRouterPolicyPriority,
			Match:     match,
			Action:    action,
			NextHopIP: strings.Join(nextHops, ","),
		},
		externalIDs,
	); err != nil {
		klog.Errorf("failed to add policy route for centralized subnet %s: %v", subnetName, err)
		return err
	}
	return nil
}

func (c *Controller) addPolicyRouteForCentralizedSubnet(subnet *kubeovnv1.Subnet, nodeName string, ipNameMap map[string]string, nodeIPs []string) error {
	for _, nodeIP := range nodeIPs {
		// node v4ip v6ip
		for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
			if util.CheckProtocol(cidrBlock) != util.CheckProtocol(nodeIP) {
				continue
			}
			// Check for repeat policy route is processed in AddPolicyRoute

			var nextHops []string
			nameIPMap := map[string]string{}
			nextHops = append(nextHops, nodeIP)
			tmpName := nodeName
			if nodeName == "" {
				tmpName = ipNameMap[nodeIP]
			}
			nameIPMap[tmpName] = nodeIP
			if err := c.updatePolicyRouteForCentralizedSubnet(subnet.Name, cidrBlock, nextHops, nameIPMap); err != nil {
				klog.Error(err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) deletePolicyRouteForCentralizedSubnet(subnet *kubeovnv1.Subnet) error {
	if err := c.checkSubnetRuntimeFence(context.Background()); err != nil {
		return err
	}
	for cidr := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		if err := c.checkSubnetRuntimeFence(context.Background()); err != nil {
			return err
		}
		ipSuffix := getIPSuffix(util.CheckProtocol(cidr))
		match := fmt.Sprintf("%s.src == %s", ipSuffix, cidr)
		klog.Infof("delete policy route for router: %s, priority: %d, match %s", c.config.ClusterRouter, util.GatewayRouterPolicyPriority, match)
		if err := c.deletePolicyRouteFromVpc(c.config.ClusterRouter, util.GatewayRouterPolicyPriority, match); err != nil {
			klog.Errorf("failed to delete policy route for centralized subnet %s: %v", subnet.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) addPolicyRouteForDistributedSubnet(subnet *kubeovnv1.Subnet, nodeName, nodeIPv4, nodeIPv6 string) error {
	if subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway {
		return nil
	}
	if subnet.Spec.Vpc != c.config.ClusterRouter || subnet.Name == c.config.NodeSwitch {
		return nil
	}

	pgName := getOverlaySubnetsPortGroupName(subnet.Name, nodeName)
	for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		ipSuffix := getIPSuffix(util.CheckProtocol(cidrBlock))
		nodeIP := nodeIPv4
		if ipSuffix == "ip6" {
			nodeIP = nodeIPv6
		}
		if nodeIP == "" {
			continue
		}

		pgAs := fmt.Sprintf("%s_%s", pgName, ipSuffix)
		match := fmt.Sprintf("%s.src == $%s", ipSuffix, pgAs)
		action := kubeovnv1.PolicyRouteActionReroute
		externalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"node": nodeName})

		klog.Infof("add policy route for router: %s, match %s, action %s, externalID %v", c.config.ClusterRouter, match, action, externalIDs)
		if err := c.addPolicyRouteToVpc(
			c.config.ClusterRouter,
			&kubeovnv1.PolicyRoute{
				Priority:  util.GatewayRouterPolicyPriority,
				Match:     match,
				Action:    action,
				NextHopIP: nodeIP,
			},
			externalIDs,
		); err != nil {
			klog.Errorf("failed to add logical router policy for port-group address-set %s: %v", pgAs, err)
			return err
		}
	}
	return nil
}

func (c *Controller) deletePolicyRouteForDistributedSubnet(subnet *kubeovnv1.Subnet, nodeName string) error {
	pgName := getOverlaySubnetsPortGroupName(subnet.Name, nodeName)
	for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		ipSuffix := getIPSuffix(util.CheckProtocol(cidrBlock))
		pgAs := fmt.Sprintf("%s_%s", pgName, ipSuffix)
		match := fmt.Sprintf("%s.src == $%s", ipSuffix, pgAs)
		klog.Infof("delete policy route for router: %s, priority: %d, match: %q", c.config.ClusterRouter, util.GatewayRouterPolicyPriority, match)
		if err := c.deletePolicyRouteFromVpc(c.config.ClusterRouter, util.GatewayRouterPolicyPriority, match); err != nil {
			klog.Errorf("failed to delete policy route for subnet %s: %v", subnet.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) deletePolicyRouteByGatewayType(subnet *kubeovnv1.Subnet, gatewayType string, isDelete bool) error {
	if err := c.checkSubnetRuntimeFence(context.Background()); err != nil {
		return err
	}
	if isDelete && subnet.Spec.Vpc == c.config.ClusterRouter {
		for _, owner := range []string{"isServiceProxyFallbackDropPolicy", "isServiceProxyFallbackReroutePolicy"} {
			if err := c.deleteServiceProxyFallbackPolicies(subnet, owner); err != nil {
				return err
			}
		}
	}
	if (subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) || subnet.Spec.Vpc != c.config.ClusterRouter {
		return nil
	}

	for cidr := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		if cidr == "" || !isDelete {
			continue
		}

		ipSuffix := getIPSuffix(util.CheckProtocol(cidr))
		match := fmt.Sprintf("%s.dst == %s", ipSuffix, cidr)
		klog.Infof("delete policy route for router: %s, priority: %d, match %s", c.config.ClusterRouter, util.SubnetRouterPolicyPriority, match)
		if err := c.deletePolicyRouteFromVpc(c.config.ClusterRouter, util.SubnetRouterPolicyPriority, match); err != nil {
			klog.Errorf("failed to delete logical router policy for CIDR %s of subnet %s: %v", cidr, subnet.Name, err)
			return err
		}
	}
	if subnet.Name == c.config.NodeSwitch {
		return nil
	}

	if gatewayType == kubeovnv1.GWDistributedType {
		nodes, err := c.nodesLister.List(labels.Everything())
		if err != nil {
			klog.Errorf("list nodes: %v", err)
			return err
		}
		for _, node := range nodes {
			pgName := getOverlaySubnetsPortGroupName(subnet.Name, node.Name)
			if err = c.OVNNbClient.DeletePortGroup(pgName); err != nil {
				klog.Errorf("delete port group for subnet %s and node %s: %v", subnet.Name, node.Name, err)
				return err
			}

			if err = c.deletePolicyRouteForDistributedSubnet(subnet, node.Name); err != nil {
				klog.Errorf("delete policy route for subnet %s and node %s: %v", subnet.Name, node.Name, err)
				return err
			}
		}
	}

	if gatewayType == kubeovnv1.GWCentralizedType {
		klog.Infof("delete policy route for centralized subnet %s", subnet.Name)
		if err := c.deletePolicyRouteForCentralizedSubnet(subnet); err != nil {
			klog.Errorf("delete policy route for subnet %s: %v", subnet.Name, err)
			return err
		}
	}

	return nil
}

func (c *Controller) addPolicyRouteForU2OInterconn(subnet *kubeovnv1.Subnet) error {
	v4Gw, v6Gw := util.SplitStringIP(subnet.Spec.Gateway)
	overlayOnly := u2oOverlayOnlyRoutingEnabled(subnet)

	externalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{"isU2ORoutePolicy": "true"})

	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")

	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes: %v", err)
		return err
	}

	var nodesIPv4, nodesIPv6 []string
	for _, node := range nodes {
		nodeIPv4, nodeIPv6 := util.GetNodeInternalIP(*node)

		if nodeIPv4 != "" {
			nodesIPv4 = append(nodesIPv4, nodeIPv4)
		}
		if nodeIPv6 != "" {
			nodesIPv6 = append(nodesIPv6, nodeIPv6)
		}
	}

	if err := c.OVNNbClient.CreateAddressSet(u2oExcludeIP4Ag, externalIDs); err != nil {
		klog.Errorf("create address set %s: %v", u2oExcludeIP4Ag, err)
		return err
	}

	if err := c.OVNNbClient.CreateAddressSet(u2oExcludeIP6Ag, externalIDs); err != nil {
		klog.Errorf("create address set %s: %v", u2oExcludeIP6Ag, err)
		return err
	}

	if len(nodesIPv4) > 0 {
		if err := c.OVNNbClient.AddressSetUpdateAddress(u2oExcludeIP4Ag, nodesIPv4...); err != nil {
			klog.Errorf("set v4 address set %s with address %v: %v", u2oExcludeIP4Ag, nodesIPv4, err)
			return err
		}
	}

	if len(nodesIPv6) > 0 {
		if err := c.OVNNbClient.AddressSetUpdateAddress(u2oExcludeIP6Ag, nodesIPv6...); err != nil {
			klog.Errorf("set v6 address set %s with address %v: %v", u2oExcludeIP6Ag, nodesIPv6, err)
			return err
		}
	}

	overlayCIDRs4Ag, overlayCIDRs6Ag := u2oOverlayCIDRsAddressSetNames(subnet.Spec.Vpc)
	if overlayOnly {
		if _, _, err := c.syncU2OOverlayCIDRsAddressSet(subnet.Spec.Vpc, ""); err != nil {
			return err
		}
	}

	overlayOnlyExternalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{
		"isU2ORoutePolicy":            "true",
		"isU2OOverlayOnlyRoutePolicy": "true",
	})
	desiredPolicies := make(set.Set[string])

	for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		ipSuffix := getIPSuffix(util.CheckProtocol(cidrBlock))
		nextHop := v4Gw
		U2OexcludeIPAs := u2oExcludeIP4Ag
		overlayCIDRsAg := overlayCIDRs4Ag
		if ipSuffix == "ip6" {
			nextHop = v6Gw
			U2OexcludeIPAs = u2oExcludeIP6Ag
			overlayCIDRsAg = overlayCIDRs6Ag
		}

		match1 := fmt.Sprintf("%s.dst == %s", ipSuffix, cidrBlock)
		match2 := fmt.Sprintf("%s.dst == $%s && %s.src == %s", ipSuffix, U2OexcludeIPAs, ipSuffix, cidrBlock)
		match3 := fmt.Sprintf("%s.src == %s", ipSuffix, cidrBlock)
		matchSameSubnet := fmt.Sprintf("%s.src == %s && %s.dst == %s", ipSuffix, cidrBlock, ipSuffix, cidrBlock)
		matchOverlayToUnderlay := fmt.Sprintf("%s.src == $%s && %s.dst == %s", ipSuffix, overlayCIDRsAg, ipSuffix, cidrBlock)

		/*
			default u2o:
			policy1 priority 29400 match: "ip4.dst == underlay subnet cidr"                         action: allow
			policy2 priority 31000 match: "ip4.dst == node ips && ip4.src == underlay subnet cidr"  action: reroute physical gw
			policy3 priority 29000 match: "ip4.src == underlay subnet cidr"                         action: reroute physical gw

			overlay only u2o:
			baseline priority 31000 match: "ip4.dst == overlay cidr"                          action: allow
			baseline priority 31000 match: "ip4.dst == join cidr"                             action: allow
			policy1 priority 31000 match: "ip4.dst == node ips && ip4.src == underlay subnet cidr"  action: reroute physical gw
			policy2 priority 30060 match: "ip4.src == underlay subnet cidr && ip4.dst == underlay subnet cidr" action: allow
			policy3 priority 30050 match: "ip4.src == underlay cidr"                          action: reroute physical gw
			policy4 priority 29400 match: "ip4.src == overlay cidrs && ip4.dst == underlay cidr" action: allow
		*/
		action := kubeovnv1.PolicyRouteActionAllow
		if overlayOnly {
			klog.Infof("add u2o overlay only policy for router: %s, match %s, action %s", subnet.Spec.Vpc, matchOverlayToUnderlay, action)
			if err := c.addPolicyRouteToVpc(
				subnet.Spec.Vpc,
				&kubeovnv1.PolicyRoute{
					Priority: util.U2OSubnetPolicyPriority,
					Match:    matchOverlayToUnderlay,
					Action:   action,
				},
				overlayOnlyExternalIDs,
			); err != nil {
				klog.Errorf("failed to add u2o overlay to underlay policy for subnet %s %v", subnet.Name, err)
				return err
			}
			desiredPolicies[logicalRouterPolicyKey(util.U2OSubnetPolicyPriority, matchOverlayToUnderlay)] = struct{}{}
		}

		if !overlayOnly && subnet.Spec.Vpc == c.config.ClusterRouter {
			klog.Infof("add u2o interconnection policy for router: %s, match %s, action %s", subnet.Spec.Vpc, match1, action)
			if err := c.addPolicyRouteToVpc(
				subnet.Spec.Vpc,
				&kubeovnv1.PolicyRoute{
					Priority: util.U2OSubnetPolicyPriority,
					Match:    match1,
					Action:   action,
				},
				externalIDs,
			); err != nil {
				klog.Errorf("failed to add u2o interconnection policy1 for subnet %s %v", subnet.Name, err)
				return err
			}
			desiredPolicies[logicalRouterPolicyKey(util.U2OSubnetPolicyPriority, match1)] = struct{}{}
		}

		if overlayOnly || subnet.Spec.Vpc == c.config.ClusterRouter {
			action = kubeovnv1.PolicyRouteActionReroute
			klog.Infof("add u2o interconnection policy for router: %s, match %s, action %s", subnet.Spec.Vpc, match2, action)
			externalIDs := externalIDs
			if overlayOnly {
				externalIDs = overlayOnlyExternalIDs
			}
			if err := c.addPolicyRouteToVpc(
				subnet.Spec.Vpc,
				&kubeovnv1.PolicyRoute{
					Priority:  util.SubnetRouterPolicyPriority,
					Match:     match2,
					Action:    action,
					NextHopIP: nextHop,
				},
				externalIDs,
			); err != nil {
				klog.Errorf("failed to add u2o interconnection policy2 for subnet %s %v", subnet.Name, err)
				return err
			}
			desiredPolicies[logicalRouterPolicyKey(util.SubnetRouterPolicyPriority, match2)] = struct{}{}
		}

		if overlayOnly {
			klog.Infof("add u2o overlay only same-subnet policy for router: %s, match %s, action %s", subnet.Spec.Vpc, matchSameSubnet, kubeovnv1.PolicyRouteActionAllow)
			if err := c.addPolicyRouteToVpc(
				subnet.Spec.Vpc,
				&kubeovnv1.PolicyRoute{
					Priority: util.U2OSameSubnetPolicyPriority,
					Match:    matchSameSubnet,
					Action:   kubeovnv1.PolicyRouteActionAllow,
				},
				overlayOnlyExternalIDs,
			); err != nil {
				klog.Errorf("failed to add u2o overlay only same-subnet policy for subnet %s %v", subnet.Name, err)
				return err
			}
			desiredPolicies[logicalRouterPolicyKey(util.U2OSameSubnetPolicyPriority, matchSameSubnet)] = struct{}{}
		}

		action = kubeovnv1.PolicyRouteActionReroute
		physicalGatewayPolicyPriority := util.GatewayRouterPolicyPriority
		if overlayOnly {
			physicalGatewayPolicyPriority = util.U2OPhysicalGatewayPolicyPriority
		}
		klog.Infof("add u2o interconnection policy for router: %s, match %s, action %s, nexthop %s", subnet.Spec.Vpc, match3, action, nextHop)
		if err := c.addPolicyRouteToVpc(
			subnet.Spec.Vpc,
			&kubeovnv1.PolicyRoute{
				Priority:  physicalGatewayPolicyPriority,
				Match:     match3,
				Action:    action,
				NextHopIP: nextHop,
			},
			externalIDs,
		); err != nil {
			klog.Errorf("failed to add u2o interconnection policy3 for subnet %s %v", subnet.Name, err)
			return err
		}
		desiredPolicies[logicalRouterPolicyKey(physicalGatewayPolicyPriority, match3)] = struct{}{}
	}
	if err := c.deleteStaleU2ORoutePolicies(subnet, desiredPolicies); err != nil {
		return err
	}
	return nil
}

func logicalRouterPolicyKey(priority int, match string) string {
	return fmt.Sprintf("%d/%s", priority, match)
}

func u2oOverlayCIDRsAddressSetNames(vpcName string) (string, string) {
	v4Name := strings.ReplaceAll(fmt.Sprintf(util.U2OOverlayCIDRs, vpcName, "ip4"), "-", ".")
	v6Name := strings.ReplaceAll(fmt.Sprintf(util.U2OOverlayCIDRs, vpcName, "ip6"), "-", ".")
	return v4Name, v6Name
}

func u2oOverlayCIDRsAddressSetExternalIDs(vpcName string) map[string]string {
	// These ExternalIDs mark OVN address sets that cache overlay CIDRs per VPC.
	// They are resource ownership metadata for lookup/debugging, not route policy labels.
	return map[string]string{
		u2oOverlayCIDRsKey:    "true",
		u2oOverlayCIDRsVpcKey: vpcName,
	}
}

func (c *Controller) deleteU2OOverlayCIDRsAddressSets(vpcName string) error {
	v4Name, v6Name := u2oOverlayCIDRsAddressSetNames(vpcName)
	if err := c.OVNNbClient.DeleteAddressSet(v4Name, v6Name); err != nil {
		klog.Errorf("delete u2o overlay cidrs address sets for vpc %s: %v", vpcName, err)
		return err
	}
	return nil
}

func (c *Controller) syncU2OOverlayCIDRsAddressSet(vpcName, excludeSubnet string) (v4CIDRs, v6CIDRs []string, err error) {
	if vpcName == "" {
		return nil, nil, nil
	}

	// Multiple subnet workers can reconcile different subnets in the same VPC at
	// the same time. Serialize the shared address-set create/update sequence so
	// they cannot both pass the cache existence check and race in OVN NB.
	c.vpcKeyMutex.LockKey(vpcName)
	defer func() { _ = c.vpcKeyMutex.UnlockKey(vpcName) }()

	v4Name, v6Name := u2oOverlayCIDRsAddressSetNames(vpcName)
	if _, err := c.vpcsLister.Get(vpcName); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, nil, err
		}
		if err := c.deleteU2OOverlayCIDRsAddressSets(vpcName); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}

	externalIDs := u2oOverlayCIDRsAddressSetExternalIDs(vpcName)
	if v4CIDRs, v6CIDRs, err = c.buildU2OOverlayCIDRs(vpcName, excludeSubnet); err != nil {
		return nil, nil, err
	}
	if err := c.OVNNbClient.CreateAddressSet(v4Name, externalIDs); err != nil {
		klog.Errorf("create address set %s: %v", v4Name, err)
		return nil, nil, err
	}
	if err := c.OVNNbClient.CreateAddressSet(v6Name, externalIDs); err != nil {
		klog.Errorf("create address set %s: %v", v6Name, err)
		return nil, nil, err
	}
	if err := c.OVNNbClient.AddressSetUpdateAddress(v4Name, v4CIDRs...); err != nil {
		klog.Errorf("set v4 address set %s with address %v: %v", v4Name, v4CIDRs, err)
		return nil, nil, err
	}
	if err := c.OVNNbClient.AddressSetUpdateAddress(v6Name, v6CIDRs...); err != nil {
		klog.Errorf("set v6 address set %s with address %v: %v", v6Name, v6CIDRs, err)
		return nil, nil, err
	}
	return v4CIDRs, v6CIDRs, nil
}

func (c *Controller) buildU2OOverlayCIDRs(vpcName, excludeSubnet string) (v4CIDRs, v6CIDRs []string, err error) {
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list subnets: %v", err)
		return nil, nil, err
	}

	for _, subnet := range subnets {
		if subnet.Name == excludeSubnet || subnet.Spec.Vpc != vpcName || subnet.Spec.Vlan != "" {
			continue
		}
		for cidr := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
			switch util.CheckProtocol(cidr) {
			case kubeovnv1.ProtocolIPv4:
				v4CIDRs = append(v4CIDRs, cidr)
			case kubeovnv1.ProtocolIPv6:
				v6CIDRs = append(v6CIDRs, cidr)
			}
		}
	}
	return v4CIDRs, v6CIDRs, nil
}

func (c *Controller) deleteStaleU2ORoutePolicies(subnet *kubeovnv1.Subnet, desiredPolicies set.Set[string]) error {
	lr := subnet.Status.U2OInterconnectionVPC
	if lr == "" {
		lr = subnet.Spec.Vpc
	}
	if !c.logicalRouterExists(lr) {
		return nil
	}

	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(lr, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.CniTypeName,
		"subnet":           subnet.Name,
	}, true)
	if err != nil {
		klog.Errorf("failed to list u2o logical router policies: %v", err)
		return err
	}
	for _, policy := range policies {
		// No-LB U2O policies are managed by add/deletePolicyRouteForU2ONoLoadBalancer.
		// They share the generic isU2ORoutePolicy label, so skip them here to avoid
		// deleting policies that are outside this reconcile loop.
		if policy.ExternalIDs["isU2ONoLBRoutePolicy"] == "true" {
			continue
		}
		if _, ok := desiredPolicies[logicalRouterPolicyKey(policy.Priority, policy.Match)]; ok {
			continue
		}
		klog.Infof("delete stale u2o policy for router %s with match %s priority %d", lr, policy.Match, policy.Priority)
		if err := c.OVNNbClient.DeleteLogicalRouterPolicyByUUID(lr, policy.UUID); err != nil {
			klog.Errorf("failed to delete stale u2o policy for subnet %s: %v", subnet.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) deletePolicyRouteForU2OInterconn(subnet *kubeovnv1.Subnet) error {
	if !c.logicalRouterExists(subnet.Spec.Vpc) {
		return nil
	}
	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(subnet.Spec.Vpc, -1, map[string]string{
		"isU2ORoutePolicy": "true",
		"vendor":           util.CniTypeName,
		"subnet":           subnet.Name,
	}, true)
	if err != nil {
		klog.Errorf("failed to list logical router policies: %v", err)
		return err
	}
	if len(policies) == 0 {
		return nil
	}

	lr := subnet.Status.U2OInterconnectionVPC
	if lr == "" {
		// old version field U2OInterconnectionVPC may be "" and then use subnet.Spec.Vpc
		lr = subnet.Spec.Vpc
	}

	for _, policy := range policies {
		klog.Infof("delete u2o interconnection policy for router %s with match %s priority %d", lr, policy.Match, policy.Priority)
		if err = c.OVNNbClient.DeleteLogicalRouterPolicyByUUID(lr, policy.UUID); err != nil {
			klog.Errorf("failed to delete u2o interconnection policy for subnet %s: %v", subnet.Name, err)
			return err
		}
	}

	u2oExcludeIP4Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip4"), "-", ".")
	u2oExcludeIP6Ag := strings.ReplaceAll(fmt.Sprintf(util.U2OExcludeIPAg, subnet.Name, "ip6"), "-", ".")

	if err := c.OVNNbClient.DeleteAddressSet(u2oExcludeIP4Ag); err != nil {
		klog.Errorf("delete address set %s: %v", u2oExcludeIP4Ag, err)
		return err
	}

	if err := c.OVNNbClient.DeleteAddressSet(u2oExcludeIP6Ag); err != nil {
		klog.Errorf("delete address set %s: %v", u2oExcludeIP6Ag, err)
		return err
	}

	return nil
}

func (c *Controller) addCustomVPCStaticRouteForSubnet(subnet *kubeovnv1.Subnet) error {
	if subnet.Spec.Vpc == "" {
		return nil
	}

	v4Gw, v6Gw := util.SplitStringIP(subnet.Spec.Gateway)
	v4Cidr, v6Cidr := util.SplitStringIP(subnet.Spec.CIDRBlock)

	if v4Gw != "" && v4Cidr != "" {
		if err := c.addStaticRouteToVpc(
			subnet.Spec.Vpc,
			&kubeovnv1.StaticRoute{
				Policy:    kubeovnv1.PolicySrc,
				CIDR:      v4Cidr,
				NextHopIP: v4Gw,
			},
		); err != nil {
			klog.Errorf("failed to add static route, %v", err)
			return err
		}
	}

	if v6Gw != "" && v6Cidr != "" {
		if err := c.addStaticRouteToVpc(
			subnet.Spec.Vpc,
			&kubeovnv1.StaticRoute{
				Policy:    kubeovnv1.PolicySrc,
				CIDR:      v6Cidr,
				NextHopIP: v6Gw,
			},
		); err != nil {
			klog.Errorf("failed to add static route, %v", err)
			return err
		}
	}
	return nil
}

func (c *Controller) deleteStaticRouteForU2OInterconn(subnet *kubeovnv1.Subnet) error {
	return c.deleteStaticRouteForU2OInterconnExcept(subnet, false, false)
}

func (c *Controller) deleteStaticRouteForU2OInterconnExcept(subnet *kubeovnv1.Subnet, keepV4, keepV6 bool) error {
	if subnet.Spec.Vpc == "" {
		return nil
	}

	v4Gw, v6Gw := util.SplitStringIP(subnet.Spec.Gateway)
	v4Cidr, v6Cidr := util.SplitStringIP(subnet.Spec.CIDRBlock)
	if !keepV4 && v4Gw != "" && v4Cidr != "" {
		if err := c.deleteStaticRouteFromVpc(
			subnet.Spec.Vpc,
			subnet.Spec.RouteTable,
			v4Cidr,
			v4Gw,
			kubeovnv1.PolicySrc,
		); err != nil {
			klog.Errorf("failed to add static route, %v", err)
			return err
		}
	}

	if !keepV6 && v6Gw != "" && v6Cidr != "" {
		if err := c.deleteStaticRouteFromVpc(
			subnet.Spec.Vpc,
			subnet.Spec.RouteTable,
			v6Cidr,
			v6Gw,
			kubeovnv1.PolicySrc,
		); err != nil {
			klog.Errorf("failed to delete static route, %v", err)
			return err
		}
	}
	return nil
}

func (c *Controller) reconcileRouteTableForSubnet(subnet *kubeovnv1.Subnet) error {
	if subnet.Spec.Vlan != "" && !subnet.Spec.U2OInterconnection {
		return nil
	}

	routerPortName := ovs.LogicalRouterPortName(subnet.Spec.Vpc, subnet.Name)
	lrp, err := c.OVNNbClient.GetLogicalRouterPort(routerPortName, false)
	if err != nil {
		klog.Error(err)
		return err
	}

	rtb := lrp.Options["route_table"]

	// no need to update
	if rtb == subnet.Spec.RouteTable {
		return nil
	}

	klog.Infof("reconcile route table %q for subnet %s", subnet.Spec.RouteTable, subnet.Name)
	opt := map[string]string{"route_table": subnet.Spec.RouteTable}
	if err = c.OVNNbClient.UpdateLogicalRouterPortOptions(routerPortName, opt); err != nil {
		klog.Errorf("failed to set route table of logical router port %s to %s: %v", routerPortName, subnet.Spec.RouteTable, err)
		return err
	}

	return nil
}

func (c *Controller) deleteCustomVPCPolicyRoutesForSubnetExcept(subnet *kubeovnv1.Subnet, keepV4, keepV6 bool) error {
	if !c.logicalRouterExists(subnet.Spec.Vpc) {
		return nil
	}
	for cidr := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
		if (util.CheckProtocol(cidr) == kubeovnv1.ProtocolIPv4 && keepV4) ||
			(util.CheckProtocol(cidr) == kubeovnv1.ProtocolIPv6 && keepV6) {
			continue
		}
		ipSuffix := getIPSuffix(util.CheckProtocol(cidr))
		match := fmt.Sprintf("%s.dst == %s", ipSuffix, cidr)
		klog.Infof("delete policy route for router: %s, priority: %d, match %s", subnet.Spec.Vpc, util.SubnetRouterPolicyPriority, match)
		if err := c.deletePolicyRouteFromVpc(subnet.Spec.Vpc, util.SubnetRouterPolicyPriority, match); err != nil {
			klog.Errorf("failed to delete logical router policy for CIDR %s of subnet %s: %v", cidr, subnet.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) clearOldU2OResource(subnet *kubeovnv1.Subnet) error {
	if subnet.Status.U2OInterconnectionVPC != "" &&
		(!subnet.Spec.U2OInterconnection || (subnet.Spec.U2OInterconnection && subnet.Status.U2OInterconnectionVPC != subnet.Spec.Vpc)) {
		// remove old u2o lsp and lrp first
		lspName := fmt.Sprintf("%s-%s", subnet.Name, subnet.Status.U2OInterconnectionVPC)
		lrpName := fmt.Sprintf("%s-%s", subnet.Status.U2OInterconnectionVPC, subnet.Name)
		klog.Infof("clean subnet %s old u2o resource with lsp %s lrp %s", subnet.Name, lspName, lrpName)
		if err := c.OVNNbClient.DeleteLogicalSwitchPort(lspName); err != nil {
			klog.Errorf("failed to delete u2o logical switch port %s: %v", lspName, err)
			return err
		}

		if err := c.OVNNbClient.DeleteLogicalRouterPort(lrpName); err != nil {
			klog.Errorf("failed to delete u2o logical router port %s: %v", lrpName, err)
			return err
		}

		if err := c.deletePolicyRouteForU2OInterconn(subnet); err != nil {
			klog.Errorf("failed to delete u2o policy route for u2o connection %s: %v", subnet.Name, err)
			return err
		}

		if subnet.Status.U2OInterconnectionVPC != c.config.ClusterRouter {
			if err := c.deleteStaticRouteForU2OInterconn(subnet); err != nil {
				klog.Errorf("failed to delete u2o static route for u2o connection %s: %v", subnet.Name, err)
				return err
			}
		}
	}
	return nil
}

func (c *Controller) reconcilePolicyRouteForCidrChangedSubnet(subnet *kubeovnv1.Subnet, isCommonRoute bool) error {
	var match string
	var priority int

	if isCommonRoute {
		priority = util.SubnetRouterPolicyPriority
	} else {
		priority = util.GatewayRouterPolicyPriority
	}

	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(subnet.Spec.Vpc, priority, map[string]string{
		"vendor": util.CniTypeName,
		"subnet": subnet.Name,
	}, true)
	if err != nil {
		klog.Errorf("failed to list logical router policies: %v", err)
		return err
	}
	if len(policies) == 0 {
		return nil
	}

	for _, policy := range policies {
		policyProtocol := kubeovnv1.ProtocolIPv4
		if strings.Contains(policy.Match, "ip6") {
			policyProtocol = kubeovnv1.ProtocolIPv6
		}

		for cidr := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
			if cidr == "" {
				continue
			}
			if policyProtocol != util.CheckProtocol(cidr) {
				continue
			}

			ipSuffix := getIPSuffix(util.CheckProtocol(cidr))

			if isCommonRoute {
				match = fmt.Sprintf("%s.dst == %s", ipSuffix, cidr)
			} else {
				if subnet.Spec.GatewayType == kubeovnv1.GWCentralizedType {
					match = fmt.Sprintf("%s.src == %s", ipSuffix, cidr)
				} else {
					continue
				}
			}

			if policy.Match != match {
				klog.Infof("delete old policy route for subnet %s with match %s priority %d, new match %v", subnet.Name, policy.Match, policy.Priority, match)
				if err = c.OVNNbClient.DeleteLogicalRouterPolicyByUUID(subnet.Spec.Vpc, policy.UUID); err != nil {
					klog.Errorf("failed to delete policy route for subnet %s: %v", subnet.Name, err)
					return err
				}
			}
		}
	}
	return nil
}

func (c *Controller) addPolicyRouteForU2ONoLoadBalancer(subnet *kubeovnv1.Subnet) error {
	nodes, err := c.nodesLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list nodes: %v", err)
		return err
	}
	// Drop any policies belonging to a previous Service CIDR set so that
	// shrinking the merged set (e.g. ServiceCIDR object deleted) does not
	// leave stale OVN entries behind. Port groups are reused, not touched.
	if c.logicalRouterExists(subnet.Spec.Vpc) {
		if err := c.OVNNbClient.DeleteLogicalRouterPolicies(subnet.Spec.Vpc, -1, map[string]string{
			"isU2ONoLBRoutePolicy": "true",
			"vendor":               util.CniTypeName,
			"subnet":               subnet.Name,
		}); err != nil {
			klog.Errorf("failed to clean stale u2o no-lb policies for subnet %s: %v", subnet.Name, err)
			return err
		}
	}
	v4Svcs := c.serviceCIDRStore.V4CIDRs()
	v6Svcs := c.serviceCIDRStore.V6CIDRs()
	for _, node := range nodes {
		pgName := getOverlaySubnetsPortGroupName(subnet.Name, node.Name)
		if err := c.OVNNbClient.CreatePortGroup(pgName, map[string]string{logicalRouterKey: subnet.Spec.Vpc, logicalSwitchKey: subnet.Name, u2oKey: "true"}); err != nil {
			klog.Errorf("failed to create u2o port group for subnet %s and node %s: %v", subnet.Name, node.Name, err)
			return err
		}
		key := util.NodeLspName(node.Name)
		ip, err := c.ipsLister.Get(key)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			klog.Error(err)
			return err
		}
		for cidrBlock := range strings.SplitSeq(subnet.Spec.CIDRBlock, ",") {
			ipSuffix := getIPSuffix(util.CheckProtocol(cidrBlock))
			nodeIP := ip.Spec.V4IPAddress
			svcCIDRs := v4Svcs
			if ipSuffix == "ip6" {
				nodeIP = ip.Spec.V6IPAddress
				svcCIDRs = v6Svcs
			}
			if nodeIP == "" || len(svcCIDRs) == 0 {
				continue
			}

			pgAs := fmt.Sprintf("%s_%s", pgName, ipSuffix)
			action := kubeovnv1.PolicyRouteActionReroute
			for _, svcCIDR := range svcCIDRs {
				match := fmt.Sprintf("%s.src == $%s && %s.dst == %s", ipSuffix, pgAs, ipSuffix, svcCIDR)
				externalIDs := buildPolicyRouteExternalIDs(subnet.Name, map[string]string{
					"isU2ORoutePolicy":     "true",
					"isU2ONoLBRoutePolicy": "true",
					"node":                 node.Name,
					"svcCidr":              svcCIDR,
				})

				klog.Infof("add u2o interconnection policy without enabling loadbalancer for router: %s, match %s, action %s, nexthop %s", subnet.Spec.Vpc, match, action, nodeIP)
				if err := c.addPolicyRouteToVpc(
					c.config.ClusterRouter,
					&kubeovnv1.PolicyRoute{
						Priority:  util.U2OSubnetPolicyPriority,
						Match:     match,
						Action:    action,
						NextHopIP: nodeIP,
					},
					externalIDs,
				); err != nil {
					klog.Errorf("failed to add logical router policy for port-group address-set %s: %v", pgAs, err)
					return err
				}
			}
		}
	}
	lsps, err := c.OVNNbClient.ListNormalLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: subnet.Name})
	if err != nil {
		klog.Errorf("failed to list normal lsps for subnet %s: %v", subnet.Name, err)
		return err
	}
	for _, lsp := range lsps {
		ip, err := c.ipsLister.Get(lsp.Name)
		if err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			klog.Error(err)
			return err
		}
		pgName := getOverlaySubnetsPortGroupName(subnet.Name, ip.Spec.NodeName)
		if err = c.OVNNbClient.PortGroupAddPorts(pgName, lsp.Name); err != nil {
			klog.Errorf("failed to add port to u2o port group %s: %v", pgName, err)
			return err
		}
	}
	return nil
}

func (c *Controller) deletePolicyRouteForU2ONoLoadBalancer(subnet *kubeovnv1.Subnet) error {
	if !c.logicalRouterExists(subnet.Spec.Vpc) {
		return nil
	}
	policies, err := c.OVNNbClient.ListLogicalRouterPolicies(subnet.Spec.Vpc, -1, map[string]string{
		"isU2ONoLBRoutePolicy": "true",
		"vendor":               util.CniTypeName,
		"subnet":               subnet.Name,
	}, true)
	if err != nil {
		klog.Errorf("failed to list logical router policies: %v", err)
		return err
	}

	lr := subnet.Status.U2OInterconnectionVPC
	if lr == "" {
		// old version field U2OInterconnectionVPC may be "" and then use subnet.Spec.Vpc
		lr = subnet.Spec.Vpc
	}

	for _, policy := range policies {
		klog.Infof("delete u2o interconnection policy without enabling loadbalancer for router %s with match %s priority %d", lr, policy.Match, policy.Priority)
		if err = c.OVNNbClient.DeleteLogicalRouterPolicyByUUID(lr, policy.UUID); err != nil {
			klog.Errorf("failed to delete u2o interconnection policy for subnet %s: %v", subnet.Name, err)
			return err
		}
	}

	pgs, err := c.OVNNbClient.ListPortGroups(map[string]string{logicalRouterKey: subnet.Spec.Vpc, logicalSwitchKey: subnet.Name, u2oKey: "true"})
	if err != nil {
		klog.Errorf("failed to list u2o port groups with u2oKey is true for subnet %s: %v", subnet.Name, err)
		return err
	}
	for _, pg := range pgs {
		klog.Infof("delete u2o port group %s for subnet %s", pg.Name, subnet.Name)
		if err = c.OVNNbClient.DeletePortGroup(pg.Name); err != nil {
			klog.Errorf("failed to delete u2o port group for subnet %s: %v", subnet.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) findSubnetByNetworkAttachmentDefinition(ns, name string, subnets []*kubeovnv1.Subnet) (*kubeovnv1.Subnet, error) {
	nad, err := c.netAttachLister.NetworkAttachmentDefinitions(ns).Get(name)
	if err != nil {
		klog.Errorf("failed to get net-attach-def %s/%s: %v", ns, name, err)
		return nil, err
	}
	netCfg, err := loadNetConf([]byte(nad.Spec.Config))
	if err != nil {
		klog.Errorf("failed to parse config of net-attach-def %s/%s: %v", ns, name, err)
		return nil, err
	}

	var provider string
	if netCfg.Conf.Type == util.CniTypeName {
		provider = fmt.Sprintf("%s.%s.%s", name, ns, util.OvnProvider)
	} else {
		provider = fmt.Sprintf("%s.%s", name, ns)
	}
	var subnet *kubeovnv1.Subnet
	for _, s := range subnets {
		if s.Spec.Provider == provider {
			subnet = s.DeepCopy()
			break
		}
	}
	if subnet == nil {
		err = fmt.Errorf("failed to get subnet for net-attach-def %s/%s", ns, name)
		klog.Error(err)
		return nil, err
	}

	return subnet, nil
}

func (c *Controller) handleMcastQuerierChange(subnet *kubeovnv1.Subnet) error {
	if subnet.Spec.EnableMulticastSnoop {
		multicastSnoopFlag := map[string]string{
			"mcast_snoop":   "true",
			"mcast_querier": "true",
			"mcast_ip4_src": subnet.Status.McastQuerierIP,
			"mcast_eth_src": subnet.Status.McastQuerierMAC,
		}
		mcastQuerierLspName := fmt.Sprintf(util.McastQuerierName, subnet.Name)
		if err := c.OVNNbClient.CreateLogicalSwitchPort(subnet.Name, mcastQuerierLspName, subnet.Status.McastQuerierIP, subnet.Status.McastQuerierMAC, mcastQuerierLspName, metav1.NamespaceDefault, false, "", "", false, nil, ""); err != nil {
			err = fmt.Errorf("failed to create mcast querier lsp %s: %w", mcastQuerierLspName, err)
			klog.Error(err)
			return err
		}

		if err := c.OVNNbClient.LogicalSwitchUpdateOtherConfig(subnet.Name, ovsdb.MutateOperationInsert, multicastSnoopFlag); err != nil {
			klog.Errorf("enable logical switch multicast snoop %s: %v", subnet.Name, err)
			return err
		}
		return nil
	}
	return c.disableSubnetMulticast(subnet.Name)
}

func (c *Controller) disableSubnetMulticast(name string) error {
	lss, err := c.OVNNbClient.ListLogicalSwitch(false, func(ls *ovnnb.LogicalSwitch) bool {
		return ls.Name == name
	})
	if err != nil {
		klog.Errorf("failed to list logical switch %s: %v", name, err)
		return err
	}
	if len(lss) == 0 {
		klog.Warningf("logical switch %s not found, skipping multicast snoop cleanup", name)
		return nil
	}

	multicastSnoopFlag := map[string]string{
		"mcast_snoop":   lss[0].OtherConfig["mcast_snoop"],
		"mcast_querier": lss[0].OtherConfig["mcast_querier"],
		"mcast_ip4_src": lss[0].OtherConfig["mcast_ip4_src"],
		"mcast_eth_src": lss[0].OtherConfig["mcast_eth_src"],
	}
	mcastQuerierLspName := fmt.Sprintf(util.McastQuerierName, name)
	if err := c.OVNNbClient.LogicalSwitchUpdateOtherConfig(name, ovsdb.MutateOperationDelete, multicastSnoopFlag); err != nil {
		klog.Errorf("disable logical switch multicast snoop %s: %v", name, err)
		return err
	}

	if err := c.OVNNbClient.DeleteLogicalSwitchPort(mcastQuerierLspName); err != nil {
		err = fmt.Errorf("failed to delete mcast querier lsp %s: %w", mcastQuerierLspName, err)
		klog.Error(err)
		return err
	}
	return nil
}
