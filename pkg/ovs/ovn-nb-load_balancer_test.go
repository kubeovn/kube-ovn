package ovs

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (suite *OvnClientTestSuite) testCreateLoadBalancer() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-create-lb"

	err := nbClient.CreateLoadBalancer(lbName, "tcp", "ip_dst")
	require.NoError(t, err)

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, lbName, lb.Name)
	require.NotEmpty(t, lb.UUID)
	require.Equal(t, "tcp", *lb.Protocol)
	require.ElementsMatch(t, []string{"ip_dst"}, lb.SelectionFields)

	// should no err create lb repeatedly
	err = nbClient.CreateLoadBalancer(lbName, "tcp", "ip_dst")
	require.NoError(t, err)
}

func (suite *OvnClientTestSuite) testCreateLoadBalancerDuplicateGuard() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient

	listByName := func(t *testing.T, name string) []ovnnb.LoadBalancer {
		t.Helper()
		lbs, err := nbClient.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
			return lb.Name == name
		})
		require.NoError(t, err)
		return lbs
	}

	t.Run("does not add to pre-existing duplicates", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lb-duplicates"

		for range 2 {
			ops, err := nbClient.Create(&ovnnb.LoadBalancer{
				UUID:     ovsclient.NamedUUID(),
				Name:     name,
				Protocol: new(ovnnb.LoadBalancerProtocolTCP),
			})
			require.NoError(t, err)
			require.NoError(t, nbClient.Transact("lb-add", ops))
		}

		require.NoError(t, nbClient.CreateLoadBalancer(name, "tcp"))
		require.Len(t, listByName(t, name), 2)
	})

	t.Run("concurrent creates produce exactly one load balancer", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lb-concurrent"

		const goroutines = 10
		errs := make([]error, goroutines)
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for i := range goroutines {
			go func() {
				defer wg.Done()
				errs[i] = nbClient.CreateLoadBalancer(name, "tcp")
			}()
		}
		wg.Wait()

		for i, err := range errs {
			require.NoError(t, err, "goroutine %d returned error", i)
		}
		require.Len(t, listByName(t, name), 1)
	})

	t.Run("wait blocks insert when row already exists", func(t *testing.T) {
		t.Parallel()
		name := "test-create-lb-wait-block"

		// insert a row directly, bypassing the cache pre-check
		ops, err := nbClient.Create(&ovnnb.LoadBalancer{
			UUID:     ovsclient.NamedUUID(),
			Name:     name,
			Protocol: new(ovnnb.LoadBalancerProtocolTCP),
		})
		require.NoError(t, err)
		require.NoError(t, nbClient.Transact("lb-add", ops))

		created, err := nbClient.createLoadBalancerIfNotExists("lb-add", &ovnnb.LoadBalancer{
			UUID:     ovsclient.NamedUUID(),
			Name:     name,
			Protocol: new(ovnnb.LoadBalancerProtocolTCP),
		})
		require.NoError(t, err)
		require.False(t, created, "expected Wait to block insert for existing row")
		require.Len(t, listByName(t, name), 1)
	})

	t.Run("concurrent reconciles produce exactly one load balancer", func(t *testing.T) {
		t.Parallel()
		name := "test-reconcile-lb-concurrent"

		const goroutines = 10
		errs := make([]error, goroutines)
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for i := range goroutines {
			go func() {
				defer wg.Done()
				errs[i] = nbClient.ReconcileLoadBalancer(LoadBalancerConfig{Name: name, Protocol: "tcp"})
			}()
		}
		wg.Wait()

		// a reconcile that lost the creation race asks the caller to retry
		for i, err := range errs {
			if err != nil {
				require.ErrorContains(t, err, "created concurrently", "goroutine %d", i)
			}
		}
		require.Len(t, listByName(t, name), 1)
		require.NoError(t, nbClient.ReconcileLoadBalancer(LoadBalancerConfig{Name: name, Protocol: "tcp"}))
	})
}

func (suite *OvnClientTestSuite) testReconcileLoadBalancer() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-reconcile-lb"
	externalIDs := map[string]string{"owner": "service"}

	require.NoError(t, nbClient.ReconcileLoadBalancer(LoadBalancerConfig{
		Name:            lbName,
		Protocol:        "tcp",
		SelectionFields: nil,
		ExternalIDs:     externalIDs,
		Options:         map[string]string{"affinity_timeout": "42", "unrelated": "keep"},
	}))

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, externalIDs, lb.ExternalIDs)
	require.Equal(t, map[string]string{"affinity_timeout": "42", "unrelated": "keep"}, lb.Options)

	require.NoError(t, nbClient.ReconcileLoadBalancer(LoadBalancerConfig{
		Name:          lbName,
		Protocol:      "tcp",
		ExternalIDs:   map[string]string{"version": "v1"},
		Options:       map[string]string{"distributed": "true"},
		DeleteOptions: []string{"affinity_timeout"},
	}))

	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"owner": "service", "version": "v1"}, lb.ExternalIDs)
	require.Equal(t, map[string]string{"distributed": "true", "unrelated": "keep"}, lb.Options)
}

func (suite *OvnClientTestSuite) testUpdateLoadBalancer() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-update-lb"

	err := nbClient.CreateLoadBalancer(lbName, "tcp", "ip_dst")
	require.NoError(t, err)

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	t.Run("update vips", func(t *testing.T) {
		lb.Vips = map[string]string{
			"10.96.0.1:443":           "192.168.20.3:6443",
			"10.107.43.238:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
			"[fd00:10:96::e83f]:8080": "[fc00::af4:f]:8080,[fc00::af4:10]:8080,[fc00::af4:11]:8080",
		}

		err := nbClient.UpdateLoadBalancer(lb, &lb.Vips)
		require.NoError(t, err)

		lb, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)

		require.Equal(t, map[string]string{
			"10.96.0.1:443":           "192.168.20.3:6443",
			"10.107.43.238:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
			"[fd00:10:96::e83f]:8080": "[fc00::af4:f]:8080,[fc00::af4:10]:8080,[fc00::af4:11]:8080",
		}, lb.Vips)
	})

	t.Run("clear vips", func(t *testing.T) {
		lb.Vips = nil

		err := nbClient.UpdateLoadBalancer(lb, &lb.Vips)
		require.NoError(t, err)

		lb, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)

		require.Nil(t, lb.Vips)
	})
}

func (suite *OvnClientTestSuite) testDeleteLoadBalancers() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbNamePrefix := "test-del-lbs"
	lbNames := make([]string, 0, 5)

	for i := range 5 {
		lbName := fmt.Sprintf("%s-%d", lbNamePrefix, i)
		err := nbClient.CreateLoadBalancer(lbName, "tcp")
		require.NoError(t, err)

		lbNames = append(lbNames, lbName)
	}

	err := nbClient.DeleteLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		return slices.Contains(lbNames, lb.Name)
	})
	require.NoError(t, err)

	for _, lbName := range lbNames {
		_, err := nbClient.GetLoadBalancer(lbName, false)
		require.ErrorContains(t, err, "not found load balancer")
	}
}

func (suite *OvnClientTestSuite) testDeleteLoadBalancerIfUnchanged() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-del-lb-if-unchanged"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))

	observed, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	ids := map[string]string{"vendor": util.CniTypeName, "owner": "old"}
	observed.ExternalIDs = ids
	require.NoError(t, nbClient.UpdateLoadBalancer(observed, &observed.ExternalIDs))

	current, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	current.ExternalIDs["owner"] = "new"
	require.NoError(t, nbClient.UpdateLoadBalancer(current, &current.ExternalIDs))

	deleted, err := nbClient.DeleteLoadBalancerIfUnchanged(observed)
	require.NoError(t, err)
	require.False(t, deleted)
	remaining, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, "new", remaining.ExternalIDs["owner"])

	require.NoError(t, nbClient.LoadBalancerAddVip(lbName, "10.96.0.10:80", "10.0.0.2:8080"))
	deleted, err = nbClient.DeleteLoadBalancerIfUnchanged(remaining)
	require.NoError(t, err)
	require.False(t, deleted, "a VIP added after the snapshot must protect the row")
	remaining, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Contains(t, remaining.Vips, "10.96.0.10:80")

	renamed := *remaining
	renamed.Name = lbName + "-renamed"
	require.NoError(t, nbClient.UpdateLoadBalancer(&renamed, &renamed.Name))
	deleted, err = nbClient.DeleteLoadBalancerIfUnchanged(remaining)
	require.NoError(t, err)
	require.False(t, deleted, "a renamed row must survive deletion planned under its old name")

	deleted, err = nbClient.DeleteLoadBalancerIfUnchanged(&renamed)
	require.NoError(t, err)
	require.True(t, deleted)
	remaining, err = nbClient.GetLoadBalancer(renamed.Name, true)
	require.NoError(t, err)
	require.Nil(t, remaining)
}

