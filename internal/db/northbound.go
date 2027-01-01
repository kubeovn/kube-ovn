package db

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/ovn-kubernetes/libovsdb/model"
)

const (
	owner          = api.GroupName + "/owner"
	infrastructure = "fabric-topology"
)

// Read nb_cfg in the same transaction as the working set. Every CNI and
// topology writer checks this revision before modifying any references.
func (tx *transaction) snapshot(ctx context.Context, targets ...any) (*nb.NBGlobal, error) {
	var global nb.NBGlobal
	var rows []*nb.NBGlobal
	tx.add(tx.Select(&global, &global.NbCfg))
	if err := tx.run(ctx, append(targets, &rows)...); err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("expected one NB_Global, found %d", len(rows))
	}
	tx.verify(rows[0], &rows[0].NbCfg)
	return rows[0], nil
}

func (tx *transaction) commitNB(ctx context.Context, global *nb.NBGlobal) error {
	if len(tx.ops) == 1 && tx.err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, transactionTimeout)
	defer cancel()
	global.NbCfg++
	tx.add(tx.Where(global).Update(global, &global.NbCfg))
	if err := tx.run(ctx); err != nil {
		return err
	}
	// Wait for northd and the local chassis to apply this revision or later.
	tx.waitConfig(global, &global.UUID, &global.HvCfg, global.NbCfg, ovnWaitMillis)
	if err := tx.run(ctx); err != nil {
		return fmt.Errorf("waiting for OVN hv_cfg >= %d: %w", global.NbCfg, err)
	}
	return nil
}

// New objects receive a transaction-local name so their parents can
// reference them immediately. Explicit update fields also clear old values.
func (tx *transaction) put(m model.Model, id *string, fields ...any) string {
	if *id == "" {
		*id = "row" + strconv.Itoa(len(tx.ops))
		tx.add(tx.Create(m))
	} else {
		tx.add(tx.Where(m).Update(m, fields...))
	}
	return *id
}

// PreviousObjects identifies rows created before ownership tags were added.
type PreviousObjects struct {
	Switches, Routers, Balancers []string
}

type index[T any] map[string]*T

func byName[T any](rows []*T, name func(*T) string) (index[T], error) {
	idx := make(index[T], len(rows))
	for _, row := range rows {
		key := name(row)
		if idx[key] != nil {
			return nil, fmt.Errorf("ambiguous %T %q", row, key)
		}
		idx[key] = row
	}
	return idx, nil
}

func (idx index[T]) take(name string) T {
	if old := idx[name]; old != nil {
		delete(idx, name)
		return *old
	}
	var empty T
	return empty
}

func managed(ids map[string]string, network string) map[string]string {
	if ids == nil {
		ids = make(map[string]string)
	}
	ids[owner] = infrastructure
	if network != "" {
		ids["network"] = network
	}
	return ids
}

// Replacing strong references lets OVSDB collect old routes, policies,
// NAT rules and ACLs in the same commit.
func (tx *transaction) router(name string, r *Router, lr nb.LogicalRouter, ports index[nb.LogicalRouterPort]) {
	lr.Name = name
	lr.Options = r.Options
	lr.ExternalIDs = managed(lr.ExternalIDs, "")
	for port, spec := range r.Ports {
		p := *spec
		p.Name = port
		p.UUID = ports.take(port).UUID
		lr.Ports = append(lr.Ports, tx.put(&p, &p.UUID, &p.MAC, &p.Networks, &p.Options))
	}
	for _, route := range r.Routes {
		lr.StaticRoutes = append(lr.StaticRoutes, tx.put(&route, &route.UUID))
	}
	for _, policy := range r.Policies {
		lr.Policies = append(lr.Policies, tx.put(&policy, &policy.UUID))
	}
	for _, nat := range r.NAT {
		lr.Nat = append(lr.Nat, tx.put(&nat, &nat.UUID))
	}
	tx.put(&lr, &lr.UUID, &lr.Ports, &lr.ExternalIDs, &lr.Options, &lr.StaticRoutes, &lr.Policies, &lr.Nat)
}

