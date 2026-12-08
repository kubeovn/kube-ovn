package ovs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	"k8s.io/klog/v2"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const localExternalVIPKeyPrefix = "kube-ovn.io/local-external-vip/"

const (
	LoadBalancerOwnerUIDExternalID        = "kube-ovn.io/lb-owner-uid"
	LoadBalancerOwnerKindExternalID       = "kube-ovn.io/lb-owner-kind"
	LoadBalancerOwnerNamespaceExternalID  = "kube-ovn.io/lb-owner-namespace"
	LoadBalancerOwnerNameExternalID       = "kube-ovn.io/lb-owner-name"
	LoadBalancerVPCExternalID             = "kube-ovn.io/lb-vpc"
	LoadBalancerAttachmentScopeExternalID = "kube-ovn.io/lb-attachment-scope"
	LoadBalancerOwnerVersionExternalID    = "kube-ovn.io/service-lb-version"

	LoadBalancerOwnerKindService      = "service"
	LoadBalancerOwnerKindSwitchLBRule = "switchlbrule"
	LoadBalancerOwnerKindRouterLBRule = "routerlbrule"
)

// LoadBalancerHasOwnerMetadata reports whether any part of ownership is recorded.
func LoadBalancerHasOwnerMetadata(lb *ovnnb.LoadBalancer) bool {
	return lb.ExternalIDs[LoadBalancerOwnerUIDExternalID] != "" ||
		lb.ExternalIDs[LoadBalancerOwnerKindExternalID] != "" ||
		lb.ExternalIDs[LoadBalancerOwnerNamespaceExternalID] != "" ||
		lb.ExternalIDs[LoadBalancerOwnerNameExternalID] != "" ||
		lb.ExternalIDs[LoadBalancerVPCExternalID] != "" ||
		lb.ExternalIDs[LoadBalancerAttachmentScopeExternalID] != "" ||
		lb.ExternalIDs[LoadBalancerOwnerVersionExternalID] != ""
}

// LoadBalancerMayBeLegacy reports whether the row lacks owner metadata and is not marked with a foreign vendor.
func LoadBalancerMayBeLegacy(lb *ovnnb.LoadBalancer) bool {
	return !LoadBalancerHasOwnerMetadata(lb) && !LoadBalancerHasForeignVendor(lb)
}

// LoadBalancerHasForeignVendor reports whether another system manages the row.
func LoadBalancerHasForeignVendor(lb *ovnnb.LoadBalancer) bool {
	vendor := lb.ExternalIDs["vendor"]
	return vendor != "" && vendor != util.CniTypeName
}

// LoadBalancerAttachment describes a logical switch mutation for a load
// balancer migration transaction.
type LoadBalancerAttachment struct {
	LogicalSwitch string
	Operation     ovsdb.Mutator
}

// TemplateVIPMigration describes a template VIP replacement and its old
// literal VIP representations.
type TemplateVIPMigration struct {
	LoadBalancer     string
	VIP              string
	Backends         []string
	OldVIP           string
	OldLoadBalancers []string
}

// TemplateVIPDeletion describes a stale template VIP to remove.
type TemplateVIPDeletion struct {
	LoadBalancer string
	VIP          string
}

// ChassisTemplateVariableReconciliation describes the variables owned by a
// prefix on one chassis.
type ChassisTemplateVariableReconciliation struct {
	Chassis   string
	Prefix    string
	Variables map[string]string
}

// LoadBalancerConfig describes the fields managed when reconciling a
// service-scoped load balancer. DeleteOptions removes stale options from an
// existing load balancer while keeping unrelated options intact.
type LoadBalancerConfig struct {
	Name            string
	Protocol        string
	SelectionFields []string
	ExternalIDs     map[string]string
	Options         map[string]string
	DeleteOptions   []string
}

// ReconcileLoadBalancer creates or updates a load balancer in one NB
// transaction. Service reconciliation uses this to avoid exposing a partially
// configured load balancer between a sequence of independent updates.
func (c *OVNNbClient) ReconcileLoadBalancer(config LoadBalancerConfig) error {
	if config.Name == "" {
		return errors.New("load balancer name is required")
	}

	lb, err := c.GetLoadBalancer(config.Name, true)
	if err != nil {
		return fmt.Errorf("get load balancer %s: %w", config.Name, err)
	}

	if lb == nil {
		protocol := config.Protocol
		lb = &ovnnb.LoadBalancer{
			UUID:            ovsclient.NamedUUID(),
			Name:            config.Name,
			Protocol:        &protocol,
			SelectionFields: slices.Clone(config.SelectionFields),
			ExternalIDs:     maps.Clone(config.ExternalIDs),
			Options:         maps.Clone(config.Options),
		}
		created, err := c.createLoadBalancerIfNotExists("lb-reconcile", lb)
		if err != nil {
			return err
		}
		if !created {
			// the load balancer was created concurrently, return an error so that
			// the caller retries and reconciles the fields of the existing one
			return fmt.Errorf("load balancer %s was created concurrently, retry to reconcile it", config.Name)
		}
		return nil
	}

	desiredExternalIDs := maps.Clone(lb.ExternalIDs)
	if desiredExternalIDs == nil {
		desiredExternalIDs = make(map[string]string)
	}
	maps.Copy(desiredExternalIDs, config.ExternalIDs)
	desiredOptions := maps.Clone(lb.Options)
	if desiredOptions == nil {
		desiredOptions = make(map[string]string)
	}
	maps.Copy(desiredOptions, config.Options)
	for _, option := range config.DeleteOptions {
		delete(desiredOptions, option)
	}

	if slices.Equal(lb.SelectionFields, config.SelectionFields) &&
		maps.Equal(lb.ExternalIDs, desiredExternalIDs) &&
		maps.Equal(lb.Options, desiredOptions) {
		return nil
	}

	var fields []any
	if !slices.Equal(lb.SelectionFields, config.SelectionFields) {
		lb.SelectionFields = slices.Clone(config.SelectionFields)
		fields = append(fields, &lb.SelectionFields)
	}
	if !maps.Equal(lb.ExternalIDs, desiredExternalIDs) {
		lb.ExternalIDs = desiredExternalIDs
		fields = append(fields, &lb.ExternalIDs)
	}
	if !maps.Equal(lb.Options, desiredOptions) {
		lb.Options = desiredOptions
		fields = append(fields, &lb.Options)
	}
	ops, err := c.Database.Where(lb).Update(lb, fields...)
	if err != nil {
		return fmt.Errorf("generate operations for updating load balancer %s: %w", config.Name, err)
	}
	if err := c.Transact("lb-reconcile", ops); err != nil {
		return fmt.Errorf("update load balancer %s: %w", config.Name, err)
	}
	return nil
}

// loadBalancerNameExists reports whether any load balancer with the given name
// is present in the cache. Unlike LoadBalancerExists, it tolerates pre-existing
// duplicates.
func (c *OVNNbClient) loadBalancerNameExists(lbName string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()

	var existing []ovnnb.LoadBalancer
	if err := c.WhereCache(func(lb *ovnnb.LoadBalancer) bool {
		return lb.Name == lbName
	}).List(ctx, &existing); err != nil {
		klog.Error(err)
		return false, fmt.Errorf("check existence of load balancer %s: %w", lbName, err)
	}
	return len(existing) > 0, nil
}

// createLoadBalancerIfNotExists inserts lb with an atomic Wait+Insert transaction.
// The Wait asserts that no load balancer with the same name exists on the server,
// which closes the check-then-create race caused by a stale client cache, retries
// after a lost reply, or concurrent creators. It returns false when the Wait blocked
// the insert because the load balancer already exists.
func (c *OVNNbClient) createLoadBalancerIfNotExists(method string, lb *ovnnb.LoadBalancer) (bool, error) {
	createOps, err := c.Create(lb)
	if err != nil {
		klog.Error(err)
		return false, fmt.Errorf("generate operations for creating load balancer %s: %w", lb.Name, err)
	}

	waitOp := ConstructWaitForNameNotExistsOperation(lb.Name, "Load_Balancer")
	ops := append([]ovsdb.Operation{waitOp}, createOps...)

	created, err := c.TransactConditional(method, ops)
	if err != nil {
		klog.Error(err)
		return false, fmt.Errorf("create load balancer %s: %w", lb.Name, err)
	}
	return created, nil
}