func (suite *OvnClientTestSuite) testDeleteLoadBalancerVIPsIfUnchanged() {
	t := suite.T()
	t.Parallel()
	nb := suite.ovnNBClient
	const releasedVIP = "10.96.0.10:80"
	const otherVIP = "10.96.0.10:81"
	const backend = "10.0.0.2:8080"
	for _, change := range []string{"ownership", "backends", "unrelated VIP"} {
		t.Run(change, func(t *testing.T) {
			name := "test-delete-observed-vips-" + change
			require.NoError(t, nb.CreateLoadBalancer(name, "tcp"))
			require.NoError(t, nb.LoadBalancerAddVip(name, releasedVIP, backend))
			require.NoError(t, nb.LoadBalancerAddVip(name, otherVIP, backend))
			observed, err := nb.GetLoadBalancer(name, false)
			require.NoError(t, err)

			switch change {
			case "ownership":
				require.NoError(t, nb.SetLoadBalancerExternalIDs(name, map[string]string{"owner": "new"}))
			case "backends":
				require.NoError(t, nb.LoadBalancerAddVip(name, releasedVIP, "10.0.0.3:8080"))
			case "unrelated VIP":
				require.NoError(t, nb.LoadBalancerAddVip(name, "10.96.0.11:80", backend))
			}
			before, err := nb.GetLoadBalancer(name, false)
			require.NoError(t, err)
			require.ErrorContains(t, nb.DeleteLoadBalancerVIPsIfUnchanged(observed, []string{releasedVIP}), "changed during VIP cleanup")
			after, err := nb.GetLoadBalancer(name, false)
			require.NoError(t, err)
			require.Equal(t, before, after)

			require.NoError(t, nb.DeleteLoadBalancerVIPsIfUnchanged(after, []string{releasedVIP}))
			remaining, err := nb.GetLoadBalancer(name, false)
			require.NoError(t, err)
			delete(before.Vips, releasedVIP)
			require.Equal(t, before.Vips, remaining.Vips)
		})
	}

	for _, change := range []string{"health check changed", "health check removed"} {
		t.Run(change, func(t *testing.T) {
			recorder := &transactionRecordingClient{Client: nb.Client}
			cleanup := &OVNNbClient{Database: table.NewDatabase(recorder, nb.Timeout, table.RetryPolicy{})}
			name := "test-delete-observed-vips-" + change
			require.NoError(t, nb.CreateLoadBalancer(name, "tcp"))
			require.NoError(t, nb.LoadBalancerAddVip(name, releasedVIP, backend))
			require.NoError(t, nb.LoadBalancerAddVip(name, otherVIP, backend))
			require.NoError(t, nb.AddLoadBalancerHealthCheck(name, releasedVIP, nil, nil))
			observed, hc, err := nb.GetLoadBalancerHealthCheck(name, releasedVIP, false)
			require.NoError(t, err)
			require.NotNil(t, hc)
			if change == "health check changed" {
				hc.Vip = otherVIP
				recorder.competingOps, err = nb.Where(hc).Update(hc, &hc.Vip)
				require.NoError(t, err)
			} else {
				require.NoError(t, nb.LoadBalancerDeleteHealthCheck(name, hc.UUID))
				require.Eventually(t, func() bool {
					lb, err := nb.GetLoadBalancer(name, false)
					return err == nil && len(lb.HealthCheck) == 0
				}, time.Second, 10*time.Millisecond)
			}

			err = cleanup.DeleteLoadBalancerVIPsIfUnchanged(observed, []string{releasedVIP})
			require.ErrorContains(t, err, "changed during VIP cleanup")
			if change == "health check removed" {
				require.ErrorIs(t, err, table.ErrNotFound)
			}
			current, err := nb.GetLoadBalancer(name, false)
			require.NoError(t, err)
			require.Contains(t, current.Vips, releasedVIP)
			require.NoError(t, nb.DeleteLoadBalancerVIPsIfUnchanged(current, []string{releasedVIP}))
			remaining, err := nb.GetLoadBalancer(name, false)
			require.NoError(t, err)
			require.Equal(t, map[string]string{otherVIP: backend}, remaining.Vips)
			if change == "health check changed" {
				require.Equal(t, []string{hc.UUID}, remaining.HealthCheck)
			} else {
				require.Empty(t, remaining.HealthCheck)
			}
		})
	}
}

func (suite *OvnClientTestSuite) testDeleteLoadBalancer() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-del-lb"

	err := nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	err = nbClient.DeleteLoadBalancer(lbName)
	require.NoError(t, err)

	_, err = nbClient.GetLoadBalancer(lbName, false)
	require.ErrorContains(t, err, "not found load balancer")
}

func (suite *OvnClientTestSuite) testGetLoadBalancer() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-get-lb"

	err := nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	t.Run("should return no err when found load balancer", func(t *testing.T) {
		t.Parallel()
		lr, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)
		require.Equal(t, lbName, lr.Name)
		require.NotEmpty(t, lr.UUID)
	})

	t.Run("should return err when not found load balancer", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.GetLoadBalancer("test-get-lb-non-existent", false)
		require.ErrorContains(t, err, "not found load balancer")
	})

	t.Run("no err when not found load balancer and ignoreNotFound is true", func(t *testing.T) {
		t.Parallel()
		_, err := nbClient.GetLoadBalancer("test-get-lr-non-existent", true)
		require.NoError(t, err)
	})
}

func (suite *OvnClientTestSuite) testListLoadBalancers() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbNamePrefix := "test-list-lbs"
	lbNames := make([]string, 0, 3)
	protocol := []string{"tcp", "udp"}

	for i := range 3 {
		for _, p := range protocol {
			lbName := fmt.Sprintf("%s-%s-%d", lbNamePrefix, p, i)
			err := nbClient.CreateLoadBalancer(lbName, p)
			require.NoError(t, err)

			lbNames = append(lbNames, lbName)
		}
	}

	t.Run("has no custom filter", func(t *testing.T) {
		t.Parallel()

		lbs, err := nbClient.ListLoadBalancers(nil)
		require.NoError(t, err)
		require.NotEmpty(t, lbs)

		newLbNames := make([]string, 0, 3)
		for _, lb := range lbs {
			if !strings.Contains(lb.Name, lbNamePrefix) {
				continue
			}
			newLbNames = append(newLbNames, lb.Name)
		}

		require.ElementsMatch(t, lbNames, newLbNames)
	})

	t.Run("has custom filter", func(t *testing.T) {
		t.Parallel()
		t.Run("filter by name", func(t *testing.T) {
			t.Parallel()

			except := lbNames[1:]

			lbs, err := nbClient.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
				return !slices.Contains(except, lb.Name)
			})
			require.NoError(t, err)
			require.NotEmpty(t, lbs)

			newLbNames := make([]string, 0, 3)
			for _, lb := range lbs {
				if !strings.Contains(lb.Name, lbNamePrefix) {
					continue
				}
				newLbNames = append(newLbNames, lb.Name)
			}

			require.ElementsMatch(t, lbNames[:1], newLbNames)
		})

		t.Run("filter by tcp protocol", func(t *testing.T) {
			t.Parallel()

			for _, p := range protocol {
				lbs, err := nbClient.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
					return *lb.Protocol == p
				})
				require.NoError(t, err)
				require.NotEmpty(t, lbs)

				for _, lb := range lbs {
					if !strings.Contains(lb.Name, lbNamePrefix) {
						continue
					}

					require.Equal(t, p, *lb.Protocol)
				}
			}
		})
	})
}

func (suite *OvnClientTestSuite) testDeleteLoadBalancerOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-del-lb-op"

	err := nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	t.Run("normal delete", func(t *testing.T) {
		t.Parallel()

		ops, err := nbClient.DeleteLoadBalancerOp(lbName)
		require.NoError(t, err)
		require.Len(t, ops, 1)

		require.Equal(t,
			ovsdb.Operation{
				Op:    ovsdb.OperationDelete,
				Table: ovnnb.LoadBalancerTable,
				Where: []ovsdb.Condition{
					{
						Column:   "_uuid",
						Function: ovsdb.ConditionEqual,
						Value: ovsdb.UUID{
							GoUUID: lb.UUID,
						},
					},
				},
			}, ops[0])
	})

	t.Run("return ops is empty when delete non-existent load balancer", func(t *testing.T) {
		t.Parallel()

		ops, err := nbClient.DeleteLoadBalancerOp(lbName + "-non-existent")
		require.NoError(t, err)
		require.Len(t, ops, 0)
	})

	t.Run("Create load balancer when multiple load balancer exist", func(t *testing.T) {
		t.Parallel()

		lbName := "test-delete-lb-op-duplicate"
		// create load balancer
		lb1 := &ovnnb.LoadBalancer{
			UUID:     ovsclient.NamedUUID(),
			Name:     lbName,
			Protocol: new(ovnnb.LoadBalancerProtocolTCP),
		}
		ops, err := nbClient.Create(lb1)
		require.NoError(t, err)
		require.NotNil(t, ops)
		err = nbClient.Transact("lb-add", ops)
		require.NoError(t, err)

		lb2 := &ovnnb.LoadBalancer{
			UUID:     ovsclient.NamedUUID(),
			Name:     lbName,
			Protocol: new(ovnnb.LoadBalancerProtocolTCP),
		}
		ops, err = nbClient.Create(lb2)
		require.NoError(t, err)
		require.NotNil(t, ops)
		err = nbClient.Transact("lb-add", ops)
		require.NoError(t, err)

		ops, err = nbClient.DeleteLoadBalancerOp(lbName)
		require.ErrorContains(t, err, "more than one load balancer with same name")
		require.Nil(t, ops)
	})
}

func (suite *OvnClientTestSuite) testSetLoadBalancerAffinityTimeout() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-set-lb-affinity-timeout"

	err := nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	oldOptions := make(map[string]string, 1)
	oldOptions["stateless"] = "true"
	lb.Options = oldOptions
	err = nbClient.UpdateLoadBalancer(lb, &lb.Options)
	require.NoError(t, err)

	expectedTimeout := 30
	t.Run("add new affinity timeout to load balancer options", func(t *testing.T) {
		err := nbClient.SetLoadBalancerAffinityTimeout(lbName, expectedTimeout)
		require.NoError(t, err)

		lb, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)

		require.Equal(t, lb.Options["affinity_timeout"], strconv.Itoa(expectedTimeout))
	})

	t.Run("add new affinityTimeout to load balancer options repeatedly", func(t *testing.T) {
		err := nbClient.SetLoadBalancerAffinityTimeout(lbName, expectedTimeout)
		require.NoError(t, err)

		lb, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)

		require.Equal(t, lb.Options["affinity_timeout"], strconv.Itoa(expectedTimeout))
	})

	t.Run("set loadbalancer affinity timeout when multiple load balancer exist",
		func(t *testing.T) {
			lbName := "test-set-lb-affinity"
			// create load balancer
			lb1 := &ovnnb.LoadBalancer{
				UUID:     ovsclient.NamedUUID(),
				Name:     lbName,
				Protocol: new(ovnnb.LoadBalancerProtocolTCP),
			}
			ops, err := nbClient.Create(lb1)
			require.NoError(t, err)
			require.NotNil(t, ops)
			err = nbClient.Transact("lb-add", ops)
			require.NoError(t, err)

			lb2 := &ovnnb.LoadBalancer{
				UUID:     ovsclient.NamedUUID(),
				Name:     lbName,
				Protocol: new(ovnnb.LoadBalancerProtocolTCP),
			}
			ops, err = nbClient.Create(lb2)
			require.NoError(t, err)
			require.NotNil(t, ops)
			err = nbClient.Transact("lb-add", ops)
			require.NoError(t, err)

			err = nbClient.SetLoadBalancerAffinityTimeout(lbName, expectedTimeout)
			require.ErrorContains(t, err, "more than one load balancer with same name")
		},
	)
}

