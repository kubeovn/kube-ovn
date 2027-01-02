// Package datapath initializes and checks one independent OVS and OVN installation.
package datapath

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vishvananda/netlink"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/state"
)

const (
	RunSubdir      = db.OVSBase
	NodeIDFile     = "node-id"
	databaseSuffix = ".db"
	runtimeDirMode = 0o770 | os.ModeSticky

	ovsDatapathFamily = "ovs_datapath"
	ovsVPortFamily    = "ovs_vport"
	ovsFlowFamily     = "ovs_flow"
	ovsPacketFamily   = "ovs_packet"

	nodeIDPollInterval = 250 * time.Millisecond
	probeTimeout       = 2 * time.Second
)

type Config struct {
	Run, Data, Templates string
}

// Prepare is the short-lived root init container. The two mounts are
// dedicated to this datapath. Keep their parent host directories untouched.
func (s Config) Prepare() error {
	return s.prepare(netlink.GenlFamilyGet)
}

func (s Config) prepare(lookup func(string) (*netlink.GenlFamily, error)) error {
	// A named Generic Netlink lookup asks Linux to autoload openvswitch.
	// Check the mandatory families before ovs-vswitchd caches its first result.
	for _, family := range []string{ovsDatapathFamily, ovsVPortFamily, ovsFlowFamily, ovsPacketFamily} {
		_, err := lookup(family)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("missing Generic Netlink family %s: verify CONFIG_OPENVSWITCH or run 'modprobe openvswitch' on the node: %w", family, err)
		}
		if err != nil {
			return fmt.Errorf("query OVS Generic Netlink family %s: %w", family, err)
		}
	}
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

// Seed installs empty standalone databases from the image. Concurrent starts
// and retries must never replace a live database.
func (s Config) Seed() error {
	for _, base := range []string{db.OVSBase, db.NBBase, db.SBBase} {
		name := base + databaseSuffix
		path := filepath.Join(s.Data, name)
		if info, err := os.Lstat(path); err == nil {
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return fmt.Errorf("invalid database %s", path)
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		data, err := os.ReadFile(filepath.Join(s.Templates, name))
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return fmt.Errorf("empty database template %s", name)
		}
		if err := state.Create(path, data, state.PrivateFileMode); err != nil && !os.IsExist(err) {
			return err
		}
	}
	return nil
}

// InitSwitch runs after the database and vswitchd sidecars are up.
func (s Config) InitSwitch(ctx context.Context) error {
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

func Ready(ctx context.Context, databases *db.Databases, run string) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if err := databases.Probe(ctx); err != nil {
		return err
	}
	id, err := os.ReadFile(filepath.Join(run, NodeIDFile))
	if err != nil {
		return err
	}
	return databases.CheckChassis(ctx, strings.TrimSpace(string(id)))
}
