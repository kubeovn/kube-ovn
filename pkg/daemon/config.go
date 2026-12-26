package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/aclsampling"
	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	clientset "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/table"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// Configuration is the daemon conf
type Configuration struct {
	InstallCNIConfig    bool
	EnableTunnelNotrack bool
	CniConfDir          string
	CniConfFile         string
	CniConfName         string

	// interface being used for tunnel
	tunnelIface     string
	Iface           string
	HostTunnelSrc   bool
	DPDKTunnelIface string
	MTU             int
	MaxMTU          int
	MSS             int
	EnableMirror    bool
	MirrorNic       string
	BindSocket      string
	OvsSocket       string
	KubeConfigFile  string
	KubeClient      kubernetes.Interface
	KubeOvnClient   clientset.Interface
	// VswitchTables is injected before Init so startup OVSDB writes use the
	// same generic database handle as the daemon controller.
	VswitchTables                 table.Provider
	PodName                       string
	PodNamespace                  string
	NodeName                      string
	NodeIPv4                      string
	NodeIPv6                      string
	ServiceClusterIPRange         string
	ClusterRouter                 string
	NodeSwitch                    string
	EncapChecksum                 bool
	EnablePprof                   bool
	MacLearningFallback           bool
	PprofPort                     int32
	SecureServing                 bool
	NetworkType                   string
	DefaultProviderName           string
	DefaultInterfaceName          string
	ExternalGatewayConfigNS       string
	ExternalGatewaySwitch         string // provider network underlay vlan subnet
	EnableMetrics                 bool
	EnableArpDetectIPConflict     bool
	KubeletDir                    string
	EnableVerboseConnCheck        bool
	TCPConnCheckPort              int32
	UDPConnCheckPort              int32
	EnableTProxy                  bool
	EnableNMHelper                bool
	EnableRecompute               bool
	SetGeneveTxOff                bool
	SetVxlanTxOff                 bool
	LogPerm                       string
	EnableNonPrimaryCNI           bool
	ACLSampling                   aclsampling.NodeConfig
	GatewayNetfilterMode          string
	KubeProxyModeEndpoint         string
	GatewayNetfilterDetectTimeout time.Duration

	// TLS configuration for secure serving
	TLSMinVersion       string
	TLSMaxVersion       string
	TLSCipherSuites     []string
	TLSCurvePreferences []string

	// NodeNetworks stores the mapping of network name to encap IP from node annotation
	NodeNetworks      map[string]string
	nodeNetworksMutex sync.RWMutex
	DefaultEncapIP    string
}

