// Package test provides the isolated datapath for integration tests.
package test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
)

// StartDatapath mirrors the order of the fabric-datapath sidecars and init
// containers. The caller must run in a private network namespace.
func StartDatapath(t *testing.T, ctx context.Context, uid string) string {
	t.Helper()
	run := t.TempDir()
	if err := os.WriteFile(filepath.Join(run, "node-id"), []byte(uid), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg := datapath.Config{Run: run, Data: t.TempDir(), Templates: os.Getenv("FABRIC_DB_TEMPLATES")}
	if err := cfg.Seed(); err != nil {
		t.Fatal(err)
	}
	databases := db.New(run)
	t.Cleanup(databases.Close)
	ctx, cancel := context.WithCancel(ctx)
	group, ctx := errgroup.WithContext(ctx)
	t.Cleanup(func() {
		cancel()
		if err := group.Wait(); err != nil {
			t.Error(err)
		}
	})
	daemon := func(name, ctl string, args ...string) {
		group.Go(func() error {
			cmd := exec.CommandContext(ctx, name, append([]string{"--unixctl=" + filepath.Join(run, ctl+".ctl")}, args...)...)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			cmd.Env = append(os.Environ(), "OVS_RUNDIR="+run, "OVN_RUNDIR="+run)
			err := cmd.Run()
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("%s exited: %v", name, err)
		})
	}
	wait := func(probe func() error) {
		t.Helper()
		for {
			err := probe()
			if err == nil {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("datapath startup: %v: %v", context.Cause(ctx), err)
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	for _, base := range []string{db.OVSBase, db.NBBase, db.SBBase} {
		daemon("ovsdb-server", base, "--remote=punix:"+filepath.Join(run, base+db.SocketSuffix), filepath.Join(cfg.Data, base+".db"))
	}
	wait(func() error { return databases.Probe(ctx) })
	ovs := "unix:" + filepath.Join(run, "ovs.sock")
	daemon("ovs-vswitchd", "vswitchd", "--enable-dummy=system", ovs)
	wait(func() error {
		return datapath.CheckDaemon(ctx, run, "vswitchd")
	})
	if err := cfg.InitSwitch(ctx); err != nil {
		t.Fatal(err)
	}
	daemon("ovn-northd", "northd", "--ovnnb-db=unix:"+filepath.Join(run, "nb.sock"), "--ovnsb-db=unix:"+filepath.Join(run, "sb.sock"))
	daemon("ovn-controller", "controller", ovs)
	for _, name := range []string{"northd", "controller"} {
		wait(func() error { return datapath.CheckDaemon(ctx, run, name) })
	}
	wait(func() error { return datapath.Ready(ctx, databases, run) })
	return run
}