func (suite *OvnClientTestSuite) testDeleteLoadBalancerAffinityTimeout() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-delete-affinity-timeout-lb"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.SetLoadBalancerAffinityTimeout(lbName, 42))
	require.NoError(t, nbClient.DeleteLoadBalancerAffinityTimeout(lbName))

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	_, ok := lb.Options["affinity_timeout"]
	require.False(t, ok)

	require.NoError(t, nbClient.DeleteLoadBalancerAffinityTimeout(lbName))
}

func (suite *OvnClientTestSuite) testSetLoadBalancerSelectionFields() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-set-lb-selection-fields"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.SetLoadBalancerSelectionFields(lbName, []string{"ip_src", "ipv6_src"}))

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"ip_src", "ipv6_src"}, lb.SelectionFields)
	require.NoError(t, nbClient.SetLoadBalancerSelectionFields(lbName, nil))
	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Empty(t, lb.SelectionFields)
}

func (suite *OvnClientTestSuite) testSetLoadBalancerDistributed() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-set-lb-distributed"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.SetLoadBalancerDistributed(lbName, true))

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, "true", lb.Options["distributed"])
	lb.Options["existing"] = "keep"
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.Options))
	require.NoError(t, nbClient.SetLoadBalancerDistributed(lbName, false))
	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	_, distributedSet := lb.Options["distributed"]
	require.False(t, distributedSet)
	require.Equal(t, "keep", lb.Options["existing"])
}

func (suite *OvnClientTestSuite) testSetLoadBalancerAddressFamily() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-set-lb-address-family"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.SetLoadBalancerAddressFamily(lbName, "ipv6"))

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, "ipv6", lb.Options["address-family"])
	lb.Options["existing"] = "keep"
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.Options))
	require.NoError(t, nbClient.SetLoadBalancerAddressFamily(lbName, "ipv4"))
	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, "ipv4", lb.Options["address-family"])
	require.Equal(t, "keep", lb.Options["existing"])
}

func (suite *OvnClientTestSuite) testSetLoadBalancerExternalIDs() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-set-lb-external-ids"
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	lb.ExternalIDs["existing"] = "keep"
	require.NoError(t, nbClient.UpdateLoadBalancer(lb, &lb.ExternalIDs))
	require.NoError(t, nbClient.SetLoadBalancerExternalIDs(lbName, map[string]string{"owner": "service"}))

	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, "kube-ovn", lb.ExternalIDs["vendor"])
	require.Equal(t, "keep", lb.ExternalIDs["existing"])
	require.Equal(t, "service", lb.ExternalIDs["owner"])
}

func (suite *OvnClientTestSuite) testReconcileChassisTemplateVariables() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	chassis := "test-chassis-template-reconcile"
	prefix := "kube_ovn_svc_test_"
	variables := map[string]string{prefix + "vip": "10.96.0.10"}
	require.NoError(t, nbClient.ReconcileChassisTemplateVariables(chassis, prefix, variables))

	var rows []ovnnb.ChassisTemplateVar
	require.Eventually(t, func() bool {
		rows = nil
		err := nbClient.Database.WhereCache(func(item *ovnnb.ChassisTemplateVar) bool {
			return item.Chassis == chassis
		}).List(t.Context(), &rows)
		return err == nil && len(rows) == 1 && maps.Equal(rows[0].Variables, variables)
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, util.CniTypeName, rows[0].ExternalIDs["vendor"])

	require.NoError(t, nbClient.ReconcileChassisTemplateVariables(chassis, "other_", map[string]string{"other_keep": "value"}))
	require.Eventually(t, func() bool {
		rows = nil
		err := nbClient.Database.WhereCache(func(item *ovnnb.ChassisTemplateVar) bool {
			return item.Chassis == chassis
		}).List(t.Context(), &rows)
		return err == nil && len(rows) == 1 && rows[0].Variables["other_keep"] == "value"
	}, time.Second, 10*time.Millisecond)

	variables = map[string]string{
		prefix + "vip":      "10.96.0.11",
		prefix + "backends": "10.0.0.2:8080",
	}
	require.NoError(t, nbClient.ReconcileChassisTemplateVariables(chassis, prefix, variables))
	require.Eventually(t, func() bool {
		rows = nil
		err := nbClient.Database.WhereCache(func(item *ovnnb.ChassisTemplateVar) bool {
			return item.Chassis == chassis
		}).List(t.Context(), &rows)
		return err == nil && len(rows) == 1 && maps.Equal(rows[0].Variables, map[string]string{
			prefix + "vip":      "10.96.0.11",
			prefix + "backends": "10.0.0.2:8080",
			"other_keep":        "value",
		})
	}, time.Second, 10*time.Millisecond)

	require.NoError(t, nbClient.ReconcileChassisTemplateVariables(chassis, prefix, nil))
	require.Eventually(t, func() bool {
		rows = nil
		err := nbClient.Database.WhereCache(func(item *ovnnb.ChassisTemplateVar) bool {
			return item.Chassis == chassis
		}).List(t.Context(), &rows)
		return err == nil && len(rows) == 1 && maps.Equal(rows[0].Variables, map[string]string{"other_keep": "value"})
	}, time.Second, 10*time.Millisecond)
}

func (suite *OvnClientTestSuite) testReconcileTemplateVIPAndChassisVariables() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	fixture := newTemplateVIPTransactionFixture(t, nbClient)
	beforeOld, err := nbClient.GetLoadBalancer(fixture.oldLB, false)
	require.NoError(t, err)
	beforeNew, err := nbClient.GetLoadBalancer(fixture.newLB, false)
	require.NoError(t, err)
	beforeVariables := templateVIPVariables(t, nbClient, fixture.variables[0].Chassis)
	interceptor := &templateVIPTransactionClient{Client: nbClient.Client, fail: true}
	transactionClient := &OVNNbClient{Database: table.NewDatabase(interceptor, nbClient.Timeout, table.RetryPolicy{})}

	err = transactionClient.ReconcileTemplateVIPAndChassisVariables(fixture.migrations, fixture.staleVIPs, fixture.variables)
	require.ErrorContains(t, err, "timed out")
	require.Len(t, interceptor.transactions, 1)
	requireTemplateVIPTransaction(t, interceptor.transactions[0])
	oldLB, err := nbClient.GetLoadBalancer(fixture.oldLB, false)
	require.NoError(t, err)
	require.Equal(t, beforeOld, oldLB)
	newLB, err := nbClient.GetLoadBalancer(fixture.newLB, false)
	require.NoError(t, err)
	require.Equal(t, beforeNew, newLB)
	require.Equal(t, beforeVariables, templateVIPVariables(t, nbClient, fixture.variables[0].Chassis))
	require.Empty(t, templateVIPVariables(t, nbClient, fixture.variables[1].Chassis))

	interceptor.fail = false
	require.NoError(t, transactionClient.ReconcileTemplateVIPAndChassisVariables(fixture.migrations, fixture.staleVIPs, fixture.variables))
	require.Len(t, interceptor.transactions, 2)
	requireTemplateVIPTransaction(t, interceptor.transactions[1])
	require.Eventually(t, func() bool {
		oldLB, err = nbClient.GetLoadBalancer(fixture.oldLB, false)
		if err != nil || len(oldLB.Vips) != 1 || len(oldLB.HealthCheck) != 0 {
			return false
		}
		newLB, err = nbClient.GetLoadBalancer(fixture.newLB, false)
		return err == nil && maps.Equal(newLB.Vips, fixture.desiredVIPs)
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, map[string]string{"10.96.0.31:90": "10.0.0.3:9090"}, oldLB.Vips)
	require.Equal(t, map[string]string{"10.0.0.3": "retained-port:10.0.0.254"}, oldLB.IPPortMappings)
	for _, migration := range fixture.migrations {
		require.NotContains(t, oldLB.ExternalIDs, localExternalVIPKeyPrefix+migration.OldVIP)
	}
	for index, reconciliation := range fixture.variables {
		expected := maps.Clone(reconciliation.Variables)
		if index == 0 {
			expected["other_keep"] = "value"
		}
		require.Eventually(t, func() bool {
			rows := templateVIPVariables(t, nbClient, reconciliation.Chassis)
			return len(rows) == 1 && maps.Equal(rows[0].Variables, expected)
		}, time.Second, 10*time.Millisecond)
	}
}

type templateVIPTransactionFixture struct {
	oldLB, newLB string
	migrations   []TemplateVIPMigration
	staleVIPs    []TemplateVIPDeletion
	variables    []ChassisTemplateVariableReconciliation
	desiredVIPs  map[string]string
}

