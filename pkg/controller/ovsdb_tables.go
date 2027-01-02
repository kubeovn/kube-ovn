package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnsb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) getNamed[T any](name, kind string, ignoreNotFound bool, prototype *T, fallback func() (*T, error), nameOf func(*T) string) (*T, error) {
	if c.OVNNbTables == nil {
		return fallback()
	}
	return table.GetByName(context.Background(), c.OVNNbTables, prototype, name, kind, ignoreNotFound, nameOf)
}

func (c *Controller) listOn[T any](provider table.Provider, prototype *T, fallback func() ([]T, error), pred func(*T) bool) ([]T, error) {
	if provider == nil {
		return fallback()
	}
	return table.Filter[T](context.Background(), provider, prototype, pred)
}

func (c *Controller) listFiltered[T any](prototype *T, fallback func() ([]T, error), pred func(*T) bool) ([]T, error) {
	return c.listOn(c.OVNNbTables, prototype, fallback, pred)
}

func (c *Controller) deleteNamed[T any](names []string, prototype *T, method string, fallback func() error, nameOf func(*T) string) error {
	if c.OVNNbTables == nil {
		return fallback()
	}
	if len(names) == 0 {
		return nil
	}
	wanted := make(set.Set[string], len(names))
	for _, name := range names {
		wanted[name] = struct{}{}
	}
	rows, err := table.Filter[T](context.Background(), c.OVNNbTables, prototype, func(row *T) bool {
		_, ok := wanted[nameOf(row)]
		return ok
	})
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	selectors := make([]model.Model, len(rows))
	for i := range rows {
		selectors[i] = &rows[i]
	}
	return table.Delete(context.Background(), c.OVNNbTables, prototype, method, selectors...)
}

func (c *Controller) deleteFiltered[T any](prototype *T, method string, fallback func() error, pred func(*T) bool) error {
	return c.deleteOn(c.OVNNbTables, prototype, method, fallback, pred)
}

func (c *Controller) deleteOn[T any](provider table.Provider, prototype *T, method string, fallback func() error, pred func(*T) bool) error {
	if provider == nil {
		return fallback()
	}
	return table.DeleteFilter(context.Background(), provider, prototype, method, pred)
}

func (c *Controller) listAttached[T any](uuids []string, prototype *T, pred func(*T) bool) ([]T, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	if pred == nil {
		pred = func(*T) bool { return true }
	}
	return table.FilterByUUIDs[T](context.Background(), c.OVNNbTables, prototype, pred, uuids...)
}

func (c *Controller) getIndexed[T any](row *T, fallback func() (*T, error)) (*T, error) {
	if c.OVNNbTables == nil {
		return fallback()
	}
	if err := table.Get(context.Background(), c.OVNNbTables, row, row); err != nil {
		return nil, err
	}
	return row, nil
}

func rowNames[T any](rows []T, nameOf func(*T) string) []string {
	names := make([]string, 0, len(rows))
	for i := range rows {
		names = append(names, nameOf(&rows[i]))
	}
	return names
}

func rowPointers[T any](rows []T) []*T {
	out := make([]*T, len(rows))
	for i := range rows {
		out[i] = &rows[i]
	}
	return out
}

func matchesVendor(externalIDs map[string]string, needVendorFilter bool) bool {
	return !needVendorFilter || externalIDs["vendor"] == util.CniTypeName
}

// deleteAddressSets removes address sets selected by their names through the
// generic table facade.
func (c *Controller) deleteAddressSets(names ...string) error {
	return c.deleteNamed(names, &ovnnb.AddressSet{}, "as-del",
		func() error { return c.OVNNbClient.DeleteAddressSet(names...) },
		func(row *ovnnb.AddressSet) string { return row.Name })
}

// deletePortGroups removes port groups selected by their names through the
// generic table facade. Port membership is already represented by the row;
// no separate parent cleanup is needed for this operation.
func (c *Controller) deletePortGroups(names ...string) error {
	return c.deleteNamed(names, &ovnnb.PortGroup{}, "pg-del",
		func() error { return c.OVNNbClient.DeletePortGroup(names...) },
		func(row *ovnnb.PortGroup) string { return row.Name })
}

func (c *Controller) deleteAddressSetsByExternalIDs(externalIDs map[string]string) error {
	// An empty selector is intentionally a no-op. Deleting every address set
	// from a reconcile path would be unsafe.
	if len(externalIDs) == 0 {
		return nil
	}
	return c.deleteFiltered(&ovnnb.AddressSet{}, "ass-del",
		func() error { return c.OVNNbClient.DeleteAddressSets(externalIDs) },
		func(row *ovnnb.AddressSet) bool {
			return matchesExternalIDs(row.ExternalIDs, externalIDs)
		})
}

// createAddressSet creates an address set through the generic table facade.
// Address-set creation is idempotent, matching the legacy client contract.
func (c *Controller) createAddressSet(name string, externalIDs map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateAddressSet(name, externalIDs)
	}
	rows, err := table.Filter[ovnnb.AddressSet](
		context.Background(), c.OVNNbTables, &ovnnb.AddressSet{},
		func(row *ovnnb.AddressSet) bool { return row.Name == name },
	)
	if err != nil {
		return err
	}
	if len(rows) != 0 {
		return nil
	}
	return c.createRow("as-add", &ovnnb.AddressSet{Name: name, ExternalIDs: withVendor(externalIDs)})
}

func (c *Controller) getAddressSet(name string, ignoreNotFound bool) (*ovnnb.AddressSet, error) {
	row := &ovnnb.AddressSet{Name: name}
	if err := table.Get(context.Background(), c.OVNNbTables, &ovnnb.AddressSet{}, row); err != nil {
		if ignoreNotFound && errors.Is(err, table.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return row, nil
}

func normalizeAddressSetAddresses(addresses []string) []string {
	unique := make(set.Set[string], len(addresses))
	for _, address := range addresses {
		if strings.ContainsRune(address, '/') {
			if _, network, err := net.ParseCIDR(address); err != nil {
				klog.Warningf("failed to parse CIDR %q: %v", address, err)
			} else {
				address = network.String()
			}
		}
		unique[address] = struct{}{}
	}
	result := slices.Collect(maps.Keys(unique))
	slices.Sort(result)
	return result
}

func equalAddressSetAddresses(actual, expected []string) bool {
	return slices.Equal(normalizeAddressSetAddresses(actual), normalizeAddressSetAddresses(expected))
}

// updateAddressSetAddresses reconciles the address set's complete address
// collection while preserving the legacy normalization and no-op behavior.
func (c *Controller) updateAddressSetAddresses(name string, addresses ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.AddressSetUpdateAddress(name, addresses...)
	}
	as, err := c.getAddressSet(name, false)
	if err != nil {
		return err
	}
	if equalAddressSetAddresses(as.Addresses, addresses) {
		return nil
	}
	as.Addresses = normalizeAddressSetAddresses(addresses)
	return c.updateRow(as, "as-update", &as.Addresses)
}

// createPortGroup creates or updates a port group through the generic table
// facade, preserving the legacy external-ID reconciliation behavior.
func (c *Controller) createPortGroup(name string, externalIDs map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreatePortGroup(name, externalIDs)
	}
	pg, err := c.getPortGroup(name, true)
	if err != nil {
		return err
	}
	finalExternalIDs := withVendor(externalIDs)
	if pg != nil {
		if maps.Equal(pg.ExternalIDs, finalExternalIDs) {
			return nil
		}
		pg.ExternalIDs = finalExternalIDs
		return c.updateRow(pg, "pg-update", &pg.ExternalIDs)
	}
	return c.createRow("pg-add", &ovnnb.PortGroup{Name: name, ExternalIDs: finalExternalIDs})
}

// createLogicalRouter atomically creates a router if its name is absent.
// The operation is limited to the Logical_Router row; callers remain
// responsible for ports, policies, and other references.
func (c *Controller) createLogicalRouter(name string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateLogicalRouter(name)
	}
	if name == "" {
		return errors.New("empty logical router name")
	}
	return table.CreateIfAbsentByName(context.Background(), c.OVNNbTables, &ovnnb.LogicalRouter{
		Name:        name,
		ExternalIDs: withVendor(nil),
	}, ovnnb.LogicalRouterTable, name, "lr-add", func(row *ovnnb.LogicalRouter) string { return row.Name })
}

// createBareLogicalSwitch creates a vendor-owned logical switch when it is
// absent. The helper intentionally only manages the switch row; ports and
// router references are reconciled by their respective helpers.
func (c *Controller) createBareLogicalSwitch(name string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateBareLogicalSwitch(name)
	}
	if name == "" {
		return errors.New("the logical switch name is required")
	}
	return table.CreateIfAbsentByName(context.Background(), c.OVNNbTables, &ovnnb.LogicalSwitch{
		Name:        name,
		ExternalIDs: withVendor(nil),
	}, ovnnb.LogicalSwitchTable, name, "ls-add", func(row *ovnnb.LogicalSwitch) string { return row.Name })
}

// createLogicalSwitch reconciles the logical switch and its optional router
// patch port without depending on the legacy domain client implementation.
func (c *Controller) createLogicalSwitch(lsName, lrName, cidrBlock, gateway, gatewayMAC string, needRouter, randomAllocateGW bool) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateLogicalSwitch(lsName, lrName, cidrBlock, gateway, gatewayMAC, needRouter, randomAllocateGW)
	}
	if lsName == "" {
		return errors.New("the logical switch name is required")
	}

	lspName := fmt.Sprintf("%s-%s", lsName, lrName)
	lrpName := fmt.Sprintf("%s-%s", lrName, lsName)

	// underlay subnets without a CIDR (e.g. BYO-DHCP / external DHCP) have no
	// router-side networks to configure, so skip address/mask computation
	var switchNetworks string
	if cidrBlock != "" {
		networks, err := util.GetIPAddrWithMask(gateway, cidrBlock)
		if err != nil {
			klog.Errorf("failed to get ip %s with mask %s, %v", gateway, cidrBlock, err)
			return err
		}
		switchNetworks = networks
	}

	existing, err := c.getLogicalSwitch(lsName, true)
	if err != nil {
		klog.Error(err)
		return err
	}

	// Reconcile existing patch ports in a single transaction.
	if existing != nil && switchNetworks != "" {
		if needRouter {
			return c.reconcileLogicalSwitchPatchPortTable(lsName, lrName, lspName, lrpName, switchNetworks, gatewayMAC, randomAllocateGW)
		}
		if randomAllocateGW {
			return nil
		}
	} else {
		if needRouter && switchNetworks != "" {
			if err := c.createLogicalSwitchWithPatchPortTable(lsName, lrName, switchNetworks, gatewayMAC); err != nil {
				klog.Error(err)
				return err
			}
			return nil
		} else if err := c.createBareLogicalSwitch(lsName); err != nil {
			klog.Error(err)
			return fmt.Errorf("create logical switch %s", lsName)
		}
	}

	if randomAllocateGW {
		return nil
	}
	if err := c.removeLogicalPatchPort(lspName, lrpName); err != nil {
		klog.Error(err)
		return fmt.Errorf("remove router type port %s and %s: %w", lspName, lrpName, err)
	}

	return nil
}

func genericACL(parent, direction string, priority any, match string, action any, tier int, externalIDs map[string]string, configure ...func(*ovnnb.ACL)) *ovnnb.ACL {
	priorityValue := 0
	switch value := priority.(type) {
	case int:
		priorityValue = value
	case string:
		priorityValue = mustParseACLInt(value)
	default:
		panic(fmt.Sprintf("unsupported ACL priority type %T", priority))
	}
	ids := maps.Clone(externalIDs)
	if ids == nil {
		ids = make(map[string]string, 2)
	}
	ids["parent"] = parent
	ids["vendor"] = util.CniTypeName
	acl := &ovnnb.ACL{
		UUID:        ovsclient.NamedUUID(),
		Direction:   direction,
		Priority:    priorityValue,
		Match:       match,
		Action:      fmt.Sprint(action),
		Tier:        tier,
		ExternalIDs: ids,
	}
	for _, option := range configure {
		option(acl)
	}
	return acl
}

func aclUUIDs(acls []*ovnnb.ACL) []string {
	uuids := make([]string, 0, len(acls))
	for _, acl := range acls {
		if acl != nil {
			uuids = append(uuids, acl.UUID)
		}
	}
	return uuids
}

func nonNilModels[T any](rows []*T) []model.Model {
	models := make([]model.Model, 0, len(rows))
	for _, row := range rows {
		if row != nil {
			models = append(models, row)
		}
	}
	return models
}

func (c *Controller) mutateUUIDField(prototype, parent model.Model, field *[]string, uuids []string, mutator ovsdb.Mutator) ([]ovsdb.Operation, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	return c.OVNNbTables.Table(prototype).MutateOps(parent, model.Mutation{
		Field: field, Value: uuids, Mutator: mutator,
	})
}

func (c *Controller) mutateRouterField(lr *ovnnb.LogicalRouter, field *[]string, uuids []string, mutator ovsdb.Mutator, method string) error {
	ops, err := c.mutateUUIDField(&ovnnb.LogicalRouter{}, lr, field, uuids, mutator)
	if err != nil {
		return err
	}
	return c.transactOps(lr, method, ops...)
}

func (c *Controller) createModelsAndAttach(models []model.Model, parent model.Model, field *[]string, uuids []string) ([]ovsdb.Operation, error) {
	if len(models) == 0 {
		return nil, nil
	}
	createOps, err := c.OVNNbTables.Table(models[0]).CreateOps(models...)
	if err != nil {
		return nil, err
	}
	insertOps, err := c.mutateUUIDField(parent, parent, field, uuids, ovsdb.MutateOperationInsert)
	if err != nil {
		return nil, err
	}
	return append(createOps, insertOps...), nil
}

func pointerUUIDs[T any](rows []*T, uuidOf func(*T) string) []string {
	uuids := make([]string, 0, len(rows))
	for _, row := range rows {
		if row != nil {
			uuids = append(uuids, uuidOf(row))
		}
	}
	return uuids
}

func (c *Controller) createAndAttach(child, parent model.Model, field *[]string, uuid string) ([]ovsdb.Operation, error) {
	createOps, err := c.OVNNbTables.Table(child).CreateOps(child)
	if err != nil {
		return nil, err
	}
	insertOps, err := c.mutateUUIDField(parent, parent, field, []string{uuid}, ovsdb.MutateOperationInsert)
	if err != nil {
		return nil, err
	}
	return append(createOps, insertOps...), nil
}

func (c *Controller) transactOps(prototype model.Model, method string, operations ...ovsdb.Operation) error {
	if len(operations) == 0 {
		return nil
	}
	return c.OVNNbTables.Table(prototype).Transact(context.Background(), method, operations...)
}

func (c *Controller) mutateRow(row model.Model, method string, mutations ...model.Mutation) error {
	if len(mutations) == 0 {
		return nil
	}
	return c.OVNNbTables.Table(row).Mutate(context.Background(), method, row, mutations...)
}

func (c *Controller) updateRow(row model.Model, method string, fields ...any) error {
	return c.updateOn(c.OVNNbTables, row, method, fields...)
}

func (c *Controller) updateOn(provider table.Provider, row model.Model, method string, fields ...any) error {
	if len(fields) == 0 {
		return nil
	}
	return provider.Table(row).Update(context.Background(), method, row, row, fields...)
}

func (c *Controller) createRow(method string, row model.Model) error {
	return table.Create(context.Background(), c.OVNNbTables, row, method, row)
}

func (c *Controller) createOps(row model.Model) ([]ovsdb.Operation, error) {
	return c.OVNNbTables.Table(row).CreateOps(row)
}

func (c *Controller) updateOps(row model.Model, fields ...any) ([]ovsdb.Operation, error) {
	return c.OVNNbTables.Table(row).UpdateOps(row, row, fields...)
}

func (c *Controller) deleteOps(row model.Model) ([]ovsdb.Operation, error) {
	return c.OVNNbTables.Table(row).DeleteOps(row)
}

func withVendor(externalIDs map[string]string) map[string]string {
	ids := maps.Clone(externalIDs)
	if ids == nil {
		ids = make(map[string]string, 1)
	}
	ids["vendor"] = util.CniTypeName
	return ids
}

func lspParentIDs(lsName string, extra map[string]string) map[string]string {
	ids := withVendor(extra)
	ids[ovs.LogicalSwitchKey] = lsName
	return ids
}

func (c *Controller) detachUUIDFromParents[T any](parents []T, prototype model.Model, fieldOf func(*T) *[]string, uuid string) ([]ovsdb.Operation, error) {
	var operations []ovsdb.Operation
	for i := range parents {
		ops, err := c.mutateUUIDField(prototype, &parents[i], fieldOf(&parents[i]), []string{uuid}, ovsdb.MutateOperationDelete)
		if err != nil {
			return nil, err
		}
		operations = append(operations, ops...)
	}
	return operations, nil
}

func ensureParentExternalIDs(externalIDs map[string]string, key, parentName string) (map[string]string, bool) {
	ids := maps.Clone(externalIDs)
	if ids == nil {
		ids = make(map[string]string, 2)
	}
	if ids[key] == parentName && ids["vendor"] == util.CniTypeName {
		return ids, false
	}
	ids[key] = parentName
	ids["vendor"] = util.CniTypeName
	return ids, true
}

func (c *Controller) listParentACLs(uuids []string, parentName, direction string, externalIDs map[string]string) ([]ovnnb.ACL, error) {
	return c.listAttached(uuids, &ovnnb.ACL{}, func(row *ovnnb.ACL) bool {
		if row.ExternalIDs["parent"] != parentName {
			return false
		}
		if direction != "" && row.Direction != direction {
			return false
		}
		return matchesExternalIDs(row.ExternalIDs, externalIDs)
	})
}

func (c *Controller) createACLAndAttach(prototype, parent model.Model, field *[]string, acls ...*ovnnb.ACL) ([]ovsdb.Operation, error) {
	models := nonNilModels(acls)
	if len(models) == 0 {
		return nil, nil
	}
	createOps, err := c.OVNNbTables.Table(&ovnnb.ACL{}).CreateOps(models...)
	if err != nil {
		return nil, err
	}
	uuids := make([]string, 0, len(models))
	for _, row := range models {
		uuids = append(uuids, row.(*ovnnb.ACL).UUID)
	}
	insertOps, err := c.mutateUUIDField(prototype, parent, field, uuids, ovsdb.MutateOperationInsert)
	if err != nil {
		return nil, err
	}
	return append(createOps, insertOps...), nil
}

func (c *Controller) logicalSwitchACLOps(ls *ovnnb.LogicalSwitch, acls []*ovnnb.ACL, mutator ovsdb.Mutator) ([]ovsdb.Operation, error) {
	return c.mutateUUIDField(&ovnnb.LogicalSwitch{}, ls, &ls.ACLs, aclUUIDs(acls), mutator)
}

func (c *Controller) deleteLogicalSwitchACLOps(ls *ovnnb.LogicalSwitch, direction string, externalIDs map[string]string) ([]ovsdb.Operation, error) {
	if ls == nil {
		return nil, errors.New("logical switch is nil")
	}
	rows, err := c.listParentACLs(ls.ACLs, ls.Name, direction, externalIDs)
	if err != nil {
		return nil, err
	}
	return c.logicalSwitchACLOps(ls, rowPointers(rows), ovsdb.MutateOperationDelete)
}

func (c *Controller) deletePortGroupACLOps(pgName, direction string, externalIDs map[string]string) ([]ovsdb.Operation, error) {
	pg, err := c.getPortGroup(pgName, false)
	if err != nil {
		return nil, err
	}
	rows, err := c.listParentACLs(pg.ACLs, pgName, direction, externalIDs)
	if err != nil {
		return nil, err
	}
	return c.mutateUUIDField(&ovnnb.PortGroup{}, pg, &pg.ACLs, aclUUIDs(rowPointers(rows)), ovsdb.MutateOperationDelete)
}

