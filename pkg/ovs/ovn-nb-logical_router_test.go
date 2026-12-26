package ovs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/klog/v2"

	"github.com/stretchr/testify/require"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// createLogicalRouter delete logical router in ovn
func createLogicalRouter(c *OVNNbClient, lr *ovnnb.LogicalRouter) error {
	op, err := c.Create(lr)
	if err != nil {
		klog.Error(err)
		return err
	}

	return c.Transact("lr-add", op)
}

func (suite *OvnClientTestSuite) testCreateLogicalRouter() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient

	t.Run("test create logical router", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lr"
		err := nbClient.CreateLogicalRouter(name)
		require.NoError(t, err)

		lr, err := nbClient.GetLogicalRouter(name, false)
		require.NoError(t, err)
		require.Equal(t, name, lr.Name)
		require.NotEmpty(t, lr.UUID)
		require.Equal(t, util.CniTypeName, lr.ExternalIDs["vendor"])
	})

	t.Run("test create existing logical router", func(t *testing.T) {
		t.Parallel()
		name := "test-create-existing-lr"
		err := nbClient.CreateLogicalRouter(name)
		require.NoError(t, err)

		err = nbClient.CreateLogicalRouter(name)
		require.NoError(t, err)
	})

	t.Run("test create and update logical router options atomically", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lr-options"
		options := map[string]string{"dynamic_neigh_routers": "true"}
		require.NoError(t, nbClient.CreateLogicalRouterWithOptions(name, options))

		lr, err := nbClient.GetLogicalRouter(name, false)
		require.NoError(t, err)
		require.Equal(t, options, lr.Options)

		updatedOptions := map[string]string{"always_learn_from_arp_request": "false"}
		require.NoError(t, nbClient.CreateLogicalRouterWithOptions(name, updatedOptions))
		lr, err = nbClient.GetLogicalRouter(name, false)
		require.NoError(t, err)
		require.Equal(t, updatedOptions, lr.Options)
	})

	t.Run("test create logical router is idempotent with pre-existing entry", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lr-preexisting"

		lr := &ovnnb.LogicalRouter{
			Name:        name,
			ExternalIDs: map[string]string{"vendor": "test-vendor"},
		}

		err := createLogicalRouter(nbClient, lr)
		require.NoError(t, err)

		err = nbClient.CreateLogicalRouter(name)
		require.NoError(t, err)
	})

	t.Run("test create logical router with empty name", func(t *testing.T) {
		t.Parallel()
		err := nbClient.CreateLogicalRouter("")
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty logical router name")
	})
}

func (suite *OvnClientTestSuite) testCreateLogicalRouterDuplicateGuard() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient

	t.Run("does not add to pre-existing duplicates", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lr-duplicates"

		lr := &ovnnb.LogicalRouter{
			Name:        name,
			ExternalIDs: map[string]string{"vendor": "test-vendor"},
		}
		err := createLogicalRouter(nbClient, lr)
		require.NoError(t, err)
		err = createLogicalRouter(nbClient, lr)
		require.NoError(t, err)

		err = nbClient.CreateLogicalRouter(name)
		require.NoError(t, err)

		lrs, err := nbClient.ListLogicalRouter(false, func(r *ovnnb.LogicalRouter) bool {
			return r.Name == name
		})
		require.NoError(t, err)
		require.Len(t, lrs, 2)
	})

	t.Run("concurrent creates produce exactly one logical router", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lr-concurrent"

		const goroutines = 10
		errs := make([]error, goroutines)
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for i := range goroutines {
			go func() {
				defer wg.Done()
				errs[i] = nbClient.CreateLogicalRouter(name)
			}()
		}
		wg.Wait()

		for i, err := range errs {
			require.NoError(t, err, "goroutine %d returned error", i)
		}

		lrs, err := nbClient.ListLogicalRouter(false, func(r *ovnnb.LogicalRouter) bool {
			return r.Name == name
		})
		require.NoError(t, err)
		require.Len(t, lrs, 1)
	})

	t.Run("wait blocks insert when row already exists", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lr-wait-block"

		// Insert a row directly, bypassing the cache pre-check
		lr := &ovnnb.LogicalRouter{
			Name:        name,
			ExternalIDs: map[string]string{"vendor": "test-vendor"},
		}
		err := createLogicalRouter(nbClient, lr)
		require.NoError(t, err)

		// Build a Wait+Insert transaction and execute it directly via
		// TransactConditional, bypassing the cache pre-check entirely
		lr2 := &ovnnb.LogicalRouter{
			Name:        name,
			ExternalIDs: map[string]string{"vendor": util.CniTypeName},
		}
		createOps, err := nbClient.Create(lr2)
		require.NoError(t, err)

		waitOp := ConstructWaitForNameNotExistsOperation(name, "Logical_Router")
		ops := append([]ovsdb.Operation{waitOp}, createOps...)

		created, err := nbClient.TransactConditional("lr-add", ops)
		require.NoError(t, err)
		require.False(t, created, "expected Wait to block insert for existing row")

		// Still exactly one row
		lrs, err := nbClient.ListLogicalRouter(false, func(r *ovnnb.LogicalRouter) bool {
			return r.Name == name
		})
		require.NoError(t, err)
		require.Len(t, lrs, 1)
	})
}