func newTemplateVIPTransactionFixture(t *testing.T, nbClient *OVNNbClient) templateVIPTransactionFixture {
	t.Helper()
	const prefix = "kube_ovn_template_atomic_"
	fixture := templateVIPTransactionFixture{
		oldLB: "test-template-atomic-old", newLB: "test-template-atomic-new",
		desiredVIPs: make(map[string]string),
	}
	require.NoError(t, nbClient.CreateLoadBalancer(fixture.oldLB, "tcp"))
	require.NoError(t, nbClient.CreateLoadBalancer(fixture.newLB, "tcp"))
	oldLB, err := nbClient.GetLoadBalancer(fixture.oldLB, false)
	require.NoError(t, err)
	oldLB.Vips = map[string]string{"10.96.0.31:90": "10.0.0.3:9090"}
	oldLB.IPPortMappings = map[string]string{"10.0.0.2": "removed-port:10.0.0.254", "10.0.0.3": "retained-port:10.0.0.254"}
	variables := make(map[string]string)
	for _, port := range []string{"80", "81"} {
		vip := "10.96.0.30:" + port
		vipVariable, backendVariable := prefix+"vip_"+port, prefix+"backends_"+port
		oldLB.Vips[vip] = "10.0.0.2:8080,10.0.0.3:8080"
		oldLB.ExternalIDs[localExternalVIPKeyPrefix+vip] = "old-node-port"
		fixture.migrations = append(fixture.migrations, TemplateVIPMigration{
			LoadBalancer: fixture.newLB, VIP: "^" + vipVariable + ":" + port,
			Backends: []string{"^" + backendVariable}, OldVIP: vip, OldLoadBalancers: []string{fixture.oldLB},
		})
		fixture.desiredVIPs["^"+vipVariable+":"+port] = "^" + backendVariable
		variables[vipVariable], variables[backendVariable] = "10.96.0.30", "10.0.0.2:8080,10.0.0.3:8080"
	}
	require.NoError(t, nbClient.UpdateLoadBalancer(oldLB, &oldLB.Vips, &oldLB.IPPortMappings, &oldLB.ExternalIDs))
	for _, migration := range fixture.migrations {
		require.NoError(t, nbClient.AddLoadBalancerHealthCheck(fixture.oldLB, migration.OldVIP, nil, nil))
	}
	staleVIP := "^" + prefix + "stale:82"
	require.NoError(t, nbClient.LoadBalancerAddVip(fixture.newLB, staleVIP, "^"+prefix+"stale_backends"))
	fixture.staleVIPs = []TemplateVIPDeletion{{LoadBalancer: fixture.newLB, VIP: staleVIP}}
	for _, chassis := range []string{"test-template-atomic-existing", "test-template-atomic-new"} {
		fixture.variables = append(fixture.variables, ChassisTemplateVariableReconciliation{Chassis: chassis, Prefix: prefix, Variables: variables})
	}
	require.NoError(t, nbClient.ReconcileChassisTemplateVariables(fixture.variables[0].Chassis, "", map[string]string{
		prefix + "vip_80": "10.96.0.99", prefix + "stale": "old", "other_keep": "value",
	}))
	return fixture
}

type templateVIPTransactionClient struct {
	*table.Client
	fail         bool
	transactions [][]ovsdb.Operation
}

func (c *templateVIPTransactionClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transactions = append(c.transactions, slices.Clone(ops))
	if c.fail {
		// A final unsatisfied wait rejects the transaction after all writes.
		ops = append(slices.Clone(ops), ovsdb.Operation{
			Op: ovsdb.OperationWait, Table: ovnnb.ChassisTemplateVarTable,
			Timeout: new(0), Until: "==", Columns: []string{"chassis"},
			Where: []ovsdb.Condition{ovsdb.NewCondition("chassis", ovsdb.ConditionEqual, "test-template-atomic-missing")},
			Rows:  []ovsdb.Row{{"chassis": "test-template-atomic-missing"}},
		})
	}
	return c.TransactResults(ctx, ops...)
}

func requireTemplateVIPTransaction(t *testing.T, ops []ovsdb.Operation) {
	t.Helper()
	var tables []string
	for _, op := range ops {
		tables = append(tables, op.Table)
	}
	require.Contains(t, tables, ovnnb.LoadBalancerTable)
	require.Contains(t, tables, ovnnb.ChassisTemplateVarTable)
}

func templateVIPVariables(t *testing.T, nbClient *OVNNbClient, chassis string) []ovnnb.ChassisTemplateVar {
	t.Helper()
	var rows []ovnnb.ChassisTemplateVar
	require.NoError(t, nbClient.WhereCache(func(row *ovnnb.ChassisTemplateVar) bool {
		return row.Chassis == chassis
	}).List(t.Context(), &rows))
	return rows
}

func (suite *OvnClientTestSuite) testDeleteChassisTemplateVariables() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	row := &ovnnb.ChassisTemplateVar{
		UUID:    ovsclient.NamedUUID(),
		Chassis: "test-chassis-template-cleanup",
		Variables: map[string]string{
			"kube_ovn_svc_active_vip":   "10.96.0.10",
			"kube_ovn_svc_orphan_vip":   "10.96.0.11",
			"other_controller_variable": "keep",
		},
	}
	ops, err := nbClient.Create(row)
	require.NoError(t, err)
	require.NoError(t, nbClient.Transact("chassis-template-var-add", ops))
	require.Eventually(t, func() bool {
		var rows []ovnnb.ChassisTemplateVar
		err := nbClient.Database.WhereCache(func(item *ovnnb.ChassisTemplateVar) bool {
			return item.Chassis == row.Chassis
		}).List(t.Context(), &rows)
		return err == nil && len(rows) == 1
	}, time.Second, 10*time.Millisecond)
	require.NoError(t, nbClient.DeleteChassisTemplateVariables(func(name string) bool {
		return name == "kube_ovn_svc_orphan_vip"
	}))

	var rows []ovnnb.ChassisTemplateVar
	require.Eventually(t, func() bool {
		rows = nil
		err = nbClient.Database.WhereCache(func(item *ovnnb.ChassisTemplateVar) bool {
			return item.Chassis == row.Chassis
		}).List(t.Context(), &rows)
		return err == nil && len(rows) == 1 && maps.Equal(rows[0].Variables, map[string]string{
			"kube_ovn_svc_active_vip":   "10.96.0.10",
			"other_controller_variable": "keep",
		})
	}, time.Second, 10*time.Millisecond)
}

func (suite *OvnClientTestSuite) testSetLoadBalancerCtFlush() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-set-lb-ct-flush"

	err := nbClient.CreateLoadBalancer(lbName, "udp")
	require.NoError(t, err)

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	oldOptions := make(map[string]string, 1)
	oldOptions["affinity_timeout"] = "30"
	lb.Options = oldOptions
	err = nbClient.UpdateLoadBalancer(lb, &lb.Options)
	require.NoError(t, err)

	t.Run("set ct_flush to true", func(t *testing.T) {
		err := nbClient.SetLoadBalancerCtFlush(lbName, true)
		require.NoError(t, err)

		lb, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)

		require.Equal(t, "true", lb.Options["ct_flush"])
		require.Equal(t, "30", lb.Options["affinity_timeout"])
	})

	t.Run("set ct_flush to true repeatedly", func(t *testing.T) {
		err := nbClient.SetLoadBalancerCtFlush(lbName, true)
		require.NoError(t, err)

		lb, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)

		require.Equal(t, "true", lb.Options["ct_flush"])
	})

	t.Run("set ct_flush to false", func(t *testing.T) {
		err := nbClient.SetLoadBalancerCtFlush(lbName, false)
		require.NoError(t, err)

		lb, err := nbClient.GetLoadBalancer(lbName, false)
		require.NoError(t, err)

		require.Equal(t, "false", lb.Options["ct_flush"])
	})

	t.Run("set ct_flush when multiple load balancer exist",
		func(t *testing.T) {
			lbName := "test-set-lb-ct-flush-dup"

			lb1 := &ovnnb.LoadBalancer{
				UUID:     ovsclient.NamedUUID(),
				Name:     lbName,
				Protocol: new(ovnnb.LoadBalancerProtocolUDP),
			}
			ops, err := nbClient.Create(lb1)
			require.NoError(t, err)
			require.NotNil(t, ops)
			err = nbClient.Transact("lb-add", ops)
			require.NoError(t, err)

			lb2 := &ovnnb.LoadBalancer{
				UUID:     ovsclient.NamedUUID(),
				Name:     lbName,
				Protocol: new(ovnnb.LoadBalancerProtocolUDP),
			}
			ops, err = nbClient.Create(lb2)
			require.NoError(t, err)
			require.NotNil(t, ops)
			err = nbClient.Transact("lb-add", ops)
			require.NoError(t, err)

			err = nbClient.SetLoadBalancerCtFlush(lbName, true)
			require.ErrorContains(t, err, "more than one load balancer with same name")
		},
	)
}

func (suite *OvnClientTestSuite) testLoadBalancerAddVip() {
	t := suite.T()
	t.Parallel()

	var (
		nbClient           = suite.ovnNBClient
		lbName             = "test-lb-add-vip"
		vips, expectedVips map[string]string
		lb                 *ovnnb.LoadBalancer
		err                error
	)

	err = nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	_, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	vips = map[string]string{
		"10.96.0.2:443":           "192.168.20.3:6443",
		"10.96.0.3:443":           "",
		"[fd00:10:96::3]:443":     "",
		"10.107.43.237:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
		"[fd00:10:96::e82f]:8080": "[fc00::af4:a]:8080,[fc00::af4:b]:8080,[fc00::af4:c]:8080",
	}
	expectedVips = make(map[string]string, len(vips))

	t.Run("add new vips to load balancer",
		func(t *testing.T) {
			for vip, backends := range vips {
				err = nbClient.LoadBalancerAddVip(lbName, vip, strings.Split(backends, ",")...)
				require.NoError(t, err)

				expectedVips[vip] = backends
			}

			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)

			require.Equal(t, lb.Vips, expectedVips)
		},
	)

	vips = map[string]string{
		"10.96.0.2:443":   "192.168.20.3:6443,192.168.20.4:6443",
		"10.96.0.112:143": "192.168.120.3:6443,192.168.120.4:6443",
	}

	t.Run("add new vips to load balancer repeatedly",
		func(t *testing.T) {
			for vip, backends := range vips {
				err := nbClient.LoadBalancerAddVip(lbName, vip, strings.Split(backends, ",")...)
				require.NoError(t, err)

				expectedVips[vip] = backends
			}

			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)

			require.Equal(t, lb.Vips, expectedVips)
		},
	)

	t.Run("add new vips to non-exist load balancer",
		func(t *testing.T) {
			err := nbClient.LoadBalancerAddVip("non-exist-lb", "10.96.0.2:443", "192.168.20.3:6443")
			require.ErrorContains(t, err, "not found load balancer")
		},
	)
}

