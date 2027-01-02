package controller

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/collection/set"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/keymutex"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestSgDenyPortGroupMembers(t *testing.T) {
	lsps := []ovnnb.LogicalSwitchPort{
		{UUID: "quiet", ExternalIDs: map[string]string{sgsKey: "quiet"}},
		{UUID: "audit", ExternalIDs: map[string]string{sgsKey: "audit"}},
		{UUID: "quiet-audit", ExternalIDs: map[string]string{sgsKey: "quiet/audit"}},
		{UUID: "audit-tenant", ExternalIDs: map[string]string{sgsKey: "audit/tenant"}},
		{UUID: "tenant-audit", ExternalIDs: map[string]string{sgsKey: "tenant/audit"}},
		{UUID: "missing", ExternalIDs: map[string]string{sgsKey: "missing"}},
	}
	denyAll := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)

	for _, tc := range []struct {
		name      string
		logGroups set.Set[string]
		want      map[string][]string
	}{{
		name: "no group logs denied traffic",
		want: map[string][]string{
			denyAll: {"quiet", "audit", "quiet-audit", "audit-tenant", "tenant-audit", "missing"},
		},
	}, {
		name:      "ports go to the first of their groups that logs denied traffic",
		logGroups: set.Of("audit", "tenant", "unused"),
		want: map[string][]string{
			denyAll:                              {"quiet", "missing"},
			ovs.GetSgDenyPortGroupName("audit"):  {"audit", "quiet-audit", "audit-tenant"},
			ovs.GetSgDenyPortGroupName("tenant"): {"tenant-audit"},
			ovs.GetSgDenyPortGroupName("unused"): {},
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			members := sgDenyPortGroupMembers(lsps, tc.logGroups)
			require.Len(t, members, len(tc.want))
			for pgName, ports := range tc.want {
				require.Contains(t, members, pgName)
				require.ElementsMatch(t, ports, slices.Collect(members[pgName].All()), pgName)
			}
		})
	}
}

func TestSgDenyLogOptions(t *testing.T) {
	acl := &ovnnb.ACL{}
	sgDenyLogOptions("audit", "")(acl)
	require.True(t, acl.Log)
	require.Equal(t, "audit", *acl.Name)
	require.Equal(t, ovnnb.ACLSeverityWarning, *acl.Severity)
	require.Nil(t, acl.Meter)

	acl = &ovnnb.ACL{}
	longName := strings.Repeat("a", 70)
	sgDenyLogOptions(longName, "audit-meter")(acl)
	require.Equal(t, ovs.LimitedACLName(longName), *acl.Name)
	require.Len(t, *acl.Name, 63)
	require.Equal(t, "audit-meter", *acl.Meter)
}

