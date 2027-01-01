package datapath_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/datapath"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestPrepare(t *testing.T) {
	s := datapath.Supervisor{Run: t.TempDir(), Data: t.TempDir()}
	for range 2 {
		if err := s.Prepare(); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{s.Run, s.Data} {
			info, err := os.Stat(path)
			if err != nil || info.Mode()&(os.ModeSticky|os.ModePerm) != os.ModeSticky|0o770 {
				t.Fatalf("mount %s: %v, %v", path, info, err)
			}
		}
	}
	s.Data = filepath.Join(s.Run, "missing")
	if err := s.Prepare(); !os.IsNotExist(err) {
		t.Fatalf("missing mount: %v", err)
	}
}

func TestServerStartup(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	s := datapath.Supervisor{Run: t.TempDir(), Data: t.TempDir(), OVSSchemaDir: "/ovs", OVNSchemaDir: "/ovn"}
	if err := s.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "create ") {
		t.Fatalf("missing ovsdb-tool: %v", err)
	}
	write := func(name, script string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("ovsdb-tool", `
[ "$1" = create ] || exit 1
echo "$3" > "$2"
`)
	write("ovsdb-server", "exit 1")
	for range 2 {
		if err := s.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "stopped unexpectedly") {
			t.Fatalf("server failure: %v", err)
		}
		for name, schema := range map[string]string{"ovs": "/ovs/vswitch.ovsschema", "nb": "/ovn/ovn-nb.ovsschema", "sb": "/ovn/ovn-sb.ovsschema"} {
			data, err := os.ReadFile(filepath.Join(s.Data, name+".db"))
			if err != nil || strings.TrimSpace(string(data)) != schema {
				t.Fatalf("%s schema: %q, %v", name, data, err)
			}
		}
		write("ovsdb-tool", "exit 1")
	}
}

func TestSwitchNodeIdentity(t *testing.T) {
	run, _ := test.Databases(t)
	s := datapath.Supervisor{Run: run, Data: t.TempDir()}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := datapath.Probe(ctx, run, false); err != nil {
		t.Fatal(err)
	}
	if err := datapath.Probe(ctx, run, true); !os.IsNotExist(err) {
		t.Fatalf("missing node identity: %v", err)
	}
	for dir, uid := range map[string]string{run: "new-node\n", s.Data: "previous-node"} {
		if err := os.WriteFile(filepath.Join(dir, "node-id"), []byte(uid), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.InitSwitch(ctx); err == nil || !strings.Contains(err.Error(), "another node") {
		t.Fatalf("reused foreign database: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(s.Data, "node-id")); err != nil || string(data) != "previous-node" {
		t.Fatalf("replaced identity: %q, %v", data, err)
	}
	if err := datapath.Probe(ctx, run, true); err == nil {
		t.Fatal("ready without a chassis")
	}
}
