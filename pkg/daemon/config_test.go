package daemon

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestParseFlagsAcceptsLegacyOVSVsctlConcurrency(t *testing.T) {
	for _, value := range []string{"0", "17", "100"} {
		t.Run(value, func(t *testing.T) {
			oldArgs, oldFlags, oldLogLevel := os.Args, pflag.CommandLine, logrus.GetLevel()
			t.Cleanup(func() {
				os.Args, pflag.CommandLine = oldArgs, oldFlags
				logrus.SetLevel(oldLogLevel)
			})
			// PanicOnError makes the daemon's fatal flag parsing testable in process.
			pflag.CommandLine = pflag.NewFlagSet("daemon", pflag.PanicOnError)
			os.Args = []string{"daemon", "--ovs-vsctl-concurrency=" + value, "--mtu=1400"}
			var config *Configuration
			require.NotPanics(t, func() { config = ParseFlags() }, "existing deployments may keep the removed CLI concurrency option")
			require.Equal(t, 1400, config.MTU, "arguments after the legacy option must still be parsed")
		})
	}
}

func TestParseFlagsGeneveTxOff(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "disabled by default", want: false},
		{name: "enabled explicitly", args: []string{"--set-geneve-tx-off=true"}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldArgs, oldFlags, oldLogLevel := os.Args, pflag.CommandLine, logrus.GetLevel()
			t.Cleanup(func() {
				os.Args, pflag.CommandLine = oldArgs, oldFlags
				logrus.SetLevel(oldLogLevel)
			})
			pflag.CommandLine = pflag.NewFlagSet("daemon", pflag.PanicOnError)
			os.Args = append([]string{"daemon"}, tt.args...)

			config := ParseFlags()
			require.Equal(t, tt.want, config.SetGeneveTxOff)
		})
	}
}

func TestParseFlagsMacLearningFallback(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "enabled by default", want: true},
		{name: "disabled explicitly", args: []string{"--mac-learning-fallback=false"}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldArgs, oldFlags, oldLogLevel := os.Args, pflag.CommandLine, logrus.GetLevel()
			t.Cleanup(func() {
				os.Args, pflag.CommandLine = oldArgs, oldFlags
				logrus.SetLevel(oldLogLevel)
			})
			pflag.CommandLine = pflag.NewFlagSet("daemon", pflag.PanicOnError)
			os.Args = append([]string{"daemon"}, tt.args...)

			config := ParseFlags()
			require.Equal(t, tt.want, config.MacLearningFallback)
		})
	}
}