func (c *Controller) deletePortGroupACLs(pgName, direction string, externalIDs map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteAcls(pgName, "pg", direction, externalIDs)
	}
	ops, err := c.deletePortGroupACLOps(pgName, direction, externalIDs)
	if err != nil || len(ops) == 0 {
		return err
	}
	return c.OVNNbTables.Table(&ovnnb.PortGroup{}).Transact(context.Background(), "acls-del", ops...)
}

func (c *Controller) transactNB(method string, operations ...ovsdb.Operation) error {
	// NetworkPolicy/ANP/CNP builders remain domain capabilities on the OVN
	// client: they resolve address-set semantics, meters, ACL names, and policy
	// tiers before returning operations. The generic table facade owns the final
	// transaction so those builders do not bypass provider transaction policy.
	if len(operations) == 0 {
		return nil
	}
	if c.OVNNbTables == nil {
		return errors.New("OVN NB table provider is nil")
	}
	return c.OVNNbTables.Table(&ovnnb.ACL{}).Transact(context.Background(), method, operations...)
}

func (c *Controller) createLogicalSwitchACLTable(ls *ovnnb.LogicalSwitch, acls ...*ovnnb.ACL) ([]ovsdb.Operation, error) {
	return c.createACLAndAttach(&ovnnb.LogicalSwitch{}, ls, &ls.ACLs, acls...)
}

// createPortGroupACLTable builds ACL insert and parent-reference operations
// for a port group. Keeping the parent mutation in the same operation list
// avoids leaving an orphan ACL when a reconcile creates both rows together.
func (c *Controller) createPortGroupACLTable(pg *ovnnb.PortGroup, acls ...*ovnnb.ACL) ([]ovsdb.Operation, error) {
	if pg == nil {
		return nil, errors.New("port group is nil")
	}
	return c.createACLAndAttach(&ovnnb.PortGroup{}, pg, &pg.ACLs, acls...)
}

func (c *Controller) createPortGroupACLs(pgName string, acls ...*ovnnb.ACL) error {
	pg, err := c.getPortGroup(pgName, false)
	if err != nil {
		return err
	}
	operations, err := c.createPortGroupACLTable(pg, acls...)
	if err != nil {
		return err
	}
	if len(operations) == 0 {
		return nil
	}
	return c.OVNNbTables.Table(&ovnnb.PortGroup{}).Transact(context.Background(), "pg-acls-add", operations...)
}

func (c *Controller) createGatewayACL(lsName, pgName string) error {
	if c.OVNNbTables == nil {
		return errors.New("OVN NB table provider is nil")
	}
	parentName, parentType := pgName, "pg"
	if parentName == "" {
		parentName, parentType = lsName, ovs.LogicalSwitchKey
	}
	if parentName == "" {
		return errors.New("one of port group name and logical switch name must be specified")
	}
	egressOptions := func(acl *ovnnb.ACL) {
		if acl.Options == nil {
			acl.Options = make(map[string]string, 1)
		}
		acl.Options["apply-after-lb"] = "true"
	}
	acls := []*ovnnb.ACL{
		genericACL(parentName, ovnnb.ACLDirectionFromLport, util.EgressAllowPriority, "icmp6", ovnnb.ACLActionAllowStateless, util.NetpolACLTier, nil, egressOptions),
		genericACL(parentName, ovnnb.ACLDirectionToLport, util.IngressAllowPriority, "icmp6", ovnnb.ACLActionAllowStateless, util.NetpolACLTier, nil),
	}
	if parentType == "pg" {
		return c.createMissingACLsForPortGroup(parentName, acls...)
	}
	ls, err := c.getLogicalSwitch(parentName, false)
	if err != nil {
		return err
	}
	return c.createMissingACLsForLogicalSwitch(ls, acls...)
}

func (c *Controller) createMissingACLsForPortGroup(pgName string, desired ...*ovnnb.ACL) error {
	pg, err := c.getPortGroup(pgName, false)
	if err != nil {
		return err
	}
	return c.createMissingACLs(pgName, pg.ACLs, desired, func(rows []*ovnnb.ACL) ([]ovsdb.Operation, error) {
		return c.createPortGroupACLTable(pg, rows...)
	})
}

func (c *Controller) createMissingACLsForLogicalSwitch(ls *ovnnb.LogicalSwitch, desired ...*ovnnb.ACL) error {
	return c.createMissingACLs(ls.Name, ls.ACLs, desired, func(rows []*ovnnb.ACL) ([]ovsdb.Operation, error) {
		return c.createLogicalSwitchACLTable(ls, rows...)
	})
}

func (c *Controller) createMissingACLs(parent string, attached []string, desired []*ovnnb.ACL, build func([]*ovnnb.ACL) ([]ovsdb.Operation, error)) error {
	existing, err := c.listAttached(attached, &ovnnb.ACL{}, func(row *ovnnb.ACL) bool {
		return row.ExternalIDs["parent"] == parent
	})
	if err != nil {
		return err
	}
	has := make(set.Set[string], len(existing))
	for _, row := range existing {
		has[aclIdentity(&row)] = struct{}{}
	}
	missing := make([]*ovnnb.ACL, 0, len(desired))
	for _, row := range desired {
		if row == nil {
			continue
		}
		key := aclIdentity(row)
		if _, ok := has[key]; ok {
			continue
		}
		has[key] = struct{}{}
		missing = append(missing, row)
	}
	if len(missing) == 0 {
		return nil
	}
	operations, err := build(missing)
	if err != nil {
		return err
	}
	return c.OVNNbTables.Table(&ovnnb.ACL{}).Transact(context.Background(), "acls-add", operations...)
}

// aclIdentity matches the fields used by OVN's ACL lookup semantics. Action is
// intentionally excluded: direction, priority, match, and tier identify one
// ACL under a given parent in the legacy client as well.
func aclIdentity(row *ovnnb.ACL) string {
	return fmt.Sprintf("%s|%d|%s|%d", row.Direction, row.Priority, row.Match, row.Tier)
}

func (c *Controller) createNodeACL(pgName, nodeIPStr, joinIPStr string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateNodeACL(pgName, nodeIPStr, joinIPStr)
	}
	pg, err := c.getPortGroup(pgName, false)
	if err != nil {
		return err
	}
	nodeIPs := strings.Split(nodeIPStr, ",")
	desired := make([]*ovnnb.ACL, 0, len(nodeIPs)*2)
	for _, nodeIP := range nodeIPs {
		if nodeIP == "" {
			continue
		}
		ipSuffix := "ip4"
		if util.CheckProtocol(nodeIP) == kubeovnv1.ProtocolIPv6 {
			ipSuffix = "ip6"
		}
		pgAs := fmt.Sprintf("%s_%s", pgName, ipSuffix)
		desired = append(desired,
			genericACL(pgName, ovnnb.ACLDirectionToLport, util.NodeAllowPriority, fmt.Sprintf("%s.src == %s && %s.dst == $%s", ipSuffix, nodeIP, ipSuffix, pgAs), ovnnb.ACLActionAllowRelated, util.NetpolACLTier, nil),
			genericACL(pgName, ovnnb.ACLDirectionFromLport, util.NodeAllowPriority, fmt.Sprintf("%s.dst == %s && %s.src == $%s", ipSuffix, nodeIP, ipSuffix, pgAs), ovnnb.ACLActionAllowRelated, util.NetpolACLTier, nil, func(acl *ovnnb.ACL) {
				acl.Options = map[string]string{"apply-after-lb": "true"}
			}),
		)
	}
	existing, err := c.listAttached(pg.ACLs, &ovnnb.ACL{}, func(row *ovnnb.ACL) bool {
		return row.ExternalIDs["parent"] == pgName
	})
	if err != nil {
		return err
	}
	var operations []ovsdb.Operation
	var stale []string
	for joinIP := range strings.SplitSeq(joinIPStr, ",") {
		if joinIP == "" || slices.Contains(nodeIPs, joinIP) {
			continue
		}
		ipSuffix := "ip4"
		if util.CheckProtocol(joinIP) == kubeovnv1.ProtocolIPv6 {
			ipSuffix = "ip6"
		}
		pgAs := fmt.Sprintf("%s_%s", pgName, ipSuffix)
		matches := []struct {
			direction ovnnb.ACLDirection
			match     string
		}{
			{ovnnb.ACLDirectionToLport, fmt.Sprintf("%s.src == %s && %s.dst == $%s", ipSuffix, joinIP, ipSuffix, pgAs)},
			{ovnnb.ACLDirectionFromLport, fmt.Sprintf("%s.dst == %s && %s.src == $%s", ipSuffix, joinIP, ipSuffix, pgAs)},
		}
		for _, candidate := range matches {
			for _, row := range existing {
				if row.Direction == candidate.direction && row.Priority == mustParseACLInt(util.NodeAllowPriority) && row.Match == candidate.match && row.Tier == util.NetpolACLTier {
					stale = append(stale, row.UUID)
				}
			}
		}
	}
	if len(stale) != 0 {
		operations, err = c.mutateUUIDField(&ovnnb.PortGroup{}, pg, &pg.ACLs, stale, ovsdb.MutateOperationDelete)
		if err != nil {
			return err
		}
	}
	seen := make(set.Set[string], len(existing))
	for _, row := range existing {
		seen[aclIdentity(&row)] = struct{}{}
	}
	missing := make([]*ovnnb.ACL, 0, len(desired))
	for _, row := range desired {
		key := aclIdentity(row)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		missing = append(missing, row)
	}
	if len(missing) != 0 {
		createOps, createErr := c.createPortGroupACLTable(pg, missing...)
		if createErr != nil {
			return createErr
		}
		operations = append(operations, createOps...)
	}
	if len(operations) == 0 {
		return nil
	}
	return c.OVNNbTables.Table(&ovnnb.PortGroup{}).Transact(context.Background(), "node-acls-update", operations...)
}

func mustParseACLInt(value string) int {
	parsed, err := strconv.Atoi(value)
	if err != nil {
		panic(fmt.Sprintf("invalid internal ACL priority %q: %v", value, err))
	}
	return parsed
}

func (c *Controller) setNetPolACLLog(pgName string, logEnable, isIngress bool) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.SetNetPolACLLog(pgName, logEnable, isIngress)
	}
	pg, err := c.getPortGroup(pgName, false)
	if err != nil {
		return err
	}
	direction, portDirection := ovnnb.ACLDirectionToLport, "outport"
	priority := mustParseACLInt(util.IngressDefaultDrop)
	if !isIngress {
		direction, portDirection = ovnnb.ACLDirectionFromLport, "inport"
		priority = mustParseACLInt(util.EgressDefaultDrop)
	}
	match := ovs.NewAndACLMatch(ovs.NewACLMatch(portDirection, "==", "@"+pgName, ""), ovs.NewACLMatch("ip", "", "", "")).String()
	allowed := make(set.Set[string], len(pg.ACLs))
	for _, uuid := range pg.ACLs {
		allowed[uuid] = struct{}{}
	}
	var rows []ovnnb.ACL
	if err := c.OVNNbTables.Table(&ovnnb.ACL{}).Filter(context.Background(), func(row *ovnnb.ACL) bool {
		_, attached := allowed[row.UUID]
		return attached && row.ExternalIDs["parent"] == pgName && row.Direction == direction && row.Priority == priority && row.Match == match && row.Tier == util.NetpolACLTier
	}, &rows); err != nil {
		return err
	}
	if len(rows) == 0 || rows[0].Log == logEnable {
		return nil
	}
	rows[0].Log = logEnable
	return c.OVNNbTables.Table(&ovnnb.ACL{}).Update(context.Background(), "acl-log-update", &rows[0], &rows[0], &rows[0].Log)
}

func (c *Controller) createGatewayLogicalSwitch(lsName, lrName, provider, ip, mac string, vlanID int, chassises ...string) error {
	if c.OVNNbTables == nil {
		return errors.New("OVN NB table provider is nil")
	}
	oldLocalnet := "ln-" + lsName
	if err := c.deleteLogicalSwitchPort(oldLocalnet); err != nil {
		return fmt.Errorf("delete old localnet %s: %w", oldLocalnet, err)
	}
	if err := c.createBareLogicalSwitch(lsName); err != nil {
		return err
	}
	if err := c.createLocalnetLogicalSwitchPort(lsName, ovs.GetLocalnetName(lsName), provider, "", vlanID); err != nil {
		return err
	}
	return c.createLogicalPatchPort(
		lsName, lrName, fmt.Sprintf("%s-%s", lsName, lrName), fmt.Sprintf("%s-%s", lrName, lsName), ip, mac, chassises...,
	)
}

func (c *Controller) updateLogicalSwitchACLTable(lsName, cidrBlock string, subnetAcls []kubeovnv1.ACL, allowEWTraffic bool) error {
	ls, err := c.getLogicalSwitch(lsName, false)
	if err != nil {
		return err
	}
	removeOps, err := c.deleteLogicalSwitchACLOps(ls, "", map[string]string{"subnet": lsName})
	if err != nil {
		return err
	}
	if len(subnetAcls) == 0 && !allowEWTraffic {
		if len(removeOps) == 0 {
			return nil
		}
		return c.OVNNbTables.Table(&ovnnb.LogicalSwitch{}).Transact(context.Background(), "acls-update", removeOps...)
	}
	acls := make([]*ovnnb.ACL, 0, len(subnetAcls)+4)
	ids := map[string]string{"subnet": lsName}
	if allowEWTraffic {
		for cidr := range strings.SplitSeq(cidrBlock, ",") {
			protocol := util.CheckProtocol(cidr)
			ipSuffix := "ip4"
			if protocol == kubeovnv1.ProtocolIPv6 {
				ipSuffix = "ip6"
			}
			match := ovs.NewAndACLMatch(
				ovs.NewACLMatch(ipSuffix+".src", "==", cidr, ""),
				ovs.NewACLMatch(ipSuffix+".dst", "==", cidr, ""),
			).String()
			for _, direction := range []string{ovnnb.ACLDirectionToLport, ovnnb.ACLDirectionFromLport} {
				acls = append(acls, genericACL(lsName, direction, util.AllowEWTrafficPriority, match, ovnnb.ACLActionAllow, util.NetpolACLTier, ids))
			}
		}
	}
	for _, subnetACL := range subnetAcls {
		acls = append(acls, genericACL(lsName, subnetACL.Direction, subnetACL.Priority, subnetACL.Match, subnetACL.Action, util.NetpolACLTier, ids))
	}
	createOps, err := c.createLogicalSwitchACLTable(ls, acls...)
	if err != nil {
		return err
	}
	return c.OVNNbTables.Table(&ovnnb.LogicalSwitch{}).Transact(context.Background(), "acls-update", append(removeOps, createOps...)...)
}

func (c *Controller) updateLogicalSwitchACL(lsName, cidrBlock string, subnetAcls []kubeovnv1.ACL, allowEWTraffic bool) error {
	if c.OVNNbTables == nil {
		return errors.New("OVN NB table provider is nil")
	}
	return c.updateLogicalSwitchACLTable(lsName, cidrBlock, subnetAcls, allowEWTraffic)
}

func parseIPv6RAConfigs(raw string) map[string]string {
	if raw == "" {
		return map[string]string{
			"address_mode": "dhcpv6_stateful", "max_interval": "30", "min_interval": "5", "send_periodic": "true",
		}
	}
	configs := make(map[string]string)
	// list values such as route_info are comma separated too, so a field
	// without "=" is the next item of the last accepted option's value
	var lastKey string
	for option := range strings.SplitSeq(strings.ReplaceAll(raw, " ", ""), ",") {
		key, value, ok := strings.Cut(option, "=")
		if !ok {
			if lastKey != "" && option != "" {
				configs[lastKey] += "," + option
			}
			continue
		}
		lastKey = ""
		// same strict key=value check as pkg/ovs parseIpv6RaConfigs: a=b=c is dropped
		if key != "" && value != "" && !strings.Contains(value, "=") {
			configs[key] = value
			lastKey = key
		}
	}
	return configs
}

func ipv6Prefixes(networks []string) []string {
	prefixes := make([]string, 0, len(networks))
	for _, network := range networks {
		address, prefix, ok := strings.Cut(network, "/")
		if ok {
			ip := net.ParseIP(address)
			if ip != nil && ip.To4() == nil {
				prefixes = append(prefixes, prefix)
			}
		}
	}
	return prefixes
}

func (c *Controller) updateLogicalRouterPortRA(name, configs string, enabled bool) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.UpdateLogicalRouterPortRA(name, configs, enabled)
	}
	lrp, err := c.getLogicalRouterPort(name, false)
	if err != nil {
		return err
	}
	if !enabled {
		lrp.Ipv6Prefix = nil
		lrp.Ipv6RaConfigs = nil
	} else {
		lrp.Ipv6Prefix = ipv6Prefixes(lrp.Networks)
		lrp.Ipv6RaConfigs = parseIPv6RAConfigs(configs)
		if len(lrp.Ipv6Prefix) == 0 || len(lrp.Ipv6RaConfigs) == 0 {
			return nil
		}
	}
	return c.updateRow(lrp, "lrp-update", &lrp.Ipv6Prefix, &lrp.Ipv6RaConfigs)
}

// deleteDHCPOptionsForPort removes per-port DHCP rows before the port is
// detached from its logical switch. The cleanup is best-effort for the same
// reason as the legacy client path: an orphaned DHCP row must not prevent the
// LSP reference from being removed.
func (c *Controller) deleteDHCPOptionsForPort(portName string) error {
	if portName == "" && c.OVNNbTables != nil {
		return errors.New("the port name is required")
	}
	return c.deleteFiltered(&ovnnb.DHCPOptions{}, "dhcp-port-options-del",
		func() error { return c.OVNNbClient.DeleteDHCPOptionsForPort(portName) },
		func(row *ovnnb.DHCPOptions) bool {
			return row.ExternalIDs["vendor"] == util.CniTypeName && row.ExternalIDs[ovs.PortKey] == portName
		})
}

func (c *Controller) deleteDHCPOptions(lsName, protocol string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteDHCPOptions(lsName, protocol)
	}
	if lsName == "" {
		return errors.New("the logical switch name is required")
	}
	if protocol == kubeovnv1.ProtocolDual {
		protocol = ""
	}
	return c.deleteFiltered(&ovnnb.DHCPOptions{}, "dhcp-options-del",
		func() error { return c.OVNNbClient.DeleteDHCPOptions(lsName, protocol) },
		func(row *ovnnb.DHCPOptions) bool {
			if row.ExternalIDs["vendor"] != util.CniTypeName || row.ExternalIDs[ovs.LogicalSwitchKey] != lsName || row.ExternalIDs[ovs.PortKey] != "" {
				return false
			}
			return protocol == "" || row.ExternalIDs["protocol"] == protocol
		})
}

func (c *Controller) listDHCPOptionsTable(lsName, portName, protocol string) ([]ovnnb.DHCPOptions, error) {
	return c.listFiltered(&ovnnb.DHCPOptions{},
		func() ([]ovnnb.DHCPOptions, error) {
			return nil, errors.New("OVN NB table provider is nil")
		},
		func(row *ovnnb.DHCPOptions) bool {
			if row.ExternalIDs["vendor"] != util.CniTypeName || row.ExternalIDs["protocol"] != protocol {
				return false
			}
			if portName == "" {
				return row.ExternalIDs[ovs.LogicalSwitchKey] == lsName && row.ExternalIDs[ovs.PortKey] == ""
			}
			return row.ExternalIDs[ovs.PortKey] == portName
		})
}

func (c *Controller) getDHCPOptionsTable(lsName, portName, protocol string, ignoreNotFound bool) (*ovnnb.DHCPOptions, error) {
	rows, err := c.listDHCPOptionsTable(lsName, portName, protocol)
	if err != nil {
		return nil, fmt.Errorf("list %s DHCP options: %w", protocol, err)
	}
	return table.Unique(rows, ignoreNotFound,
		fmt.Errorf("DHCP options not found for switch %s port %s: %w", lsName, portName, table.ErrNotFound),
		fmt.Errorf("multiple %s DHCP options for switch %s port %s", protocol, lsName, portName))
}

