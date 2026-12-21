package util

import (
	"os"
	"path/filepath"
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

func TestValidateSharedNADBaseProviders(t *testing.T) {
	selection := func(namespace, name, ifName string) *nadv1.NetworkSelectionElement {
		return &nadv1.NetworkSelectionElement{Namespace: namespace, Name: name, InterfaceRequest: ifName}
	}
	tests := []struct {
		name        string
		attachments []*nadv1.NetworkSelectionElement
		wantErr     string
	}{
		{
			name:        "single interface-less reference",
			attachments: []*nadv1.NetworkSelectionElement{selection("ns", "nad", "")},
		},
		{
			name: "explicit interfaces on same NAD",
			attachments: []*nadv1.NetworkSelectionElement{
				selection("ns", "nad", "net1"), selection("ns", "nad", "net2"),
			},
		},
		{
			name: "same NAD name in different namespaces",
			attachments: []*nadv1.NetworkSelectionElement{
				selection("ns1", "nad", ""), selection("ns2", "nad", ""),
			},
		},
		{
			name: "different NAD names in same namespace",
			attachments: []*nadv1.NetworkSelectionElement{
				selection("ns", "nad1", ""), selection("ns", "nad2", ""),
			},
		},
		{
			name: "interface-less references collide on base provider",
			attachments: []*nadv1.NetworkSelectionElement{
				selection("ns", "nad", ""), selection("ns", "nad", ""),
			},
			wantErr: "ns/nad",
		},
		{
			name: "mixed interface-less and explicit selection",
			attachments: []*nadv1.NetworkSelectionElement{
				selection("ns", "nad", ""), selection("ns", "nad", "net2"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateSharedNADBaseProviders(tt.attachments)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateSharedNADBaseProviders() error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ValidateSharedNADBaseProviders() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
	if got := (NADReference{Namespace: "ns", Name: "nad"}).String(); got != "ns/nad" {
		t.Fatalf("NADReference.String() = %q, want %q", got, "ns/nad")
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

func TestMultusDefaultInterfaceName(t *testing.T) {
	tests := []struct {
		name           string
		attachIndex    int
		delegateOffset int
		want           string
	}{
		{name: "default offset first secondary", attachIndex: 0, delegateOffset: 1, want: "net1"},
		{name: "default offset second secondary", attachIndex: 1, delegateOffset: 1, want: "net2"},
		{name: "configured defaultNetworks offset", attachIndex: 0, delegateOffset: 2, want: "net2"},
		{name: "configured defaultNetworks offset second secondary", attachIndex: 1, delegateOffset: 3, want: "net4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MultusDefaultInterfaceName(tt.attachIndex, tt.delegateOffset); got != tt.want {
				t.Fatalf("MultusDefaultInterfaceName(%d, %d) = %q, want %q", tt.attachIndex, tt.delegateOffset, got, tt.want)
			}
		})
	}
}

func TestMultusDelegateOffset(t *testing.T) {
	tests := []struct {
		name      string
		config    string
		fileName  string
		namespace string
		want      int
		wantErr   bool
	}{
		{
			name: "no configured defaultNetworks", fileName: "00-multus.conf", namespace: "default", want: 1,
			config: `{"type":"multus-shim","clusterNetwork":"/host/etc/cni/net.d/01-kube-ovn.conflist"}`,
		},
		{
			name: "one configured defaultNetwork", fileName: "00-multus.conf", namespace: "default", want: 2,
			config: `{"type":"multus-shim","clusterNetwork":"/host/etc/cni/net.d/01-kube-ovn.conflist","defaultNetworks":["extra"]}`,
		},
		{
			name: "two configured defaultNetworks", fileName: "00-multus.conf", namespace: "default", want: 3,
			config: `{"type":"multus-shim","defaultNetworks":["extra1","extra2"]}`,
		},
		{
			name: "default system namespace skips defaultNetworks", fileName: "00-multus.conf", namespace: "kube-system", want: 1,
			config: `{"type":"multus-shim","defaultNetworks":["extra1","extra2"]}`,
		},
		{
			name: "custom system namespace skips defaultNetworks", fileName: "00-multus.conf", namespace: "custom-system", want: 1,
			config: `{"type":"multus-shim","defaultNetworks":["extra"],"systemNamespaces":["custom-system"]}`,
		},
		{
			name: "custom system namespace does not affect other namespaces", fileName: "00-multus.conf", namespace: "default", want: 2,
			config: `{"type":"multus-shim","defaultNetworks":["extra"],"systemNamespaces":["custom-system"]}`,
		},
		{
			name: "static delegates occupy earlier indices", fileName: "00-multus.conf", namespace: "default", want: 2,
			config: `{"type":"multus-shim","name":"multus-cni-network","delegates":[{"type":"loopback"},{"type":"macvlan"}]}`,
		},
		{
			name: "static delegates ignore system namespace defaults", fileName: "00-multus.conf", namespace: "kube-system", want: 2,
			config: `{"type":"multus-shim","name":"multus-cni-network","delegates":[{"type":"loopback"},{"type":"macvlan"}]}`,
		},
		{
			name: "ignores non-multus cni config", fileName: "01-kube-ovn.conflist", namespace: "default", wantErr: true,
			config: `{"name":"kube-ovn","cniVersion":"0.3.1","plugins":[{"type":"kube-ovn"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tt.fileName), []byte(tt.config), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := MultusDelegateOffset(dir, tt.namespace)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("MultusDelegateOffset() = %d, nil; want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("MultusDelegateOffset() error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("MultusDelegateOffset() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestMultusDelegateOffsetSkipsUnreadableNonMultusConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "00-multus.conf"), []byte(`{"type":"multus-shim","defaultNetworks":["extra"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A dangling or unreadable unrelated CNI config must not block reading the
	// Multus configuration (Kube-OVN's own conflist is installed with mode 0600).
	if err := os.Symlink("missing.conf", filepath.Join(dir, "01-kube-ovn.conflist")); err != nil {
		t.Fatal(err)
	}
	got, err := MultusDelegateOffset(dir, "default")
	if err != nil {
		t.Fatalf("MultusDelegateOffset() error: %v", err)
	}
	if got != 2 {
		t.Fatalf("MultusDelegateOffset() = %d, want 2", got)
	}
}

func TestMultusDelegateOffsetReloadsConfig(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "00-multus.conf")
	writeConfig := func(config string) {
		t.Helper()
		if err := os.WriteFile(confPath, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeConfig(`{"type":"multus-shim","defaultNetworks":["extra1"]}`)
	got, err := MultusDelegateOffset(dir, "default")
	if err != nil {
		t.Fatalf("MultusDelegateOffset() error: %v", err)
	}
	if got != 2 {
		t.Fatalf("MultusDelegateOffset() = %d, want 2", got)
	}

	writeConfig(`{"type":"multus-shim","defaultNetworks":["extra1","extra2"]}`)
	got, err = MultusDelegateOffset(dir, "default")
	if err != nil {
		t.Fatalf("MultusDelegateOffset() error after reload: %v", err)
	}
	if got != 3 {
		t.Fatalf("MultusDelegateOffset() = %d after reload, want 3", got)
	}
}

func TestMultusDelegateOffsetUsesFirstMultusConfig(t *testing.T) {
	dir := t.TempDir()
	writeTestFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile("00-kube-ovn.conflist", `{"name":"kube-ovn","cniVersion":"0.3.1","plugins":[{"type":"kube-ovn"}]}`)
	writeTestFile("10-multus.conf", `{"type":"multus-shim","defaultNetworks":["extra"]}`)
	// Files after the selected Multus config are ignored, including malformed backups.
	writeTestFile("20-multus-old.conf", `{`)
	writeTestFile("99-multus-backup.conf", `{"type":"multus-shim","defaultNetworks":["extra1","extra2"]}`)

	got, err := MultusDelegateOffset(dir, "default")
	if err != nil {
		t.Fatalf("MultusDelegateOffset() error: %v", err)
	}
	if got != 2 {
		t.Fatalf("MultusDelegateOffset() = %d, want 2", got)
	}
}

func TestMultusDelegateOffsetReportsParseError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "00-multus.conf"), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MultusDelegateOffset(dir, "default"); err == nil || !strings.Contains(err.Error(), "parse CNI config") {
		t.Fatalf("MultusDelegateOffset() error = %v, want parse error", err)
	}
}