// ParseFlags will parse cmd args then init kubeClient and configuration
// TODO: validate configuration
func ParseFlags() *Configuration {
	var (
		argInstallCNIConfig      = pflag.Bool("install-cni-config", false, "Install CNI config")
		argCniConfDir            = pflag.String("cni-conf-dir", "/etc/cni/net.d", "Path of the CNI config directory.")
		argCniConfFile           = pflag.String("cni-conf-file", "/kube-ovn/01-kube-ovn.conflist", "Path of the CNI config file.")
		argsCniConfName          = pflag.String("cni-conf-name", "01-kube-ovn.conflist", "Specify the kube-ovn conflist name in /etc/cni/net.d/")
		argIface                 = pflag.String("iface", "", "The interface used for inter-host pod communication; when empty, the interface that owns POD_IP or a node internal IP is used")
		argHostTunnelSrc         = pflag.Bool("host-tunnel-src", false, "Enable /32 address selection for the tunnel source, excludes localhost addresses unless explicitly allowed.")
		argDPDKTunnelIface       = pflag.String("dpdk-tunnel-iface", "br-phy", "Specifies the DPDK tunnel interface; the node tunnel interface annotation and DPDK mode take precedence")
		argMTU                   = pflag.Int("mtu", 0, "The MTU used by pod interfaces in overlay networks; when set to 0, it is derived from the selected interface MTU based on the network type and IP family")
		argMaxMTU                = pflag.Int("max-mtu", 0, "Upper bound applied to the auto-computed pod MTU (0 disables the cap). Useful when the underlay uses jumbo frames but pod traffic egresses to a 1500-byte path (e.g. the internet), where the uncapped value would cause fragmentation or PMTUD-dependent blackholes. Ignored when --mtu is set explicitly.")
		argEnableMirror          = pflag.Bool("enable-mirror", false, "Enable traffic mirror (default false)")
		argMirrorNic             = pflag.String("mirror-iface", "mirror0", "The mirror nic name that will be created by kube-ovn")
		argBindSocket            = pflag.String("bind-socket", defaultBindSocket, "The socket daemon bind to.")
		argOvsSocket             = pflag.String("ovs-socket", "", "The socket to local ovs-server")
		argKubeConfigFile        = pflag.String("kubeconfig", "", "Path to kubeconfig file with authorization and master location information. If not set use the inCluster token.")
		argServiceClusterIPRange = pflag.String("service-cluster-ip-range", "10.96.0.0/12", "The kubernetes service cluster ip range")
		argClusterRouter         = pflag.String("cluster-router", util.DefaultVpc, "The router name for cluster router")
		argNodeSwitch            = pflag.String("node-switch", "join", "The name of node gateway switch which help node to access pod network")
		argEncapChecksum         = pflag.Bool("encap-checksum", true, "Enable checksum")
		argEnablePprof           = pflag.Bool("enable-pprof", false, "Enable pprof")
		argPprofPort             = pflag.Int32("pprof-port", 10665, "The port to get profiling data")
		argSecureServing         = pflag.Bool("secure-serving", false, "Enable secure serving")
		argMacLearningFallback   = pflag.Bool("mac-learning-fallback", true, "Fallback to the legacy MAC learning mode")

		argsNetworkType                  = pflag.String("network-type", util.NetworkTypeGeneve, "Tunnel encapsulation protocol in overlay networks")
		argsDefaultProviderName          = pflag.String("default-provider-name", "provider", "The vlan or vxlan type default provider interface name")
		argsDefaultInterfaceName         = pflag.String("default-interface-name", "", "The default host interface name in the vlan/vxlan type")
		argExternalGatewayConfigNS       = pflag.String("external-gateway-config-ns", "kube-system", "The namespace of the external-gateway-config ConfigMap")
		argExternalGatewaySwitch         = pflag.String("external-gateway-switch", "external", "The external gateway switch used to provide external network access")
		argEnableMetrics                 = pflag.Bool("enable-metrics", true, "Whether to support metrics query")
		argEnableArpDetectIPConflict     = pflag.Bool("enable-arp-detect-ip-conflict", true, "Whether to support arp detect ip conflict in underlay network")
		argKubeletDir                    = pflag.String("kubelet-dir", "/var/lib/kubelet", "Path of the kubelet directory")
		argEnableVerboseConnCheck        = pflag.Bool("enable-verbose-conn-check", false, "enable TCP/UDP connectivity check listen port")
		argTCPConnectivityCheckPort      = pflag.Int32("tcp-conn-check-port", 8100, "TCP connectivity Check Port")
		argUDPConnectivityCheckPort      = pflag.Int32("udp-conn-check-port", 8101, "UDP connectivity Check Port")
		argEnableRecompute               = pflag.Bool("enable-recompute", false, "Enable periodic ovn-controller recompute")
		argEnableTProxy                  = pflag.Bool("enable-tproxy", false, "enable tproxy for vpc pod probes")
		argEnableNMHelper                = pflag.Bool("enable-nm-helper", false, "use NetworkManager for ProviderNetwork NICs through the nm-helper container; when false, cni-server does not use NetworkManager")
		argSetGeneveTxOff                = pflag.Bool("set-geneve-tx-off", false, "Whether to set genev_sys_6081 tx off; when false, turn it back on")
		argSetVxlanTxOff                 = pflag.Bool("set-vxlan-tx-off", false, "Whether to set vxlan_sys_4789 tx off")
		argLogPerm                       = pflag.String("log-perm", "640", "The permission for the log file")
		argGatewayNetfilterMode          = pflag.String("gateway-netfilter-mode", "auto", "gateway netfilter backend: auto, iptables, or nftables")
		argKubeProxyModeEndpoint         = pflag.String("kube-proxy-mode-endpoint", "http://localhost:10249/proxyMode", "local kube-proxy proxyMode endpoint")
		argGatewayNetfilterDetectTimeout = pflag.Duration("gateway-netfilter-detect-timeout", 30*time.Second, "maximum time to detect the kube-proxy mode during cold start")

		argTLSMinVersion           = pflag.String("tls-min-version", "", "The minimum TLS version to use for secure serving. Supported values: TLS10, TLS11, TLS12, TLS13. If not set, the default is used based on the Go version.")
		argTLSMaxVersion           = pflag.String("tls-max-version", "", "The maximum TLS version to use for secure serving. Supported values: TLS10, TLS11, TLS12, TLS13. If not set, the default is used based on the Go version.")
		argTLSCipherSuites         = pflag.StringSlice("tls-cipher-suites", nil, "Comma-separated list of TLS cipher suite names to use for secure serving (e.g., 'TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384'). Names must match Go's crypto/tls package. See Go documentation for available suites. If not set, defaults are used. Users are responsible for selecting secure cipher suites.")
		argTLSCurvePreferences     = pflag.StringSlice("tls-curve-preferences", nil, "Comma-separated list of TLS key exchange group names to use for secure serving (e.g., 'X25519MLKEM768'). If not set, defaults are used.")
		argNonPrimaryCNI           = pflag.Bool("non-primary-cni-mode", false, "Use Kube-OVN in non primary cni mode. When true, skip setting NetworkUnavailable node condition")
		argEnableTunnelNotrack     = pflag.Bool("enable-tunnel-notrack", true, "Enable NOTRACK for overlay tunnel traffic to avoid connection tracking overhead. Note: Must be set to false in intermediate NAT scenarios (e.g. VPC NAT Gateway) where overlay tunnel traffic requires conntrack.")
		argEnableACLSampling       = pflag.Bool("enable-acl-sampling", false, "Enable experimental local ACL sample delivery")
		argACLSamplingSetID        = pflag.Uint32("acl-sampling-set-id", aclsampling.DefaultSetID, "Observation domain ID used by ACL sample collectors")
		argACLSamplingLocalGroupID = pflag.Uint32("acl-sampling-local-group-id", aclsampling.DefaultLocalGroupID, "Local psample group ID used to deliver ACL samples")
	)

	// Older charts still pass this option when upgrading only the daemon image.
	// Native OVSDB operations no longer use the ovs-vsctl concurrency limiter.
	pflag.Int32("ovs-vsctl-concurrency", 100, "Deprecated compatibility option; ignored")
	if err := pflag.CommandLine.MarkDeprecated("ovs-vsctl-concurrency", "native OVSDB operations do not use this limit"); err != nil {
		util.LogFatalAndExit(err, "failed to deprecate legacy flag")
	}

	// mute info log for ipset lib
	logrus.SetLevel(logrus.WarnLevel)

	klogFlags := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(klogFlags)

	// Sync the glog and klog flags.
	pflag.CommandLine.VisitAll(func(f1 *pflag.Flag) {
		f2 := klogFlags.Lookup(f1.Name)
		if f2 != nil {
			value := f1.Value.String()
			if err := f2.Value.Set(value); err != nil {
				util.LogFatalAndExit(err, "failed to set flag")
			}
		}
	})

	pflag.CommandLine.AddGoFlagSet(klogFlags)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	config := &Configuration{
		InstallCNIConfig:          *argInstallCNIConfig,
		CniConfDir:                *argCniConfDir,
		CniConfFile:               *argCniConfFile,
		CniConfName:               *argsCniConfName,
		Iface:                     *argIface,
		HostTunnelSrc:             *argHostTunnelSrc,
		DPDKTunnelIface:           *argDPDKTunnelIface,
		MTU:                       *argMTU,
		MaxMTU:                    *argMaxMTU,
		EnableMirror:              *argEnableMirror,
		MirrorNic:                 *argMirrorNic,
		BindSocket:                *argBindSocket,
		OvsSocket:                 *argOvsSocket,
		KubeConfigFile:            *argKubeConfigFile,
		EnablePprof:               *argEnablePprof,
		SecureServing:             *argSecureServing,
		PprofPort:                 *argPprofPort,
		MacLearningFallback:       *argMacLearningFallback,
		NodeName:                  os.Getenv(util.EnvNodeName),
		PodNamespace:              os.Getenv(util.EnvPodNamespace),
		PodName:                   os.Getenv(util.EnvPodName),
		ServiceClusterIPRange:     *argServiceClusterIPRange,
		ClusterRouter:             *argClusterRouter,
		NodeSwitch:                *argNodeSwitch,
		EncapChecksum:             *argEncapChecksum,
		NetworkType:               *argsNetworkType,
		DefaultProviderName:       *argsDefaultProviderName,
		DefaultInterfaceName:      *argsDefaultInterfaceName,
		ExternalGatewayConfigNS:   *argExternalGatewayConfigNS,
		ExternalGatewaySwitch:     *argExternalGatewaySwitch,
		EnableMetrics:             *argEnableMetrics,
		EnableArpDetectIPConflict: *argEnableArpDetectIPConflict,
		KubeletDir:                *argKubeletDir,
		EnableVerboseConnCheck:    *argEnableVerboseConnCheck,
		TCPConnCheckPort:          *argTCPConnectivityCheckPort,
		UDPConnCheckPort:          *argUDPConnectivityCheckPort,
		EnableTProxy:              *argEnableTProxy,
		EnableNMHelper:            *argEnableNMHelper,
		EnableRecompute:           *argEnableRecompute,
		SetGeneveTxOff:            *argSetGeneveTxOff,
		SetVxlanTxOff:             *argSetVxlanTxOff,
		LogPerm:                   *argLogPerm,
		TLSMinVersion:             *argTLSMinVersion,
		TLSMaxVersion:             *argTLSMaxVersion,
		TLSCipherSuites:           *argTLSCipherSuites,
		TLSCurvePreferences:       *argTLSCurvePreferences,
		EnableNonPrimaryCNI:       *argNonPrimaryCNI,
		EnableTunnelNotrack:       *argEnableTunnelNotrack,
		ACLSampling: aclsampling.NodeConfig{
			Enabled:      *argEnableACLSampling,
			SetID:        *argACLSamplingSetID,
			LocalGroupID: *argACLSamplingLocalGroupID,
		},
		GatewayNetfilterMode:          *argGatewayNetfilterMode,
		KubeProxyModeEndpoint:         *argKubeProxyModeEndpoint,
		GatewayNetfilterDetectTimeout: *argGatewayNetfilterDetectTimeout,
	}

	return config
}