func (c *Controller) updateDHCPOptionTable(lsName, portName, cidr, protocol, gateway, options string, mtu int) (string, error) {
	if lsName == "" || cidr == "" {
		return "", errors.New("logical switch name and cidr are required")
	}
	current, err := c.getDHCPOptionsTable(lsName, portName, protocol, true)
	if err != nil {
		return "", err
	}
	var optionMap map[string]string
	if protocol == kubeovnv1.ProtocolIPv4 {
		optionMap = ovs.BuildDHCPv4Options(options, gateway, "", mtu, []string{"lease_time", "router", "server_id", "server_mac", "mtu"})
	} else {
		optionMap = ovs.BuildDHCPv6Options(options, "", []string{"server_id"})
	}
	if current != nil {
		if protocol == kubeovnv1.ProtocolIPv4 && optionMap["server_mac"] == "" {
			optionMap["server_mac"] = current.Options["server_mac"]
		}
		if protocol == kubeovnv1.ProtocolIPv6 && optionMap["server_id"] == "" {
			optionMap["server_id"] = current.Options["server_id"]
		}
		if current.Cidr == cidr && maps.Equal(current.Options, optionMap) {
			return current.UUID, nil
		}
		current.Cidr = cidr
		current.Options = optionMap
		if err := c.updateRow(current, "dhcp-options-update", &current.Cidr, &current.Options); err != nil {
			return "", err
		}
		return current.UUID, nil
	}

	if protocol == kubeovnv1.ProtocolIPv4 && optionMap["server_mac"] == "" {
		optionMap["server_mac"] = util.GenerateMac()
	}
	if protocol == kubeovnv1.ProtocolIPv6 && optionMap["server_id"] == "" {
		optionMap["server_id"] = util.GenerateMac()
	}
	externalIDs := map[string]string{
		ovs.LogicalSwitchKey: lsName,
		"protocol":           protocol,
		"vendor":             util.CniTypeName,
	}
	if portName != "" {
		externalIDs[ovs.PortKey] = portName
	}
	created := &ovnnb.DHCPOptions{
		UUID:        ovsclient.NamedUUID(),
		Cidr:        cidr,
		Options:     optionMap,
		ExternalIDs: externalIDs,
	}
	if err := table.Create(context.Background(), c.OVNNbTables, &ovnnb.DHCPOptions{}, "dhcp-options-create", created); err != nil {
		return "", err
	}
	if current, err = c.getDHCPOptionsTable(lsName, portName, protocol, false); err != nil {
		return "", err
	}
	return current.UUID, nil
}

func (c *Controller) updateSubnetDHCPOptionsTable(subnet *kubeovnv1.Subnet, mtu int) (*ovs.DHCPOptionsUUIDs, error) {
	if !subnet.Spec.EnableDHCP {
		return &ovs.DHCPOptionsUUIDs{}, c.deleteDHCPOptions(subnet.Name, subnet.Spec.Protocol)
	}

	cidrBlocks := strings.Split(subnet.Spec.CIDRBlock, ",")
	gateways := strings.Split(subnet.Spec.Gateway, ",")
	if subnet.Status.U2OInterconnectionIP != "" && subnet.Spec.U2OInterconnection {
		gateways = strings.Split(subnet.Status.U2OInterconnectionIP, ",")
	}
	result := &ovs.DHCPOptionsUUIDs{}
	var err error
	switch util.CheckProtocol(subnet.Spec.CIDRBlock) {
	case kubeovnv1.ProtocolIPv4:
		result.DHCPv4OptionsUUID, err = c.updateDHCPOptionTable(subnet.Name, "", cidrBlocks[0], kubeovnv1.ProtocolIPv4, gateways[0], subnet.Spec.DHCPv4Options, mtu)
	case kubeovnv1.ProtocolIPv6:
		result.DHCPv6OptionsUUID, err = c.updateDHCPOptionTable(subnet.Name, "", cidrBlocks[0], kubeovnv1.ProtocolIPv6, "", subnet.Spec.DHCPv6Options, mtu)
	case kubeovnv1.ProtocolDual:
		if len(cidrBlocks) < 2 || len(gateways) < 1 {
			return nil, fmt.Errorf("invalid dual-stack subnet %s", subnet.Name)
		}
		result.DHCPv4OptionsUUID, err = c.updateDHCPOptionTable(subnet.Name, "", cidrBlocks[0], kubeovnv1.ProtocolIPv4, gateways[0], subnet.Spec.DHCPv4Options, mtu)
		if err == nil {
			result.DHCPv6OptionsUUID, err = c.updateDHCPOptionTable(subnet.Name, "", cidrBlocks[1], kubeovnv1.ProtocolIPv6, "", subnet.Spec.DHCPv6Options, mtu)
		}
	default:
		return nil, fmt.Errorf("unsupported subnet protocol %q", subnet.Spec.Protocol)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (c *Controller) updatePortDHCPOptionsTable(lsName, portName string, subnetDHCP *ovs.DHCPOptionsUUIDs, cidrBlock, gateway, v4Options, v6Options string, mtu int) (*ovs.DHCPOptionsUUIDs, bool, error) {
	if v4Options != "" || v6Options != "" {
		cidrs := strings.Split(cidrBlock, ",")
		gws := strings.Split(gateway, ",")
		result := &ovs.DHCPOptionsUUIDs{}
		protocol := util.CheckProtocol(cidrBlock)
		var err error
		if (protocol == kubeovnv1.ProtocolIPv4 || protocol == kubeovnv1.ProtocolDual) && v4Options != "" {
			gw := ""
			if len(gws) > 0 {
				gw = gws[0]
			}
			result.DHCPv4OptionsUUID, err = c.updateDHCPOptionTable(lsName, portName, cidrs[0], kubeovnv1.ProtocolIPv4, gw, v4Options, mtu)
		}
		if err == nil && (protocol == kubeovnv1.ProtocolIPv6 || protocol == kubeovnv1.ProtocolDual) && v6Options != "" {
			index := 0
			if protocol == kubeovnv1.ProtocolDual {
				index = 1
			}
			result.DHCPv6OptionsUUID, err = c.updateDHCPOptionTable(lsName, portName, cidrs[index], kubeovnv1.ProtocolIPv6, "", v6Options, mtu)
		}
		if err != nil {
			return nil, false, err
		}
		if subnetDHCP != nil {
			if result.DHCPv4OptionsUUID == "" {
				result.DHCPv4OptionsUUID = subnetDHCP.DHCPv4OptionsUUID
			}
			if result.DHCPv6OptionsUUID == "" {
				result.DHCPv6OptionsUUID = subnetDHCP.DHCPv6OptionsUUID
			}
		}
		lsp, err := c.getLogicalSwitchPort(portName, true)
		if err != nil {
			return nil, false, err
		}
		if lsp != nil {
			if err := c.updateLSPDHCPPointersTable(lsp, result); err != nil {
				return nil, false, err
			}
		}
		return result, true, nil
	}

	lsp, err := c.getLogicalSwitchPort(portName, true)
	if err != nil || lsp == nil {
		return subnetDHCP, false, err
	}
	subnetV4, subnetV6 := "", ""
	if subnetDHCP != nil {
		subnetV4, subnetV6 = subnetDHCP.DHCPv4OptionsUUID, subnetDHCP.DHCPv6OptionsUUID
	}
	if ptrString(lsp.Dhcpv4Options) == subnetV4 && ptrString(lsp.Dhcpv6Options) == subnetV6 {
		return subnetDHCP, false, nil
	}
	if err := c.deleteDHCPOptionsForPort(portName); err != nil {
		return nil, false, err
	}
	if err := c.updateLSPDHCPPointersTable(lsp, subnetDHCP); err != nil {
		return nil, false, err
	}
	return subnetDHCP, false, nil
}

func (c *Controller) updateLSPDHCPPointersTable(lsp *ovnnb.LogicalSwitchPort, options *ovs.DHCPOptionsUUIDs) error {
	var v4, v6 *string
	if options != nil {
		if options.DHCPv4OptionsUUID != "" {
			v4 = &options.DHCPv4OptionsUUID
		}
		if options.DHCPv6OptionsUUID != "" {
			v6 = &options.DHCPv6OptionsUUID
		}
	}
	if equalOptionalString(lsp.Dhcpv4Options, v4) && equalOptionalString(lsp.Dhcpv6Options, v6) {
		return nil
	}
	lsp.Dhcpv4Options, lsp.Dhcpv6Options = v4, v6
	return c.updateRow(lsp, "lsp-update", &lsp.Dhcpv4Options, &lsp.Dhcpv6Options)
}

func ptrString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

type databaseLifecycle interface {
	Echo(context.Context) error
	Close()
}

type bfdMonitor interface {
	MonitorBFD()
}

func (c *Controller) echoNB(ctx context.Context) error {
	if lifecycle, ok := c.OVNNbTables.(databaseLifecycle); ok {
		return lifecycle.Echo(ctx)
	}
	return c.OVNNbClient.Echo(ctx)
}

func (c *Controller) echoSB(ctx context.Context) error {
	if lifecycle, ok := c.OVNSbTables.(databaseLifecycle); ok {
		return lifecycle.Echo(ctx)
	}
	return c.OVNSbClient.Echo(ctx)
}

func (c *Controller) closeNB() {
	if lifecycle, ok := c.OVNNbTables.(databaseLifecycle); ok {
		lifecycle.Close()
		return
	}
	if c.OVNNbClient != nil {
		c.OVNNbClient.Close()
	}
}

func (c *Controller) closeSB() {
	if lifecycle, ok := c.OVNSbTables.(databaseLifecycle); ok {
		lifecycle.Close()
		return
	}
	if c.OVNSbClient != nil {
		c.OVNSbClient.Close()
	}
}

func (c *Controller) monitorBFD() {
	if monitor, ok := c.OVNNbTables.(bfdMonitor); ok {
		monitor.MonitorBFD()
		return
	}
	if c.OVNNbClient != nil {
		c.OVNNbClient.MonitorBFD()
	}
}

type natGwBFDStatusNotifier interface {
	OnNatGwBFDStatusChange(handler func(gateway string))
}

// watchNatGwBFDStatus reconciles a VPC NAT gateway whenever one of its BFD sessions changes status.
func (c *Controller) watchNatGwBFDStatus() {
	if notifier, ok := c.OVNNbClient.(natGwBFDStatusNotifier); ok {
		notifier.OnNatGwBFDStatusChange(func(gateway string) {
			c.enqueueAddOrUpdateVpcNatGwByName(gateway, "bfd-status-change")
		})
	}
}

// logicalSwitchPortParent returns the unique logical switch that owns an LSP
// reference. The external ID is preferred; the UUID scan handles legacy rows
// without a parent external ID and preserves the old client's validation.
func (c *Controller) logicalSwitchPortParent(lsp *ovnnb.LogicalSwitchPort) (*ovnnb.LogicalSwitch, error) {
	if lsp == nil {
		return nil, errors.New("logical switch port is nil")
	}
	if lsName := lsp.ExternalIDs[ovs.LogicalSwitchKey]; lsName != "" {
		return c.getLogicalSwitch(lsName, false)
	}
	rows, err := c.listLogicalSwitches(false, func(row *ovnnb.LogicalSwitch) bool {
		return slices.Contains(row.Ports, lsp.UUID)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list logical switches by LSP UUID %s: %w", lsp.UUID, err)
	}
	return table.Unique(rows, false,
		fmt.Errorf("no logical switch found for LSP %s", lsp.UUID),
		fmt.Errorf("multiple logical switches found for LSP %s: %s", lsp.UUID, strings.Join(rowNames(rows, func(row *ovnnb.LogicalSwitch) string { return row.Name }), ", ")))
}

func (c *Controller) logicalRouterPortParent(lrp *ovnnb.LogicalRouterPort) (*ovnnb.LogicalRouter, error) {
	if lrp == nil {
		return nil, errors.New("logical router port is nil")
	}
	if lrName := lrp.ExternalIDs["lr"]; lrName != "" {
		return c.getLogicalRouter(lrName, false)
	}
	rows, err := c.listLogicalRouters(false, func(row *ovnnb.LogicalRouter) bool {
		return slices.Contains(row.Ports, lrp.UUID)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list logical routers by LRP UUID %s: %w", lrp.UUID, err)
	}
	return table.Unique(rows, false,
		fmt.Errorf("no logical router found for LRP %s", lrp.UUID),
		fmt.Errorf("multiple logical routers found for LRP %s: %s", lrp.UUID, strings.Join(rowNames(rows, func(row *ovnnb.LogicalRouter) string { return row.Name }), ", ")))
}

func (c *Controller) logicalSwitchPortDeleteOps(lsp *ovnnb.LogicalSwitchPort) ([]ovsdb.Operation, error) {
	parent, err := c.logicalSwitchPortParent(lsp)
	if err != nil {
		return nil, err
	}
	return c.mutateUUIDField(&ovnnb.LogicalSwitch{}, parent, &parent.Ports, []string{lsp.UUID}, ovsdb.MutateOperationDelete)
}

func (c *Controller) logicalRouterPortDeleteOps(lrp *ovnnb.LogicalRouterPort) ([]ovsdb.Operation, error) {
	parent, err := c.logicalRouterPortParent(lrp)
	if err != nil {
		return nil, err
	}
	return c.mutateUUIDField(&ovnnb.LogicalRouter{}, parent, &parent.Ports, []string{lrp.UUID}, ovsdb.MutateOperationDelete)
}

func (c *Controller) deleteLogicalSwitchPort(name string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteLogicalSwitchPort(name)
	}
	lsp, err := c.getLogicalSwitchPort(name, true)
	if err != nil || lsp == nil {
		return err
	}
	if err = c.deleteDHCPOptionsForPort(name); err != nil {
		klog.Warningf("failed to delete per-port dhcp options for %s during LSP deletion: %v", name, err)
	}
	ops, err := c.logicalSwitchPortDeleteOps(lsp)
	if err != nil {
		return fmt.Errorf("generate operations for deleting logical switch port %s: %w", name, err)
	}
	return c.OVNNbTables.Table(&ovnnb.LogicalSwitch{}).Transact(context.Background(), "lsp-del", ops...)
}

func (c *Controller) deleteLogicalRouterPort(name string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteLogicalRouterPort(name)
	}
	lrp, err := c.getLogicalRouterPort(name, true)
	if err != nil || lrp == nil {
		return err
	}
	ops, err := c.logicalRouterPortDeleteOps(lrp)
	if err != nil {
		return fmt.Errorf("generate operations for deleting logical router port %s: %w", name, err)
	}
	return c.OVNNbTables.Table(&ovnnb.LogicalRouter{}).Transact(context.Background(), "lrp-del", ops...)
}

func (c *Controller) getHAChassisGroup(name string, ignoreNotFound bool) (*ovnnb.HAChassisGroup, error) {
	group, err := c.getIndexed(&ovnnb.HAChassisGroup{Name: name}, func() (*ovnnb.HAChassisGroup, error) {
		return c.OVNNbClient.GetHAChassisGroup(name, ignoreNotFound)
	})
	if err != nil {
		if ignoreNotFound && errors.Is(err, table.ErrNotFound) {
			return nil, nil
		}
		if c.OVNNbTables == nil {
			return nil, err
		}
		return nil, fmt.Errorf("failed to get HA chassis group %q: %w", name, err)
	}
	return group, nil
}

// createHAChassisGroup reconciles both the group row and its HA_Chassis child
// rows in one transaction. The operation order intentionally mirrors the
// legacy helper so a controller retry remains idempotent.
func (c *Controller) createHAChassisGroup(name string, chassises []string, externalIDs map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateHAChassisGroup(name, chassises, externalIDs)
	}
	group, err := c.getHAChassisGroup(name, true)
	if err != nil {
		return err
	}
	var operations []ovsdb.Operation
	ids := withVendor(externalIDs)
	if group == nil {
		group = &ovnnb.HAChassisGroup{
			UUID:        ovsclient.NamedUUID(),
			Name:        name,
			ExternalIDs: ids,
		}
		createOps, createErr := c.createOps(group)
		if createErr != nil {
			return createErr
		}
		operations = append(operations, createOps...)
	} else {
		group.ExternalIDs = ids
		updateOps, updateErr := c.updateOps(group, &group.ExternalIDs)
		if updateErr != nil {
			return updateErr
		}
		operations = append(operations, updateOps...)
	}

	existing, err := c.listAttached(group.HaChassis, &ovnnb.HAChassis{}, nil)
	if err != nil {
		return err
	}
	priorityMap := make(map[string]int, len(chassises))
	for i, chassis := range chassises {
		priorityMap[chassis] = 100 - i
	}
	var removed []string
	for i := range existing {
		chassis := &existing[i]
		if priority, ok := priorityMap[chassis.ChassisName]; ok {
			delete(priorityMap, chassis.ChassisName)
			if chassis.Priority != priority {
				chassis.Priority = priority
				updateOps, updateErr := c.updateOps(chassis, &chassis.Priority)
				if updateErr != nil {
					return updateErr
				}
				operations = append(operations, updateOps...)
			}
			continue
		}
		removed = append(removed, chassis.UUID)
	}
	if len(removed) != 0 {
		deleteOps, deleteErr := c.mutateUUIDField(&ovnnb.HAChassisGroup{}, group, &group.HaChassis, removed, ovsdb.MutateOperationDelete)
		if deleteErr != nil {
			return deleteErr
		}
		operations = append(operations, deleteOps...)
	}
	for chassis, priority := range priorityMap {
		row := &ovnnb.HAChassis{
			UUID:        ovsclient.NamedUUID(),
			ChassisName: chassis,
			Priority:    priority,
			ExternalIDs: withVendor(map[string]string{"group": name}),
		}
		attachOps, attachErr := c.createAndAttach(row, group, &group.HaChassis, row.UUID)
		if attachErr != nil {
			return attachErr
		}
		operations = append(operations, attachOps...)
	}
	return c.transactOps(&ovnnb.HAChassisGroup{}, "ha-chassis-group-add", operations...)
}

func (c *Controller) deleteHAChassisGroup(name string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteHAChassisGroup(name)
	}
	group, err := c.getHAChassisGroup(name, true)
	if err != nil || group == nil {
		return err
	}
	ops, err := c.deleteOps(group)
	if err != nil {
		return err
	}
	return c.transactOps(&ovnnb.HAChassisGroup{}, "ha-chassis-group-del", ops...)
}

func (c *Controller) setLogicalRouterPortHAChassisGroup(lrpName, groupName string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.SetLogicalRouterPortHAChassisGroup(lrpName, groupName)
	}
	lrp, err := c.getLogicalRouterPort(lrpName, false)
	if err != nil {
		return err
	}
	group, err := c.getHAChassisGroup(groupName, false)
	if err != nil {
		return err
	}
	if lrp.HaChassisGroup != nil && *lrp.HaChassisGroup == group.UUID {
		return nil
	}
	lrp.HaChassisGroup = &group.UUID
	return c.updateRow(lrp, "lrp-update", &lrp.HaChassisGroup)
}

func (c *Controller) deleteMeter(name string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteMeter(name)
	}
	meter := &ovnnb.Meter{Name: name}
	if err := table.Get(context.Background(), c.OVNNbTables, meter, meter); err != nil {
		if errors.Is(err, table.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("failed to get meter %s: %w", name, err)
	}
	operations, err := c.deleteOps(meter)
	if err != nil {
		return fmt.Errorf("failed to build delete operations for meter %s: %w", name, err)
	}
	for _, bandUUID := range meter.Bands {
		bandOps, bandErr := c.deleteOps(&ovnnb.MeterBand{UUID: bandUUID})
		if bandErr != nil {
			return fmt.Errorf("failed to remove meter band %s for %s: %w", bandUUID, name, bandErr)
		}
		operations = append(operations, bandOps...)
	}
	return c.transactOps(meter, "meter-del", operations...)
}

func (c *Controller) logicalRouterStaticRouteMutationOps(lr *ovnnb.LogicalRouter, uuids []string, mutator ovsdb.Mutator) ([]ovsdb.Operation, error) {
	return c.mutateUUIDField(&ovnnb.LogicalRouter{}, lr, &lr.StaticRoutes, uuids, mutator)
}

