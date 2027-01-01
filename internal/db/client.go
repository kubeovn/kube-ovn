// Package db connects to the three independent databases on this node.
package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

const (
	OVS = "Open_vSwitch"
	NB  = "OVN_Northbound"
	SB  = "OVN_Southbound"
)

// We use explicit select projections against the live schema, without
// subscribing to a replica of all logical flows in the southbound DB.
type identity struct {
	UUID string `ovsdb:"_uuid"`
}

type connection struct {
	endpoint string
	table    string
	mu       sync.Mutex
	client   client.Client
	closed   bool
}

type Databases struct {
	connections map[string]*connection
}

func New(run string) *Databases {
	socket := func(name string) string { return "unix:" + filepath.Join(run, name+".sock") }
	return &Databases{connections: map[string]*connection{
		OVS: {endpoint: socket("ovs"), table: OVS},
		NB:  {endpoint: socket("nb"), table: "NB_Global"},
		SB:  {endpoint: socket("sb"), table: "Chassis"},
	}}
}

func (c *connection) get(ctx context.Context, name string) (client.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("database client closed")
	}
	if c.client != nil {
		if c.client.Connected() {
			return c.client, nil
		}
		c.client.Close()
		c.client = nil
	}
	m, err := model.NewClientDBModel(name, map[string]model.Model{c.table: &identity{}})
	if err != nil {
		return nil, err
	}
	log := logr.Discard()
	cl, err := client.NewOVSDBClient(m, client.WithEndpoint(c.endpoint), client.WithLogger(&log))
	if err != nil {
		return nil, err
	}
	if err = cl.Connect(ctx); err != nil {
		cl.Close()
		return nil, err
	}
	c.client = cl
	return cl, nil
}

func (d *Databases) Close() {
	for _, c := range d.connections {
		c.mu.Lock()
		if c.client != nil {
			c.client.Close()
			c.client = nil
		}
		c.closed = true
		c.mu.Unlock()
	}
}

// Reconnect on the next request. A lost response can mean the write
// committed, so never replay a transaction against a stale snapshot.
func (d *Databases) Transact(ctx context.Context, name string, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	conn := d.connections[name]
	if conn == nil {
		return nil, fmt.Errorf("unknown database %q", name)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cl, err := conn.get(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", name, err)
	}
	result, err := cl.Transact(ctx, ops...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	failures, err := ovsdb.CheckOperationResults(result, ops)
	if len(failures) > 0 {
		failure := failures[0]
		op := failure.Operation()
		return nil, fmt.Errorf("%s %s %s: %w", name, op.Op, op.Table, failure)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return result, nil
}

func (d *Databases) Probe(ctx context.Context) error {
	for name, conn := range d.connections {
		if _, err := d.Transact(ctx, name, Select(conn.table, "_uuid")); err != nil {
			return err
		}
	}
	return nil
}

func (d *Databases) CheckChassis(ctx context.Context, uid string) error {
	result, err := d.Transact(ctx, SB, Select("Chassis", "name"))
	if err != nil {
		return err
	}
	rows := result[0].Rows
	if uid == "" || len(rows) != 1 || rows[0]["name"] != uid {
		return fmt.Errorf("expected only local OVN chassis %q, got %v", uid, rows)
	}
	return nil
}

func (d *Databases) Init(ctx context.Context) error {
	for _, root := range []struct{ name, table, cfg string }{{OVS, OVS, "next_cfg"}, {NB, "NB_Global", "nb_cfg"}} {
		result, err := d.Transact(ctx, root.name, Select(root.table, "_uuid"))
		if err != nil {
			return err
		}
		if len(result[0].Rows) == 0 {
			// Both singleton tables have maxRows=1 in their schemas.
			_, err = d.Transact(ctx, root.name, ovsdb.Operation{Op: ovsdb.OperationInsert, Table: root.table, Row: ovsdb.Row{root.cfg: 0}})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func Select(table string, columns ...string) ovsdb.Operation {
	return ovsdb.Operation{Op: ovsdb.OperationSelect, Table: table, Columns: columns}
}

func Equal(column string, value any) ovsdb.Condition {
	return ovsdb.NewCondition(column, ovsdb.ConditionEqual, value)
}

func UUID(id string) ovsdb.UUID { return ovsdb.UUID{GoUUID: id} }
func ID(row ovsdb.Row) string   { return row["_uuid"].(ovsdb.UUID).GoUUID }

func IDs(value any) []string {
	if single, ok := value.(ovsdb.UUID); ok {
		return []string{single.GoUUID}
	}
	set, _ := value.(ovsdb.OvsSet)
	ids := make([]string, 0, len(set.GoSet))
	for _, v := range set.GoSet {
		ids = append(ids, v.(ovsdb.UUID).GoUUID)
	}
	return ids
}

func Set(values ...any) ovsdb.OvsSet { return ovsdb.OvsSet{GoSet: values} }

func Map(values map[string]string) ovsdb.OvsMap {
	m := ovsdb.OvsMap{GoMap: make(map[any]any, len(values))}
	for k, v := range values {
		m.GoMap[k] = v
	}
	return m
}

func StringMap(value any) map[string]string {
	m, _ := value.(ovsdb.OvsMap)
	result := make(map[string]string, len(m.GoMap))
	for k, v := range m.GoMap {
		result[k.(string)] = v.(string)
	}
	return result
}

// A zero-time wait aborts this transaction if another writer changed the
// ownership or mapping used to build it. Ignore volatile status columns.
func verifyColumn(table string, row ovsdb.Row, column string) ovsdb.Operation {
	return ovsdb.Operation{
		Op: ovsdb.OperationWait, Table: table, Timeout: new(int), Until: "==",
		Where:   byID(row),
		Columns: []string{column}, Rows: []ovsdb.Row{{column: row[column]}},
	}
}

func waitConfig(table string, row ovsdb.Row, column string, goal any, timeout int) ovsdb.Operation {
	return ovsdb.Operation{
		Op: ovsdb.OperationWait, Table: table, Timeout: &timeout,
		Where: append(byID(row), ovsdb.NewCondition(column, ovsdb.ConditionGreaterThanOrEqual, goal)),
		Until: "==", Columns: []string{"_uuid"}, Rows: []ovsdb.Row{{"_uuid": row["_uuid"]}},
	}
}

func selectByName(table, name string, columns ...string) ovsdb.Operation {
	op := Select(table, columns...)
	op.Where = []ovsdb.Condition{Equal("name", name)}
	return op
}

func byID(row ovsdb.Row) []ovsdb.Condition { return []ovsdb.Condition{Equal("_uuid", row["_uuid"])} }