func (suite *OvnClientTestSuite) testUpdateLogicalRouter() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-update-lr"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	lr, err := nbClient.GetLogicalRouter(lrName, false)
	require.NoError(t, err)

	t.Run("update external-ids", func(t *testing.T) {
		lr.ExternalIDs = map[string]string{"foo": "bar"}
		err := nbClient.UpdateLogicalRouter(lr)
		require.NoError(t, err)

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"foo": "bar"}, lr.ExternalIDs)
	})

	t.Run("clear external-ids", func(t *testing.T) {
		lr.ExternalIDs = nil

		err := nbClient.UpdateLogicalRouter(lr, &lr.ExternalIDs)
		require.NoError(t, err)

		lr, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)
		require.Empty(t, lr.ExternalIDs)
	})

	t.Run("update nil logical router", func(t *testing.T) {
		err := nbClient.UpdateLogicalRouter(nil, nil)
		require.ErrorContains(t, err, "logical_router is nil")
	})
}

func (suite *OvnClientTestSuite) testDeleteLogicalRouter() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	name := "test-delete-lr"

	t.Run("no err when delete existent logical router", func(t *testing.T) {
		t.Parallel()
		err := nbClient.CreateLogicalRouter(name)
		require.NoError(t, err)

		err = nbClient.DeleteLogicalRouter(name)
		require.NoError(t, err)

		_, err = nbClient.GetLogicalRouter(name, false)
		require.ErrorContains(t, err, "not found logical router")
	})

	t.Run("no err when delete non-existent logical router", func(t *testing.T) {
		t.Parallel()
		err := nbClient.DeleteLogicalRouter("test-delete-lr-non-existent")
		require.NoError(t, err)
	})

	t.Run("test delete logical router with more than one existing logical router", func(t *testing.T) {
		t.Parallel()
		name := "test-delete-lr-more-than-one"

		lr := &ovnnb.LogicalRouter{
			Name:        name,
			ExternalIDs: map[string]string{"vendor": "test-vendor"},
		}

		err := createLogicalRouter(nbClient, lr)
		require.NoError(t, err)
		err = createLogicalRouter(nbClient, lr)
		require.NoError(t, err)

		err = nbClient.DeleteLogicalRouter(name)
		require.ErrorContains(t, err, fmt.Sprintf("more than one logical router with same name %q", name))
	})
}

func (suite *OvnClientTestSuite) testGetLogicalRouter() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	name := "test-get-lr"

	err := nbClient.CreateLogicalRouter(name)
	require.NoError(t, err)

	t.Run("should return no err when found logical router", func(t *testing.T) {
		t.Parallel()
		lr, err := nbClient.GetLogicalRouter(name, false)
		require.NoError(t, err)
		require.Equal(t, name, lr.Name)
		require.NotEmpty(t, lr.UUID)
	})

	t.Run("should return err when not found logical router", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.GetLogicalRouter("test-get-lr-non-existent", false)
		require.ErrorContains(t, err, "not found logical router")
	})

	t.Run("no err when not found logical router and ignoreNotFound is true", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.GetLogicalRouter("test-get-lr-non-existent", true)
		require.NoError(t, err)
	})
}

