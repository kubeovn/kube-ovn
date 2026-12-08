package controller

// Active/backup arbitration of HA NAT gateways.
//
// In ActiveBackup mode a single replica, the active one, carries the traffic of the gateway:
//   - it is the only next hop of the OVN policy routes of the gateway (VPC to gateway);
//   - it alone holds the EIPs on its external interface, so it alone answers ARP for them and,
//     since the BGP speaker only announces the EIPs held locally, it alone announces them.
//
// Every replica keeps the NAT rules, which do not need the EIP to be local, so a failover only
// moves the EIP addresses with the eip-add and eip-del commands of the gateway script.
//
// The controller is the arbiter. The active replica stays active while it is healthy, otherwise
// the oldest healthy replica takes over. A failover promotes the new replica and moves the routes
// to it before demoting the former one, whose node may be gone and take long to answer. Once a
// replica that may have answered ARP for the EIPs is demoted, the active one announces them again,
// so that no peer keeps the former holder in its ARP cache.
//
// The roles only change under the role lock of the gateway (withNatGwRoleLock), which the EIP
// additions take as well: an EIP is added to the replica that is active at that time, and every
// reconcile makes sure the active replica holds all the EIPs and the others none.
//
// The role is recorded on the Pods (VpcNatGatewayActiveAnnotation) rather than in the gateway
// status: it lives and dies with the replica, and the status is rewritten as a whole by other
// handlers from a possibly stale cache. Demoted replicas keep a "false" role, which tells a later
// switch to ActiveActive that they lack the EIPs. The active replica is also given a deletion cost,
// so that a scale down or a rollout removes the standby replicas first.

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	"golang.org/x/exp/collection/set"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// Roles of the replicas of an ActiveBackup gateway, see VpcNatGatewayActiveAnnotation.
const (
	natGwRoleActive  = "true"
	natGwRoleStandby = "false"
)

// isNatGwActivePod reports whether the Pod holds the EIPs of an ActiveBackup gateway.
func isNatGwActivePod(pod *corev1.Pod) bool {
	return pod.Annotations[util.VpcNatGatewayActiveAnnotation] == natGwRoleActive
}

// natGwPodHasRole reports whether the Pod was given a role by an ActiveBackup gateway.
func natGwPodHasRole(pod *corev1.Pod) bool {
	_, ok := pod.Annotations[util.VpcNatGatewayActiveAnnotation]
	return ok
}

// natGwPodHealthy reports whether a replica can carry the traffic: running, ready, initialized
// and, when bfdUp is not nil (BFD enabled), seen up by OVN on one of its addresses.
func natGwPodHealthy(pod *corev1.Pod, bfdUp set.Set[string]) bool {
	if !podReady(pod) || pod.DeletionTimestamp != nil || natGwPodPendingInit(pod) {
		return false
	}
	if bfdUp == nil {
		return true
	}
	for _, podIP := range pod.Status.PodIPs {
		if bfdUp.Contains(podIP.IP) {
			return true
		}
	}
	return false
}

// electNatGwActivePod returns the replica that must carry the traffic, nil if none is healthy.
// The current active replica is kept while healthy so that a recovered replica does not take
// the traffic back; otherwise the oldest healthy replica, the most proven one, is elected.
func electNatGwActivePod(pods []*corev1.Pod, bfdUp set.Set[string]) *corev1.Pod {
	var elected *corev1.Pod
	for _, pod := range pods {
		if !natGwPodHealthy(pod, bfdUp) {
			continue
		}
		if elected == nil || natGwPodPreferred(pod, elected) {
			elected = pod
		}
	}
	return elected
}

// natGwPodPreferred reports whether pod is a better active replica than other.
func natGwPodPreferred(pod, other *corev1.Pod) bool {
	if isNatGwActivePod(pod) != isNatGwActivePod(other) {
		return isNatGwActivePod(pod)
	}
	if !pod.CreationTimestamp.Equal(&other.CreationTimestamp) {
		return pod.CreationTimestamp.Before(&other.CreationTimestamp)
	}
	return pod.Name < other.Name
}

// natGwActivePod returns the replica holding the EIPs, nil if none does.
func natGwActivePod(pods []*corev1.Pod) *corev1.Pod {
	for _, pod := range pods {
		if isNatGwActivePod(pod) && pod.DeletionTimestamp == nil {
			return pod
		}
	}
	return nil
}

// natGwActivePodName returns the name of the replica holding the EIPs, for the gateway status.
func natGwActivePodName(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) string {
	if pod := natGwActivePod(pods); pod != nil && util.IsNatGwActiveBackup(gw) {
		return pod.Name
	}
	return ""
}