func (suite *OvnClientTestSuite) testLoadBalancerAddHealthCheck() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient

	t.Run("add health check to load balancer",
		func(t *testing.T) {
			lbName := "test-add-hc-lb"
			vips := map[string]string{
				"10.96.0.5:443":           "192.168.20.3:6443",
				"10.107.43.241:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
				"[fd00:10:96::e86f]:8080": "[fc00::af4:a]:8080,[fc00::af4:b]:8080,[fc00::af4:c]:8080",
			}
			// create load balancer
			err := nbClient.CreateLoadBalancer(lbName, "tcp")
			require.NoError(t, err)
			for vip, backends := range vips {
				backends := strings.Split(backends, ",")
				mappings := make(map[string]string)
				for _, backend := range backends {
					host, _, err := net.SplitHostPort(backend)
					require.NoError(t, err)
					mappings[host] = host
				}

				err := nbClient.LoadBalancerAddVip(lbName, vip, backends...)
				require.NoError(t, err)

				ignoreHealthCheck := false
				err = nbClient.LoadBalancerAddHealthCheck(lbName, vip, ignoreHealthCheck, mappings, nil, nil)
				require.NoError(t, err)

				lb, err := nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)
				require.NotNil(t, lb.HealthCheck)
			}
		},
	)

	t.Run("create load balancer when multiple load balancer exist",
		func(t *testing.T) {
			lbName := "test-create-lb-duplicate"
			// create load balancer
			lb1 := &ovnnb.LoadBalancer{
				UUID:     ovsclient.NamedUUID(),
				Name:     lbName,
				Protocol: new(ovnnb.LoadBalancerProtocolTCP),
			}
			ops, err := nbClient.Create(lb1)
			require.NoError(t, err)
			require.NotNil(t, ops)
			err = nbClient.Transact("lb-add", ops)
			require.NoError(t, err)

			lb2 := &ovnnb.LoadBalancer{
				UUID:     ovsclient.NamedUUID(),
				Name:     lbName,
				Protocol: new(ovnnb.LoadBalancerProtocolTCP),
			}
			ops, err = nbClient.Create(lb2)
			require.NoError(t, err)
			require.NotNil(t, ops)
			err = nbClient.Transact("lb-add", ops)
			require.NoError(t, err)

			// pre-existing duplicates must not make the creation fail, nor be added to
			err = nbClient.CreateLoadBalancer(lbName, "tcp")
			require.NoError(t, err)

			lbs, err := nbClient.ListLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
				return lb.Name == lbName
			})
			require.NoError(t, err)
			require.Len(t, lbs, 2)
		},
	)
}

func (suite *OvnClientTestSuite) testLoadBalancerDeleteVip() {
	t := suite.T()
	t.Parallel()

	const markedVIP = "10.96.0.3:443"

	var (
		nbClient    = suite.ovnNBClient
		lbName      = "test-lb-del-vip"
		vips        map[string]string
		deletedVips []string
		lb          *ovnnb.LoadBalancer
		err         error
	)

	err = nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	_, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	vips = map[string]string{
		"10.96.0.3:443":           "192.168.20.3:6443",
		"10.107.43.239:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
		"[fd00:10:96::e84f]:8080": "[fc00::af4:a]:8080,[fc00::af4:b]:8080,[fc00::af4:c]:8080",
	}
	ignoreHealthCheck := true
	for vip, backends := range vips {
		err = nbClient.LoadBalancerAddVip(lbName, vip, strings.Split(backends, ",")...)
		require.NoError(t, err)
	}
	require.NoError(t, nbClient.LoadBalancerAddIPPortMapping(lbName, markedVIP, map[string]string{"192.168.20.3": "backend.default"}))
	require.NoError(t, nbClient.SetLoadBalancerVIPExternalTrafficLocal(lbName, markedVIP, "node-worker-1"))
	deletedVips = []string{
		markedVIP,
		"[fd00:10:96::e84f]:8080",
		"10.96.0.100:1443", // non-existent vip
	}

	for _, vip := range deletedVips {
		err = nbClient.LoadBalancerDeleteVip(lbName, vip, ignoreHealthCheck)
		require.NoError(t, err)
		delete(vips, vip)
	}

	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, vips, lb.Vips)
	require.NotContains(t, lb.ExternalIDs, localExternalVIPKeyPrefix+markedVIP)
	require.NotContains(t, lb.IPPortMappings, "192.168.20.3")

	err = nbClient.LoadBalancerAddHealthCheck(lbName, "10.107.43.239:8080", false, nil, nil, nil)
	require.NoError(t, err)

	err = nbClient.LoadBalancerDeleteVip(lbName, "10.107.43.239:8080", false)
	require.NoError(t, err)

	// delete vip when lb.Vips is empty
	err = nbClient.LoadBalancerDeleteVip(lbName, "10.107.43.239:8080", false)
	require.NoError(t, err)

	// delete vip when multiple load balancer exist
	lbName = "test-delete-lb-vip"
	lb1 := &ovnnb.LoadBalancer{
		UUID:     ovsclient.NamedUUID(),
		Name:     lbName,
		Protocol: new(ovnnb.LoadBalancerProtocolTCP),
	}
	ops, err := nbClient.Create(lb1)
	require.NoError(t, err)
	require.NotNil(t, ops)
	err = nbClient.Transact("lb-add", ops)
	require.NoError(t, err)

	lb2 := &ovnnb.LoadBalancer{
		UUID:     ovsclient.NamedUUID(),
		Name:     lbName,
		Protocol: new(ovnnb.LoadBalancerProtocolTCP),
	}
	ops, err = nbClient.Create(lb2)
	require.NoError(t, err)
	require.NotNil(t, ops)
	err = nbClient.Transact("lb-add", ops)
	require.NoError(t, err)

	err = nbClient.LoadBalancerDeleteVip(lbName, "10.107.43.239:8080", ignoreHealthCheck)
	require.ErrorContains(t, err, "more than one load balancer with same name")
}

func (suite *OvnClientTestSuite) testLoadBalancerMigrateVIP() {
	t := suite.T()
	t.Parallel()

	const (
		oldLBName = "test-lb-migrate-vip-old"
		newLBName = "test-lb-migrate-vip-new"
		lsName    = "test-lb-migrate-vip-ls"
		oldVIP    = "10.96.0.20:80"
		newVIP    = "^service_vip:80"
		backend   = "10.0.0.2:8080"
	)
	nbClient := suite.ovnNBClient
	require.NoError(t, nbClient.CreateLoadBalancer(oldLBName, "tcp"))
	require.NoError(t, nbClient.CreateLoadBalancer(newLBName, "tcp"))
	require.NoError(t, nbClient.CreateBareLogicalSwitch(lsName))
	require.NoError(t, nbClient.LoadBalancerAddVip(oldLBName, oldVIP, backend))
	require.NoError(t, nbClient.LoadBalancerAddHealthCheck(oldLBName, oldVIP, false, map[string]string{"10.0.0.2": "backend.default"}, nil, nil))

	require.NoError(t, nbClient.LoadBalancerMigrateVIPWithAttachmentsAndHealthCheck(
		newLBName,
		newVIP,
		[]string{"^service_backends"},
		oldVIP,
		[]string{oldLBName},
		[]LoadBalancerAttachment{{LogicalSwitch: lsName, Operation: ovsdb.MutateOperationInsert}},
		map[string]string{"10.0.0.2": "backend.default"},
		false,
		nil,
		nil,
	))

	oldLB, err := nbClient.GetLoadBalancer(oldLBName, false)
	require.NoError(t, err)
	require.NotContains(t, oldLB.Vips, oldVIP)
	require.NotContains(t, oldLB.IPPortMappings, "10.0.0.2")
	require.Empty(t, oldLB.HealthCheck)

	newLB, err := nbClient.GetLoadBalancer(newLBName, false)
	require.NoError(t, err)
	require.Equal(t, "^service_backends", newLB.Vips[newVIP])
	require.Equal(t, map[string]string{"10.0.0.2": "backend.default"}, newLB.IPPortMappings)
	require.Len(t, newLB.HealthCheck, 1)

	ls, err := nbClient.GetLogicalSwitch(lsName, false)
	require.NoError(t, err)
	require.Contains(t, ls.LoadBalancer, newLB.UUID)
}

func (suite *OvnClientTestSuite) testLoadBalancerMigrateVIPClearsEmptyMapping() {
	t := suite.T()
	t.Parallel()

	const (
		lbName        = "test-lb-migrate-vip-clear-mapping"
		vip           = "10.96.0.21:80"
		otherVIP      = "10.96.0.22:80"
		backend       = "10.0.0.3:8080"
		sharedBackend = "10.0.0.4:8080"
	)
	nbClient := suite.ovnNBClient
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.LoadBalancerAddVip(lbName, vip, backend, sharedBackend))
	require.NoError(t, nbClient.LoadBalancerAddVip(lbName, otherVIP, sharedBackend))
	require.NoError(t, nbClient.LoadBalancerUpdateIPPortMapping(lbName, vip, map[string]string{
		"10.0.0.3": "backend.default",
		"10.0.0.4": "shared.default",
	}))

	// Cluster mode has no distributed backend mapping. Reconcile must still
	// clear a mapping left behind when the VIP previously used Local mode.
	require.NoError(t, nbClient.LoadBalancerMigrateVIPWithAttachmentsAndHealthCheck(
		lbName, vip, []string{backend}, vip, nil, nil, nil, true, nil, nil,
	))

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"10.0.0.4": "shared.default"}, lb.IPPortMappings)
}

func (suite *OvnClientTestSuite) testSetLoadBalancerVIPExternalTrafficLocal() {
	t := suite.T()
	t.Parallel()

	const (
		lbName = "test-lb-external-vip-marker"
		vipA   = "10.96.0.100:80"
		vipB   = "10.96.0.101:80"
	)

	nbClient := suite.ovnNBClient
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.SetLoadBalancerVIPExternalTrafficLocal(lbName, vipA, "node-worker-1"))
	require.NoError(t, nbClient.SetLoadBalancerVIPExternalTrafficLocal(lbName, vipB, "node-worker-2"))

	lb, err := nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, util.CniTypeName, lb.ExternalIDs["vendor"])
	require.Equal(t, "node-worker-1", lb.ExternalIDs[localExternalVIPKeyPrefix+vipA])
	require.Equal(t, "node-worker-2", lb.ExternalIDs[localExternalVIPKeyPrefix+vipB])

	require.NoError(t, nbClient.SetLoadBalancerVIPExternalTrafficLocal(lbName, vipA, "node-worker-1"))
	require.NoError(t, nbClient.SetLoadBalancerVIPExternalTrafficLocal(lbName, vipA, "node-worker-3"))

	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Equal(t, "node-worker-3", lb.ExternalIDs[localExternalVIPKeyPrefix+vipA])
	require.Equal(t, "node-worker-2", lb.ExternalIDs[localExternalVIPKeyPrefix+vipB])

	require.NoError(t, nbClient.SetLoadBalancerVIPExternalTrafficLocal(lbName, vipA, ""))

	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	_, exists := lb.ExternalIDs[localExternalVIPKeyPrefix+vipA]
	require.False(t, exists)
	require.Equal(t, "node-worker-2", lb.ExternalIDs[localExternalVIPKeyPrefix+vipB])
	require.Equal(t, util.CniTypeName, lb.ExternalIDs["vendor"])
}

