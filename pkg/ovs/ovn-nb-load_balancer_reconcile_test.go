package ovs

import (
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func newResourceLoadBalancerTestClient(t *testing.T) *OVNNbClient {
	t.Helper()
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	_, socket := newOVSDBServer(t, fmt.Sprintf("resource-lb-%d", time.Now().UnixNano()), dbModel, ovnnb.Schema())
	nbClient, err := newOvnNbClient(t, "unix:"+socket, 3)
	require.NoError(t, err)
	t.Cleanup(nbClient.Close)
	return nbClient
}

func resourceLoadBalancerFixture(t *testing.T, nbClient *OVNNbClient) LoadBalancerReconciliation {
	t.Helper()
	owner := map[string]string{"owner": "service-uid"}
	require.NoError(t, nbClient.CreateBareLogicalSwitch("subnet"))
	require.NoError(t, nbClient.CreateLogicalRouter("router"))
	for _, protocol := range []string{"tcp", "sctp"} {
		require.NoError(t, nbClient.ReconcileLoadBalancer(LoadBalancerConfig{
			Name: protocol, Protocol: protocol, ExternalIDs: owner, Options: map[string]string{"unrelated": "keep", "affinity_timeout": "42"},
		}))
		require.NoError(t, nbClient.LoadBalancerAddVip(protocol, "10.96.0.10:90", "10.0.0.2:9090"))
	}
	require.NoError(t, nbClient.LogicalRouterUpdateLoadBalancers("router", "insert", "tcp", "sctp"))
	require.NoError(t, nbClient.CreateLoadBalancer("legacy", "tcp"))
	for _, vip := range []string{"10.96.0.10:80", "10.96.0.10:81"} {
		require.NoError(t, nbClient.LoadBalancerAddVip("legacy", vip, "10.0.0.2:8080"))
	}
	require.NoError(t, nbClient.LoadBalancerAddVip("legacy", "10.96.0.99:80", "10.0.0.9:8080"))
	require.NoError(t, nbClient.LoadBalancerAddIPPortMapping("legacy", "10.96.0.10:80", map[string]string{"10.0.0.2": "old", "10.0.0.9": "keep"}))
	return LoadBalancerReconciliation{
		OwnerExternalIDs: owner,
		LoadBalancers: []LoadBalancerDesiredState{
			{
				Config:          LoadBalancerConfig{Name: "tcp", Protocol: "tcp", ExternalIDs: owner, DeleteOptions: []string{"affinity_timeout"}},
				VIPs:            map[string]string{"10.96.0.10:80": "10.0.0.3:8080", "10.96.0.10:81": "10.0.0.3:8081", "[fd00::10]:80": "[fd00::3]:8080"},
				IPPortMappings:  map[string]string{"10.0.0.3": "backend", "[fd00::3]": "backend-v6"},
				HealthChecks:    map[string]map[string]string{"10.96.0.10:80": {"subnet": "subnet"}},
				LogicalSwitches: []string{"subnet"},
			},
			{
				Config:          LoadBalancerConfig{Name: "udp", Protocol: "udp", ExternalIDs: owner},
				VIPs:            map[string]string{"10.96.0.10:53": "10.0.0.3:5353"},
				LogicalSwitches: []string{"subnet"}, LogicalRouters: []string{"router"},
			},
		},
		VIPDeletions:             []TemplateVIPDeletion{{LoadBalancer: "legacy", VIP: "10.96.0.10:80"}, {LoadBalancer: "legacy", VIP: "10.96.0.10:81"}},
		TemplateVariablePrefixes: []string{"service_"},
		TemplateVariables:        []ChassisTemplateVariableReconciliation{{Chassis: "node", Prefix: "service_", Variables: map[string]string{"service_vip": "10.96.0.10"}}},
	}
}

func TestReconcileResourceLoadBalancers(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	recorder := &recordingOVSDBClient{Client: nbClient.Client}
	nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	require.Len(t, recorder.transactions, 1, "create, update, delete, migrations and attachments must share one transaction")

	tcp, err := nbClient.GetLoadBalancer("tcp", false)
	require.NoError(t, err)
	require.Equal(t, reconciliation.LoadBalancers[0].VIPs, tcp.Vips)
	require.Equal(t, reconciliation.LoadBalancers[0].IPPortMappings, tcp.IPPortMappings)
	require.Equal(t, map[string]string{"unrelated": "keep"}, tcp.Options)
	require.Len(t, tcp.HealthCheck, 1)
	udp, err := nbClient.GetLoadBalancer("udp", false)
	require.NoError(t, err)
	require.Equal(t, reconciliation.LoadBalancers[1].VIPs, udp.Vips)
	sctp, err := nbClient.GetLoadBalancer("sctp", true)
	require.NoError(t, err)
	require.Nil(t, sctp)
	ls, err := nbClient.GetLogicalSwitch("subnet", false)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{tcp.UUID, udp.UUID}, ls.LoadBalancer)
	lr, err := nbClient.GetLogicalRouter("router", false)
	require.NoError(t, err)
	require.Equal(t, []string{udp.UUID}, lr.LoadBalancer)
	legacy, err := nbClient.GetLoadBalancer("legacy", false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"10.96.0.99:80": "10.0.0.9:8080"}, legacy.Vips)
	require.Equal(t, map[string]string{"10.0.0.9": "keep"}, legacy.IPPortMappings)

	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	require.Len(t, recorder.transactions, 1, "an unchanged resource must not submit another transaction")
}

