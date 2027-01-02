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

	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/db/ovs"
	"github.com/kubeovn/kube-ovn/v2/internal/db/sb"
)

const (
	OVS = ovs.DatabaseName
	NB  = nb.DatabaseName
	SB  = sb.DatabaseName

	OVSBase      = "ovs"
	NBBase       = "nb"
	SBBase       = "sb"
	SocketSuffix = ".sock"

	transactionTimeout = 15 * time.Second
	ovnWaitMillis      = int(transactionTimeout / time.Millisecond)
	ovsWaitMillis      = 10000
)

type connection struct {
	endpoint string
	schema   func() (model.ClientDBModel, error)
	mu       sync.Mutex
	client   client.Client
	closed   bool
}

type Databases struct {
	connections map[string]*connection
}

func SocketEndpoint(run, name string) string {
	return "unix:" + filepath.Join(run, name+SocketSuffix)
}

func New(run string) *Databases {
	return &Databases{connections: map[string]*connection{
		OVS: {endpoint: SocketEndpoint(run, OVSBase), schema: ovs.FullDatabaseModel},
		NB:  {endpoint: SocketEndpoint(run, NBBase), schema: nb.FullDatabaseModel},
		SB:  {endpoint: SocketEndpoint(run, SBBase), schema: sb.FullDatabaseModel},
	}}
}

func (c *connection) get(ctx context.Context) (client.Client, error) {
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
	m, err := c.schema()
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

// Each batch uses server-side selects. No node needs to mirror every
// logical flow in the southbound database.
type transaction struct {
	client.Client
	name string
	ops  []ovsdb.Operation
	err  error
}

func (d *Databases) transaction(ctx context.Context, name string) (*transaction, error) {
	conn := d.connections[name]
	if conn == nil {
		return nil, fmt.Errorf("unknown database %q", name)
	}
	ctx, cancel := context.WithTimeout(ctx, transactionTimeout)
	defer cancel()
	cl, err := conn.get(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", name, err)
	}
	return &transaction{Client: cl, name: name}, nil
}

// A model conversion error must abort the entire batch.
func (tx *transaction) add(ops []ovsdb.Operation, err error) {
	if tx.err != nil {
		return
	}
	tx.err = err
	tx.ops = append(tx.ops, ops...)
}

// Each destination is a pointer to a slice of generated model pointers,
// one per selected table. Never replay a write after a lost response.
func (tx *transaction) run(ctx context.Context, destinations ...any) error {
	if tx.err != nil {
		return fmt.Errorf("build %s transaction: %w", tx.name, tx.err)
	}
	ctx, cancel := context.WithTimeout(ctx, transactionTimeout)
	defer cancel()
	ops := tx.ops
	tx.ops = nil
	result, err := tx.Transact(ctx, ops...)
	if err != nil {
		return fmt.Errorf("%s: %w", tx.name, err)
	}
	failures, err := ovsdb.CheckOperationResults(result, ops)
	if len(failures) > 0 {
		failure := failures[0]
		op := failure.Operation()
		return fmt.Errorf("%s %s %s: %w", tx.name, op.Op, op.Table, failure)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", tx.name, err)
	}
	for _, dst := range destinations {
		if err := tx.GetSelectResults(ops, result, dst); err != nil {
			return fmt.Errorf("decode %s %T: %w", tx.name, dst, err)
		}
	}
	return nil
}

func equal[T any](field *T, value T) model.Condition {
	return model.Condition{Field: field, Function: ovsdb.ConditionEqual, Value: value}
}

// A zero-time wait aborts the write if the snapshot has changed.
func (tx *transaction) verify(m model.Model, fields ...any) {
	tx.add(tx.Where(m).Wait(ovsdb.WaitConditionEqual, new(0), m, fields...))
}

func (tx *transaction) waitConfig(m model.Model, id *string, column *int, goal, timeout int) {
	applied := model.Condition{Field: column, Function: ovsdb.ConditionGreaterThanOrEqual, Value: goal}
	tx.add(tx.WhereAll(m, equal(id, *id), applied).Wait(ovsdb.WaitConditionEqual, &timeout, m, id))
}

func first[T any](rows []*T) *T {
	if len(rows) == 0 {
		return nil
	}
	return rows[0]
}

func List[T any](ctx context.Context, d *Databases, name string) ([]*T, error) {
	tx, err := d.transaction(ctx, name)
	if err != nil {
		return nil, err
	}
	tx.add(tx.Select(new(T)))
	var rows []*T
	if err := tx.run(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func (d *Databases) Probe(ctx context.Context, names ...string) error {
	ctx, cancel := context.WithTimeout(ctx, transactionTimeout)
	defer cancel()
	if len(names) == 0 {
		names = []string{OVS, NB, SB}
	}
	for _, name := range names {
		conn := d.connections[name]
		if conn == nil {
			return fmt.Errorf("unknown database %q", name)
		}
		cl, err := conn.get(ctx)
		if err != nil {
			return fmt.Errorf("connect %s: %w", name, err)
		}
		if err := cl.Echo(ctx); err != nil {
			return fmt.Errorf("probe %s: %w", name, err)
		}
	}
	return nil
}

func (d *Databases) CheckChassis(ctx context.Context, uid string) error {
	tx, err := d.transaction(ctx, SB)
	if err != nil {
		return err
	}
	var rows []*sb.Chassis
	var chassis sb.Chassis
	tx.add(tx.Select(&chassis, &chassis.Name))
	if err := tx.run(ctx, &rows); err != nil {
		return err
	}
	if len(rows) != 1 {
		return fmt.Errorf("expected only local OVN chassis %q, got %d chassis", uid, len(rows))
	}
	if uid == "" || rows[0].Name != uid {
		return fmt.Errorf("expected local OVN chassis %q, got %q", uid, rows[0].Name)
	}
	return nil
}

func initSingleton[T any](ctx context.Context, d *Databases, name string, root *T) error {
	rows, err := List[T](ctx, d, name)
	if err != nil || len(rows) > 0 {
		return err
	}
	tx, err := d.transaction(ctx, name)
	if err != nil {
		return err
	}
	tx.add(tx.Create(root))
	return tx.run(ctx)
}

func (d *Databases) Init(ctx context.Context) error {
	// Start the counters at one so Create emits a non-empty insert.
	if err := initSingleton(ctx, d, OVS, &ovs.OpenvSwitch{NextCfg: 1}); err != nil {
		return err
	}
	return initSingleton(ctx, d, NB, &nb.NBGlobal{NbCfg: 1})
}