func (c *Controller) addLogicalRouterStaticRoute(lrName, routeTable, policy, ipPrefix string, bfdID *string, externalIDs map[string]string, nexthops ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.AddLogicalRouterStaticRoute(lrName, routeTable, policy, ipPrefix, bfdID, externalIDs, nexthops...)
	}
	if policy == "" {
		policy = ovnnb.LogicalRouterStaticRoutePolicyDstIP
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	routes, err := c.listLogicalRouterStaticRoutes(lrName, &routeTable, &policy, ipPrefix, nil)
	if err != nil {
		return err
	}
	existing := make(set.Set[string], len(routes))
	var toDelete []string
	for _, route := range routes {
		if slices.Contains(nexthops, route.Nexthop) {
			existing[route.Nexthop] = struct{}{}
			continue
		}
		if route.BFD != nil && bfdID != nil && *route.BFD != *bfdID {
			continue
		}
		toDelete = append(toDelete, route.UUID)
	}
	slices.Sort(toDelete)
	if len(toDelete) != 0 {
		ops, opErr := c.logicalRouterStaticRouteMutationOps(lr, toDelete, ovsdb.MutateOperationDelete)
		if opErr != nil {
			return opErr
		}
		if err = c.transactOps(lr, "lr-route-del", ops...); err != nil {
			return fmt.Errorf("failed to delete static routes from logical router %s: %w", lrName, err)
		}
	}

	models := make([]model.Model, 0, len(nexthops))
	uuids := make([]string, 0, len(nexthops))
	for _, nexthop := range nexthops {
		if _, ok := existing[nexthop]; ok {
			continue
		}
		routePolicy := policy
		route := &ovnnb.LogicalRouterStaticRoute{
			UUID:        ovsclient.NamedUUID(),
			Policy:      &routePolicy,
			IPPrefix:    ipPrefix,
			Nexthop:     nexthop,
			RouteTable:  routeTable,
			ExternalIDs: externalIDs,
		}
		if bfdID != nil {
			route.BFD = bfdID
			route.Options = map[string]string{util.StaticRouteBfdEcmp: "true"}
		}
		models = append(models, route)
		uuids = append(uuids, route.UUID)
	}
	if len(models) == 0 {
		return nil
	}
	operations, err := c.createModelsAndAttach(models, lr, &lr.StaticRoutes, uuids)
	if err != nil {
		return fmt.Errorf("generate operations for creating static routes: %w", err)
	}
	return c.transactOps(&ovnnb.LogicalRouterStaticRoute{}, "lr-routes-add", operations...)
}

func (c *Controller) deleteLogicalRouterStaticRoute(lrName string, routeTable, policy *string, ipPrefix, nexthop string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteLogicalRouterStaticRoute(lrName, routeTable, policy, ipPrefix, nexthop)
	}
	lr, err := c.getLogicalRouter(lrName, true)
	if err != nil || lr == nil {
		return err
	}
	if policy == nil || *policy == "" {
		policy = new(ovnnb.LogicalRouterStaticRoutePolicyDstIP)
	}
	routes, err := c.listLogicalRouterStaticRoutes(lrName, routeTable, policy, ipPrefix, nil)
	if err != nil {
		return err
	}
	uuids := make([]string, 0, len(routes))
	for _, route := range routes {
		if nexthop == "" || route.Nexthop == nexthop {
			uuids = append(uuids, route.UUID)
		}
	}
	slices.Sort(uuids)
	if err := c.mutateRouterField(lr, &lr.StaticRoutes, uuids, ovsdb.MutateOperationDelete, "lr-route-del"); err != nil {
		return fmt.Errorf("generate operations for removing static routes from logical router %s: %w", lrName, err)
	}
	return nil
}

func (c *Controller) batchDeleteLogicalRouterStaticRoutes(lrName string, requested []*ovnnb.LogicalRouterStaticRoute) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.BatchDeleteLogicalRouterStaticRoute(lrName, requested)
	}
	lr, err := c.getLogicalRouter(lrName, true)
	if err != nil || lr == nil {
		return err
	}
	targets := make(map[string]string, len(requested))
	for _, route := range requested {
		if route == nil {
			continue
		}
		policy := ovnnb.LogicalRouterStaticRoutePolicyDstIP
		if route.Policy != nil && *route.Policy != "" {
			policy = *route.Policy
		}
		targets[route.RouteTable+"\x00"+policy+"\x00"+route.IPPrefix] = route.Nexthop
	}
	routes, err := c.listLogicalRouterStaticRoutes(lrName, nil, nil, "", nil)
	if err != nil {
		return err
	}
	uuids := make([]string, 0, len(routes))
	for _, route := range routes {
		policy := ovnnb.LogicalRouterStaticRoutePolicyDstIP
		if route.Policy != nil && *route.Policy != "" {
			policy = *route.Policy
		}
		nexthop, ok := targets[route.RouteTable+"\x00"+policy+"\x00"+route.IPPrefix]
		if ok && (nexthop == "" || nexthop == route.Nexthop) {
			uuids = append(uuids, route.UUID)
		}
	}
	slices.Sort(uuids)
	return c.mutateRouterField(lr, &lr.StaticRoutes, uuids, ovsdb.MutateOperationDelete, "lr-route-del")
}

func (c *Controller) createLogicalRouterPort(lrName, lrpName, mac string, networks []string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateLogicalRouterPort(lrName, lrpName, mac, networks)
	}
	if existing, err := c.getLogicalRouterPort(lrpName, true); err != nil {
		return err
	} else if existing != nil {
		return nil
	}
	if mac == "" {
		mac = util.GenerateMac()
	}
	row := &ovnnb.LogicalRouterPort{
		UUID:        ovsclient.NamedUUID(),
		Name:        lrpName,
		MAC:         mac,
		Networks:    networks,
		ExternalIDs: map[string]string{"lr": lrName, "vendor": util.CniTypeName},
	}
	parent, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	ops, err := c.createAndAttach(row, parent, &parent.Ports, row.UUID)
	if err != nil {
		return fmt.Errorf("generate operations for creating logical router port %s: %w", lrpName, err)
	}
	return c.transactOps(&ovnnb.LogicalRouterPort{}, "lrp-add", ops...)
}

func (c *Controller) createPeerRouterPort(localRouter, remoteRouter, localRouterPortIP string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreatePeerRouterPort(localRouter, remoteRouter, localRouterPortIP)
	}
	lrpName := fmt.Sprintf("%s-%s", localRouter, remoteRouter)
	if existing, err := c.getLogicalRouterPort(lrpName, true); err != nil {
		return err
	} else if existing != nil {
		networks := strings.Split(localRouterPortIP, ",")
		if slices.Equal(existing.Networks, networks) {
			return nil
		}
		existing.Networks = networks
		return c.OVNNbTables.Table(&ovnnb.LogicalRouterPort{}).Update(
			context.Background(), "lrp-update", existing, existing, &existing.Networks,
		)
	}
	parent, err := c.getLogicalRouter(localRouter, false)
	if err != nil {
		return err
	}
	peerName := fmt.Sprintf("%s-%s", remoteRouter, localRouter)
	row := &ovnnb.LogicalRouterPort{
		UUID:     ovsclient.NamedUUID(),
		Name:     lrpName,
		MAC:      util.GenerateMac(),
		Networks: strings.Split(localRouterPortIP, ","),
		Peer:     &peerName,
		ExternalIDs: map[string]string{
			"lr": localRouter, "vendor": util.CniTypeName,
		},
	}
	ops, err := c.createAndAttach(row, parent, &parent.Ports, row.UUID)
	if err != nil {
		return err
	}
	return c.transactOps(&ovnnb.LogicalRouterPort{}, "lrp-add", ops...)
}

func (c *Controller) createGatewayChassisesOps(lrp *ovnnb.LogicalRouterPort, chassises []string) ([]ovsdb.Operation, error) {
	if lrp == nil || len(chassises) == 0 {
		return nil, nil
	}
	var operations []ovsdb.Operation
	uuids := make([]string, 0, len(chassises))
	for index, chassisName := range chassises {
		name := lrp.Name + "-" + chassisName
		existing := &ovnnb.GatewayChassis{Name: name}
		if err := c.OVNNbTables.Table(&ovnnb.GatewayChassis{}).Get(context.Background(), existing); err != nil {
			if !errors.Is(err, table.ErrNotFound) {
				return nil, err
			}
			row := &ovnnb.GatewayChassis{
				UUID:        ovsclient.NamedUUID(),
				Name:        name,
				ChassisName: chassisName,
				Priority:    100 - index,
				ExternalIDs: map[string]string{"lrp": lrp.Name},
			}
			createOps, createErr := c.OVNNbTables.Table(&ovnnb.GatewayChassis{}).CreateOps(row)
			if createErr != nil {
				return nil, createErr
			}
			operations = append(operations, createOps...)
			uuids = append(uuids, row.UUID)
			continue
		}
		uuids = append(uuids, existing.UUID)
	}
	if len(uuids) == 0 {
		return operations, nil
	}
	parentOps, err := c.mutateUUIDField(&ovnnb.LogicalRouterPort{}, lrp, &lrp.GatewayChassis, slices.Clip(uuids), ovsdb.MutateOperationInsert)
	if err != nil {
		return nil, err
	}
	return append(operations, parentOps...), nil
}

func (c *Controller) reconcileLogicalSwitchPatchPortOps(lsName, lspName, lrpName string) (*ovnnb.LogicalSwitchPort, []ovsdb.Operation, error) {
	ls, err := c.getLogicalSwitch(lsName, false)
	if err != nil {
		return nil, nil, err
	}
	lsp, err := c.getLogicalSwitchPort(lspName, true)
	if err != nil {
		return nil, nil, err
	}
	var operations []ovsdb.Operation
	if lsp == nil {
		lsp = &ovnnb.LogicalSwitchPort{
			UUID:        ovsclient.NamedUUID(),
			Name:        lspName,
			Addresses:   []string{"router"},
			Type:        "router",
			Options:     map[string]string{"router-port": lrpName},
			ExternalIDs: lspParentIDs(lsName, nil),
		}
		createOps, err := c.OVNNbTables.Table(&ovnnb.LogicalSwitchPort{}).CreateOps(lsp)
		if err != nil {
			return nil, nil, err
		}
		operations = append(operations, createOps...)
	} else {
		parents, err := c.listLogicalSwitches(false, func(row *ovnnb.LogicalSwitch) bool {
			return row.Name != lsName && slices.Contains(row.Ports, lsp.UUID)
		})
		if err != nil {
			return nil, nil, fmt.Errorf("list current logical switch parents for %s: %w", lspName, err)
		}
		detachOps, detachErr := c.detachUUIDFromParents(parents, &ovnnb.LogicalSwitch{}, func(row *ovnnb.LogicalSwitch) *[]string { return &row.Ports }, lsp.UUID)
		if detachErr != nil {
			return nil, nil, detachErr
		}
		operations = append(operations, detachOps...)
		externalIDs, changed := ensureParentExternalIDs(lsp.ExternalIDs, ovs.LogicalSwitchKey, lsName)
		if changed {
			lsp.ExternalIDs = externalIDs
			updateOps, updateErr := c.OVNNbTables.Table(&ovnnb.LogicalSwitchPort{}).UpdateOps(lsp, lsp, &lsp.ExternalIDs)
			if updateErr != nil {
				return nil, nil, updateErr
			}
			operations = append(operations, updateOps...)
		}
	}
	parentOps, err := c.mutateUUIDField(&ovnnb.LogicalSwitch{}, ls, &ls.Ports, []string{lsp.UUID}, ovsdb.MutateOperationInsert)
	if err != nil {
		return nil, nil, err
	}
	return lsp, append(operations, parentOps...), nil
}

func (c *Controller) reconcileLogicalRouterPatchPortOps(lrName, lrpName, ip, mac string) (*ovnnb.LogicalRouterPort, []ovsdb.Operation, error) {
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return nil, nil, err
	}
	lrp, err := c.getLogicalRouterPort(lrpName, true)
	if err != nil {
		return nil, nil, err
	}
	var operations []ovsdb.Operation
	if lrp == nil {
		lrp = &ovnnb.LogicalRouterPort{
			UUID:        ovsclient.NamedUUID(),
			Name:        lrpName,
			Networks:    strings.Split(ip, ","),
			MAC:         mac,
			ExternalIDs: map[string]string{"lr": lrName, "vendor": util.CniTypeName},
		}
		createOps, err := c.OVNNbTables.Table(&ovnnb.LogicalRouterPort{}).CreateOps(lrp)
		if err != nil {
			return nil, nil, err
		}
		operations = append(operations, createOps...)
	} else {
		parents, err := c.listLogicalRouters(false, func(row *ovnnb.LogicalRouter) bool {
			return row.Name != lrName && slices.Contains(row.Ports, lrp.UUID)
		})
		if err != nil {
			return nil, nil, fmt.Errorf("list current logical router parents for %s: %w", lrpName, err)
		}
		detachOps, detachErr := c.detachUUIDFromParents(parents, &ovnnb.LogicalRouter{}, func(row *ovnnb.LogicalRouter) *[]string { return &row.Ports }, lrp.UUID)
		if detachErr != nil {
			return nil, nil, detachErr
		}
		operations = append(operations, detachOps...)
		externalIDs, changed := ensureParentExternalIDs(lrp.ExternalIDs, "lr", lrName)
		if changed {
			lrp.ExternalIDs = externalIDs
			updateOps, updateErr := c.OVNNbTables.Table(&ovnnb.LogicalRouterPort{}).UpdateOps(lrp, lrp, &lrp.ExternalIDs)
			if updateErr != nil {
				return nil, nil, updateErr
			}
			operations = append(operations, updateOps...)
		}
	}
	parentOps, err := c.mutateUUIDField(&ovnnb.LogicalRouter{}, lr, &lr.Ports, []string{lrp.UUID}, ovsdb.MutateOperationInsert)
	if err != nil {
		return nil, nil, err
	}
	return lrp, append(operations, parentOps...), nil
}

func (c *Controller) createLogicalPatchPort(lsName, lrName, lspName, lrpName, ip, mac string, chassises ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateLogicalPatchPort(lsName, lrName, lspName, lrpName, ip, mac, chassises...)
	}
	if ip != "" {
		if err := util.CheckCidrs(ip); err != nil {
			return fmt.Errorf("invalid ip %s: %w", ip, err)
		}
	}
	if mac == "" {
		mac = util.GenerateMac()
	}
	lsp, lspOps, err := c.reconcileLogicalSwitchPatchPortOps(lsName, lspName, lrpName)
	if err != nil {
		return err
	}
	lrp, lrpOps, err := c.reconcileLogicalRouterPatchPortOps(lrName, lrpName, ip, mac)
	if err != nil {
		return err
	}
	operations := append(lspOps, lrpOps...)
	gatewayOps, err := c.createGatewayChassisesOps(lrp, chassises)
	if err != nil {
		return err
	}
	operations = append(operations, gatewayOps...)
	natAddressOps, natAddressErr := c.gatewayRouterPortNatAddressOps(lsp, len(lrp.GatewayChassis) != 0 || len(chassises) != 0)
	if natAddressErr != nil {
		return natAddressErr
	}
	operations = append(operations, natAddressOps...)
	if len(operations) == 0 {
		return nil
	}
	return c.OVNNbTables.Table(&ovnnb.LogicalRouterPort{}).Transact(
		context.Background(), "lrp-lsp-add", operations...,
	)
}

func (c *Controller) gatewayRouterPortNatAddressOps(lsp *ovnnb.LogicalSwitchPort, enabled bool) ([]ovsdb.Operation, error) {
	if lsp == nil {
		return nil, nil
	}
	current := lsp.Options["nat-addresses"]
	if (enabled && current == "router") || (!enabled && current == "") {
		return nil, nil
	}
	mutator := ovsdb.MutateOperationDelete
	value := map[string]string{"nat-addresses": "router"}
	if enabled {
		mutator = ovsdb.MutateOperationInsert
	}
	return c.OVNNbTables.Table(&ovnnb.LogicalSwitchPort{}).MutateOps(lsp, model.Mutation{
		Field:   &lsp.Options,
		Value:   value,
		Mutator: mutator,
	})
}

func (c *Controller) removeLogicalPatchPort(lspName, lrpName string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.RemoveLogicalPatchPort(lspName, lrpName)
	}
	var operations []ovsdb.Operation
	if lsp, err := c.getLogicalSwitchPort(lspName, true); err != nil {
		return err
	} else if lsp != nil {
		ops, opErr := c.logicalSwitchPortDeleteOps(lsp)
		if opErr != nil {
			return opErr
		}
		operations = append(operations, ops...)
	}
	if lrp, err := c.getLogicalRouterPort(lrpName, true); err != nil {
		return err
	} else if lrp != nil {
		ops, opErr := c.logicalRouterPortDeleteOps(lrp)
		if opErr != nil {
			return opErr
		}
		operations = append(operations, ops...)
	}
	if len(operations) == 0 {
		return nil
	}
	return c.OVNNbTables.Table(&ovnnb.LogicalRouterPort{}).Transact(
		context.Background(), "lrp-lsp-del", operations...,
	)
}

// buildLogicalSwitchPortModel constructs the normal LSP row without coupling
// controller reconcile code to the legacy ovs client implementation.
func buildLogicalSwitchPortModel(lsName, lspName, ip, mac, podName, namespace string, portSecurity bool, securityGroups, vips string, enableDHCP bool, dhcpOptions *ovs.DHCPOptionsUUIDs, vpc string) *ovnnb.LogicalSwitchPort {
	row := &ovnnb.LogicalSwitchPort{
		UUID:        ovsclient.NamedUUID(),
		Name:        lspName,
		ExternalIDs: make(map[string]string),
	}
	ipList := strings.Split(ip, ",")
	vipList := strings.Split(vips, ",")
	addresses := make([]string, 0, len(ipList)+len(vipList)+1)
	addresses = append(addresses, mac)
	addresses = append(addresses, ipList...)
	if ip == "" {
		row.Addresses = []string{mac}
	} else {
		row.Addresses = []string{strings.TrimSpace(strings.Join(addresses, " "))}
		if portSecurity {
			if vips != "" {
				addresses = append(addresses, vipList...)
			}
			row.PortSecurity = []string{strings.TrimSpace(strings.Join(addresses, " "))}
		}
	}
	row.ExternalIDs["vendor"] = util.CniTypeName
	if securityGroups != "" {
		row.ExternalIDs[sgsKey] = strings.ReplaceAll(securityGroups, ",", "/")
		for sg := range strings.SplitSeq(securityGroups, ",") {
			row.ExternalIDs["associated_sg_"+sg] = "true"
		}
	}
	if vpc != "" && vpc != util.DefaultVpc && !strings.Contains(securityGroups, util.DefaultSecurityGroupName) {
		row.ExternalIDs["associated_sg_"+util.DefaultSecurityGroupName] = "false"
	}
	if vips != "" {
		row.ExternalIDs["vips"] = vips
		row.ExternalIDs["attach-vips"] = "true"
	}
	if podName != "" && namespace != "" {
		row.ExternalIDs["pod"] = namespace + "/" + podName
	}
	row.ExternalIDs[ovs.LogicalSwitchKey] = lsName
	if enableDHCP && dhcpOptions != nil {
		if dhcpOptions.DHCPv4OptionsUUID != "" {
			row.Dhcpv4Options = &dhcpOptions.DHCPv4OptionsUUID
		}
		if dhcpOptions.DHCPv6OptionsUUID != "" {
			row.Dhcpv6Options = &dhcpOptions.DHCPv6OptionsUUID
		}
	}
	return row
}

