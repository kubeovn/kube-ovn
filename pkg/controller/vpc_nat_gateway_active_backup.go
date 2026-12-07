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
// the oldest healthy replica takes over. The role is recorded on the Pod once it holds the EIPs
// (VpcNatGatewayActiveAnnotation) rather than in the gateway status: it lives and dies with the
// replica, and the status is rewritten as a whole by other handlers from a possibly stale cache.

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

// isNatGwActivePod reports whether the Pod holds the EIPs of an ActiveBackup gateway.
func isNatGwActivePod(pod *corev1.Pod) bool {
	return pod.Annotations[util.VpcNatGatewayActiveAnnotation] == "true"
}

// natGwPodHealthy reports whether a replica can carry the traffic: running, ready, initialized
// and, when bfdUp is not nil (BFD enabled), seen up by OVN on one of its addresses.
func natGwPodHealthy(pod *corev1.Pod, bfdUp set.Set[string]) bool {
	if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil || natGwPodPendingInit(pod) {
		return false
	}
	ready := false
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			ready = cond.Status == corev1.ConditionTrue
		}
	}
	if !ready || bfdUp == nil {
		return ready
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

// setNatGwActiveAnnotation records, or clears, the active role on a replica. The given Pod is
// updated as well, so that the rest of the reconcile sees the new role.
func (c *Controller) setNatGwActiveAnnotation(pod *corev1.Pod, active bool) error {
	var value any
	if active {
		value = "true"
	}
	if err := util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(pod.Namespace), pod.Name,
		util.KVPatch{util.VpcNatGatewayActiveAnnotation: value}); err != nil {
		return fmt.Errorf("failed to set the active role of pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	if active {
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[util.VpcNatGatewayActiveAnnotation] = "true"
	} else {
		delete(pod.Annotations, util.VpcNatGatewayActiveAnnotation)
	}
	return nil
}

// reconcileNatGwActiveBackup elects the active replica of the gateway and moves the EIPs to it.
// It returns the replica the traffic must be routed to, nil in ActiveActive mode.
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
	addrs, err := c.natGwEipAddrs(gw)
	if err != nil {
		return nil, err
	}

	// Demote the other replicas first, and on every reconcile: a replica may still hold EIPs
	// from a previous term, from ActiveActive mode, or from an EIP added during the election.
	for _, pod := range pods {
		if pod == active || pod.DeletionTimestamp != nil {
			continue
		}
		wasActive := isNatGwActivePod(pod)
		if !wasActive && natGwPodPendingInit(pod) {
			// Not configured yet, so it holds no EIP and cannot run the script anyway.
			continue
		}
		if len(addrs) != 0 {
			if err = c.execNatGwRules(pod, natGwEipDel, addrs); err != nil {
				if wasActive {
					// The former active replica may still answer for the EIPs: fence it.
					c.fenceNatGwPod(gw, pod, err)
				} else {
					klog.Errorf("failed to remove eips from standby pod %s/%s of nat gw %s: %v", pod.Namespace, pod.Name, gw.Name, err)
				}
				continue
			}
		}
		if wasActive {
			if err = c.setNatGwActiveAnnotation(pod, false); err != nil {
				return nil, err
			}
		}
	}

	if isNatGwActivePod(active) {
		return active, nil
	}
	// eip-add also sends gratuitous ARPs, which moves the EIPs in the ARP caches of the peers.
	if len(addrs) != 0 {
		if err = c.execNatGwRules(active, natGwEipAdd, addrs); err != nil {
			return nil, fmt.Errorf("failed to move eips of nat gw %s to pod %s: %w", gw.Name, active.Name, err)
		}
	}
	if err = c.setNatGwActiveAnnotation(active, true); err != nil {
		return nil, err
	}
	c.recordResourceEvent(gw, corev1.EventTypeNormal, "ActiveInstanceElected",
		fmt.Sprintf("Pod %s is the active instance of VpcNatGateway %s", active.Name, gw.Name))
	return active, nil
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
// ActiveBackup mode, then clears the active role.
func (c *Controller) restoreNatGwActiveActive(gw *kubeovnv1.VpcNatGateway, pods []*corev1.Pod) error {
	if !slices.ContainsFunc(pods, isNatGwActivePod) {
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
		if isNatGwActivePod(pod) {
			if err = c.setNatGwActiveAnnotation(pod, false); err != nil {
				return err
			}
		}
	}
	return nil
}