func TestEnqueueSecurityGroupLogDenied(t *testing.T) {
	newController := func(t *testing.T) *Controller {
		c := &Controller{
			addOrUpdateSgQueue: newTypedRateLimitingQueue[string](t.Name()+"/update", nil),
			delSgQueue:         newTypedRateLimitingQueue[string](t.Name()+"/delete", nil),
		}
		t.Cleanup(c.addOrUpdateSgQueue.ShutDown)
		t.Cleanup(c.delSgQueue.ShutDown)
		return c
	}
	queued := func(t *testing.T, queue workqueue.TypedRateLimitingInterface[string]) []string {
		t.Helper()
		keys := make([]string, 0, queue.Len())
		for queue.Len() != 0 {
			key, shutdown := queue.Get()
			require.False(t, shutdown)
			queue.Done(key)
			keys = append(keys, key)
		}
		return keys
	}
	sg := func(logDenied bool, rate int, rules ...kubeovnv1.SecurityGroupRule) *kubeovnv1.SecurityGroup {
		return &kubeovnv1.SecurityGroup{
			Name: "audit",
			Spec: kubeovnv1.SecurityGroupSpec{LogDenied: logDenied, LogDeniedRate: rate, IngressRules: rules},
		}
	}
	rule := kubeovnv1.SecurityGroupRule{IPVersion: "ipv4", Priority: 1, RemoteType: kubeovnv1.SgRemoteTypeAddress, RemoteAddress: "10.0.0.0/8", Policy: kubeovnv1.SgPolicyAllow}

	t.Run("add", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sg   *kubeovnv1.SecurityGroup
			want []string
		}{
			{name: "without logging", sg: sg(false, 0), want: []string{"audit"}},
			{name: "with logging", sg: sg(true, 0), want: []string{"audit", util.DenyAllSecurityGroup}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newController(t)
				c.enqueueAddSg(tc.sg)
				require.Equal(t, tc.want, queued(t, c.addOrUpdateSgQueue))
			})
		}
	})

	t.Run("update", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			old, new *kubeovnv1.SecurityGroup
			want     []string
		}{
			{name: "no change", old: sg(true, 10), new: sg(true, 10), want: []string{}},
			{name: "rules only", old: sg(true, 10), new: sg(true, 10, rule), want: []string{"audit"}},
			{name: "logging enabled", old: sg(false, 0), new: sg(true, 0), want: []string{"audit", util.DenyAllSecurityGroup}},
			{name: "logging disabled", old: sg(true, 0), new: sg(false, 0), want: []string{"audit", util.DenyAllSecurityGroup}},
			{name: "rate changed", old: sg(true, 10), new: sg(true, 20), want: []string{"audit", util.DenyAllSecurityGroup}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newController(t)
				c.enqueueUpdateSg(tc.old, tc.new)
				require.Equal(t, tc.want, queued(t, c.addOrUpdateSgQueue))
			})
		}
	})

	t.Run("delete", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			obj  any
			want []string
		}{
			{name: "without logging", obj: sg(false, 0), want: []string{}},
			{name: "with logging", obj: sg(true, 0), want: []string{util.DenyAllSecurityGroup}},
			{name: "with logging, final state unknown", obj: cache.DeletedFinalStateUnknown{Key: "audit", Obj: sg(true, 0)}, want: []string{util.DenyAllSecurityGroup}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newController(t)
				c.enqueueDeleteSg(tc.obj)
				require.Equal(t, []string{"audit"}, queued(t, c.delSgQueue))
				require.Equal(t, tc.want, queued(t, c.addOrUpdateSgQueue))
			})
		}
	})
}

// sgLogDeniedEnv is a controller backed by an in-memory OVN NB database with
// the kubeovn_deny_all port group and a logical switch for test ports.
type sgLogDeniedEnv struct {
	t       *testing.T
	nb      *ovs.OVNNbClient
	c       *Controller
	indexer cache.Indexer
}

func newSgLogDeniedEnv(t *testing.T) *sgLogDeniedEnv {
	t.Helper()
	nb := newInMemoryOVNNbClient(t)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c := &Controller{
		OVNNbClient: nb,
		OVNNbTables: nb,
		config:      &Configuration{},
		sgsLister:   kubeovnlister.NewSecurityGroupLister(indexer),
		sgKeyMutex:  keymutex.NewHashed(0),
	}
	require.NoError(t, c.createPortGroup(ovs.GetSgPortGroupName(util.DenyAllSecurityGroup), map[string]string{
		"type": "security_group",
		sgKey:  util.DenyAllSecurityGroup,
	}))
	require.NoError(t, c.createSgDenyAllACL(util.DenyAllSecurityGroup))
	require.NoError(t, nb.CreateLogicalSwitch("ls", "", "10.0.0.0/24", "10.0.0.1", "", false, false))
	return &sgLogDeniedEnv{t: t, nb: nb, c: c, indexer: indexer}
}

func (e *sgLogDeniedEnv) addPort(name, ip, securityGroups string) {
	e.t.Helper()
	require.NoError(e.t, e.nb.CreateBareLogicalSwitchPort("ls", name, ip, "00:00:00:00:00:01"))
	require.NoError(e.t, e.nb.SetLogicalSwitchPortExternalIDs(name, map[string]string{sgsKey: securityGroups}))
}

func (e *sgLogDeniedEnv) setSg(name string, logDenied bool, rate int) {
	e.t.Helper()
	require.NoError(e.t, e.indexer.Update(&kubeovnv1.SecurityGroup{
		Name: name,
		Spec: kubeovnv1.SecurityGroupSpec{LogDenied: logDenied, LogDeniedRate: rate},
	}))
}