func (suite *OvnClientTestSuite) testListLogicalRouter() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	namePrefix := "test-list-lr"

	i := 0
	// create three logical router
	for ; i < 3; i++ {
		name := fmt.Sprintf("%s-%d", namePrefix, i)
		err := nbClient.CreateLogicalRouter(name)
		require.NoError(t, err)
	}

	// create two logical router which vendor is others
	for ; i < 5; i++ {
		name := fmt.Sprintf("%s-%d", namePrefix, i)
		lr := &ovnnb.LogicalRouter{
			Name:        name,
			ExternalIDs: map[string]string{"vendor": "test-vendor"},
		}

		err := createLogicalRouter(nbClient, lr)
		require.NoError(t, err)
	}

	// create two logical router without vendor
	for ; i < 7; i++ {
		name := fmt.Sprintf("%s-%d", namePrefix, i)
		lr := &ovnnb.LogicalRouter{
			Name: name,
		}

		err := createLogicalRouter(nbClient, lr)
		require.NoError(t, err)
	}

	t.Run("return all logical router which vendor is kube-ovn", func(t *testing.T) {
		t.Parallel()
		lrs, err := nbClient.ListLogicalRouter(true, nil)
		require.NoError(t, err)

		count, names := 0, make([]string, 0, 3)
		for _, lr := range lrs {
			if strings.Contains(lr.Name, namePrefix) {
				names = append(names, lr.Name)
				count++
			}
		}
		require.Equal(t, 3, count)

		lrNames, err := nbClient.ListLogicalRouterNames(true, nil)
		require.NoError(t, err)

		filterdNames := make([]string, 0, len(names))
		for _, lr := range lrNames {
			if strings.Contains(lr, namePrefix) {
				filterdNames = append(filterdNames, lr)
			}
		}
		require.ElementsMatch(t, filterdNames, names)
	})

	t.Run("has custom filter", func(t *testing.T) {
		t.Parallel()

		filter := func(lr *ovnnb.LogicalRouter) bool {
			return len(lr.ExternalIDs) == 0 || lr.ExternalIDs["vendor"] != util.CniTypeName
		}
		lrs, err := nbClient.ListLogicalRouter(false, filter)
		require.NoError(t, err)

		count, names := 0, make([]string, 0, 4)
		for _, lr := range lrs {
			if strings.Contains(lr.Name, namePrefix) {
				names = append(names, lr.Name)
				count++
			}
		}
		require.Equal(t, 4, count)

		lrNames, err := nbClient.ListLogicalRouterNames(false, filter)
		require.NoError(t, err)

		filterdNames := make([]string, 0, len(names))
		for _, lr := range lrNames {
			if strings.Contains(lr, namePrefix) {
				filterdNames = append(filterdNames, lr)
			}
		}
		require.ElementsMatch(t, filterdNames, names)
	})
}

