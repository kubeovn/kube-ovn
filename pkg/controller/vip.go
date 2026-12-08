package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueAddVirtualIP(obj any) {
	vip := obj.(*kubeovnv1.Vip)
	key := cache.MetaObjectToName(vip).String()
	if c.isDistributedSharedSubnetEnabled() {
		if vip.Spec.Type == util.SwitchLBRuleVip {
			return
		}
		if !vip.DeletionTimestamp.IsZero() {
			c.updateVirtualIPQueue.Add(key)
			return
		}
		// Replay allocated VIPs in every zone after loss of its local NB.
		if c.canRenderVirtualVip(vip) {
			c.updateVirtualParentsQueue.Add(key)
		}
		if !c.ownsGlobalState() {
			return
		}
	}
	klog.Infof("enqueue add vip %s", key)
	c.addVirtualIPQueue.Add(key)
}

func (c *Controller) enqueueUpdateVirtualIP(oldObj, newObj any) {
	oldVip := oldObj.(*kubeovnv1.Vip)
	newVip := newObj.(*kubeovnv1.Vip)
	if c.isDistributedSharedSubnetEnabled() && oldVip.UID != newVip.UID {
		c.enqueueDelVirtualIP(oldVip)
		c.enqueueAddVirtualIP(newVip)
		return
	}
	key := cache.MetaObjectToName(newVip).String()
	if !newVip.DeletionTimestamp.IsZero() ||
		oldVip.Spec.MacAddress != newVip.Spec.MacAddress ||
		oldVip.Spec.V4ip != newVip.Spec.V4ip ||
		oldVip.Spec.V6ip != newVip.Spec.V6ip {
		klog.Infof("enqueue update vip %s", key)
		c.updateVirtualIPQueue.Add(key)
	}
	if newVip.Spec.Type == util.SwitchLBRuleVip &&
		(oldVip.Status.V4ip != newVip.Status.V4ip || oldVip.Status.V6ip != newVip.Status.V6ip) {
		// The add path sets the arp_proxy from a lister that may lag behind the vips just written.
		// Once a status reaches the lister, rebuild the complete list so no address stays dropped.
		klog.Infof("enqueue update vip %s for status ip change", key)
		c.updateVirtualIPQueue.Add(key)
	}
	if !slices.Equal(oldVip.Spec.Selector, newVip.Spec.Selector) ||
		oldVip.Status.Mac != newVip.Status.Mac ||
		oldVip.Status.V4ip != newVip.Status.V4ip ||
		oldVip.Status.V6ip != newVip.Status.V6ip {
		klog.Infof("enqueue update virtual parents for %s", key)
		c.updateVirtualParentsQueue.Add(key)
	}
	if oldVip.Spec.Type != newVip.Spec.Type || !slices.Equal(oldVip.Spec.AttachSubnets, newVip.Spec.AttachSubnets) {
		klog.Infof("enqueue update vip %s for attachSubnets change", key)
		c.updateVirtualIPQueue.Add(key)
	}
}

func (c *Controller) enqueueDelVirtualIP(obj any) {
	var vip *kubeovnv1.Vip
	switch t := obj.(type) {
	case *kubeovnv1.Vip:
		vip = t
	case cache.DeletedFinalStateUnknown:
		v, ok := t.Obj.(*kubeovnv1.Vip)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		vip = v
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	key := cache.MetaObjectToName(vip).String()
	klog.Infof("enqueue del vip %s", key)
	c.delVirtualIPQueue.Add(vip)
}

// needsSwitchLBRuleMacRepair reports whether a switch_lb_rule vip's recorded mac still
// collides with the subnet gateway mac (a vip created before the own-mac fix). When done
// is true, handleAddVirtualIP must return immediately with err (nil or not) instead of
// continuing the normal add flow. Pre-fix switch_lb_rule vips had their lsp mac forced to
// the subnet gateway mac, which collides with the gateway lsp in ovn's l2 lookup; those
// are repaired by reallocating a unique mac, while already-fixed vips just get their
// attach subnets reconciled like any other provisioned switch_lb_rule vip.
func (c *Controller) needsSwitchLBRuleMacRepair(key string, vip *kubeovnv1.Vip) (needsRepair, done bool, err error) {
	if vip.Status.Mac == "" {
		return false, false, nil
	}
	if vip.Spec.Type != util.SwitchLBRuleVip {
		return false, true, nil
	}
	gwMac := c.ipam.GetGatewayMAC(vip.Spec.Subnet)
	if gwMac == "" {
		// ipam may lag a restart; fall back to the mac already persisted on the
		// Subnet CR (see patchSubnetGatewayMAC) before concluding there's no collision.
		if subnet, err := c.subnetsLister.Get(vip.Spec.Subnet); err == nil {
			gwMac = subnet.Status.GatewayMAC
		} else if !k8serrors.IsNotFound(err) {
			return false, true, fmt.Errorf("failed to get subnet %s to check gateway mac for vip %s: %w", vip.Spec.Subnet, key, err)
		}
	}
	if gwMac == "" && c.ipam.HasSubnet(vip.Spec.Subnet) {
		// Known to ipam but no gateway mac recorded yet; retry instead of silently
		// dropping the repair, since RecordGatewayMAC does not re-enqueue vips itself.
		return false, true, fmt.Errorf("gateway mac for subnet %s not recorded yet, retrying repair of vip %s", vip.Spec.Subnet, key)
	}
	if gwMac != vip.Status.Mac {
		if err := c.reconcileSwitchLBVipPort(vip); err != nil {
			return false, true, err
		}
		return false, true, c.reconcileVipAttachSubnets(vip)
	}
	klog.Infof("repairing switch lb vip %s: recorded mac %s collides with subnet gateway mac", key, vip.Status.Mac)
	return true, false, nil
}

func (c *Controller) handleAddVirtualIP(key string) error {
	if !c.ownsGlobalState() {
		return nil
	}
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if c.isDistributedSharedSubnetEnabled() && (cachedVip.Spec.Type == util.SwitchLBRuleVip || !cachedVip.DeletionTimestamp.IsZero()) {
		return nil
	}
	needsMacRepair, done, err := c.needsSwitchLBRuleMacRepair(key, cachedVip)
	if done {
		return err
	}
	klog.V(3).Infof("handle add vip %s", key)

	vip := cachedVip.DeepCopy()
	if vip.Spec.Subnet == "" {
		return fmt.Errorf("failed to create vip '%s', subnet should be set", key)
	}
	subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get subnet %s: %v", vip.Spec.Subnet, err)
		return err
	}
	portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)

	macAddress, err := c.resolveVipMacAddress(key, vip, subnet, portName, needsMacRepair)
	if err != nil {
		return err
	}
	v4ip, v6ip, mac, err := c.acquireVipAddress(vip, subnet, portName, macAddress)
	if err != nil {
		return err
	}
	if vip.Spec.Type == util.SwitchLBRuleVip {
		// The vip is ready as soon as its status holds the addresses, so the router port has to
		// answer for them before that. The lister does not know the vip yet, pass its addresses.
		// A vip repaired from a stale mac still has its old lsp, which is removed here as well.
		if err := c.reconcileSwitchLBVipPort(vip, v4ip, v6ip); err != nil {
			return err
		}
	}
	if err = c.createOrUpdateVipCR(key, vip.Spec.Namespace, subnet.Name, v4ip, v6ip, mac, needsMacRepair); err != nil {
		klog.Errorf("failed to create or update vip '%s', %v", vip.Name, err)
		return err
	}
	// Status updates enqueue the same reconciliation. Keep parent updates on
	// their dedicated queue so the add and status workers cannot create the
	// same virtual port concurrently.
	c.updateVirtualParentsQueue.Add(key)
	if vip.Spec.Type == util.SwitchLBRuleVip {
		if err := c.reconcileVipAttachSubnets(vip); err != nil {
			return err
		}
	}

	// Trigger subnet status update after IPAM allocation and VIP persistence.
	// Parent reconciliation is queued above and runs independently.
	c.enqueueSubnetStatus(subnet.Name, "VIP")
	return nil
}

