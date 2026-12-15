package ovs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ovsclient "github.com/kubeovn/kube-ovn/pkg/ovsdb/client"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestExternalLBLocalPort(t *testing.T) {
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	_, sock := newOVSDBServer(t, "external-lb-nb", dbModel, ovnnb.Schema())
	client, err := newOvnNbClient(t, "unix:"+sock, 5)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	require.NoError(t, client.CreateBareLogicalSwitch("underlay"))
	name := util.ExternalLBLocalPortName("underlay")
	require.NoError(t, client.ReconcileExternalLBLocalPort("underlay", "uid", false))
	require.NoError(t, client.ReconcileExternalLBLocalPort("underlay", "uid", true))
	port, err := client.GetLogicalSwitchPort(name, false)
	require.NoError(t, err)
	uuid := port.UUID
	require.Equal(t, "localport", port.Type)
	require.Equal(t, []string{"unknown"}, port.Addresses)
	require.Empty(t, port.PortSecurity)
	require.Equal(t, "true", port.Options[util.ExternalLBDiscoveryOption])
	require.NoError(t, client.ReconcileExternalLBLocalPort("underlay", "uid", true))
	port, err = client.GetLogicalSwitchPort(name, false)
	require.NoError(t, err)
	require.Equal(t, uuid, port.UUID)
	port.Addresses = []string{"02:00:00:00:00:01"}
	port.PortSecurity = []string{"02:00:00:00:00:01"}
	port.Options = nil
	require.NoError(t, client.UpdateLogicalSwitchPort(port, &port.Addresses, &port.PortSecurity, &port.Options))
	require.NoError(t, client.ReconcileExternalLBLocalPort("underlay", "uid", true))
	port, err = client.GetLogicalSwitchPort(name, false)
	require.NoError(t, err)
	require.Equal(t, []string{"unknown"}, port.Addresses)
	require.Empty(t, port.PortSecurity)
	require.Equal(t, "true", port.Options[util.ExternalLBDiscoveryOption])
	require.NoError(t, client.CreateBareLogicalSwitch("drifted"))
	require.NoError(t, client.EnsureLogicalSwitchPortParent(name, "drifted"))
	require.NoError(t, client.ReconcileExternalLBLocalPort("underlay", "uid", false))
	port, err = client.GetLogicalSwitchPort(name, true)
	require.NoError(t, err)
	require.Nil(t, port)
	require.NoError(t, client.CreateBareLogicalSwitchPort("underlay", name, "", "02:00:00:00:00:02"))
	require.ErrorContains(t, client.ReconcileExternalLBLocalPort("underlay", "uid", true), "not owned")
	require.NoError(t, client.ReconcileExternalLBLocalPort("underlay", "uid", false))
}

func TestExternalLBLocalPortNameMigration(t *testing.T) {
	dbModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	_, sock := newOVSDBServer(t, "external-lb-migration-nb", dbModel, ovnnb.Schema())
	client, err := newOvnNbClient(t, "unix:"+sock, 5)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	const subnet = "underlay"
	const legacyName = "external-lb." + subnet
	require.NoError(t, client.CreateBareLogicalSwitch(subnet))
	require.NoError(t, client.CreateBareLogicalSwitch("pods"))
	require.NoError(t, client.CreateBareLogicalSwitchPort("pods", legacyName, "", "02:00:00:00:00:02"))
	podPort, err := client.GetLogicalSwitchPort(legacyName, false)
	require.NoError(t, err)
	require.NoError(t, client.ReconcileExternalLBLocalPort(subnet, "uid", true))
	original, err := client.GetLogicalSwitchPort(legacyName, false)
	require.NoError(t, err)
	require.Equal(t, podPort.UUID, original.UUID)
	require.Equal(t, "pods", original.ExternalIDs[LogicalSwitchKey])
	current, err := client.GetLogicalSwitchPort(util.ExternalLBLocalPortName(subnet), false)
	require.NoError(t, err)
	require.Equal(t, "localport", current.Type)
	require.NoError(t, client.DeleteLogicalSwitchPortByUUID("pods", podPort.UUID))
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		port, err := client.GetLogicalSwitchPort(legacyName, true)
		assert.NoError(t, err)
		assert.Nil(t, port)
	}, time.Second, 10*time.Millisecond)

	legacy := &ovnnb.LogicalSwitchPort{
		UUID: ovsclient.NamedUUID(), Name: legacyName, Type: "localport", Addresses: []string{"unknown"},
		ExternalIDs: current.ExternalIDs,
	}
	require.NoError(t, client.createLSPIfAbsent(subnet, legacy))
	legacy, err = client.GetLogicalSwitchPort(legacyName, false)
	require.NoError(t, err)
	claimed := *legacy
	claimed.Type = ""
	claimed.ExternalIDs = map[string]string{LogicalSwitchKey: subnet, "vendor": util.CniTypeName}
	require.NoError(t, client.UpdateLogicalSwitchPort(&claimed, &claimed.Type, &claimed.ExternalIDs))
	require.ErrorContains(t, client.deleteExternalLBLocalPort(legacy), "changed during reconciliation")
	original, err = client.GetLogicalSwitchPort(legacyName, false)
	require.NoError(t, err)
	require.Equal(t, legacy.UUID, original.UUID)
	require.Empty(t, original.Type)
	require.NoError(t, client.UpdateLogicalSwitchPort(legacy, &legacy.Type, &legacy.ExternalIDs))
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		port, err := client.GetLogicalSwitchPort(legacyName, false)
		if assert.NoError(t, err) {
			assert.Equal(t, legacy.Type, port.Type)
		}
	}, time.Second, 10*time.Millisecond)
	require.NoError(t, client.ReconcileExternalLBLocalPort(subnet, "uid", true))
	original, err = client.GetLogicalSwitchPort(legacyName, true)
	require.NoError(t, err)
	require.Nil(t, original)
}
