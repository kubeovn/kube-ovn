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

type Config struct{ Run, Bin, Conf, Name string }

func (c Config) Start(ctx context.Context) error {
	if filepath.Base(c.Name) != c.Name || !strings.HasSuffix(c.Name, ".conflist") {
		return errors.New("invalid conflist filename")
	}
	binary, err := os.ReadFile("/fabric-cni")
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
	marker := filepath.Join(c.Run, "installed")
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return err
	}
	socket := filepath.Join(c.Run, "cni.sock")
	for {
		if _, err := wire.Call(socket, wire.Request{Command: "STATUS"}); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(2 * time.Second):
		}
	}
	if err := c.install(binary); err != nil {
		return err
	}
	return state.Write(marker, []byte(c.Name), 0o600)
}

func (c Config) install(binary []byte) error {
	config, err := json.MarshalIndent(map[string]any{
		"name": "fabric", "cniVersion": "1.0.0", "cniVersions": []string{"1.0.0", "1.1.0"},
		"plugins": []map[string]string{{"type": "fabric-cni", "socket": filepath.Join(c.Run, "cni.sock")}},
	}, "", "  ")
	if err != nil {
		return err
	}
	confPath := filepath.Join(c.Conf, c.Name)
	binPath := filepath.Join(c.Bin, "fabric-cni")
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
		marker, err := os.ReadFile(filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".sha256"))
		if err != nil || string(marker) != fmt.Sprintf("%x", sha256.Sum256(existing)) {
			return fmt.Errorf("refusing to replace unmanaged %s", path)
		}
	}
	for _, file := range []struct {
		path string
		data []byte
		mode os.FileMode
	}{{binPath, binary, 0o755}, {confPath, config, 0o644}} {
		if err := state.Write(file.path, file.data, file.mode); err != nil {
			return err
		}
		checksum := fmt.Sprintf("%x", sha256.Sum256(file.data))
		if err := state.Write(filepath.Join(filepath.Dir(file.path), "."+filepath.Base(file.path)+".sha256"), []byte(checksum), 0o600); err != nil {
			return err
		}
	}
	return nil
}