// resolveVipMacAddress returns the mac to (re)allocate for vip: the user/spec-requested
// one, or a freshly renewed one when repairing a mac that collided with the gateway.
func (c *Controller) resolveVipMacAddress(key string, vip *kubeovnv1.Vip, subnet *kubeovnv1.Subnet, portName string, needsMacRepair bool) (string, error) {
	if !needsMacRepair {
		return vip.Spec.MacAddress, nil
	}
	newMac, err := c.ipam.RenewNicMac(subnet.Name, vip.Name, portName)
	if err != nil {
		err = fmt.Errorf("failed to renew mac for vip %s: %w", key, err)
		klog.Error(err)
		return "", err
	}
	klog.Infof("renewed mac for switch lb vip %s: %s -> %s", key, vip.Status.Mac, newMac)
	return newMac, nil
}

// acquireVipAddress allocates vip's v4/v6 ip and mac from ipam: statically, if an ip or
// mac was requested, or at random otherwise.
func (c *Controller) acquireVipAddress(vip *kubeovnv1.Vip, subnet *kubeovnv1.Subnet, portName, macAddress string) (v4ip, v6ip, mac string, err error) {
	// v6 ip address can not use upper case
	if util.ContainsUppercase(vip.Spec.V6ip) {
		err := fmt.Errorf("vip %s v6 ip address %s can not contain upper case", vip.Name, vip.Spec.V6ip)
		klog.Error(err)
		return "", "", "", err
	}
	ipStr := util.GetStringIP(vip.Spec.V4ip, vip.Spec.V6ip)
	if ipStr != "" || macAddress != "" {
		var macPointer *string
		if macAddress != "" {
			macPointer = &macAddress
		}
		v4ip, v6ip, mac, err = c.acquireStaticIPAddress(subnet.Name, vip.Name, portName, ipStr, macPointer)
	} else {
		// Random allocate
		v4ip, v6ip, mac, err = c.acquireIPAddress(subnet.Name, vip.Name, portName)
	}
	if err != nil {
		klog.Error(err)
		return "", "", "", err
	}
	return v4ip, v6ip, mac, nil
}

func (c *Controller) handleUpdateVirtualIP(key string) error {
	if c.isDistributedSharedSubnetEnabled() {
		c.virtualIPKeyMutex.LockKey(key)
		defer func() { _ = c.virtualIPKeyMutex.UnlockKey(key) }()
	}
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if c.isDistributedSharedSubnetEnabled() && cachedVip.Spec.Type == util.SwitchLBRuleVip {
		return nil
	}
	if !c.ownsGlobalState() {
		if !cachedVip.DeletionTimestamp.IsZero() {
			return c.deleteVirtualVipPorts(cachedVip)
		}
		return nil
	}
	vip := cachedVip.DeepCopy()
	// should delete
	if !vip.DeletionTimestamp.IsZero() {
		return c.handleDeletingVip(key, vip)
	}
	// v6 ip address can not use upper case
	if util.ContainsUppercase(vip.Spec.V6ip) {
		err := fmt.Errorf("vip %s v6 ip address %s can not contain upper case", vip.Name, vip.Spec.V6ip)
		klog.Error(err)
		return err
	}
	// not support change
	if vip.Status.Mac != "" && vip.Status.Mac != vip.Spec.MacAddress {
		err = errors.New("not support change mac of vip")
		klog.Errorf("%v", err)
		return err
	}
	if vip.Status.V4ip != "" && vip.Status.V4ip != vip.Spec.V4ip {
		err = errors.New("not support change v4 ip of vip")
		klog.Errorf("%v", err)
		return err
	}
	if vip.Status.V6ip != "" && vip.Status.V6ip != vip.Spec.V6ip {
		err = errors.New("not support change v6 ip of vip")
		klog.Errorf("%v", err)
		return err
	}
	// should update
	if vip.Status.Mac == "" {
		if vip.Spec.Type == util.SwitchLBRuleVip {
			// A static vip reaches here with its ips in the spec only. Like in the add path, the router
			// port has to answer for them before the status makes the vip ready.
			if err = c.reconcileSwitchLBVipPort(vip); err != nil {
				return err
			}
		}
		if err = c.createOrUpdateVipCR(key, vip.Spec.Namespace, vip.Spec.Subnet,
			vip.Spec.V4ip, vip.Spec.V6ip, vip.Spec.MacAddress, false); err != nil {
			klog.Error(err)
			return err
		}
	}
	// Always ensure finalizer is added regardless of Status
	if err = c.handleAddOrUpdateVipFinalizer(key); err != nil {
		klog.Errorf("failed to handle vip finalizer %v", err)
		return err
	}
	return c.reconcileVipType(vip)
}