func (tx *transaction) logicalSwitch(name string, s *Switch, ls nb.LogicalSwitch, ports index[nb.LogicalSwitchPort], lbs index[nb.LoadBalancer], workloads map[string]string) {
	ls.Name = name
	ls.ExternalIDs = managed(ls.ExternalIDs, s.Network)
	ls.OtherConfig = s.Config
	ls.Ports = slices.DeleteFunc(ls.Ports, func(id string) bool { return workloads[id] == "" })
	// CNI DEL owns removal. Disable orphaned ports in the same transaction
	// that removes their ACLs and restore them if the API view recovers.
	if s.WorkloadPorts != nil {
		for _, id := range ls.Ports {
			port := ports[workloads[id]]
			enabled := s.WorkloadPorts[port.Name]
			if enabled != (port.Enabled == nil || *port.Enabled) {
				port.Enabled = &enabled
				tx.put(port, &port.UUID, &port.Enabled)
			}
		}
	}
	for port, spec := range s.Ports {
		old := ports.take(port)
		p := *spec
		p.UUID = old.UUID
		p.Name = port
		p.ExternalIDs = managed(old.ExternalIDs, "")
		ls.Ports = append(ls.Ports, tx.put(&p, &p.UUID, &p.Type, &p.Addresses, &p.Options, &p.PortSecurity, &p.TagRequest, &p.ExternalIDs))
	}
	for name, lb := range s.Balancers {
		old := lbs.take(name)
		lb.Name = name
		lb.UUID = old.UUID
		lb.ExternalIDs = managed(old.ExternalIDs, "")
		ls.LoadBalancer = append(ls.LoadBalancer, tx.put(&lb, &lb.UUID, &lb.ExternalIDs, &lb.Protocol, &lb.Vips, &lb.Options))
	}
	for _, acl := range s.ACLs {
		ls.ACLs = append(ls.ACLs, tx.put(&acl, &acl.UUID))
	}
	tx.put(&ls, &ls.UUID, &ls.ExternalIDs, &ls.OtherConfig, &ls.Ports, &ls.ACLs, &ls.LoadBalancer)
}

func (d *Databases) Reconcile(ctx context.Context, t *Topology, previous PreviousObjects) error {
	tx, err := d.transaction(ctx, NB)
	if err != nil {
		return err
	}
	var ls nb.LogicalSwitch
	var lr nb.LogicalRouter
	var lsp nb.LogicalSwitchPort
	var lrp nb.LogicalRouterPort
	var lb nb.LoadBalancer
	tx.add(tx.Select(&ls, &ls.Name, &ls.Ports, &ls.ExternalIDs))
	tx.add(tx.Select(&lr, &lr.Name, &lr.ExternalIDs))
	tx.add(tx.Select(&lsp, &lsp.Name, &lsp.Type, &lsp.ExternalIDs, &lsp.Enabled))
	tx.add(tx.Select(&lrp, &lrp.Name))
	tx.add(tx.Select(&lb, &lb.Name, &lb.ExternalIDs))
	var switches []*nb.LogicalSwitch
	var routers []*nb.LogicalRouter
	var switchPorts []*nb.LogicalSwitchPort
	var routerPorts []*nb.LogicalRouterPort
	var balancers []*nb.LoadBalancer
	global, err := tx.snapshot(ctx, &switches, &routers, &switchPorts, &routerPorts, &balancers)
	if err != nil {
		return err
	}
	lsByName, err := byName(switches, func(m *nb.LogicalSwitch) string { return m.Name })
	if err != nil {
		return err
	}
	lrByName, err := byName(routers, func(m *nb.LogicalRouter) string { return m.Name })
	if err != nil {
		return err
	}
	lspByName, err := byName(switchPorts, func(m *nb.LogicalSwitchPort) string { return m.Name })
	if err != nil {
		return err
	}
	lrpByName, err := byName(routerPorts, func(m *nb.LogicalRouterPort) string { return m.Name })
	if err != nil {
		return err
	}
	lbByName, err := byName(balancers, func(m *nb.LoadBalancer) string { return m.Name })
	if err != nil {
		return err
	}

	// Pre-tag host ports used the exact host-<switch> name. Router and
	// localnet ports can be identified by their OVN type on upgrade.
	hosts := map[string]bool{}
	for sw := range t.Switches {
		hosts[HostPortPrefix+sw] = true
	}
	for _, sw := range previous.Switches {
		hosts[HostPortPrefix+sw] = true
	}
	workloads := map[string]string{}
	for _, p := range switchPorts {
		if p.Type == "" && p.ExternalIDs[owner] != infrastructure && !hosts[p.Name] {
			workloads[p.UUID] = p.Name
		}
	}
	for name, r := range t.Routers {
		tx.router(name, r, lrByName.take(name), lrpByName)
	}
	for name, s := range t.Switches {
		tx.logicalSwitch(name, s, lsByName.take(name), lspByName, lbByName, workloads)
	}
	for name, sw := range lsByName {
		if sw.ExternalIDs[owner] != infrastructure && !slices.Contains(previous.Switches, name) {
			continue
		}
		// DHCP_Options is a root table and must be retired explicitly.
		for _, id := range sw.Ports {
			if port := workloads[id]; port != "" {
				tx.clearLeases(port)
			}
		}
		tx.add(tx.Where(sw).Delete())
	}
	for name, r := range lrByName {
		if r.ExternalIDs[owner] == infrastructure || slices.Contains(previous.Routers, name) {
			tx.add(tx.Where(r).Delete())
		}
	}
	for name, lb := range lbByName {
		if lb.ExternalIDs[owner] == infrastructure || slices.Contains(previous.Balancers, name) {
			tx.add(tx.Where(lb).Delete())
		}
	}
	return tx.commitNB(ctx, global)
}
