package ovs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
)

// LoadBalancerDesiredState contains the complete forwarding and attachment
// state of one resource-owned LB. Unrelated options and external IDs survive.
type LoadBalancerDesiredState struct {
	Config          LoadBalancerConfig
	VIPs            map[string]string
	IPPortMappings  map[string]string
	HealthChecks    map[string]map[string]string
	LogicalSwitches []string
	LogicalRouters  []string
}

// LoadBalancerReconciliation replaces all LBs belonging to one resource.
// OwnerExternalIDs must identify that resource, independently of LB protocol
// or traffic class. Omitted owned LBs are deleted in the same transaction.
type LoadBalancerReconciliation struct {
	OwnerExternalIDs         map[string]string
	LoadBalancers            []LoadBalancerDesiredState
	HealthCheckDeletions     []string
	VIPDeletions             []TemplateVIPDeletion
	TemplateVariables        []ChassisTemplateVariableReconciliation
	TemplateVariablePrefixes []string
	DeleteEmptyLoadBalancers []string
	IngressGuards            []LoadBalancerIngressGuard
}

// LoadBalancerIngressGuard rejects an unsupported ingress path before LB.
// Guards share the LB owner's lifecycle and are reconciled in its transaction.
type LoadBalancerIngressGuard struct {
	LogicalSwitch string
	Match         string
}

type loadBalancerReconcileRow struct {
	original          *ovnnb.LoadBalancer
	desired           *ovnnb.LoadBalancer
	deleted           bool
	staleHealthChecks []*ovnnb.LoadBalancerHealthCheck
}

// ReconcileLoadBalancers atomically applies a resource's LB additions, updates,
// deletions, VIP migrations, attachments and chassis variables. No writes occur
// while planning. A stale snapshot or concurrent creation fails the whole
// transaction so the caller can reconcile again from a fresh cache.
func (c *OVNNbClient) ReconcileLoadBalancers(reconciliation LoadBalancerReconciliation) error {
	ops, err := c.resourceLoadBalancerOps(reconciliation)
	if err != nil {
		return err
	}
	if err := c.Transact("resource-lb-reconcile", ops); err != nil {
		return fmt.Errorf("reconcile resource load balancers: %w", err)
	}
	return nil
}

// DeleteLoadBalancerVIPsIfUnchanged removes VIPs from an observed load balancer.
// A stale snapshot returns an error so the caller can recheck VIP ownership.
func (c *OVNNbClient) DeleteLoadBalancerVIPsIfUnchanged(observed *ovnnb.LoadBalancer, vips []string) error {
	desired := cloneLoadBalancer(observed)
	releasedEndpoints := make(set.Set[netip.AddrPort], len(vips))
	for _, vip := range vips {
		delete(desired.Vips, vip)
		delete(desired.ExternalIDs, localExternalVIPKeyPrefix+vip)
		if endpoint, err := netip.ParseAddrPort(vip); err == nil {
			releasedEndpoints.Insert(endpoint)
		}
	}
	if len(desired.Vips) == len(observed.Vips) && len(desired.ExternalIDs) == len(observed.ExternalIDs) {
		return nil
	}
	row := &loadBalancerReconcileRow{original: observed, desired: desired}
	c.pruneResourceLoadBalancerMappings(row)
	guards, err := c.Where(observed).Wait(ovsdb.WaitConditionEqual, new(0), observed,
		&observed.Name, &observed.Protocol, &observed.ExternalIDs, &observed.Vips, &observed.IPPortMappings, &observed.HealthCheck)
	if err != nil {
		return logFmt("guard VIP cleanup on load balancer %s: %w", observed.Name, err)
	}

	// Health checks are strong references and OVN collects an unreferenced row.
	desired.HealthCheck = nil
	for _, uuid := range observed.HealthCheck {
		hc := &ovnnb.LoadBalancerHealthCheck{UUID: uuid}
		if err := c.getResourceLoadBalancerHealthCheck(hc); err != nil {
			if errors.Is(err, client.ErrNotFound) {
				return fmt.Errorf("load balancer %s changed during VIP cleanup: health check %s: %w", observed.Name, uuid, err)
			}
			return logFmt("get health check %s for VIP cleanup on load balancer %s: %w", uuid, observed.Name, err)
		}
		waitOps, err := c.Where(hc).Wait(ovsdb.WaitConditionEqual, new(0), hc, &hc.Vip)
		if err != nil {
			return logFmt("guard health check %s for VIP cleanup on load balancer %s: %w", uuid, observed.Name, err)
		}
		guards = append(guards, waitOps...)
		var released bool
		if endpoint, err := netip.ParseAddrPort(hc.Vip); err == nil {
			released = releasedEndpoints.Contains(endpoint)
		} else {
			released = slices.Contains(vips, hc.Vip)
		}
		if !released {
			desired.HealthCheck = append(desired.HealthCheck, uuid)
		}
	}
	ops, err := c.Where(observed).Update(desired, &desired.ExternalIDs, &desired.Vips, &desired.IPPortMappings, &desired.HealthCheck)
	if err != nil {
		return logFmt("plan VIP cleanup on load balancer %s: %w", observed.Name, err)
	}
	if err := c.Transact("legacy-lb-vip-cleanup", append(guards, ops...)); err != nil {
		if _, stale := errors.AsType[*ovsdb.TimedOut](err); stale {
			return fmt.Errorf("load balancer %s changed during VIP cleanup: %w", observed.Name, err)
		}
		return logFmt("delete VIPs from load balancer %s if unchanged: %w", observed.Name, err)
	}
	return nil
}