// handleDeletingVip releases everything the vip owns and removes its finalizer.
func (c *Controller) handleDeletingVip(key string, vip *kubeovnv1.Vip) error {
	klog.Infof("handle deleting vip %s", vip.Name)
	// Clean up resources before removing finalizer
	if vip.Spec.Type != "" {
		subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
		if err != nil {
			klog.Errorf("failed to get subnet %s: %v", vip.Spec.Subnet, err)
			return err
		}
		portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
		klog.Infof("delete vip lsp %s", portName)
		if err := c.deleteLogicalSwitchPort(portName); err != nil {
			err = fmt.Errorf("failed to delete lsp %s: %w", vip.Name, err)
			klog.Error(err)
			return err
		}
	}
	if err := c.deleteVirtualVipPorts(vip); err != nil {
		return err
	}
	// Release IP from IPAM before removing finalizer
	c.ipam.ReleaseAddressByPod(vip.Name, vip.Spec.Subnet)
	if vip.Spec.Type == util.SwitchLBRuleVip || vip.Status.Type == util.SwitchLBRuleVip {
		if err := c.detachAllVipAttachSubnets(vip); err != nil {
			return err
		}
		// Drop the vip address from the router port before the finalizer goes away: no later
		// event is guaranteed to do it once the object is gone.
		if err := c.syncSwitchLBVipArpProxy(vip.Spec.Subnet); err != nil {
			return err
		}
	}

	// Now remove finalizer, which will trigger subnet status update
	if err := c.handleDelVipFinalizer(key); err != nil {
		klog.Errorf("failed to handle vip finalizer %v", err)
		return err
	}
	return nil
}

// reconcileVipType brings the resources of a vip in line with its type: switch_lb_vip vips are
// served by the router port, vips that stopped being one give those resources back.
func (c *Controller) reconcileVipType(vip *kubeovnv1.Vip) error {
	if vip.Spec.Type == util.SwitchLBRuleVip {
		if err := c.reconcileSwitchLBVipPort(vip); err != nil {
			return err
		}
		if err := c.reconcileVipAttachSubnets(vip); err != nil {
			return err
		}
	} else if vip.Status.Type == util.SwitchLBRuleVip {
		// The webhook rejects changing the type of an assigned vip, but legacy objects and updates
		// that bypass it can still leave the old lsp behind.
		if err := c.detachAllVipAttachSubnets(vip); err != nil {
			return err
		}
		if err := c.clearVipAttachSubnetsAnnotation(vip); err != nil {
			return err
		}
		if err := c.syncSwitchLBVipArpProxy(vip.Spec.Subnet); err != nil {
			return err
		}
		subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
		if err != nil {
			klog.Errorf("failed to get subnet %s for vip %s: %v", vip.Spec.Subnet, vip.Name, err)
			return err
		}
		return c.deleteStaleVipLsp(vip, subnet)
	}
	return nil
}

func (c *Controller) handleDelVirtualIP(vip *kubeovnv1.Vip) error {
	if c.isDistributedSharedSubnetEnabled() {
		if vip.Spec.Type == util.SwitchLBRuleVip {
			return nil
		}
		if err := c.deleteDistributedVirtualVipPorts(vip); err != nil || !c.ownsGlobalState() {
			return err
		}
	}
	// Cleanup is now handled in handleUpdateVirtualIP before finalizer removal
	// This function is kept for compatibility with the delete queue
	klog.V(3).Infof("vip %s cleanup already done in update handler", vip.Name)

	// For VIPs deleted without finalizer (race condition or direct deletion),
	// we need to ensure subnet status is updated as a safety net.
	if vip.Spec.Subnet != "" {
		if vip.Spec.Type == util.SwitchLBRuleVip {
			if err := c.syncSwitchLBVipArpProxy(vip.Spec.Subnet); err != nil {
				return err
			}
		}
		c.enqueueSubnetStatus(vip.Spec.Subnet, "VIP")
	}

	return nil
}

// Delete snapshots can arrive after a same-name VIP has been rendered. Keep the
// replacement's port names and remove any obsolete ports from the old VIP.
func (c *Controller) deleteDistributedVirtualVipPorts(vip *kubeovnv1.Vip) error {
	c.virtualIPKeyMutex.LockKey(vip.Name)
	defer func() { _ = c.virtualIPKeyMutex.UnlockKey(vip.Name) }()
	current, err := c.virtualIpsLister.Get(vip.Name)
	if err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	if current != nil && current.UID != vip.UID && c.canRenderVirtualVip(current) {
		return c.deleteVirtualVipPorts(vip, virtualVipPorts(current)...)
	}
	return c.deleteVirtualVipPorts(vip)
}

