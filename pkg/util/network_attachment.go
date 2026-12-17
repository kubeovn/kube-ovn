package util

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	"k8s.io/klog/v2"
)

func IsOvnNetwork(netCfg *types.DelegateNetConf) bool {
	if netCfg.Conf.Type == CniTypeName {
		return true
	}
	for _, item := range netCfg.ConfList.Plugins {
		if item.Type == CniTypeName {
			return true
		}
	}
	return false
}

// MultusDefaultInterfaceName mirrors Multus' getIfname for a non-master
// delegate without an explicit interface request. delegateOffset is the number
// of delegates Multus processes before the pod's secondary networks: the
// primary/default delegate plus any configured defaultNetworks.
func MultusDefaultInterfaceName(attachIndex, delegateOffset int) string {
	return fmt.Sprintf("net%d", delegateOffset+attachIndex)
}

type multusNetConf struct {
	Type            string   `json:"type"`
	DefaultNetworks []string `json:"defaultNetworks"`
}

func isMultusNetConf(name string, conf *multusNetConf) bool {
	if strings.Contains(strings.ToLower(name), "multus") {
		return true
	}
	return strings.Contains(strings.ToLower(conf.Type), "multus")
}

func readMultusDelegateOffset(confDir string) (int, bool, error) {
	entries, err := os.ReadDir(confDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}

	found := false
	offset := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".conf") && !strings.HasSuffix(name, ".conflist") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(confDir, name))
		if err != nil {
			return 0, false, err
		}
		var conf multusNetConf
		if err := json.Unmarshal(data, &conf); err != nil || !isMultusNetConf(name, &conf) {
			continue
		}
		if found {
			return 0, false, fmt.Errorf("multiple Multus CNI configurations found in %s", confDir)
		}
		found = true
		// The primary/default delegate occupies index 0 and configured
		// defaultNetworks delegates follow it before Pod secondary networks.
		offset = 1 + len(conf.DefaultNetworks)
	}
	return offset, found, nil
}

// MultusDelegateOffset returns the number of delegates Multus processes before
// the pod's secondary networks, derived from the Multus CNI configuration in
// confDir. When the directory is not mounted into the CNI daemon pod, fall back
// to the host root through /proc/1/root (the CNI daemon runs with hostPID).
func MultusDelegateOffset(confDir string) (int, error) {
	offset, found, err := readMultusDelegateOffset(confDir)
	if err != nil {
		return 0, err
	}
	if !found && filepath.IsAbs(confDir) {
		hostDir := filepath.Join("/proc/1/root", strings.TrimPrefix(filepath.Clean(confDir), "/"))
		offset, found, err = readMultusDelegateOffset(hostDir)
		if err != nil {
			return 0, err
		}
	}
	if !found {
		return 0, fmt.Errorf("no Multus CNI configuration found in %s", confDir)
	}
	return offset, nil
}

func IsDefaultNet(defaultNetAnnotation string, attach *nadv1.NetworkSelectionElement) bool {
	if defaultNetAnnotation == attach.Name || defaultNetAnnotation == fmt.Sprintf("%s/%s", attach.Namespace, attach.Name) {
		return true
	}
	return false
}

func GetNadInterfaceFromNetworkStatusAnnotation(networkStatus, nadName string) (string, error) {
	var interfaceName string
	if networkStatus == "" {
		return "", errors.New("no network status annotation found")
	}

	var status []map[string]any
	if err := json.Unmarshal([]byte(networkStatus), &status); err != nil {
		klog.Errorf("failed to unmarshal network status annotation: %v", err)
		return interfaceName, err
	}

	for _, s := range status {
		if name, ok := s["name"].(string); ok && name == nadName {
			if iface, ok := s["interface"].(string); ok {
				interfaceName = iface
			}
			break
		}
	}
	if interfaceName == "" {
		return "", fmt.Errorf("no interface name found for secondary network %s", nadName)
	}

	return interfaceName, nil
}

// ParseInternalSubnetProvider parses the provider string for an internal subnet and returns the NAD name and namespace.
func ParseInternalSubnetProvider(provider, subnetName string) (string, string, error) {
	parts := strings.SplitN(provider, ".", 3)
	if len(parts) != 3 ||
		parts[0] == "" ||
		parts[1] == "" ||
		parts[2] != OvnProvider {
		return "", "", fmt.Errorf(
			"invalid provider %q for internal subnet %s: expected <nad-name>.<nad-namespace>.ovn when non-primary CNI is enabled",
			provider, subnetName,
		)
	}

	return parts[0], parts[1], nil
}