func (c *OVNNbClient) resourceLoadBalancerOps(reconciliation LoadBalancerReconciliation) ([]ovsdb.Operation, error) {
	if len(reconciliation.OwnerExternalIDs) == 0 {
		return nil, errors.New("load balancer owner external IDs are required")
	}
	rows, err := c.resourceLoadBalancerRows(reconciliation)
	if err != nil {
		return nil, err
	}
	var ops []ovsdb.Operation
	for _, desired := range reconciliation.LoadBalancers {
		row := rows[desired.Config.Name]
		healthOps, err := c.resourceLoadBalancerHealthCheckOps(row, desired.HealthChecks)
		if err != nil {
			return nil, err
		}
		ops = append(ops, healthOps...)
	}
	for _, name := range slices.Sorted(maps.Keys(rows)) {
		rowOps, err := c.resourceLoadBalancerRowOps(rows[name], reconciliation.OwnerExternalIDs)
		if err != nil {
			return nil, err
		}
		ops = append(ops, rowOps...)
	}
	attachmentOps, err := c.resourceLoadBalancerAttachmentOps(rows, reconciliation.LoadBalancers)
	if err != nil {
		return nil, err
	}
	ops = append(ops, attachmentOps...)
	healthCheckDeleteOps, err := c.resourceLoadBalancerHealthCheckDeleteOps(rows, reconciliation.HealthCheckDeletions)
	if err != nil {
		return nil, err
	}
	ops = append(ops, healthCheckDeleteOps...)
	variableOps, err := c.resourceLoadBalancerVariableOps(reconciliation)
	if err != nil {
		return nil, err
	}
	ops = append(ops, variableOps...)
	guardOps, err := c.resourceLoadBalancerIngressGuardOps(reconciliation)
	if err != nil {
		return nil, err
	}
	ops = append(ops, guardOps...)
	if !slices.ContainsFunc(ops, func(op ovsdb.Operation) bool { return op.Op != ovsdb.OperationWait }) {
		return nil, nil
	}
	return ops, nil
}