func (config *Configuration) Init(nicBridgeMappings map[string]string) error {
	if err := config.ACLSampling.Validate(); err != nil {
		return fmt.Errorf("invalid ACL sampling configuration: %w", err)
	}

	if config.NodeName == "" {
		klog.Info("node name not specified in command line parameters, fall back to the environment variable")
		if config.NodeName = strings.ToLower(os.Getenv(util.EnvNodeName)); config.NodeName == "" {
			klog.Info("node name not specified in environment variables, fall back to the hostname")
			hostname, err := os.Hostname()
			if err != nil {
				return fmt.Errorf("failed to get hostname: %w", err)
			}
			config.NodeName = strings.ToLower(hostname)
		}
	}

	if err := config.initKubeClient(); err != nil {
		klog.Error(err)
		return err
	}
	if err := config.initNicConfig(nicBridgeMappings); err != nil {
		klog.Error(err)
		return err
	}

	klog.Infof("daemon config: %v", config)
	return nil
}

// computePodMTU derives the pod MTU from the tunnel interface MTU and network
// type. When maxMTU > 0, the result is capped at maxMTU. This guards against
// jumbo-frame underlays (e.g. 9000) producing pod MTUs that trigger
// fragmentation or PMTUD blackholes on egress paths clamped to 1500.
func computePodMTU(ifaceMTU int, networkType string, encapIsIPv6 bool, maxMTU int) (int, error) {
	var podMTU int

	// Compute the MTU based on the tunnel overhead
	switch networkType {
	case util.NetworkTypeGeneve, util.NetworkTypeVlan:
		podMTU = ifaceMTU - util.GeneveHeaderLength
	case util.NetworkTypeVxlan:
		podMTU = ifaceMTU - util.VxlanHeaderLength
	case util.NetworkTypeStt:
		podMTU = ifaceMTU - util.SttHeaderLength
	default:
		return 0, fmt.Errorf("invalid network type: %s", networkType)
	}

	if encapIsIPv6 {
		// IPv6 header size is 40
		podMTU -= 20
	}

	// If maxMTU is specified, clamp MTU to the value provided
	if maxMTU > 0 && podMTU > maxMTU {
		podMTU = maxMTU
	}

	return podMTU, nil
}

