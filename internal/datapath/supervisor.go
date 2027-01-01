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
	"sync"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/state"
)

type Supervisor struct {
	Run, Data, OVSSchemaDir, OVNSchemaDir string
	Dummy                                 bool
}

func (s Supervisor) serve(ctx context.Context, wg *sync.WaitGroup, exit chan<- error, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "OVS_RUNDIR="+s.Run, "OVN_RUNDIR="+s.Run)
	if err := cmd.Start(); err != nil {
		return err
	}
	wg.Go(func() { exit <- fmt.Errorf("%s stopped: %v", name, cmd.Wait()) })
	return nil
}

func execTool(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %s: %w", name, out, err)
	}
	return nil
}

func (s Supervisor) Start(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	for _, dir := range []string{s.Data, s.Run} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	exit := make(chan error, 6)
	socket := func(name string) string { return filepath.Join(s.Run, name+".sock") }
	db := func(name string) string { return "unix:" + socket(name) }
	ctl := func(name string) string { return "--unixctl=" + filepath.Join(s.Run, name+".ctl") }
	for name, schema := range map[string]string{"ovs": filepath.Join(s.OVSSchemaDir, "vswitch.ovsschema"), "nb": filepath.Join(s.OVNSchemaDir, "ovn-nb.ovsschema"), "sb": filepath.Join(s.OVNSchemaDir, "ovn-sb.ovsschema")} {
		path := filepath.Join(s.Data, name+".db")
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if err = execTool(ctx, "ovsdb-tool", "create", path, schema); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := s.serve(ctx, &wg, exit, "ovsdb-server", ctl(name), "--remote=punix:"+socket(name), path); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-exit:
			return err
		case <-time.After(200 * time.Millisecond):
		}
		ok := true
		for _, name := range []string{"ovs", "nb", "sb"} {
			if execTool(ctx, "ovsdb-client", "--timeout=2", "list-dbs", db(name)) != nil {
				ok = false
				break
			}
		}
		if ok {
			break
		}
	}
	if err := execTool(ctx, "ovs-vsctl", "--db="+db("ovs"), "--no-wait", "init"); err != nil {
		return err
	}
	if err := execTool(ctx, "ovn-nbctl", "--db="+db("nb"), "init"); err != nil {
		return err
	}
	args := []string{ctl("vswitchd"), db("ovs")}
	if s.Dummy {
		args = append(args, "--enable-dummy=system")
	}
	if err := s.serve(ctx, &wg, exit, "ovs-vswitchd", args...); err != nil {
		return err
	}
	if err := s.serve(ctx, &wg, exit, "ovn-northd", ctl("northd"), "--ovnnb-db="+db("nb"), "--ovnsb-db="+db("sb")); err != nil {
		return err
	}
	// Only the authenticated node agent can supply the Kubernetes node UID.
	var uid string
	for uid == "" {
		select {
		case <-ctx.Done():
			return nil
		case err := <-exit:
			return err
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
	if err := execTool(ctx, "ovs-vsctl", "--timeout=10", "--db="+db("ovs"), "set", "Open_vSwitch", ".", "external_ids:system-id="+uid, "external_ids:ovn-remote=\""+db("sb")+"\"", "external_ids:ovn-encap-type=geneve", "external_ids:ovn-encap-ip=127.0.0.1", "--", "--may-exist", "add-br", "br-int", "--", "set", "Bridge", "br-int", "fail_mode=secure"); err != nil {
		return err
	}
	if err := s.serve(ctx, &wg, exit, "ovn-controller", ctl("controller"), db("ovs")); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-exit:
		return err
	}
}

func Probe(ctx context.Context, run string, ready bool) error {
	for _, name := range []string{"ovs", "nb", "sb"} {
		if err := execTool(ctx, "ovsdb-client", "--timeout=1", "list-dbs", "unix:"+filepath.Join(run, name+".sock")); err != nil {
			return err
		}
	}
	if !ready {
		return nil
	}
	id, err := os.ReadFile(filepath.Join(run, "node-id"))
	if err != nil {
		return err
	}
	chassis, err := exec.CommandContext(ctx, "ovn-sbctl", "--timeout=2", "--db=unix:"+filepath.Join(run, "sb.sock"), "--bare", "--columns=name", "list", "Chassis").Output()
	if err != nil {
		return err
	}
	if len(id) == 0 || strings.TrimSpace(string(chassis)) != string(id) {
		return errors.New("local OVN chassis is not registered")
	}
	return nil
}