func (c *OVNNbClient) resourceLoadBalancerRows(reconciliation LoadBalancerReconciliation) (map[string]*loadBalancerReconcileRow, error) {
	owned, err := c.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		return resourceLoadBalancerOwnedBy(lb, reconciliation.OwnerExternalIDs)
	})
	if err != nil {
		return nil, err
	}
	rows := make(map[string]*loadBalancerReconcileRow)
	for _, lb := range owned {
		if rows[lb.Name] != nil {
			return nil, fmt.Errorf("more than one owned load balancer named %q", lb.Name)
		}
		rows[lb.Name] = &loadBalancerReconcileRow{original: &lb, deleted: true}
	}
	seen := make(set.Set[string], len(reconciliation.LoadBalancers))
	for _, desired := range reconciliation.LoadBalancers {
		name := desired.Config.Name
		if name == "" {
			return nil, errors.New("load balancer name is required")
		}
		if _, ok := seen[name]; ok {
			return nil, fmt.Errorf("duplicate desired load balancer %q", name)
		}
		for key, value := range reconciliation.OwnerExternalIDs {
			if desired.Config.ExternalIDs[key] != value {
				return nil, fmt.Errorf("desired load balancer %s does not belong to the resource", name)
			}
		}
		seen[name] = struct{}{}
		row, err := c.resourceLoadBalancerRow(rows, name)
		if err != nil {
			return nil, err
		}
		if row.original != nil {
			for key, value := range reconciliation.OwnerExternalIDs {
				if row.original.ExternalIDs[key] != value {
					return nil, fmt.Errorf("load balancer %s exists but belongs to another resource", name)
				}
			}
		}
		row.deleted = false
		applyLoadBalancerDesiredState(row.desired, desired)
	}
	for _, deletion := range reconciliation.VIPDeletions {
		if deletion.LoadBalancer == "" {
			continue
		}
		if _, ok := seen[deletion.LoadBalancer]; ok {
			// The complete desired VIP map supersedes old representations.
			continue
		}
		row, err := c.resourceLoadBalancerLegacyRow(rows, deletion.LoadBalancer)
		if err != nil {
			return nil, err
		}
		if row == nil {
			continue
		}
		delete(row.desired.Vips, deletion.VIP)
		delete(row.desired.ExternalIDs, localExternalVIPKeyPrefix+deletion.VIP)
	}
	if err := c.resourceLoadBalancerEmptyRows(rows, seen, reconciliation.DeleteEmptyLoadBalancers); err != nil {
		return nil, err
	}
	for _, row := range rows {
		if !row.deleted && row.original != nil {
			c.pruneResourceLoadBalancerMappings(row)
			if err := c.pruneResourceLoadBalancerHealthChecks(row); err != nil {
				return nil, err
			}
		}
	}
	return rows, nil
}

func resourceLoadBalancerOwnedBy(lb *ovnnb.LoadBalancer, owner map[string]string) bool {
	for key, value := range owner {
		if lb.ExternalIDs[key] != value {
			return false
		}
	}
	return true
}

func (c *OVNNbClient) resourceLoadBalancerEmptyRows(rows map[string]*loadBalancerReconcileRow, seen set.Set[string], names []string) error {
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		row, err := c.resourceLoadBalancerLegacyRow(rows, name)
		if err != nil {
			return err
		}
		if row != nil && len(row.desired.Vips) == 0 {
			row.deleted = true
		}
	}
	return nil
}

func (c *OVNNbClient) resourceLoadBalancerLegacyRow(rows map[string]*loadBalancerReconcileRow, name string) (*loadBalancerReconcileRow, error) {
	if row := rows[name]; row != nil {
		// Owned rows are already planned. Legacy operations must not alter them.
		if row.deleted {
			return nil, nil
		}
		return row, nil
	}
	lb, err := c.GetLoadBalancer(name, true)
	if err != nil || lb == nil || LoadBalancerHasOwnerMetadata(lb) || LoadBalancerHasForeignVendor(lb) {
		return nil, err
	}
	row := &loadBalancerReconcileRow{original: lb, desired: cloneLoadBalancer(lb)}
	rows[name] = row
	return row, nil
}

func (c *OVNNbClient) resourceLoadBalancerRow(rows map[string]*loadBalancerReconcileRow, name string) (*loadBalancerReconcileRow, error) {
	row := rows[name]
	if row == nil {
		lb, err := c.GetLoadBalancer(name, true)
		if err != nil {
			return nil, err
		}
		row = &loadBalancerReconcileRow{original: lb}
		rows[name] = row
	}
	if row.desired == nil {
		if row.original == nil {
			row.desired = &ovnnb.LoadBalancer{UUID: ovsclient.NamedUUID(), Name: name}
		} else {
			row.desired = cloneLoadBalancer(row.original)
		}
	}
	return row, nil
}