func (config *Configuration) initNicConfig(nicBridgeMappings map[string]string) error {
	// Support to specify node network card separately
	node, err := config.KubeClient.CoreV1().Nodes().Get(context.Background(), config.NodeName, metav1.GetOptions{})
	if err != nil {
		klog.Errorf("Failed to find node info, err: %v", err)
		return err
	}
	config.NodeIPv4, config.NodeIPv6 = util.GetNodeInternalIP(*node)
	if nodeTunnelName := node.GetAnnotations()[util.TunnelInterfaceAnnotation]; nodeTunnelName != "" {
		config.Iface = nodeTunnelName
		klog.Infof("Find node tunnel interface name: %v", nodeTunnelName)
	}

	isDPDKNode := node.GetLabels()[util.OvsDpTypeLabel] == "userspace"
	if isDPDKNode {
		config.Iface = config.DPDKTunnelIface
	}

	var mtu int
	var encapIP string
	if config.Iface == "" {
		encapIP = config.getEncapIP(node)
		if config.Iface, mtu, err = getIfaceByIP(encapIP); err != nil {
			klog.Errorf("failed to get interface by IP %s: %v", encapIP, err)
			return err
		}
	} else {
		tunnelNic := config.Iface
		iface, err := findTunnelInterface(tunnelNic, nicBridgeMappings)
		if err != nil {
			klog.Errorf("failed to find iface %s, %v", tunnelNic, err)
			return err
		}
		srcIPs, err := getSrcIPsByRoutes(iface)
		if err != nil {
			return fmt.Errorf("failed to get src IPs by routes on interface %s: %w", iface.Name, err)
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return fmt.Errorf("failed to get iface addr. %w", err)
		}
		encapIP = selectEncapIP(addrs, srcIPs, config.HostTunnelSrc, config.NodeIPv4, config.NodeIPv6)
		if len(encapIP) == 0 {
			return fmt.Errorf("iface %s has no valid IP address", tunnelNic)
		}

		klog.Infof("use %s on %s as tunnel address", encapIP, iface.Name)
		mtu = iface.MTU
		config.tunnelIface = iface.Name
	}

	encapIsIPv6 := util.CheckProtocol(encapIP) == kubeovnv1.ProtocolIPv6

	if config.MTU == 0 {
		podMTU, err := computePodMTU(mtu, config.NetworkType, encapIsIPv6, config.MaxMTU)
		if err != nil {
			return err
		}
		config.MTU = podMTU
		// Warn but do not raise: the path MTU is dictated by the underlying
		// link, and forcing the value above it would replace silent IPv6
		// drops with silent IPv4 fragmentation/blackholing.
		if encapIsIPv6 && config.MTU < util.IPv6MinMTU {
			// tunnelIface is only set when the user pinned config.Iface and
			// the resolved nic may differ (bridge mapping); fall back to
			// config.Iface for the auto-discovery path where tunnelIface is
			// empty.
			ifaceName := config.tunnelIface
			if ifaceName == "" {
				ifaceName = config.Iface
			}
			klog.Warningf("auto-computed MTU %d on interface %s is below the IPv6 minimum %d; IPv6 traffic on default subnets will be dropped", config.MTU, ifaceName, util.IPv6MinMTU)
		}
	}

	config.MSS = config.MTU - util.TCPIPHeaderLength

	if err := config.setChecksum(config.EncapChecksum); err != nil {
		klog.Errorf("failed to set checksum offload, %v", err)
	}

	if err = config.initRuntimeConfig(node); err != nil {
		klog.Error(err)
		return err
	}

	config.DefaultEncapIP = encapIP
	networks, err := parseNodeNetworks(node)
	if err != nil {
		klog.Errorf("failed to parse node networks, using empty networks: %v", err)
	}
	config.NodeNetworks = networks
	return config.setEncapIPs()
}