// gcDistributedVirtualVipPorts recovers local cleanup when a zone missed the
// deletion of a Vip while its controller was offline.
func (c *Controller) gcDistributedVirtualVipPorts() error {
	if !c.isDistributedSharedSubnetEnabled() {
		return nil
	}
	ports, err := c.listLogicalSwitchPorts(true, nil, func(port *ovnnb.LogicalSwitchPort) bool {
		return port.Type == "virtual" && strings.HasPrefix(port.Name, "vip:") && port.ExternalIDs[logicalSwitchKey] != ""
	})
	if err != nil {
		return err
	}
	for i := range ports {
		port := &ports[i]
		nameAndFamily, _ := strings.CutPrefix(port.Name, "vip:")
		name, family, _ := strings.Cut(nameAndFamily, ":")
		if name == "" || (family != "ipv4" && family != "ipv6") {
			continue
		}
		if err := c.gcDistributedVirtualVipPort(name, port); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) gcDistributedVirtualVipPort(name string, port *ovnnb.LogicalSwitchPort) error {
	c.virtualIPKeyMutex.LockKey(name)
	defer func() { _ = c.virtualIPKeyMutex.UnlockKey(name) }()
	vip, err := c.virtualIpsLister.Get(name)
	if err != nil && !k8serrors.IsNotFound(err) {
		return err
	}
	if vip != nil && c.canRenderVirtualVip(vip) && slices.ContainsFunc(virtualVipPorts(vip), func(desired virtualVipPort) bool {
		return desired.name == port.Name && vip.Spec.Subnet == port.ExternalIDs[logicalSwitchKey]
	}) {
		return nil
	}
	return c.OVNNbClient.DeleteLogicalSwitchPortByUUID(port.ExternalIDs[logicalSwitchKey], port.UUID)
}

// reconcileSwitchLBVipPort makes the subnet router port answer ARP/ND for the vip and
// removes the logical switch port that older versions created for it. The addresses of the vip
// itself are always part of the proxy, the lister may still hold a snapshot without them;
// extraIPs are further addresses it has just been allocated.
func (c *Controller) reconcileSwitchLBVipPort(vip *kubeovnv1.Vip, extraIPs ...string) error {
	subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get subnet %s for vip %s: %v", vip.Spec.Subnet, vip.Name, err)
		return err
	}
	// The proxy must be in place before the stale port is removed, otherwise
	// there is a window in which nobody answers ARP for the vip.
	vipIPs := append(slices.Clone(extraIPs), vip.Spec.V4ip, vip.Spec.V6ip, vip.Status.V4ip, vip.Status.V6ip)
	if err := c.syncSwitchLBVipArpProxy(subnet.Name, vipIPs...); err != nil {
		return err
	}
	return c.deleteStaleVipLsp(vip, subnet)
}

// deleteStaleVipLsp removes the lsp that older versions created for a switch_lb_vip vip.
func (c *Controller) deleteStaleVipLsp(vip *kubeovnv1.Vip, subnet *kubeovnv1.Subnet) error {
	portName := ovs.PodNameToPortName(vip.Name, vip.Spec.Namespace, subnet.Spec.Provider)
	if err := c.deleteLogicalSwitchPort(portName); err != nil {
		return fmt.Errorf("failed to delete stale lsp %s of vip %s: %w", portName, vip.Name, err)
	}
	return nil
}

// syncSwitchLBVipArpProxy sets the arp_proxy option of the router type port of the subnet to the
// addresses of all its switch_lb_vip vips. The switch then answers ARP/ND for them with the gateway
// MAC, so frames DNATed by the switch load balancer reach the router port instead of an unbound
// port owning the vip MAC. The gateway MAC stays owned by the router port alone.
// extraIPs are addresses of vips that are not in the lister yet.
func (c *Controller) syncSwitchLBVipArpProxy(subnetName string, extraIPs ...string) error {
	subnet, err := c.subnetsLister.Get(subnetName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to get subnet %s: %v", subnetName, err)
		return err
	}
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vips: %v", err)
		return err
	}
	proxyIPs := slices.DeleteFunc(slices.Clone(extraIPs), func(ip string) bool { return ip == "" })
	for _, v := range vips {
		if v.Spec.Subnet != subnetName || v.Spec.Type != util.SwitchLBRuleVip || !v.DeletionTimestamp.IsZero() {
			continue
		}
		for _, ip := range []string{v.Status.V4ip, v.Status.V6ip} {
			if ip != "" {
				proxyIPs = append(proxyIPs, ip)
			}
		}
	}
	slices.Sort(proxyIPs)
	proxyIPs = slices.Compact(proxyIPs)

	// A missing vpc is an error, not a no-op: callers go on to remove the stale vip lsp, which must
	// not happen before the proxy is configured.
	vpc, err := c.vpcsLister.Get(subnet.Spec.Vpc)
	if err != nil {
		klog.Errorf("failed to get vpc %s: %v", subnet.Spec.Vpc, err)
		return err
	}
	lspName := ovs.LogicalSwitchPortName(vpc.Status.Router, subnet.Name)
	if len(proxyIPs) == 0 {
		exists, err := c.OVNNbClient.LogicalSwitchPortExists(lspName)
		if err != nil {
			klog.Errorf("failed to check router port %s: %v", lspName, err)
			return err
		}
		if !exists {
			return nil
		}
	}
	if err := c.OVNNbClient.SetLogicalSwitchPortArpProxy(lspName, proxyIPs); err != nil {
		klog.Errorf("failed to set arp proxy %v on router port %s: %v", proxyIPs, lspName, err)
		return err
	}
	return nil
}

func (c *Controller) canRenderVirtualVip(vip *kubeovnv1.Vip) bool {
	return vip.Spec.Namespace != "" && (vip.Status.V4ip != "" || vip.Status.V6ip != "") &&
		(!c.isDistributedSharedSubnetEnabled() || (vip.DeletionTimestamp.IsZero() && vip.Spec.Type != util.SwitchLBRuleVip))
}

func (c *Controller) handleUpdateVirtualParents(key string) error {
	if c.isDistributedSharedSubnetEnabled() {
		c.virtualIPKeyMutex.LockKey(key)
		defer func() { _ = c.virtualIPKeyMutex.UnlockKey(key) }()
	}
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	// only pods in the same namespace as vip are allowed to use aap
	if !c.canRenderVirtualVip(cachedVip) {
		return nil
	}

	virtualPorts := virtualVipPorts(cachedVip)
	for _, virtualPort := range virtualPorts {
		if err = c.ensureVirtualVipPort(cachedVip, virtualPort); err != nil {
			return err
		}
	}

	// update virtual parents
	if cachedVip.Spec.Type == util.SwitchLBRuleVip {
		// switch lb rule vip no need to have virtual parents
		return nil
	}

	virtualParents, parentNodes, err := c.virtualVipParents(cachedVip)
	if err != nil {
		return err
	}
	parents := strings.Join(virtualParents, ",")
	for _, virtualPort := range virtualPorts {
		if err = c.setVirtualLogicalSwitchPortVirtualParents(virtualPort.name, parents); err != nil {
			klog.Errorf("set vip %s virtual parents %s: %v", virtualPort.name, parents, err)
			return err
		}
	}
	if err = c.syncVirtualVipPortGroups(cachedVip, virtualPorts, parentNodes); err != nil {
		klog.Errorf("sync virtual port %s distributed subnet port groups: %v", cachedVip.Name, err)
		return err
	}

	return nil
}