func (e *sgLogDeniedEnv) portGroupMembers(pgName string) []string {
	e.t.Helper()
	pg, err := e.nb.GetPortGroup(pgName, false)
	require.NoError(e.t, err)
	names := make([]string, 0, len(pg.Ports))
	for _, uuid := range pg.Ports {
		lsp := &ovnnb.LogicalSwitchPort{UUID: uuid}
		require.NoError(e.t, table.Get(context.Background(), e.nb, lsp, lsp))
		names = append(names, lsp.Name)
	}
	return names
}

func (e *sgLogDeniedEnv) portGroupACLs(pgName string) []ovnnb.ACL {
	e.t.Helper()
	pg, err := e.nb.GetPortGroup(pgName, false)
	require.NoError(e.t, err)
	acls, err := table.FilterByUUIDs[ovnnb.ACL](context.Background(), e.nb, &ovnnb.ACL{}, func(*ovnnb.ACL) bool { return true }, pg.ACLs...)
	require.NoError(e.t, err)
	require.Len(e.t, acls, len(pg.ACLs))
	return acls
}

// requireDenyLogACLs checks that a deny port group drops all the IP traffic of
// its ports in every tier, like kubeovn_deny_all, and logs it with the name of
// the security group. It returns the UUIDs of the ACLs.
func (e *sgLogDeniedEnv) requireDenyLogACLs(sgName, meterName string) []string {
	e.t.Helper()
	pgName := ovs.GetSgDenyPortGroupName(sgName)
	acls := e.portGroupACLs(pgName)
	require.Len(e.t, acls, 4)
	want := make([]string, 0, len(acls))
	for _, tier := range []int{2, 3} {
		want = append(want,
			ovnnb.ACLDirectionToLport+"|2003|outport == @"+pgName+" && ip|"+strconv.Itoa(tier),
			ovnnb.ACLDirectionFromLport+"|2003|inport == @"+pgName+" && ip|"+strconv.Itoa(tier),
		)
	}
	identities := make([]string, 0, len(acls))
	uuids := make([]string, 0, len(acls))
	for _, acl := range acls {
		identities = append(identities, aclIdentity(&acl))
		require.Equal(e.t, ovnnb.ACLActionDrop, acl.Action)
		require.True(e.t, acl.Log)
		require.Equal(e.t, sgName, ptrString(acl.Name))
		require.Equal(e.t, ovnnb.ACLSeverityWarning, ptrString(acl.Severity))
		require.Equal(e.t, meterName, ptrString(acl.Meter))
		require.Equal(e.t, pgName, acl.ExternalIDs["parent"])
		uuids = append(uuids, acl.UUID)
	}
	require.ElementsMatch(e.t, want, identities)
	return uuids
}

func (e *sgLogDeniedEnv) requireMeter(name string, rate int) {
	e.t.Helper()
	meter, err := e.nb.GetMeter(name, true)
	require.NoError(e.t, err)
	if rate == 0 {
		require.Nil(e.t, meter)
		return
	}
	require.NotNil(e.t, meter)
	require.Equal(e.t, ovnnb.MeterUnitPktps, meter.Unit)
	require.Len(e.t, meter.Bands, 1)
	band := &ovnnb.MeterBand{UUID: meter.Bands[0]}
	require.NoError(e.t, table.Get(context.Background(), e.nb, band, band))
	require.Equal(e.t, rate, band.Rate)
	require.Equal(e.t, sgDenyMeterBurst, band.BurstSize)
}