func TestReconcileResourceLoadBalancersProtectsLegacyNameCollisions(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	const vip = "10.96.0.10:80"
	for _, tc := range []struct {
		name        string
		externalIDs map[string]string
		vip         string
	}{
		{name: "dnat", externalIDs: map[string]string{"kube-ovn.io/lb-owner-kind": "ovndnatrule", "kube-ovn.io/lb-owner-uid": "dnat-uid"}, vip: vip},
		{name: "partial-owner", externalIDs: map[string]string{"kube-ovn.io/lb-owner-name": "other"}},
		{name: "partial-namespace", externalIDs: map[string]string{"kube-ovn.io/lb-owner-namespace": "other"}},
		{name: "partial-vpc", externalIDs: map[string]string{"kube-ovn.io/lb-vpc": "other"}},
		{name: "partial-scope", externalIDs: map[string]string{"kube-ovn.io/lb-attachment-scope": "logical-router"}},
		{name: "foreign-vendor", externalIDs: map[string]string{"vendor": "other"}},
	} {
		require.NoError(t, nbClient.ReconcileLoadBalancer(LoadBalancerConfig{
			Name: tc.name, Protocol: "tcp", ExternalIDs: tc.externalIDs,
		}))
		if tc.vip != "" {
			require.NoError(t, nbClient.LoadBalancerAddVip(tc.name, tc.vip, "10.0.0.11:8080"))
		}
		reconciliation.VIPDeletions = append(reconciliation.VIPDeletions, TemplateVIPDeletion{LoadBalancer: tc.name, VIP: vip})
		reconciliation.DeleteEmptyLoadBalancers = append(reconciliation.DeleteEmptyLoadBalancers, tc.name)
	}
	require.NoError(t, nbClient.CreateLoadBalancer("empty-legacy", "tcp"))
	reconciliation.DeleteEmptyLoadBalancers = append(reconciliation.DeleteEmptyLoadBalancers, "empty-legacy")

	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	dnat, err := nbClient.GetLoadBalancer("dnat", false)
	require.NoError(t, err)
	require.Equal(t, map[string]string{vip: "10.0.0.11:8080"}, dnat.Vips)
	for _, name := range []string{"partial-owner", "partial-namespace", "partial-vpc", "partial-scope", "foreign-vendor"} {
		_, err := nbClient.GetLoadBalancer(name, false)
		require.NoError(t, err)
	}
	legacy, err := nbClient.GetLoadBalancer("legacy", false)
	require.NoError(t, err)
	require.NotContains(t, legacy.Vips, vip)
	emptyLegacy, err := nbClient.GetLoadBalancer("empty-legacy", true)
	require.NoError(t, err)
	require.Nil(t, emptyLegacy)
}

