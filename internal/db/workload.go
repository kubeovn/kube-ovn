package db

import (
	"context"
	"fmt"
	"slices"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
)

const (
	dhcpPortKey = "port"
)

type Workload struct {
	Switch, Name, Addresses string
	DHCPv4, DHCPv6          *nb.DHCPOptions
}

func (d *Databases) PutWorkload(ctx context.Context, p Workload) error {
	if p.Switch == "" || p.Name == "" || p.Addresses == "" {
		return fmt.Errorf("incomplete workload port %q", p.Name)
	}
	return d.workload(ctx, p)
}

func (d *Databases) DeleteWorkload(ctx context.Context, name string) error {
	return d.workload(ctx, Workload{Name: name})
}

func (tx *transaction) clearLeases(name string) {
	var lease nb.DHCPOptions
	owned := model.Condition{Field: &lease.ExternalIDs, Function: ovsdb.ConditionIncludes, Value: map[string]string{dhcpPortKey: name}}
	tx.add(tx.WhereAll(&lease, owned).Delete())
}

func (tx *transaction) lease(name string, opts *nb.DHCPOptions) *string {
	if opts == nil {
		return nil
	}
	lease := nb.DHCPOptions{Cidr: opts.Cidr, Options: opts.Options, ExternalIDs: map[string]string{dhcpPortKey: name}}
	tx.put(&lease, &lease.UUID)
	return &lease.UUID
}

func (d *Databases) workload(ctx context.Context, p Workload) error {
	tx, err := d.transaction(ctx, NB)
	if err != nil {
		return err
	}
	port := &nb.LogicalSwitchPort{Name: p.Name}
	tx.add(tx.Where(port).Select(port, &port.Type, &port.ExternalIDs))
	var ports []*nb.LogicalSwitchPort
	var switches []*nb.LogicalSwitch
	targets := []any{&ports}
	if p.Switch != "" {
		sw := &nb.LogicalSwitch{Name: p.Switch}
		tx.add(tx.WhereAll(sw, equal(&sw.Name, p.Switch)).Select(sw, &sw.Ports))
		targets = append(targets, &switches)
	}
	global, err := tx.snapshot(ctx, targets...)
	if err != nil {
		return err
	}
	old := first(ports)
	if old != nil && (old.Type != "" || old.ExternalIDs[owner] == infrastructure) {
		return fmt.Errorf("refusing to modify infrastructure port %s", p.Name)
	}

	// DHCP_Options is a root table. Remove previous leases even when a
	// logical switch has already been retired or a family was disabled.
	tx.clearLeases(p.Name)
	if p.Switch == "" {
		if old != nil {
			var sw nb.LogicalSwitch
			refs := []string{old.UUID}
			hasPort := model.Condition{Field: &sw.Ports, Function: ovsdb.ConditionIncludes, Value: refs}
			detach := model.Mutation{Field: &sw.Ports, Mutator: ovsdb.MutateOperationDelete, Value: refs}
			tx.add(tx.WhereAll(&sw, hasPort).Mutate(&sw, detach))
		}
		return tx.commitNB(ctx, global)
	}
	if len(switches) != 1 {
		return fmt.Errorf("expected one switch %q", p.Switch)
	}
	sw := switches[0]
	if old != nil {
		if !slices.Contains(sw.Ports, old.UUID) {
			return fmt.Errorf("port %s is outside switch %s", p.Name, p.Switch)
		}
		port.UUID = old.UUID
	}
	port.Addresses = []string{p.Addresses}
	port.PortSecurity = []string{p.Addresses}
	port.Dhcpv4Options = tx.lease(p.Name, p.DHCPv4)
	port.Dhcpv6Options = tx.lease(p.Name, p.DHCPv6)
	ref := tx.put(port, &port.UUID, &port.Addresses, &port.PortSecurity, &port.Dhcpv4Options, &port.Dhcpv6Options)
	if old == nil {
		attach := model.Mutation{Field: &sw.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{ref}}
		tx.add(tx.Where(sw).Mutate(sw, attach))
	}
	return tx.commitNB(ctx, global)
}

func (d *Databases) PortUp(ctx context.Context, name string, wait bool) error {
	tx, err := d.transaction(ctx, NB)
	if err != nil {
		return err
	}
	port := &nb.LogicalSwitchPort{Name: name, Up: new(true)}
	if wait {
		tx.add(tx.Where(port).Wait(ovsdb.WaitConditionEqual, new(ovnWaitMillis), port, &port.Up))
		if err := tx.run(ctx); err != nil {
			return fmt.Errorf("port %s: %w", name, err)
		}
		return nil
	}
	var rows []*nb.LogicalSwitchPort
	tx.add(tx.Where(port).Select(port, &port.Up))
	if err := tx.run(ctx, &rows); err != nil {
		return fmt.Errorf("port %s: %w", name, err)
	}
	if len(rows) != 1 || rows[0].Up == nil || !*rows[0].Up {
		return fmt.Errorf("port %s is down", name)
	}
	return nil
}