// CreateLoadBalancer create loadbalancer
func (c *OVNNbClient) CreateLoadBalancer(lbName, protocol string, selectFields ...string) error {
	// Fast path: return early if any load balancer with this name already exists.
	exist, err := c.loadBalancerNameExists(lbName)
	if err != nil {
		return err
	}
	if exist {
		return nil
	}

	lb := &ovnnb.LoadBalancer{
		UUID:     ovsclient.NamedUUID(),
		Name:     lbName,
		Protocol: &protocol,
		ExternalIDs: map[string]string{
			"vendor": util.CniTypeName,
		},
	}

	if len(selectFields) != 0 {
		lb.SelectionFields = selectFields
	}

	// Slow path: atomic Wait + Insert to prevent concurrent duplicate creation.
	_, err = c.createLoadBalancerIfNotExists("lb-add", lb)
	return err
}

// SetLoadBalancerSelectionFields updates the fields OVN uses to select a backend.
func (c *OVNNbClient) SetLoadBalancerSelectionFields(lbName string, selectionFields []string) error {
	lb, err := c.GetLoadBalancer(lbName, false)
	if err != nil {
		return err
	}
	if slices.Equal(lb.SelectionFields, selectionFields) {
		return nil
	}
	lb.SelectionFields = slices.Clone(selectionFields)
	if err := c.UpdateLoadBalancer(lb, &lb.SelectionFields); err != nil {
		return fmt.Errorf("failed to set selection fields of lb %s: %w", lbName, err)
	}
	return nil
}

// UpdateLoadBalancer update load balancer
func (c *OVNNbClient) UpdateLoadBalancer(lb *ovnnb.LoadBalancer, fields ...any) error {
	var (
		ops []ovsdb.Operation
		err error
	)

	if ops, err = c.Database.Where(lb).Update(lb, fields...); err != nil {
		klog.Error(err)
		return fmt.Errorf("generate operations for updating load balancer %s: %w", lb.Name, err)
	}

	if err = c.Transact("lb-update", ops); err != nil {
		klog.Error(err)
		return fmt.Errorf("update load balancer %s: %w", lb.Name, err)
	}
	return nil
}

// LoadBalancerAddVips adds or updates a vip
func (c *OVNNbClient) LoadBalancerAddVip(lbName, vip string, backends ...string) error {
	sort.Strings(backends)
	ops, err := c.loadBalancerSetVIPOps(lbName, vip, strings.Join(backends, ","))
	if err != nil {
		return fmt.Errorf("failed to generate operations when adding vip %s with backends %v to load balancers %s: %w", vip, backends, lbName, err)
	}

	if ops != nil {
		if err = c.Transact("lb-add", ops); err != nil {
			klog.Error(err)
			return fmt.Errorf("failed to add vip %s with backends %v to load balancers %s: %w", vip, backends, lbName, err)
		}
	}
	return nil
}

func (c *OVNNbClient) loadBalancerSetVIPOps(lbName, vip, value string) ([]ovsdb.Operation, error) {
	return c.LoadBalancerOp(lbName, func(lb *ovnnb.LoadBalancer) []model.Mutation {
		return loadBalancerSetVIPMutations(lb, vip, value)
	})
}

func loadBalancerSetVIPMutations(lb *ovnnb.LoadBalancer, vip, value string) []model.Mutation {
	oldValue, exists := lb.Vips[vip]
	if exists && oldValue == value {
		return nil
	}
	mutations := make([]model.Mutation, 0, 2)
	if exists {
		mutations = append(mutations, model.Mutation{
			Field: &lb.Vips, Value: map[string]string{vip: oldValue}, Mutator: ovsdb.MutateOperationDelete,
		})
	}
	return append(mutations, model.Mutation{
		Field: &lb.Vips, Value: map[string]string{vip: value}, Mutator: ovsdb.MutateOperationInsert,
	})
}

// LoadBalancerMigrateVIP atomically installs a VIP on one load balancer and
// removes its previous representation from the supplied load balancers.
func (c *OVNNbClient) LoadBalancerMigrateVIP(lbName, vip string, backends []string, oldVIP string, oldLBNames ...string) error {
	return c.LoadBalancerMigrateVIPWithAttachments(lbName, vip, backends, oldVIP, oldLBNames, nil)
}

// LoadBalancerMigrateVIPWithAttachments atomically installs a VIP on a load
// balancer, updates its logical-switch attachments, and removes its previous
// representation from the supplied load balancers.
func (c *OVNNbClient) LoadBalancerMigrateVIPWithAttachments(lbName, vip string, backends []string, oldVIP string, oldLBNames []string, attachments []LoadBalancerAttachment) error {
	var plan loadBalancerMigrationPlan
	if err := c.planLoadBalancerVIPMigration(&plan, lbName, vip, backends, oldVIP, oldLBNames, attachments); err != nil {
		return err
	}
	if len(plan.writes) == 0 {
		return nil
	}
	if err := c.Transact("lb-vip-migrate", append(plan.guards, plan.writes...)); err != nil {
		return fmt.Errorf("migrate vip %s to load balancer %s: %w", vip, lbName, err)
	}
	return nil
}

type loadBalancerVIPDeletions struct {
	lb   *ovnnb.LoadBalancer
	vips []string
}

type loadBalancerMigrationPlan struct {
	guards, writes []ovsdb.Operation
	deletions      map[string]*loadBalancerVIPDeletions
}

func (c *OVNNbClient) planLoadBalancerVIPMigration(plan *loadBalancerMigrationPlan, lbName, vip string, backends []string, oldVIP string, oldLBNames []string, attachments []LoadBalancerAttachment) error {
	current, err := c.GetLoadBalancer(lbName, false)
	if err != nil {
		return fmt.Errorf("get load balancer %s for VIP migration: %w", lbName, err)
	}
	if !loadBalancerCanServeServiceVIPs(current) {
		return fmt.Errorf("load balancer %s is outside Service VIP ownership", lbName)
	}
	guard, err := c.loadBalancerSnapshotWait(current)
	if err != nil {
		return err
	}
	plan.guards = append(plan.guards, guard...)

	desiredBackends := slices.Clone(backends)
	slices.Sort(desiredBackends)
	if mutations := loadBalancerSetVIPMutations(current, vip, strings.Join(desiredBackends, ",")); len(mutations) != 0 {
		setOps, err := c.Where(current).Mutate(current, mutations...)
		if err != nil {
			return fmt.Errorf("generate operations for VIP %s migration to load balancer %s: %w", vip, lbName, err)
		}
		plan.writes = append(plan.writes, setOps...)
	}
	if oldVIP != vip {
		if err := c.planLoadBalancerVIPDeletion(plan, current, oldVIP); err != nil {
			return err
		}
	}
	if len(attachments) != 0 {
		attachmentOps, err := c.loadBalancerAttachmentOps(current, attachments)
		if err != nil {
			return fmt.Errorf("generate operations for attaching load balancer %s during VIP %s migration: %w", lbName, vip, err)
		}
		plan.writes = append(plan.writes, attachmentOps...)
	}

	seen := set.Of(lbName, "")
	for _, oldLBName := range oldLBNames {
		if seen.Contains(oldLBName) {
			continue
		}
		seen.Insert(oldLBName)
		old, err := c.GetLoadBalancer(oldLBName, true)
		if err != nil {
			return fmt.Errorf("get old load balancer %s for VIP %s migration: %w", oldLBName, oldVIP, err)
		}
		if old == nil || !loadBalancerCanMigrateFrom(current, old) {
			continue
		}
		if err := c.planLoadBalancerVIPDeletion(plan, old, oldVIP); err != nil {
			return err
		}
	}
	return nil
}