func (config *Configuration) getEncapIP(node *corev1.Node) string {
	if podIP := os.Getenv(util.EnvPodIP); podIP != "" {
		return podIP
	}

	klog.Info("environment variable POD_IP not found, fall back to node address")
	ipv4, ipv6 := util.GetNodeInternalIP(*node)
	if ipv4 != "" {
		return ipv4
	}
	return ipv6
}

// selectEncapIP picks the tunnel source address among the addresses of the tunnel
// interface. It returns an empty string if no address is usable.
//
// Full-mask addresses sharing an interface with another usable address of the same
// family are treated as VIPs unless they are node addresses or hostTunnelSrc is set.
func selectEncapIP(addrs []net.Addr, srcIPs []string, hostTunnelSrc bool, nodeIPs ...string) string {
	candidates := make([]net.IPNet, 0, len(addrs))
	var n4, n6 int
	for _, addr := range addrs {
		ip, ipNet, err := net.ParseCIDR(addr.String())
		if err != nil {
			klog.Errorf("Failed to parse CIDR address %s: %v, skipping", addr.String(), err)
			continue
		}
		if ip.IsLinkLocalUnicast() || ip.IsLoopback() {
			continue
		}
		if len(srcIPs) != 0 && !slices.Contains(srcIPs, ip.String()) {
			continue
		}
		candidates = append(candidates, net.IPNet{IP: ip, Mask: ipNet.Mask})
		if ip.To4() != nil {
			n4++
		} else {
			n6++
		}
	}

	for _, candidate := range candidates {
		ipStr := candidate.IP.String()
		sameFamily := n4
		if candidate.IP.To4() == nil {
			sameFamily = n6
		}
		if ones, bits := candidate.Mask.Size(); ones == bits && sameFamily > 1 && !hostTunnelSrc &&
			!slices.Contains(nodeIPs, ipStr) {
			klog.Infof("Skip address %s: it looks like a vip, the interface has %d usable addresses of the same family",
				ipStr, sameFamily)
			continue
		}
		return ipStr
	}
	return ""
}