func TestLoadBalancerVIPMigrationPreservesConcurrentOwner(t *testing.T) {
	nb := newResourceLoadBalancerTestClient(t)
	const target, legacy, sameOwner, foreign, ownerUID = "service", "legacy", "other-service-family", "foreign", "service-uid"
	const vip, backend = "10.96.0.20:80", "10.0.0.2:8080"
	owner := map[string]string{LoadBalancerOwnerKindExternalID: "service", LoadBalancerOwnerUIDExternalID: ownerUID}
	for name, ids := range map[string]map[string]string{
		target: owner, sameOwner: owner, legacy: {"vendor": util.CniTypeName}, foreign: {"vendor": "other"},
	} {
		require.NoError(t, nb.ReconcileLoadBalancer(LoadBalancerConfig{Name: name, Protocol: "tcp", ExternalIDs: ids}))
		if name != target {
			require.NoError(t, nb.LoadBalancerAddVip(name, vip, backend))
		}
	}
	candidates := []string{legacy, sameOwner, foreign}
	var plan loadBalancerMigrationPlan
	require.NoError(t, nb.planLoadBalancerVIPMigration(&plan, target, vip, []string{backend}, vip, candidates, nil))
	require.NoError(t, nb.SetLoadBalancerExternalIDs(legacy, map[string]string{
		LoadBalancerOwnerKindExternalID: "ovndnatrule", LoadBalancerOwnerUIDExternalID: "dnat-uid",
	}))
	require.ErrorContains(t, nb.Transact("stale-vip-migration", append(plan.guards, plan.writes...)), "timed out")
	lb, err := nb.GetLoadBalancer(target, false)
	require.NoError(t, err)
	require.Empty(t, lb.Vips)

	require.NoError(t, nb.LoadBalancerMigrateVIP(target, vip, []string{backend}, vip, candidates...))
	for _, name := range []string{target, legacy, foreign} {
		lb, err := nb.GetLoadBalancer(name, false)
		require.NoError(t, err)
		require.Equal(t, backend, lb.Vips[vip])
	}
	lb, err = nb.GetLoadBalancer(sameOwner, false)
	require.NoError(t, err)
	require.Empty(t, lb.Vips)
}

func TestLogicalSwitchLegacyLoadBalancerAttachmentChecksOwnership(t *testing.T) {
	nb := newResourceLoadBalancerTestClient(t)
	const switchName, lbName = "subnet", "legacy"
	require.NoError(t, nb.CreateBareLogicalSwitch(switchName))
	require.NoError(t, nb.CreateLoadBalancer(lbName, "tcp"))
	recorder := &recordingOVSDBClient{Client: nb.Client}
	nb.Database = table.NewDatabase(recorder, nb.Timeout, table.RetryPolicy{})
	require.NoError(t, nb.LogicalSwitchUpdateLoadBalancersWithLegacy(switchName, ovsdb.MutateOperationInsert, nil, []string{lbName}))
	require.Len(t, recorder.transactions, 1)
	attach := recorder.transactions[0]
	require.NoError(t, nb.LogicalSwitchUpdateLoadBalancers(switchName, ovsdb.MutateOperationDelete, lbName))
	require.NoError(t, nb.SetLoadBalancerExternalIDs(lbName, map[string]string{LoadBalancerOwnerKindExternalID: "ovndnatrule"}))

	require.Error(t, nb.Transact("attach-stale-legacy-load-balancer", attach))
	ls, err := nb.GetLogicalSwitch(switchName, false)
	require.NoError(t, err)
	require.Empty(t, ls.LoadBalancer)
}

func TestResourceLoadBalancerAttachmentsGuardParentSnapshot(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	ops, err := nbClient.resourceLoadBalancerOps(reconciliation)
	require.NoError(t, err)

	var switchGuard, routerGuard bool
	for _, op := range ops {
		if op.Op != ovsdb.OperationWait || len(op.Columns) != 1 || op.Columns[0] != "load_balancer" {
			continue
		}
		switch op.Table {
		case ovnnb.LogicalSwitchTable:
			switchGuard = true
		case ovnnb.LogicalRouterTable:
			routerGuard = true
		}
	}
	require.True(t, switchGuard, "logical switch attachment mutation must guard its snapshot")
	require.True(t, routerGuard, "logical router attachment mutation must guard its snapshot")
}

func TestReconcileResourceLoadBalancersRollsBack(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	before, err := nbClient.ListLoadBalancers(nil)
	require.NoError(t, err)
	lrBefore, err := nbClient.GetLogicalRouter("router", false)
	require.NoError(t, err)
	recorder := &templateVIPTransactionClient{Client: nbClient.Client, fail: true}
	nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
	require.Error(t, nbClient.ReconcileLoadBalancers(reconciliation))
	require.Len(t, recorder.transactions, 1)
	after, err := nbClient.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.ElementsMatch(t, before, after, "all protocol LB changes must roll back")
	lrAfter, err := nbClient.GetLogicalRouter("router", false)
	require.NoError(t, err)
	require.Equal(t, lrBefore, lrAfter)
	variables := templateVIPVariables(t, nbClient, "node")
	require.Empty(t, variables, "template variables must roll back with the LB changes")
	recorder.fail = false
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation), "the complete resource should reconcile on retry")
}