func loadBalancerCanServeServiceVIPs(lb *ovnnb.LoadBalancer) bool {
	if LoadBalancerMayBeLegacy(lb) {
		return true
	}
	if LoadBalancerHasForeignVendor(lb) || lb.ExternalIDs[LoadBalancerOwnerUIDExternalID] == "" {
		return false
	}
	switch lb.ExternalIDs[LoadBalancerOwnerKindExternalID] {
	case LoadBalancerOwnerKindService, LoadBalancerOwnerKindSwitchLBRule, LoadBalancerOwnerKindRouterLBRule:
		return true
	default:
		return false
	}
}

func loadBalancerCanMigrateFrom(current, old *ovnnb.LoadBalancer) bool {
	if LoadBalancerMayBeLegacy(old) {
		return true
	}
	if LoadBalancerHasForeignVendor(old) || old.ExternalIDs[LoadBalancerOwnerUIDExternalID] == "" {
		return false
	}
	for _, key := range []string{LoadBalancerOwnerUIDExternalID, LoadBalancerOwnerKindExternalID, LoadBalancerOwnerNamespaceExternalID, LoadBalancerOwnerNameExternalID, LoadBalancerOwnerVersionExternalID} {
		if old.ExternalIDs[key] != current.ExternalIDs[key] {
			return false
		}
	}
	return true
}

func (c *OVNNbClient) planLoadBalancerVIPDeletion(plan *loadBalancerMigrationPlan, lb *ovnnb.LoadBalancer, vip string) error {
	lbhc, err := c.getLoadBalancerHealthCheck(lb, vip, true)
	if err != nil {
		return err
	}
	writes, err := c.loadBalancerDeleteObservedVIPOps(lb, lbhc, vip, true)
	if err != nil || len(writes) == 0 {
		return err
	}
	guard, err := c.loadBalancerSnapshotWait(lb)
	if err != nil {
		return err
	}
	plan.guards = append(plan.guards, guard...)
	if lbhc != nil && len(lb.IPPortMappings) != 0 {
		guard, err := c.Where(lbhc).Wait(ovsdb.WaitConditionEqual, new(0), lbhc, &lbhc.Vip)
		if err != nil {
			return err
		}
		plan.guards = append(plan.guards, guard...)
	}
	plan.writes = append(plan.writes, writes...)
	if plan.deletions != nil {
		if plan.deletions[lb.UUID] == nil {
			plan.deletions[lb.UUID] = &loadBalancerVIPDeletions{lb: lb}
		}
		plan.deletions[lb.UUID].vips = append(plan.deletions[lb.UUID].vips, vip)
	}
	return nil
}

func (c *OVNNbClient) loadBalancerAttachmentOps(lb *ovnnb.LoadBalancer, attachments []LoadBalancerAttachment) ([]ovsdb.Operation, error) {
	seen := make(set.Set[string], len(attachments))
	var ops []ovsdb.Operation
	for _, attachment := range attachments {
		if attachment.LogicalSwitch == "" {
			continue
		}
		if _, ok := seen[attachment.LogicalSwitch]; ok {
			continue
		}
		seen[attachment.LogicalSwitch] = struct{}{}
		ls, err := c.GetLogicalSwitch(attachment.LogicalSwitch, true)
		if err != nil {
			return nil, err
		}
		if ls == nil {
			continue
		}
		mutation := model.Mutation{
			Field:   &ls.LoadBalancer,
			Value:   []string{lb.UUID},
			Mutator: attachment.Operation,
		}
		attachmentOps, err := c.Database.Where(ls).Mutate(ls, mutation)
		if err != nil {
			return nil, fmt.Errorf("generate operations for logical switch %s: %w", attachment.LogicalSwitch, err)
		}
		ops = append(ops, attachmentOps...)
	}
	return ops, nil
}

func (c *OVNNbClient) loadBalancerSnapshotWait(observed *ovnnb.LoadBalancer) ([]ovsdb.Operation, error) {
	return c.Where(observed).Wait(ovsdb.WaitConditionEqual, new(0), observed,
		&observed.Name, &observed.Protocol, &observed.ExternalIDs, &observed.Vips, &observed.IPPortMappings, &observed.HealthCheck)
}

// LoadBalancerDeleteVip deletes load balancer vip
func (c *OVNNbClient) LoadBalancerDeleteVip(lbName, vipEndpoint string, ignoreHealthCheck bool) error {
	ops, err := c.loadBalancerDeleteVIPOps(lbName, vipEndpoint, ignoreHealthCheck)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		return nil
	}

	if err = c.Transact("lb-add", ops); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to delete vip %s from load balancers %s: %w", vipEndpoint, lbName, err)
	}
	return nil
}

func (c *OVNNbClient) loadBalancerDeleteVIPOps(lbName, vipEndpoint string, ignoreHealthCheck bool) ([]ovsdb.Operation, error) {
	lb, lbhc, err := c.GetLoadBalancerHealthCheck(lbName, vipEndpoint, true)
	if err != nil {
		return nil, fmt.Errorf("get load balancer health check: %w", err)
	}
	return c.loadBalancerDeleteObservedVIPOps(lb, lbhc, vipEndpoint, ignoreHealthCheck)
}

func (c *OVNNbClient) loadBalancerDeleteObservedVIPOps(lb *ovnnb.LoadBalancer, lbhc *ovnnb.LoadBalancerHealthCheck, vipEndpoint string, ignoreHealthCheck bool) ([]ovsdb.Operation, error) {
	if len(lb.IPPortMappings) != 0 {
		ignoreHealthCheck = false
	}

	mutations := LoadBalancerDeleteVIPMutations(lb, vipEndpoint)

	var ops []ovsdb.Operation
	if len(mutations) != 0 {
		var err error
		ops, err = c.Database.Where(lb).Mutate(lb, mutations...)
		if err != nil {
			return nil, fmt.Errorf("generate operations for deleting vip %s from load balancer %s: %w", vipEndpoint, lb.Name, err)
		}
	}
	if !ignoreHealthCheck && lbhc != nil {
		healthCheckOps, err := c.deleteObservedLoadBalancerHealthCheckOps(lb, lbhc)
		if err != nil {
			return nil, err
		}
		ops = append(ops, healthCheckOps...)
	}
	return ops, nil
}

// LoadBalancerDeleteVIPMutations builds cleanup from one load balancer snapshot.
// Both legacy clients and table providers use the same VIP deletion contract.
func LoadBalancerDeleteVIPMutations(lb *ovnnb.LoadBalancer, vipEndpoint string) []model.Mutation {
	mutations := make([]model.Mutation, 0, 3)
	if value, ok := lb.Vips[vipEndpoint]; ok {
		mutations = append(mutations, model.Mutation{
			Field: &lb.Vips, Value: map[string]string{vipEndpoint: value}, Mutator: ovsdb.MutateOperationDelete,
		})
		backendIPs := extractBackendIPs(value)
		klog.V(4).Infof("VIP %s uses %d backend IPs: %v", vipEndpoint, len(backendIPs), getMapKeys(backendIPs))
		if unused := findUnusedBackendIPs(lb, vipEndpoint, backendIPs); len(unused) != 0 {
			mutations = append(mutations, model.Mutation{
				Field: &lb.IPPortMappings, Value: unused, Mutator: ovsdb.MutateOperationDelete,
			})
		}
	}
	key := localExternalVIPKeyPrefix + vipEndpoint
	if value, ok := lb.ExternalIDs[key]; ok {
		mutations = append(mutations, model.Mutation{
			Field: &lb.ExternalIDs, Value: map[string]string{key: value}, Mutator: ovsdb.MutateOperationDelete,
		})
	}
	return mutations
}