// natGwBFDUpIPs returns the gateway addresses OVN sees up over BFD, nil when BFD is disabled.
func (c *Controller) natGwBFDUpIPs(gw *kubeovnv1.VpcNatGateway) (set.Set[string], error) {
	if !gw.Spec.BFD.Enabled {
		return nil, nil
	}
	bfds, err := c.findBFD(map[string]string{ovs.ExternalIDVpcNatGateway: gw.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to list BFD sessions of nat gw %s: %w", gw.Name, err)
	}
	up := set.Of[string]()
	for _, bfd := range bfds {
		if bfd.Status != nil && *bfd.Status == ovnnb.BFDStatusUp {
			up.Insert(bfd.DstIP)
		}
	}
	return up, nil
}

// natGwEipAddrs returns the addresses, with their prefix length, of the EIPs of the gateway
// in the format of the eip-add and eip-del commands.
func (c *Controller) natGwEipAddrs(gw *kubeovnv1.VpcNatGateway) ([]string, error) {
	eips, err := c.iptablesEipsLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("failed to list eips: %w", err)
	}
	var addrs []string
	for _, eip := range eips {
		if eip.Spec.NatGwDp != gw.Name || !eip.DeletionTimestamp.IsZero() || eip.Status.IP == "" {
			continue
		}
		// One broken EIP must not prevent the others from failing over: skip it.
		subnet, err := c.subnetsLister.Get(util.GetExternalNetwork(eip.Spec.ExternalSubnet))
		if err != nil {
			klog.Errorf("failed to get external subnet of eip %s, not moving it: %v", eip.Name, err)
			continue
		}
		v4Cidr, _ := util.SplitStringIP(subnet.Spec.CIDRBlock)
		addr, err := util.GetIPAddrWithMask(eip.Status.IP, v4Cidr)
		if err != nil {
			klog.Errorf("failed to get address of eip %s, not moving it: %v", eip.Name, err)
			continue
		}
		addrs = append(addrs, addr)
	}
	return addrs, nil
}

// natGwActiveDeletionCost is the deletion cost of the active replica: higher than the default of
// the standby replicas, so the ReplicaSet deletes them first.
const natGwActiveDeletionCost = "100"

// setNatGwRole records the role of a replica: active, standby, or none once the gateway is back to
// ActiveActive. The given Pod is updated as well, so that the rest of the reconcile sees the role.
func (c *Controller) setNatGwRole(pod *corev1.Pod, role string) error {
	patch := util.KVPatch{util.VpcNatGatewayActiveAnnotation: nil, corev1.PodDeletionCost: nil}
	if role != "" {
		patch[util.VpcNatGatewayActiveAnnotation] = role
	}
	if role == natGwRoleActive {
		patch[corev1.PodDeletionCost] = natGwActiveDeletionCost
	}
	if err := util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name, patch); err != nil {
		return fmt.Errorf("failed to set the role of pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	for key, value := range patch {
		if value == nil {
			delete(pod.Annotations, key)
		} else {
			pod.Annotations[key] = value.(string)
		}
	}
	return nil
}

// withNatGwRoleLock runs fn under the role lock of the gateway, see natGwRoleKeyMutex.
func (c *Controller) withNatGwRoleLock(gwName string, fn func() error) error {
	c.natGwRoleKeyMutex.LockKey(gwName)
	defer func() { _ = c.natGwRoleKeyMutex.UnlockKey(gwName) }()
	return fn()
}

// reconcileNatGwActiveBackup elects the active replica of the gateway and moves the EIPs to it.
// It returns the replica the traffic must be routed to, nil in ActiveActive mode. The other
// replicas keep their EIPs until demoteNatGwStandbyPods, to be called once the routes moved.
func (c *Controller) reconcileNatGwActiveBackup(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) (*corev1.Pod, error) {
	if !util.IsNatGwActiveBackup(gw) {
		return nil, c.restoreNatGwActiveActive(gw, pods)
	}

	bfdUp, err := c.natGwBFDUpIPs(gw)
	if err != nil {
		return nil, err
	}
	active := electNatGwActivePod(pods, bfdUp)
	if active == nil {
		// Moving the EIPs away from the current holder cannot restore the traffic, and the
		// holder may still forward it: leave everything as is until a replica is healthy.
		klog.Warningf("nat gw %s has no healthy replica to elect", gw.Name)
		return natGwActivePod(pods), nil
	}
	// The active replica is given every EIP on each reconcile, which also covers an EIP that was
	// added to the former active replica during a failover. eip-add only announces the addresses
	// it adds with a gratuitous ARP, which moves them in the ARP caches of the peers.
	addrs, err := c.natGwEipAddrs(gw)
	if err != nil {
		return nil, err
	}
	if len(addrs) != 0 {
		if err = c.execNatGwRules(active, natGwEipAdd, addrs); err != nil {
			return nil, fmt.Errorf("failed to move eips of nat gw %s to pod %s: %w", gw.Name, active.Name, err)
		}
	}
	if isNatGwActivePod(active) {
		return active, nil
	}
	if err = c.setNatGwRole(active, natGwRoleActive); err != nil {
		return nil, err
	}
	c.recordResourceEvent(gw, corev1.EventTypeNormal, "ActiveInstanceElected",
		fmt.Sprintf("Pod %s is the active instance of VpcNatGateway %s", active.Name, gw.Name))
	return active, nil
}