type virtualVipPort struct {
	name string
	ip   string
}

func virtualVipPorts(vip *kubeovnv1.Vip) []virtualVipPort {
	v4ip := cmp.Or(vip.Status.V4ip, vip.Spec.V4ip)
	v6ip := cmp.Or(vip.Status.V6ip, vip.Spec.V6ip)
	ports := make([]virtualVipPort, 0, 2)
	if util.IsValidIP(v4ip) {
		ports = append(ports, virtualVipPort{name: "vip:" + vip.Name + ":ipv4", ip: v4ip})
	}
	if util.IsValidIP(v6ip) {
		ports = append(ports, virtualVipPort{name: "vip:" + vip.Name + ":ipv6", ip: v6ip})
	}
	return ports
}

func (c *Controller) ensureVirtualVipPort(vip *kubeovnv1.Vip, virtualPort virtualVipPort) error {
	if c.isDistributedSharedSubnetEnabled() {
		port, err := c.getLogicalSwitchPort(virtualPort.name, true)
		if err != nil {
			return err
		}
		if port != nil && port.ExternalIDs[logicalSwitchKey] != vip.Spec.Subnet {
			// An informer relist can discover a replacement VIP before its predecessor's delete runs.
			if err := c.deleteLogicalSwitchPort(virtualPort.name); err != nil {
				return err
			}
		}
	}
	if err := c.createVirtualLogicalSwitchPort(virtualPort.name, vip.Spec.Subnet, virtualPort.ip); err != nil {
		klog.Errorf("create virtual port with vip %s from logical switch %s: %v", virtualPort.name, vip.Spec.Subnet, err)
		return err
	}
	if vip.Spec.Type == util.SwitchLBRuleVip || vip.Status.Mac == "" {
		return nil
	}

	addresses := vip.Status.Mac + " " + virtualPort.ip
	if err := c.setVirtualLogicalSwitchPortAddresses(virtualPort.name, addresses); err != nil {
		klog.Errorf("set virtual port %s addresses %s: %v", virtualPort.name, addresses, err)
		return err
	}
	return nil
}

func (c *Controller) virtualVipParents(vip *kubeovnv1.Vip) ([]string, set.Set[string], error) {
	// vip cloud use selector to select pods as its virtual parents
	matchLabels := make(map[string]string)
	for _, v := range vip.Spec.Selector {
		key, value, ok := strings.Cut(strings.TrimSpace(v), ":")
		if !ok {
			continue
		}
		matchLabels[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: matchLabels})
	if err != nil {
		klog.Errorf("failed to convert label selector %v: %v", matchLabels, err)
		return nil, nil, err
	}
	pods, err := c.podsLister.Pods(vip.Spec.Namespace).List(selector)
	if err != nil {
		klog.Errorf("failed to list pods that meet selector requirements, %v", err)
		return nil, nil, err
	}

	var virtualParents []string
	parentNodes := make(set.Set[string])
	for _, pod := range pods {
		if !c.isLocalNode(pod.Spec.NodeName) || (c.isDistributedSharedSubnetEnabled() && !isPodAlive(pod)) {
			continue
		}
		if pod.Annotations == nil {
			// pod has no annotations
			continue
		}
		if aaps := strings.Split(pod.Annotations[util.AAPsAnnotation], ","); !slices.Contains(aaps, vip.Name) {
			continue
		}
		podName := c.getNameByPod(pod)
		podNets, err := c.getPodKubeovnNets(pod)
		if err != nil {
			klog.Errorf("failed to get pod nets %v", err)
			return nil, nil, err
		}
		for _, podNet := range podNets {
			// Skip non-OVN subnets that don't create OVN logical switch ports
			if !isOvnSubnet(podNet.Subnet) {
				continue
			}

			if podNet.Subnet.Name == vip.Spec.Subnet {
				portName := ovs.PodNameToPortName(podName, pod.Namespace, podNet.ProviderName)
				virtualParents = append(virtualParents, portName)
				if pod.Spec.NodeName != "" {
					parentNodes[pod.Spec.NodeName] = struct{}{}
				}
				key := cache.MetaObjectToName(pod).String()
				klog.Infof("enqueue update pod security for %s", key)
				c.updatePodSecurityQueue.Add(key)
				break
			}
		}
	}
	return virtualParents, parentNodes, nil
}

func (c *Controller) syncVirtualVipPortGroups(vip *kubeovnv1.Vip, virtualPorts []virtualVipPort, parentNodes set.Set[string]) error {
	subnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
	if err != nil {
		return fmt.Errorf("get subnet %s: %w", vip.Spec.Subnet, err)
	}
	if subnet.Spec.GatewayType != kubeovnv1.GWDistributedType ||
		subnet.Spec.Vpc != c.config.ClusterRouter ||
		(subnet.Spec.Vlan != "" && !subnet.Spec.LogicalGateway) ||
		subnet.Name == c.config.NodeSwitch {
		return nil
	}

	portGroups, err := c.listPortGroups(map[string]string{
		"subnet":         subnet.Name,
		"node":           "",
		networkPolicyKey: "",
	})
	if err != nil {
		return fmt.Errorf("list port groups for subnet %s: %w", subnet.Name, err)
	}

	portGroupsByNode := make(map[string]string, len(portGroups))
	stalePortGroupNames := make([]string, 0, len(portGroups))
	for _, portGroup := range portGroups {
		nodeName := portGroup.ExternalIDs["node"]
		if nodeName != "" {
			portGroupsByNode[nodeName] = portGroup.Name
		}
		if _, desired := parentNodes[nodeName]; !desired {
			stalePortGroupNames = append(stalePortGroupNames, portGroup.Name)
		}
	}

	for _, virtualPort := range virtualPorts {
		for nodeName := range parentNodes {
			pgName, ok := portGroupsByNode[nodeName]
			if !ok {
				continue
			}
			if err = c.updatePortGroupPorts(pgName, ovsdb.MutateOperationInsert, virtualPort.name); err != nil {
				return fmt.Errorf("add virtual port %s to port group %s: %w", virtualPort.name, pgName, err)
			}
		}
		if len(stalePortGroupNames) > 0 {
			if err = c.removePortFromPortGroups(virtualPort.name, stalePortGroupNames...); err != nil {
				return fmt.Errorf("remove virtual port %s from old port groups: %w", virtualPort.name, err)
			}
		}
	}
	return nil
}