func TestReconcileResourceLoadBalancersConcurrentCreate(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	owner := map[string]string{"owner": "concurrent-service"}
	reconciliation := LoadBalancerReconciliation{OwnerExternalIDs: owner}
	for _, protocol := range []string{"tcp", "udp"} {
		reconciliation.LoadBalancers = append(reconciliation.LoadBalancers, LoadBalancerDesiredState{
			Config: LoadBalancerConfig{Name: protocol, Protocol: protocol, ExternalIDs: maps.Clone(owner)},
			VIPs:   map[string]string{"10.96.0.10:80": "10.0.0.3:8080"},
		})
	}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { errs[i] = nbClient.ReconcileLoadBalancers(reconciliation) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			require.ErrorContains(t, err, "reconcile resource load balancers")
		}
	}
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	lbs, err := nbClient.ListLoadBalancers(nil)
	require.NoError(t, err)
	require.Len(t, lbs, 2, "concurrent retries must not create duplicate protocol LBs")
}

func TestReconcileResourceLoadBalancersDeleteAll(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	reconciliation.LoadBalancers = nil
	reconciliation.TemplateVariables = nil
	recorder := &recordingOVSDBClient{Client: nbClient.Client}
	nbClient.Database = table.NewDatabase(recorder, nbClient.Timeout, table.RetryPolicy{})
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	require.Len(t, recorder.transactions, 1)
	for _, name := range []string{"tcp", "sctp"} {
		lb, err := nbClient.GetLoadBalancer(name, true)
		require.NoError(t, err)
		require.Nil(t, lb)
	}
	lr, err := nbClient.GetLogicalRouter("router", false)
	require.NoError(t, err)
	require.Empty(t, lr.LoadBalancer)
}

func TestReconcileResourceLoadBalancersRejectsStaleSnapshot(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	ops, err := nbClient.resourceLoadBalancerOps(reconciliation)
	require.NoError(t, err)
	require.NoError(t, nbClient.SetLoadBalancerExternalIDs("tcp", map[string]string{"concurrent": "keep"}))
	require.Error(t, nbClient.Transact("stale-resource-lb", ops))
	udp, err := nbClient.GetLoadBalancer("udp", true)
	require.NoError(t, err)
	require.Nil(t, udp, "a stale TCP snapshot must also roll back the UDP insertion")
	sctp, err := nbClient.GetLoadBalancer("sctp", false)
	require.NoError(t, err)
	require.NotNil(t, sctp, "a stale TCP snapshot must also roll back the SCTP deletion")
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	tcp, err := nbClient.GetLoadBalancer("tcp", false)
	require.NoError(t, err)
	require.Equal(t, "keep", tcp.ExternalIDs["concurrent"], "retry must preserve the concurrent metadata update")
}

func TestReconcileResourceLoadBalancersRejectsRenamedLegacyRow(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	ops, err := nbClient.resourceLoadBalancerOps(reconciliation)
	require.NoError(t, err)
	legacy, err := nbClient.GetLoadBalancer("legacy", false)
	require.NoError(t, err)
	legacy.Name = "renamed"
	require.NoError(t, nbClient.UpdateLoadBalancer(legacy, &legacy.Name))

	require.Error(t, nbClient.Transact("stale-legacy-lb", ops))
	current, err := nbClient.GetLoadBalancer("renamed", false)
	require.NoError(t, err)
	require.Equal(t, legacy.Vips, current.Vips)
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	current, err = nbClient.GetLoadBalancer("renamed", false)
	require.NoError(t, err)
	require.Equal(t, legacy.Vips, current.Vips)
}

func TestReconcileResourceLoadBalancersRetainsChangedHealthCheck(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	checks, err := nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, checks, 1)
	reconciliation.LoadBalancers = nil
	reconciliation.TemplateVariables = nil
	ops, err := nbClient.resourceLoadBalancerOps(reconciliation)
	require.NoError(t, err)
	check := checks[0]
	check.Options = maps.Clone(check.Options)
	check.Options["timeout"] = "99"
	require.NoError(t, nbClient.UpdateLoadBalancerHealthCheck(&check, &check.Options))
	require.Error(t, nbClient.Transact("changed-health-check", ops))
	checks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, checks, 1)
	require.Equal(t, "99", checks[0].Options["timeout"])
}