func TestUpdateDenyAllSgPortsLogsDeniedTraffic(t *testing.T) {
	e := newSgLogDeniedEnv(t)
	denyAll := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	auditPg := ovs.GetSgDenyPortGroupName("audit")
	auditMeter := sgDenyMeterName(auditPg)
	e.addPort("quiet-port", "10.0.0.2", "quiet")
	e.addPort("audit-port", "10.0.0.3", "audit")
	e.addPort("quiet-audit-port", "10.0.0.4", "quiet/audit")
	e.setSg("quiet", false, 0)
	e.setSg("audit", true, 10)

	// the worker of the kubeovn_deny_all key updates the deny port groups
	require.NoError(t, e.c.handleAddOrUpdateSg(util.DenyAllSecurityGroup, false))
	require.ElementsMatch(t, []string{"quiet-port"}, e.portGroupMembers(denyAll))
	require.ElementsMatch(t, []string{"audit-port", "quiet-audit-port"}, e.portGroupMembers(auditPg))
	pg, err := e.nb.GetPortGroup(auditPg, false)
	require.NoError(t, err)
	require.Equal(t, "audit", pg.ExternalIDs[sgDenyKey])
	require.Equal(t, util.CniTypeName, pg.ExternalIDs["vendor"])
	require.Empty(t, pg.ExternalIDs[sgKey], "the security group GC must not delete the deny port group")
	aclUUIDs := e.requireDenyLogACLs("audit", auditMeter)
	e.requireMeter(auditMeter, 10)

	// Nothing changes, and nothing is rewritten, when the state is up to date.
	meter, err := e.nb.GetMeter(auditMeter, false)
	require.NoError(t, err)
	require.NoError(t, e.c.updateDenyAllSgPorts())
	require.ElementsMatch(t, aclUUIDs, e.requireDenyLogACLs("audit", auditMeter))
	unchanged, err := e.nb.GetMeter(auditMeter, false)
	require.NoError(t, err)
	require.Equal(t, meter.Bands, unchanged.Bands)

	// Without a rate, the ACLs are updated in place and the meter is removed.
	e.setSg("audit", true, 0)
	require.NoError(t, e.c.updateDenyAllSgPorts())
	require.ElementsMatch(t, aclUUIDs, e.requireDenyLogACLs("audit", ""))
	e.requireMeter(auditMeter, 0)
	require.ElementsMatch(t, []string{"audit-port", "quiet-audit-port"}, e.portGroupMembers(auditPg))

	e.setSg("audit", true, 20)
	require.NoError(t, e.c.updateDenyAllSgPorts())
	require.ElementsMatch(t, aclUUIDs, e.requireDenyLogACLs("audit", auditMeter))
	e.requireMeter(auditMeter, 20)

	// ACLs added to the deny port group by hand are removed.
	extra := genericACL(auditPg, ovnnb.ACLDirectionToLport, util.SecurityGroupAllowPriority, "outport == @"+auditPg+" && ip4", ovnnb.ACLActionAllowRelated, util.ConvertSGTierToOvnTier(util.SecurityGroupAPITierMinimum), nil)
	require.NoError(t, e.c.createPortGroupACLs(auditPg, extra))
	require.NoError(t, e.c.updateDenyAllSgPorts())
	require.ElementsMatch(t, aclUUIDs, e.requireDenyLogACLs("audit", auditMeter))

	// A port that leaves all security groups leaves the deny port groups.
	require.NoError(t, e.nb.SetLogicalSwitchPortExternalIDs("audit-port", map[string]string{sgsKey: ""}))
	require.NoError(t, e.c.updateDenyAllSgPorts())
	require.ElementsMatch(t, []string{"quiet-port"}, e.portGroupMembers(denyAll))
	require.ElementsMatch(t, []string{"quiet-audit-port"}, e.portGroupMembers(auditPg))
}

func TestUpdateDenyAllSgPortsStopsLoggingDeniedTraffic(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*sgLogDeniedEnv)
	}{
		{name: "logging disabled", stop: func(e *sgLogDeniedEnv) { e.setSg("audit", false, 10) }},
		{name: "security group deleted", stop: func(e *sgLogDeniedEnv) {
			require.NoError(e.t, e.indexer.Delete(&kubeovnv1.SecurityGroup{Name: "audit"}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSgLogDeniedEnv(t)
			denyAll := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
			auditPg := ovs.GetSgDenyPortGroupName("audit")
			e.addPort("quiet-port", "10.0.0.2", "quiet")
			e.addPort("audit-port", "10.0.0.3", "audit")
			e.setSg("quiet", false, 0)
			e.setSg("audit", true, 10)
			require.NoError(t, e.c.updateDenyAllSgPorts())
			require.ElementsMatch(t, []string{"audit-port"}, e.portGroupMembers(auditPg))

			tc.stop(e)
			require.NoError(t, e.c.updateDenyAllSgPorts())
			require.ElementsMatch(t, []string{"quiet-port", "audit-port"}, e.portGroupMembers(denyAll))
			pg, err := e.nb.GetPortGroup(auditPg, true)
			require.NoError(t, err)
			require.Nil(t, pg)
			e.requireMeter(sgDenyMeterName(auditPg), 0)
			require.Len(t, e.portGroupACLs(denyAll), len(securityGroupDenyACLs(denyAll)))
		})
	}
}

// failingBackend fails the transactions with an operation that fail matches.
type failingBackend struct {
	*table.Client
	fail func(ovsdb.Operation) bool
}

func (b *failingBackend) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	if slices.ContainsFunc(operations, b.fail) {
		return nil, errors.New("injected transaction failure")
	}
	return b.TransactResults(ctx, operations...)
}

