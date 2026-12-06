package util

import (
	"strings"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
)

func TestIsOvnNetwork(t *testing.T) {
	tests := []struct {
		name   string
		netCfg *types.DelegateNetConf
		expt   bool
	}{
		{
			name: "base",
			netCfg: &types.DelegateNetConf{
				Conf: cnitypes.NetConf{
					Type: CniTypeName,
				},
			},
			expt: true,
		},
		{
			name: "basewithPlugins",
			netCfg: &types.DelegateNetConf{
				ConfList: cnitypes.NetConfList{
					Plugins: []*cnitypes.NetConf{
						{Type: CniTypeName},
					},
				},
			},
			expt: true,
		},
		{
			name: "baseWithErr",
			netCfg: &types.DelegateNetConf{
				Conf: cnitypes.NetConf{
					Type: "err",
				},
			},
			expt: false,
		},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			rslt := IsOvnNetwork(c.netCfg)
			if rslt != c.expt {
				t.Errorf("%v expected %v, but %v got",
					c.netCfg, c.expt, rslt)
			}
		})
	}
}

func TestIsDefaultNet(t *testing.T) {
	tests := []struct {
		name                 string
		defaultNetAnnotation string
		attach               *nadv1.NetworkSelectionElement
		expt                 bool
	}{
		{
			name:                 "base",
			defaultNetAnnotation: "nm",
			attach: &nadv1.NetworkSelectionElement{
				Name:      "nm",
				Namespace: "ns",
			},
			expt: true,
		},
		{
			name:                 "baseWithNS",
			defaultNetAnnotation: "ns/nm",
			attach: &nadv1.NetworkSelectionElement{
				Name:      "nm",
				Namespace: "ns",
			},
			expt: true,
		},
		{
			name:                 "errFormat",
			defaultNetAnnotation: "err",
			attach: &nadv1.NetworkSelectionElement{
				Name:      "nm",
				Namespace: "ns",
			},
			expt: false,
		},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			rslt := IsDefaultNet(c.defaultNetAnnotation, c.attach)
			if rslt != c.expt {
				t.Errorf("%v %v expected %v, but %v got",
					c.defaultNetAnnotation, c.attach, c.expt, rslt)
			}
		})
	}
}

func TestGetNadInterfaceFromNetworkStatusAnnotation(t *testing.T) {
	tests := []struct {
		name           string
		statusJSON     string
		nadName        string
		expectedResult string
		expectError    bool
		description    string
	}{
		{
			name: "Valid network status with matching NAD name",
			statusJSON: `[{
				"name": "ovn-cluster/test-subnet",
				"interface": "net1",
				"ips": ["192.168.1.10"],
				"dns": {},
				"device-info": {
					"type": "kube-ovn",
					"version": "1.0.0"
				}
			}]`,
			nadName:        "ovn-cluster/test-subnet",
			expectedResult: "net1",
			expectError:    false,
			description:    "Should extract interface name for exact NAD name match",
		},
		{
			name: "Valid multiple interfaces, correct NAD name",
			statusJSON: `[
				{
					"name": "flannel",
					"interface": "eth0",
					"ips": ["10.244.0.10"],
					"device-info": {"type": "flannel"}
				},
				{
					"name": "ovn-cluster/test-subnet",
					"interface": "net1",
					"ips": ["192.168.1.10"],
					"device-info": {"type": "kube-ovn"}
				}
			]`,
			nadName:        "ovn-cluster/test-subnet",
			expectedResult: "net1",
			expectError:    false,
			description:    "Should find interface with correct NAD name from multiple entries",
		},
		{
			name: "Valid network status but non-matching NAD name",
			statusJSON: `[{
				"name": "ovn-cluster/test-subnet",
				"interface": "net1",
				"ips": ["192.168.1.10"],
				"device-info": {
					"type": "kube-ovn",
					"version": "1.0.0"
				}
			}]`,
			nadName:        "different-network",
			expectedResult: "",
			expectError:    true,
			description:    "Should return error when NAD name doesn't match any network",
		},
		{
			name: "Interface missing from network status",
			statusJSON: `[{
				"name": "ovn-cluster/test-subnet",
				"ips": ["192.168.1.10"],
				"device-info": {
					"type": "kube-ovn",
					"version": "1.0.0"
				}
			}]`,
			nadName:        "ovn-cluster/test-subnet",
			expectedResult: "",
			expectError:    true,
			description:    "Should return error when interface field is missing",
		},
		{
			name:           "Invalid input - empty status or malformed JSON",
			statusJSON:     `invalid json`,
			nadName:        "ovn-cluster/test-subnet",
			expectedResult: "",
			expectError:    true,
			description:    "Should return error for invalid JSON, empty status, or empty arrays",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := GetNadInterfaceFromNetworkStatusAnnotation(tt.statusJSON, tt.nadName)

			if tt.expectError {
				if err == nil {
					t.Errorf("Expected error but got none: %s", tt.description)
				}
				return
			}

			if err != nil {
				t.Errorf("Unexpected error: %v - %s", err, tt.description)
				return
			}

			if result != tt.expectedResult {
				t.Errorf("Expected %q but got %q: %s", tt.expectedResult, result, tt.description)
			}
		})
	}

	// Test additional error scenarios in a single sub-test for efficiency
	t.Run("Additional error scenarios", func(t *testing.T) {
		errorCases := []struct {
			statusJSON string
			nadName    string
			scenario   string
		}{
			{"", "ovn-cluster/test-subnet", "empty status"},
			{`[]`, "ovn-cluster/test-subnet", "empty array"},
			{`malformed`, "ovn-cluster/test-subnet", "malformed JSON"},
		}

		for _, ec := range errorCases {
			_, err := GetNadInterfaceFromNetworkStatusAnnotation(ec.statusJSON, ec.nadName)
			if err == nil {
				t.Errorf("Expected error for %s but got none", ec.scenario)
			}
		}
	})
}

