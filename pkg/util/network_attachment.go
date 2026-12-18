package util

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// NADReference identifies a network attachment definition by its typed
// namespace and name fields, avoiding stringly-typed identity keys.
type NADReference struct {
	Namespace string
	Name      string
}

func (ref NADReference) String() string {
	return fmt.Sprintf("%s/%s", ref.Namespace, ref.Name)
}

// NADReferenceCount tracks how many Pod interface selections reference a NAD
// and how many omit an explicit interface request.
type NADReferenceCount struct {
	Total         int
	InterfaceLess int
}

func (count *NADReferenceCount) Add(attach *nadv1.NetworkSelectionElement) {
	count.Total++
	if attach.InterfaceRequest == "" {
		count.InterfaceLess++
	}
}

// HasAmbiguousBaseProviders reports whether multiple references to the NAD
// would all use the base provider instead of interface-scoped providers.
func (count NADReferenceCount) HasAmbiguousBaseProviders() bool {
	return count.Total > 1 && count.InterfaceLess > 1
}

func (ref NADReference) AmbiguousBaseProviderError() error {
	return fmt.Errorf("multiple interfaces reference NAD %s without explicit interface names; specify interface in %s", ref, nadv1.NetworkAttachmentAnnot)
}

// ValidateSharedNADBaseProviders rejects layouts where more than one
// interface-less selection references the same NAD and would therefore all
// allocate on its base provider.
func ValidateSharedNADBaseProviders(attachments []*nadv1.NetworkSelectionElement) error {
	counts := make(map[NADReference]NADReferenceCount, len(attachments))
	for _, attach := range attachments {
		ref := NADReference{Namespace: attach.Namespace, Name: attach.Name}
		count := counts[ref]
		count.Add(attach)
		counts[ref] = count
	}
	for _, attach := range attachments {
		ref := NADReference{Namespace: attach.Namespace, Name: attach.Name}
		if counts[ref].HasAmbiguousBaseProviders() {
			return ref.AmbiguousBaseProviderError()
		}
	}
	return nil
}

// MultusDefaultInterfaceName mirrors Multus' getIfname for a non-master
// delegate without an explicit interface request. delegateOffset is the number
// of delegates Multus processes before the pod's secondary networks: the
// primary/default delegate plus any configured defaultNetworks.
func MultusDefaultInterfaceName(attachIndex, delegateOffset int) string {
	return fmt.Sprintf("net%d", delegateOffset+attachIndex)
}

type multusNetConf struct {
	Type             string            `json:"type"`
	ClusterNetwork   string            `json:"clusterNetwork"`
	DefaultNetworks  []string          `json:"defaultNetworks"`
	SystemNamespaces []string          `json:"systemNamespaces"`
	RawDelegates     []json.RawMessage `json:"delegates"`
}

func isMultusNetConf(name string, conf *multusNetConf) bool {
	if strings.Contains(strings.ToLower(name), "multus") {
		return true
	}
	return strings.Contains(strings.ToLower(conf.Type), "multus")
}

func (conf *multusNetConf) delegateOffset(namespace string) int {
	if conf.ClusterNetwork == "" && len(conf.RawDelegates) > 0 {
		// Static delegates precede the Pod networks appended by Multus.
		return len(conf.RawDelegates)
	}
	offset := 1
	if !slices.Contains(conf.SystemNamespaces, namespace) {
		offset += len(conf.DefaultNetworks)
	}
	return offset
}

func readMultusConfig(confDir string) (*multusNetConf, bool, error) {
	entries, err := os.ReadDir(confDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}

	var found *multusNetConf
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
			if strings.Contains(strings.ToLower(name), "multus") {
				return nil, false, err
			}
			// Other CNI configs (for example Kube-OVN's own 0600 conflist)
			// may be unreadable to the unprivileged daemon.
			continue
		}
		conf := multusNetConf{SystemNamespaces: []string{"kube-system"}}
		if err := json.Unmarshal(data, &conf); err != nil || !isMultusNetConf(name, &conf) {
			continue
		}
		if found != nil {
			return nil, false, fmt.Errorf("multiple Multus CNI configurations found in %s", confDir)
		}
		found = &conf
	}
	return found, found != nil, nil
}

// MultusDelegateOffset returns the number of delegates Multus processes before
// the Pod's secondary networks, derived from the current Multus CNI
// configuration in confDir. The offset is evaluated per Pod namespace because
// Multus omits configured defaultNetworks for systemNamespaces, and static
// delegates occupy indices before the Pod networks.
func MultusDelegateOffset(confDir, namespace string) (int, error) {
	conf, found, err := readMultusConfig(confDir)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, fmt.Errorf("no Multus CNI configuration found in %s", confDir)
	}
	return conf.delegateOffset(namespace), nil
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
