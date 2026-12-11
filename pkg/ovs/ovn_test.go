package ovs

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnsb"
)

func TestNewLegacyClient(t *testing.T) {
	timeout := 30
	client := NewLegacyClient(timeout)
	require.NotNil(t, client)
	require.Equal(t, timeout, client.OvnTimeout)
}

func TestConstructWaitForNameNotExistsOperation(t *testing.T) {
	name := "test-name"
	table := "test-table"
	op := ConstructWaitForNameNotExistsOperation(name, table)

	require.Equal(t, ovsdb.OperationWait, op.Op)
	require.Equal(t, table, op.Table)
	require.Equal(t, OVSDBWaitTimeout, *op.Timeout)
	require.Equal(t, []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: name}}, op.Where)
	require.Equal(t, []string{"name"}, op.Columns)
	require.Equal(t, string(ovsdb.WaitConditionNotEqual), op.Until)
	require.Equal(t, []ovsdb.Row{{"name": name}}, op.Rows)
}

func TestConstructWaitForUniqueOperation(t *testing.T) {
	table := "test-table"
	column := "test-column"
	value := "test-value"
	op := ConstructWaitForUniqueOperation(table, column, value)

	require.Equal(t, ovsdb.OperationWait, op.Op)
	require.Equal(t, table, op.Table)
	require.Equal(t, OVSDBWaitTimeout, *op.Timeout)
	require.Equal(t, []ovsdb.Condition{{Column: column, Function: ovsdb.ConditionEqual, Value: value}}, op.Where)
	require.Equal(t, []string{column}, op.Columns)
	require.Equal(t, string(ovsdb.WaitConditionNotEqual), op.Until)
	require.Equal(t, []ovsdb.Row{{column: value}}, op.Rows)
}

func TestOvnModelsSupportPreviousSchema(t *testing.T) {
	t.Run("northbound", func(t *testing.T) {
		// OVN 26.03 has no Address_Set options and requires a single outport.
		schema := ovnnb.Schema()
		delete(schema.Tables[ovnnb.AddressSetTable].Columns, "options")
		schema.Tables[ovnnb.NetworkFunctionTable].Columns["outport"] = &ovsdb.ColumnSchema{Type: ovsdb.TypeUUID}

		clientModel, err := ovnnb.FullDatabaseModel()
		require.NoError(t, err)
		_, errs := model.NewDatabaseModel(schema, clientModel)
		require.Empty(t, errs)
	})

	t.Run("southbound", func(t *testing.T) {
		schema := ovnsb.Schema()
		delete(schema.Tables[ovnsb.AddressSetTable].Columns, "options")
		delete(schema.Tables[ovnsb.SBGlobalTable].Columns, "nb_cfg_timestamp")

		clientModel, err := ovnsb.FullDatabaseModel()
		require.NoError(t, err)
		_, errs := model.NewDatabaseModel(schema, clientModel)
		require.Empty(t, errs)
	})
}

func TestOvnNbAddressSetUpdateWithServerOnlyOptions(t *testing.T) {
	type addressSetWithOptions struct {
		UUID        string            `ovsdb:"_uuid"`
		Addresses   []string          `ovsdb:"addresses"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
		Name        string            `ovsdb:"name"`
		Options     map[string]string `ovsdb:"options"`
	}

	serverModel, err := ovnnb.FullDatabaseModel()
	require.NoError(t, err)
	serverModel.Types()[ovnnb.AddressSetTable] = reflect.TypeFor[*addressSetWithOptions]()
	_, socket := newOVSDBServer(t, "nb-address-set-options", serverModel, ovnnb.Schema())
	nb, err := NewOvnNbClient("unix:"+socket, 3, 3, 0, 1)
	require.NoError(t, err)
	t.Cleanup(nb.Close)
	require.NoError(t, nb.CreateAddressSet("test_as", nil))

	options, err := ovsdb.NewOvsMap(map[string]string{"test": "value"})
	require.NoError(t, err)
	addresses, err := ovsdb.NewOvsSet([]string{"192.0.2.1"})
	require.NoError(t, err)
	require.NoError(t, nb.Transact("update-address-set-with-options", []ovsdb.Operation{{
		Op:    ovsdb.OperationUpdate,
		Table: ovnnb.AddressSetTable,
		Where: []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: "test_as"}},
		Row:   ovsdb.Row{"addresses": addresses, "options": options},
	}}))

	require.Eventually(t, func() bool {
		addressSet, err := nb.GetAddressSet("test_as", false)
		return err == nil && slices.Equal(addressSet.Addresses, []string{"192.0.2.1"})
	}, time.Second, 10*time.Millisecond)
}

func (suite *OvnClientTestSuite) testNewOvnNbClient() {
	t := suite.T()

	ovnNbTimeout := 5
	ovsDbConTimeout := 10
	ovsDbInactivityTimeout := 20

	clientSchema := ovnnb.Schema()
	clientDBModel, err := ovnnb.FullDatabaseModel()
	require.NoError(suite.T(), err)

	_, sock := newOVSDBServer(suite.T(), "test-nb-client", clientDBModel, clientSchema)
	endpoint := "unix:" + sock
	require.FileExists(suite.T(), sock)

	t.Run("successful client creation", func(t *testing.T) {
		client, err := NewOvnNbClient(endpoint, ovnNbTimeout, ovsDbConTimeout, ovsDbInactivityTimeout, 1)
		require.NoError(t, err)
		require.NotNil(t, client)
		require.Equal(t, time.Duration(ovnNbTimeout)*time.Second, client.Timeout)
	})

	t.Run("ovsdb client error with max retry", func(t *testing.T) {
		client, err := NewOvnNbClient("invalid addr", 5, 10, 20, 1)
		require.Error(t, err)
		require.Nil(t, client)
	})
}

func (suite *OvnClientTestSuite) testNewOvnSbClient() {
	t := suite.T()

	ovnSbTimeout := 5
	ovsDbConTimeout := 10
	ovsDbInactivityTimeout := 20

	clientSchema := ovnsb.Schema()
	clientDBModel, err := ovnsb.FullDatabaseModel()
	require.NoError(suite.T(), err)

	_, sock := newOVSDBServer(suite.T(), "test-sb-client", clientDBModel, clientSchema)
	endpoint := "unix:" + sock
	require.FileExists(suite.T(), sock)

	t.Run("successful client creation", func(t *testing.T) {
		client, err := NewOvnSbClient(endpoint, ovnSbTimeout, ovsDbConTimeout, ovsDbInactivityTimeout, 1)
		require.NoError(t, err)
		require.NotNil(t, client)
		require.Equal(t, time.Duration(ovnSbTimeout)*time.Second, client.Timeout)
	})

	t.Run("ovsdb client error with max retry", func(t *testing.T) {
		client, err := NewOvnSbClient("invalid addr", 5, 10, 20, 1)
		require.Error(t, err)
		require.Nil(t, client)
	})
}
