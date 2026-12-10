package util

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	"k8s.io/klog/v2"
)

func LoadDelegateNetConf(bytes []byte) (*types.DelegateNetConf, error) {
	delegateConf := &types.DelegateNetConf{}
	if err := json.Unmarshal(bytes, &delegateConf.Conf); err != nil {
		return nil, fmt.Errorf("LoadDelegateNetConf: error unmarshalling delegate config: %w", err)
	}

	if delegateConf.Conf.Type == "" {
		if err := validateDelegatePluginList(bytes); err != nil {
			return nil, fmt.Errorf("LoadDelegateNetConf: %w", err)
		}
		if err := types.LoadDelegateNetConfList(bytes, delegateConf); err != nil {
			return nil, fmt.Errorf("LoadDelegateNetConf: failed with: %w", err)
		}
	}
	return delegateConf, nil
}

// validateDelegatePluginList rejects plugin lists that the Multus helper would
// index or dereference without checking: an empty list, or null or untyped entries.
func validateDelegatePluginList(bytes []byte) error {
	var list struct {
		Plugins []*struct {
			Type string `json:"type"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(bytes, &list); err != nil {
		return fmt.Errorf("error unmarshalling delegate conflist: %w", err)
	}
	// A missing or null plugins field is reported by the Multus helper.
	if list.Plugins == nil {
		return nil
	}
	if len(list.Plugins) == 0 {
		return errors.New("delegate conflist must have at least one plugin")
	}
	for i, plugin := range list.Plugins {
		if plugin == nil || plugin.Type == "" {
			return fmt.Errorf("delegate conflist plugin %d must be an object with a 'type' field", i)
		}
	}
	return nil
}

func IsOvnNetwork(netCfg *types.DelegateNetConf) bool {
	if netCfg == nil {
		return false
	}
	if netCfg.Conf.Type == CniTypeName {
		return true
	}
	for _, item := range netCfg.ConfList.Plugins {
		if item != nil && item.Type == CniTypeName {
			return true
		}
	}
	return false
}

// HasIPAM reports whether the CNI delegate config (single plugin or plugin list)
// configures an IPAM plugin, returning the first configured ipam.type and true.
func HasIPAM(netCfg *types.DelegateNetConf) (string, bool) {
	if netCfg == nil {
		return "", false
	}
	if netCfg.Conf.IPAM.Type != "" {
		return netCfg.Conf.IPAM.Type, true
	}
	for _, plugin := range netCfg.ConfList.Plugins {
		if plugin != nil && plugin.IPAM.Type != "" {
			return plugin.IPAM.Type, true
		}
	}
	return "", false
}

// ValidateNoDefaultEIPExternalNad validates that an external NetworkAttachmentDefinition
// is compatible with VpcNatGateway spec.noDefaultEIP=true. When noDefaultEIP is enabled,
// the external interface must be an L2-only attachment without an IPAM block or kube-ovn CNI.
func ValidateNoDefaultEIPExternalNad(nad *nadv1.NetworkAttachmentDefinition) error {
	if nad == nil {
		return errors.New("external NetworkAttachmentDefinition is nil")
	}
	// An empty config makes Multus load a node-local CNI config file, which may use
	// the kube-ovn CNI or an IPAM plugin and cannot be inspected here.
	if strings.TrimSpace(nad.Spec.Config) == "" {
		return fmt.Errorf("noDefaultEIP: true requires external NetworkAttachmentDefinition %s/%s to set an inline L2-only config; an empty config loads a node-local CNI config that cannot be validated, so set spec.config without ipam or set noDefaultEIP: false", nad.Namespace, nad.Name)
	}

	netCfg, err := LoadDelegateNetConf([]byte(nad.Spec.Config))
	if err != nil {
		return fmt.Errorf("failed to parse config of external NetworkAttachmentDefinition %s/%s: %w", nad.Namespace, nad.Name, err)
	}

	if IsOvnNetwork(netCfg) {
		return fmt.Errorf("noDefaultEIP: true is not supported when external NetworkAttachmentDefinition %s/%s uses %q CNI; use an L2-only NetworkAttachmentDefinition without ipam or set noDefaultEIP: false", nad.Namespace, nad.Name, CniTypeName)
	}

	if ipamType, ok := HasIPAM(netCfg); ok {
		return fmt.Errorf("noDefaultEIP: true requires external NetworkAttachmentDefinition %s/%s to omit ipam (found ipam.type %q); remove ipam from the NetworkAttachmentDefinition or set noDefaultEIP: false", nad.Namespace, nad.Name, ipamType)
	}

	return nil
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