func (c *Controller) deleteVirtualVipPorts(vip *kubeovnv1.Vip, retain ...virtualVipPort) error {
	portNames := make(set.Set[string])
	for _, virtualPort := range virtualVipPorts(vip) {
		portNames[virtualPort.name] = struct{}{}
	}

	if vip.Spec.Subnet != "" {
		lsps, err := c.listLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: vip.Spec.Subnet}, func(lsp *ovnnb.LogicalSwitchPort) bool {
			if lsp.Type != "virtual" {
				return false
			}
			if lsp.Name == vip.Name || lsp.Name == "vip:"+vip.Name+":ipv4" || lsp.Name == "vip:"+vip.Name+":ipv6" {
				return true
			}
			return false
		})
		if err != nil {
			return fmt.Errorf("list virtual ports for vip %s from subnet %s: %w", vip.Name, vip.Spec.Subnet, err)
		}
		for _, lsp := range lsps {
			portNames[lsp.Name] = struct{}{}
		}
	}

	if len(portNames) == 0 {
		portNames[vip.Name] = struct{}{}
	}
	names := make([]string, 0, len(portNames))
	for name := range portNames {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if slices.ContainsFunc(retain, func(port virtualVipPort) bool { return port.name == name }) {
			continue
		}
		if err := c.deleteLogicalSwitchPort(name); err != nil {
			klog.Errorf("delete virtual logical switch port %s from logical switch %s: %v", name, vip.Spec.Subnet, err)
			return err
		}
	}
	return nil
}

func (c *Controller) createOrUpdateVipCR(key, ns, subnet, v4ip, v6ip, mac string, macRepair bool) error {
	vipCR, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// Create CR with finalizer, labels and status all at once
			if _, err := c.config.KubeOvnClient.KubeovnV1().Vips().Create(context.Background(), &kubeovnv1.Vip{
				Name:       key,
				Namespace:  ns,
				Finalizers: []string{util.KubeOVNControllerFinalizer},
				Labels: map[string]string{
					util.SubnetNameLabel: subnet,
				},
				Spec: kubeovnv1.VipSpec{
					Namespace:  ns,
					Subnet:     subnet,
					V4ip:       v4ip,
					V6ip:       v6ip,
					MacAddress: mac,
				},
				Status: kubeovnv1.VipStatus{
					V4ip: v4ip,
					V6ip: v6ip,
					Mac:  mac,
				},
			}, metav1.CreateOptions{}); err != nil {
				err := fmt.Errorf("failed to create crd vip '%s', %w", key, err)
				klog.Error(err)
				return err
			}
		} else {
			err := fmt.Errorf("failed to get crd vip '%s', %w", key, err)
			klog.Error(err)
			return err
		}
	} else {
		vip := vipCR.DeepCopy()

		// Ensure labels are set correctly
		if vip.Labels == nil {
			vip.Labels = make(map[string]string)
		}
		vip.Labels[util.SubnetNameLabel] = subnet

		if vip.Status.Mac == "" && mac != "" ||
			vip.Status.V4ip == "" && v4ip != "" ||
			vip.Status.V6ip == "" && v6ip != "" ||
			(macRepair && vip.Status.Mac != mac) {
			// vip spec/status ip is only set once during creation; mac is too, except
			// for a one-time repair of a mac previously corrupted by a bug (macRepair)
			vip.Spec.Namespace = ns
			vip.Spec.V4ip = v4ip
			vip.Spec.V6ip = v6ip
			vip.Spec.MacAddress = mac

			vip.Status.V4ip = v4ip
			vip.Status.V6ip = v6ip
			vip.Status.Mac = mac
			vip.Status.Type = vip.Spec.Type

			// Ensure finalizer is added atomically with status initialization,
			// preventing a race where WaitToBeReady returns (V4ip is set) before
			// handleUpdateVirtualIP has a chance to add the finalizer.
			controllerutil.RemoveFinalizer(vip, util.DeprecatedFinalizerName)
			controllerutil.AddFinalizer(vip, util.KubeOVNControllerFinalizer)

			// Update with labels, spec, status, and finalizer in one call
			if _, err := c.config.KubeOvnClient.KubeovnV1().Vips().Update(context.Background(), vip, metav1.UpdateOptions{}); err != nil {
				err := fmt.Errorf("failed to update vip '%s', %w", key, err)
				klog.Error(err)
				return err
			}
		}
	}
	// Trigger subnet status update after CR creation or update
	c.enqueueSubnetStatusAfter(subnet, "VIP", 300*time.Millisecond)
	return nil
}

func (c *Controller) handleAddOrUpdateVipFinalizer(key string) error {
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if !cachedVip.DeletionTimestamp.IsZero() {
		return nil
	}
	newVip := cachedVip.DeepCopy()
	controllerutil.RemoveFinalizer(newVip, util.DeprecatedFinalizerName)
	controllerutil.AddFinalizer(newVip, util.KubeOVNControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedVip, newVip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn eip '%s', %v", cachedVip.Name, err)
		return err
	}
	if _, err := c.config.KubeOvnClient.KubeovnV1().Vips().Patch(context.Background(), cachedVip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to add finalizer for vip '%s', %v", cachedVip.Name, err)
		return err
	}

	// Trigger subnet status update after finalizer is processed as a fallback
	// This handles cases where finalizer was not added during creation
	// AddFinalizer is idempotent, so this is safe even if finalizer already exists
	c.enqueueSubnetStatus(cachedVip.Spec.Subnet, "VIP")
	return nil
}