// demoteNatGwStandbyPods removes the EIPs from every replica but the active one. It runs on every
// reconcile: a replica may still hold EIPs from a previous term, from ActiveActive mode, or from
// an EIP added during the election. Once a replica that may have held the EIPs is demoted, the
// active replica announces them again: the demoted replica may have answered ARP requests after
// the promotion, and its peers would keep it in their ARP cache.
func (c *Controller) demoteNatGwStandbyPods(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod, active *corev1.Pod) error {
	if !util.IsNatGwActiveBackup(gw) || active == nil || !isNatGwActivePod(active) {
		return nil
	}
	addrs, err := c.natGwEipAddrs(gw)
	if err != nil {
		return err
	}
	reannounce := false
	for _, pod := range pods {
		wasActive := isNatGwActivePod(pod)
		// Not configured yet, a replica holds no EIP and cannot run the script anyway.
		if pod == active || pod.DeletionTimestamp != nil || (!wasActive && natGwPodPendingInit(pod)) {
			continue
		}
		// A standby replica holds no EIP; any other one may hold them: the former active
		// replica, or a replica left from ActiveActive mode.
		mayHoldEips := pod.Annotations[util.VpcNatGatewayActiveAnnotation] != natGwRoleStandby
		if len(addrs) != 0 {
			if err = c.execNatGwRules(pod, natGwEipDel, addrs); err != nil {
				if wasActive {
					// The former active replica may still answer for the EIPs: fence it.
					c.fenceNatGwPod(gw, pod, err)
					reannounce = true
				} else {
					klog.Errorf("failed to remove eips from standby pod %s/%s of nat gw %s: %v", pod.Namespace, pod.Name, gw.Name, err)
				}
				continue
			}
			reannounce = reannounce || mayHoldEips
		}
		if mayHoldEips {
			if err = c.setNatGwRole(pod, natGwRoleStandby); err != nil {
				return err
			}
		}
	}
	if reannounce {
		// Not worth failing the reconcile for: the EIPs were announced when they were added.
		if err = c.execNatGwRules(active, natGwEipGarp, addrs); err != nil {
			klog.Warningf("failed to announce the eips of nat gw %s from pod %s/%s again: %v", gw.Name, active.Namespace, active.Name, err)
		}
	}
	return nil
}

// fenceNatGwPod deletes a former active replica that could not be demoted. The kubelet stops it,
// and with it its EIPs, as soon as it can, even after a network partition.
func (c *Controller) fenceNatGwPod(gw *kubeovnv1.VpcNatGateway, pod *corev1.Pod, cause error) {
	klog.Errorf("failed to demote pod %s/%s of nat gw %s, deleting it: %v", pod.Namespace, pod.Name, gw.Name, cause)
	err := c.config.KubeClient.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name,
		metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))})
	if err != nil && !k8serrors.IsNotFound(err) {
		klog.Errorf("failed to delete pod %s/%s of nat gw %s: %v", pod.Namespace, pod.Name, gw.Name, err)
		return
	}
	c.recordResourceEvent(gw, corev1.EventTypeWarning, "ActiveInstanceFenced",
		fmt.Sprintf("Deleted pod %s, which could not release the EIPs of VpcNatGateway %s", pod.Name, gw.Name))
}

// restoreNatGwActiveActive gives the EIPs back to every replica once a gateway leaves
// ActiveBackup mode, then clears the roles. Any role left on a replica means that the gateway
// was in ActiveBackup mode and that some replica may lack the EIPs.
func (c *Controller) restoreNatGwActiveActive(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) error {
	if !slices.ContainsFunc(pods, natGwPodHasRole) {
		return nil
	}
	addrs, err := c.natGwEipAddrs(gw)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil || natGwPodPendingInit(pod) {
			continue
		}
		if len(addrs) != 0 {
			if err = c.execNatGwRules(pod, natGwEipAdd, addrs); err != nil {
				return fmt.Errorf("failed to restore eips of nat gw %s in pod %s: %w", gw.Name, pod.Name, err)
			}
		}
	}
	for _, pod := range pods {
		if natGwPodHasRole(pod) {
			if err = c.setNatGwRole(pod, ""); err != nil {
				return err
			}
		}
	}
	return nil
}