func (suite *OvnClientTestSuite) testLogicalRouterUpdateLoadBalancers() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-add-lb-to-lr"
	prefix := "test-add-lr-lb"
	lbNames := make([]string, 0, 3)

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	for i := 1; i <= 3; i++ {
		lbName := fmt.Sprintf("%s-%d", prefix, i)
		lbNames = append(lbNames, lbName)
		err := nbClient.CreateLoadBalancer(lbName, "tcp")
		require.NoError(t, err)
	}

	t.Run("add lbs to logical router", func(t *testing.T) {
		err = nbClient.LogicalRouterUpdateLoadBalancers(lrName, ovsdb.MutateOperationInsert, lbNames...)
		require.NoError(t, err)

		ls, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)

		for _, lbName := range lbNames {
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.Contains(t, ls.LoadBalancer, lb.UUID)
		}
	})

	t.Run("should no err when add non-existent lbs to logical router", func(t *testing.T) {
		// add a non-existent lb
		err = nbClient.LogicalSwitchUpdateLoadBalancers(lrName, ovsdb.MutateOperationInsert, "test-add-lb-non-existent")
		require.NoError(t, err)
	})

	t.Run("del lbs from logical router", func(t *testing.T) {
		// delete the first two lbs from logical switch
		err = nbClient.LogicalRouterUpdateLoadBalancers(lrName, ovsdb.MutateOperationDelete, lbNames[0:2]...)
		require.NoError(t, err)

		ls, err := nbClient.GetLogicalRouter(lrName, false)
		require.NoError(t, err)

		for i, lbName := range lbNames {
			lb, err := nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)

			// logical switch contains the last lb
			if i == 2 {
				require.Contains(t, ls.LoadBalancer, lb.UUID)
				continue
			}
			require.NotContains(t, ls.LoadBalancer, lb.UUID)
		}
	})

	t.Run("del non-existent or empty lbs from logical router", func(t *testing.T) {
		err := nbClient.LogicalRouterUpdateLoadBalancers(lrName, ovsdb.MutateOperationDelete, []string{"test-del-lb-non-existent", "test-del-lb-non-existent-1"}...)
		require.NoError(t, err)
		err = nbClient.LogicalRouterUpdateLoadBalancers(lrName, ovsdb.MutateOperationDelete)
		require.NoError(t, err)
	})

	t.Run("del lbs from logical router with more than one existing lb", func(t *testing.T) {
		protocol := "tcp"
		name := "test-del-lb-with-more-than-one-lb"
		lb := &ovnnb.LoadBalancer{
			UUID:     ovsclient.NamedUUID(),
			Name:     name,
			Protocol: &protocol,
		}
		ops, err := nbClient.Create(lb)
		require.NoError(t, err)
		require.NotNil(t, ops)
		err = nbClient.Transact("lb-add", ops)
		require.NoError(t, err)
		err = nbClient.Transact("lb-add", ops)
		require.NoError(t, err)

		err = nbClient.LogicalRouterUpdateLoadBalancers(lrName, ovsdb.MutateOperationDelete, []string{name}...)
		require.ErrorContains(t, err, fmt.Sprintf("more than one load balancer with same name %q", name))
	})

	t.Run("del lbs from non-exist logical router", func(t *testing.T) {
		err = nbClient.LogicalRouterUpdateLoadBalancers("non-existing-logical-router", ovsdb.MutateOperationDelete, []string{"test-del-lb"}...)
		require.ErrorContains(t, err, "not found logical router")
	})
}

func (suite *OvnClientTestSuite) testLogicalRouterUpdatePortOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-update-port-op-lr"
	uuid := ovsclient.NamedUUID()

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("add new port to logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdatePortOp(lrName, uuid, ovsdb.MutateOperationInsert)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "ports",
				Mutator: ovsdb.MutateOperationInsert,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("del port from logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdatePortOp(lrName, uuid, ovsdb.MutateOperationDelete)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "ports",
				Mutator: ovsdb.MutateOperationDelete,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("should return err when logical router does not exist", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.LogicalRouterUpdatePortOp("test-update-port-op-lr-non-existent", uuid, ovsdb.MutateOperationInsert)
		require.ErrorContains(t, err, "not found logical router")
	})

	t.Run("update logical router port with empty lrpUUID", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdatePortOp("", "", ovsdb.MutateOperationInsert)
		require.NoError(t, err)
		require.Nil(t, ops)
	})

	t.Run("del port from empty lrName", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.LogicalRouterUpdatePortOp("", uuid, ovsdb.MutateOperationDelete)
		require.ErrorContains(t, err, "no LR found for LRP")
	})
}

func (suite *OvnClientTestSuite) testLogicalRouterUpdatePolicyOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-update-policy-op-lr"
	uuid := ovsclient.NamedUUID()

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("add new policy to logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdatePolicyOp(lrName, []string{uuid}, ovsdb.MutateOperationInsert)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "policies",
				Mutator: ovsdb.MutateOperationInsert,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("del policy from logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdatePolicyOp(lrName, []string{uuid}, ovsdb.MutateOperationDelete)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "policies",
				Mutator: ovsdb.MutateOperationDelete,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("should return err when logical router does not exist", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.LogicalRouterUpdatePolicyOp("test-update-policy-op-lr-non-existent", []string{uuid}, ovsdb.MutateOperationInsert)
		require.ErrorContains(t, err, "not found logical router")
	})

	t.Run("update logical router policy with empty policyUUIDs", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdatePolicyOp("", nil, ovsdb.MutateOperationInsert)
		require.NoError(t, err)
		require.Nil(t, ops)
	})
}

