package controller

import (
	"errors"

	netv1 "k8s.io/api/networking/v1"
	v1alpha1 "sigs.k8s.io/network-policy-api/apis/v1alpha1"
	v1beta1 "sigs.k8s.io/network-policy-api/apis/v1beta1"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"golang.org/x/exp/collection/set"

	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// networkPolicyACLBuilder owns the policy-specific ACL operation builders.
// They resolve address-set semantics, meters, ACL names, logging, and policy
// tiers, so they are intentionally kept as an optional domain capability
// rather than being added to the generic table CRUD interface.
type networkPolicyACLBuilder interface {
	UpdateDefaultBlockACLOps(npName, pgName, direction string, loggingEnabled, lax bool, logRate int) ([]ovsdb.Operation, error)
	UpdateDefaultBlockExceptionsACLOps(npName, pgName, npNamespace, direction string) ([]ovsdb.Operation, error)
	UpdateIngressACLOps(pgName, asIngressName, asExceptName, protocol, aclName string, ports []netv1.NetworkPolicyPort, logEnable bool, logActions []ovnnb.ACLAction, logRate int, namedPortMap map[string]*util.NamedPortInfo) ([]ovsdb.Operation, error)
	UpdateEgressACLOps(pgName, asEgressName, asExceptName, protocol, aclName string, ports []netv1.NetworkPolicyPort, logEnable bool, logActions []ovnnb.ACLAction, logRate int, namedPortMap map[string]*util.NamedPortInfo) ([]ovsdb.Operation, error)
	UpdateIngressIPBlockACLOps(pgName, protocol, aclName string, ipBlocks []netv1.IPBlock, ports []netv1.NetworkPolicyPort, logEnable bool, logActions []ovnnb.ACLAction, logRate int, namedPortMap map[string]*util.NamedPortInfo) ([]ovsdb.Operation, error)
	UpdateEgressIPBlockACLOps(pgName, protocol, aclName string, ipBlocks []netv1.IPBlock, ports []netv1.NetworkPolicyPort, logEnable bool, logActions []ovnnb.ACLAction, logRate int, namedPortMap map[string]*util.NamedPortInfo) ([]ovsdb.Operation, error)
}

// adminNetworkPolicyACLBuilder builds ACL operations for both ANP and BANP.
type adminNetworkPolicyACLBuilder interface {
	UpdateAnpRuleACLOps(pgName, asName, protocol, aclName string, priority int, action ovnnb.ACLAction, logActions []ovnnb.ACLAction, ports []v1alpha1.AdminNetworkPolicyPort, isIngress, isBanp bool) ([]ovsdb.Operation, error)
}

// clusterNetworkPolicyACLBuilder builds ACL operations for CNP.
type clusterNetworkPolicyACLBuilder interface {
	UpdateCnpRuleACLOps(pgName, asName, protocol, aclName string, priority int, action ovnnb.ACLAction, logActions []ovnnb.ACLAction, ports []v1beta1.ClusterNetworkPolicyProtocol, isIngress bool, tier int) ([]ovsdb.Operation, error)
}

func (c *Controller) networkPolicyACLBuilder() (networkPolicyACLBuilder, error) {
	if provider, ok := c.OVNNbTables.(networkPolicyACLBuilder); ok {
		return provider, nil
	}
	// Legacy clients remain a test and upgrade compatibility adapter. Production
	// wiring always installs the same concrete client as Provider.
	if c.OVNNbTables == nil {
		if provider, ok := c.OVNNbClient.(networkPolicyACLBuilder); ok {
			return provider, nil
		}
	}
	return nil, errors.New("OVN NB table provider does not support network policy ACL operations")
}

func (c *Controller) adminNetworkPolicyACLBuilder() (adminNetworkPolicyACLBuilder, error) {
	if provider, ok := c.OVNNbTables.(adminNetworkPolicyACLBuilder); ok {
		return provider, nil
	}
	if c.OVNNbTables == nil {
		if provider, ok := c.OVNNbClient.(adminNetworkPolicyACLBuilder); ok {
			return provider, nil
		}
	}
	return nil, errors.New("OVN NB table provider does not support admin network policy ACL operations")
}

func (c *Controller) clusterNetworkPolicyACLBuilder() (clusterNetworkPolicyACLBuilder, error) {
	if provider, ok := c.OVNNbTables.(clusterNetworkPolicyACLBuilder); ok {
		return provider, nil
	}
	if c.OVNNbTables == nil {
		if provider, ok := c.OVNNbClient.(clusterNetworkPolicyACLBuilder); ok {
			return provider, nil
		}
	}
	return nil, errors.New("OVN NB table provider does not support cluster network policy ACL operations")
}

func (c *Controller) reconcilePortDHCPOptionsBackend(
	lsName, portName string, subnetDHCP *ovs.DHCPOptionsUUIDs, cidrBlock, gateway, v4Options, v6Options string, mtu int,
) (*ovs.DHCPOptionsUUIDs, bool, error) {
	if c.OVNNbTables == nil {
		if c.OVNNbClient == nil {
			return nil, false, errors.New("OVN NB table provider is nil")
		}
		return c.OVNNbClient.ReconcilePortDHCPOptions(lsName, portName, subnetDHCP, cidrBlock, gateway, v4Options, v6Options, mtu)
	}
	return c.updatePortDHCPOptionsTable(lsName, portName, subnetDHCP, cidrBlock, gateway, v4Options, v6Options, mtu)
}

func (c *Controller) reconcileGatewayBFDWithCleanupBackend(
	bfdIP, lrpName string, nextHops set.Set[string], minTX, minRX, multiplier int32, externalIDs map[string]string,
) (map[string]string, error) {
	if c.OVNNbTables == nil {
		if c.OVNNbClient == nil {
			return nil, errors.New("OVN NB table provider is nil")
		}
		return reconcileGatewayBFDWithCleanup(c.OVNNbClient, bfdIP, lrpName, nextHops, minTX, minRX, multiplier, externalIDs)
	}
	return reconcileGatewayBFDWithCleanup(gatewayTableClient{c}, bfdIP, lrpName, nextHops, minTX, minRX, multiplier, externalIDs)
}

func (c *Controller) reconcileGatewayBFDBackend(
	bfdIP, lrpName string, nextHops set.Set[string], minTX, minRX, multiplier int32, externalIDs map[string]string,
) (set.Set[string], map[string]string, set.Set[string], error) {
	if c.OVNNbTables == nil {
		if c.OVNNbClient == nil {
			return nil, nil, nil, errors.New("OVN NB table provider is nil")
		}
		return reconcileGatewayBFD(c.OVNNbClient, bfdIP, lrpName, nextHops, minTX, minRX, multiplier, externalIDs)
	}
	return reconcileGatewayBFD(gatewayTableClient{c}, bfdIP, lrpName, nextHops, minTX, minRX, multiplier, externalIDs)
}

func (c *Controller) cleanupStaleBFDBackend(staleBFDIDs set.Set[string]) error {
	if c.OVNNbTables == nil {
		if c.OVNNbClient == nil {
			return errors.New("OVN NB table provider is nil")
		}
		return cleanupStaleBFD(c.OVNNbClient, staleBFDIDs)
	}
	return cleanupStaleBFD(gatewayTableClient{c}, staleBFDIDs)
}