func TestLoadDelegateNetConf(t *testing.T) {
	tests := []struct {
		name         string
		raw          string
		wantType     string
		wantPlugins  int
		wantIPAMType string
		wantErr      bool
	}{
		{
			name:         "single plugin without ipam",
			raw:          `{"cniVersion":"0.3.1","type":"macvlan","master":"eth0","mode":"bridge"}`,
			wantType:     "macvlan",
			wantPlugins:  0,
			wantIPAMType: "",
		},
		{
			name:         "single plugin with kube-ovn ipam",
			raw:          `{"cniVersion":"0.3.1","type":"macvlan","master":"eth0","ipam":{"type":"kube-ovn","server_socket":"/run/openvswitch/kube-ovn-daemon.sock","provider":"ext.kube-system"}}`,
			wantType:     "macvlan",
			wantPlugins:  0,
			wantIPAMType: CniTypeName,
		},
		{
			name:        "plugin list without ipam",
			raw:         `{"cniVersion":"0.3.1","name":"ext","plugins":[{"type":"macvlan","master":"eth0"},{"type":"tuning"}]}`,
			wantType:    "",
			wantPlugins: 2,
		},
		{
			name:    "invalid json",
			raw:     `{invalid`,
			wantErr: true,
		},
		{
			name:    "empty object with neither type nor plugins",
			raw:     `{}`,
			wantErr: true,
		},
		{
			name:    "empty plugin list",
			raw:     `{"plugins":[]}`,
			wantErr: true,
		},
		{
			name:    "null first plugin",
			raw:     `{"plugins":[null]}`,
			wantErr: true,
		},
		{
			name:    "null later plugin",
			raw:     `{"plugins":[{"type":"macvlan"},null]}`,
			wantErr: true,
		},
		{
			name:    "untyped later plugin",
			raw:     `{"plugins":[{"type":"macvlan"},{"master":"eth0"}]}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadDelegateNetConf([]byte(tt.raw))
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Conf.Type != tt.wantType {
				t.Errorf("Conf.Type = %q, want %q", cfg.Conf.Type, tt.wantType)
			}
			if len(cfg.ConfList.Plugins) != tt.wantPlugins {
				t.Errorf("len(ConfList.Plugins) = %d, want %d", len(cfg.ConfList.Plugins), tt.wantPlugins)
			}
			if cfg.Conf.IPAM.Type != tt.wantIPAMType {
				t.Errorf("Conf.IPAM.Type = %q, want %q", cfg.Conf.IPAM.Type, tt.wantIPAMType)
			}
		})
	}
}

func TestHasIPAM(t *testing.T) {
	tests := []struct {
		name     string
		netCfg   *types.DelegateNetConf
		wantType string
		wantHas  bool
	}{
		{
			name:     "nil config",
			netCfg:   nil,
			wantType: "",
			wantHas:  false,
		},
		{
			name: "single plugin without ipam",
			netCfg: &types.DelegateNetConf{
				Conf: cnitypes.NetConf{Type: "macvlan"},
			},
			wantType: "",
			wantHas:  false,
		},
		{
			name: "single plugin with kube-ovn ipam",
			netCfg: &types.DelegateNetConf{
				Conf: cnitypes.NetConf{
					Type: "macvlan",
					IPAM: cnitypes.IPAM{Type: CniTypeName},
				},
			},
			wantType: CniTypeName,
			wantHas:  true,
		},
		{
			name: "plugin list without ipam",
			netCfg: &types.DelegateNetConf{
				ConfList: cnitypes.NetConfList{
					Plugins: []*cnitypes.NetConf{
						{Type: "macvlan"},
						{Type: "tuning"},
					},
				},
			},
			wantType: "",
			wantHas:  false,
		},
		{
			name: "plugin list with host-local ipam",
			netCfg: &types.DelegateNetConf{
				ConfList: cnitypes.NetConfList{
					Plugins: []*cnitypes.NetConf{
						{Type: "macvlan", IPAM: cnitypes.IPAM{Type: "host-local"}},
						{Type: "tuning"},
					},
				},
			},
			wantType: "host-local",
			wantHas:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotType, gotHas := HasIPAM(tt.netCfg)
			if gotType != tt.wantType || gotHas != tt.wantHas {
				t.Errorf("HasIPAM() = (%q, %v), want (%q, %v)", gotType, gotHas, tt.wantType, tt.wantHas)
			}
		})
	}
}

func TestValidateNoDefaultEIPExternalNad(t *testing.T) {
	makeNad := func(cfg string) *nadv1.NetworkAttachmentDefinition {
		return &nadv1.NetworkAttachmentDefinition{
			Name:      "ovn-vpc-external-network",
			Namespace: "kube-system",
			Spec: nadv1.NetworkAttachmentDefinitionSpec{
				Config: cfg,
			},
		}
	}

	tests := []struct {
		name        string
		nad         *nadv1.NetworkAttachmentDefinition
		wantErrPart string
	}{
		{
			name: "macvlan without ipam is allowed",
			nad:  makeNad(`{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge"}`),
		},
		{
			name: "macvlan with empty ipam object is allowed",
			nad:  makeNad(`{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge","ipam":{}}`),
		},
		{
			name:        "macvlan with kube-ovn ipam is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge","ipam":{"type":"kube-ovn","server_socket":"/run/openvswitch/kube-ovn-daemon.sock","provider":"ovn-vpc-external-network.kube-system"}}`),
			wantErrPart: `found ipam.type "kube-ovn"`,
		},
		{
			name:        "macvlan with host-local ipam is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.0","type":"macvlan","master":"eth0","mode":"bridge","ipam":{"type":"host-local","subnet":"192.168.0.0/24"}}`),
			wantErrPart: `found ipam.type "host-local"`,
		},
		{
			name: "plugin list without ipam is allowed",
			nad:  makeNad(`{"cniVersion":"0.3.1","name":"ext","plugins":[{"type":"macvlan","master":"eth0","mode":"bridge"},{"type":"tuning"}]}`),
		},
		{
			name:        "plugin list with kube-ovn ipam is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.1","name":"ext","plugins":[{"type":"macvlan","master":"eth0","ipam":{"type":"kube-ovn"}},{"type":"tuning"}]}`),
			wantErrPart: `found ipam.type "kube-ovn"`,
		},
		{
			name:        "plugin list with host-local ipam is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.1","name":"ext","plugins":[{"type":"macvlan","master":"eth0","ipam":{"type":"host-local"}}]}`),
			wantErrPart: `found ipam.type "host-local"`,
		},
		{
			name:        "kube-ovn CNI single plugin is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.0","type":"kube-ovn","server_socket":"/run/openvswitch/kube-ovn-daemon.sock","provider":"ext.kube-system.ovn"}`),
			wantErrPart: `uses "kube-ovn" CNI`,
		},
		{
			name:        "kube-ovn CNI in plugin list is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.1","name":"ext","plugins":[{"type":"kube-ovn","provider":"ext.kube-system.ovn"}]}`),
			wantErrPart: `uses "kube-ovn" CNI`,
		},
		{
			name:        "empty config (file-backed multus config) is rejected",
			nad:         makeNad(""),
			wantErrPart: "requires external NetworkAttachmentDefinition kube-system/ovn-vpc-external-network to set an inline L2-only config",
		},
		{
			name:        "invalid json is rejected",
			nad:         makeNad(`{invalid json`),
			wantErrPart: "failed to parse config of external NetworkAttachmentDefinition",
		},
		{
			name:        "empty plugin list is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.1","name":"ext","plugins":[]}`),
			wantErrPart: "failed to parse config of external NetworkAttachmentDefinition",
		},
		{
			name:        "null plugin entry is rejected",
			nad:         makeNad(`{"cniVersion":"0.3.1","name":"ext","plugins":[{"type":"macvlan","master":"eth0"},null]}`),
			wantErrPart: "failed to parse config of external NetworkAttachmentDefinition",
		},
		{
			name:        "nil NAD is rejected",
			nad:         nil,
			wantErrPart: "external NetworkAttachmentDefinition is nil",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateNoDefaultEIPExternalNad(tt.nad)
			if tt.wantErrPart == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErrPart)
			}
			if !strings.Contains(err.Error(), tt.wantErrPart) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantErrPart)
			}
		})
	}
}