func cloneLoadBalancer(lb *ovnnb.LoadBalancer) *ovnnb.LoadBalancer {
	return &ovnnb.LoadBalancer{
		UUID: lb.UUID, Name: lb.Name, Protocol: lb.Protocol,
		SelectionFields: slices.Clone(lb.SelectionFields), HealthCheck: slices.Clone(lb.HealthCheck),
		ExternalIDs: maps.Clone(lb.ExternalIDs), Options: maps.Clone(lb.Options),
		Vips: maps.Clone(lb.Vips), IPPortMappings: maps.Clone(lb.IPPortMappings),
	}
}

func applyLoadBalancerDesiredState(lb *ovnnb.LoadBalancer, desired LoadBalancerDesiredState) {
	lb.Protocol = new(desired.Config.Protocol)
	lb.SelectionFields = slices.Clone(desired.Config.SelectionFields)
	if lb.ExternalIDs == nil {
		lb.ExternalIDs = make(map[string]string)
	}
	maps.Copy(lb.ExternalIDs, desired.Config.ExternalIDs)
	maps.DeleteFunc(lb.ExternalIDs, func(key, _ string) bool { return strings.HasPrefix(key, localExternalVIPKeyPrefix) })
	if lb.Options == nil {
		lb.Options = make(map[string]string)
	}
	maps.Copy(lb.Options, desired.Config.Options)
	for _, option := range desired.Config.DeleteOptions {
		delete(lb.Options, option)
	}
	lb.Vips = maps.Clone(desired.VIPs)
	lb.IPPortMappings = maps.Clone(desired.IPPortMappings)
}

func (c *OVNNbClient) pruneResourceLoadBalancerMappings(row *loadBalancerReconcileRow) {
	removedIPs := make(map[string]bool)
	for vip := range row.original.Vips {
		if _, ok := row.desired.Vips[vip]; ok {
			continue
		}
		for backend := range strings.SplitSeq(row.original.Vips[vip], ",") {
			if ip, _, err := net.SplitHostPort(backend); err == nil {
				removedIPs[ip] = true
			}
		}
	}
	maps.DeleteFunc(row.desired.IPPortMappings, func(key, _ string) bool {
		ip := strings.Trim(key, "[]")
		return removedIPs[ip] && !c.isBackendIPStillUsed(row.desired, "", ip)
	})
}

func (c *OVNNbClient) resourceLoadBalancerHealthCheckOps(row *loadBalancerReconcileRow, desired map[string]map[string]string) ([]ovsdb.Operation, error) {
	existing := make(map[string]string)
	if row.original != nil {
		for _, uuid := range row.original.HealthCheck {
			hc := &ovnnb.LoadBalancerHealthCheck{UUID: uuid}
			if err := c.getResourceLoadBalancerHealthCheck(hc); err != nil {
				return nil, err
			}
			existing[hc.Vip] = uuid
		}
	}
	row.desired.HealthCheck = nil
	row.staleHealthChecks = nil
	var ops []ovsdb.Operation
	for _, vip := range slices.Sorted(maps.Keys(desired)) {
		if uuid := existing[vip]; uuid != "" {
			row.desired.HealthCheck = append(row.desired.HealthCheck, uuid)
			hc := &ovnnb.LoadBalancerHealthCheck{UUID: uuid}
			if err := c.getResourceLoadBalancerHealthCheck(hc); err != nil {
				return nil, err
			}
			updated := *hc
			updated.ExternalIDs = maps.Clone(desired[vip])
			updated.Options = loadBalancerHealthCheckOptions()
			if !maps.Equal(hc.ExternalIDs, updated.ExternalIDs) || !maps.Equal(hc.Options, updated.Options) {
				waitOps, err := c.Where(hc).Wait(ovsdb.WaitConditionEqual, new(0), hc, &hc.Vip, &hc.ExternalIDs, &hc.Options)
				if err != nil {
					return nil, err
				}
				updateOps, err := c.Where(hc).Update(&updated, &updated.ExternalIDs, &updated.Options)
				if err != nil {
					return nil, err
				}
				ops = append(ops, waitOps...)
				ops = append(ops, updateOps...)
			} else {
				waitOps, err := c.Where(hc).Wait(ovsdb.WaitConditionEqual, new(0), hc, &hc.Vip, &hc.ExternalIDs, &hc.Options)
				if err != nil {
					return nil, err
				}
				ops = append(ops, waitOps...)
			}
			continue
		}
		hc := &ovnnb.LoadBalancerHealthCheck{
			UUID: ovsclient.NamedUUID(), Vip: vip, ExternalIDs: maps.Clone(desired[vip]),
			Options: loadBalancerHealthCheckOptions(),
		}
		createOps, err := c.Create(hc)
		if err != nil {
			return nil, err
		}
		ops = append(ops, createOps...)
		row.desired.HealthCheck = append(row.desired.HealthCheck, hc.UUID)
	}
	if row.original != nil {
		for _, uuid := range row.original.HealthCheck {
			if slices.Contains(row.desired.HealthCheck, uuid) {
				continue
			}
			hc := &ovnnb.LoadBalancerHealthCheck{UUID: uuid}
			if err := c.getResourceLoadBalancerHealthCheck(hc); err != nil {
				return nil, err
			}
			row.staleHealthChecks = append(row.staleHealthChecks, hc)
		}
	}
	return ops, nil
}

