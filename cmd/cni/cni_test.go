package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeovn/kube-ovn/pkg/request"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveMultusDelegateOffsetFromPaths(t *testing.T) {
	root := t.TempDir()
	// Simulate a non-chroot thick Multus container: host /etc/cni/net.d is
	// mounted at a container path found through mountinfo.
	hostMount := filepath.Join(root, "host", "etc", "cni", "net.d")
	writeTestFile(t, filepath.Join(hostMount, "00-multus.conf"), `{"type":"multus-shim","defaultNetworks":["extra"]}`)
	mountInfo := filepath.Join(root, "mountinfo")
	writeTestFile(t, mountInfo, "2195 1959 253:0 /etc/cni/net.d "+hostMount+" rw,relatime - xfs /dev/x rw\n")

	got, err := resolveMultusDelegateOffsetFromPaths("default", "/etc/cni/net.d", mountInfo)
	if err != nil {
		t.Fatalf("resolveMultusDelegateOffsetFromPaths() error: %v", err)
	}
	if got != 2 {
		t.Fatalf("resolveMultusDelegateOffsetFromPaths() = %d, want 2", got)
	}
	got, err = resolveMultusDelegateOffsetFromPaths("kube-system", "/etc/cni/net.d", mountInfo)
	if err != nil {
		t.Fatalf("resolveMultusDelegateOffsetFromPaths() error: %v", err)
	}
	if got != 1 {
		t.Fatalf("resolveMultusDelegateOffsetFromPaths() = %d, want 1", got)
	}
}

func TestResolveHostCNIConfDirIgnoresUnrelatedRootMounts(t *testing.T) {
	root := t.TempDir()
	hostDir := filepath.Join(root, "etc", "cni", "net.d")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Other filesystems mounted with root "/" (for example devtmpfs or a
	// containerd rootfs) must not be mistaken for the host root.
	fakeRoot := filepath.Join(root, "run", "containerd", "rootfs")
	writeTestFile(t, filepath.Join(fakeRoot, "etc", "cni", "net.d", "dummy"), "x")
	mountInfo := filepath.Join(root, "mountinfo")
	writeTestFile(t, mountInfo, "1 0 253:0 / / rw - xfs /dev/x rw\n"+
		"2 0 0:5 / /dev rw - devtmpfs devtmpfs rw\n"+
		"3 0 253:0 / "+fakeRoot+" rw - xfs /dev/x rw\n")

	got, err := resolveHostCNIConfDir(hostDir, mountInfo)
	if err != nil {
		t.Fatalf("resolveHostCNIConfDir() error: %v", err)
	}
	if got != hostDir {
		t.Fatalf("resolveHostCNIConfDir() = %q, want %q", got, hostDir)
	}
}

func TestResolveHostCNIConfDirThinHost(t *testing.T) {
	root := t.TempDir()
	hostDir := filepath.Join(root, "etc", "cni", "net.d")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mountInfo := filepath.Join(root, "mountinfo")
	writeTestFile(t, mountInfo, "1 0 253:0 / / rw,relatime - xfs /dev/x rw\n")

	got, err := resolveHostCNIConfDir(hostDir, mountInfo)
	if err != nil {
		t.Fatalf("resolveHostCNIConfDir() error: %v", err)
	}
	if got != hostDir {
		t.Fatalf("resolveHostCNIConfDir() = %q, want %q", got, hostDir)
	}
}

func TestResolveHostCNIConfDirErrors(t *testing.T) {
	root := t.TempDir()
	mountInfo := filepath.Join(root, "mountinfo")
	writeTestFile(t, mountInfo, "1 0 253:0 / / rw,relatime - xfs /dev/x rw\n")
	if _, err := resolveHostCNIConfDir("relative/net.d", mountInfo); err == nil {
		t.Fatal("resolveHostCNIConfDir() succeeded for a relative path")
	}
	if _, err := resolveHostCNIConfDir(filepath.Join(root, "missing"), mountInfo); err == nil {
		t.Fatal("resolveHostCNIConfDir() succeeded for a missing directory")
	}
}

func TestSetMultusDelegateOffset(t *testing.T) {
	var req request.CniRequest
	setMultusDelegateOffset(&req, "ns", "pod", "net1", func(string) (int, error) { return 2, nil })
	if req.MultusDelegateOffset == nil || *req.MultusDelegateOffset != 2 {
		t.Fatalf("MultusDelegateOffset = %v, want 2", req.MultusDelegateOffset)
	}
	if req.MultusDelegateOffsetError != "" {
		t.Fatalf("unexpected offset error %q", req.MultusDelegateOffsetError)
	}

	var badReq request.CniRequest
	setMultusDelegateOffset(&badReq, "ns", "pod", "net1", func(string) (int, error) {
		return 0, errors.New("no Multus CNI configuration found in /etc/cni/net.d")
	})
	if badReq.MultusDelegateOffset != nil {
		t.Fatalf("MultusDelegateOffset = %v, want nil", *badReq.MultusDelegateOffset)
	}
	if !strings.Contains(badReq.MultusDelegateOffsetError, "no Multus CNI configuration found") {
		t.Fatalf("MultusDelegateOffsetError = %q", badReq.MultusDelegateOffsetError)
	}
}

func TestResolveMultusDelegateOffsetCustomHostDirWithoutDefaultConfig(t *testing.T) {
	// Multus configuration only exists in the custom directory; /etc/cni/net.d is never consulted.
	root := t.TempDir()
	const customHostDir = "/custom/cni/net.d"
	hostMount := filepath.Join(root, "host", "custom", "cni", "net.d")
	writeTestFile(t, filepath.Join(hostMount, "10-multus.conf"), `{"type":"multus-shim","defaultNetworks":["extra"]}`)
	writeTestFile(t, filepath.Join(hostMount, "20-multus-old.conf"), `{`)
	mountInfo := filepath.Join(root, "mountinfo")
	writeTestFile(t, mountInfo, "2195 1959 253:0 "+customHostDir+" "+hostMount+" rw,relatime - xfs /dev/x rw\n")

	got, err := resolveMultusDelegateOffsetFromPaths("default", customHostDir, mountInfo)
	if err != nil {
		t.Fatalf("resolveMultusDelegateOffsetFromPaths() error: %v", err)
	}
	if got != 2 {
		t.Fatalf("resolveMultusDelegateOffsetFromPaths() = %d, want 2", got)
	}
}