// failTransactions makes the transactions with an operation that fail matches
// fail.
func (e *sgLogDeniedEnv) failTransactions(fail func(ovsdb.Operation) bool) {
	e.c.OVNNbTables = table.NewDatabase(&failingBackend{Client: e.nb.Client, fail: fail}, time.Second, table.RetryPolicy{})
}

func TestUpdateDenyAllSgPortsFailsClosed(t *testing.T) {
	e := newSgLogDeniedEnv(t)
	brokenPg := ovs.GetSgDenyPortGroupName("broken")
	e.failTransactions(func(op ovsdb.Operation) bool {
		return op.Table == ovnnb.PortGroupTable && op.Op == ovsdb.OperationInsert && op.Row["name"] == brokenPg
	})
	e.addPort("audit-port", "10.0.0.2", "audit")
	e.addPort("broken-port", "10.0.0.3", "broken")
	e.addPort("broken-audit-port", "10.0.0.4", "broken/audit")
	e.setSg("audit", true, 0)
	e.setSg("broken", true, 10)

	// The ports of a security group whose deny port group cannot be created
	// stay denied by kubeovn_deny_all, and the other groups are not held up.
	err := e.c.updateDenyAllSgPorts()
	require.ErrorContains(t, err, "injected transaction failure")
	require.ElementsMatch(t, []string{"broken-port"}, e.portGroupMembers(ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)))
	require.ElementsMatch(t, []string{"audit-port", "broken-audit-port"}, e.portGroupMembers(ovs.GetSgDenyPortGroupName("audit")))
	e.requireDenyLogACLs("audit", "")
	// No meter is left behind without a port group to find it through.
	e.requireMeter(sgDenyMeterName(brokenPg), 0)
}

func TestUpdateDenyAllSgPortsEmptiesFailedDenyPortGroup(t *testing.T) {
	e := newSgLogDeniedEnv(t)
	denyAll := ovs.GetSgPortGroupName(util.DenyAllSecurityGroup)
	auditPg := ovs.GetSgDenyPortGroupName("audit")
	tenantPg := ovs.GetSgDenyPortGroupName("tenant")
	e.addPort("audit-port", "10.0.0.2", "audit")
	e.addPort("audit-tenant-port", "10.0.0.3", "audit/tenant")
	e.setSg("audit", true, 0)
	e.setSg("tenant", true, 0)
	require.NoError(t, e.c.updateDenyAllSgPorts())
	require.ElementsMatch(t, []string{"audit-port", "audit-tenant-port"}, e.portGroupMembers(auditPg))

	// The ACLs of the deny port group still log without the new rate limit, so
	// its ports must leave it until they are updated.
	e.setSg("audit", true, 10)
	e.failTransactions(func(op ovsdb.Operation) bool {
		return op.Table == ovnnb.ACLTable && op.Op == ovsdb.OperationUpdate
	})
	require.ErrorContains(t, e.c.updateDenyAllSgPorts(), "injected transaction failure")
	e.requireDenyLogACLs("audit", "")
	require.Empty(t, e.portGroupMembers(auditPg))
	require.ElementsMatch(t, []string{"audit-port"}, e.portGroupMembers(denyAll))
	require.ElementsMatch(t, []string{"audit-tenant-port"}, e.portGroupMembers(tenantPg))

	// The ports return once a retry succeeds.
	e.c.OVNNbTables = e.nb
	require.NoError(t, e.c.updateDenyAllSgPorts())
	e.requireDenyLogACLs("audit", sgDenyMeterName(auditPg))
	require.ElementsMatch(t, []string{"audit-port", "audit-tenant-port"}, e.portGroupMembers(auditPg))
	require.Empty(t, e.portGroupMembers(denyAll))
	require.Empty(t, e.portGroupMembers(tenantPg))
}
