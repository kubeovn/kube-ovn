package db

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

type Workload struct {
	Switch, Name, Addresses string
	DHCPv4, DHCPv6          ovsdb.Row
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

func (tx *nbTxn) clearLeases(name string) {
	tx.ops = append(tx.ops, ovsdb.Operation{
		Op: ovsdb.OperationDelete, Table: dhcp,
		Where: []ovsdb.Condition{ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, Map(map[string]string{"port": name}))},
	})
}

func (d *Databases) workload(ctx context.Context, p Workload) error {
	reads := []ovsdb.Operation{selectByName(switchPort, p.Name, "_uuid", "type", "external_ids")}
	if p.Switch != "" {
		reads = append(reads, selectByName(logicalSwitch, p.Switch, "_uuid", "ports"))
	}
	tx, results, err := d.begin(ctx, reads...)
	if err != nil {
		return err
	}
	var old ovsdb.Row
	if ports := results[0].Rows; len(ports) > 0 {
		old = ports[0]
		if old["type"] != "" || StringMap(old["external_ids"])[owner] == infrastructure {
			return fmt.Errorf("refusing to modify infrastructure port %s", p.Name)
		}
	}
	// DHCP_Options is a root table. Remove previous leases even when a
	// logical switch has already been retired or a family was disabled.
	tx.clearLeases(p.Name)
	if p.Switch == "" {
		if old != nil {
			tx.ops = append(tx.ops, ovsdb.Operation{
				Op: ovsdb.OperationMutate, Table: logicalSwitch,
				Where:     []ovsdb.Condition{ovsdb.NewCondition("ports", ovsdb.ConditionIncludes, Set(old["_uuid"]))},
				Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: Set(old["_uuid"])}},
			})
		}
		return d.commit(ctx, tx)
	}
	if len(results[1].Rows) != 1 {
		return fmt.Errorf("expected one switch %q", p.Switch)
	}
	sw := results[1].Rows[0]
	if old != nil && !slices.Contains(IDs(sw["ports"]), ID(old)) {
		return fmt.Errorf("port %s is outside switch %s", p.Name, p.Switch)
	}
	row := ovsdb.Row{"name": p.Name, "addresses": Set(p.Addresses), "port_security": Set(p.Addresses)}
	for column, lease := range map[string]ovsdb.Row{"dhcpv4_options": p.DHCPv4, "dhcpv6_options": p.DHCPv6} {
		row[column] = Set()
		if lease != nil {
			lease = maps.Clone(lease)
			lease["external_ids"] = Map(map[string]string{"port": p.Name})
			row[column] = Set(tx.put(dhcp, nil, lease))
		}
	}
	ref := tx.put(switchPort, old, row)
	if old == nil {
		tx.ops = append(tx.ops, ovsdb.Operation{
			Op: ovsdb.OperationMutate, Table: logicalSwitch, Where: byID(sw),
			Mutations: []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationInsert, Value: Set(ref)}},
		})
	}
	return d.commit(ctx, tx)
}

func (d *Databases) PortUp(ctx context.Context, name string, wait bool) error {
	op := selectByName(switchPort, name, "up")
	if wait {
		timeout := 15000
		op.Op = ovsdb.OperationWait
		op.Timeout = &timeout
		op.Until = "=="
		op.Rows = []ovsdb.Row{{"up": true}}
	}
	result, err := d.Transact(ctx, NB, op)
	if err != nil {
		return fmt.Errorf("port %s: %w", name, err)
	}
	if !wait && (len(result[0].Rows) != 1 || result[0].Rows[0]["up"] != true) {
		return fmt.Errorf("port %s is down", name)
	}
	return nil
}