func (c *Controller) handleDelVipFinalizer(key string) error {
	cachedVip, err := c.virtualIpsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	if len(cachedVip.GetFinalizers()) == 0 {
		return nil
	}
	newVip := cachedVip.DeepCopy()
	controllerutil.RemoveFinalizer(newVip, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newVip, util.KubeOVNControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedVip, newVip)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ovn eip '%s', %v", cachedVip.Name, err)
		return err
	}
	if _, err := c.config.KubeOvnClient.KubeovnV1().Vips().Patch(context.Background(), cachedVip.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to remove finalizer from vip '%s', %v", cachedVip.Name, err)
		return err
	}

	// Trigger subnet status update after finalizer is removed
	// This ensures subnet status reflects the IP release
	// Add delay to ensure API server completes the finalizer removal
	c.enqueueSubnetStatusAfter(cachedVip.Spec.Subnet, "VIP", 300*time.Millisecond)
	return nil
}

func normalizeVipAttachSubnets(values []string) []string {
	seen := make(set.Set[string], len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func vipAttachSubnets(vip *kubeovnv1.Vip) []string {
	values := slices.Clone(vip.Spec.AttachSubnets)
	if annotation := vip.Annotations[util.VipAttachSubnetsAnnotation]; annotation != "" {
		values = append(values, strings.Split(annotation, ",")...)
	}
	return normalizeVipAttachSubnets(values)
}

func vipVpcLoadBalancerNames(vpc *kubeovnv1.Vpc) []string {
	return normalizeVipAttachSubnets([]string{
		vpc.Status.TCPLoadBalancer,
		vpc.Status.TCPSessionLoadBalancer,
		vpc.Status.UDPLoadBalancer,
		vpc.Status.UDPSessionLoadBalancer,
		vpc.Status.SctpLoadBalancer,
		vpc.Status.SctpSessionLoadBalancer,
	})
}

func vipAddresses(vip *kubeovnv1.Vip) []string {
	addresses := make([]string, 0, 2)
	for _, address := range []string{vip.Status.V4ip, vip.Status.V6ip, vip.Spec.V4ip, vip.Spec.V6ip} {
		address = strings.TrimSpace(address)
		if address == "" || slices.Contains(addresses, address) {
			continue
		}
		addresses = append(addresses, address)
	}
	return addresses
}

func vipMatchesServiceAddress(vip *kubeovnv1.Vip, svc *corev1.Service) bool {
	if vip == nil || svc == nil || vip.Spec.Type != util.SwitchLBRuleVip ||
		vip.Spec.Subnet == "" || serviceScopedLBOwner(svc).kind != switchLBRuleLBOwnerKind {
		return false
	}
	for serviceVIP := range strings.SplitSeq(svc.Annotations[util.SwitchLBRuleVipsAnnotation], ",") {
		serviceVIP = strings.TrimSpace(serviceVIP)
		if serviceVIP == "" {
			continue
		}
		if slices.Contains(vipAddresses(vip), serviceVIP) {
			return true
		}
	}
	return false
}

// switchLBRuleServicesForVip matches the Service's home logical switch as well as
// its address. Subnet names are cluster-scoped, so overlapping IPs in independent
// VPCs cannot cause attachments to cross network boundaries.
func (c *Controller) switchLBRuleServicesForVip(vip *kubeovnv1.Vip) ([]*corev1.Service, error) {
	if c.servicesLister == nil {
		return nil, nil
	}
	services, err := c.servicesLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list services for vip %s: %w", vip.Name, err)
	}
	matched := make([]*corev1.Service, 0)
	for _, svc := range services {
		// Check the owner, type and address before resolving the Service network.
		if !vipMatchesServiceAddress(vip, svc) {
			continue
		}
		subnetName := svc.Annotations[util.LogicalSwitchAnnotation]
		if subnetName == "" {
			endpointSlices, err := c.endpointSlicesLister.EndpointSlices(svc.Namespace).List(labels.Set{discoveryv1.LabelServiceName: svc.Name}.AsSelector())
			if err != nil {
				return nil, fmt.Errorf("list endpoint slices for service %s/%s: %w", svc.Namespace, svc.Name, err)
			}
			endpointSlices = filterServiceEndpointSlices(svc, endpointSlices)
			if err := c.replaceEndpointSliceSecondaryIPs(svc, endpointSlices); err != nil {
				return nil, err
			}
			_, subnetName, err = c.getVpcAndSubnetForEndpoints(endpointSlices, svc)
			if err != nil {
				return nil, err
			}
		}
		if vip.Spec.Subnet == subnetName {
			matched = append(matched, svc)
		}
	}
	return matched, nil
}

func (c *Controller) serviceScopedVipLoadBalancerNames(vip *kubeovnv1.Vip) ([]string, error) {
	services, err := c.switchLBRuleServicesForVip(vip)
	if err != nil {
		return nil, err
	}
	addresses := vipAddresses(vip)
	if len(addresses) == 0 {
		return nil, nil
	}
	seen := make(set.Set[string])
	names := make([]string, 0)
	for _, svc := range services {
		for _, port := range svc.Spec.Ports {
			for _, address := range addresses {
				matched := false
				for serviceVIP := range strings.SplitSeq(svc.Annotations[util.SwitchLBRuleVipsAnnotation], ",") {
					if strings.TrimSpace(serviceVIP) == address {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
				name := serviceScopedExternalLBName(svc, port.Protocol, address)
				if name == "" {
					continue
				}
				if _, ok := seen[name]; ok {
					continue
				}
				seen[name] = struct{}{}
				names = append(names, name)
			}
		}
	}
	return names, nil
}

func (c *Controller) enqueueServicesForVip(vip *kubeovnv1.Vip) {
	if c.servicesLister == nil || c.addOrUpdateEndpointSliceQueue == nil {
		return
	}
	services, err := c.switchLBRuleServicesForVip(vip)
	if err != nil {
		klog.Errorf("failed to list services for vip %s endpoint reconcile: %v", vip.Name, err)
		return
	}
	for _, svc := range services {
		c.enqueueEndpointSliceService(cache.MetaObjectToName(svc).String(), svc)
	}
}

func (c *Controller) hasOtherVipAttachSubnet(vpcName, subnetName, vipName string) bool {
	if c.virtualIpsLister == nil {
		return false
	}
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vips while checking attach subnet %s: %v", subnetName, err)
		return true
	}
	for _, candidate := range vips {
		if candidate.Name == vipName || candidate.Spec.Type != util.SwitchLBRuleVip {
			continue
		}
		homeSubnet, err := c.subnetsLister.Get(candidate.Spec.Subnet)
		if err != nil || homeSubnet.Spec.Vpc != vpcName {
			continue
		}
		if slices.Contains(vipAttachSubnets(candidate), subnetName) {
			return true
		}
	}
	return false
}

func (c *Controller) enqueueVipAttachSubnetsForVpc(vpcName string) {
	if c.updateVirtualIPQueue == nil || c.virtualIpsLister == nil {
		return
	}
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("failed to list vips for vpc %s load balancer update: %v", vpcName, err)
		return
	}
	for _, vip := range vips {
		if vip.Spec.Type != util.SwitchLBRuleVip {
			continue
		}
		homeSubnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
		if err == nil && homeSubnet.Spec.Vpc == vpcName {
			c.updateVirtualIPQueue.Add(vip.Name)
		}
	}
}

// reconcileVipAttachSubnets attaches the home VPC's LBs to every subnet listed in
// vip.Spec.AttachSubnets and detaches them from any subnet that was previously
// attached (tracked via annotation) but is no longer in the spec.
func (c *Controller) reconcileVipAttachSubnets(vip *kubeovnv1.Vip) error {
	homeSubnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get subnet %s for vip %s: %v", vip.Spec.Subnet, vip.Name, err)
		return err
	}
	vpc, err := c.vpcsLister.Get(homeSubnet.Spec.Vpc)
	if err != nil {
		klog.Errorf("failed to get vpc %s for vip %s: %v", homeSubnet.Spec.Vpc, vip.Name, err)
		return err
	}
	lbs := vipVpcLoadBalancerNames(vpc)
	serviceLBs, err := c.serviceScopedVipLoadBalancerNames(vip)
	if err != nil {
		return err
	}
	lbs = normalizeVipAttachSubnets(append(lbs, serviceLBs...))
	c.enqueueServicesForVip(vip)
	if len(lbs) == 0 {
		return nil
	}

	previous := vipAttachSubnets(vip)
	desired := normalizeVipAttachSubnets(vip.Spec.AttachSubnets)
	for _, subnet := range previous {
		if slices.Contains(desired, subnet) || c.hasOtherVipAttachSubnet(vpc.Name, subnet, vip.Name) {
			continue
		}
		if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(subnet, ovsdb.MutateOperationDelete, lbs...); err != nil {
			return fmt.Errorf("failed to detach vpc %s load balancers from subnet %s for vip %s: %w", vpc.Name, subnet, vip.Name, err)
		}
	}
	for _, subnet := range desired {
		if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(subnet, ovsdb.MutateOperationInsert, lbs...); err != nil {
			return fmt.Errorf("failed to attach vpc %s load balancers to subnet %s for vip %s: %w", vpc.Name, subnet, vip.Name, err)
		}
	}

	desiredAnnotation := strings.Join(desired, ",")
	if vip.Annotations[util.VipAttachSubnetsAnnotation] == desiredAnnotation {
		return nil
	}
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, util.VipAttachSubnetsAnnotation, desiredAnnotation)
	if _, err := c.config.KubeOvnClient.KubeovnV1().Vips().Patch(
		context.Background(), vip.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to update attach-subnets annotation for vip %s: %w", vip.Name, err)
	}
	return nil
}