// SetLoadBalancerVIPExternalTrafficLocal records the node LSP of the chassis
// announcing an external VIP of a LoadBalancer Service with
// externalTrafficPolicy=Local.
func (c *OVNNbClient) SetLoadBalancerVIPExternalTrafficLocal(lbName, vip, vipNodeLSP string) error {
	key := localExternalVIPKeyPrefix + vip
	ops, err := c.LoadBalancerOp(lbName, func(lb *ovnnb.LoadBalancer) []model.Mutation {
		if vipNodeLSP != "" {
			if lb.ExternalIDs[key] == vipNodeLSP {
				return nil
			}
			mutations := make([]model.Mutation, 0, 2)
			if oldValue, ok := lb.ExternalIDs[key]; ok {
				mutations = append(mutations, model.Mutation{
					Field:   &lb.ExternalIDs,
					Value:   map[string]string{key: oldValue},
					Mutator: ovsdb.MutateOperationDelete,
				})
			}
			mutations = append(mutations, model.Mutation{
				Field:   &lb.ExternalIDs,
				Value:   map[string]string{key: vipNodeLSP},
				Mutator: ovsdb.MutateOperationInsert,
			})
			return mutations
		}

		if _, ok := lb.ExternalIDs[key]; !ok {
			return nil
		}
		return []model.Mutation{{
			Field:   &lb.ExternalIDs,
			Value:   map[string]string{key: lb.ExternalIDs[key]},
			Mutator: ovsdb.MutateOperationDelete,
		}}
	})
	if err != nil {
		return fmt.Errorf("failed to generate operations when updating external traffic local marker for vip %s on load balancer %s: %w", vip, lbName, err)
	}
	if len(ops) == 0 {
		return nil
	}
	if err = c.Transact("lb-update-external-vip", ops); err != nil {
		return fmt.Errorf("failed to update external traffic local marker for vip %s on load balancer %s: %w", vip, lbName, err)
	}
	return nil
}

// SetLoadBalancerAffinityTimeout sets the LB's affinity timeout in seconds
func (c *OVNNbClient) SetLoadBalancerAffinityTimeout(lbName string, timeout int) error {
	var (
		options map[string]string
		lb      *ovnnb.LoadBalancer
		value   string
		err     error
	)

	if lb, err = c.GetLoadBalancer(lbName, false); err != nil {
		klog.Errorf("failed to get lb: %v", err)
		return err
	}

	if value = strconv.Itoa(timeout); len(lb.Options) != 0 && lb.Options["affinity_timeout"] == value {
		return nil
	}

	options = make(map[string]string, len(lb.Options)+1)
	maps.Copy(options, lb.Options)
	options["affinity_timeout"] = value

	lb.Options = options
	if err = c.UpdateLoadBalancer(lb, &lb.Options); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to set affinity timeout of lb %s to %d: %w", lbName, timeout, err)
	}
	return nil
}

// DeleteLoadBalancerAffinityTimeout removes the LB affinity timeout option.
func (c *OVNNbClient) DeleteLoadBalancerAffinityTimeout(lbName string) error {
	return c.deleteLoadBalancerOption(lbName, "affinity_timeout")
}

func (c *OVNNbClient) SetLoadBalancerDistributed(lbName string, distributed bool) error {
	if distributed {
		return c.setLoadBalancerOption(lbName, "distributed", "true")
	}
	return c.deleteLoadBalancerOption(lbName, "distributed")
}

// SetLoadBalancerTemplate enables or disables chassis-specific template values.
func (c *OVNNbClient) SetLoadBalancerTemplate(lbName string, template bool) error {
	return c.setLoadBalancerOption(lbName, "template", strconv.FormatBool(template))
}

// SetLoadBalancerAddressFamily sets the address family used to expand a template load balancer.
func (c *OVNNbClient) SetLoadBalancerAddressFamily(lbName, family string) error {
	return c.setLoadBalancerOption(lbName, "address-family", family)
}

func (c *OVNNbClient) setLoadBalancerOption(lbName, option, value string) error {
	lb, err := c.GetLoadBalancer(lbName, false)
	if err != nil {
		return err
	}
	if lb.Options[option] == value {
		return nil
	}
	options := maps.Clone(lb.Options)
	if options == nil {
		options = make(map[string]string, 1)
	}
	options[option] = value
	lb.Options = options
	if err := c.UpdateLoadBalancer(lb, &lb.Options); err != nil {
		return fmt.Errorf("failed to set %s option of lb %s to %s: %w", option, lbName, value, err)
	}
	return nil
}

func (c *OVNNbClient) deleteLoadBalancerOption(lbName, option string) error {
	lb, err := c.GetLoadBalancer(lbName, false)
	if err != nil {
		return err
	}
	if _, ok := lb.Options[option]; !ok {
		return nil
	}
	options := maps.Clone(lb.Options)
	delete(options, option)
	lb.Options = options
	if err := c.UpdateLoadBalancer(lb, &lb.Options); err != nil {
		return fmt.Errorf("failed to delete %s option of lb %s: %w", option, lbName, err)
	}
	return nil
}

// SetLoadBalancerTemplateVIP configures a VIP to use a chassis template backend variable.
func (c *OVNNbClient) SetLoadBalancerTemplateVIP(lbName, vip, backendVariable string) error {
	ops, err := c.LoadBalancerOp(lbName, func(lb *ovnnb.LoadBalancer) []model.Mutation {
		if lb.Vips[vip] == backendVariable {
			return nil
		}
		mutations := make([]model.Mutation, 0, 2)
		if oldValue, ok := lb.Vips[vip]; ok {
			mutations = append(mutations, model.Mutation{
				Field: &lb.Vips, Value: map[string]string{vip: oldValue}, Mutator: ovsdb.MutateOperationDelete,
			})
		}
		mutations = append(mutations, model.Mutation{
			Field: &lb.Vips, Value: map[string]string{vip: backendVariable}, Mutator: ovsdb.MutateOperationInsert,
		})
		return mutations
	})
	if err != nil {
		return fmt.Errorf("failed to generate operations when setting template VIP %s on lb %s: %w", vip, lbName, err)
	}
	if len(ops) == 0 {
		return nil
	}
	if err := c.Transact("lb-template-vip", ops); err != nil {
		return fmt.Errorf("failed to set template VIP %s on lb %s: %w", vip, lbName, err)
	}
	return nil
}

// ReconcileChassisTemplateVariables updates only variables owned by prefix.
func (c *OVNNbClient) ReconcileChassisTemplateVariables(chassis, prefix string, variables map[string]string) error {
	ops, err := c.reconcileChassisTemplateVariablesOps(chassis, prefix, variables)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		return nil
	}
	if err := c.Transact("chassis-template-var-reconcile", ops); err != nil {
		return fmt.Errorf("reconcile template variables for chassis %s: %w", chassis, err)
	}
	return nil
}

func (c *OVNNbClient) reconcileChassisTemplateVariablesOps(chassis, prefix string, variables map[string]string) ([]ovsdb.Operation, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()
	var rows []ovnnb.ChassisTemplateVar
	if err := c.Database.WhereCache(func(row *ovnnb.ChassisTemplateVar) bool {
		return row.Chassis == chassis
	}).List(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list template variables for chassis %s: %w", chassis, err)
	}
	if len(rows) == 0 {
		if len(variables) == 0 {
			return nil, nil
		}
		row := &ovnnb.ChassisTemplateVar{
			UUID:        ovsclient.NamedUUID(),
			Chassis:     chassis,
			ExternalIDs: map[string]string{"vendor": util.CniTypeName},
			Variables:   maps.Clone(variables),
		}
		ops, err := c.Create(row)
		if err != nil {
			return nil, fmt.Errorf("generate template variable operations for chassis %s: %w", chassis, err)
		}
		return ops, nil
	}
	row := &rows[0]
	current := make(map[string]string)
	deletes := make(map[string]string)
	for key, value := range row.Variables {
		if strings.HasPrefix(key, prefix) {
			current[key] = value
			deletes[key] = value
		}
	}
	if maps.Equal(current, variables) {
		return nil, nil
	}
	mutations := make([]model.Mutation, 0, 2)
	if len(deletes) != 0 {
		mutations = append(mutations, model.Mutation{Field: &row.Variables, Mutator: ovsdb.MutateOperationDelete, Value: deletes})
	}
	if len(variables) != 0 {
		mutations = append(mutations, model.Mutation{Field: &row.Variables, Mutator: ovsdb.MutateOperationInsert, Value: variables})
	}
	ops, err := c.Database.Where(row).Mutate(row, mutations...)
	if err != nil {
		return nil, fmt.Errorf("generate template variable reconciliation for chassis %s: %w", chassis, err)
	}
	return ops, nil
}

