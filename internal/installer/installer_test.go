package installer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	current "github.com/containernetworking/cni/pkg/types/100"

	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func TestInstall(t *testing.T) {
	c := Config{Run: t.TempDir(), Bin: t.TempDir(), Conf: t.TempDir(), Name: "05-fabric.conflist"}
	read := func(dir, name string, mode os.FileMode) []byte {
		t.Helper()
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("stat %s: %v, %v", path, info, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	verify := func(dir, name string, mode os.FileMode) []byte {
		t.Helper()
		data := read(dir, name, mode)
		if got := string(read(dir, "."+name+".sha256", 0o600)); got != fmt.Sprintf("%x", sha256.Sum256(data)) {
			t.Fatalf("wrong checksum for %s: %q", name, got)
		}
		return data
	}
	for _, binary := range []string{"first", "first", "next"} {
		if err := c.install([]byte(binary)); err != nil {
			t.Fatal(err)
		}
		if got := string(verify(c.Bin, "fabric-cni", 0o755)); got != binary {
			t.Fatalf("binary: %q", got)
		}
		var conf struct {
			Name, CNIVersion string
			CNIVersions      []string
			Plugins          []map[string]string
		}
		if err := json.Unmarshal(verify(c.Conf, c.Name, 0o644), &conf); err != nil {
			t.Fatal(err)
		}
		want := []map[string]string{{"type": "fabric-cni", "socket": filepath.Join(c.Run, "cni.sock")}}
		if conf.Name != "fabric" || conf.CNIVersion != "1.1.0" || !reflect.DeepEqual(conf.CNIVersions, []string{"1.0.0", "1.1.0"}) || !reflect.DeepEqual(conf.Plugins, want) {
			t.Fatalf("conflist: %+v", conf)
		}
		c.Run = t.TempDir()
	}
	for _, path := range []string{filepath.Join(c.Conf, c.Name), filepath.Join(c.Bin, "fabric-cni")} {
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("external"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := c.install([]byte("upgrade")); err == nil || !strings.Contains(err.Error(), "unmanaged "+path) {
			t.Fatalf("replaced unmanaged %s: %v", path, err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "external" {
			t.Fatalf("overwrote existing data %q: %v", b, err)
		}
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := string(verify(c.Bin, "fabric-cni", 0o755)); got != "next" {
			t.Fatalf("partial upgrade: %q", got)
		}
	}
}

func TestRetryIncompleteInstall(t *testing.T) {
	c := Config{Run: t.TempDir(), Bin: t.TempDir(), Conf: filepath.Join(t.TempDir(), "conf"), Name: "fabric.conflist"}
	if err := c.install([]byte("binary")); !os.IsNotExist(err) {
		t.Fatalf("missing destination: %v", err)
	}
	if err := os.Mkdir(c.Conf, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.install([]byte("binary")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../other.conflist", "fabric.conf", "/tmp/test.conflist"} {
		c.Name = name
		if err := c.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "invalid conflist") {
			t.Errorf("accepted %s: %v", name, err)
		}
	}
}

func TestInstallWhenReady(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("ready=%t", ready), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			socket := test.Socket(t, func(_ context.Context, r wire.Request, _ *wire.Sandbox) (*current.Result, error) {
				if r.Command != "STATUS" {
					t.Errorf("unexpected readiness probe %q", r.Command)
				}
				if !ready {
					cancel()
					return nil, errors.New("agent unavailable")
				}
				return nil, nil
			})
			c := Config{Run: filepath.Dir(socket), Bin: t.TempDir(), Conf: t.TempDir(), Name: "fabric.conflist"}
			marker := filepath.Join(c.Run, "installed")
			if err := os.WriteFile(marker, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := c.installWhenReady(ctx, []byte("binary")); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(marker)
			if ready {
				if err != nil || string(data) != c.Name {
					t.Fatalf("marker: %q, %v", data, err)
				}
			} else if !os.IsNotExist(err) || !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatalf("stale marker: %q, %v, %v", data, err, ctx.Err())
			}
			for _, path := range []string{filepath.Join(c.Bin, "fabric-cni"), filepath.Join(c.Conf, c.Name)} {
				if _, err := os.Stat(path); ready && err != nil || !ready && !os.IsNotExist(err) {
					t.Errorf("%s: %v", path, err)
				}
			}
		})
	}
}