// detachAllVipAttachSubnets removes the home VPC's LBs from every subnet that was
// listed in vip.Spec.AttachSubnets or tracked by the annotation on deletion or type changes.
func (c *Controller) detachAllVipAttachSubnets(vip *kubeovnv1.Vip) error {
	// A type change must still find the load balancers owned by the old type.
	// Keep the informer object unchanged so Service reconciliation sees the new type.
	if vip.Spec.Type != util.SwitchLBRuleVip && vip.Status.Type == util.SwitchLBRuleVip {
		vip = vip.DeepCopy()
		vip.Spec.Type = util.SwitchLBRuleVip
	}
	toDetach := vipAttachSubnets(vip)
	if len(toDetach) == 0 {
		return nil
	}

	homeSubnet, err := c.subnetsLister.Get(vip.Spec.Subnet)
	if err != nil {
		klog.Errorf("failed to get subnet %s for vip %s: %v", vip.Spec.Subnet, vip.Name, err)
		return err
	}
	vpc, err := c.vpcsLister.Get(homeSubnet.Spec.Vpc)
	if err != nil {
		klog.Errorf("failed to get vpc %s for vip %s: %v", homeSubnet.Spec.Vpc, vip.Name, err)
		return err
	}
	lbs := vipVpcLoadBalancerNames(vpc)
	serviceLBs, err := c.serviceScopedVipLoadBalancerNames(vip)
	if err != nil {
		return err
	}
	lbs = normalizeVipAttachSubnets(append(lbs, serviceLBs...))
	c.enqueueServicesForVip(vip)
	if len(lbs) == 0 {
		return nil
	}
	for _, subnet := range toDetach {
		if c.hasOtherVipAttachSubnet(vpc.Name, subnet, vip.Name) {
			continue
		}
		if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(subnet, ovsdb.MutateOperationDelete, lbs...); err != nil {
			return fmt.Errorf("failed to detach vpc %s load balancers from subnet %s for vip %s: %w", vpc.Name, subnet, vip.Name, err)
		}
	}
	return nil
}

func (c *Controller) clearVipAttachSubnetsAnnotation(vip *kubeovnv1.Vip) error {
	if vip.Annotations == nil || vip.Annotations[util.VipAttachSubnetsAnnotation] == "" {
		return nil
	}
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, util.VipAttachSubnetsAnnotation)
	if _, err := c.config.KubeOvnClient.KubeovnV1().Vips().Patch(
		context.Background(), vip.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to clear attach-subnets annotation for vip %s: %w", vip.Name, err)
	}
	return nil
}

func (c *Controller) syncVipFinalizer(cl client.Client) error {
	// migrate deprecated finalizer to new finalizer
	vips := &kubeovnv1.VipList{}
	return migrateFinalizers(cl, vips, func(i int) (client.Object, client.Object) {
		if i < 0 || i >= len(vips.Items) {
			return nil, nil
		}
		return vips.Items[i].DeepCopy(), vips.Items[i].DeepCopy()
	})
}