// ReconcileTemplateVIPAndChassisVariables applies template VIP migrations,
// stale VIP deletions, and chassis template variable updates in one NB
// transaction. Keeping these changes together prevents a template VIP from
// becoming active before its chassis-specific variables are available.
func (c *OVNNbClient) ReconcileTemplateVIPAndChassisVariables(migrations []TemplateVIPMigration, staleVIPs []TemplateVIPDeletion, variables []ChassisTemplateVariableReconciliation) error {
	plan := loadBalancerMigrationPlan{deletions: make(map[string]*loadBalancerVIPDeletions)}
	for _, migration := range migrations {
		if err := c.planLoadBalancerVIPMigration(&plan, migration.LoadBalancer, migration.VIP, migration.Backends, migration.OldVIP, migration.OldLoadBalancers, nil); err != nil {
			return fmt.Errorf("generate template VIP migration for %s: %w", migration.LoadBalancer, err)
		}
	}
	for _, deletion := range staleVIPs {
		lb, err := c.GetLoadBalancer(deletion.LoadBalancer, false)
		if err != nil {
			return err
		}
		if !loadBalancerCanServeServiceVIPs(lb) {
			continue
		}
		if err := c.planLoadBalancerVIPDeletion(&plan, lb, deletion.VIP); err != nil {
			return err
		}
	}
	for _, deletion := range plan.deletions {
		mappingOps, err := c.loadBalancerDeleteUnusedVIPMappingsOps(deletion.lb, deletion.vips)
		if err != nil {
			return err
		}
		plan.writes = append(plan.writes, mappingOps...)
	}
	ops := plan.writes
	for _, reconciliation := range variables {
		variableOps, err := c.reconcileChassisTemplateVariablesOps(reconciliation.Chassis, reconciliation.Prefix, reconciliation.Variables)
		if err != nil {
			return err
		}
		ops = append(ops, variableOps...)
	}
	if len(ops) == 0 {
		return nil
	}
	if err := c.Transact("template-vip-chassis-vars-reconcile", append(plan.guards, ops...)); err != nil {
		return fmt.Errorf("reconcile template VIPs and chassis variables: %w", err)
	}
	return nil
}

// loadBalancerDeleteUnusedVIPMappingsOps accounts for all VIPs removed in a
// transaction. Per-VIP deletion alone retains mappings shared by deleted VIPs
// because each operation is generated from the same pre-transaction state.
func (c *OVNNbClient) loadBalancerDeleteUnusedVIPMappingsOps(lb *ovnnb.LoadBalancer, deletedVIPs []string) ([]ovsdb.Operation, error) {
	if len(lb.IPPortMappings) == 0 {
		return nil, nil
	}
	remaining := *lb
	remaining.Vips = maps.Clone(lb.Vips)
	backendIPs := make(map[string]bool)
	for _, vip := range deletedVIPs {
		ips, err := c.extractBackendIPsFromVIP(lb, vip)
		if err != nil {
			return nil, err
		}
		maps.Copy(backendIPs, ips)
		delete(remaining.Vips, vip)
	}
	unused := c.findUnusedBackendIPs(&remaining, "", backendIPs)
	if len(unused) == 0 {
		return nil, nil
	}
	ops, err := c.Database.Where(lb).Mutate(lb, model.Mutation{
		Field:   &lb.IPPortMappings,
		Value:   unused,
		Mutator: ovsdb.MutateOperationDelete,
	})
	if err != nil {
		return nil, fmt.Errorf("generate unused backend mapping deletion for load balancer %s: %w", lb.Name, err)
	}
	return ops, nil
}

// DeleteChassisTemplateVariables removes matching variable keys without affecting other owners.
func (c *OVNNbClient) DeleteChassisTemplateVariables(filter func(name string) bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()
	var rows []ovnnb.ChassisTemplateVar
	if err := c.Database.WhereCache(func(*ovnnb.ChassisTemplateVar) bool { return true }).List(ctx, &rows); err != nil {
		return fmt.Errorf("list chassis template variables: %w", err)
	}
	var ops []ovsdb.Operation
	for i := range rows {
		row := &rows[i]
		deletes := make(map[string]string)
		for name, value := range row.Variables {
			if filter == nil || filter(name) {
				deletes[name] = value
			}
		}
		if len(deletes) == 0 {
			continue
		}
		rowOps, err := c.Database.Where(row).Mutate(row, model.Mutation{
			Field: &row.Variables, Mutator: ovsdb.MutateOperationDelete, Value: deletes,
		})
		if err != nil {
			return fmt.Errorf("generate chassis template variable cleanup for chassis %s: %w", row.Chassis, err)
		}
		ops = append(ops, rowOps...)
	}
	if len(ops) == 0 {
		return nil
	}
	if err := c.Transact("chassis-template-var-cleanup", ops); err != nil {
		return fmt.Errorf("delete chassis template variables: %w", err)
	}
	return nil
}

// SetLoadBalancerExternalIDs records ownership metadata on a load balancer.
func (c *OVNNbClient) SetLoadBalancerExternalIDs(lbName string, externalIDs map[string]string) error {
	lb, err := c.GetLoadBalancer(lbName, false)
	if err != nil {
		return err
	}
	ids := maps.Clone(lb.ExternalIDs)
	if ids == nil {
		ids = make(map[string]string, len(externalIDs))
	}
	desired := maps.Clone(ids)
	if desired == nil {
		desired = make(map[string]string, len(externalIDs))
	}
	maps.Copy(desired, externalIDs)
	if maps.Equal(ids, desired) {
		return nil
	}
	lb.ExternalIDs = desired
	if err := c.UpdateLoadBalancer(lb, &lb.ExternalIDs); err != nil {
		return fmt.Errorf("failed to set external IDs of lb %s: %w", lbName, err)
	}
	return nil
}

func (c *OVNNbClient) SetLoadBalancerPreferLocalBackend(lbName string, preferLocalBackend bool) error {
	var (
		options map[string]string
		lb      *ovnnb.LoadBalancer
		value   string
		err     error
	)

	if lb, err = c.GetLoadBalancer(lbName, false); err != nil {
		klog.Errorf("failed to get lb: %v", err)
		return err
	}

	if preferLocalBackend {
		value = "true"
	} else {
		value = "false"
	}
	if len(lb.Options) != 0 && lb.Options["prefer_local_backend"] == value {
		return nil
	}

	options = make(map[string]string, len(lb.Options)+1)
	maps.Copy(options, lb.Options)
	options["prefer_local_backend"] = value

	lb.Options = options
	if err = c.UpdateLoadBalancer(lb, &lb.Options); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to set prefer local backend of lb %s to %s: %w", lbName, value, err)
	}
	return nil
}

// SetLoadBalancerCtFlush sets the LB's ct_flush option to flush conntrack entries when backends are removed
func (c *OVNNbClient) SetLoadBalancerCtFlush(lbName string, ctFlush bool) error {
	var (
		options map[string]string
		lb      *ovnnb.LoadBalancer
		value   string
		err     error
	)

	if lb, err = c.GetLoadBalancer(lbName, false); err != nil {
		klog.Errorf("failed to get lb: %v", err)
		return err
	}

	if ctFlush {
		value = "true"
	} else {
		value = "false"
	}
	if len(lb.Options) != 0 && lb.Options["ct_flush"] == value {
		return nil
	}

	options = make(map[string]string, len(lb.Options)+1)
	maps.Copy(options, lb.Options)
	options["ct_flush"] = value

	lb.Options = options
	if err = c.UpdateLoadBalancer(lb, &lb.Options); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to set ct_flush of lb %s to %s: %w", lbName, value, err)
	}
	return nil
}

