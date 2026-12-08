package speaker

import (
	"errors"
	"fmt"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/exp/collection/set"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/klog/v2"

	v1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// syncEIPRoutes retrieves all the EIPs attached to our GWs and starts announcing their route
func (c *Controller) syncEIPRoutes() error {
	// Retrieve the name of our gateway
	gatewayName := getGatewayName()
	if gatewayName == "" {
		return errors.New("failed to retrieve the name of the gateway, might not be running in a gateway pod")
	}

	// Create label requirements to only get EIPs attached to our NAT GW
	requirements, err := labels.NewRequirement(util.VpcNatGatewayNameLabel, selection.Equals, []string{gatewayName})
	if err != nil {
		err = fmt.Errorf("failed to create label selector requirement: %w", err)
		klog.Error(err)
		return err
	}

	// Filter all EIPs attached to our NAT GW
	eips, err := c.eipLister.List(labels.NewSelector().Add(*requirements))
	if err != nil {
		err = fmt.Errorf("failed to list EIPs attached to our GW: %w", err)
		klog.Error(err)
		return err
	}

	// Only announce the EIPs this replica holds: in an ActiveBackup gateway, the standby
	// replicas keep the NAT rules but not the EIP addresses.
	localIPs, err := localAddresses()
	if err != nil {
		klog.Error(err)
		return err
	}
	if err = c.announceEIPs(filterHeldEIPs(eips, localIPs)); err != nil {
		err = fmt.Errorf("failed to announce EIPs: %w", err)
		klog.Error(err)
		return err
	}
	return nil
}

// announceEIPs announce all the prefixes related to EIPs attached to a GW
func (c *Controller) announceEIPs(eips []*v1.IptablesEIP) error {
	expectedPrefixes := make(prefixMap)
	for _, eip := range eips {
		// Only announce EIPs marked as "ready" and with the BGP annotation set to true
		if eip.Annotations[util.BgpAnnotation] != "true" || !eip.Status.Ready {
			continue
		}

		if eip.Spec.V4ip != "" { // If we have an IPv4, add it to prefixes we should be announcing
			addExpectedPrefix(eip.Spec.V4ip, expectedPrefixes)
		}

		if eip.Spec.V6ip != "" { // If we have an IPv6, add it to prefixes we should be announcing
			addExpectedPrefix(eip.Spec.V6ip, expectedPrefixes)
		}
	}

	return c.reconcileRoutes(expectedPrefixes)
}

// filterHeldEIPs returns the EIPs whose IPv4 address is held by a local interface. The gateway
// only holds the IPv4 address of an EIP: an EIP without one is held by no replica, and announcing
// it would make every replica of the gateway announce it.
func filterHeldEIPs(eips []*v1.IptablesEIP, localIPs set.Set[string]) []*v1.IptablesEIP {
	return slices.DeleteFunc(slices.Clone(eips), func(eip *v1.IptablesEIP) bool {
		return eip.Spec.V4ip == "" || !localIPs.Contains(eip.Spec.V4ip)
	})
}

// localAddresses returns the addresses of the local interfaces.
func localAddresses() (set.Set[string], error) {
	addrs, err := netlink.AddrList(nil, netlink.FAMILY_ALL)
	if err != nil {
		return nil, fmt.Errorf("failed to list local addresses: %w", err)
	}
	ips := set.Of[string]()
	for _, addr := range addrs {
		ips.Insert(addr.IP.String())
	}
	return ips, nil
}