func equalOptionalString(left, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

// createLogicalSwitchPort reconciles a normal LSP row and its parent switch
// reference. Complex DHCP reconciliation remains in the OVS compatibility
// fallback when no Provider is installed.
func (c *Controller) createLogicalSwitchPort(lsName, lspName, ip, mac, podName, namespace string, portSecurity bool, securityGroups, vips string, enableDHCP bool, dhcpOptions *ovs.DHCPOptionsUUIDs, vpc string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateLogicalSwitchPort(lsName, lspName, ip, mac, podName, namespace, portSecurity, securityGroups, vips, enableDHCP, dhcpOptions, vpc)
	}
	existing, err := c.getLogicalSwitchPort(lspName, true)
	if err != nil {
		return err
	}
	desired := buildLogicalSwitchPortModel(lsName, lspName, ip, mac, podName, namespace, portSecurity, securityGroups, vips, enableDHCP, dhcpOptions, vpc)
	if existing != nil && existing.ExternalIDs[ovs.LogicalSwitchKey] == lsName {
		desired.UUID = existing.UUID
		if maps.Equal(existing.ExternalIDs, desired.ExternalIDs) && slices.Equal(existing.Addresses, desired.Addresses) &&
			slices.Equal(existing.PortSecurity, desired.PortSecurity) && equalOptionalString(existing.Dhcpv4Options, desired.Dhcpv4Options) &&
			equalOptionalString(existing.Dhcpv6Options, desired.Dhcpv6Options) {
			return nil
		}
		return c.OVNNbTables.Table(&ovnnb.LogicalSwitchPort{}).Update(
			context.Background(), "lsp-update", existing, desired,
			&desired.Addresses, &desired.Dhcpv4Options, &desired.Dhcpv6Options, &desired.PortSecurity, &desired.ExternalIDs,
		)
	}
	var operations []ovsdb.Operation
	if existing != nil {
		detachOps, err := c.logicalSwitchPortDeleteOps(existing)
		if err != nil {
			return fmt.Errorf("generate operations for moving logical switch port %s from logical switch %s: %w", lspName, existing.ExternalIDs[ovs.LogicalSwitchKey], err)
		}
		operations = append(operations, detachOps...)
	}
	parent, err := c.getLogicalSwitch(lsName, false)
	if err != nil {
		return err
	}
	attachOps, err := c.createAndAttach(desired, parent, &parent.Ports, desired.UUID)
	if err != nil {
		return fmt.Errorf("generate operations for creating logical switch port %s: %w", lspName, err)
	}
	operations = append(operations, attachOps...)
	return c.transactOps(&ovnnb.LogicalSwitchPort{}, "lsp-add", operations...)
}

func (c *Controller) createBareLogicalSwitchPort(lsName, lspName, ip, mac string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateBareLogicalSwitchPort(lsName, lspName, ip, mac)
	}
	if existing, err := c.getLogicalSwitchPort(lspName, true); err != nil {
		return err
	} else if existing != nil {
		return nil
	}
	ipList := strings.Split(ip, ",")
	addresses := make([]string, 0, len(ipList)+1)
	addresses = append(addresses, mac)
	addresses = append(addresses, ipList...)
	row := &ovnnb.LogicalSwitchPort{
		UUID:        ovsclient.NamedUUID(),
		Name:        lspName,
		Addresses:   []string{strings.TrimSpace(strings.Join(addresses, " "))},
		ExternalIDs: lspParentIDs(lsName, nil),
	}
	parent, err := c.getLogicalSwitch(lsName, false)
	if err != nil {
		return err
	}
	ops, err := c.createAndAttach(row, parent, &parent.Ports, row.UUID)
	if err != nil {
		return fmt.Errorf("generate operations for creating logical switch port %s: %w", lspName, err)
	}
	return c.transactOps(&ovnnb.LogicalSwitchPort{}, "lsp-add", ops...)
}

func (c *Controller) createVirtualLogicalSwitchPort(lspName, lsName, ip string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateVirtualLogicalSwitchPort(lspName, lsName, ip)
	}
	if err := c.migrateLegacyVirtualLogicalSwitchPort(lspName, lsName, ip); err != nil {
		return err
	}
	if existing, err := c.getLogicalSwitchPort(lspName, true); err != nil {
		return err
	} else if existing != nil {
		return c.updateVirtualLogicalSwitchPort(existing, ip)
	}
	parent, err := c.getLogicalSwitch(lsName, false)
	if err != nil {
		return err
	}
	row := &ovnnb.LogicalSwitchPort{
		UUID:        ovsclient.NamedUUID(),
		Name:        lspName,
		Type:        "virtual",
		Options:     map[string]string{"virtual-ip": ip},
		ExternalIDs: lspParentIDs(lsName, nil),
	}
	ops, err := c.createAndAttach(row, parent, &parent.Ports, row.UUID)
	if err != nil {
		return err
	}
	if err := c.transactOps(&ovnnb.LogicalSwitchPort{}, "lsp-add", ops...); err != nil {
		if existing, getErr := c.getLogicalSwitchPort(lspName, true); getErr == nil && existing != nil {
			return c.updateVirtualLogicalSwitchPort(existing, ip)
		}
		return fmt.Errorf("create virtual logical switch port %s: %w", lspName, err)
	}
	return nil
}

func (c *Controller) updateVirtualLogicalSwitchPort(lsp *ovnnb.LogicalSwitchPort, ip string) error {
	if lsp.Options["virtual-ip"] == ip {
		return nil
	}
	if lsp.Options == nil {
		lsp.Options = make(map[string]string)
	}
	lsp.Options["virtual-ip"] = ip
	return c.updateRow(lsp, "lsp-update", &lsp.Options)
}

func (c *Controller) setVirtualLogicalSwitchPortAddresses(name, addresses string) error {
	return c.updateLogicalSwitchPortWith(name, func() error {
		return c.OVNNbClient.SetVirtualLogicalSwitchPortAddresses(name, addresses)
	}, func(lsp *ovnnb.LogicalSwitchPort) ([]any, error) {
		if len(lsp.Addresses) == 1 && lsp.Addresses[0] == addresses {
			return nil, nil
		}
		lsp.Addresses = []string{addresses}
		return []any{&lsp.Addresses}, nil
	})
}

func (c *Controller) migrateLegacyVirtualLogicalSwitchPort(lspName, lsName, ip string) error {
	var oldName string
	for _, suffix := range []string{":ipv4", ":ipv6"} {
		baseName, ok := strings.CutSuffix(lspName, suffix)
		if !ok {
			continue
		}
		baseName, ok = strings.CutPrefix(baseName, "vip:")
		if ok && baseName != "" {
			oldName = baseName
			break
		}
	}
	if oldName == "" {
		return nil
	}

	legacyLsp, err := c.getLogicalSwitchPort(oldName, true)
	if err != nil {
		return fmt.Errorf("get legacy virtual logical switch port %s: %w", oldName, err)
	}
	if legacyLsp == nil || legacyLsp.Type != "virtual" || !slices.ContainsFunc(strings.Split(legacyLsp.Options["virtual-ip"], ","), func(address string) bool {
		return strings.TrimSpace(address) == ip
	}) {
		return nil
	}
	if legacySubnet := legacyLsp.ExternalIDs[logicalSwitchKey]; legacySubnet != "" && legacySubnet != lsName {
		return nil
	}

	targetLsp, err := c.getLogicalSwitchPort(lspName, true)
	if err != nil {
		return fmt.Errorf("get virtual logical switch port %s: %w", lspName, err)
	}

	var ops []ovsdb.Operation
	if targetLsp != nil {
		deleteOps, err := c.logicalSwitchPortDeleteOps(targetLsp)
		if err != nil {
			return fmt.Errorf("generate operations for deleting conflicting virtual logical switch port %s: %w", lspName, err)
		}
		ops = append(ops, deleteOps...)
	}

	legacyLsp.Name = lspName
	updateOps, err := c.OVNNbTables.Table(&ovnnb.LogicalSwitchPort{}).Where(&ovnnb.LogicalSwitchPort{UUID: legacyLsp.UUID}).Update(legacyLsp, &legacyLsp.Name)
	if err != nil {
		return fmt.Errorf("generate operations for renaming legacy virtual logical switch port %s: %w", oldName, err)
	}
	ops = append(ops, updateOps...)

	if err := c.transactOps(&ovnnb.LogicalSwitchPort{}, "lsp-vip-migrate", ops...); err != nil {
		return fmt.Errorf("migrate legacy virtual logical switch port %s to %s: %w", oldName, lspName, err)
	}
	return nil
}

func (c *Controller) createVirtualLogicalSwitchPorts(lsName string, ips ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateVirtualLogicalSwitchPorts(lsName, ips...)
	}
	parent, err := c.getLogicalSwitch(lsName, false)
	if err != nil {
		return err
	}
	var createOps []ovsdb.Operation
	for _, ip := range ips {
		lspName := fmt.Sprintf("%s-vip-%s", lsName, ip)
		if existing, getErr := c.getLogicalSwitchPort(lspName, true); getErr != nil {
			return getErr
		} else if existing != nil {
			continue
		}
		row := &ovnnb.LogicalSwitchPort{
			UUID:        ovsclient.NamedUUID(),
			Name:        lspName,
			Type:        "virtual",
			Options:     map[string]string{"virtual-ip": ip},
			ExternalIDs: lspParentIDs(lsName, nil),
		}
		ops, attachErr := c.createAndAttach(row, parent, &parent.Ports, row.UUID)
		if attachErr != nil {
			return attachErr
		}
		createOps = append(createOps, ops...)
	}
	if len(createOps) == 0 {
		return nil
	}
	return c.transactOps(&ovnnb.LogicalSwitchPort{}, "lsp-add", createOps...)
}

func (c *Controller) createLocalnetLogicalSwitchPort(lsName, lspName, provider, cidrBlock string, vlanID int) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateLocalnetLogicalSwitchPort(lsName, lspName, provider, cidrBlock, vlanID)
	}
	extra := make(map[string]string)
	if cidrBlock != "" {
		ipv4CIDR, ipv6CIDR := util.SplitStringIP(cidrBlock)
		if ipv4CIDR != "" {
			extra["ipv4_network"] = ipv4CIDR
		}
		if ipv6CIDR != "" {
			extra["ipv6_network"] = ipv6CIDR
		}
	}
	externalIDs := lspParentIDs(lsName, extra)
	options := map[string]string{"network_name": provider}
	if existing, err := c.getLogicalSwitchPort(lspName, true); err != nil {
		return err
	} else if existing != nil {
		if maps.Equal(existing.ExternalIDs, externalIDs) && maps.Equal(existing.Options, options) {
			return nil
		}
		existing.ExternalIDs = externalIDs
		existing.Options = options
		return c.updateRow(existing, "lsp-update", &existing.ExternalIDs, &existing.Options)
	}
	parent, err := c.getLogicalSwitch(lsName, false)
	if err != nil {
		return err
	}
	row := &ovnnb.LogicalSwitchPort{
		UUID:        ovsclient.NamedUUID(),
		Name:        lspName,
		Type:        "localnet",
		Addresses:   []string{"unknown"},
		Options:     options,
		ExternalIDs: externalIDs,
	}
	if vlanID > 0 && vlanID < 4096 {
		row.Tag = new(vlanID)
	}
	ops, err := c.createAndAttach(row, parent, &parent.Ports, row.UUID)
	if err != nil {
		return err
	}
	return c.transactOps(&ovnnb.LogicalSwitchPort{}, "lsp-add", ops...)
}

func (c *Controller) updatePortGroupPorts(name string, operation ovsdb.Mutator, portNames ...string) error {
	if c.OVNNbTables == nil {
		switch operation {
		case ovsdb.MutateOperationInsert:
			return c.OVNNbClient.PortGroupAddPorts(name, portNames...)
		case ovsdb.MutateOperationDelete:
			return c.OVNNbClient.PortGroupRemovePorts(name, portNames...)
		default:
			return fmt.Errorf("unsupported port group mutation %q", operation)
		}
	}
	if len(portNames) == 0 {
		return nil
	}
	pg, err := c.getPortGroup(name, false)
	if err != nil {
		return err
	}
	uuidSet := make(set.Set[string], len(portNames))
	for _, portName := range portNames {
		lsp, err := c.getLogicalSwitchPort(portName, true)
		if err != nil {
			return err
		}
		if lsp != nil {
			uuidSet[lsp.UUID] = struct{}{}
		}
	}
	uuids := slices.Collect(maps.Keys(uuidSet))
	slices.Sort(uuids)
	if len(uuids) == 0 {
		return nil
	}
	return c.mutateRow(pg, "pg-ports-update", model.Mutation{Field: &pg.Ports, Value: uuids, Mutator: operation})
}

// setPortGroupPorts reconciles the complete PortGroup membership set. LSP
// names are resolved to UUIDs because the OVSDB column stores references.
func (c *Controller) setPortGroupPorts(name string, portNames []string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.PortGroupSetPorts(name, portNames)
	}
	pg, err := c.getPortGroup(name, false)
	if err != nil {
		return err
	}
	expected := make(set.Set[string], len(portNames))
	for _, portName := range portNames {
		lsp, err := c.getLogicalSwitchPort(portName, true)
		if err != nil {
			return err
		}
		if lsp != nil {
			expected[lsp.UUID] = struct{}{}
		}
	}
	return c.mutateRow(pg, "pg-ports-update", portGroupPortsMutations(pg, expected)...)
}

// portGroupPortsMutations returns the mutations that make the ports of a port
// group the expected set of LSP UUIDs, or nothing if they already are.
func portGroupPortsMutations(pg *ovnnb.PortGroup, expected set.Set[string]) []model.Mutation {
	actual := make(set.Set[string], len(pg.Ports))
	for _, uuid := range pg.Ports {
		actual[uuid] = struct{}{}
	}
	toAdd := make([]string, 0, len(expected))
	for uuid := range expected {
		if _, ok := actual[uuid]; !ok {
			toAdd = append(toAdd, uuid)
		}
	}
	toDelete := make([]string, 0, len(actual))
	for uuid := range actual {
		if _, ok := expected[uuid]; !ok {
			toDelete = append(toDelete, uuid)
		}
	}
	if len(toAdd) == 0 && len(toDelete) == 0 {
		return nil
	}
	slices.Sort(toAdd)
	slices.Sort(toDelete)
	mutations := make([]model.Mutation, 0, 2)
	if len(toAdd) != 0 {
		mutations = append(mutations, model.Mutation{
			Field: &pg.Ports, Value: toAdd, Mutator: ovsdb.MutateOperationInsert,
		})
	}
	if len(toDelete) != 0 {
		mutations = append(mutations, model.Mutation{
			Field: &pg.Ports, Value: toDelete, Mutator: ovsdb.MutateOperationDelete,
		})
	}
	return mutations
}

func (c *Controller) updateLogicalSwitchPortWith(name string, legacy func() error, update func(*ovnnb.LogicalSwitchPort) ([]any, error)) error {
	return c.updateLogicalSwitchPort(name, false, legacy, update)
}

func (c *Controller) updateLogicalSwitchPort(name string, ignoreNotFound bool, legacy func() error, update func(*ovnnb.LogicalSwitchPort) ([]any, error)) error {
	if c.OVNNbTables == nil {
		return legacy()
	}
	lsp, err := c.getLogicalSwitchPort(name, ignoreNotFound)
	if err != nil || lsp == nil {
		return err
	}
	fields, err := update(lsp)
	if err != nil {
		return err
	}
	return c.updateRow(lsp, "lsp-update", fields...)
}

func (c *Controller) updateLogicalSwitchPortOptionsWith(name string, legacy func() error, update func(map[string]string) map[string]string) error {
	return c.updateLogicalSwitchPortWith(name, legacy, func(lsp *ovnnb.LogicalSwitchPort) ([]any, error) {
		options := update(maps.Clone(lsp.Options))
		if maps.Equal(options, lsp.Options) {
			return nil, nil
		}
		lsp.Options = options
		return []any{&lsp.Options}, nil
	})
}

func (c *Controller) setVirtualLogicalSwitchPortVirtualParents(name, parents string) error {
	return c.updateLogicalSwitchPortOptionsWith(name, func() error {
		return c.OVNNbClient.SetVirtualLogicalSwitchPortVirtualParents(name, parents)
	}, func(options map[string]string) map[string]string {
		if parents == "" {
			delete(options, "virtual-parents")
			return options
		}
		if options == nil {
			options = make(map[string]string, 1)
		}
		options["virtual-parents"] = parents
		return options
	})
}

func (c *Controller) enableLogicalSwitchPortLayer2Forward(name string) error {
	return c.updateLogicalSwitchPortWith(name, func() error {
		return c.OVNNbClient.EnablePortLayer2forward(name)
	}, func(lsp *ovnnb.LogicalSwitchPort) ([]any, error) {
		if slices.Contains(lsp.Addresses, "unknown") {
			return nil, nil
		}
		lsp.Addresses = append(lsp.Addresses, "unknown")
		return []any{&lsp.Addresses}, nil
	})
}

func (c *Controller) setLogicalSwitchPortActivationStrategy(name, chassis string) error {
	requestedChassis := fmt.Sprintf("%s,%s", chassis, chassis)
	return c.updateLogicalSwitchPortOptionsWith(name, func() error {
		return c.OVNNbClient.SetLogicalSwitchPortActivationStrategy(name, chassis)
	}, func(options map[string]string) map[string]string {
		if options == nil {
			options = make(map[string]string, 2)
		}
		delete(options, "requested-chassis")
		delete(options, "activation-strategy")
		options["requested-chassis"] = requestedChassis
		options["activation-strategy"] = "rarp"
		return options
	})
}

func (c *Controller) setLogicalSwitchPortMigrateOptions(name, source, target string) error {
	if source == "" || target == "" {
		return fmt.Errorf("src and target node can not be empty on migrator port %s", name)
	}
	if source == target {
		return fmt.Errorf("src and target node can not be the same on migrator port %s", name)
	}
	requestedChassis := fmt.Sprintf("%s,%s", source, target)
	return c.updateLogicalSwitchPortOptionsWith(name, func() error {
		return c.OVNNbClient.SetLogicalSwitchPortMigrateOptions(name, source, target)
	}, func(options map[string]string) map[string]string {
		if options != nil && options["requested-chassis"] == requestedChassis {
			return options
		}
		if options == nil {
			options = make(map[string]string, 2)
		}
		options["requested-chassis"] = requestedChassis
		options["activation-strategy"] = "rarp"
		return options
	})
}

func (c *Controller) resetLogicalSwitchPortMigrateOptions(name, source, target string, migratedFail bool) error {
	return c.updateLogicalSwitchPortOptionsWith(name, func() error {
		return c.OVNNbClient.ResetLogicalSwitchPortMigrateOptions(name, source, target, migratedFail)
	}, func(options map[string]string) map[string]string {
		if options == nil {
			return options
		}
		if options["requested-chassis"] != fmt.Sprintf("%s,%s", source, target) {
			return options
		}
		if migratedFail {
			options["requested-chassis"] = source
		} else {
			options["requested-chassis"] = target
		}
		delete(options, "activation-strategy")
		return options
	})
}

func (c *Controller) cleanLogicalSwitchPortMigrateOptions(name string) error {
	return c.updateLogicalSwitchPort(name, true, func() error {
		return c.OVNNbClient.CleanLogicalSwitchPortMigrateOptions(name)
	}, func(lsp *ovnnb.LogicalSwitchPort) ([]any, error) {
		if lsp.Options == nil {
			return nil, nil
		}
		if _, ok := lsp.Options["requested-chassis"]; !ok {
			return nil, nil
		}
		options := maps.Clone(lsp.Options)
		delete(options, "requested-chassis")
		delete(options, "activation-strategy")
		lsp.Options = options
		return []any{&lsp.Options}, nil
	})
}

