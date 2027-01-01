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
	s := datapath.Config{Run: t.TempDir(), Data: t.TempDir()}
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

func TestSeed(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	s := datapath.Config{Data: t.TempDir(), Templates: t.TempDir()}
	if err := s.Seed(); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	names := []string{"ovs.db", "nb.db", "sb.db"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(s.Templates, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.Seed(); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			path := filepath.Join(s.Data, name)
			data, err := os.ReadFile(path)
			if err != nil || string(data) != name {
				t.Fatalf("%s: %s %v", path, data, err)
			}
		}
		s.Templates = t.TempDir()
	}
	if err := os.Truncate(filepath.Join(s.Data, "nb.db"), 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(); err == nil || !strings.Contains(err.Error(), "invalid database") {
		t.Fatal(err)
	}
}

func TestSwitchNodeIdentity(t *testing.T) {
	run, databases := test.Databases(t)
	s := datapath.Config{Run: run, Data: t.TempDir()}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := databases.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if err := datapath.Ready(ctx, databases, run); !os.IsNotExist(err) {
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
	if err := datapath.Ready(ctx, databases, run); err == nil {
		t.Fatal("ready without a chassis")
	}
}