func (suite *OvnClientTestSuite) testLoadBalancerAddIPPortMapping() {
	t := suite.T()
	t.Parallel()

	var (
		nbClient       = suite.ovnNBClient
		lbName         = "test-lb-add-ip-port-mapping"
		vips, mappings map[string]string
		lb             *ovnnb.LoadBalancer
		err            error
	)

	err = nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	_, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	vips = map[string]string{
		"10.96.0.4:443":           "192.168.20.3:6443",
		"10.107.43.240:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
		"[fd00:10:96::e85f]:8080": "[fc00::af4:a]:8080,[fc00::af4:b]:8080,[fc00::af4:c]:8080",
	}
	t.Run("add new ip port mappings to load balancer",
		func(t *testing.T) {
			for vip, backends := range vips {
				var (
					list []string
					host string
				)
				list = strings.Split(backends, ",")
				mappings = make(map[string]string)

				for _, backend := range list {
					host, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					mappings[host] = host
				}
				err = nbClient.LoadBalancerAddVip(lbName, vip, list...)
				require.NoError(t, err)

				err = nbClient.LoadBalancerAddIPPortMapping(lbName, vip, mappings)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.Contains(t, lb.IPPortMappings, backend)
				}
			}
		},
	)

	vips = map[string]string{
		"10.96.0.4:443":   "192.168.20.3:6443,192.168.20.4:6443",
		"10.96.0.112:143": "192.168.120.3:6443,192.168.120.4:6443",
	}
	t.Run("add new ip port mappings to load balancer repeatedly",
		func(t *testing.T) {
			for vip, backends := range vips {
				var (
					list []string
					host string
				)
				list = strings.Split(backends, ",")
				mappings = make(map[string]string)

				for _, backend := range list {
					host, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					mappings[host] = host
				}
				err = nbClient.LoadBalancerAddVip(lbName, vip, list...)
				require.NoError(t, err)

				err = nbClient.LoadBalancerAddIPPortMapping(lbName, vip, mappings)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.Contains(t, lb.IPPortMappings, backend)
				}
			}
		},
	)

	t.Run("add nil port mappings to load balancer",
		func(t *testing.T) {
			err = nbClient.LoadBalancerAddIPPortMapping(lbName, "", nil)
			require.NoError(t, err)
		},
	)
}

func (suite *OvnClientTestSuite) testLoadBalancerDeleteIPPortMapping() {
	t := suite.T()
	t.Parallel()

	var (
		nbClient       = suite.ovnNBClient
		lbName         = "test-lb-del-ip-port-mapping"
		vips, mappings map[string]string
		lb             *ovnnb.LoadBalancer
		err            error
	)

	err = nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	_, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	vips = map[string]string{
		"10.96.0.5:443":           "192.168.20.3:6443",
		"10.107.43.241:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
		"[fd00:10:96::e86f]:8080": "[fc00::af4:a]:8080,[fc00::af4:b]:8080,[fc00::af4:c]:8080",
	}
	t.Run("delete ip port mappings from load balancer",
		func(t *testing.T) {
			for vip, backends := range vips {
				var (
					list        []string
					vhost, host string
				)
				list = strings.Split(backends, ",")
				mappings = make(map[string]string)

				for _, backend := range list {
					host, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					mappings[host] = host
				}

				vhost, _, err = net.SplitHostPort(vip)
				require.NoError(t, err)
				err = nbClient.LoadBalancerAddVip(lbName, vhost, strings.Split(backends, ",")...)
				require.NoError(t, err)

				err = nbClient.LoadBalancerAddIPPortMapping(lbName, vhost, mappings)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.Contains(t, lb.IPPortMappings, backend)
				}

				err = nbClient.LoadBalancerDeleteIPPortMapping(lbName, vhost)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.NotContains(t, lb.IPPortMappings, backend)
				}

				err = nbClient.LoadBalancerAddIPPortMapping(lbName, vhost, mappings)
				require.NoError(t, err)
			}
		},
	)

	vips = map[string]string{
		"10.96.0.5:443":   "192.168.20.3:6443,192.168.20.4:6443",
		"10.96.0.112:143": "192.168.120.3:6443,192.168.120.4:6443",
	}
	t.Run("delete ip port mappings from load balancer repeatedly",
		func(t *testing.T) {
			for vip, backends := range vips {
				var (
					list        []string
					vhost, host string
				)
				list = strings.Split(backends, ",")
				mappings = make(map[string]string)

				for _, backend := range list {
					host, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					mappings[host] = host
				}

				vhost, _, err = net.SplitHostPort(vip)
				require.NoError(t, err)
				err = nbClient.LoadBalancerAddVip(lbName, vhost, list...)
				require.NoError(t, err)

				err = nbClient.LoadBalancerAddIPPortMapping(lbName, vhost, mappings)
				require.NoError(t, err)

				err = nbClient.LoadBalancerDeleteIPPortMapping(lbName, vhost)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.NotContains(t, lb.IPPortMappings, backend)
				}
			}
		},
	)

	vips = map[string]string{
		"[fd00:10:96::e86f]:8080": "[fc00::af4:a]:8080,[fc00::af4:b]:8080,[fc00::af4:c]:8080",
	}
	t.Run("delete ip port mappings from load balancer repeatedly",
		func(t *testing.T) {
			for vip, backends := range vips {
				var (
					list        []string
					vhost, host string
				)
				list = strings.Split(backends, ",")
				mappings = make(map[string]string)

				for _, backend := range list {
					host, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					mappings[host] = host
				}

				vhost, _, err = net.SplitHostPort(vip)
				require.NoError(t, err)
				err = nbClient.LoadBalancerAddVip(lbName, vhost, list...)
				require.NoError(t, err)

				err = nbClient.LoadBalancerAddIPPortMapping(lbName, vhost, mappings)
				require.NoError(t, err)

				err = nbClient.LoadBalancerDeleteIPPortMapping(lbName, vhost)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.NotContains(t, lb.IPPortMappings, backend)
				}
			}
		},
	)
}

