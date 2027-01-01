// Package datapath supervises one independent OVS and OVN installation.
package datapath

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/state"
	"golang.org/x/sync/errgroup"
)

type Supervisor struct {
	Run, Data, OVSSchemaDir, OVNSchemaDir string
}

// Prepare is the short-lived root init container. The two mounts are
// dedicated to this datapath. Keep their parent host directories untouched.
func (s Supervisor) Prepare() error {
	for _, dir := range []string{s.Run, s.Data} {
		// DirectoryOrCreate gives us root-owned directories. The owner
		// can assign its own primary group without CAP_CHOWN.
		if err := os.Chown(dir, -1, os.Getegid()); err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o770|os.ModeSticky); err != nil {
			return err
		}
	}
	return nil
}

// Start runs the three local databases as one sidecar. If any server
// exits, stop its siblings before Kubernetes restarts the container.
func (s Supervisor) Start(ctx context.Context) error {
	schemas := map[string]string{
		"ovs": filepath.Join(s.OVSSchemaDir, "vswitch.ovsschema"),
		"nb":  filepath.Join(s.OVNSchemaDir, "ovn-nb.ovsschema"),
		"sb":  filepath.Join(s.OVNSchemaDir, "ovn-sb.ovsschema"),
	}
	for name, schema := range schemas {
		path := filepath.Join(s.Data, name+".db")
		if _, err := os.Stat(path); os.IsNotExist(err) {
			cmd := exec.CommandContext(ctx, "ovsdb-tool", "create", path, schema)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("create %s: %s: %w", path, out, err)
			}
		} else if err != nil {
			return err
		}
	}
	group, ctx := errgroup.WithContext(ctx)
	for name := range schemas {
		group.Go(func() error {
			cmd := exec.CommandContext(ctx, "ovsdb-server",
				"--unixctl="+filepath.Join(s.Run, name+".ctl"),
				"--remote=punix:"+filepath.Join(s.Run, name+".sock"),
				filepath.Join(s.Data, name+".db"))
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 5 * time.Second
			err := cmd.Run()
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("ovsdb-server %s stopped unexpectedly: %v", name, err)
		})
	}
	return group.Wait()
}

// InitSwitch runs after the database and vswitchd sidecars are up.
func (s Supervisor) InitSwitch(ctx context.Context) error {
	databases := db.New(s.Run)
	defer databases.Close()
	if err := databases.Init(ctx); err != nil {
		return err
	}
	// Only the authenticated node agent can supply the Kubernetes node UID.
	var uid string
	for uid == "" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
			id, err := os.ReadFile(filepath.Join(s.Run, "node-id"))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			uid = strings.TrimSpace(string(id))
		}
	}
	path := filepath.Join(s.Data, "node-id")
	if old, err := os.ReadFile(path); err == nil && string(old) != uid {
		return errors.New("OVS database belongs to another node")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := state.Write(path, []byte(uid), 0o600); err != nil {
		return err
	}
	return databases.InitSwitch(ctx, uid, "unix:"+filepath.Join(s.Run, "sb.sock"))
}

func Probe(ctx context.Context, run string, ready bool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	databases := db.New(run)
	defer databases.Close()
	if err := databases.Probe(ctx); err != nil || !ready {
		return err
	}
	id, err := os.ReadFile(filepath.Join(run, "node-id"))
	if err != nil {
		return err
	}
	return databases.CheckChassis(ctx, strings.TrimSpace(string(id)))
}