// DeleteLoadBalancers delete several loadbalancer once
func (c *OVNNbClient) DeleteLoadBalancers(filter func(lb *ovnnb.LoadBalancer) bool) error {
	var (
		ops []ovsdb.Operation
		err error
	)

	if ops, err = c.Database.WhereCache(
		func(lb *ovnnb.LoadBalancer) bool {
			if filter != nil {
				return filter(lb)
			}
			return true
		},
	).Delete(); err != nil {
		klog.Error(err)
		return fmt.Errorf("generate operations for delete load balancers: %w", err)
	}

	if err = c.Transact("lb-del", ops); err != nil {
		klog.Errorf("failed to del lbs: %v", err)
		return fmt.Errorf("delete load balancers : %w", err)
	}
	return nil
}

// DeleteLoadBalancerIfUnchanged deletes the observed load balancer only when
// its name, external IDs, and VIPs are still unchanged.
func (c *OVNNbClient) DeleteLoadBalancerIfUnchanged(observed *ovnnb.LoadBalancer) (bool, error) {
	externalIDs, err := ovsdb.NewOvsMap(observed.ExternalIDs)
	if err != nil {
		return false, logFmt("convert external IDs of load balancer %s: %w", observed.UUID, err)
	}
	vips, err := ovsdb.NewOvsMap(observed.Vips)
	if err != nil {
		return false, logFmt("convert VIPs of load balancer %s: %w", observed.UUID, err)
	}
	results, err := c.TransactResults(context.Background(), ovsdb.Operation{
		Op:    ovsdb.OperationDelete,
		Table: ovnnb.LoadBalancerTable,
		Where: []ovsdb.Condition{
			ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: observed.UUID}),
			ovsdb.NewCondition("name", ovsdb.ConditionEqual, observed.Name),
			ovsdb.NewCondition("external_ids", ovsdb.ConditionEqual, externalIDs),
			ovsdb.NewCondition("vips", ovsdb.ConditionEqual, vips),
		},
	})
	if err != nil {
		return false, logFmt("delete load balancer %s if unchanged: %w", observed.UUID, err)
	}
	return results[0].Count != 0, nil
}

// DeleteLoadBalancer delete loadbalancer
func (c *OVNNbClient) DeleteLoadBalancer(lbName string) error {
	var (
		ops []ovsdb.Operation
		err error
	)

	ops, err = c.DeleteLoadBalancerOp(lbName)
	if err != nil {
		klog.Errorf("failed to get delete lb op: %v", err)
		return err
	}

	if err = c.Transact("lb-del", ops); err != nil {
		klog.Errorf("failed to del lb: %v", err)
		return fmt.Errorf("delete load balancer %s: %w", lbName, err)
	}
	return nil
}

// GetLoadBalancer get load balancer by name,
// it is because of lack name index that doesn't use OVNNbClient.Get
func (c *OVNNbClient) GetLoadBalancer(lbName string, ignoreNotFound bool) (*ovnnb.LoadBalancer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()

	var (
		lbList []ovnnb.LoadBalancer
		err    error
	)

	lbList = make([]ovnnb.LoadBalancer, 0)
	if err = c.Database.WhereCache(
		func(lb *ovnnb.LoadBalancer) bool {
			return lb.Name == lbName
		},
	).List(ctx, &lbList); err != nil {
		klog.Error(err)
		return nil, fmt.Errorf("failed to list load balancer %q: %w", lbName, err)
	}

	switch {
	// not found
	case len(lbList) == 0:
		if ignoreNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("not found load balancer %q", lbName)
	case len(lbList) > 1:
		return nil, fmt.Errorf("more than one load balancer with same name %q", lbName)
	default:
		// #nosec G602
		return &lbList[0], nil
	}
}

func (c *OVNNbClient) LoadBalancerExists(lbName string) (bool, error) {
	lrp, err := c.GetLoadBalancer(lbName, true)
	return lrp != nil, err
}

// ListLoadBalancers list all load balancers
func (c *OVNNbClient) ListLoadBalancers(filter func(lb *ovnnb.LoadBalancer) bool) ([]ovnnb.LoadBalancer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()

	var (
		lbList []ovnnb.LoadBalancer
		err    error
	)

	lbList = make([]ovnnb.LoadBalancer, 0)
	if err = c.Database.WhereCache(
		func(lb *ovnnb.LoadBalancer) bool {
			if filter != nil {
				return filter(lb)
			}

			return true
		},
	).List(ctx, &lbList); err != nil {
		klog.Error(err)
		return nil, fmt.Errorf("failed to list load balancer: %w", err)
	}
	return lbList, nil
}

func (c *OVNNbClient) LoadBalancerOp(lbName string, mutationsFunc ...func(lb *ovnnb.LoadBalancer) []model.Mutation) ([]ovsdb.Operation, error) {
	var (
		mutations []model.Mutation
		ops       []ovsdb.Operation
		lb        *ovnnb.LoadBalancer
		err       error
	)

	if lb, err = c.GetLoadBalancer(lbName, false); err != nil {
		klog.Error(err)
		return nil, err
	}

	if len(mutationsFunc) == 0 {
		return nil, nil
	}

	mutations = make([]model.Mutation, 0, len(mutationsFunc))
	for _, f := range mutationsFunc {
		if mutation := f(lb); mutation != nil {
			mutations = append(mutations, mutation...)
		}
	}
	if len(mutations) == 0 {
		return nil, nil
	}

	if ops, err = c.Database.Where(lb).Mutate(lb, mutations...); err != nil {
		klog.Error(err)
		return nil, fmt.Errorf("generate operations for mutating load balancer %s: %w", lb.Name, err)
	}
	return ops, nil
}

// DeleteLoadBalancerOp create operation which delete load balancer
func (c *OVNNbClient) DeleteLoadBalancerOp(lbName string) ([]ovsdb.Operation, error) {
	var (
		ops []ovsdb.Operation
		lb  *ovnnb.LoadBalancer
		err error
	)

	if lb, err = c.GetLoadBalancer(lbName, true); err != nil {
		klog.Error(err)
		return nil, err
	}
	// not found, skip
	if lb == nil {
		return nil, nil
	}

	if ops, err = c.Where(lb).Delete(); err != nil {
		klog.Error(err)
		return nil, err
	}
	return ops, nil
}

// LoadBalancerAddIPPortMapping add load balancer ip port mapping
func (c *OVNNbClient) LoadBalancerAddIPPortMapping(lbName, vipEndpoint string, mappings map[string]string) error {
	if len(mappings) == 0 {
		return nil
	}

	var (
		ops []ovsdb.Operation
		err error
	)

	if ops, err = c.LoadBalancerOp(
		lbName,
		func(lb *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{
				{
					Field:   &lb.IPPortMappings,
					Value:   mappings,
					Mutator: ovsdb.MutateOperationInsert,
				},
			}
		},
	); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to generate operations when adding ip port mapping with vip %v to load balancers %s: %w", vipEndpoint, lbName, err)
	}

	if err = c.Transact("lb-add", ops); err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to add ip port mapping with vip %v to load balancers %s: %w", vipEndpoint, lbName, err)
	}
	return nil
}