func (suite *OvnClientTestSuite) testLoadBalancerWithHealthCheck() {
	t := suite.T()
	t.Parallel()

	var (
		nbClient       = suite.ovnNBClient
		lbName         = "test-lb-with-health-check"
		vips, mappings map[string]string
		lb             *ovnnb.LoadBalancer
		lbhc           *ovnnb.LoadBalancerHealthCheck
		lbhcID, vip    string
		err            error
	)

	err = nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	_, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)

	vips = map[string]string{
		"10.96.0.6:443":           "192.168.20.3:6443",
		"10.107.43.242:8080":      "10.244.0.15:8080,10.244.0.16:8080,10.244.0.17:8080",
		"[fd00:10:96::e87f]:8080": "[fc00::af4:a]:8080,[fc00::af4:b]:8080,[fc00::af4:c]:8080",
	}
	t.Run("add ip port mappings from load balancer",
		func(t *testing.T) {
			for vip, backends := range vips {
				var (
					list []string
					host string
				)
				list = strings.Split(backends, ",")
				mappings = make(map[string]string)

				for _, backend := range list {
					host, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					mappings[host] = host
				}
				err = nbClient.LoadBalancerAddVip(lbName, vip, list...)
				require.NoError(t, err)

				err = nbClient.LoadBalancerAddIPPortMapping(lbName, vip, mappings)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.Contains(t, lb.IPPortMappings, backend)
				}
			}
		},
	)

	vips = map[string]string{
		"10.96.0.6:443": "192.168.20.4:6443",
	}
	t.Run("update ip port mappings from load balancer repeatedly",
		func(t *testing.T) {
			for vip, backends := range vips {
				var (
					list []string
					host string
				)
				list = strings.Split(backends, ",")
				mappings = make(map[string]string)

				for _, backend := range list {
					host, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					mappings[host] = host
				}

				err = nbClient.LoadBalancerUpdateIPPortMapping(lbName, vip, mappings)
				require.NoError(t, err)

				lb, err = nbClient.GetLoadBalancer(lbName, false)
				require.NoError(t, err)

				for _, backend := range list {
					backend, _, err = net.SplitHostPort(backend)
					require.NoError(t, err)

					require.Contains(t, lb.IPPortMappings, backend)
				}
			}
		},
	)

	// Test updating ip port mappings when LSPs change (e.g., pods/VMs cycled with same IPs)
	t.Run("update ip port mappings when LSPs change for same IPs",
		func(t *testing.T) {
			vipTest := "10.96.0.7:8080"
			backend1 := "192.168.30.10:8080"
			backend2 := "192.168.30.11:8080"

			// Add VIP with backends
			err = nbClient.LoadBalancerAddVip(lbName, vipTest, backend1, backend2)
			require.NoError(t, err)

			// Initial ip_port_mappings with LSP names
			host1, _, err := net.SplitHostPort(backend1)
			require.NoError(t, err)
			host2, _, err := net.SplitHostPort(backend2)
			require.NoError(t, err)

			initialMappings := map[string]string{
				host1: "pod1.ns1.ovn:169.254.169.5",
				host2: "pod2.ns1.ovn:169.254.169.5",
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(lbName, vipTest, initialMappings)
			require.NoError(t, err)

			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.Equal(t, initialMappings[host1], lb.IPPortMappings[host1])
			require.Equal(t, initialMappings[host2], lb.IPPortMappings[host2])

			// Now simulate backends being cycled: same IPs but different LSPs
			updatedMappings := map[string]string{
				host1: "pod1-new.ns1.ovn:169.254.169.5", // Different LSP name
				host2: "pod2-new.ns1.ovn:169.254.169.5", // Different LSP name
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(lbName, vipTest, updatedMappings)
			require.NoError(t, err)

			// Verify that the old LSP references are gone and new ones are present
			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.Equal(t, updatedMappings[host1], lb.IPPortMappings[host1], "LSP should be updated for host1")
			require.Equal(t, updatedMappings[host2], lb.IPPortMappings[host2], "LSP should be updated for host2")

			// Ensure old LSP values are not present anywhere in the mappings
			for _, value := range lb.IPPortMappings {
				require.NotEqual(t, initialMappings[host1], value, "Old LSP value for host1 should not be present")
				require.NotEqual(t, initialMappings[host2], value, "Old LSP value for host2 should not be present")
			}
		},
	)

	// Test updating when some mappings stay the same and some change
	t.Run("update ip port mappings with partial changes",
		func(t *testing.T) {
			vipTest := "10.96.0.8:9090"
			backend1 := "192.168.40.10:9090"
			backend2 := "192.168.40.11:9090"
			backend3 := "192.168.40.12:9090"

			// Add VIP with backends
			err = nbClient.LoadBalancerAddVip(lbName, vipTest, backend1, backend2, backend3)
			require.NoError(t, err)

			host1, _, err := net.SplitHostPort(backend1)
			require.NoError(t, err)
			host2, _, err := net.SplitHostPort(backend2)
			require.NoError(t, err)
			host3, _, err := net.SplitHostPort(backend3)
			require.NoError(t, err)

			// Initial mappings
			initialMappings := map[string]string{
				host1: "vm1.ns2.ovn:169.254.169.5",
				host2: "vm2.ns2.ovn:169.254.169.5",
				host3: "vm3.ns2.ovn:169.254.169.5",
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(lbName, vipTest, initialMappings)
			require.NoError(t, err)

			// Update: host1 and host3 change LSPs, host2 stays the same
			partialUpdateMappings := map[string]string{
				host1: "vm1-new.ns2.ovn:169.254.169.5", // Changed
				host2: "vm2.ns2.ovn:169.254.169.5",     // Same
				host3: "vm3-new.ns2.ovn:169.254.169.5", // Changed
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(lbName, vipTest, partialUpdateMappings)
			require.NoError(t, err)

			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)

			// Verify all mappings are correct
			require.Equal(t, partialUpdateMappings[host1], lb.IPPortMappings[host1])
			require.Equal(t, partialUpdateMappings[host2], lb.IPPortMappings[host2])
			require.Equal(t, partialUpdateMappings[host3], lb.IPPortMappings[host3])
		},
	)

	// Test removing backends (simulating pod deletion)
	t.Run("update ip port mappings when backends are removed",
		func(t *testing.T) {
			// Create a dedicated load balancer for this test to avoid interference
			testLbName := "test-lb-orphan-cleanup"
			err := nbClient.CreateLoadBalancer(testLbName, "tcp")
			require.NoError(t, err)
			t.Cleanup(func() {
				err := nbClient.DeleteLoadBalancer(testLbName)
				require.NoError(t, err)
			})

			vipTest := "10.96.0.9:3000"
			backend1 := "192.168.50.10:3000"
			backend2 := "192.168.50.11:3000"
			backend3 := "192.168.50.12:3000"

			// Add VIP with 3 backends
			err = nbClient.LoadBalancerAddVip(testLbName, vipTest, backend1, backend2, backend3)
			require.NoError(t, err)

			host1, _, err := net.SplitHostPort(backend1)
			require.NoError(t, err)
			host2, _, err := net.SplitHostPort(backend2)
			require.NoError(t, err)
			host3, _, err := net.SplitHostPort(backend3)
			require.NoError(t, err)

			// Initial mappings for all 3 backends
			initialMappings := map[string]string{
				host1: "pod1.ns3.ovn:169.254.169.5",
				host2: "pod2.ns3.ovn:169.254.169.5",
				host3: "pod3.ns3.ovn:169.254.169.5",
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(testLbName, vipTest, initialMappings)
			require.NoError(t, err)

			lb, err := nbClient.GetLoadBalancer(testLbName, false)
			require.NoError(t, err)
			// Verify initial mappings are present
			require.Contains(t, lb.IPPortMappings, host1)
			require.Contains(t, lb.IPPortMappings, host2)
			require.Contains(t, lb.IPPortMappings, host3)

			// Simulate backend2 (pod2) being deleted - update VIP with only 2 backends
			err = nbClient.LoadBalancerAddVip(testLbName, vipTest, backend1, backend3)
			require.NoError(t, err)

			// Update mappings - only include remaining backends
			updatedMappings := map[string]string{
				host1: "pod1.ns3.ovn:169.254.169.5",
				host3: "pod3.ns3.ovn:169.254.169.5",
				// host2 is intentionally omitted (pod deleted)
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(testLbName, vipTest, updatedMappings)
			require.NoError(t, err)

			// Verify that host2's mapping was removed (orphan cleanup)
			lb, err = nbClient.GetLoadBalancer(testLbName, false)
			require.NoError(t, err)
			require.Contains(t, lb.IPPortMappings, host1, "host1 should still be present")
			require.Contains(t, lb.IPPortMappings, host3, "host3 should still be present")
			require.NotContains(t, lb.IPPortMappings, host2, "host2 should be removed (orphaned)")
		},
	)

	// Test that shared backends across multiple VIPs are not removed
	t.Run("update ip port mappings does not remove shared backends",
		func(t *testing.T) {
			vipTest1 := "10.96.0.10:4000"
			vipTest2 := "10.96.0.11:4000"
			backend1 := "192.168.60.10:4000"
			backend2 := "192.168.60.11:4000"
			sharedBackend := "192.168.60.12:4000"

			// Add VIP1 with backends 1 and shared
			err = nbClient.LoadBalancerAddVip(lbName, vipTest1, backend1, sharedBackend)
			require.NoError(t, err)

			// Add VIP2 with backends 2 and shared (shared backend used by both VIPs)
			err = nbClient.LoadBalancerAddVip(lbName, vipTest2, backend2, sharedBackend)
			require.NoError(t, err)

			host1, _, err := net.SplitHostPort(backend1)
			require.NoError(t, err)
			host2, _, err := net.SplitHostPort(backend2)
			require.NoError(t, err)
			hostShared, _, err := net.SplitHostPort(sharedBackend)
			require.NoError(t, err)

			// Set up initial mappings for all backends
			allMappings := map[string]string{
				host1:      "pod1.ns4.ovn:169.254.169.5",
				host2:      "pod2.ns4.ovn:169.254.169.5",
				hostShared: "pod-shared.ns4.ovn:169.254.169.5",
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(lbName, vipTest1, allMappings)
			require.NoError(t, err)

			// Now remove shared backend from VIP1 (simulate scaling down)
			err = nbClient.LoadBalancerAddVip(lbName, vipTest1, backend1)
			require.NoError(t, err)

			// Update mappings for VIP1 - only include backend1
			vip1Mappings := map[string]string{
				host1: "pod1.ns4.ovn:169.254.169.5",
				// hostShared intentionally omitted from VIP1
			}

			err = nbClient.LoadBalancerUpdateIPPortMapping(lbName, vipTest1, vip1Mappings)
			require.NoError(t, err)

			// Verify that shared backend mapping is NOT removed (still used by VIP2)
			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.Contains(t, lb.IPPortMappings, host1, "host1 should be present")
			require.Contains(t, lb.IPPortMappings, hostShared, "shared backend should NOT be removed (still used by VIP2)")
			require.Equal(t, allMappings[hostShared], lb.IPPortMappings[hostShared], "shared backend mapping should be unchanged")
		},
	)

	vip = "10.96.0.6:443"
	t.Run("add new health check to load balancer",
		func(t *testing.T) {
			err = nbClient.AddLoadBalancerHealthCheck(lbName, vip, map[string]string{}, nil)
			require.NoError(t, err)

			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			_, lbhc, err = nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
			require.NoError(t, err)
			lbhcID = lbhc.UUID
			require.Contains(t, lb.HealthCheck, lbhcID)
		},
	)

	t.Run("add new health check to load balancer repeatedly",
		func(t *testing.T) {
			err = nbClient.AddLoadBalancerHealthCheck(lbName, vip, map[string]string{}, nil)
			require.NoError(t, err)
			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			_, lbhc, err = nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
			require.NoError(t, err)
			require.Contains(t, lb.HealthCheck, lbhcID)
		},
	)

	t.Run("delete health check from load balancer",
		func(t *testing.T) {
			err = nbClient.LoadBalancerDeleteHealthCheck(lbName, lbhcID)
			require.NoError(t, err)

			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.NotContains(t, lb.HealthCheck, lbhcID)
		},
	)

	t.Run("delete health check from load balancer repeatedly",
		func(t *testing.T) {
			err = nbClient.LoadBalancerDeleteHealthCheck(lbName, lbhcID)
			require.NoError(t, err)

			lb, err = nbClient.GetLoadBalancer(lbName, false)
			require.NoError(t, err)
			require.NotContains(t, lb.HealthCheck, lbhcID)
		},
	)

	t.Run("delete health check from non-exist load balancer",
		func(t *testing.T) {
			err = nbClient.LoadBalancerDeleteHealthCheck("non-exist-lbName", lbhcID)
			require.ErrorContains(t, err, "not found load balancer")
		},
	)
}

func (suite *OvnClientTestSuite) testLoadBalancerOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-lb-op"

	err := nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	t.Run("no mutations", func(t *testing.T) {
		ops, err := nbClient.LoadBalancerOp(lbName)
		require.NoError(t, err)
		require.Empty(t, ops)
	})

	t.Run("single mutation", func(t *testing.T) {
		mutationFunc := func(lb *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{
				{
					Field:   &lb.HealthCheck,
					Value:   []string{},
					Mutator: ovsdb.MutateOperationDelete,
				},
			}
		}

		ops, err := nbClient.LoadBalancerOp(lbName, mutationFunc)
		require.NoError(t, err)
		require.Len(t, ops, 1)
		require.Equal(t, ovsdb.OperationMutate, ops[0].Op)
	})

	t.Run("multiple mutations", func(t *testing.T) {
		mutationFunc1 := func(lb *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{
				{
					Field:   &lb.HealthCheck,
					Value:   []string{},
					Mutator: ovsdb.MutateOperationDelete,
				},
			}
		}
		mutationFunc2 := func(lb *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{
				{
					Field:   &lb.Options,
					Value:   map[string]string{"skip_snat": "true"},
					Mutator: ovsdb.MutateOperationInsert,
				},
			}
		}

		ops, err := nbClient.LoadBalancerOp(lbName, mutationFunc1, mutationFunc2)
		require.NoError(t, err)
		require.Len(t, ops, 1)
		require.Equal(t, ovsdb.OperationMutate, ops[0].Op)
		require.Len(t, ops[0].Mutations, 2)
	})

	t.Run("empty mutation", func(t *testing.T) {
		mutationFunc := func(_ *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{}
		}

		ops, err := nbClient.LoadBalancerOp(lbName, mutationFunc)
		require.NoError(t, err)
		require.Empty(t, ops)
	})

	t.Run("non-existent load balancer", func(t *testing.T) {
		mutationFunc := func(lb *ovnnb.LoadBalancer) []model.Mutation {
			return []model.Mutation{
				{
					Field:   &lb.HealthCheck,
					Value:   []string{},
					Mutator: ovsdb.MutateOperationDelete,
				},
			}
		}

		ops, err := nbClient.LoadBalancerOp("non-existent-lb", mutationFunc)
		require.Error(t, err)
		require.Nil(t, ops)
	})
}

func (suite *OvnClientTestSuite) testLoadBalancerUpdateHealthCheckOp() {
	t := suite.T()
	t.Parallel()

	nbClient := suite.ovnNBClient
	lbName := "test-lb-update-hc-op"

	err := nbClient.CreateLoadBalancer(lbName, "tcp")
	require.NoError(t, err)

	t.Run("empty lbhcUUIDs", func(t *testing.T) {
		ops, err := nbClient.LoadBalancerUpdateHealthCheckOp(lbName, []string{}, ovsdb.MutateOperationInsert)
		require.NoError(t, err)
		require.Nil(t, ops)
	})
}

func TestLoadBalancerDisableHealthCheck(t *testing.T) {
	for _, method := range []string{"reconcile", "add"} {
		for _, vip := range []string{"10.96.0.30:80", "[fd00::30]:80"} {
			t.Run(method+"/"+vip, func(t *testing.T) {
				dbModel, err := ovnnb.FullDatabaseModel()
				require.NoError(t, err)
				_, socket := newOVSDBServer(t, fmt.Sprintf("disable-hc-%d", time.Now().UnixNano()), dbModel, ovnnb.Schema())
				nbClient, err := newOvnNbClient(t, "unix:"+socket, 10)
				require.NoError(t, err)
				t.Cleanup(nbClient.Close)
				testLoadBalancerDisableHealthCheck(t, nbClient, method, vip)
			})
		}
	}
}

func testLoadBalancerDisableHealthCheck(t *testing.T, nbClient *OVNNbClient, method, vip string) {
	t.Helper()
	const (
		lbName      = "disable-hc"
		otherLBName = "keep-hc"
		backend     = "10.0.0.2:8080"
		otherVIP    = "10.96.0.31:80"
	)
	mapping := map[string]string{"10.0.0.2": "backend.default:10.0.0.254"}
	for _, name := range []string{lbName, otherLBName} {
		require.NoError(t, nbClient.CreateLoadBalancer(name, "tcp"))
		require.NoError(t, nbClient.LoadBalancerAddVip(name, vip, backend))
		require.NoError(t, nbClient.LoadBalancerAddHealthCheck(name, vip, false, mapping, nil, nil))
	}
	require.NoError(t, nbClient.LoadBalancerAddVip(lbName, otherVIP, backend))
	require.NoError(t, nbClient.LoadBalancerAddHealthCheck(lbName, otherVIP, false, mapping, nil, nil))
	_, oldHC, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
	require.NoError(t, err)
	_, otherHC, err := nbClient.GetLoadBalancerHealthCheck(lbName, otherVIP, false)
	require.NoError(t, err)
	_, otherLBHC, err := nbClient.GetLoadBalancerHealthCheck(otherLBName, vip, false)
	require.NoError(t, err)

	reconcile := func(ignoreHealthCheck bool) {
		t.Helper()
		if method == "add" {
			require.NoError(t, nbClient.LoadBalancerAddHealthCheck(lbName, vip, ignoreHealthCheck, mapping, nil, nil))
		} else {
			require.NoError(t, nbClient.LoadBalancerMigrateVIPWithAttachmentsAndHealthCheck(
				lbName, vip, []string{backend}, vip, nil, nil, mapping, ignoreHealthCheck, nil, nil,
			))
		}
	}
	for range 2 {
		reconcile(true)
		lb, hc, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, true)
		require.NoError(t, err)
		require.Nil(t, hc, "disabling health checks must remove the existing VIP health check")
		require.Equal(t, []string{otherHC.UUID}, lb.HealthCheck)
		require.Equal(t, backend, lb.Vips[vip])
		require.Equal(t, backend, lb.Vips[otherVIP])
		require.Equal(t, mapping, lb.IPPortMappings)
		healthChecks, err := nbClient.ListLoadBalancerHealthChecks(func(hc *ovnnb.LoadBalancerHealthCheck) bool {
			return hc.UUID == oldHC.UUID
		})
		require.NoError(t, err)
		require.Empty(t, healthChecks, "the stale health check row must also be deleted")
		_, hc, err = nbClient.GetLoadBalancerHealthCheck(otherLBName, vip, false)
		require.NoError(t, err)
		require.Equal(t, otherLBHC.UUID, hc.UUID)
	}
	reconcile(false)
	lb, hc, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
	require.NoError(t, err)
	require.NotEqual(t, oldHC.UUID, hc.UUID)
	require.Len(t, lb.HealthCheck, 2)
	reconcile(false)
	lb, err = nbClient.GetLoadBalancer(lbName, false)
	require.NoError(t, err)
	require.Len(t, lb.HealthCheck, 2)
}

type recordingOVSDBClient struct {
	*table.Client
	transactions [][]ovsdb.Operation
}

func (c *recordingOVSDBClient) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transactions = append(c.transactions, slices.Clone(operations))
	return c.TransactResults(ctx, operations...)
}

func TestLoadBalancerAddHealthCheckDisableIsAtomic(t *testing.T) {
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	_, socket := newOVSDBServer(t, fmt.Sprintf("disable-hc-atomic-%d", time.Now().UnixNano()), dbModel, ovnnb.Schema())
	nbClient, err := newOvnNbClient(t, "unix:"+socket, 10)
	require.NoError(t, err)
	t.Cleanup(nbClient.Close)

	const (
		lbName  = "disable-hc-atomic"
		vip     = "10.96.0.30:80"
		backend = "10.0.0.2:8080"
	)
	oldMapping := map[string]string{"10.0.0.2": "old-backend.default"}
	newMapping := map[string]string{"10.0.0.2": "new-backend.default"}
	require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
	require.NoError(t, nbClient.LoadBalancerAddVip(lbName, vip, backend))
	require.NoError(t, nbClient.LoadBalancerAddHealthCheck(lbName, vip, false, oldMapping, nil, nil))

	recorder := &recordingOVSDBClient{Client: nbClient.Client}
	nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
	require.NoError(t, nbClient.LoadBalancerAddHealthCheck(lbName, vip, true, newMapping, nil, nil))
	require.Len(t, recorder.transactions, 1, "disabling a health check should use one transaction")
	var hasMappingMutation, hasHealthCheckDelete bool
	for _, op := range recorder.transactions[0] {
		if op.Op == ovsdb.OperationMutate && op.Table == ovnnb.LoadBalancerTable {
			hasMappingMutation = true
		}
		if op.Op == ovsdb.OperationDelete && op.Table == ovnnb.LoadBalancerHealthCheckTable {
			hasHealthCheckDelete = true
		}
	}
	require.True(t, hasMappingMutation, "the transaction should update IP port mappings")
	require.True(t, hasHealthCheckDelete, "the transaction should delete the health check row")
}

func TestLoadBalancerHealthCheckOptionsPerVIPPaths(t *testing.T) {
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	_, socket := newOVSDBServer(t, fmt.Sprintf("hc-options-%d", time.Now().UnixNano()), dbModel, ovnnb.Schema())
	nbClient, err := newOvnNbClient(t, "unix:"+socket, 10)
	require.NoError(t, err)
	t.Cleanup(nbClient.Close)

	const backend = "10.0.0.2:8080"
	mapping := map[string]string{"10.0.0.2": "backend.default:10.0.0.254"}
	configured := map[string]string{"interval": "7", "timeout": "30", "success_count": "2", "failure_count": "4"}
	updated := map[string]string{"interval": "7", "timeout": "30", "success_count": "2", "failure_count": "6"}

	paths := map[string]func(lbName, vip string, options map[string]string) error{
		"add": func(lbName, vip string, options map[string]string) error {
			return nbClient.LoadBalancerAddHealthCheck(lbName, vip, false, mapping, nil, options)
		},
		"migrate": func(lbName, vip string, options map[string]string) error {
			return nbClient.LoadBalancerMigrateVIPWithAttachmentsAndHealthCheck(lbName, vip, []string{backend}, vip, nil, nil, mapping, false, nil, options)
		},
	}
	for name, apply := range paths {
		t.Run(name, func(t *testing.T) {
			lbName, vip := "hc-options-"+name, "10.96.0.40:80"
			if name == "migrate" {
				vip = "10.96.0.41:80"
			}
			require.NoError(t, nbClient.CreateLoadBalancer(lbName, "tcp"))
			require.NoError(t, nbClient.LoadBalancerAddVip(lbName, vip, backend))

			require.NoError(t, apply(lbName, vip, configured))
			_, created, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
			require.NoError(t, err)
			require.Equal(t, configured, created.Options, "a new health check must use the configured options")

			require.NoError(t, apply(lbName, vip, updated))
			_, changed, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
			require.NoError(t, err)
			require.Equal(t, created.UUID, changed.UUID, "options must be updated in place")
			require.Equal(t, updated, changed.Options)

			require.NoError(t, apply(lbName, vip, nil))
			_, restored, err := nbClient.GetLoadBalancerHealthCheck(lbName, vip, false)
			require.NoError(t, err)
			require.Equal(t, created.UUID, restored.UUID, "defaults must be restored in place")
			require.Equal(t, DefaultLoadBalancerHealthCheckOptions(), restored.Options)
		})
	}
}
