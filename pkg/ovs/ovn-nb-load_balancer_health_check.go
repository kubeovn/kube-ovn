package ovs

import (
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/klog/v2"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// OVN Load_Balancer_Health_Check option names
const (
	LoadBalancerHealthCheckOptionInterval     = "interval"
	LoadBalancerHealthCheckOptionTimeout      = "timeout"
	LoadBalancerHealthCheckOptionSuccessCount = "success_count"
	LoadBalancerHealthCheckOptionFailureCount = "failure_count"
)

// DefaultLoadBalancerHealthCheckOptions returns the default options of OVN load balancer health checks
func DefaultLoadBalancerHealthCheckOptions() map[string]string {
	return map[string]string{
		LoadBalancerHealthCheckOptionInterval:     strconv.Itoa(util.DefaultLBHealthCheckInterval),
		LoadBalancerHealthCheckOptionTimeout:      strconv.Itoa(util.DefaultLBHealthCheckTimeout),
		LoadBalancerHealthCheckOptionSuccessCount: strconv.Itoa(util.DefaultLBHealthCheckSuccessCount),
		LoadBalancerHealthCheckOptionFailureCount: strconv.Itoa(util.DefaultLBHealthCheckFailureCount),
	}
}

// loadBalancerHealthCheckOptions returns a copy of options, or the default options when options is empty
func loadBalancerHealthCheckOptions(options map[string]string) map[string]string {
	if len(options) == 0 {
		return DefaultLoadBalancerHealthCheckOptions()
	}
	return maps.Clone(options)
}

// AddLoadBalancerHealthCheck creates the health check of the vip endpoint,
// or updates the options of the existing one in place. Empty options select the defaults.
func (c *OVNNbClient) AddLoadBalancerHealthCheck(lbName, vipEndpoint string, externals, options map[string]string) error {
	lbhc, exists, err := c.newLoadBalancerHealthCheck(lbName, vipEndpoint, externals, options)
	if err != nil {
		return logFmt("failed to new lb health check: %w", err)
	}
	if !exists {
		return c.CreateLoadBalancerHealthCheck(lbName, vipEndpoint, lbhc)
	}

	desired := loadBalancerHealthCheckOptions(options)
	if maps.Equal(lbhc.Options, desired) {
		return nil
	}
	klog.Infof("update options of health check with vip %s for lb %s to %v", vipEndpoint, lbName, desired)
	updated := *lbhc
	updated.Options = desired
	return c.UpdateLoadBalancerHealthCheck(&updated, &updated.Options)
}

// loadBalancerHealthCheckOps returns operations which create the health check of the vip endpoint,
// or update the options of the existing one in place. Empty options select the defaults.
func (c *OVNNbClient) loadBalancerHealthCheckOps(lbName, vipEndpoint string, externals, options map[string]string) ([]ovsdb.Operation, error) {
	lbhc, exists, err := c.newLoadBalancerHealthCheck(lbName, vipEndpoint, externals, options)
	if err != nil {
		return nil, err
	}
	if exists {
		desired := loadBalancerHealthCheckOptions(options)
		if maps.Equal(lbhc.Options, desired) {
			return nil, nil
		}
		updated := *lbhc
		updated.Options = desired
		updateOps, err := c.Where(lbhc).Update(&updated, &updated.Options)
		if err != nil {
			return nil, fmt.Errorf("generate operations for updating health check options for vip %s: %w", vipEndpoint, err)
		}
		return updateOps, nil
	}

	createOps, err := c.Create(lbhc)
	if err != nil {
		return nil, fmt.Errorf("generate operations for creating health check for vip %s: %w", vipEndpoint, err)
	}
	attachOps, err := c.LoadBalancerUpdateHealthCheckOp(lbName, []string{lbhc.UUID}, ovsdb.MutateOperationInsert)
	if err != nil {
		return nil, fmt.Errorf("generate operations for adding health check for vip %s: %w", vipEndpoint, err)
	}
	return append(createOps, attachOps...), nil
}

// newLoadBalancerHealthCheck returns the existing hc of the vip endpoint with exists set,
// or a new hc with basic information
func (c *OVNNbClient) newLoadBalancerHealthCheck(lbName, vipEndpoint string, externals, options map[string]string) (*ovnnb.LoadBalancerHealthCheck, bool, error) {
	if err := requireName(lbName, "the lb name is required"); err != nil {
		return nil, false, err
	}
	if err := requireName(vipEndpoint, "the vip endpoint is required"); err != nil {
		return nil, false, err
	}

	_, lbhc, err := c.GetLoadBalancerHealthCheck(lbName, vipEndpoint, true)
	if err != nil {
		return nil, false, logFmt("get lb health check %s: %w", vipEndpoint, err)
	}
	if lbhc != nil {
		klog.V(3).Infof("already exists health check with vip %s for lb %s", vipEndpoint, lbName)
		return lbhc, true, nil
	}
	klog.Infof("create health check for vip endpoint %s in lb %s", vipEndpoint, lbName)

	return &ovnnb.LoadBalancerHealthCheck{
		UUID:        ovsclient.NamedUUID(),
		ExternalIDs: externals,
		Options:     loadBalancerHealthCheckOptions(options),
		Vip:         vipEndpoint,
	}, false, nil
}

// CreateLoadBalancerHealthCheck create lb health check
func (c *OVNNbClient) CreateLoadBalancerHealthCheck(lbName, vipEndpoint string, lbhc *ovnnb.LoadBalancerHealthCheck) error {
	if lbhc == nil {
		return nil
	}

	if err := createAndAttach(c, "lbhc-add", &ovnnb.LoadBalancerHealthCheck{}, []*ovnnb.LoadBalancerHealthCheck{lbhc},
		func(row *ovnnb.LoadBalancerHealthCheck) string { return row.UUID },
		func(uuids []string) ([]ovsdb.Operation, error) {
			return c.LoadBalancerUpdateHealthCheckOp(lbName, uuids, ovsdb.MutateOperationInsert)
		}); err != nil {
		return logFmt("failed to create lb health check for lb %s vip %s: %w", lbName, vipEndpoint, err)
	}
	return nil
}

// UpdateLoadBalancerHealthCheck update lb
func (c *OVNNbClient) UpdateLoadBalancerHealthCheck(lbhc *ovnnb.LoadBalancerHealthCheck, fields ...any) error {
	return c.updateModelLogged("lbhc-update", lbhc, func(err error) error {
		return fmt.Errorf("update lb health check  %s: %w", lbhc.Vip, err)
	}, fields...)
}

// DeleteLoadBalancerHealthChecks delete several lb health checks once
func (c *OVNNbClient) DeleteLoadBalancerHealthChecks(filter func(lb *ovnnb.LoadBalancerHealthCheck) bool) error {
	return deleteWhereCache(
		c,
		&ovnnb.LoadBalancerHealthCheck{},
		"lbhc-del",
		filter,
		func(err error) error { return fmt.Errorf("generate operations for delete lb health checks: %w", err) },
		func(err error) error { return fmt.Errorf("delete lb health checks : %w", err) },
	)
}

// DeleteLoadBalancerHealthCheck delete lb health check
func (c *OVNNbClient) DeleteLoadBalancerHealthCheck(lbName, vip string) error {
	var (
		op  []ovsdb.Operation
		err error
	)

	op, err = c.DeleteLoadBalancerHealthCheckOp(lbName, vip)
	if err != nil {
		klog.Errorf("failed to delete lb health check: %v", err)
		return err
	}

	if err = transactOps(c, "lbhc-del", op); err != nil {
		return logWrap(err, wrapErr("delete lb %s: %w", lbName))
	}

	return nil
}

// GetLoadBalancerHealthCheck get lb health check by vip
func (c *OVNNbClient) GetLoadBalancerHealthCheck(lbName, vipEndpoint string, ignoreNotFound bool) (*ovnnb.LoadBalancer, *ovnnb.LoadBalancerHealthCheck, error) {
	lb, err := c.GetLoadBalancer(lbName, false)
	if err != nil {
		klog.Errorf("failed to get lb %s: %v", lbName, err)
		return nil, nil, err
	}

	hc, err := c.getLoadBalancerHealthCheck(lb, vipEndpoint, ignoreNotFound)
	if err != nil {
		return nil, nil, err
	}
	return lb, hc, nil
}

func (c *OVNNbClient) getLoadBalancerHealthCheck(lb *ovnnb.LoadBalancer, vipEndpoint string, ignoreNotFound bool) (*ovnnb.LoadBalancerHealthCheck, error) {
	if lb.HealthCheck == nil {
		if ignoreNotFound {
			return nil, nil
		}
		return nil, logFmt("lb %s doesn't have health check", lb.Name)
	}

	healthCheckList, err := filterTimeout(c.Database, &ovnnb.LoadBalancerHealthCheck{}, func(healthCheck *ovnnb.LoadBalancerHealthCheck) bool {
		return slices.Contains(lb.HealthCheck, healthCheck.UUID) && healthCheck.Vip == vipEndpoint
	})
	if err != nil {
		return nil, logFmt("failed to list lb health check lb health check by vip %q: %w", vipEndpoint, err)
	}

	hc, err := table.Unique(healthCheckList, ignoreNotFound,
		fmt.Errorf("lb %s doesn't have health check with vip %s", lb.Name, vipEndpoint),
		fmt.Errorf("lb %s has more than one health check with the same vip %s", lb.Name, vipEndpoint),
	)
	if err != nil {
		return nil, logErr(err)
	}
	return hc, nil
}

// ListLoadBalancerHealthChecks list all lb health checks
func (c *OVNNbClient) ListLoadBalancerHealthChecks(filter func(lbhc *ovnnb.LoadBalancerHealthCheck) bool) ([]ovnnb.LoadBalancerHealthCheck, error) {
	return filterWrap(c.Database, &ovnnb.LoadBalancerHealthCheck{}, func(lbhc *ovnnb.LoadBalancerHealthCheck) bool {
		return filter == nil || filter(lbhc)
	}, func(err error) error {
		return fmt.Errorf("list lb health check: %w", err)
	})
}

func (c *OVNNbClient) LoadBalancerHealthCheckExists(lbName, vipEndpoint string) (bool, error) {
	_, lbhc, err := c.GetLoadBalancerHealthCheck(lbName, vipEndpoint, true)
	if err != nil {
		klog.Errorf("failed to get lb %s health check by vip endpoint %s: %v", lbName, vipEndpoint, err)
		return false, err
	}
	return lbhc != nil, err
}

// DeleteLoadBalancerHealthCheckOp delete operation which delete lb health check
func (c *OVNNbClient) DeleteLoadBalancerHealthCheckOp(lbName, vip string) ([]ovsdb.Operation, error) {
	lb, lbhc, err := c.GetLoadBalancerHealthCheck(lbName, vip, true)
	if err != nil {
		klog.Errorf("failed to get lb health check: %v", err)
		return nil, err
	}
	// not found, skip
	if lbhc == nil {
		return nil, nil
	}

	return c.deleteObservedLoadBalancerHealthCheckOps(lb, lbhc)
}

func (c *OVNNbClient) deleteObservedLoadBalancerHealthCheckOps(lb *ovnnb.LoadBalancer, lbhc *ovnnb.LoadBalancerHealthCheck) ([]ovsdb.Operation, error) {
	mutateOps, err := c.Database.Table(&ovnnb.LoadBalancer{}).MutateOps(lb, model.Mutation{
		Field:   &lb.HealthCheck,
		Value:   []string{lbhc.UUID},
		Mutator: ovsdb.MutateOperationDelete,
	})
	if err != nil {
		klog.Errorf("failed to generate operations for deleting lb health check: %v", err)
		return nil, err
	}
	deleteOps, err := c.Database.Table(&ovnnb.LoadBalancerHealthCheck{}).DeleteOps(lbhc)
	if err != nil {
		klog.Errorf("failed to generate operations for deleting lb health check: %v", err)
		return nil, err
	}

	return append(mutateOps, deleteOps...), nil
}