// findTunnelInterface resolves ifaceStr like findInterface, but returns the
// provider bridge instead of a NIC that has been added to one.
func findTunnelInterface(ifaceStr string, bridgeMappings map[string]string) (*net.Interface, error) {
	if brName := bridgeMappings[ifaceStr]; brName != "" {
		klog.Infof("nic %s has been bridged to %s, use %s as the tunnel interface instead", ifaceStr, brName, brName)
		return findInterface(brName)
	}
	iface, err := findInterface(ifaceStr)
	if err != nil {
		return nil, err
	}
	// The mappings use primary names, while ifaceStr may be an altname or a pattern.
	if brName := bridgeMappings[iface.Name]; brName != "" {
		klog.Infof("nic %s has been bridged to %s, use %s as the tunnel interface instead", iface.Name, brName, brName)
		return findInterface(brName)
	}
	return iface, nil
}

func findInterface(ifaceStr string) (*net.Interface, error) {
	iface, err := net.InterfaceByName(ifaceStr)
	if err == nil && iface != nil {
		return iface, nil
	}
	// An exact alternative name is more specific than any pattern match below.
	if iface := findInterfaceByAltName(func(name string) bool { return name == ifaceStr }); iface != nil {
		return iface, nil
	}
	ifaceRegex, err := regexp.Compile("(" + strings.Join(strings.Split(ifaceStr, ","), ")|(") + ")")
	if err != nil {
		klog.Errorf("Invalid interface regex %s", ifaceStr)
		return nil, err
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		klog.Errorf("failed to list interfaces, %v", err)
		return nil, err
	}
	for _, iface := range ifaces {
		if ifaceRegex.MatchString(iface.Name) {
			return &iface, nil
		}
	}
	if iface := findInterfaceByAltName(ifaceRegex.MatchString); iface != nil {
		return iface, nil
	}
	klog.Errorf("network interface %s not exist", ifaceStr)
	return nil, fmt.Errorf("network interface %s not exist", ifaceStr)
}

func (config *Configuration) initKubeClient() error {
	var cfg *rest.Config
	var err error
	if config.KubeConfigFile == "" {
		klog.Infof("no --kubeconfig, use in-cluster kubernetes config")
		cfg, err = rest.InClusterConfig()
		if err != nil {
			klog.Errorf("use in cluster config failed %v", err)
			return err
		}
	} else {
		cfg, err = clientcmd.BuildConfigFromFlags("", config.KubeConfigFile)
		if err != nil {
			klog.Errorf("use --kubeconfig %s failed %v", config.KubeConfigFile, err)
			return err
		}
	}

	// try to connect to apiserver's tcp port
	if err = util.DialAPIServer(cfg.Host, 3*time.Second, 10); err != nil {
		klog.Errorf("failed to dial apiserver: %v", err)
		return err
	}

	cfg.QPS = 1000
	cfg.Burst = 2000

	kubeOvnClient, err := clientset.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init kubeovn client failed %v", err)
		return err
	}
	config.KubeOvnClient = kubeOvnClient

	cfg.ContentType = util.ContentTypeProtobuf
	cfg.AcceptContentTypes = util.AcceptContentTypes
	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init kubernetes client failed %v", err)
		return err
	}
	config.KubeClient = kubeClient

	return nil
}