func TestParseNodeNetworks(t *testing.T) {
	tests := []struct {
		name        string
		node        *corev1.Node
		expected    map[string]string
		expectError bool
	}{
		{
			name:     "nil node",
			node:     nil,
			expected: map[string]string{},
		},
		{
			name: "node without annotations",
			node: &corev1.Node{
				Name: "test-node",
			},
			expected: map[string]string{},
		},
		{
			name: "node with empty annotation",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: ""},
			},
			expected: map[string]string{},
		},
		{
			name: "node with valid single network",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: `{"storage": "192.168.1.3"}`},
			},
			expected: map[string]string{"storage": "192.168.1.3"},
		},
		{
			name: "node with valid multiple networks",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: `{"storage": "192.168.1.3", "app": "172.10.0.10"}`},
			},
			expected: map[string]string{"storage": "192.168.1.3", "app": "172.10.0.10"},
		},
		{
			name: "node with IPv6 address",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: `{"storage": "fd00::1"}`},
			},
			expected: map[string]string{"storage": "fd00::1"},
		},
		{
			name: "invalid JSON format",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: `invalid json`},
			},
			expectError: true,
		},
		{
			name: "invalid IP address",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: `{"storage": "invalid-ip"}`},
			},
			expectError: true,
		},
		{
			name: "IP with CIDR notation (invalid)",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: `{"storage": "192.168.1.3/24"}`},
			},
			expectError: true,
		},
		{
			name: "empty IP value",
			node: &corev1.Node{
				Name:        "test-node",
				Annotations: map[string]string{util.NodeNetworksAnnotation: `{"storage": ""}`},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseNodeNetworks(tt.node)
			if tt.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestGetEncapIPByNetwork(t *testing.T) {
	config := &Configuration{
		DefaultEncapIP: "10.0.0.1",
		NodeNetworks: map[string]string{
			"storage": "192.168.1.3",
			"app":     "172.10.0.10",
		},
	}

	tests := []struct {
		name        string
		networkName string
		expected    string
		expectError bool
	}{
		{
			name:        "empty network name returns default",
			networkName: "",
			expected:    "10.0.0.1",
		},
		{
			name:        "existing network storage",
			networkName: "storage",
			expected:    "192.168.1.3",
		},
		{
			name:        "existing network app",
			networkName: "app",
			expected:    "172.10.0.10",
		},
		{
			name:        "non-existent network",
			networkName: "unknown",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := config.GetEncapIPByNetwork(tt.networkName)
			if tt.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestComputePodMTU(t *testing.T) {
	tests := []struct {
		name        string
		ifaceMTU    int
		networkType string
		encapIsIPv6 bool
		maxMTU      int
		expected    int
		expectError bool
	}{
		{
			name:        "geneve ipv4 no cap",
			ifaceMTU:    1500,
			networkType: util.NetworkTypeGeneve,
			expected:    1400,
		},
		{
			name:        "vlan ipv4 no cap uses geneve header",
			ifaceMTU:    1500,
			networkType: util.NetworkTypeVlan,
			expected:    1400,
		},
		{
			name:        "vxlan ipv4 no cap",
			ifaceMTU:    1500,
			networkType: util.NetworkTypeVxlan,
			expected:    1450,
		},
		{
			name:        "stt ipv4 no cap",
			ifaceMTU:    1500,
			networkType: util.NetworkTypeStt,
			expected:    1428,
		},
		{
			name:        "geneve ipv6 subtracts additional 20",
			ifaceMTU:    1500,
			networkType: util.NetworkTypeGeneve,
			encapIsIPv6: true,
			expected:    1380,
		},
		{
			name:        "jumbo frame geneve capped to 1500",
			ifaceMTU:    9000,
			networkType: util.NetworkTypeGeneve,
			maxMTU:      1500,
			expected:    1500,
		},
		{
			name:        "cap not triggered when computed value below cap",
			ifaceMTU:    1500,
			networkType: util.NetworkTypeGeneve,
			maxMTU:      1500,
			expected:    1400,
		},
		{
			name:        "cap equal to computed value is a no-op",
			ifaceMTU:    1600,
			networkType: util.NetworkTypeGeneve,
			maxMTU:      1500,
			expected:    1500,
		},
		{
			name:        "cap zero disables the cap on jumbo frames",
			ifaceMTU:    9000,
			networkType: util.NetworkTypeGeneve,
			maxMTU:      0,
			expected:    8900,
		},
		{
			name:        "jumbo frame vxlan ipv6 capped",
			ifaceMTU:    9000,
			networkType: util.NetworkTypeVxlan,
			encapIsIPv6: true,
			maxMTU:      1500,
			expected:    1500,
		},
		{
			name:        "invalid network type errors",
			ifaceMTU:    1500,
			networkType: "bogus",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := computePodMTU(tt.ifaceMTU, tt.networkType, tt.encapIsIPv6, tt.maxMTU)
			if tt.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestGetEncapIPByNetworkEmptyNodeNetworks(t *testing.T) {
	config := &Configuration{
		DefaultEncapIP: "10.0.0.1",
		NodeNetworks:   nil,
	}

	ip, err := config.GetEncapIPByNetwork("")
	require.NoError(t, err)
	require.Equal(t, "10.0.0.1", ip)

	_, err = config.GetEncapIPByNetwork("storage")
	require.Error(t, err)
}

func TestSelectEncapIP(t *testing.T) {
	addrs := func(cidrs ...string) []net.Addr {
		ret := make([]net.Addr, 0, len(cidrs))
		for _, cidr := range cidrs {
			ip, ipNet, err := net.ParseCIDR(cidr)
			require.NoError(t, err)
			ret = append(ret, &net.IPNet{IP: ip, Mask: ipNet.Mask})
		}
		return ret
	}

	tests := []struct {
		name          string
		addrs         []net.Addr
		srcIPs        []string
		hostTunnelSrc bool
		nodeIPs       []string
		expected      string
	}{{
		name:     "no address",
		addrs:    addrs(),
		expected: "",
	}, {
		name:     "single /32 assigned by cloud dhcp",
		addrs:    addrs("10.198.0.140/32", "fe80::2c28:3aff:fe25:bf57/64"),
		expected: "10.198.0.140",
	}, {
		name:     "single /128",
		addrs:    addrs("fd00::1/128", "fe80::1/64"),
		expected: "fd00::1",
	}, {
		name:     "dual stack full mask addresses",
		addrs:    addrs("10.198.0.140/32", "fd00::1/128"),
		expected: "10.198.0.140",
	}, {
		name:     "vip is skipped in favor of the node address",
		addrs:    addrs("192.168.0.11/32", "192.168.0.10/24"),
		expected: "192.168.0.10",
	}, {
		name:          "vip is used when host tunnel src is enabled",
		addrs:         addrs("192.168.0.11/32", "192.168.0.10/24"),
		hostTunnelSrc: true,
		expected:      "192.168.0.11",
	}, {
		name:     "all full mask addresses of the family are skipped but one remains per family",
		addrs:    addrs("192.168.0.11/32", "192.168.0.12/32", "fd00::1/128"),
		expected: "fd00::1",
	}, {
		name:     "node ip is used even when another full mask address exists",
		addrs:    addrs("192.168.0.11/32", "192.168.0.10/32"),
		nodeIPs:  []string{"192.168.0.10"},
		expected: "192.168.0.10",
	}, {
		name:     "no candidate is left when every address of the single stack nic is a vip",
		addrs:    addrs("192.168.0.11/32", "192.168.0.12/32"),
		expected: "",
	}, {
		name:     "address must be a route source when any exists",
		addrs:    addrs("192.168.0.10/24", "192.168.1.10/24"),
		srcIPs:   []string{"192.168.1.10"},
		expected: "192.168.1.10",
	}, {
		name:     "no address matches the route sources",
		addrs:    addrs("192.168.0.10/24"),
		srcIPs:   []string{"192.168.1.10"},
		expected: "",
	}, {
		name:     "full mask address is not a vip when the other address is not a route source",
		addrs:    addrs("10.0.0.10/32", "10.0.0.11/24"),
		srcIPs:   []string{"10.0.0.10"},
		expected: "10.0.0.10",
	}, {
		name:     "loopback and link local addresses are ignored",
		addrs:    addrs("127.0.0.1/8", "169.254.1.1/16", "10.198.0.140/32"),
		expected: "10.198.0.140",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, selectEncapIP(tt.addrs, tt.srcIPs, tt.hostTunnelSrc, tt.nodeIPs...))
		})
	}
}

func TestMultusDelegateOffsetForPodReloadsConfig(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "00-multus.conf")
	writeConfig := func(config string) {
		t.Helper()
		require.NoError(t, os.WriteFile(confPath, []byte(config), 0o600))
	}

	writeConfig(`{"type":"multus-shim","clusterNetwork":"/host/etc/cni/net.d/01-kube-ovn.conflist","defaultNetworks":["extra"]}`)
	config := &Configuration{CniConfDir: dir}
	offset, err := config.multusDelegateOffsetForPod("default")
	require.NoError(t, err)
	require.Equal(t, 2, offset)
	offset, err = config.multusDelegateOffsetForPod("kube-system")
	require.NoError(t, err)
	require.Equal(t, 1, offset, "system namespace omits configured defaultNetworks")

	writeConfig(`{"type":"multus-shim","clusterNetwork":"/host/etc/cni/net.d/01-kube-ovn.conflist","defaultNetworks":["extra1","extra2"]}`)
	offset, err = config.multusDelegateOffsetForPod("default")
	require.NoError(t, err)
	require.Equal(t, 3, offset, "reloaded configuration must be honored")
}
