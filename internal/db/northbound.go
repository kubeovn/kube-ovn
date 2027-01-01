package db

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

const (
	logicalSwitch  = "Logical_Switch"
	logicalRouter  = "Logical_Router"
	switchPort     = "Logical_Switch_Port"
	routerPort     = "Logical_Router_Port"
	balancer       = "Load_Balancer"
	dhcp           = "DHCP_Options"
	owner          = "kubeovn.io/owner"
	infrastructure = "fabric-topology"
)

type nbTxn struct {
	global ovsdb.Row
	ops    []ovsdb.Operation
}

// Every writer reads nb_cfg and its working set from the same snapshot.
// A concurrent commit aborts the write before any references are changed.
func (d *Databases) begin(ctx context.Context, reads ...ovsdb.Operation) (*nbTxn, []ovsdb.OperationResult, error) {
	results, err := d.Transact(ctx, NB, append(reads, Select("NB_Global", "_uuid", "nb_cfg"))...)
	if err != nil {
		return nil, nil, err
	}
	rows := results[len(reads)].Rows
	if len(rows) != 1 {
		return nil, nil, fmt.Errorf("expected one NB_Global, found %d", len(rows))
	}
	g := rows[0]
	guard := verifyColumn("NB_Global", g, "nb_cfg")
	return &nbTxn{global: g, ops: []ovsdb.Operation{guard}}, results[:len(reads)], nil
}

func (tx *nbTxn) put(table string, old, row ovsdb.Row) ovsdb.UUID {
	if old == nil {
		name := "row" + strconv.Itoa(len(tx.ops))
		tx.ops = append(tx.ops, ovsdb.Operation{Op: ovsdb.OperationInsert, Table: table, UUIDName: name, Row: row})
		return UUID(name)
	}
	tx.ops = append(tx.ops, ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: table, Where: byID(old), Row: row})
	return UUID(ID(old))
}

func (tx *nbTxn) delete(table string, row ovsdb.Row) {
	tx.ops = append(tx.ops, ovsdb.Operation{Op: ovsdb.OperationDelete, Table: table, Where: byID(row)})
}

// Replacing the parent's strong references lets OVSDB garbage-collect
// old ACL, policy, route and NAT rows in the same commit.
func (tx *nbTxn) children(table string, rows []ovsdb.Row) ovsdb.OvsSet {
	refs := Set()
	for _, row := range rows {
		refs.GoSet = append(refs.GoSet, tx.put(table, nil, row))
	}
	return refs
}

func (d *Databases) commit(ctx context.Context, tx *nbTxn) error {
	if len(tx.ops) == 1 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	goal := int64(tx.global["nb_cfg"].(float64)) + 1
	tx.put("NB_Global", tx.global, ovsdb.Row{"nb_cfg": goal})
	if _, err := d.Transact(ctx, NB, tx.ops...); err != nil {
		return err
	}
	// Wait for northd and the local chassis to apply this exact revision or later.
	wait := waitConfig("NB_Global", tx.global, "hv_cfg", goal, 15000)
	if _, err := d.Transact(ctx, NB, wait); err != nil {
		return fmt.Errorf("waiting for OVN hv_cfg >= %d: %w", goal, err)
	}
	return nil
}

// PreviousObjects identifies rows created before ownership tags were added.
type PreviousObjects struct {
	Switches, Routers, Balancers []string
}

type index map[string]ovsdb.Row

func (idx index) take(name string) ovsdb.Row {
	row := idx[name]
	delete(idx, name)
	return row
}

func (tx *nbTxn) retire(table string, unused index, previous []string, workloads map[string]string) {
	for name, row := range unused {
		if StringMap(row["external_ids"])[owner] != infrastructure && !slices.Contains(previous, name) {
			continue
		}
		// Retiring a switch garbage-collects its ports, but DHCP_Options
		// is a root table and must be explicitly retired with the workload.
		if table == logicalSwitch {
			for _, id := range IDs(row["ports"]) {
				if port := workloads[id]; port != "" {
					tx.clearLeases(port)
				}
			}
		}
		tx.delete(table, row)
	}
}

func managed(old ovsdb.Row, network string) ovsdb.OvsMap {
	ids := StringMap(old["external_ids"])
	ids[owner] = infrastructure
	if network != "" {
		ids["network"] = network
	}
	return Map(ids)
}