func (c *Controller) setLogicalSwitchPortSecurity(enabled bool, name, mac, ips, vips string) error {
	return c.updateLogicalSwitchPortWith(name, func() error {
		return c.OVNNbClient.SetLogicalSwitchPortSecurity(enabled, name, mac, ips, vips)
	}, func(lsp *ovnnb.LogicalSwitchPort) ([]any, error) {
		lsp.PortSecurity = nil
		if enabled {
			ipList := strings.Split(ips, ",")
			vipList := strings.Split(vips, ",")
			addresses := make([]string, 0, len(ipList)+len(vipList)+1)
			addresses = append(addresses, mac)
			addresses = append(addresses, ipList...)
			if vips != "" {
				addresses = append(addresses, vipList...)
			}
			lsp.PortSecurity = []string{strings.TrimSpace(strings.Join(addresses, " "))}
		}

		externalIDs := maps.Clone(lsp.ExternalIDs)
		if externalIDs == nil {
			externalIDs = make(map[string]string)
		}
		if vips != "" {
			externalIDs["vips"] = vips
			externalIDs["attach-vips"] = "true"
		} else {
			delete(externalIDs, "vips")
			delete(externalIDs, "attach-vips")
		}
		lsp.ExternalIDs = externalIDs
		return []any{&lsp.PortSecurity, &lsp.ExternalIDs}, nil
	})
}

func (c *Controller) deleteBFD(uuid string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteBFD(uuid)
	}
	return table.Delete(context.Background(), c.OVNNbTables, &ovnnb.BFD{}, "bfd-del", &ovnnb.BFD{UUID: uuid})
}

func (c *Controller) createBFD(logicalPort, destination string, minRx, minTx, detectMult int, externalIDs map[string]string) (*ovnnb.BFD, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateBFD(logicalPort, destination, minRx, minTx, detectMult, externalIDs)
	}
	rows, err := c.listFiltered(&ovnnb.BFD{},
		func() ([]ovnnb.BFD, error) { return nil, errors.New("OVN NB table provider is nil") },
		func(row *ovnnb.BFD) bool { return row.LogicalPort == logicalPort && row.DstIP == destination })
	if err != nil {
		return nil, fmt.Errorf("failed to list BFD with logical_port=%s and dst_ip=%s: %w", logicalPort, destination, err)
	}
	if len(rows) != 0 {
		return &rows[0], nil
	}
	row := &ovnnb.BFD{
		LogicalPort: logicalPort,
		DstIP:       destination,
		MinRx:       new(minRx),
		MinTx:       new(minTx),
		DetectMult:  new(detectMult),
		ExternalIDs: externalIDs,
	}
	if err := c.createRow("bfd-add", row); err != nil {
		return nil, fmt.Errorf("failed to create BFD with logical_port=%s and dst_ip=%s: %w", logicalPort, destination, err)
	}
	created, err := c.listFiltered(&ovnnb.BFD{},
		func() ([]ovnnb.BFD, error) { return nil, errors.New("OVN NB table provider is nil") },
		func(candidate *ovnnb.BFD) bool {
			return candidate.LogicalPort == logicalPort && candidate.DstIP == destination
		})
	if err != nil {
		return nil, fmt.Errorf("failed to list BFD after creation: %w", err)
	}
	if len(created) == 0 {
		return nil, fmt.Errorf("BFD with logical_port=%s and dst_ip=%s not found after creation: %w", logicalPort, destination, table.ErrNotFound)
	}
	return &created[0], nil
}

func (c *Controller) deleteLogicalGatewaySwitch(lsName, lrName string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteLogicalGatewaySwitch(lsName, lrName)
	}
	var operations []ovsdb.Operation
	if ls, err := c.getLogicalSwitch(lsName, true); err != nil {
		return err
	} else if ls != nil {
		ops, opErr := c.OVNNbTables.Table(&ovnnb.LogicalSwitch{}).DeleteOps(ls)
		if opErr != nil {
			return opErr
		}
		operations = append(operations, ops...)
	}
	lrpName := fmt.Sprintf("%s-%s", lrName, lsName)
	if lrp, err := c.getLogicalRouterPort(lrpName, true); err != nil {
		return err
	} else if lrp != nil {
		ops, opErr := c.logicalRouterPortDeleteOps(lrp)
		if opErr != nil {
			return opErr
		}
		operations = append(operations, ops...)
	}
	if len(operations) == 0 {
		return nil
	}
	return c.OVNNbTables.Table(&ovnnb.LogicalSwitch{}).Transact(
		context.Background(), "gw-ls-del", operations...,
	)
}

func (c *Controller) updateLogicalRouterPolicy(policy *ovnnb.LogicalRouterPolicy, fields ...any) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.UpdateLogicalRouterPolicy(policy, fields...)
	}
	return c.updateRow(policy, "lr-policy-update", fields...)
}

func equalStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	seen := make(set.Set[string], len(left))
	for _, value := range left {
		seen[value] = struct{}{}
	}
	for _, value := range right {
		if _, ok := seen[value]; !ok {
			return false
		}
	}
	return true
}

func logicalRouterPolicyMatches(existing, desired *ovnnb.LogicalRouterPolicy) bool {
	if existing.Priority != desired.Priority || existing.Match != desired.Match || existing.Action != desired.Action {
		return false
	}
	return existing.Action != ovnnb.LogicalRouterPolicyActionReroute || equalStringSet(existing.Nexthops, desired.Nexthops)
}

// addLogicalRouterPolicy reconciles one policy and its parent router reference.
func (c *Controller) addLogicalRouterPolicy(lrName string, priority int, match, action string, nextHops, bfdSessions []string, externalIDs map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.AddLogicalRouterPolicy(lrName, priority, match, action, nextHops, bfdSessions, externalIDs)
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	existing, err := c.listLogicalRouterPoliciesWithFilter(lrName, func(row *ovnnb.LogicalRouterPolicy) bool {
		return row.Priority == priority && row.Match == match
	})
	if err != nil {
		return err
	}
	desired := &ovnnb.LogicalRouterPolicy{
		Priority:    priority,
		Match:       match,
		Action:      action,
		Nexthops:    nextHops,
		BFDSessions: bfdSessions,
		ExternalIDs: maps.Clone(externalIDs),
	}
	var found *ovnnb.LogicalRouterPolicy
	deleteUUIDs := make([]string, 0, len(existing))
	for _, row := range existing {
		if found == nil && logicalRouterPolicyMatches(row, desired) {
			found = row
			continue
		}
		deleteUUIDs = append(deleteUUIDs, row.UUID)
	}
	mutations := make([]model.Mutation, 0, 2)
	if len(deleteUUIDs) != 0 {
		mutations = append(mutations, model.Mutation{
			Field: &lr.Policies, Value: slices.Clip(deleteUUIDs), Mutator: ovsdb.MutateOperationDelete,
		})
	}
	var operations []ovsdb.Operation
	if found == nil {
		desired.UUID = ovsclient.NamedUUID()
		createOps, createErr := c.createOps(desired)
		if createErr != nil {
			return createErr
		}
		operations = append(operations, createOps...)
		mutations = append(mutations, model.Mutation{
			Field: &lr.Policies, Value: []string{desired.UUID}, Mutator: ovsdb.MutateOperationInsert,
		})
	} else if !maps.Equal(found.ExternalIDs, externalIDs) {
		updated := *found
		updated.ExternalIDs = maps.Clone(externalIDs)
		updateOps, updateErr := c.OVNNbTables.Table(&ovnnb.LogicalRouterPolicy{}).UpdateOps(found, &updated, &updated.ExternalIDs)
		if updateErr != nil {
			return updateErr
		}
		operations = append(operations, ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: ovnnb.LogicalRouterPolicyTable, Timeout: new(0),
			Where:   []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: found.UUID}}},
			Columns: []string{"_uuid"}, Until: string(ovsdb.WaitConditionEqual),
			Rows: []ovsdb.Row{{"_uuid": ovsdb.UUID{GoUUID: found.UUID}}},
		})
		operations = append(operations, updateOps...)
	}
	if len(mutations) != 0 {
		parentOps, parentErr := c.OVNNbTables.Table(&ovnnb.LogicalRouter{}).MutateOps(lr, mutations...)
		if parentErr != nil {
			return parentErr
		}
		operations = append(operations, parentOps...)
	}
	if err := c.transactOps(&ovnnb.LogicalRouterPolicy{}, "lr-policy-reconcile", operations...); err != nil {
		if _, timedOut := errors.AsType[*ovsdb.TimedOut](err); !timedOut || found == nil {
			return err
		}
		// The observed policy disappeared before its metadata could be updated.
		desired.UUID = ovsclient.NamedUUID()
		createOps, createErr := c.createAndAttach(desired, lr, &lr.Policies, desired.UUID)
		if createErr != nil {
			return createErr
		}
		if len(deleteUUIDs) != 0 {
			deleteOps, deleteErr := c.mutateUUIDField(&ovnnb.LogicalRouter{}, lr, &lr.Policies, deleteUUIDs, ovsdb.MutateOperationDelete)
			if deleteErr != nil {
				return deleteErr
			}
			createOps = append(createOps, deleteOps...)
		}
		return c.transactOps(&ovnnb.LogicalRouterPolicy{}, "lr-policy-recreate", createOps...)
	}
	return nil
}

func (c *Controller) batchDeleteLogicalRouterPolicies(lrName string, policies []*ovnnb.LogicalRouterPolicy) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.BatchDeleteLogicalRouterPolicy(lrName, policies)
	}
	if len(policies) == 0 {
		return nil
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	wanted := make(set.Set[string], len(policies))
	for _, policy := range policies {
		if policy != nil {
			wanted[fmt.Sprintf("%d\x00%s", policy.Priority, policy.Match)] = struct{}{}
		}
	}
	rows, err := c.listLogicalRouterPoliciesWithFilter(lrName, func(row *ovnnb.LogicalRouterPolicy) bool {
		_, ok := wanted[fmt.Sprintf("%d\x00%s", row.Priority, row.Match)]
		return ok
	})
	if err != nil {
		return err
	}
	uuids := make([]string, 0, len(rows))
	for _, row := range rows {
		uuids = append(uuids, row.UUID)
	}
	return c.mutateRouterField(lr, &lr.Policies, slices.Clip(uuids), ovsdb.MutateOperationDelete, "lr-policies-del")
}

func (c *Controller) deleteLogicalRouterPolicyIfUnchanged(lrName string, observed *ovnnb.LogicalRouterPolicy) (bool, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteLogicalRouterPolicyIfUnchanged(lrName, observed)
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return false, err
	}
	externalIDs, err := ovsdb.NewOvsMap(observed.ExternalIDs)
	if err != nil {
		klog.Error(err)
		return false, fmt.Errorf("convert external ids of policy %s: %w", observed.UUID, err)
	}
	timeout := 0
	wait := ovsdb.Operation{
		Op:      ovsdb.OperationWait,
		Table:   ovnnb.LogicalRouterPolicyTable,
		Timeout: &timeout,
		Where:   []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: observed.UUID}}},
		Columns: []string{"external_ids"},
		Until:   string(ovsdb.WaitConditionEqual),
		Rows:    []ovsdb.Row{{"external_ids": externalIDs}},
	}

	ops, err := c.mutateUUIDField(&ovnnb.LogicalRouter{}, lr, &lr.Policies, []string{observed.UUID}, ovsdb.MutateOperationDelete)
	if err != nil {
		klog.Error(err)
		return false, fmt.Errorf("generate operations for removing policy '%s' from logical router %s: %w", observed.UUID, lrName, err)
	}
	ops = append([]ovsdb.Operation{wait}, ops...)

	if err := c.transactOps(&ovnnb.LogicalRouterPolicy{}, "lr-policy-delete-if-unchanged", ops...); err != nil {
		if _, ok := errors.AsType[*ovsdb.TimedOut](err); ok {
			klog.Infof("logical router policy %s changed since it was listed, skip deleting it", observed.UUID)
			return false, nil
		}
		return false, fmt.Errorf("delete logical router policy %s from logical router %s: %w", observed.UUID, lrName, err)
	}
	return true, nil
}

func (c *Controller) deleteLogicalRouterPolicyByUUID(lrName, uuid string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteLogicalRouterPolicyByUUID(lrName, uuid)
	}
	if uuid == "" {
		return nil
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	if !slices.Contains(lr.Policies, uuid) {
		return nil
	}
	return c.mutateRouterField(lr, &lr.Policies, []string{uuid}, ovsdb.MutateOperationDelete, "lr-policy-del")
}

func (c *Controller) deleteLogicalRouterPolicies(lrName string, priority int, externalIDs map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteLogicalRouterPolicies(lrName, priority, externalIDs)
	}
	policies, err := c.listLogicalRouterPolicies(lrName, priority, externalIDs, false)
	if err != nil {
		return err
	}
	if len(policies) == 0 {
		return nil
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	return c.mutateRouterField(lr, &lr.Policies, pointerUUIDs(policies, func(policy *ovnnb.LogicalRouterPolicy) string { return policy.UUID }), ovsdb.MutateOperationDelete, "lr-policies-del")
}

func (c *Controller) deleteNats(lrName, natType, logicalIP string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteNats(lrName, natType, logicalIP)
	}
	nats, err := c.listNATs(lrName, natType, logicalIP, nil)
	if err != nil {
		return err
	}
	if len(nats) == 0 {
		return nil
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	uuids := make([]string, 0, len(nats))
	for _, nat := range nats {
		uuids = append(uuids, nat.UUID)
	}
	ops, err := c.mutateUUIDField(&ovnnb.LogicalRouter{}, lr, &lr.Nat, uuids, ovsdb.MutateOperationDelete)
	if err != nil {
		return err
	}
	return c.transactOps(&ovnnb.LogicalRouter{}, "nats-del", ops...)
}

func (c *Controller) deleteNat(lrName, natType, externalIP, logicalIP string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.DeleteNat(lrName, natType, externalIP, logicalIP)
	}
	nats, err := c.listNATs(lrName, natType, logicalIP, nil)
	if err != nil {
		return err
	}
	matched := make([]*ovnnb.NAT, 0, len(nats))
	for _, nat := range nats {
		if nat.ExternalIP == externalIP {
			matched = append(matched, nat)
		}
	}
	if len(matched) == 0 {
		return nil
	}
	if len(matched) > 1 {
		return fmt.Errorf("more than one nat type %s external ip %s logical ip %s in logical router %s", natType, externalIP, logicalIP, lrName)
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	ops, err := c.mutateUUIDField(&ovnnb.LogicalRouter{}, lr, &lr.Nat, []string{matched[0].UUID}, ovsdb.MutateOperationDelete)
	if err != nil {
		return err
	}
	return c.transactOps(&ovnnb.LogicalRouter{}, "lr-nat-del", ops...)
}

// addNat creates a NAT row and adds it to the owning logical router. The
// dnat_and_snat path deliberately replaces an existing EIP rule to preserve
// the swap behavior of the legacy client.
func (c *Controller) addNat(lrName, natType, externalIP, logicalIP, logicalMac, port string, options map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.AddNat(lrName, natType, externalIP, logicalIP, logicalMac, port, options)
	}
	if lrName == "" {
		return errors.New("the logical router name is required")
	}
	if natType != ovnnb.NATTypeSNAT && natType != ovnnb.NATTypeDNATAndSNAT {
		return errors.New("nat type must be one of [ snat, dnat_and_snat ]")
	}
	if natType == ovnnb.NATTypeSNAT && (externalIP == "" || logicalIP == "") {
		return fmt.Errorf("external ip and logical ip are required when nat type is %s", natType)
	}
	if natType == ovnnb.NATTypeDNATAndSNAT && externalIP == "" {
		return fmt.Errorf("external ip is required when nat type is %s", natType)
	}
	if natType == ovnnb.NATTypeDNATAndSNAT {
		if err := c.deleteNat(lrName, natType, externalIP, ""); err != nil {
			return err
		}
	} else {
		exists, err := c.natExists(lrName, natType, externalIP, logicalIP)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return err
	}
	row := &ovnnb.NAT{
		UUID:       ovsclient.NamedUUID(),
		Type:       natType,
		ExternalIP: externalIP,
		LogicalIP:  logicalIP,
		Options:    maps.Clone(options),
	}
	if logicalMac != "" {
		row.ExternalMAC = new(logicalMac)
	}
	if port != "" {
		row.LogicalPort = new(port)
	}
	ops, err := c.createAndAttach(row, lr, &lr.Nat, row.UUID)
	if err != nil {
		return fmt.Errorf("generate operations for creating nat: %w", err)
	}
	return c.transactOps(&ovnnb.NAT{}, "lr-nats-add", ops...)
}

func (c *Controller) ensureSnat(lrName, externalIP, logicalIP string) error {
	if c.OVNNbTables == nil {
		if c.OVNNbClient == nil {
			return errors.New("OVN NB table provider is nil")
		}
		return c.OVNNbClient.EnsureSnat(lrName, externalIP, logicalIP)
	}
	if externalIP == "" {
		return errors.New("snat external ip is required")
	}
	if logicalIP == "" {
		return errors.New("snat logical ip is required")
	}
	return c.addNat(lrName, ovnnb.NATTypeSNAT, externalIP, logicalIP, "", "", nil)
}

func (c *Controller) updateDnatAndSnat(lrName, externalIP, logicalIP, lspName, externalMac, gatewayType string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.UpdateDnatAndSnat(lrName, externalIP, logicalIP, lspName, externalMac, gatewayType)
	}
	if externalIP == "" || logicalIP == "" {
		return errors.New("nat external ip and logical ip are required")
	}
	nats, err := c.listNATs(lrName, ovnnb.NATTypeDNATAndSNAT, "", nil)
	if err != nil {
		return err
	}
	var nat *ovnnb.NAT
	for _, candidate := range nats {
		if candidate.ExternalIP == externalIP {
			nat = candidate
			break
		}
	}
	distributed := gatewayType == "distributed"
	if nat != nil {
		if !distributed {
			return nil
		}
		if equalOptionalString(nat.LogicalPort, &lspName) && equalOptionalString(nat.ExternalMAC, &externalMac) {
			return nil
		}
		nat.LogicalPort = new(lspName)
		nat.ExternalMAC = new(externalMac)
		return c.OVNNbTables.Table(&ovnnb.NAT{}).Update(
			context.Background(), "nat-update", nat, nat, &nat.LogicalPort, &nat.ExternalMAC,
		)
	}
	options := map[string]string(nil)
	if distributed {
		options = map[string]string{"stateless": "true"}
	} else {
		externalMac, lspName = "", ""
	}
	return c.addNat(lrName, ovnnb.NATTypeDNATAndSNAT, externalIP, logicalIP, externalMac, lspName, options)
}

// setLoadBalancerOption updates one option on a load balancer without
// replacing options managed by another reconcile path.
func (c *Controller) setLoadBalancerOption(name, key, value string, legacy func() error) error {
	if c.OVNNbTables == nil {
		return legacy()
	}
	lb, err := c.getLoadBalancer(name, false)
	if err != nil {
		return err
	}
	if lb.Options != nil && lb.Options[key] == value {
		return nil
	}
	options := maps.Clone(lb.Options)
	if options == nil {
		options = make(map[string]string, 1)
	}
	options[key] = value
	lb.Options = options
	return c.OVNNbTables.Table(&ovnnb.LoadBalancer{}).Update(
		context.Background(), "lb-update", lb, lb, &lb.Options,
	)
}

func (c *Controller) setLoadBalancerAffinityTimeout(name string, timeout int) error {
	value := strconv.Itoa(timeout)
	return c.setLoadBalancerOption(name, "affinity_timeout", value, func() error {
		return c.OVNNbClient.SetLoadBalancerAffinityTimeout(name, timeout)
	})
}

func (c *Controller) setLoadBalancerPreferLocalBackend(name string, enabled bool) error {
	value := strconv.FormatBool(enabled)
	return c.setLoadBalancerOption(name, "prefer_local_backend", value, func() error {
		return c.OVNNbClient.SetLoadBalancerPreferLocalBackend(name, enabled)
	})
}

func (c *Controller) setLoadBalancerCtFlush(name string, enabled bool) error {
	value := strconv.FormatBool(enabled)
	return c.setLoadBalancerOption(name, "ct_flush", value, func() error {
		return c.OVNNbClient.SetLoadBalancerCtFlush(name, enabled)
	})
}

