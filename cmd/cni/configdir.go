package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	defaultHostCNIConfDir = "/etc/cni/net.d"
	procMountInfo         = "/proc/self/mountinfo"
)

type mountInfoEntry struct {
	root       string
	mountPoint string
}

func unescapeMountInfoPath(path string) string {
	replacer := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return replacer.Replace(path)
}

func readMountInfo(path string) ([]mountInfoEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read mount info %s: %w", path, err)
	}
	entries := make([]mountInfoEntry, 0, 64)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		entries = append(entries, mountInfoEntry{
			root:       unescapeMountInfoPath(fields[3]),
			mountPoint: unescapeMountInfoPath(fields[4]),
		})
	}
	return entries, nil
}

// resolveHostCNIConfDir maps a host CNI configuration directory into the
// current mount namespace. CNI plugins running on the host or inside Multus'
// host-root chroot can access hostDir directly. Delegates running in a
// non-chrooted Multus container use the exact bind mount whose root is
// hostDir (for example host /etc/cni/net.d mounted at /host/etc/cni/net.d).
func resolveHostCNIConfDir(hostDir, mountInfoPath string) (string, error) {
	hostDir = filepath.Clean(hostDir)
	if !filepath.IsAbs(hostDir) {
		return "", fmt.Errorf("host CNI config directory %q is not absolute", hostDir)
	}
	entries, err := readMountInfo(mountInfoPath)
	if err != nil {
		if info, statErr := os.Stat(hostDir); statErr == nil && info.IsDir() {
			return hostDir, nil
		}
		return "", err
	}
	for _, entry := range entries {
		root := filepath.Clean(entry.root)
		mountPoint := filepath.Clean(entry.mountPoint)
		if root == hostDir {
			return mountPoint, nil
		}
	}
	if info, statErr := os.Stat(hostDir); statErr == nil && info.IsDir() {
		return hostDir, nil
	}
	return "", fmt.Errorf("cannot resolve host CNI config directory %s from %s", hostDir, mountInfoPath)
}

func resolveMultusDelegateOffsetFromPaths(podNamespace, hostDir, mountInfoPath string) (int, error) {
	confDir, err := resolveHostCNIConfDir(hostDir, mountInfoPath)
	if err != nil {
		return 0, err
	}
	return util.MultusDelegateOffset(confDir, podNamespace)
}

func resolveMultusDelegateOffset(podNamespace string) (int, error) {
	return resolveMultusDelegateOffsetFromPaths(podNamespace, defaultHostCNIConfDir, procMountInfo)
}