func loadBalancerHealthCheckOptions() map[string]string {
	return map[string]string{"timeout": "20", "interval": "5", "success_count": "3", "failure_count": "3"}
}

func (c *OVNNbClient) resourceLoadBalancerHealthCheckDeleteOps(rows map[string]*loadBalancerReconcileRow, explicitUUIDs []string) ([]ovsdb.Operation, error) {
	if len(rows) == 0 && len(explicitUUIDs) == 0 {
		return nil, nil
	}
	allLoadBalancers, err := c.ListLoadBalancers(nil)
	if err != nil {
		return nil, err
	}
	ownedUUIDs := make(set.Set[string], len(rows))
	retainedUUIDs := make(set.Set[string])
	for _, row := range rows {
		if row.original != nil {
			ownedUUIDs[row.original.UUID] = struct{}{}
		}
		if row.desired != nil && !row.deleted {
			for _, uuid := range row.desired.HealthCheck {
				retainedUUIDs[uuid] = struct{}{}
			}
		}
	}
	var ops []ovsdb.Operation
	scheduled := make(set.Set[string])
	deleteHealthCheck := func(hc *ovnnb.LoadBalancerHealthCheck) error {
		if _, retained := retainedUUIDs[hc.UUID]; retained {
			return nil
		}
		if _, alreadyScheduled := scheduled[hc.UUID]; alreadyScheduled {
			return nil
		}
		referencedElsewhere := slices.ContainsFunc(allLoadBalancers, func(lb ovnnb.LoadBalancer) bool {
			if _, owned := ownedUUIDs[lb.UUID]; owned {
				return false
			}
			return slices.Contains(lb.HealthCheck, hc.UUID)
		})
		if referencedElsewhere {
			return nil
		}
		waitOps, err := c.Where(hc).Wait(ovsdb.WaitConditionEqual, new(0), hc, &hc.Vip, &hc.ExternalIDs, &hc.Options)
		if err != nil {
			return err
		}
		deleteOps, err := c.Where(hc).Delete()
		if err != nil {
			return err
		}
		scheduled[hc.UUID] = struct{}{}
		ops = append(ops, resourceLoadBalancerAllowDeletedRows(waitOps)...)
		ops = append(ops, deleteOps...)
		return nil
	}
	for _, row := range rows {
		staleHealthChecks := row.staleHealthChecks
		if row.deleted && row.original != nil {
			staleHealthChecks = make([]*ovnnb.LoadBalancerHealthCheck, 0, len(row.original.HealthCheck))
			for _, uuid := range row.original.HealthCheck {
				hc := &ovnnb.LoadBalancerHealthCheck{UUID: uuid}
				if err := c.getResourceLoadBalancerHealthCheck(hc); err != nil {
					if errors.Is(err, client.ErrNotFound) {
						continue
					}
					return nil, err
				}
				staleHealthChecks = append(staleHealthChecks, hc)
			}
		}
		for _, hc := range staleHealthChecks {
			if err := deleteHealthCheck(hc); err != nil {
				return nil, err
			}
		}
	}
	for _, uuid := range explicitUUIDs {
		if uuid == "" {
			continue
		}
		hc := &ovnnb.LoadBalancerHealthCheck{UUID: uuid}
		if err := c.getResourceLoadBalancerHealthCheck(hc); err != nil {
			if errors.Is(err, client.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if err := deleteHealthCheck(hc); err != nil {
			return nil, err
		}
	}
	return ops, nil
}

func (c *OVNNbClient) pruneResourceLoadBalancerHealthChecks(row *loadBalancerReconcileRow) error {
	var uuids []string
	for _, uuid := range row.desired.HealthCheck {
		hc := &ovnnb.LoadBalancerHealthCheck{UUID: uuid}
		if err := c.getResourceLoadBalancerHealthCheck(hc); err != nil {
			return err
		}
		if _, ok := row.desired.Vips[hc.Vip]; ok {
			uuids = append(uuids, uuid)
		} else {
			row.staleHealthChecks = append(row.staleHealthChecks, hc)
		}
	}
	row.desired.HealthCheck = uuids
	return nil
}

func (c *OVNNbClient) resourceLoadBalancerRowOps(row *loadBalancerReconcileRow, owner map[string]string) ([]ovsdb.Operation, error) {
	if row.original == nil {
		createOps, err := c.Create(row.desired)
		if err != nil {
			return nil, err
		}
		return append([]ovsdb.Operation{ConstructWaitForNameNotExistsOperation(row.desired.Name, ovnnb.LoadBalancerTable)}, createOps...), nil
	}
	old := row.original
	if row.deleted && resourceLoadBalancerOwnedBy(old, owner) {
		return c.resourceLoadBalancerDeleteOps(old, ovnnb.LoadBalancerTable, old.UUID, owner)
	}
	fields := []any{&old.Protocol, &old.SelectionFields, &old.Options, &old.ExternalIDs, &old.Vips, &old.IPPortMappings, &old.HealthCheck}
	guards, err := c.Where(old).Wait(ovsdb.WaitConditionEqual, new(0), old, fields...)
	if err != nil {
		return nil, err
	}
	if !row.deleted && loadBalancerStateEqual(old, row.desired) {
		return guards, nil
	}
	if row.deleted {
		deleteOps, err := c.Where(old).Delete()
		return append(guards, deleteOps...), err
	}
	lb := row.desired
	ops, err := c.Where(old).Update(lb, &lb.Protocol, &lb.SelectionFields, &lb.Options, &lb.ExternalIDs, &lb.Vips, &lb.IPPortMappings, &lb.HealthCheck)
	return append(guards, ops...), err
}

// Keep a deletion's snapshot checks when the row exists, but allow a concurrent
// cleanup to have already removed it. Each wait rejects a row with changed data.
func resourceLoadBalancerAllowDeletedRows(guards []ovsdb.Operation) []ovsdb.Operation {
	var ops []ovsdb.Operation
	for _, guard := range guards {
		for _, column := range guard.Columns {
			condition := ovsdb.NewCondition(column, ovsdb.ConditionNotEqual, guard.Rows[0][column])
			ops = append(ops, ovsdb.Operation{
				Op: ovsdb.OperationWait, Table: guard.Table, Timeout: new(0), Until: "==",
				Columns: []string{"_uuid"}, Rows: []ovsdb.Row{},
				Where: append(slices.Clone(guard.Where), condition),
			})
		}
	}
	return ops
}

// Deletion depends on ownership, not the row's mutable data or continued existence.
// Reject ownership changes atomically, while allowing another cleanup to remove the
// same row before this transaction reaches the server.
func (c *OVNNbClient) resourceLoadBalancerDeleteOps(row model.Model, tableName, uuid string, owner map[string]string) ([]ovsdb.Operation, error) {
	var ops []ovsdb.Operation
	for _, key := range slices.Sorted(maps.Keys(owner)) {
		ops = append(ops, ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: tableName, Timeout: new(0), Until: "==",
			Columns: []string{"_uuid"}, Rows: []ovsdb.Row{},
			Where: []ovsdb.Condition{
				ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: uuid}),
				ovsdb.NewCondition("external_ids", ovsdb.ConditionExcludes, ovsdb.OvsMap{GoMap: map[any]any{key: owner[key]}}),
			},
		})
	}
	deleteOps, err := c.Where(row).Delete()
	return append(ops, deleteOps...), err
}