// LoadBalancerDeleteIPPortMapping deletes IP port mappings for a specific VIP from a load balancer.
// This function ensures that only backend IPs that are no longer referenced by any VIP are removed.
func (c *OVNNbClient) LoadBalancerDeleteIPPortMapping(lbName, vipEndpoint string) error {
	lb, err := c.getLoadBalancerForDeletion(lbName)
	if err != nil {
		klog.Errorf("failed to get load balancer for deletion: %v", err)
		return err
	}
	if lb == nil {
		return nil
	}

	targetBackendIPs, err := c.extractBackendIPsFromVIP(lb, vipEndpoint)
	if err != nil {
		klog.Errorf("failed to extract backend IPs from VIP: %v", err)
		return err
	}
	if len(targetBackendIPs) == 0 {
		return nil
	}

	unusedBackendIPs := c.findUnusedBackendIPs(lb, vipEndpoint, targetBackendIPs)
	return c.deleteUnusedIPPortMappings(lbName, vipEndpoint, unusedBackendIPs)
}

// getLoadBalancerForDeletion retrieves the load balancer and performs initial validation
func (c *OVNNbClient) getLoadBalancerForDeletion(lbName string) (*ovnnb.LoadBalancer, error) {
	lb, err := c.GetLoadBalancer(lbName, true)
	if err != nil {
		klog.Errorf("failed to get load balancer %s: %v", lbName, err)
		return nil, err
	}

	if lb == nil {
		klog.Infof("load balancer %s already deleted", lbName)
		return nil, nil
	}

	if len(lb.IPPortMappings) == 0 {
		klog.Infof("load balancer %s has no IP port mappings", lbName)
		return nil, nil
	}

	return lb, nil
}

// extractBackendIPsFromVIP extracts the backend IPs that are used by a specific VIP
func (c *OVNNbClient) extractBackendIPsFromVIP(lb *ovnnb.LoadBalancer, vipEndpoint string) (map[string]bool, error) {
	vipBackends, exists := lb.Vips[vipEndpoint]
	if !exists {
		klog.Infof("VIP %s not found in load balancer", vipEndpoint)
		return nil, nil
	}

	backendIPs := extractBackendIPs(vipBackends)
	klog.V(4).Infof("VIP %s uses %d backend IPs: %v", vipEndpoint, len(backendIPs), getMapKeys(backendIPs))
	return backendIPs, nil
}

func extractBackendIPs(vipBackends string) map[string]bool {
	backendIPs := make(map[string]bool)
	for backend := range strings.SplitSeq(vipBackends, ",") {
		if backendIP, _, err := net.SplitHostPort(backend); err == nil {
			backendIPs[backendIP] = true
		}
	}

	return backendIPs
}

// findUnusedBackendIPs identifies which backend IPs are no longer used by any other VIP
func (c *OVNNbClient) findUnusedBackendIPs(lb *ovnnb.LoadBalancer, targetVIP string, targetBackendIPs map[string]bool) map[string]string {
	return findUnusedBackendIPs(lb, targetVIP, targetBackendIPs)
}

func findUnusedBackendIPs(lb *ovnnb.LoadBalancer, targetVIP string, targetBackendIPs map[string]bool) map[string]string {
	unusedBackendIPs := make(map[string]string)

	for backendIP := range targetBackendIPs {
		if !isBackendIPStillUsed(lb, targetVIP, backendIP) {
			if portMapping, exists := lb.IPPortMappings[backendIP]; exists {
				unusedBackendIPs[backendIP] = portMapping
			}
		}
	}

	klog.V(4).Infof("Found %d unused backend IPs for VIP %s", len(unusedBackendIPs), targetVIP)
	return unusedBackendIPs
}

// isBackendIPStillUsed checks if a backend IP is still referenced by any other VIP
func (c *OVNNbClient) isBackendIPStillUsed(lb *ovnnb.LoadBalancer, targetVIP, backendIP string) bool {
	return isBackendIPStillUsed(lb, targetVIP, backendIP)
}

func isBackendIPStillUsed(lb *ovnnb.LoadBalancer, targetVIP, backendIP string) bool {
	for otherVIP, otherBackends := range lb.Vips {
		if otherVIP == targetVIP {
			continue
		}

		for otherBackend := range strings.SplitSeq(otherBackends, ",") {
			if otherBackendIP, _, err := net.SplitHostPort(otherBackend); err == nil && otherBackendIP == backendIP {
				klog.V(5).Infof("Backend IP %s is still used by VIP %s", backendIP, otherVIP)
				return true
			}
		}
	}

	klog.V(5).Infof("Backend IP %s is no longer used by any other VIP", backendIP)
	return false
}

// deleteUnusedIPPortMappings performs the actual deletion of unused IP port mappings
func (c *OVNNbClient) deleteUnusedIPPortMappings(lbName, vipEndpoint string, unusedBackendIPs map[string]string) error {
	if len(unusedBackendIPs) == 0 {
		klog.Infof("no unused backend IPs to delete for VIP %s in load balancer %s", vipEndpoint, lbName)
		return nil
	}

	ops, err := c.LoadBalancerOp(
		lbName,
		func(lb *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{
				{
					Field:   &lb.IPPortMappings,
					Value:   unusedBackendIPs,
					Mutator: ovsdb.MutateOperationDelete,
				},
			}
		},
	)
	if err != nil {
		klog.Error(err)
		return fmt.Errorf("failed to generate operations when deleting IP port mappings for VIP %s from load balancer %s: %w", vipEndpoint, lbName, err)
	}

	if len(ops) == 0 {
		return nil
	}

	if err = c.Transact("lb-del", ops); err != nil {
		return fmt.Errorf("failed to delete IP port mappings for VIP %s from load balancer %s: %w", vipEndpoint, lbName, err)
	}

	klog.Infof("successfully deleted %d unused backend IPs for VIP %s from load balancer %s",
		len(unusedBackendIPs), vipEndpoint, lbName)
	return nil
}

// getMapKeys returns the keys of a map as a slice
func getMapKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// LoadBalancerUpdateIPPortMapping update the ip_port_mapping of a loadbalancer.
// The ipPortMapping received can contain a partial update of the port mapping.
// You must only pass the port mapping of vipEndpoint, not of every VIP on the LB.
// Existing port mappings will be overwritten if the LSP changed for a particular IP.
// The orphaned port mappings (for IPs that are not contained in any backend for any VIP) are deleted on update.
func (c *OVNNbClient) LoadBalancerUpdateIPPortMapping(lbName, vipEndpoint string, ipPortMappings map[string]string) error {
	ops, err := c.loadBalancerUpdateIPPortMappingOps(lbName, vipEndpoint, ipPortMappings)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		return nil
	}
	if err := c.Transact("lb-update", ops); err != nil {
		return fmt.Errorf("failed to update ip port mapping with vip %v to load balancers %s: %w", vipEndpoint, lbName, err)
	}
	return nil
}

