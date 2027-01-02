package test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/ovn-kubernetes/libovsdb/server"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
	"github.com/kubeovn/kube-ovn/v2/internal/db/ovs"
	"github.com/kubeovn/kube-ovn/v2/internal/db/sb"
)

// Databases runs the generated schemas in process. Seed the two applied
// revision counters so tests can exercise writes without a running chassis.
func Databases(t *testing.T) (string, *db.Databases) {
	t.Helper()
	run := t.TempDir()
	start := func(name string, schema ovsdb.DatabaseSchema, build func() (model.ClientDBModel, error), seed model.Model) {
		t.Helper()
		cl, err := build()
		if err != nil {
			t.Fatal(err)
		}
		m, errs := model.NewDatabaseModel(schema, cl)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		log := logr.Discard()
		database := inmemory.NewDatabase(map[string]model.ClientDBModel{schema.Name: cl}, &log)
		srv, err := server.NewOvsdbServer(database, &log, m)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(run, name+".sock")
		done := make(chan error, 1)
		go func() { done <- srv.Serve("unix", path) }()
		for !srv.Ready() {
			select {
			case err := <-done:
				t.Fatalf("start %s: %v", name, err)
			case <-time.After(time.Millisecond):
			}
		}
		t.Cleanup(func() {
			srv.Close()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
		if seed == nil {
			return
		}
		c, err := client.NewOVSDBClient(cl, client.WithEndpoint("unix:"+path), client.WithLogger(&log))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err = c.Connect(t.Context()); err != nil {
			t.Fatal(err)
		}
		ops, err := c.Create(seed)
		if err != nil {
			t.Fatal(err)
		}
		results, err := c.Transact(t.Context(), ops...)
		if err != nil {
			t.Fatal(err)
		}
		if failed, err := ovsdb.CheckOperationResults(results, ops); err != nil {
			t.Fatalf("%v: %v", err, failed)
		}
	}
	start("ovs", ovs.Schema(), ovs.FullDatabaseModel, &ovs.OpenvSwitch{NextCfg: 1, CurCfg: 100})
	start("nb", nb.Schema(), nb.FullDatabaseModel, &nb.NBGlobal{NbCfg: 1, HvCfg: 100})
	start("sb", sb.Schema(), sb.FullDatabaseModel, nil)
	d := db.New(run)
	t.Cleanup(d.Close)
	return run, d
}