func TestReconcileResourceLoadBalancersGuardsUnchangedRows(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	reconciliation.LoadBalancers = append(reconciliation.LoadBalancers, LoadBalancerDesiredState{
		Config: LoadBalancerConfig{Name: "new-sctp", Protocol: "sctp", ExternalIDs: maps.Clone(reconciliation.OwnerExternalIDs)},
		VIPs:   map[string]string{"10.96.0.10:90": "10.0.0.3:9090"}, LogicalSwitches: []string{"subnet"},
	})
	ops, err := nbClient.resourceLoadBalancerOps(reconciliation)
	require.NoError(t, err)
	require.NoError(t, nbClient.DeleteLoadBalancer("tcp"))
	require.Error(t, nbClient.Transact("vanished-resource-lb", ops))
	sctp, err := nbClient.GetLoadBalancer("new-sctp", true)
	require.NoError(t, err)
	require.Nil(t, sctp, "a vanished unchanged TCP LB must roll back the new SCTP LB")
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	tcp, err := nbClient.GetLoadBalancer("tcp", false)
	require.NoError(t, err)
	require.Equal(t, reconciliation.LoadBalancers[0].VIPs, tcp.Vips)
}

func TestReconcileResourceLoadBalancersCleansHealthChecks(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	healthChecks, err := nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)

	reconciliation.LoadBalancers[0].HealthChecks["10.96.0.10:80"] = map[string]string{"subnet": "new-subnet"}
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, "new-subnet", healthChecks[0].ExternalIDs["subnet"])

	delete(reconciliation.LoadBalancers[0].VIPs, "10.96.0.10:80")
	delete(reconciliation.LoadBalancers[0].HealthChecks, "10.96.0.10:80")
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Empty(t, healthChecks)

	reconciliation.LoadBalancers = nil
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Empty(t, healthChecks)
}

func TestReconcileResourceLoadBalancersHealthCheckOptions(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	const vip = "10.96.0.10:80"
	configured := map[string]string{"interval": "7", "timeout": "30", "success_count": "2", "failure_count": "4"}
	reconciliation.LoadBalancers[0].HealthCheckOptions = map[string]map[string]string{vip: maps.Clone(configured)}
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	healthChecks, err := nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, configured, healthChecks[0].Options, "a new health check must use the configured options")
	uuid := healthChecks[0].UUID

	reconciliation.LoadBalancers[0].HealthCheckOptions[vip]["interval"] = "9"
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, uuid, healthChecks[0].UUID, "options must be updated in place")
	require.Equal(t, "9", healthChecks[0].Options["interval"])

	reconciliation.LoadBalancers[0].HealthCheckOptions = nil
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	healthChecks, err = nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Len(t, healthChecks, 1)
	require.Equal(t, uuid, healthChecks[0].UUID, "defaults must be restored in place")
	require.Equal(t, DefaultLoadBalancerHealthCheckOptions(), healthChecks[0].Options)
}

func TestReconcileResourceLoadBalancersDeletesSharedHealthCheckOnce(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	tcp, err := nbClient.GetLoadBalancer("tcp", false)
	require.NoError(t, err)
	require.Len(t, tcp.HealthCheck, 1)
	ops, err := nbClient.LoadBalancerUpdateHealthCheckOp("udp", tcp.HealthCheck, ovsdb.MutateOperationInsert)
	require.NoError(t, err)
	require.NoError(t, nbClient.Transact("share-resource-lb-health-check", ops))

	reconciliation.LoadBalancers = nil
	reconciliation.TemplateVariables = nil
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation), "a shared health check must be deleted only once")
	healthChecks, err := nbClient.ListLoadBalancerHealthChecks(nil)
	require.NoError(t, err)
	require.Empty(t, healthChecks)
}

func TestReconcileResourceLoadBalancersRejectsForeignSameName(t *testing.T) {
	nbClient := newResourceLoadBalancerTestClient(t)
	reconciliation := resourceLoadBalancerFixture(t, nbClient)
	require.NoError(t, nbClient.ReconcileLoadBalancers(reconciliation))
	require.NoError(t, nbClient.ReconcileLoadBalancer(LoadBalancerConfig{
		Name: "foreign", Protocol: "udp", ExternalIDs: map[string]string{"owner": "other"},
	}))
	reconciliation.LoadBalancers = append(reconciliation.LoadBalancers, LoadBalancerDesiredState{
		Config: LoadBalancerConfig{Name: "foreign", Protocol: "sctp", ExternalIDs: reconciliation.OwnerExternalIDs},
	})
	require.Error(t, nbClient.ReconcileLoadBalancers(reconciliation))
	foreign, err := nbClient.GetLoadBalancer("foreign", false)
	require.NoError(t, err)
	require.Equal(t, "udp", *foreign.Protocol)
	require.Equal(t, "other", foreign.ExternalIDs["owner"])
}
