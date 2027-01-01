package installer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/state"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
)

const (
	MarkerFile     = "installed"
	pluginName     = "fabric-cni"
	networkName    = "fabric"
	checksumSuffix = ".sha256"
	configSuffix   = ".conflist"
	retryInterval  = 2 * time.Second
	binaryMode     = 0o755
	configMode     = 0o644
)

type Config struct{ Run, Bin, Conf, Name string }

func (c Config) Start(ctx context.Context) error {
	if filepath.Base(c.Name) != c.Name || !strings.HasSuffix(c.Name, configSuffix) {
		return errors.New("invalid conflist filename")
	}
	binary, err := os.ReadFile("/" + pluginName)
	if err != nil {
		return err
	}
	if err := c.installWhenReady(ctx, binary); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func (c Config) installWhenReady(ctx context.Context, binary []byte) error {
	marker := filepath.Join(c.Run, MarkerFile)
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return err
	}
	socket := filepath.Join(c.Run, wire.SocketName)
	for {
		if _, err := wire.CallContext(ctx, socket, wire.Request{Command: wire.CommandStatus}); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retryInterval):
		}
	}
	if err := c.install(binary); err != nil {
		return err
	}
	return state.Write(marker, []byte(c.Name), state.PrivateFileMode)
}

func (c Config) install(binary []byte) error {
	config, err := json.MarshalIndent(map[string]any{
		"name": networkName, "cniVersion": wire.Version110, "cniVersions": []string{wire.Version100, wire.Version110},
		"plugins": []map[string]string{{"type": pluginName, "socket": filepath.Join(c.Run, wire.SocketName)}},
	}, "", "  ")
	if err != nil {
		return err
	}
	confPath := filepath.Join(c.Conf, c.Name)
	binPath := filepath.Join(c.Bin, pluginName)
	for _, path := range []string{confPath, binPath} {
		existing, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if path == confPath && bytes.Equal(config, existing) || path == binPath && bytes.Equal(binary, existing) {
			continue
		}
		marker, err := os.ReadFile(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+checksumSuffix))
		if err != nil || string(marker) != fmt.Sprintf("%x", sha256.Sum256(existing)) {
			return fmt.Errorf("refusing to replace unmanaged %s", path)
		}
	}
	for _, file := range []struct {
		path string
		data []byte
		mode os.FileMode
	}{{binPath, binary, binaryMode}, {confPath, config, configMode}} {
		if err := state.Write(file.path, file.data, file.mode); err != nil {
			return err
		}
		checksum := fmt.Sprintf("%x", sha256.Sum256(file.data))
		if err := state.Write(filepath.Join(filepath.Dir(file.path), "."+filepath.Base(file.path)+checksumSuffix), []byte(checksum), state.PrivateFileMode); err != nil {
			return err
		}
	}
	return nil
}