func (c *Controller) getLogicalSwitch(name string, ignoreNotFound bool) (*ovnnb.LogicalSwitch, error) {
	return c.getNamed(name, "logical switch", ignoreNotFound, &ovnnb.LogicalSwitch{},
		func() (*ovnnb.LogicalSwitch, error) {
			rows, err := c.OVNNbClient.ListLogicalSwitch(false, func(row *ovnnb.LogicalSwitch) bool { return row.Name == name })
			if err != nil {
				return nil, err
			}
			return table.UniqueByName(rows, name, "logical switch", ignoreNotFound)
		},
		func(row *ovnnb.LogicalSwitch) string { return row.Name })
}

func (c *Controller) getNBGlobal() (*ovnnb.NBGlobal, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.GetNbGlobal()
	}
	rows, err := c.listFiltered(&ovnnb.NBGlobal{},
		func() ([]ovnnb.NBGlobal, error) { return nil, errors.New("OVN NB table provider is nil") },
		func(*ovnnb.NBGlobal) bool { return true })
	if err != nil {
		return nil, err
	}
	return table.Unique(rows, false, errors.New("not found NB_Global"), errors.New("more than one NB_Global row"))
}

func (c *Controller) setNBGlobalOption(key, value string, present bool, legacy ...func() error) error {
	if c.OVNNbTables == nil {
		if len(legacy) != 0 && legacy[0] != nil {
			return legacy[0]()
		}
		return errors.New("OVN NB table provider is nil")
	}
	nbGlobal, err := c.getNBGlobal()
	if err != nil {
		return err
	}
	options := maps.Clone(nbGlobal.Options)
	if present {
		if options == nil {
			options = make(map[string]string, 1)
		}
		if options[key] == value {
			return nil
		}
		options[key] = value
	} else {
		if _, ok := options[key]; !ok {
			return nil
		}
		delete(options, key)
	}
	nbGlobal.Options = options
	return c.OVNNbTables.Table(&ovnnb.NBGlobal{}).Update(
		context.Background(), "nb-global-update", nbGlobal, nbGlobal, &nbGlobal.Options,
	)
}

func (c *Controller) setNBGlobalIPSec(enabled bool, legacy ...func() error) error {
	if c.OVNNbTables == nil {
		if len(legacy) != 0 && legacy[0] != nil {
			return legacy[0]()
		}
		return errors.New("OVN NB table provider is nil")
	}
	nbGlobal, err := c.getNBGlobal()
	if err != nil {
		return err
	}
	if nbGlobal.Ipsec == enabled {
		return nil
	}
	nbGlobal.Ipsec = enabled
	return c.OVNNbTables.Table(&ovnnb.NBGlobal{}).Update(
		context.Background(), "nb-global-update", nbGlobal, nbGlobal, &nbGlobal.Ipsec,
	)
}

func (c *Controller) loadBalancerUUIDs(names ...string) ([]string, error) {
	uuids := make([]string, 0, len(names))
	seen := make(set.Set[string], len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		lb, err := c.getLoadBalancer(name, true)
		if err != nil {
			return nil, err
		}
		if lb == nil {
			continue
		}
		if _, ok := seen[lb.UUID]; ok {
			continue
		}
		seen[lb.UUID] = struct{}{}
		uuids = append(uuids, lb.UUID)
	}
	return uuids, nil
}

func (c *Controller) updateLogicalSwitchLoadBalancers(name string, operation ovsdb.Mutator, loadBalancerNames ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(name, operation, loadBalancerNames...)
	}
	if len(loadBalancerNames) == 0 {
		return nil
	}
	ls, err := c.getLogicalSwitch(name, false)
	if err != nil {
		return err
	}
	lbUUIDs, err := c.loadBalancerUUIDs(loadBalancerNames...)
	if err != nil {
		return err
	}
	if len(lbUUIDs) == 0 {
		return nil
	}
	return c.mutateRow(ls, "ls-lb-update", model.Mutation{Field: &ls.LoadBalancer, Value: lbUUIDs, Mutator: operation})
}

func (c *Controller) updateLogicalRouterLoadBalancers(name string, operation ovsdb.Mutator, loadBalancerNames ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LogicalRouterUpdateLoadBalancers(name, operation, loadBalancerNames...)
	}
	if len(loadBalancerNames) == 0 {
		return nil
	}
	lr, err := c.getLogicalRouter(name, false)
	if err != nil {
		return err
	}
	lbUUIDs, err := c.loadBalancerUUIDs(loadBalancerNames...)
	if err != nil {
		return err
	}
	if len(lbUUIDs) == 0 {
		return nil
	}
	return c.mutateRow(lr, "lr-lb-update", model.Mutation{Field: &lr.LoadBalancer, Value: lbUUIDs, Mutator: operation})
}

func (c *Controller) updateLogicalSwitchOtherConfig(name string, operation ovsdb.Mutator, otherConfig map[string]string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LogicalSwitchUpdateOtherConfig(name, operation, otherConfig)
	}
	if len(otherConfig) == 0 {
		return nil
	}
	ls, err := c.getLogicalSwitch(name, false)
	if err != nil {
		return err
	}
	return c.mutateRow(ls, "ls-other-config-update", model.Mutation{Field: &ls.OtherConfig, Value: otherConfig, Mutator: operation})
}

const localExternalVIPKeyPrefix = "kube-ovn.io/local-external-vip/"

func (c *Controller) setLoadBalancerExternalTrafficLocal(name, vip, vipNodeLSP string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.SetLoadBalancerVIPExternalTrafficLocal(name, vip, vipNodeLSP)
	}
	lb, err := c.getLoadBalancer(name, false)
	if err != nil {
		return err
	}
	key := localExternalVIPKeyPrefix + vip
	mutations := make([]model.Mutation, 0, 2)
	if vipNodeLSP != "" {
		if lb.ExternalIDs[key] == vipNodeLSP {
			return nil
		}
		if oldValue, ok := lb.ExternalIDs[key]; ok {
			mutations = append(mutations, model.Mutation{
				Field: &lb.ExternalIDs, Value: map[string]string{key: oldValue}, Mutator: ovsdb.MutateOperationDelete,
			})
		}
		mutations = append(mutations, model.Mutation{
			Field: &lb.ExternalIDs, Value: map[string]string{key: vipNodeLSP}, Mutator: ovsdb.MutateOperationInsert,
		})
	} else {
		oldValue, ok := lb.ExternalIDs[key]
		if !ok {
			return nil
		}
		mutations = append(mutations, model.Mutation{
			Field: &lb.ExternalIDs, Value: map[string]string{key: oldValue}, Mutator: ovsdb.MutateOperationDelete,
		})
	}
	return c.mutateRow(lb, "lb-update-external-vip", mutations...)
}

func (c *Controller) removePortFromPortGroups(name string, portGroupNames ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.RemovePortFromPortGroups(name, portGroupNames...)
	}
	lsp, err := c.getLogicalSwitchPort(name, true)
	if err != nil {
		return err
	}
	if lsp == nil {
		return nil
	}
	portGroups := make([]ovnnb.PortGroup, 0, len(portGroupNames))
	if len(portGroupNames) == 0 {
		portGroups, err = c.listPortGroups(nil)
	} else {
		for _, portGroupName := range portGroupNames {
			pg, getErr := c.getPortGroup(portGroupName, true)
			if getErr != nil {
				return getErr
			}
			if pg != nil {
				portGroups = append(portGroups, *pg)
			}
		}
	}
	if err != nil {
		return err
	}
	var operations []ovsdb.Operation
	table := c.OVNNbTables.Table(&ovnnb.PortGroup{})
	for i := range portGroups {
		pg := &portGroups[i]
		if !slices.Contains(pg.Ports, lsp.UUID) {
			continue
		}
		ops, mutateErr := table.MutateOps(pg, model.Mutation{
			Field: &pg.Ports, Value: []string{lsp.UUID}, Mutator: ovsdb.MutateOperationDelete,
		})
		if mutateErr != nil {
			return mutateErr
		}
		operations = append(operations, ops...)
	}
	if len(operations) == 0 {
		return nil
	}
	return table.Transact(context.Background(), "pg-update", operations...)
}

// setLogicalSwitchPortExternalIDs merges external IDs into the current row so
// independent controller workers do not erase keys owned by each other.
func (c *Controller) setLogicalSwitchPortExternalIDs(name string, externalIDs map[string]string) error {
	return c.updateLogicalSwitchPortWith(name, func() error {
		return c.OVNNbClient.SetLogicalSwitchPortExternalIDs(name, externalIDs)
	}, func(lsp *ovnnb.LogicalSwitchPort) ([]any, error) {
		merged := maps.Clone(lsp.ExternalIDs)
		if merged == nil {
			merged = make(map[string]string, len(externalIDs))
		}
		maps.Copy(merged, externalIDs)
		if maps.Equal(merged, lsp.ExternalIDs) {
			return nil, nil
		}
		lsp.ExternalIDs = merged
		return []any{&lsp.ExternalIDs}, nil
	})
}

func (c *Controller) setLogicalSwitchPortVlanTag(name string, vlanID int) error {
	if vlanID < 0 || vlanID > 4095 {
		return fmt.Errorf("invalid vlan id %d", vlanID)
	}
	return c.updateLogicalSwitchPortWith(name, func() error {
		return c.OVNNbClient.SetLogicalSwitchPortVlanTag(name, vlanID)
	}, func(lsp *ovnnb.LogicalSwitchPort) ([]any, error) {
		if lsp.Tag != nil && *lsp.Tag == vlanID {
			return nil, nil
		}
		var tag *int
		if vlanID != 0 {
			tag = new(vlanID)
		}
		lsp.Tag = tag
		return []any{&lsp.Tag}, nil
	})
}

func (c *Controller) deleteChassisByHost(hostname string) error {
	if c.OVNSbTables == nil {
		return c.OVNSbClient.DeleteChassisByHost(hostname)
	}
	rows, err := c.listOn(c.OVNSbTables, &ovnsb.Chassis{},
		func() ([]ovnsb.Chassis, error) { return nil, errors.New("OVN SB table provider is nil") },
		func(row *ovnsb.Chassis) bool {
			return row.Hostname == hostname || row.ExternalIDs["node"] == hostname
		})
	if err != nil {
		return fmt.Errorf("failed to list Chassis with hostname=%s: %w", hostname, err)
	}
	if len(rows) == 0 {
		return nil
	}
	selectors := make([]model.Model, len(rows))
	for i := range rows {
		selectors[i] = &rows[i]
	}
	return table.Delete(context.Background(), c.OVNSbTables, &ovnsb.Chassis{}, "chassis-del", selectors...)
}

func (c *Controller) updateChassisTag(name, nodeName string) error {
	if c.OVNSbTables == nil {
		return c.OVNSbClient.UpdateChassisTag(name, nodeName)
	}
	chassis, err := c.getChassis(name, true)
	if err != nil {
		return err
	}
	if chassis == nil {
		return fmt.Errorf("fail to get chassis by name=%s", name)
	}
	if chassis.ExternalIDs != nil && chassis.ExternalIDs["node"] == nodeName {
		return nil
	}
	chassis.ExternalIDs = withVendor(chassis.ExternalIDs)
	return c.updateOn(c.OVNSbTables, chassis, "chassis-update", &chassis.ExternalIDs)
}

// createLoadBalancer creates a load balancer when absent. Selection fields
// and protocol are part of the row insert, so later service reconciliation
// can continue using the existing mutation helpers.
func (c *Controller) createLoadBalancer(name, protocol string, selectFields ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.CreateLoadBalancer(name, protocol, selectFields...)
	}
	row := &ovnnb.LoadBalancer{
		Name:        name,
		ExternalIDs: withVendor(nil),
		Protocol:    &protocol,
	}
	if len(selectFields) != 0 {
		row.SelectionFields = selectFields
	}
	return table.CreateIfAbsentByName(context.Background(), c.OVNNbTables, row,
		ovnnb.LoadBalancerTable, name, "lb-add", func(row *ovnnb.LoadBalancer) string { return row.Name })
}

func (c *Controller) deleteLoadBalancerHealthChecks(filter func(*ovnnb.LoadBalancerHealthCheck) bool) error {
	return c.deleteFiltered(&ovnnb.LoadBalancerHealthCheck{}, "lbhc-del",
		func() error { return c.OVNNbClient.DeleteLoadBalancerHealthChecks(filter) },
		func(row *ovnnb.LoadBalancerHealthCheck) bool { return filter == nil || filter(row) })
}

// addLoadBalancerVIP adds or replaces one VIP entry on a load balancer.
func (c *Controller) addLoadBalancerVIP(lbName, vip string, backends ...string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LoadBalancerAddVip(lbName, vip, backends...)
	}
	lb, err := c.getLoadBalancer(lbName, false)
	if err != nil {
		return err
	}
	slices.Sort(backends)
	value := strings.Join(backends, ",")
	if lb.Vips[vip] == value {
		return nil
	}
	mutations := make([]model.Mutation, 0, 2)
	if oldValue, ok := lb.Vips[vip]; ok {
		mutations = append(mutations, model.Mutation{
			Field: &lb.Vips, Value: map[string]string{vip: oldValue}, Mutator: ovsdb.MutateOperationDelete,
		})
	}
	mutations = append(mutations, model.Mutation{
		Field: &lb.Vips, Value: map[string]string{vip: value}, Mutator: ovsdb.MutateOperationInsert,
	})
	return c.mutateRow(lb, "lb-add", mutations...)
}

// deleteLoadBalancerIPPortMapping removes mappings whose backend IP is no
// longer referenced by another VIP on the same load balancer.
func (c *Controller) deleteLoadBalancerIPPortMapping(lbName, vip string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LoadBalancerDeleteIPPortMapping(lbName, vip)
	}
	lb, err := c.getLoadBalancer(lbName, true)
	if err != nil || lb == nil || len(lb.IPPortMappings) == 0 {
		return err
	}
	backends, ok := lb.Vips[vip]
	if !ok {
		return nil
	}
	targets := make(set.Set[string])
	for backend := range strings.SplitSeq(backends, ",") {
		ip, _, splitErr := net.SplitHostPort(backend)
		if splitErr == nil {
			targets[ip] = struct{}{}
		}
	}
	toDelete := make(map[string]string)
	for target := range targets {
		used := false
		for otherVIP, otherBackends := range lb.Vips {
			if otherVIP == vip {
				continue
			}
			for backend := range strings.SplitSeq(otherBackends, ",") {
				ip, _, splitErr := net.SplitHostPort(backend)
				if splitErr == nil && ip == target {
					used = true
					break
				}
			}
			if used {
				break
			}
		}
		if !used {
			for key, value := range lb.IPPortMappings {
				if strings.Trim(key, "[]") == target {
					toDelete[key] = value
				}
			}
		}
	}
	if len(toDelete) == 0 {
		return nil
	}
	return c.mutateRow(lb, "lb-del", model.Mutation{Field: &lb.IPPortMappings, Value: toDelete, Mutator: ovsdb.MutateOperationDelete})
}

// deleteLoadBalancerHealthCheck removes a health-check UUID from its parent.
func (c *Controller) deleteLoadBalancerHealthCheck(lbName, uuid string) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LoadBalancerDeleteHealthCheck(lbName, uuid)
	}
	lb, err := c.getLoadBalancer(lbName, false)
	if err != nil || !slices.Contains(lb.HealthCheck, uuid) {
		return err
	}
	parentOps, err := c.mutateUUIDField(&ovnnb.LoadBalancer{}, lb, &lb.HealthCheck, []string{uuid}, ovsdb.MutateOperationDelete)
	if err != nil {
		return err
	}
	return c.transactOps(&ovnnb.LoadBalancer{}, "lb-hc-del", parentOps...)
}

// deleteLoadBalancerVIP removes the VIP, its metadata, unused backend mappings,
// and optional health check in one NB transaction.
func (c *Controller) deleteLoadBalancerVIP(lbName, vip string, ignoreHealthCheck bool) error {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LoadBalancerDeleteVip(lbName, vip, ignoreHealthCheck)
	}
	lb, err := c.getLoadBalancer(lbName, false)
	if err != nil {
		return fmt.Errorf("get load balancer health check: %w", err)
	}
	checks, err := c.listAttached(lb.HealthCheck, &ovnnb.LoadBalancerHealthCheck{}, func(row *ovnnb.LoadBalancerHealthCheck) bool {
		return row.Vip == vip
	})
	if err != nil {
		return fmt.Errorf("get load balancer health check: %w", err)
	}
	if len(checks) > 1 {
		return fmt.Errorf("get load balancer health check: lb %s has more than one health check with the same vip %s", lbName, vip)
	}
	mutations := ovs.LoadBalancerDeleteVIPMutations(lb, vip)
	var ops []ovsdb.Operation
	if len(mutations) != 0 {
		ops, err = c.OVNNbTables.Table(lb).MutateOps(lb, mutations...)
		if err != nil {
			return fmt.Errorf("generate operations for deleting vip %s from load balancer %s: %w", vip, lbName, err)
		}
	}
	if (!ignoreHealthCheck || len(lb.IPPortMappings) != 0) && len(checks) == 1 {
		healthCheckOps, err := c.mutateUUIDField(lb, lb, &lb.HealthCheck, []string{checks[0].UUID}, ovsdb.MutateOperationDelete)
		if err != nil {
			return err
		}
		deleteOps, err := c.deleteOps(&checks[0])
		if err != nil {
			return err
		}
		ops = append(ops, healthCheckOps...)
		ops = append(ops, deleteOps...)
	}
	if err := c.transactOps(lb, "lb-add", ops...); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to delete vip %s from load balancers %s: %w", vip, lbName, err)
	}
	return nil
}

func matchesExternalIDs(actual, expected map[string]string) bool {
	if len(actual) < len(expected) {
		return false
	}
	for key, value := range expected {
		if value == "" {
			if actual[key] == "" {
				return false
			}
			continue
		}
		if actual[key] != value {
			return false
		}
	}
	return true
}

func (c *Controller) listAddressSets(externalIDs map[string]string) ([]ovnnb.AddressSet, error) {
	return c.listFiltered(&ovnnb.AddressSet{},
		func() ([]ovnnb.AddressSet, error) { return c.OVNNbClient.ListAddressSets(externalIDs) },
		func(row *ovnnb.AddressSet) bool { return matchesExternalIDs(row.ExternalIDs, externalIDs) })
}

func (c *Controller) listPortGroups(externalIDs map[string]string) ([]ovnnb.PortGroup, error) {
	return c.listFiltered(&ovnnb.PortGroup{},
		func() ([]ovnnb.PortGroup, error) { return c.OVNNbClient.ListPortGroups(externalIDs) },
		func(row *ovnnb.PortGroup) bool { return matchesExternalIDs(row.ExternalIDs, externalIDs) })
}

func (c *Controller) getPortGroup(name string, ignoreNotFound bool) (*ovnnb.PortGroup, error) {
	return c.getNamed(name, "port group", ignoreNotFound, &ovnnb.PortGroup{},
		func() (*ovnnb.PortGroup, error) {
			return c.OVNNbClient.GetPortGroup(name, ignoreNotFound)
		},
		func(row *ovnnb.PortGroup) string { return row.Name })
}

func (c *Controller) portGroupExists(name string) (bool, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.PortGroupExists(name)
	}
	row, err := c.getPortGroup(name, true)
	return row != nil, err
}

func (c *Controller) listLogicalSwitchPorts(needVendorFilter bool, externalIDs map[string]string, filter func(*ovnnb.LogicalSwitchPort) bool) ([]ovnnb.LogicalSwitchPort, error) {
	return c.listFiltered(&ovnnb.LogicalSwitchPort{},
		func() ([]ovnnb.LogicalSwitchPort, error) {
			return c.OVNNbClient.ListLogicalSwitchPorts(needVendorFilter, externalIDs, filter)
		},
		func(row *ovnnb.LogicalSwitchPort) bool {
			return matchesVendor(row.ExternalIDs, needVendorFilter) &&
				matchesExternalIDs(row.ExternalIDs, externalIDs) &&
				(filter == nil || filter(row))
		})
}

