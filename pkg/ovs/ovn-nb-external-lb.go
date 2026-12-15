package ovs

import (
	"fmt"
	"maps"
	"slices"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// ReconcileExternalLBLocalPort owns one shared localport per underlay switch.
func (c *OVNNbClient) ReconcileExternalLBLocalPort(subnet, uid string, enabled bool) error {
	if err := c.reconcileExternalLBLocalPort(subnet, uid, enabled); err != nil {
		return err
	}
	// Earlier builds used a name that could also identify a Pod port.
	legacy, err := c.GetLogicalSwitchPort("external-lb."+subnet, true)
	if err != nil {
		return err
	}
	if legacy == nil || legacy.Type != "localport" || !externalLBLocalPortOwned(legacy, subnet) {
		return nil
	}
	return c.deleteExternalLBLocalPort(legacy)
}

func externalLBLocalPortOwned(port *ovnnb.LogicalSwitchPort, subnet string) bool {
	return port.ExternalIDs["vendor"] == util.CniTypeName && port.ExternalIDs["role"] == util.ExternalLBPortRole && port.ExternalIDs[LogicalSwitchKey] == subnet
}

func (c *OVNNbClient) reconcileExternalLBLocalPort(subnet, uid string, enabled bool) error {
	name := util.ExternalLBLocalPortName(subnet)
	port, err := c.GetLogicalSwitchPort(name, true)
	if err != nil {
		return err
	}
	if port != nil && !externalLBLocalPortOwned(port, subnet) {
		if !enabled {
			return nil
		}
		return fmt.Errorf("logical switch port %s is not owned by external LB integration", name)
	}
	if !enabled {
		if port == nil {
			return nil
		}
		return c.deleteExternalLBLocalPort(port)
	}
	desired := &ovnnb.LogicalSwitchPort{
		UUID: ovsclient.NamedUUID(), Name: name, Type: "localport",
		Addresses: []string{"unknown"},
		Options:   map[string]string{util.ExternalLBDiscoveryOption: "true"},
		ExternalIDs: map[string]string{
			"vendor": util.CniTypeName, "role": util.ExternalLBPortRole,
			LogicalSwitchKey: subnet, "subnet-uid": uid,
		},
	}
	if port == nil {
		created, err := c.createLogicalSwitchPortIfNotExists(subnet, desired)
		if err == nil && !created {
			return fmt.Errorf("logical switch port %s was created concurrently", name)
		}
		return err
	}
	parents, err := c.ListLogicalSwitch(false, func(ls *ovnnb.LogicalSwitch) bool {
		return ls.Name == subnet || slices.Contains(ls.Ports, port.UUID)
	})
	if err != nil {
		return err
	}
	var ops []ovsdb.Operation
	var foundSubnet bool
	for _, parent := range parents {
		attached := slices.Contains(parent.Ports, port.UUID)
		var mutation ovsdb.Mutator
		if parent.Name == subnet {
			foundSubnet = true
			if attached {
				continue
			}
			mutation = ovsdb.MutateOperationInsert
		} else {
			mutation = ovsdb.MutateOperationDelete
		}
		changes, err := c.LogicalSwitchUpdatePortOp(parent.Name, port.UUID, mutation)
		if err != nil {
			return err
		}
		ops = append(ops, changes...)
	}
	if !foundSubnet {
		return fmt.Errorf("logical switch %s not found for external LB port %s", subnet, name)
	}
	if port.Type != desired.Type || !slices.Equal(port.Addresses, desired.Addresses) || len(port.PortSecurity) != 0 ||
		!maps.Equal(port.Options, desired.Options) || !maps.Equal(port.ExternalIDs, desired.ExternalIDs) {
		desired.UUID = port.UUID
		updates, err := c.UpdateLogicalSwitchPortOp(desired, &desired.Type, &desired.Addresses, &desired.PortSecurity, &desired.Options, &desired.ExternalIDs)
		if err != nil {
			return err
		}
		ops = append(ops, updates...)
	}
	return c.transactExternalLBLocalPort(port, ops)
}

func (c *OVNNbClient) deleteExternalLBLocalPort(port *ovnnb.LogicalSwitchPort) error {
	parents, err := c.ListLogicalSwitch(false, func(ls *ovnnb.LogicalSwitch) bool {
		return slices.Contains(ls.Ports, port.UUID)
	})
	if err != nil {
		return err
	}
	var ops []ovsdb.Operation
	for _, parent := range parents {
		changes, err := c.LogicalSwitchUpdatePortOp(parent.Name, port.UUID, ovsdb.MutateOperationDelete)
		if err != nil {
			return err
		}
		ops = append(ops, changes...)
	}
	return c.transactExternalLBLocalPort(port, ops)
}

func (c *OVNNbClient) transactExternalLBLocalPort(port *ovnnb.LogicalSwitchPort, ops []ovsdb.Operation) error {
	if len(ops) == 0 {
		return nil
	}
	guard, err := c.Where(port).Wait(ovsdb.WaitConditionEqual, new(0), port, &port.Name, &port.Type, &port.ExternalIDs)
	if err != nil {
		return fmt.Errorf("guard external LB port %s: %w", port.Name, err)
	}
	committed, err := c.TransactConditional("external-lb-port-reconcile", append(guard, ops...))
	if err == nil && !committed {
		return fmt.Errorf("external LB port %s changed during reconciliation", port.Name)
	}
	return err
}