func parseNodeNetworks(node *corev1.Node) (map[string]string, error) {
	networks := make(map[string]string)
	if node == nil || node.Annotations == nil {
		return networks, nil
	}

	annotation := node.Annotations[util.NodeNetworksAnnotation]
	if annotation == "" {
		return networks, nil
	}

	if err := json.Unmarshal([]byte(annotation), &networks); err != nil {
		return nil, fmt.Errorf("failed to parse node networks annotation %q: %w", annotation, err)
	}

	for networkName, ip := range networks {
		if net.ParseIP(ip) == nil {
			return nil, fmt.Errorf("invalid encap IP %q for network %q", ip, networkName)
		}
	}

	return networks, nil
}

func (config *Configuration) setEncapIPs() error {
	config.nodeNetworksMutex.RLock()
	networks := config.NodeNetworks
	defaultIP := config.DefaultEncapIP
	config.nodeNetworksMutex.RUnlock()

	ips := []string{defaultIP}
	for _, ip := range networks {
		if ip != defaultIP && !slices.Contains(ips, ip) {
			ips = append(ips, ip)
		}
	}
	slices.Sort(ips[1:])

	encapIPStr := strings.Join(ips, ",")
	if err := config.updateOpenVSwitchExternalIDs(
		"daemon-encap-ip-update",
		map[string]*string{
			"ovn-encap-ip":         new(encapIPStr),
			"ovn-encap-ip-default": new(defaultIP),
		},
	); err != nil {
		return err
	}

	klog.Infof("set ovn-encap-ip=%s, ovn-encap-ip-default=%s", encapIPStr, defaultIP)
	return nil
}

// SetDefaultEncapIP updates the default encap IP under the node networks lock,
// as setEncapIPs/GetEncapIPByNetwork read it concurrently from other goroutines
func (config *Configuration) SetDefaultEncapIP(ip string) {
	config.nodeNetworksMutex.Lock()
	config.DefaultEncapIP = ip
	config.nodeNetworksMutex.Unlock()
}

func (config *Configuration) UpdateNodeNetworks(node *corev1.Node) error {
	newNetworks, err := parseNodeNetworks(node)
	if err != nil {
		return err
	}

	config.nodeNetworksMutex.Lock()
	config.NodeNetworks = newNetworks
	config.nodeNetworksMutex.Unlock()

	return config.setEncapIPs()
}

func (config *Configuration) GetEncapIPByNetwork(networkName string) (string, error) {
	config.nodeNetworksMutex.RLock()
	defer config.nodeNetworksMutex.RUnlock()

	if networkName == "" {
		return config.DefaultEncapIP, nil
	}

	if ip, ok := config.NodeNetworks[networkName]; ok {
		return ip, nil
	}

	return "", fmt.Errorf("network %s not found in node networks", networkName)
}

func (config *Configuration) setChecksum(encapChecksum bool) error {
	value := strconv.FormatBool(encapChecksum)
	return config.updateOpenVSwitchExternalIDs(
		"daemon-encap-checksum-update",
		map[string]*string{"ovn-encap-csum": new(value)},
	)
}

func (config *Configuration) updateOpenVSwitchExternalIDs(method string, updates map[string]*string) error {
	if config == nil || config.VswitchTables == nil {
		return errors.New("vswitch table provider is not configured")
	}

	row, err := config.openVSwitchRow()
	if err != nil {
		return err
	}
	return config.updateOpenVSwitchMap(method, row, row.ExternalIDs, &row.ExternalIDs, updates)
}

func (config *Configuration) updateOpenVSwitchMap(method string, row *vswitch.OpenvSwitch, current map[string]string, field any, updates map[string]*string) error {
	deleted := make(map[string]string, len(updates))
	inserted := make(map[string]string, len(updates))
	for key, value := range updates {
		old, exists := current[key]
		if exists && (value == nil || old != *value) {
			deleted[key] = old
		}
		if value != nil && (!exists || old != *value) {
			inserted[key] = *value
		}
	}

	mutations := make([]model.Mutation, 0, 2)
	if len(deleted) != 0 {
		mutations = append(mutations, model.Mutation{Field: field, Mutator: ovsdb.MutateOperationDelete, Value: deleted})
	}
	if len(inserted) != 0 {
		mutations = append(mutations, model.Mutation{Field: field, Mutator: ovsdb.MutateOperationInsert, Value: inserted})
	}
	if len(mutations) == 0 {
		return nil
	}
	return config.VswitchTables.Table(&vswitch.OpenvSwitch{}).Mutate(context.Background(), method, row, mutations...)
}