func loadBalancerStateEqual(a, b *ovnnb.LoadBalancer) bool {
	return reflect.DeepEqual(a.Protocol, b.Protocol) &&
		slices.Equal(a.SelectionFields, b.SelectionFields) &&
		slices.Equal(slices.Sorted(slices.Values(a.HealthCheck)), slices.Sorted(slices.Values(b.HealthCheck))) &&
		maps.Equal(a.Options, b.Options) && maps.Equal(a.ExternalIDs, b.ExternalIDs) &&
		maps.Equal(a.Vips, b.Vips) && maps.Equal(a.IPPortMappings, b.IPPortMappings)
}

func (c *OVNNbClient) resourceLoadBalancerVariableOps(reconciliation LoadBalancerReconciliation) ([]ovsdb.Operation, error) {
	if len(reconciliation.TemplateVariablePrefixes) == 0 && len(reconciliation.TemplateVariables) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()
	var existing []ovnnb.ChassisTemplateVar
	if err := c.WhereCache(func(*ovnnb.ChassisTemplateVar) bool { return true }).List(ctx, &existing); err != nil {
		return nil, err
	}
	current := make(map[string]*ovnnb.ChassisTemplateVar, len(existing))
	desired := make(map[string]map[string]string, len(existing))
	for _, row := range existing {
		if current[row.Chassis] != nil {
			return nil, fmt.Errorf("more than one template variable row for chassis %s", row.Chassis)
		}
		current[row.Chassis] = &row
		desired[row.Chassis] = maps.Clone(row.Variables)
		maps.DeleteFunc(desired[row.Chassis], func(key, _ string) bool {
			return slices.ContainsFunc(reconciliation.TemplateVariablePrefixes, func(prefix string) bool { return strings.HasPrefix(key, prefix) })
		})
	}
	for _, variables := range reconciliation.TemplateVariables {
		if desired[variables.Chassis] == nil {
			desired[variables.Chassis] = make(map[string]string)
		}
		maps.DeleteFunc(desired[variables.Chassis], func(key, _ string) bool { return strings.HasPrefix(key, variables.Prefix) })
		maps.Copy(desired[variables.Chassis], variables.Variables)
	}
	var ops []ovsdb.Operation
	for _, chassis := range slices.Sorted(maps.Keys(desired)) {
		row := current[chassis]
		if row != nil && len(reconciliation.TemplateVariables) == 0 {
			keys := slices.Sorted(maps.Keys(row.Variables))
			keys = slices.DeleteFunc(keys, func(key string) bool { _, retained := desired[chassis][key]; return retained })
			if len(keys) != 0 {
				deleteOps, err := c.Where(row).Mutate(row, model.Mutation{Field: &row.Variables, Mutator: ovsdb.MutateOperationDelete, Value: keys})
				if err != nil {
					return nil, err
				}
				ops = append(ops, deleteOps...)
			}
			continue
		}
		if row == nil {
			if len(desired[chassis]) == 0 {
				continue
			}
			newRow := &ovnnb.ChassisTemplateVar{UUID: ovsclient.NamedUUID(), Chassis: chassis, Variables: desired[chassis]}
			createOps, err := c.Create(newRow)
			if err != nil {
				return nil, err
			}
			ops = append(ops, ConstructWaitForUniqueOperation(ovnnb.ChassisTemplateVarTable, "chassis", chassis))
			ops = append(ops, createOps...)
			continue
		}
		if maps.Equal(row.Variables, desired[chassis]) {
			guards, err := c.Where(row).Wait(ovsdb.WaitConditionEqual, new(0), row, &row.Variables)
			if err != nil {
				return nil, err
			}
			ops = append(ops, guards...)
			continue
		}
		guards, err := c.Where(row).Wait(ovsdb.WaitConditionEqual, new(0), row, &row.Variables)
		if err != nil {
			return nil, err
		}
		updated := *row
		updated.Variables = desired[chassis]
		updateOps, err := c.Where(row).Update(&updated, &updated.Variables)
		if err != nil {
			return nil, err
		}
		ops = append(ops, guards...)
		ops = append(ops, updateOps...)
	}
	return ops, nil
}