func (suite *OvnClientTestSuite) testLogicalRouterUpdateNatOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-update-nat-op-lr"
	uuid := ovsclient.NamedUUID()

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("add new nat to logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdateNatOp(lrName, []string{uuid}, ovsdb.MutateOperationInsert)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "nat",
				Mutator: ovsdb.MutateOperationInsert,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("del nat from logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdateNatOp(lrName, []string{uuid}, ovsdb.MutateOperationDelete)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "nat",
				Mutator: ovsdb.MutateOperationDelete,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("should return err when logical router does not exist", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.LogicalRouterUpdateNatOp("test-update-nat-op-lr-non-existent", []string{uuid}, ovsdb.MutateOperationInsert)
		require.ErrorContains(t, err, "not found logical router")
	})
}

func (suite *OvnClientTestSuite) testLogicalRouterUpdateStaticRouteOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-update-route-op-lr"
	uuid := ovsclient.NamedUUID()

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	t.Run("add new static route to logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdateStaticRouteOp(lrName, []string{uuid}, ovsdb.MutateOperationInsert)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "static_routes",
				Mutator: ovsdb.MutateOperationInsert,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("del static route from logical router", func(t *testing.T) {
		t.Parallel()
		ops, err := nbClient.LogicalRouterUpdateStaticRouteOp(lrName, []string{uuid}, ovsdb.MutateOperationDelete)
		require.NoError(t, err)
		require.Equal(t, []ovsdb.Mutation{
			{
				Column:  "static_routes",
				Mutator: ovsdb.MutateOperationDelete,
				Value: ovsdb.OvsSet{
					GoSet: []any{
						ovsdb.UUID{
							GoUUID: uuid,
						},
					},
				},
			},
		}, ops[0].Mutations)
	})

	t.Run("should return err when logical router does not exist", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.LogicalRouterUpdateStaticRouteOp("test-update-route-op-lr-non-existent", []string{uuid}, ovsdb.MutateOperationInsert)
		require.ErrorContains(t, err, "not found logical router")
	})
}

func (suite *OvnClientTestSuite) testLogicalRouterOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lrName := "test-op-lr"

	err := nbClient.CreateLogicalRouter(lrName)
	require.NoError(t, err)

	lrpUUID := ovsclient.NamedUUID()
	lrpMutation := func(lr *ovnnb.LogicalRouter) *model.Mutation {
		mutation := &model.Mutation{
			Field:   &lr.Ports,
			Value:   []string{lrpUUID},
			Mutator: ovsdb.MutateOperationInsert,
		}

		return mutation
	}

	policyUUID := ovsclient.NamedUUID()
	policyMutation := func(lr *ovnnb.LogicalRouter) *model.Mutation {
		mutation := &model.Mutation{
			Field:   &lr.Policies,
			Value:   []string{policyUUID},
			Mutator: ovsdb.MutateOperationInsert,
		}

		return mutation
	}

	ops, err := nbClient.LogicalRouterOp(lrName)
	require.NoError(t, err)
	require.Nil(t, ops)

	ops, err = nbClient.LogicalRouterOp(lrName, lrpMutation, policyMutation)
	require.NoError(t, err)

	require.Len(t, ops[0].Mutations, 2)
	require.Equal(t, []ovsdb.Mutation{
		{
			Column:  "ports",
			Mutator: ovsdb.MutateOperationInsert,
			Value: ovsdb.OvsSet{
				GoSet: []any{
					ovsdb.UUID{
						GoUUID: lrpUUID,
					},
				},
			},
		},
		{
			Column:  "policies",
			Mutator: ovsdb.MutateOperationInsert,
			Value: ovsdb.OvsSet{
				GoSet: []any{
					ovsdb.UUID{
						GoUUID: policyUUID,
					},
				},
			},
		},
	}, ops[0].Mutations)
}