func (config *Configuration) getOvnMappings(name string) (map[string]string, error) {
	if config == nil || config.VswitchTables == nil {
		return nil, errors.New("vswitch table provider is not configured")
	}

	row, err := config.openVSwitchRow()
	if err != nil {
		return nil, fmt.Errorf("failed to get %s: %w", name, err)
	}
	return decodeOvnMappings(row.ExternalIDs[name]), nil
}

func (config *Configuration) getOpenVSwitchExternalID(key string) (string, error) {
	row, err := config.openVSwitchRow()
	if err != nil {
		return "", err
	}
	return row.ExternalIDs[key], nil
}

func (config *Configuration) getVswitchInterfaceExternalID(name, key string) (string, error) {
	if config == nil || config.VswitchTables == nil {
		return "", errors.New("vswitch table provider is not configured")
	}
	var rows []vswitch.Interface
	if err := config.VswitchTables.Table(&vswitch.Interface{}).Filter(context.Background(), func(row *vswitch.Interface) bool {
		return row.Name == name
	}, &rows); err != nil {
		return "", fmt.Errorf("find Interface %q: %w", name, err)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].ExternalIDs[key], nil
}

func (config *Configuration) updateVswitchBridgeHardwareAddress(name, address string) error {
	if config == nil || config.VswitchTables == nil {
		return errors.New("vswitch table provider is not configured")
	}
	var rows []vswitch.Bridge
	if err := config.VswitchTables.Table(&vswitch.Bridge{}).Filter(context.Background(), func(row *vswitch.Bridge) bool {
		return row.Name == name
	}, &rows); err != nil {
		return fmt.Errorf("find Bridge %q: %w", name, err)
	}
	if len(rows) == 0 {
		return fmt.Errorf("bridge %q not found", name)
	}
	old, exists := rows[0].OtherConfig["hwaddr"]
	if exists && old == address {
		return nil
	}
	mutations := []model.Mutation{}
	if exists {
		mutations = append(mutations, model.Mutation{Field: &rows[0].OtherConfig, Mutator: ovsdb.MutateOperationDelete, Value: map[string]string{"hwaddr": old}})
	}
	mutations = append(mutations, model.Mutation{Field: &rows[0].OtherConfig, Mutator: ovsdb.MutateOperationInsert, Value: map[string]string{"hwaddr": address}})
	return config.VswitchTables.Table(&vswitch.Bridge{}).Mutate(context.Background(), "daemon-bridge-hwaddr-update", &rows[0], mutations...)
}

func (config *Configuration) setOvnMappings(name string, mappings map[string]string) error {
	if config == nil || config.VswitchTables == nil {
		return errors.New("vswitch table provider is not configured")
	}

	value := encodeOvnMappings(mappings)
	var update *string
	if value != "" {
		update = new(value)
	}
	if err := config.updateOpenVSwitchExternalIDs("daemon-ovn-mapping-update", map[string]*string{name: update}); err != nil {
		return fmt.Errorf("failed to set %s: %w", name, err)
	}
	return nil
}

func (config *Configuration) addOvnMapping(name, key, value string, overwrite bool) error {
	mappings, err := config.getOvnMappings(name)
	if err != nil {
		return err
	}
	if mappings[key] == value || (mappings[key] != "" && !overwrite) {
		return nil
	}
	mappings[key] = value
	return config.setOvnMappings(name, mappings)
}

func (config *Configuration) removeOvnMapping(name, key string) error {
	mappings, err := config.getOvnMappings(name)
	if err != nil {
		return err
	}
	if _, ok := mappings[key]; !ok {
		return nil
	}
	delete(mappings, key)
	return config.setOvnMappings(name, mappings)
}

func (config *Configuration) openVSwitchRow() (*vswitch.OpenvSwitch, error) {
	if config == nil || config.VswitchTables == nil {
		return nil, errors.New("vswitch table provider is not configured")
	}
	var rows []vswitch.OpenvSwitch
	if err := config.VswitchTables.Table(&vswitch.OpenvSwitch{}).List(context.Background(), &rows); err != nil {
		return nil, fmt.Errorf("list Open_vSwitch: %w", err)
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("expected one Open_vSwitch row, found %d", len(rows))
	}
	return &rows[0], nil
}