func (c *Controller) getLogicalSwitchPort(name string, ignoreNotFound bool) (*ovnnb.LogicalSwitchPort, error) {
	return c.getNamed(name, "logical switch port", ignoreNotFound, &ovnnb.LogicalSwitchPort{},
		func() (*ovnnb.LogicalSwitchPort, error) {
			return c.OVNNbClient.GetLogicalSwitchPort(name, ignoreNotFound)
		},
		func(row *ovnnb.LogicalSwitchPort) string { return row.Name })
}

func (c *Controller) logicalSwitchPortExists(name string) (bool, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LogicalSwitchPortExists(name)
	}
	row, err := c.getLogicalSwitchPort(name, true)
	return row != nil, err
}

func (c *Controller) listNormalLogicalSwitchPorts(needVendorFilter bool, externalIDs map[string]string) ([]ovnnb.LogicalSwitchPort, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.ListNormalLogicalSwitchPorts(needVendorFilter, externalIDs)
	}
	return c.listLogicalSwitchPorts(needVendorFilter, externalIDs, func(row *ovnnb.LogicalSwitchPort) bool {
		return row.Type == ""
	})
}

func (c *Controller) listLogicalRouters(needVendorFilter bool, filter func(*ovnnb.LogicalRouter) bool) ([]ovnnb.LogicalRouter, error) {
	return c.listFiltered(&ovnnb.LogicalRouter{},
		func() ([]ovnnb.LogicalRouter, error) {
			return c.OVNNbClient.ListLogicalRouter(needVendorFilter, filter)
		},
		func(row *ovnnb.LogicalRouter) bool {
			return matchesVendor(row.ExternalIDs, needVendorFilter) && (filter == nil || filter(row))
		})
}

func (c *Controller) listLogicalSwitches(needVendorFilter bool, filter func(*ovnnb.LogicalSwitch) bool) ([]ovnnb.LogicalSwitch, error) {
	return c.listFiltered(&ovnnb.LogicalSwitch{},
		func() ([]ovnnb.LogicalSwitch, error) {
			return c.OVNNbClient.ListLogicalSwitch(needVendorFilter, filter)
		},
		func(row *ovnnb.LogicalSwitch) bool {
			return matchesVendor(row.ExternalIDs, needVendorFilter) && (filter == nil || filter(row))
		})
}

func (c *Controller) listLogicalSwitchNames(needVendorFilter bool, filter func(*ovnnb.LogicalSwitch) bool) ([]string, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.ListLogicalSwitchNames(needVendorFilter, filter)
	}
	rows, err := c.listLogicalSwitches(needVendorFilter, filter)
	if err != nil {
		return nil, err
	}
	return rowNames(rows, func(row *ovnnb.LogicalSwitch) string { return row.Name }), nil
}

func (c *Controller) getLogicalRouter(name string, ignoreNotFound bool) (*ovnnb.LogicalRouter, error) {
	return c.getNamed(name, "logical router", ignoreNotFound, &ovnnb.LogicalRouter{},
		func() (*ovnnb.LogicalRouter, error) {
			return c.OVNNbClient.GetLogicalRouter(name, ignoreNotFound)
		},
		func(row *ovnnb.LogicalRouter) string { return row.Name })
}

func (c *Controller) getLogicalRouterPort(name string, ignoreNotFound bool) (*ovnnb.LogicalRouterPort, error) {
	return c.getNamed(name, "logical router port", ignoreNotFound, &ovnnb.LogicalRouterPort{},
		func() (*ovnnb.LogicalRouterPort, error) {
			return c.OVNNbClient.GetLogicalRouterPort(name, ignoreNotFound)
		},
		func(row *ovnnb.LogicalRouterPort) string { return row.Name })
}

func (c *Controller) getLogicalRouterPortByUUID(uuid string) (*ovnnb.LogicalRouterPort, error) {
	return c.getIndexed(&ovnnb.LogicalRouterPort{UUID: uuid}, func() (*ovnnb.LogicalRouterPort, error) {
		return c.OVNNbClient.GetLogicalRouterPortByUUID(uuid)
	})
}

func (c *Controller) listLogicalRouterPolicies(lrName string, priority int, externalIDs map[string]string, ignoreExtIDEmptyValue bool) ([]*ovnnb.LogicalRouterPolicy, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.ListLogicalRouterPolicies(lrName, priority, externalIDs, ignoreExtIDEmptyValue)
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return nil, err
	}
	rows, err := c.listAttached(lr.Policies, &ovnnb.LogicalRouterPolicy{}, func(row *ovnnb.LogicalRouterPolicy) bool {
		if priority >= 0 && row.Priority != priority {
			return false
		}
		return matchesExternalIDsWithEmptyValue(row.ExternalIDs, externalIDs, ignoreExtIDEmptyValue)
	})
	if err != nil {
		return nil, err
	}
	return rowPointers(rows), nil
}

func (c *Controller) getLogicalRouterPolicy(lrName string, priority int, match string, ignoreNotFound bool) ([]*ovnnb.LogicalRouterPolicy, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.GetLogicalRouterPolicy(lrName, priority, match, ignoreNotFound)
	}
	rows, err := c.listLogicalRouterPolicies(lrName, priority, nil, false)
	if err != nil {
		return nil, fmt.Errorf("get policy priority %d match %s in logical router %s: %w", priority, match, lrName, err)
	}
	filtered := rows[:0]
	for _, row := range rows {
		if row.Match == match {
			filtered = append(filtered, row)
		}
	}
	if len(filtered) == 0 && !ignoreNotFound {
		return nil, fmt.Errorf("not found policy priority %d match %s in logical router %s", priority, match, lrName)
	}
	return filtered, nil
}

func (c *Controller) getLogicalRouterPoliciesByExtID(lrName, key, value string) ([]*ovnnb.LogicalRouterPolicy, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.GetLogicalRouterPoliciesByExtID(lrName, key, value)
	}
	return c.listLogicalRouterPoliciesWithFilter(lrName, func(row *ovnnb.LogicalRouterPolicy) bool {
		actual, ok := row.ExternalIDs[key]
		return ok && actual == value
	})
}

func (c *Controller) listLogicalRouterPoliciesWithFilter(lrName string, filter func(*ovnnb.LogicalRouterPolicy) bool) ([]*ovnnb.LogicalRouterPolicy, error) {
	if c.OVNNbTables == nil {
		rows, err := c.OVNNbClient.ListLogicalRouterPolicies(lrName, -1, nil, false)
		if err != nil {
			return nil, err
		}
		filtered := make([]*ovnnb.LogicalRouterPolicy, 0, len(rows))
		for i := range rows {
			if filter == nil || filter(rows[i]) {
				filtered = append(filtered, rows[i])
			}
		}
		return filtered, nil
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return nil, err
	}
	rows, err := c.listAttached(lr.Policies, &ovnnb.LogicalRouterPolicy{}, filter)
	if err != nil {
		return nil, err
	}
	return rowPointers(rows), nil
}

func (c *Controller) listLogicalRouterStaticRoutes(lrName string, routeTable, policy *string, ipPrefix string, externalIDs map[string]string) ([]*ovnnb.LogicalRouterStaticRoute, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.ListLogicalRouterStaticRoutes(lrName, routeTable, policy, ipPrefix, externalIDs)
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return nil, err
	}
	rows, err := c.listAttached(lr.StaticRoutes, &ovnnb.LogicalRouterStaticRoute{}, func(row *ovnnb.LogicalRouterStaticRoute) bool {
		if !matchesExternalIDsWithEmptyValue(row.ExternalIDs, externalIDs, true) {
			return false
		}
		if routeTable != nil && row.RouteTable != *routeTable {
			return false
		}
		if policy != nil {
			if row.Policy != nil {
				if *row.Policy != *policy {
					return false
				}
			} else if *policy != ovnnb.LogicalRouterStaticRoutePolicyDstIP {
				return false
			}
		}
		return ipPrefix == "" || row.IPPrefix == ipPrefix
	})
	if err != nil {
		return nil, err
	}
	return rowPointers(rows), nil
}

func (c *Controller) getLoadBalancer(name string, ignoreNotFound bool) (*ovnnb.LoadBalancer, error) {
	return c.getNamed(name, "load balancer", ignoreNotFound, &ovnnb.LoadBalancer{},
		func() (*ovnnb.LoadBalancer, error) {
			return c.OVNNbClient.GetLoadBalancer(name, ignoreNotFound)
		},
		func(row *ovnnb.LoadBalancer) string { return row.Name })
}

func (c *Controller) listLoadBalancers(filter func(*ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
	return c.listFiltered(&ovnnb.LoadBalancer{},
		func() ([]ovnnb.LoadBalancer, error) { return c.OVNNbClient.ListLoadBalancers(filter) },
		func(row *ovnnb.LoadBalancer) bool { return filter == nil || filter(row) })
}

func (c *Controller) listLoadBalancerHealthChecks(filter func(*ovnnb.LoadBalancerHealthCheck) bool) ([]ovnnb.LoadBalancerHealthCheck, error) {
	return c.listFiltered(&ovnnb.LoadBalancerHealthCheck{},
		func() ([]ovnnb.LoadBalancerHealthCheck, error) {
			return c.OVNNbClient.ListLoadBalancerHealthChecks(filter)
		},
		func(row *ovnnb.LoadBalancerHealthCheck) bool { return filter == nil || filter(row) })
}

func (c *Controller) listNATs(lrName, natType, logicalIP string, externalIDs map[string]string) ([]*ovnnb.NAT, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.ListNats(lrName, natType, logicalIP, externalIDs)
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return nil, err
	}
	rows, err := c.listAttached(lr.Nat, &ovnnb.NAT{}, func(row *ovnnb.NAT) bool {
		if !matchesExternalIDsWithEmptyValue(row.ExternalIDs, externalIDs, true) {
			return false
		}
		if natType != "" && row.Type != natType {
			return false
		}
		return logicalIP == "" || row.LogicalIP == logicalIP
	})
	if err != nil {
		return nil, err
	}
	return rowPointers(rows), nil
}

func (c *Controller) findBFD(externalIDs map[string]string) ([]ovnnb.BFD, error) {
	return c.listFiltered(&ovnnb.BFD{},
		func() ([]ovnnb.BFD, error) { return c.OVNNbClient.FindBFD(externalIDs) },
		func(row *ovnnb.BFD) bool {
			if len(row.ExternalIDs) == 0 && len(externalIDs) != 0 {
				return false
			}
			return matchesExternalIDsExact(row.ExternalIDs, externalIDs)
		})
}

func (c *Controller) natExists(lrName, natType, externalIP, logicalIP string) (bool, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.NatExists(lrName, natType, externalIP, logicalIP)
	}
	if lrName == "" {
		return false, errors.New("the logical router name is required")
	}
	if natType == ovnnb.NATTypeDNAT {
		return false, errors.New("does not support dnat for now")
	}
	if natType != "" && natType != ovnnb.NATTypeSNAT && natType != ovnnb.NATTypeDNATAndSNAT {
		return false, errors.New("nat type must be one of [ snat, dnat_and_snat ]")
	}
	if natType == ovnnb.NATTypeSNAT && logicalIP == "" {
		return false, fmt.Errorf("logical ip is required when nat type is %s", natType)
	}
	if (natType == ovnnb.NATTypeSNAT || natType == ovnnb.NATTypeDNATAndSNAT) && externalIP == "" {
		return false, fmt.Errorf("external ip is required when nat type is %s", natType)
	}
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return false, err
	}
	rows, err := c.listAttached(lr.Nat, &ovnnb.NAT{}, func(row *ovnnb.NAT) bool {
		if natType == "" {
			return row.LogicalIP == logicalIP
		}
		if natType == ovnnb.NATTypeSNAT {
			return row.Type == natType && row.ExternalIP == externalIP && row.LogicalIP == logicalIP
		}
		if natType == ovnnb.NATTypeDNATAndSNAT {
			return row.Type == natType && row.ExternalIP == externalIP && (logicalIP == "" || row.LogicalIP == logicalIP)
		}
		return row.Type == natType && row.ExternalIP == externalIP
	})
	if err != nil {
		return false, err
	}
	if len(rows) > 1 {
		return false, fmt.Errorf("more than one nat 'type %s external ip %s logical ip %s' in logical router %s", natType, externalIP, logicalIP, lrName)
	}
	return len(rows) == 1, nil
}

func (c *Controller) getChassis(name string, ignoreNotFound bool) (*ovnsb.Chassis, error) {
	if c.OVNSbTables == nil {
		return c.OVNSbClient.GetChassis(name, ignoreNotFound)
	}
	if name == "" {
		return nil, errors.New("chassis name is empty")
	}
	row := &ovnsb.Chassis{Name: name}
	if err := c.OVNSbTables.Table(&ovnsb.Chassis{}).Get(context.Background(), row); err != nil {
		if ignoreNotFound && errors.Is(err, table.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get chassis %s: %w", name, err)
	}
	return row, nil
}

func (c *Controller) getChassisByHost(hostname string) (*ovnsb.Chassis, error) {
	if c.OVNSbTables == nil {
		return c.OVNSbClient.GetChassisByHost(hostname)
	}
	if hostname == "" {
		return nil, errors.New("failed to get Chassis with empty hostname")
	}
	rows, err := c.listOn(c.OVNSbTables, &ovnsb.Chassis{},
		func() ([]ovnsb.Chassis, error) { return nil, errors.New("OVN SB table provider is nil") },
		func(row *ovnsb.Chassis) bool { return row.Hostname == hostname })
	if err != nil {
		return nil, fmt.Errorf("failed to list Chassis with hostname=%s: %w", hostname, err)
	}
	return table.Unique(rows, false,
		fmt.Errorf("failed to get Chassis with hostname=%s", hostname),
		ovs.ErrOneNodeMultiChassis)
}

func (c *Controller) listKubeOvnChassises() ([]ovnsb.Chassis, error) {
	return c.listOn(c.OVNSbTables, &ovnsb.Chassis{},
		func() ([]ovnsb.Chassis, error) {
			rows, err := c.OVNSbClient.GetKubeOvnChassises()
			if err != nil || rows == nil {
				return nil, err
			}
			return *rows, nil
		},
		func(row *ovnsb.Chassis) bool {
			return row.ExternalIDs != nil && row.ExternalIDs["vendor"] == util.CniTypeName
		})
}

func matchesExternalIDsWithEmptyValue(actual, expected map[string]string, ignoreEmpty bool) bool {
	if len(actual) < len(expected) {
		return false
	}
	for key, value := range expected {
		if value == "" && ignoreEmpty {
			if actual[key] == "" {
				return false
			}
			continue
		}
		if actual[key] != value {
			return false
		}
	}
	return true
}

func matchesExternalIDsExact(actual, expected map[string]string) bool {
	if len(actual) < len(expected) {
		return false
	}
	for key, value := range expected {
		actualValue, ok := actual[key]
		if !ok || actualValue != value {
			return false
		}
	}
	return true
}

func (c *Controller) logicalSwitchExists(name string) (bool, error) {
	if c.OVNNbTables == nil {
		return c.OVNNbClient.LogicalSwitchExists(name)
	}
	rows, err := table.Filter[ovnnb.LogicalSwitch](
		context.Background(), c.OVNNbTables, &ovnnb.LogicalSwitch{},
		func(row *ovnnb.LogicalSwitch) bool { return row.Name == name },
	)
	if err != nil {
		return false, fmt.Errorf("list logical switch %q: %w", name, err)
	}
	return len(rows) > 0, nil
}

func (c *Controller) createLogicalSwitchWithPatchPortTable(lsName, lrName, networks, gatewayMAC string) error {
	lr, err := c.getLogicalRouter(lrName, false)
	if err != nil {
		return fmt.Errorf("get logical router %s: %w", lrName, err)
	}
	if gatewayMAC == "" {
		gatewayMAC = util.GenerateMac()
	}

	ls := &ovnnb.LogicalSwitch{
		UUID:        ovsclient.NamedUUID(),
		Name:        lsName,
		ExternalIDs: map[string]string{"vendor": util.CniTypeName},
	}
	lspName := fmt.Sprintf("%s-%s", lsName, lrName)
	lrpName := fmt.Sprintf("%s-%s", lrName, lsName)
	lsp := &ovnnb.LogicalSwitchPort{
		UUID:      ovsclient.NamedUUID(),
		Name:      lspName,
		Addresses: []string{"router"},
		Type:      "router",
		Options:   map[string]string{"router-port": lrpName},
		ExternalIDs: map[string]string{
			ovs.LogicalSwitchKey: lsName,
			"vendor":             util.CniTypeName,
		},
	}
	lrp := &ovnnb.LogicalRouterPort{
		UUID:     ovsclient.NamedUUID(),
		Name:     lrpName,
		Networks: strings.Split(networks, ","),
		MAC:      gatewayMAC,
		ExternalIDs: map[string]string{
			"lr":     lrName,
			"vendor": util.CniTypeName,
		},
	}

	lsCreateOps, err := c.createOps(ls)
	if err != nil {
		return fmt.Errorf("generate logical switch %s: %w", lsName, err)
	}
	lspCreateOps, err := c.createOps(lsp)
	if err != nil {
		return fmt.Errorf("generate logical switch port %s: %w", lspName, err)
	}
	lrpCreateOps, err := c.createOps(lrp)
	if err != nil {
		return fmt.Errorf("generate logical router port %s: %w", lrpName, err)
	}
	lsAttachOps, err := c.OVNNbTables.Table(ls).MutateOps(ls, model.Mutation{Field: &ls.Ports, Value: []string{lsp.UUID}, Mutator: ovsdb.MutateOperationInsert})
	if err != nil {
		return fmt.Errorf("attach logical switch port %s: %w", lspName, err)
	}
	lrAttachOps, err := c.OVNNbTables.Table(lr).MutateOps(lr, model.Mutation{Field: &lr.Ports, Value: []string{lrp.UUID}, Mutator: ovsdb.MutateOperationInsert})
	if err != nil {
		return fmt.Errorf("attach logical router port %s: %w", lrpName, err)
	}
	waitOp := ovs.ConstructWaitForNameNotExistsOperation(lsName, "Logical_Switch")
	ops := make([]ovsdb.Operation, 0, 1+len(lsCreateOps)+len(lspCreateOps)+len(lrpCreateOps)+len(lsAttachOps)+len(lrAttachOps))
	ops = append(ops, waitOp)
	ops = append(ops, lsCreateOps...)
	ops = append(ops, lspCreateOps...)
	ops = append(ops, lrpCreateOps...)
	ops = append(ops, lsAttachOps...)
	ops = append(ops, lrAttachOps...)
	return c.OVNNbTables.Table(ls).Transact(context.Background(), "ls-lrp-lsp-add", ops...)
}

func (c *Controller) reconcileLogicalSwitchPatchPortTable(lsName, lrName, lspName, lrpName, networks, gatewayMAC string, randomAllocateGW bool) error {
	existing, err := c.getLogicalRouterPort(lrpName, true)
	if err != nil {
		return err
	}
	if existing != nil {
		if gatewayMAC == "" || randomAllocateGW {
			gatewayMAC = existing.MAC
		}
		if randomAllocateGW {
			networks = strings.Join(existing.Networks, ",")
		}
	} else if gatewayMAC == "" {
		gatewayMAC = util.GenerateMac()
	}
	lrp, ops, err := c.reconcileLogicalRouterPatchPortOps(lrName, lrpName, networks, gatewayMAC)
	if err != nil {
		return err
	}
	if existing != nil && !randomAllocateGW {
		lrp.Networks = strings.Split(networks, ",")
		lrp.MAC = gatewayMAC
		updateOps, err := c.updateOps(lrp, &lrp.Networks, &lrp.MAC)
		if err != nil {
			return err
		}
		ops = append(ops, updateOps...)
	}
	_, lspOps, err := c.reconcileLogicalSwitchPatchPortOps(lsName, lspName, lrpName)
	if err != nil {
		return err
	}
	ops = append(ops, lspOps...)
	return c.OVNNbTables.Table(lrp).Transact(context.Background(), "ls-patch-port-update", ops...)
}