func (c *OVNNbClient) resourceLoadBalancerAttachmentOps(rows map[string]*loadBalancerReconcileRow, desired []LoadBalancerDesiredState) ([]ovsdb.Operation, error) {
	managed := make(set.Set[string])
	for _, row := range rows {
		if row.original != nil && (row.deleted || slices.ContainsFunc(desired, func(lb LoadBalancerDesiredState) bool { return lb.Config.Name == row.original.Name })) {
			managed[row.original.UUID] = struct{}{}
		}
	}
	switches, err := c.ListLogicalSwitch(false, nil)
	if err != nil {
		return nil, err
	}
	routers, err := c.ListLogicalRouter(false, nil)
	if err != nil {
		return nil, err
	}
	var ops []ovsdb.Operation
	for _, ls := range switches {
		uuids := resourceLoadBalancerAttachments(ls.Name, ls.LoadBalancer, managed, rows, desired, false)
		attachmentOps, err := c.resourceLoadBalancerParentOps(&ls, &ls.LoadBalancer, uuids)
		if err != nil {
			return nil, err
		}
		ops = append(ops, attachmentOps...)
	}
	for _, lr := range routers {
		uuids := resourceLoadBalancerAttachments(lr.Name, lr.LoadBalancer, managed, rows, desired, true)
		attachmentOps, err := c.resourceLoadBalancerParentOps(&lr, &lr.LoadBalancer, uuids)
		if err != nil {
			return nil, err
		}
		ops = append(ops, attachmentOps...)
	}
	return ops, nil
}