// The cache does not monitor Logical_Router.
func newNbClientWithoutRouterCache(t *testing.T, addr string) *OVNNbClient {
	t.Helper()
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	backend, err := ovsclient.NewOvsDbClient(ovnnb.DatabaseName, addr, dbModel,
		[]table.MonitorOption{table.WithTable(&ovnnb.NBGlobal{})}, 5, 0)
	require.NoError(t, err)
	c := &OVNNbClient{Database: table.NewDatabase(backend, 5*time.Second, table.RetryPolicy{}, table.WithDatabaseName("ovn-nb"))}
	t.Cleanup(c.Close)
	return c
}

func TestLogicalRouterGoneFromDatabase(t *testing.T) {
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	_, socket := newOVSDBServer(t, "lr-gone", dbModel, ovnnb.Schema())
	writer, err := newOvnNbClient(t, "unix:"+socket, 5)
	require.NoError(t, err)
	t.Cleanup(writer.Close)
	stale := newNbClientWithoutRouterCache(t, "unix:"+socket)

	const name = "restored-router"
	require.NoError(t, writer.CreateLogicalRouter(name))
	require.NoError(t, writer.CreateLogicalRouter("another-router"))

	exists, err := stale.LogicalRouterExists(name)
	require.NoError(t, err)
	require.False(t, exists, "precondition: the cache must not hold the router")
	// The database still has the router.
	gone, err := stale.LogicalRouterGoneFromDatabase(name)
	require.NoError(t, err)
	require.False(t, gone, "a router in the database is not gone, whatever the cache holds")

	gone, err = writer.LogicalRouterGoneFromDatabase(name)
	require.NoError(t, err)
	require.False(t, gone)

	require.NoError(t, writer.DeleteLogicalRouter(name))
	for _, c := range []*OVNNbClient{stale, writer} {
		gone, err = c.LogicalRouterGoneFromDatabase(name)
		require.NoError(t, err)
		require.True(t, gone, "confirmed absent once deleted")
		gone, err = c.LogicalRouterGoneFromDatabase("another-router")
		require.NoError(t, err)
		require.False(t, gone, "the query is by name")
	}

	_, err = writer.LogicalRouterGoneFromDatabase("")
	require.Error(t, err)
}

type routerSelectBackend struct {
	table.Backend
	results []ovsdb.OperationResult
	err     error
	ops     []ovsdb.Operation
}

func (b *routerSelectBackend) Transact(_ context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	b.ops = ops
	return b.results, b.err
}

func TestLogicalRouterGoneFromDatabaseResults(t *testing.T) {
	uuid := ovsdb.UUID{GoUUID: "00000000-0000-0000-0000-000000000001"}
	for _, test := range []struct {
		name     string
		backend  *routerSelectBackend
		wantGone bool
		wantErr  bool
	}{
		{name: "no row", backend: &routerSelectBackend{results: []ovsdb.OperationResult{{Rows: []ovsdb.Row{}}}}, wantGone: true},
		{name: "one row", backend: &routerSelectBackend{results: []ovsdb.OperationResult{{Rows: []ovsdb.Row{{"_uuid": uuid}}}}}},
		{name: "duplicate rows", backend: &routerSelectBackend{results: []ovsdb.OperationResult{{Rows: []ovsdb.Row{{"_uuid": uuid}, {"_uuid": uuid}}}}}},
		{name: "database unreachable", backend: &routerSelectBackend{err: errors.New("not connected")}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &OVNNbClient{Database: table.NewDatabase(test.backend, 200*time.Millisecond, table.RetryPolicy{})}
			gone, err := c.LogicalRouterGoneFromDatabase("some-router")
			if test.wantErr {
				require.Error(t, err)
				require.False(t, gone, "a failed query never reports gone")
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.wantGone, gone)
			require.Len(t, test.backend.ops, 1)
			require.Equal(t, ovsdb.OperationSelect, test.backend.ops[0].Op)
			require.Equal(t, ovnnb.LogicalRouterTable, test.backend.ops[0].Table)
			require.Equal(t, []string{"_uuid"}, test.backend.ops[0].Columns)
			require.Equal(t, []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: "some-router"}}, test.backend.ops[0].Where)
		})
	}
}