func (c *OVNNbClient) loadBalancerUpdateIPPortMappingOps(lbName, vipEndpoint string, ipPortMappings map[string]string) ([]ovsdb.Operation, error) {
	ops, err := c.LoadBalancerOp(
		lbName,
		func(lb *ovnnb.LoadBalancer) []model.Mutation {
			toDelete := make(map[string]string)
			toInsert := make(map[string]string)

			// Build set of new backend IPs
			newBackendIPs := make(map[string]bool, len(ipPortMappings))
			for ip := range ipPortMappings {
				cleanIP := strings.Trim(ip, "[]")
				newBackendIPs[cleanIP] = true
			}

			// Find orphaned mappings: IPs in current mappings that are not in new mappings
			// AND not used by any other VIP in the load balancer
			for mappingKey, mappingValue := range lb.IPPortMappings {
				cleanKey := strings.Trim(mappingKey, "[]")

				// If this IP is not in the new mappings, check if it should be deleted
				if !newBackendIPs[cleanKey] {
					// Use the existing isBackendIPStillUsed helper to check all VIPs
					if !c.isBackendIPStillUsed(lb, vipEndpoint, cleanKey) {
						toDelete[mappingKey] = mappingValue
					}
				}
			}

			// For each IP in the new mappings, check if it already exists with a different value
			for ip, newLSP := range ipPortMappings {
				if len(lb.IPPortMappings) != 0 {
					// Normalize the IP key for comparison (strip brackets for IPv6)
					cleanIP := strings.Trim(ip, "[]")

					// Check if an existing mapping exists for this IP (in any key format)
					var existingKey string
					var existingLSP string
					var found bool

					// First try exact match
					if lsp, exists := lb.IPPortMappings[ip]; exists {
						existingKey = ip
						existingLSP = lsp
						found = true
					} else {
						// Try to find the IP with normalized key (check both bracketed/unbracketed forms)
						for mappingKey, mappingValue := range lb.IPPortMappings {
							if strings.Trim(mappingKey, "[]") == cleanIP {
								existingKey = mappingKey
								existingLSP = mappingValue
								found = true
								break
							}
						}
					}

					if found {
						if existingLSP == newLSP {
							// Mapping is already correct, skip
							continue
						}
						// Different value, need to delete old and insert new
						toDelete[existingKey] = existingLSP
						toInsert[ip] = newLSP
					} else {
						// New mapping
						toInsert[ip] = newLSP
					}
				} else {
					// No existing mappings, just insert
					toInsert[ip] = newLSP
				}
			}

			mutations := make([]model.Mutation, 0, 2)

			// Create delete mutation if needed
			if len(toDelete) > 0 {
				mutations = append(
					mutations,
					model.Mutation{
						Field:   &lb.IPPortMappings,
						Value:   toDelete,
						Mutator: ovsdb.MutateOperationDelete,
					},
				)
			}

			// Create insert mutation if needed
			if len(toInsert) > 0 {
				mutations = append(
					mutations,
					model.Mutation{
						Field:   &lb.IPPortMappings,
						Value:   toInsert,
						Mutator: ovsdb.MutateOperationInsert,
					},
				)
			}

			return mutations
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to generate operations when updating ip port mapping with vip %v to load balancers %s: %w", vipEndpoint, lbName, err)
	}
	return ops, nil
}

// LoadBalancerMigrateVIPWithAttachmentsAndHealthCheck reconciles a service VIP,
// its attachments, backend mapping, and optional health check in one NB
// transaction.
func (c *OVNNbClient) LoadBalancerMigrateVIPWithAttachmentsAndHealthCheck(lbName, vip string, backends []string, oldVIP string, oldLBNames []string, attachments []LoadBalancerAttachment, ipPortMappings map[string]string, ignoreHealthCheck bool, externals map[string]string) error {
	var plan loadBalancerMigrationPlan
	if err := c.planLoadBalancerVIPMigration(&plan, lbName, vip, backends, oldVIP, oldLBNames, attachments); err != nil {
		return err
	}
	ops := plan.writes
	mappingOps, err := c.loadBalancerUpdateIPPortMappingOps(lbName, vip, ipPortMappings)
	if err != nil {
		return err
	}
	ops = append(ops, mappingOps...)
	if ignoreHealthCheck {
		healthCheckOps, err := c.DeleteLoadBalancerHealthCheckOp(lbName, vip)
		if err != nil {
			return fmt.Errorf("generate operations for deleting health check for vip %s: %w", vip, err)
		}
		ops = append(ops, healthCheckOps...)
	} else {
		lbhc, err := c.newLoadBalancerHealthCheck(lbName, vip, externals)
		if err != nil {
			return err
		}
		if lbhc != nil {
			createOps, err := c.Create(lbhc)
			if err != nil {
				return fmt.Errorf("generate operations for creating health check for vip %s: %w", vip, err)
			}
			healthCheckOps, err := c.LoadBalancerUpdateHealthCheckOp(lbName, []string{lbhc.UUID}, ovsdb.MutateOperationInsert)
			if err != nil {
				return fmt.Errorf("generate operations for adding health check for vip %s: %w", vip, err)
			}
			ops = append(ops, createOps...)
			ops = append(ops, healthCheckOps...)
		}
	}
	if len(ops) == 0 {
		return nil
	}
	if err := c.Transact("lb-vip-reconcile", append(plan.guards, ops...)); err != nil {
		return fmt.Errorf("reconcile vip %s on load balancer %s: %w", vip, lbName, err)
	}
	return nil
}

// LoadBalancerAddHealthCheck adds health check
func (c *OVNNbClient) LoadBalancerAddHealthCheck(lbName, vipEndpoint string, ignoreHealthCheck bool, ipPortMapping, externals map[string]string) error {
	klog.Infof("lb %s health check use ip port mapping %v", lbName, ipPortMapping)
	if ignoreHealthCheck {
		ops, err := c.loadBalancerDisableHealthCheckOps(lbName, vipEndpoint, ipPortMapping)
		if err != nil {
			klog.Errorf("failed to generate operations for disabling lb health check: %v", err)
			return err
		}
		if len(ops) == 0 {
			return nil
		}
		if err := c.Transact("lb-hc-disable", ops); err != nil {
			klog.Errorf("failed to disable lb health check: %v", err)
			return err
		}
		return nil
	}

	if err := c.LoadBalancerUpdateIPPortMapping(lbName, vipEndpoint, ipPortMapping); err != nil {
		klog.Errorf("failed to update lb ip port mapping: %v", err)
		return err
	}
	klog.Infof("add health check for lb %s with vip %s and health check vip maps %v", lbName, vipEndpoint, ipPortMapping)
	if err := c.AddLoadBalancerHealthCheck(lbName, vipEndpoint, externals); err != nil {
		klog.Errorf("failed to create lb health check: %v", err)
		return err
	}
	return nil
}

func (c *OVNNbClient) loadBalancerDisableHealthCheckOps(lbName, vipEndpoint string, ipPortMapping map[string]string) ([]ovsdb.Operation, error) {
	mappingOps, err := c.loadBalancerUpdateIPPortMappingOps(lbName, vipEndpoint, ipPortMapping)
	if err != nil {
		return nil, err
	}
	healthCheckOps, err := c.DeleteLoadBalancerHealthCheckOp(lbName, vipEndpoint)
	if err != nil {
		return nil, fmt.Errorf("generate operations for deleting health check for vip %s: %w", vipEndpoint, err)
	}
	return append(mappingOps, healthCheckOps...), nil
}

// LoadBalancerDeleteHealthCheck delete load balancer health check
func (c *OVNNbClient) LoadBalancerDeleteHealthCheck(lbName, uuid string) error {
	var (
		ops []ovsdb.Operation
		lb  *ovnnb.LoadBalancer
		err error
	)

	if lb, err = c.GetLoadBalancer(lbName, false); err != nil {
		klog.Errorf("failed to get lb: %v", err)
		return err
	}

	if slices.Contains(lb.HealthCheck, uuid) {
		ops, err = c.LoadBalancerOp(
			lbName,
			func(lb *ovnnb.LoadBalancer) []model.Mutation {
				return []model.Mutation{
					{
						Field:   &lb.HealthCheck,
						Value:   []string{uuid},
						Mutator: ovsdb.MutateOperationDelete,
					},
				}
			},
		)
		if err != nil {
			return fmt.Errorf("failed to generate operations when deleting health check %s from load balancers %s: %w", uuid, lbName, err)
		}
		if len(ops) == 0 {
			return nil
		}
		if err = c.Transact("lb-hc-del", ops); err != nil {
			return fmt.Errorf("failed to delete health check %s from load balancers %s: %w", uuid, lbName, err)
		}
	}

	return nil
}

// LoadBalancerUpdateHealthCheckOp create operations add to or delete health check from it
func (c *OVNNbClient) LoadBalancerUpdateHealthCheckOp(lbName string, lbhcUUIDs []string, op ovsdb.Mutator) ([]ovsdb.Operation, error) {
	if len(lbhcUUIDs) == 0 {
		return nil, nil
	}

	return c.LoadBalancerOp(
		lbName,
		func(lb *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{
				{
					Field:   &lb.HealthCheck,
					Value:   lbhcUUIDs,
					Mutator: op,
				},
			}
		},
	)
}