func resourceLoadBalancerAttachments(name string, current []string, managed set.Set[string], rows map[string]*loadBalancerReconcileRow, desired []LoadBalancerDesiredState, router bool) []string {
	uuids := slices.DeleteFunc(slices.Clone(current), func(uuid string) bool { _, ok := managed[uuid]; return ok })
	for _, lb := range desired {
		parents := lb.LogicalSwitches
		if router {
			parents = lb.LogicalRouters
		}
		if slices.Contains(parents, name) {
			uuids = append(uuids, rows[lb.Config.Name].desired.UUID)
		}
	}
	return uuids
}

func (c *OVNNbClient) resourceLoadBalancerParentOps(parent model.Model, field *[]string, desired []string) ([]ovsdb.Operation, error) {
	deletes := slices.DeleteFunc(slices.Clone(*field), func(uuid string) bool { return slices.Contains(desired, uuid) })
	inserts := slices.DeleteFunc(slices.Clone(desired), func(uuid string) bool { return slices.Contains(*field, uuid) })
	var mutations []model.Mutation
	if len(deletes) != 0 {
		mutations = append(mutations, model.Mutation{Field: field, Mutator: ovsdb.MutateOperationDelete, Value: deletes})
	}
	if len(inserts) != 0 {
		mutations = append(mutations, model.Mutation{Field: field, Mutator: ovsdb.MutateOperationInsert, Value: inserts})
	}
	if len(mutations) == 0 {
		return nil, nil
	}
	var guards []ovsdb.Operation
	if len(inserts) != 0 {
		var err error
		guards, err = c.Where(parent).Wait(ovsdb.WaitConditionEqual, new(0), parent, field)
		if err != nil {
			return nil, err
		}
	}
	// Removing specific UUIDs commutes with unrelated changes to the shared set,
	// including a concurrent deletion of these same UUIDs. No snapshot is required.
	mutateOps, err := c.Where(parent).Mutate(parent, mutations...)
	if err != nil {
		return nil, err
	}
	return append(guards, mutateOps...), nil
}

func (c *OVNNbClient) getResourceLoadBalancerHealthCheck(hc *ovnnb.LoadBalancerHealthCheck) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()
	return c.Get(ctx, hc)
}