func (p *SwitchPort) row(name string) ovsdb.Row {
	row := ovsdb.Row{"name": name, "type": p.Type, "addresses": Set(p.Addresses), "options": Map(p.Options), "port_security": Set(), "tag_request": Set()}
	if p.Security != "" {
		row["port_security"] = Set(p.Security)
	}
	if p.VLAN > 0 {
		row["tag_request"] = p.VLAN
	}
	return row
}

func (tx *nbTxn) router(name string, r *Router, old ovsdb.Row, ports index) {
	refs := Set()
	for port, p := range r.Ports {
		networks := Set()
		for _, cidr := range p.Networks {
			networks.GoSet = append(networks.GoSet, cidr)
		}
		row := ovsdb.Row{"name": port, "mac": p.MAC, "networks": networks, "options": Map(p.Options)}
		refs.GoSet = append(refs.GoSet, tx.put(routerPort, ports.take(port), row))
	}
	tx.put(logicalRouter, old, ovsdb.Row{
		"name": name, "ports": refs, "external_ids": managed(old, ""), "options": Map(r.Options),
		"static_routes": tx.children("Logical_Router_Static_Route", r.Routes),
		"policies":      tx.children("Logical_Router_Policy", r.Policies), "nat": tx.children("NAT", r.NAT),
	})
}

func (tx *nbTxn) logicalSwitch(name string, s *Switch, old ovsdb.Row, ports, lbs index, workloads map[string]string) {
	refs := Set()
	for _, id := range IDs(old["ports"]) {
		if workloads[id] != "" {
			refs.GoSet = append(refs.GoSet, UUID(id))
		}
	}
	for port, p := range s.Ports {
		before := ports.take(port)
		row := p.row(port)
		row["external_ids"] = managed(before, "")
		refs.GoSet = append(refs.GoSet, tx.put(switchPort, before, row))
	}
	services := Set()
	for lb, spec := range s.Balancers {
		row := maps.Clone(spec)
		before := lbs.take(lb)
		row["name"] = lb
		row["external_ids"] = managed(before, "")
		services.GoSet = append(services.GoSet, tx.put(balancer, before, row))
	}
	tx.put(logicalSwitch, old, ovsdb.Row{
		"name": name, "external_ids": managed(old, s.Network), "other_config": Map(s.Config),
		"ports": refs, "acls": tx.children("ACL", s.ACLs), "load_balancer": services,
	})
}

func (d *Databases) Reconcile(ctx context.Context, t *Topology, previous PreviousObjects) error {
	reads := []ovsdb.Operation{
		Select(logicalSwitch, "_uuid", "name", "ports", "external_ids"),
		Select(logicalRouter, "_uuid", "name", "external_ids"),
		Select(switchPort, "_uuid", "name", "type", "external_ids"),
		Select(routerPort, "_uuid", "name"),
		Select(balancer, "_uuid", "name", "external_ids"),
	}
	tx, results, err := d.begin(ctx, reads...)
	if err != nil {
		return err
	}
	tables := map[string]index{}
	for i, result := range results {
		table := reads[i].Table
		rows := index{}
		for _, row := range result.Rows {
			name := row["name"].(string)
			if rows[name] != nil {
				return fmt.Errorf("ambiguous %s %q", table, name)
			}
			rows[name] = row
		}
		tables[table] = rows
	}
	// Pre-tag host ports used the exact host-<switch> name. Router and
	// localnet ports can be identified by their OVN type on upgrade.
	hosts := map[string]bool{}
	for sw := range t.Switches {
		hosts["host-"+sw] = true
	}
	for _, sw := range previous.Switches {
		hosts["host-"+sw] = true
	}
	workloads := map[string]string{}
	for name, row := range tables[switchPort] {
		if row["type"] == "" && StringMap(row["external_ids"])[owner] != infrastructure && !hosts[name] {
			workloads[ID(row)] = name
		}
	}
	for name, r := range t.Routers {
		tx.router(name, r, tables[logicalRouter].take(name), tables[routerPort])
	}
	for name, s := range t.Switches {
		tx.logicalSwitch(name, s, tables[logicalSwitch].take(name), tables[switchPort], tables[balancer], workloads)
	}
	tx.retire(logicalSwitch, tables[logicalSwitch], previous.Switches, workloads)
	tx.retire(logicalRouter, tables[logicalRouter], previous.Routers, nil)
	tx.retire(balancer, tables[balancer], previous.Balancers, nil)
	return d.commit(ctx, tx)
}
