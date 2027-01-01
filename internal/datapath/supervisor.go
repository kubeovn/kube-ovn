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

const (
	RunSubdir          = db.OVSBase
	NodeIDFile         = "node-id"
	databaseSuffix     = ".db"
	runtimeDirMode     = 0o770 | os.ModeSticky
	shutdownDelay      = 5 * time.Second
	nodeIDPollInterval = 250 * time.Millisecond
	probeTimeout       = 2 * time.Second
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
		if err := os.Chmod(dir, runtimeDirMode); err != nil {
			return err
		}
	}
	return nil
}

// Start runs the three local databases as one sidecar. If any server
// exits, stop its siblings before Kubernetes restarts the container.
func (s Supervisor) Start(ctx context.Context) error {
	schemas := map[string]string{
		db.OVSBase: filepath.Join(s.OVSSchemaDir, "vswitch.ovsschema"),
		db.NBBase:  filepath.Join(s.OVNSchemaDir, "ovn-nb.ovsschema"),
		db.SBBase:  filepath.Join(s.OVNSchemaDir, "ovn-sb.ovsschema"),
	}
	for name, schema := range schemas {
		path := filepath.Join(s.Data, name+databaseSuffix)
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
				"--remote=punix:"+filepath.Join(s.Run, name+db.SocketSuffix),
				filepath.Join(s.Data, name+databaseSuffix))
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = shutdownDelay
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
		case <-time.After(nodeIDPollInterval):
			id, err := os.ReadFile(filepath.Join(s.Run, NodeIDFile))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			uid = strings.TrimSpace(string(id))
		}
	}
	path := filepath.Join(s.Data, NodeIDFile)
	if old, err := os.ReadFile(path); err == nil && string(old) != uid {
		return errors.New("OVS database belongs to another node")
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := state.Write(path, []byte(uid), state.PrivateFileMode); err != nil {
		return err
	}
	return databases.InitSwitch(ctx, uid, db.SocketEndpoint(s.Run, db.SBBase))
}

func Probe(ctx context.Context, run string, ready bool) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	databases := db.New(run)
	defer databases.Close()
	if err := databases.Probe(ctx); err != nil || !ready {
		return err
	}
	id, err := os.ReadFile(filepath.Join(run, NodeIDFile))
	if err != nil {
		return err
	}
	return databases.CheckChassis(ctx, strings.TrimSpace(string(id)))
}
