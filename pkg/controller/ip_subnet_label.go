package controller

import (
	"context"
	"errors"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func setCurrentIPSubnetLabels(ipLabels map[string]string, subnetName string) bool {
	changed := false
	if ipLabels[util.SubnetNameLabel] != subnetName {
		ipLabels[util.SubnetNameLabel] = subnetName
		changed = true
	}
	if value, ok := ipLabels[subnetName]; !ok || value != "" {
		ipLabels[subnetName] = ""
		changed = true
	}
	return changed
}

func ipDynamicSubnetNames(ip *kubeovnv1.IP) map[string]struct{} {
	names := make(map[string]struct{}, 1+len(ip.Spec.AttachSubnets))
	if ip.Spec.Subnet != "" {
		names[ip.Spec.Subnet] = struct{}{}
	}
	for _, name := range ip.Spec.AttachSubnets {
		if name != "" {
			names[name] = struct{}{}
		}
	}
	return names
}

// normalizeIPSubnetLabels aligns an IP CR's subnet labels with its spec.
// knownSubnets identifies dynamic {subnetName: ""} labels. Other labels are preserved.
// It returns true when labels were changed.
func normalizeIPSubnetLabels(ip *kubeovnv1.IP, knownSubnets map[string]struct{}) bool {
	if ip == nil || ip.Spec.Subnet == "" {
		return false
	}
	if ip.Labels == nil {
		ip.Labels = map[string]string{}
	}
	changed := false
	desired := ipDynamicSubnetNames(ip)
	for key := range ip.Labels {
		if _, known := knownSubnets[key]; !known {
			continue
		}
		if _, keep := desired[key]; keep {
			continue
		}
		delete(ip.Labels, key)
		changed = true
	}
	if setCurrentIPSubnetLabels(ip.Labels, ip.Spec.Subnet) {
		changed = true
	}
	return changed
}

// reconcileIPSubnetLabels removes subnet labels left behind by older releases
// and makes ovn.kubernetes.io/subnet match spec.subnet. It runs before subnet
// status is recalculated so an upgraded controller does not keep counting an IP
// against a subnet it no longer uses.
func (c *Controller) reconcileIPSubnetLabels(ctx context.Context) error {
	if c.ipIndexer == nil {
		return errors.New("ip indexer is not initialized")
	}
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list subnets for IP label reconciliation: %w", err)
	}
	knownSubnets := make(map[string]struct{}, len(subnets))
	for _, subnet := range subnets {
		knownSubnets[subnet.Name] = struct{}{}
	}
	ips, err := c.ipsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list IPs for subnet label reconciliation: %w", err)
	}
	for _, cached := range ips {
		if cached == nil || cached.Spec.Subnet == "" || (cached.DeletionTimestamp != nil && !cached.DeletionTimestamp.IsZero()) {
			continue
		}
		current := cached.DeepCopy()
		reconciled := false
		for attempt := range 3 {
			updated := current.DeepCopy()
			if !normalizeIPSubnetLabels(updated, knownSubnets) {
				if err = c.ipIndexer.Update(current); err != nil {
					return fmt.Errorf("update IP indexer for %s: %w", current.Name, err)
				}
				reconciled = true
				break
			}
			result, err := c.config.KubeOvnClient.KubeovnV1().IPs().Update(ctx, updated, metav1.UpdateOptions{})
			if err != nil {
				if !k8serrors.IsConflict(err) {
					return fmt.Errorf("update IP %s subnet labels: %w", cached.Name, err)
				}
				if attempt == 2 {
					break
				}
				current, err = c.config.KubeOvnClient.KubeovnV1().IPs().Get(ctx, cached.Name, metav1.GetOptions{})
				if err != nil {
					return fmt.Errorf("get IP %s after label update conflict: %w", cached.Name, err)
				}
				continue
			}
			reconciled = true
			if err := c.ipIndexer.Update(result); err != nil {
				return fmt.Errorf("update IP indexer for %s: %w", result.Name, err)
			}
			if c.updateSubnetStatusQueue != nil {
				c.updateSubnetStatusQueue.Add(cached.Spec.Subnet)
				c.updateSubnetStatusQueue.Add(result.Spec.Subnet)
			}
			for key := range cached.Labels {
				if _, ok := knownSubnets[key]; !ok || c.updateSubnetStatusQueue == nil {
					continue
				}
				c.updateSubnetStatusQueue.Add(key)
			}
			klog.Infof("reconciled subnet labels for IP %s", result.Name)
			break
		}
		if !reconciled {
			return fmt.Errorf("reconcile subnet labels for IP %s after repeated conflicts", cached.Name)
		}
	}
	return nil
}
