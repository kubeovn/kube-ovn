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

	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"golang.org/x/sync/errgroup"
)

// StartDatapath mirrors the order of the fabric-datapath sidecars and init
// containers. The caller must run in a private network namespace.
func StartDatapath(t *testing.T, ctx context.Context, uid string) string {
	t.Helper()
	run := t.TempDir()
	if err := os.WriteFile(filepath.Join(run, "node-id"), []byte(uid), 0o640); err != nil {
		t.Fatal(err)
	}
	sup := datapath.Supervisor{
		Run: run, Data: t.TempDir(),
		OVNSchemaDir: os.Getenv("OVN_SCHEMA_DIR"),
		OVSSchemaDir: os.Getenv("OVS_SCHEMA_DIR"),
	}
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
	group.Go(func() error { return sup.Start(ctx) })
	wait(func() error { return datapath.Probe(ctx, run, false) })
	ovs := "unix:" + filepath.Join(run, "ovs.sock")
	daemon("ovs-vswitchd", "vswitchd", "--enable-dummy=system", ovs)
	wait(func() error {
		return exec.CommandContext(ctx, "ovs-appctl", "-t", filepath.Join(run, "vswitchd.ctl"), "version").Run()
	})
	if err := sup.InitSwitch(ctx); err != nil {
		t.Fatal(err)
	}
	daemon("ovn-northd", "northd", "--ovnnb-db=unix:"+filepath.Join(run, "nb.sock"), "--ovnsb-db=unix:"+filepath.Join(run, "sb.sock"))
	daemon("ovn-controller", "controller", ovs)
	wait(func() error { return datapath.Probe(ctx, run, true) })
	return run
}
