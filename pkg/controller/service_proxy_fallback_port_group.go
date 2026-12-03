package controller

import (
	"fmt"
	"slices"
	"strings"

	"golang.org/x/exp/collection/set"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const serviceProxyFallbackPortGroupKey = "serviceProxyFallback"

func (c *Controller) needsServiceProxyFallbackReroute(subnet *kubeovnv1.Subnet) bool {
	return c.subnetUsesNodeServiceProxy(subnet) && subnet.Spec.GatewayType == kubeovnv1.GWCentralizedType &&
		(!c.config.EnableOvnLB || !subnetEnablesServiceLB(subnet, c.config.EnableOvnLB))
}

func serviceProxyFallbackPortGroupName(subnetName, nodeName string) string {
	return "service.proxy." + util.Sha256Hash([]byte(subnetName+"/"+nodeName))
}

// Intersect port UUIDs, not IPs: isolated VLANs can reuse an overlay Pod's IP
// on another node. A node-wide address set cannot identify that Pod's node.
func (c *Controller) syncServiceProxyFallbackPortGroup(subnet *kubeovnv1.Subnet, nodeName string) error {
	pgName := serviceProxyFallbackPortGroupName(subnet.Name, nodeName)
	if err := c.createPortGroup(pgName, map[string]string{
		serviceProxyFallbackPortGroupKey: "true", "subnet": subnet.Name, "node": nodeName,
	}); err != nil {
		return fmt.Errorf("create service proxy fallback port group %s: %w", pgName, err)
	}
	pg, err := c.getPortGroup(pgName, false)
	if err != nil {
		return err
	}
	nodePG, err := c.getPortGroup(strings.ReplaceAll(util.NodeLspName(nodeName), "-", "."), true)
	if err != nil {
		return err
	}
	portsOnNode := set.Of[string]()
	if nodePG != nil {
		portsOnNode.UnionWith(set.Of(nodePG.Ports...))
	}
	ports, err := c.listLogicalSwitchPorts(true, map[string]string{logicalSwitchKey: subnet.Name},
		func(port *ovnnb.LogicalSwitchPort) bool { return portsOnNode.Contains(port.UUID) })
	if err != nil {
		return err
	}
	portIDs := set.Of[string]()
	portNames := make([]string, 0, len(ports))
	for _, port := range ports {
		portIDs.Insert(port.UUID)
		portNames = append(portNames, port.Name)
	}
	if portIDs.Equal(set.Of[string](pg.Ports...)) {
		return nil
	}
	if err := c.setPortGroupPorts(pgName, portNames); err != nil {
		return fmt.Errorf("update service proxy fallback port group %s: %w", pgName, err)
	}
	return nil
}

// Refresh both the new node and any previous node before finishing Pod routing.
func (c *Controller) syncServiceProxyFallbackPodPort(subnet *kubeovnv1.Subnet, nodeName, portName string) error {
	if !c.needsServiceProxyFallbackReroute(subnet) {
		return nil
	}
	port, err := c.getLogicalSwitchPort(portName, false)
	if err != nil {
		return err
	}
	groups, err := c.listPortGroups(buildPolicyRouteExternalIDs(subnet.Name,
		map[string]string{serviceProxyFallbackPortGroupKey: "true"}))
	if err != nil {
		return err
	}
	for _, pg := range groups {
		if pg.ExternalIDs["node"] != nodeName && slices.Contains(pg.Ports, port.UUID) {
			if err := c.syncServiceProxyFallbackPortGroup(subnet, pg.ExternalIDs["node"]); err != nil {
				return err
			}
		}
	}
	return c.syncServiceProxyFallbackPortGroup(subnet, nodeName)
}

func (c *Controller) deleteStaleServiceProxyFallbackPortGroups(subnet *kubeovnv1.Subnet, desired set.Set[string]) error {
	groups, err := c.listPortGroups(buildPolicyRouteExternalIDs(subnet.Name,
		map[string]string{serviceProxyFallbackPortGroupKey: "true"}))
	if err != nil {
		return err
	}
	for _, pg := range groups {
		if _, ok := desired[pg.Name]; !ok {
			if err := c.deletePortGroups(pg.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// Run after refreshing node groups, including after a controller restart. The
// owner tag keeps these groups separate from network-policy and security groups.
func (c *Controller) syncServiceProxyFallbackPortGroups() error {
	groups, err := c.listPortGroups(map[string]string{
		"vendor": util.CniTypeName, serviceProxyFallbackPortGroupKey: "true",
	})
	if err != nil {
		return err
	}
	for _, pg := range groups {
		subnet, err := c.subnetsLister.Get(pg.ExternalIDs["subnet"])
		if err != nil && !k8serrors.IsNotFound(err) {
			return err
		}
		node, err := c.nodesLister.Get(pg.ExternalIDs["node"])
		if err != nil && !k8serrors.IsNotFound(err) {
			return err
		}
		if subnet != nil && node != nil && c.needsServiceProxyFallbackReroute(subnet) && node.Annotations[util.IPAddressAnnotation] != "" {
			if err := c.syncServiceProxyFallbackPortGroup(subnet, node.Name); err != nil {
				return err
			}
			continue
		}
		if err := c.deleteServiceProxyFallbackPortGroup(&pg); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) deleteServiceProxyFallbackPortGroup(pg *ovnnb.PortGroup) error {
	externalIDs := buildPolicyRouteExternalIDs(pg.ExternalIDs["subnet"], map[string]string{
		"isServiceProxyFallbackReroutePolicy": "true", "node": pg.ExternalIDs["node"],
	})
	policies, err := c.listLogicalRouterPolicies(c.config.ClusterRouter, -1, externalIDs, true)
	if err != nil {
		return err
	}
	for _, policy := range policies {
		if err := c.deleteLogicalRouterPolicyByUUID(c.config.ClusterRouter, policy.UUID); err != nil {
			return err
		}
	}
	return c.deletePortGroups(pg.Name)
}
