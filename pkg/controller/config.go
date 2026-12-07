package controller

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	cmclient "github.com/cert-manager/cert-manager/pkg/client/clientset/versioned"
	attachnetclientset "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned"
	"github.com/spf13/pflag"
	extClientSet "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/klog/v2"
	"kubevirt.io/client-go/kubecli"
	anpclientset "sigs.k8s.io/network-policy-api/pkg/client/clientset/versioned"

	"github.com/kubeovn/kube-ovn/pkg/aclsampling"
	clientset "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	defaultLeaderLeaseDuration = 30 * time.Second
	defaultLeaderRenewDeadline = 20 * time.Second
	defaultLeaderRetryPeriod   = 6 * time.Second
)

const (
	ControllerRuntimeModeDisabled     = "disabled"
	ControllerRuntimeModeManager      = "manager"
	ControllerRuntimeModeVlan         = "vlan"
	ControllerRuntimeModeIPPool       = "ippool"
	ControllerRuntimeModeSubnetShadow = "subnet-shadow"
	ControllerRuntimeModeSubnetStatus = "subnet-status"
	ControllerRuntimeModeSubnetWriter = "subnet-writer"
)

// LeaderElectionConfiguration contains the timing configuration for controller leader election.
type LeaderElectionConfiguration struct {
	LeaseDuration time.Duration
	RenewDeadline time.Duration
	RetryPeriod   time.Duration
}

func defaultLeaderElectionConfiguration() LeaderElectionConfiguration {
	return LeaderElectionConfiguration{
		LeaseDuration: defaultLeaderLeaseDuration,
		RenewDeadline: defaultLeaderRenewDeadline,
		RetryPeriod:   defaultLeaderRetryPeriod,
	}
}

func (config *LeaderElectionConfiguration) addFlags(flagSet *pflag.FlagSet) {
	flagSet.DurationVar(&config.LeaseDuration, "leader-elect-lease-duration", config.LeaseDuration, "The duration that non-leader candidates will wait after observing a leadership renewal before attempting to acquire leadership")
	flagSet.DurationVar(&config.RenewDeadline, "leader-elect-renew-deadline", config.RenewDeadline, "The duration that the acting leader will retry refreshing leadership before giving up")
	flagSet.DurationVar(&config.RetryPeriod, "leader-elect-retry-period", config.RetryPeriod, "The duration leader election clients should wait between attempts")
}

func (config LeaderElectionConfiguration) validate() error {
	if config.LeaseDuration <= 0 {
		return errors.New("--leader-elect-lease-duration must be greater than zero")
	}
	if config.RenewDeadline <= 0 {
		return errors.New("--leader-elect-renew-deadline must be greater than zero")
	}
	if config.RetryPeriod <= 0 {
		return errors.New("--leader-elect-retry-period must be greater than zero")
	}
	if config.LeaseDuration <= config.RenewDeadline {
		return errors.New("--leader-elect-lease-duration must be greater than --leader-elect-renew-deadline")
	}
	if config.RenewDeadline <= time.Duration(leaderelection.JitterFactor*float64(config.RetryPeriod)) {
		return fmt.Errorf("--leader-elect-renew-deadline must be greater than --leader-elect-retry-period multiplied by %.1f", leaderelection.JitterFactor)
	}
	return nil
}

// Configuration is the controller config
type Configuration struct {
	OvnNbAddr                     string
	OvnSbAddr                     string
	OvnICNbAddr                   string
	EnableDistributedSharedSubnet bool
	DistributedZone               string
	DistributedGatewayOwner       string
	LeaderElectionResourceName    string
	OvnTimeout                    int
	OvsDbConnectTimeout           int
	OvsDbConnectMaxRetry          int
	OvsDbInactivityTimeout        int
	CustCrdRetryMaxDelay          int
	CustCrdRetryMinDelay          int
	KubeConfigFile                string
	KubeRestConfig                *rest.Config

	KubeClient        kubernetes.Interface
	KubeOvnClient     clientset.Interface
	AnpClient         anpclientset.Interface
	AttachNetClient   attachnetclientset.Interface
	KubevirtClient    kubecli.KubevirtClient
	ExtClient         extClientSet.Interface
	CertManagerClient cmclient.Interface

	KubeFactoryClient    kubernetes.Interface
	KubeOvnFactoryClient clientset.Interface

	DefaultLogicalSwitch      string
	DefaultCIDR               string
	DefaultGateway            string
	DefaultExcludeIps         string
	DefaultGatewayCheck       bool
	DefaultLogicalGateway     bool
	DefaultU2OInterconnection bool

	ClusterRouter     string
	NodeSwitch        string
	NodeSwitchCIDR    string
	NodeSwitchGateway string

	ServiceClusterIPRange string

	ClusterTCPLoadBalancer         string
	ClusterUDPLoadBalancer         string
	ClusterSctpLoadBalancer        string
	ClusterTCPSessionLoadBalancer  string
	ClusterUDPSessionLoadBalancer  string
	ClusterSctpSessionLoadBalancer string

	PodName                      string
	PodNamespace                 string
	ControllerServiceAccountName string
	PodNicType                   string
	// ControllerRuntimeMode selects the experimental controller-runtime shell.
	ControllerRuntimeMode string
	LeaderElection        LeaderElectionConfiguration

	WorkerNum       int
	PprofPort       int32
	EnablePprof     bool
	SecureServing   bool
	NodePgProbeTime int

	NetworkType             string
	DefaultProviderName     string
	DefaultHostInterface    string
	DefaultExchangeLinkName bool
	DefaultVlanName         string
	DefaultVlanID           int
	LsDnatModDlDst          bool
	LsCtSkipDstLportIPs     bool

	// EnableOvnLB enables the OVN load balancer implementation. The flag that sets it keeps its
	// historical name (--enable-lb), which is a user-facing interface.
	EnableOvnLB       bool
	EnableNP          bool
	EnableEipSnat     bool
	EnableExternalVpc bool
	EnableEcmp        bool
	EnableKeepVMIP    bool
	// EnablePodLbSvc runs one Pod per LoadBalancer Service, which forwards the Service's EIP to its
	// backends with iptables. The flag that sets it keeps its historical name (--enable-lb-svc).
	EnablePodLbSvc bool
	// EnableGwNftableLbSvc runs LoadBalancer Services through gateway nftables.
	EnableGwNftableLbSvc bool
	// EnableGwNftableSvcClusterIP syncs Service ClusterIPs to gateway nftables.
	EnableGwNftableSvcClusterIP bool
	EnableOVNLBPreferLocal      bool
	EnableMetrics               bool
	EnableANP                   bool
	EnableDNSNameResolver       bool
	EnableOVNIPSec              bool
	CertManagerIPSecCert        bool
	CertManagerIssuerName       string
	EnableLiveMigrationOptimize bool

	ExternalGatewaySwitch   string
	ExternalGatewayConfigNS string
	ExternalGatewayNet      string
	ExternalGatewayVlanID   int

	GCInterval      int
	InspectInterval int

	BfdMinTx      int
	BfdMinRx      int
	BfdDetectMult int

	NodeLocalDNSIPs []string

	// used to set vpc-egress-gateway image
	Image string

	// used to set FRR image for egress-gateway BGP/EVPN
	FRRImage string

	// used to set log file permission
	LogPerm string

	// TLS configuration for secure serving
	TLSMinVersion   string
	TLSMaxVersion   string
	TLSCipherSuites []string

	// Non Primary CNI flag
	EnableNonPrimaryCNI bool

	// Enforcement level of network policies (standard, lax)
	NetworkPolicyEnforcement string
	ACLSampling              aclsampling.ControllerConfig

	// Skip conntrack for specific destination IP CIDRs
	SkipConntrackDstCidrs string
}

// ParseFlags parses cmd args then init kubeclient and conf.
func ParseFlags() (*Configuration, error) {
	leaderElectionConfig := defaultLeaderElectionConfiguration()
	leaderElectionConfig.addFlags(pflag.CommandLine)

	var (
		argOvnNbAddr               = pflag.String("ovn-nb-addr", "", "ovn-nb address")
		argOvnSbAddr               = pflag.String("ovn-sb-addr", "", "ovn-sb address")
		argOvnICNbAddr             = pflag.String("ovn-ic-nb-addr", "", "ovn-ic-nb address for distributed transit switches")
		argLeaderElectionResource  = pflag.String("leader-elect-resource-name", "kube-ovn-controller", "Kubernetes Lease name used for leader election")
		argDistributedSharedSubnet = pflag.Bool("distributed-shared-subnet", false, "Enable experimental shared-CIDR distributed subnet rendering")
		argDistributedZone         = pflag.String("distributed-zone", os.Getenv(util.EnvNodeName), "Availability-zone identity for distributed subnet rendering")
		argDistributedGatewayOwner = pflag.String("distributed-gateway-owner", "", "Zone that owns distributed VPC gateway ports")
		argOvnTimeout              = pflag.Int("ovn-timeout", 60, "The seconds to wait ovn command timeout")
		argOvsDbConTimeout         = pflag.Int("ovsdb-con-timeout", 3, "The seconds to wait ovsdb connect timeout")
		argOvsDbConnectMaxRetry    = pflag.Int("ovsdb-con-maxretry", 60, "The maximum number of retries for connecting to ovsdb")
		argOvsDbInactivityTimeout  = pflag.Int("ovsdb-inactivity-timeout", 10, "The seconds to wait ovsdb inactivity check timeout")
		argCustCrdRetryMinDelay    = pflag.Int("cust-crd-retry-min-delay", 1, "The min delay seconds between custom crd two retries")
		argCustCrdRetryMaxDelay    = pflag.Int("cust-crd-retry-max-delay", 20, "The max delay seconds between custom crd two retries")
		argKubeConfigFile          = pflag.String("kubeconfig", "", "Path to kubeconfig file with authorization and master location information. If not set use the inCluster token.")

		argDefaultLogicalSwitch  = pflag.String("default-ls", util.DefaultSubnet, "The default logical switch name")
		argDefaultCIDR           = pflag.String("default-cidr", "10.16.0.0/16", "Default CIDR for namespace with no logical switch annotation")
		argDefaultGateway        = pflag.String("default-gateway", "", "Default gateway for default-cidr. When empty, the first IP in default-cidr is used")
		argDefaultGatewayCheck   = pflag.Bool("default-gateway-check", true, "Check switch for the default subnet's gateway")
		argDefaultLogicalGateway = pflag.Bool("default-logical-gateway", false, "Create a logical gateway for the default subnet instead of using underlay gateway. Take effect only when the default subnet is in underlay mode.")
		argDefaultExcludeIps     = pflag.String("default-exclude-ips", "", "Exclude IPs in the default switch. When empty, the default gateway address is excluded")

		argDefaultU2OInterconnection = pflag.Bool("default-u2o-interconnection", false, "usage for underlay to overlay interconnection")

		argClusterRouter     = pflag.String("cluster-router", util.DefaultVpc, "The router name for cluster router")
		argNodeSwitch        = pflag.String("node-switch", "join", "The name of node gateway switch which help node to access pod network")
		argNodeSwitchCIDR    = pflag.String("node-switch-cidr", "100.64.0.0/16", "The cidr for node switch")
		argNodeSwitchGateway = pflag.String("node-switch-gateway", "", "The gateway for node switch. When empty, the first IP in node-switch-cidr is used")

		argServiceClusterIPRange = pflag.String("service-cluster-ip-range", "10.96.0.0/12", "The kubernetes service cluster ip range")

		argClusterTCPLoadBalancer         = pflag.String("cluster-tcp-loadbalancer", "cluster-tcp-loadbalancer", "The name for cluster tcp loadbalancer")
		argClusterUDPLoadBalancer         = pflag.String("cluster-udp-loadbalancer", "cluster-udp-loadbalancer", "The name for cluster udp loadbalancer")
		argClusterSctpLoadBalancer        = pflag.String("cluster-sctp-loadbalancer", "cluster-sctp-loadbalancer", "The name for cluster sctp loadbalancer")
		argClusterTCPSessionLoadBalancer  = pflag.String("cluster-tcp-session-loadbalancer", "cluster-tcp-session-loadbalancer", "The name for cluster tcp session loadbalancer")
		argClusterUDPSessionLoadBalancer  = pflag.String("cluster-udp-session-loadbalancer", "cluster-udp-session-loadbalancer", "The name for cluster udp session loadbalancer")
		argClusterSctpSessionLoadBalancer = pflag.String("cluster-sctp-session-loadbalancer", "cluster-sctp-session-loadbalancer", "The name for cluster sctp session loadbalancer")

		argWorkerNum             = pflag.Int("worker-num", 3, "The parallelism of each worker")
		argControllerRuntimeMode = pflag.String("controller-runtime-mode", ControllerRuntimeModeDisabled, "Controller-runtime migration mode: disabled, manager, vlan, ippool, subnet-shadow, or subnet-status")
		argEnablePprof           = pflag.Bool("enable-pprof", false, "Enable pprof")
		argPprofPort             = pflag.Int32("pprof-port", 10660, "The port to get profiling data")
		argSecureServing         = pflag.Bool("secure-serving", false, "Enable secure serving")
		argNodePgProbeTime       = pflag.Int("nodepg-probe-time", 1, "The probe interval for node port-group, the unit is minute")

		argNetworkType                 = pflag.String("network-type", util.NetworkTypeGeneve, "The ovn network type")
		argDefaultProviderName         = pflag.String("default-provider-name", "provider", "The vlan or vxlan type default provider interface name")
		argDefaultInterfaceName        = pflag.String("default-interface-name", "", "The default host interface name in the vlan/vxlan type")
		argDefaultExchangeLinkName     = pflag.Bool("default-exchange-link-name", false, "exchange link names of OVS bridge and the provider nic in the default provider-network")
		argDefaultVlanName             = pflag.String("default-vlan-name", "ovn-vlan", "The default vlan name")
		argDefaultVlanID               = pflag.Int("default-vlan-id", 1, "The default vlan id")
		argLsDnatModDlDst              = pflag.Bool("ls-dnat-mod-dl-dst", true, "Set ethernet destination address for DNAT on logical switch")
		argLsCtSkipDstLportIPs         = pflag.Bool("ls-ct-skip-dst-lport-ips", false, "Skip conntrack for direct traffic between lports")
		argPodNicType                  = pflag.String("pod-nic-type", "veth-pair", "The default pod network nic implementation type")
		argEnableOvnLB                 = pflag.Bool("enable-lb", true, "Enable the OVN load balancer")
		argEnableNP                    = pflag.Bool("enable-np", true, "Enable network policy support")
		argNPEnforcement               = pflag.String("np-enforcement", "standard", "Network policy enforcement mode: standard or lax")
		argEnableACLSampling           = pflag.Bool("enable-acl-sampling", false, "Enable experimental ACL sampling for NetworkPolicy events")
		argACLSamplingSetID            = pflag.Uint32("acl-sampling-set-id", aclsampling.DefaultSetID, "Observation domain ID used by ACL sample collectors")
		argACLSamplingAppIDNew         = pflag.Uint32("acl-sampling-app-id-new", aclsampling.DefaultAppIDNew, "Observation point ID for new ACL sessions")
		argACLSamplingAppIDEstablished = pflag.Uint32("acl-sampling-app-id-established", aclsampling.DefaultAppIDEstablished, "Observation point ID for established ACL sessions")
		argACLSamplingCollectorIDAllow = pflag.Uint32("acl-sampling-collector-id-allow", aclsampling.DefaultCollectorIDAllow, "Collector ID for allowed ACL decisions")
		argACLSamplingCollectorIDDeny  = pflag.Uint32("acl-sampling-collector-id-default-deny", aclsampling.DefaultCollectorIDDefaultDeny, "Collector ID for default-deny ACL decisions")
		argACLSamplingAllowProbability = pflag.Float64("acl-sampling-allow-probability-percent", aclsampling.DefaultAllowProbabilityPercent, "Sampling probability percentage for allowed ACL decisions")
		argACLSamplingDenyProbability  = pflag.Float64("acl-sampling-default-deny-probability-percent", aclsampling.DefaultDefaultDenyProbabilityPercent, "Sampling probability percentage for default-deny ACL decisions")
		argEnableEipSnat               = pflag.Bool("enable-eip-snat", true, "Enable EIP and SNAT")
		argEnableExternalVpc           = pflag.Bool("enable-external-vpc", false, "Enable external vpc support")
		argEnableEcmp                  = pflag.Bool("enable-ecmp", false, "Enable ecmp route for centralized subnet")
		argKeepVMIP                    = pflag.Bool("keep-vm-ip", true, "Whether to keep ip for kubevirt pod when pod is rebuild")
		argEnablePodLbSvc              = pflag.Bool("enable-lb-svc", false, "Enable Pod-based LoadBalancer Service mode: one dedicated Pod per LB Service, DNATing the external address to the Service ClusterIP (needs a ClusterIP data plane behind it: --enable-lb or --enable-gw-nftable-svc-cluster-ip). Mutually exclusive with --enable-gw-nftable-lb-svc")
		argEnableGwNftableLbSvc        = pflag.Bool("enable-gw-nftable-lb-svc", false, "Whether to support loadbalancer service backed by vpc nat gateway nftable share DNAT")
		argEnableGwNftableSvcClusterIP = pflag.Bool("enable-gw-nftable-svc-cluster-ip", false, "Whether to sync Service ClusterIPs to vpc nat gateway nftables")
		argEnableOVNLBPreferLocal      = pflag.Bool("enable-ovn-lb-prefer-local", false, "Whether to support ovn loadbalancer prefer local")
		argEnableMetrics               = pflag.Bool("enable-metrics", true, "Whether to support metrics query")
		argEnableANP                   = pflag.Bool("enable-anp", false, "Enable support for admin network policy and baseline admin network policy")
		argEnableDNSNameResolver       = pflag.Bool("enable-dns-name-resolver", false, "Enable support for DNS name resolver")
		argEnableOVNIPSec              = pflag.Bool("enable-ovn-ipsec", false, "Whether to enable ovn ipsec")
		argCertManagerIPSecCert        = pflag.Bool("cert-manager-ipsec-cert", false, "Whether to use cert-manager for signing IPSec certificates")
		argCertManagerIssuerName       = pflag.String("cert-manager-issuer-name", "kube-ovn", "cert-manager ClusterIssuer for authorized IPsec requests")
		argEnableLiveMigrationOptimize = pflag.Bool("enable-live-migration-optimize", true, "Whether to enable kubevirt live migration optimize")

		argExternalGatewayConfigNS = pflag.String("external-gateway-config-ns", "kube-system", "The namespace of configmap external-gateway-config")
		argExternalGatewaySwitch   = pflag.String("external-gateway-switch", "external", "The name of the external gateway switch, which is an OVS bridge that provides external network access")
		argExternalGatewayNet      = pflag.String("external-gateway-net", "external", "The name of the external network mapped to an OVS bridge")
		argExternalGatewayVlanID   = pflag.Int("external-gateway-vlanid", 0, "The VLAN ID of port ln-ovn-external")
		argNodeLocalDNSIP          = pflag.String("node-local-dns-ip", "", "Comma-separated string of nodelocal DNS ip addresses")

		argGCInterval      = pflag.Int("gc-interval", 360, "The interval in seconds between GC processes. If set to 0, GC will be disabled")
		argInspectInterval = pflag.Int("inspect-interval", 20, "The interval in seconds between inspect processes")

		argBfdMinTx      = pflag.Int("bfd-min-tx", 100, "This is the minimum interval, in milliseconds, ovn would like to use when transmitting BFD Control packets")
		argBfdMinRx      = pflag.Int("bfd-min-rx", 100, "This is the minimum interval, in milliseconds, between received BFD Control packets")
		argBfdDetectMult = pflag.Int("detect-mult", 3, "The negotiated transmit interval, multiplied by this value, provides the Detection Time for the receiving system in Asynchronous mode.")

		argImage = pflag.String("image", "", "The image for vpc-egress-gateway")

		argFRRImage = pflag.String("frr-image", "quay.io/frrouting/frr:10.5.1", "The FRR image for vpc-egress-gateway BGP/EVPN")

		argLogPerm = pflag.String("log-perm", "640", "The permission for the log file")

		argTLSMinVersion   = pflag.String("tls-min-version", "", "The minimum TLS version to use for secure serving. Supported values: TLS10, TLS11, TLS12, TLS13. If not set, the default is used based on the Go version.")
		argTLSMaxVersion   = pflag.String("tls-max-version", "", "The maximum TLS version to use for secure serving. Supported values: TLS10, TLS11, TLS12, TLS13. If not set, the default is used based on the Go version.")
		argTLSCipherSuites = pflag.StringSlice("tls-cipher-suites", nil, "Comma-separated list of TLS cipher suite names to use for secure serving (e.g., 'TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384'). Names must match Go's crypto/tls package. See Go documentation for available suites. If not set, defaults are used. Users are responsible for selecting secure cipher suites.")

		argNonPrimaryCNI = pflag.Bool("non-primary-cni-mode", false, "Use Kube-OVN in non primary cni mode. When true, Kube-OVN will only manage the network for network attachment definitions")

		argSkipConntrackDstCidrs = pflag.String("skip-conntrack-dst-cidrs", "", "Comma-separated list of destination IP CIDRs that should skip conntrack processing")
	)

	klogFlags := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(klogFlags)

	// sync the glog and klog flags.
	pflag.CommandLine.VisitAll(func(f1 *pflag.Flag) {
		f2 := klogFlags.Lookup(f1.Name)
		if f2 != nil {
			value := f1.Value.String()
			if err := f2.Value.Set(value); err != nil {
				util.LogFatalAndExit(err, "failed to set pflag")
			}
		}
	})

	pflag.CommandLine.AddGoFlagSet(klogFlags)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()

	config := &Configuration{
		OvnNbAddr:                      *argOvnNbAddr,
		OvnSbAddr:                      *argOvnSbAddr,
		OvnICNbAddr:                    *argOvnICNbAddr,
		EnableDistributedSharedSubnet:  *argDistributedSharedSubnet,
		DistributedZone:                *argDistributedZone,
		DistributedGatewayOwner:        *argDistributedGatewayOwner,
		LeaderElectionResourceName:     *argLeaderElectionResource,
		OvnTimeout:                     *argOvnTimeout,
		OvsDbConnectTimeout:            *argOvsDbConTimeout,
		OvsDbConnectMaxRetry:           *argOvsDbConnectMaxRetry,
		OvsDbInactivityTimeout:         *argOvsDbInactivityTimeout,
		CustCrdRetryMinDelay:           *argCustCrdRetryMinDelay,
		CustCrdRetryMaxDelay:           *argCustCrdRetryMaxDelay,
		KubeConfigFile:                 *argKubeConfigFile,
		DefaultLogicalSwitch:           *argDefaultLogicalSwitch,
		DefaultCIDR:                    *argDefaultCIDR,
		DefaultGateway:                 *argDefaultGateway,
		DefaultGatewayCheck:            *argDefaultGatewayCheck,
		DefaultLogicalGateway:          *argDefaultLogicalGateway,
		DefaultU2OInterconnection:      *argDefaultU2OInterconnection,
		DefaultExcludeIps:              *argDefaultExcludeIps,
		ClusterRouter:                  *argClusterRouter,
		NodeSwitch:                     *argNodeSwitch,
		NodeSwitchCIDR:                 *argNodeSwitchCIDR,
		NodeSwitchGateway:              *argNodeSwitchGateway,
		ServiceClusterIPRange:          *argServiceClusterIPRange,
		ClusterTCPLoadBalancer:         *argClusterTCPLoadBalancer,
		ClusterUDPLoadBalancer:         *argClusterUDPLoadBalancer,
		ClusterSctpLoadBalancer:        *argClusterSctpLoadBalancer,
		ClusterTCPSessionLoadBalancer:  *argClusterTCPSessionLoadBalancer,
		ClusterUDPSessionLoadBalancer:  *argClusterUDPSessionLoadBalancer,
		ClusterSctpSessionLoadBalancer: *argClusterSctpSessionLoadBalancer,
		WorkerNum:                      *argWorkerNum,
		EnablePprof:                    *argEnablePprof,
		PprofPort:                      *argPprofPort,
		SecureServing:                  *argSecureServing,
		NetworkType:                    *argNetworkType,
		DefaultVlanID:                  *argDefaultVlanID,
		LsDnatModDlDst:                 *argLsDnatModDlDst,
		LsCtSkipDstLportIPs:            *argLsCtSkipDstLportIPs,
		DefaultProviderName:            *argDefaultProviderName,
		DefaultHostInterface:           *argDefaultInterfaceName,
		DefaultExchangeLinkName:        *argDefaultExchangeLinkName,
		DefaultVlanName:                *argDefaultVlanName,
		PodName:                        os.Getenv(util.EnvPodName),
		PodNamespace:                   os.Getenv(util.EnvPodNamespace),
		ControllerServiceAccountName:   controllerServiceAccountName(),
		PodNicType:                     *argPodNicType,
		ControllerRuntimeMode:          *argControllerRuntimeMode,
		LeaderElection:                 leaderElectionConfig,
		EnableOvnLB:                    *argEnableOvnLB,
		EnableNP:                       *argEnableNP,
		ACLSampling: aclsampling.ControllerConfig{
			Enabled:                       *argEnableACLSampling,
			SetID:                         *argACLSamplingSetID,
			AppIDNew:                      *argACLSamplingAppIDNew,
			AppIDEstablished:              *argACLSamplingAppIDEstablished,
			CollectorIDAllow:              *argACLSamplingCollectorIDAllow,
			CollectorIDDefaultDeny:        *argACLSamplingCollectorIDDeny,
			AllowProbabilityPercent:       *argACLSamplingAllowProbability,
			DefaultDenyProbabilityPercent: *argACLSamplingDenyProbability,
		},
		EnableEipSnat:               *argEnableEipSnat,
		EnableExternalVpc:           *argEnableExternalVpc,
		ExternalGatewayConfigNS:     *argExternalGatewayConfigNS,
		ExternalGatewaySwitch:       *argExternalGatewaySwitch,
		ExternalGatewayNet:          *argExternalGatewayNet,
		ExternalGatewayVlanID:       *argExternalGatewayVlanID,
		EnableEcmp:                  *argEnableEcmp,
		EnableKeepVMIP:              *argKeepVMIP,
		NodePgProbeTime:             *argNodePgProbeTime,
		GCInterval:                  *argGCInterval,
		InspectInterval:             *argInspectInterval,
		EnablePodLbSvc:              *argEnablePodLbSvc,
		EnableGwNftableLbSvc:        *argEnableGwNftableLbSvc,
		EnableGwNftableSvcClusterIP: *argEnableGwNftableSvcClusterIP,
		EnableOVNLBPreferLocal:      *argEnableOVNLBPreferLocal,
		EnableMetrics:               *argEnableMetrics,
		EnableOVNIPSec:              *argEnableOVNIPSec,
		CertManagerIPSecCert:        *argCertManagerIPSecCert,
		CertManagerIssuerName:       *argCertManagerIssuerName,
		EnableLiveMigrationOptimize: *argEnableLiveMigrationOptimize,
		BfdMinTx:                    *argBfdMinTx,
		BfdMinRx:                    *argBfdMinRx,
		BfdDetectMult:               *argBfdDetectMult,
		EnableANP:                   *argEnableANP,
		EnableDNSNameResolver:       *argEnableDNSNameResolver,
		Image:                       *argImage,
		FRRImage:                    *argFRRImage,
		LogPerm:                     *argLogPerm,
		TLSMinVersion:               *argTLSMinVersion,
		TLSMaxVersion:               *argTLSMaxVersion,
		TLSCipherSuites:             *argTLSCipherSuites,
		EnableNonPrimaryCNI:         *argNonPrimaryCNI,
		NetworkPolicyEnforcement:    *argNPEnforcement,
		SkipConntrackDstCidrs:       *argSkipConntrackDstCidrs,
	}
	if err := validateControllerRuntimeMode(config.ControllerRuntimeMode); err != nil {
		return nil, err
	}
	if err := config.LeaderElection.validate(); err != nil {
		return nil, err
	}
	if config.EnableDistributedSharedSubnet {
		if controllerRuntimeSubnetWriterEnabled(config) {
			return nil, errors.New("distributed shared subnets require the legacy per-zone Subnet workers")
		}
		if config.DistributedZone == "" {
			return nil, errors.New("--distributed-zone is required with --distributed-shared-subnet")
		}
		if config.DistributedZone != os.Getenv(util.EnvNodeName) {
			return nil, errors.New("--distributed-zone must equal NODE_NAME in the experimental per-node mode")
		}
		if config.OvnNbAddr == "" || config.OvnSbAddr == "" {
			return nil, errors.New("explicit local OVN NB/SB endpoints are required in distributed mode")
		}
		if config.DistributedGatewayOwner == "" {
			return nil, errors.New("--distributed-gateway-owner is required with --distributed-shared-subnet")
		}
		if config.OvnICNbAddr == "" {
			return nil, errors.New("--ovn-ic-nb-addr is required with --distributed-shared-subnet")
		}
		if *argLeaderElectionResource == "kube-ovn-controller" {
			config.LeaderElectionResourceName += "-" + config.DistributedZone
		}
	}
	if config.OvsDbInactivityTimeout > 0 && config.OvsDbConnectTimeout >= config.OvsDbInactivityTimeout {
		return nil, errors.New("OVS DB inactivity timeout value should be greater than reconnect timeout value")
	}

	if config.NetworkType == util.NetworkTypeVlan && config.DefaultHostInterface == "" {
		return nil, errors.New("no host nic for vlan")
	}

	if err := config.validateServiceFeatureGates(); err != nil {
		return nil, err
	}
	if err := config.ACLSampling.Validate(); err != nil {
		return nil, fmt.Errorf("invalid ACL sampling configuration: %w", err)
	}

	if config.DefaultGateway == "" {
		gw, err := util.GetGwByCidr(config.DefaultCIDR)
		if err != nil {
			klog.Error(err)
			return nil, err
		}
		config.DefaultGateway = gw
	}

	if config.DefaultExcludeIps == "" {
		config.DefaultExcludeIps = config.DefaultGateway
	}

	if config.NodeSwitchGateway == "" {
		gw, err := util.GetGwByCidr(config.NodeSwitchCIDR)
		if err != nil {
			klog.Error(err)
			return nil, err
		}
		config.NodeSwitchGateway = gw
	}

	if err := config.initKubeClient(); err != nil {
		klog.Error(err)
		return nil, err
	}

	if err := config.initKubeFactoryClient(); err != nil {
		klog.Error(err)
		return nil, err
	}

	if err := util.CheckSystemCIDR([]string{config.NodeSwitchCIDR, config.DefaultCIDR, config.ServiceClusterIPRange}); err != nil {
		klog.Error(err)
		return nil, fmt.Errorf("check system cidr failed, %w", err)
	}

	for ip := range strings.SplitSeq(*argNodeLocalDNSIP, ",") {
		if err := util.CheckNodeDNSIP(ip); err != nil {
			klog.Error(err)
			return nil, err
		}
		config.NodeLocalDNSIPs = append(config.NodeLocalDNSIPs, ip)
	}

	klog.Infof("config is %+v", config)
	return config, nil
}

func validateControllerRuntimeMode(mode string) error {
	switch mode {
	case ControllerRuntimeModeDisabled, ControllerRuntimeModeManager, ControllerRuntimeModeVlan, ControllerRuntimeModeIPPool, ControllerRuntimeModeSubnetShadow, ControllerRuntimeModeSubnetStatus, ControllerRuntimeModeSubnetWriter:
		return nil
	default:
		return fmt.Errorf("--controller-runtime-mode must be %q, %q, %q, %q, %q, %q, or %q, got %q", ControllerRuntimeModeDisabled, ControllerRuntimeModeManager, ControllerRuntimeModeVlan, ControllerRuntimeModeIPPool, ControllerRuntimeModeSubnetShadow, ControllerRuntimeModeSubnetStatus, ControllerRuntimeModeSubnetWriter, mode)
	}
}

func controllerRuntimeVlanEnabled(config *Configuration) bool {
	return config != nil && (config.ControllerRuntimeMode == ControllerRuntimeModeVlan || controllerRuntimeIPPoolEnabled(config))
}

func controllerRuntimeIPPoolEnabled(config *Configuration) bool {
	return config != nil && config.ControllerRuntimeMode == ControllerRuntimeModeIPPool
}

func controllerRuntimeSubnetShadowEnabled(config *Configuration) bool {
	return config != nil && config.ControllerRuntimeMode == ControllerRuntimeModeSubnetShadow
}

func controllerRuntimeSubnetStatusEnabled(config *Configuration) bool {
	return config != nil && config.ControllerRuntimeMode == ControllerRuntimeModeSubnetStatus
}

func controllerRuntimeSubnetWriterEnabled(config *Configuration) bool {
	return config != nil && config.ControllerRuntimeMode == ControllerRuntimeModeSubnetWriter
}

// validateServiceFeatureGates rejects direct conflicts between the Service data plane
// implementations:
//
//	--enable-lb-svc ⊥ --enable-gw-nftable-lb-svc (both own the ingress IP of a LoadBalancer
//	                                            Service: per-Service LB Pod vs gateway DNAT)
//	--enable-lb     ⊥ --enable-gw-nftable-svc-cluster-ip (both own the ClusterIP data plane)
//
// Everything else combines; lb-svc pairs with either ClusterIP implementation: its Pod DNATs
// the external address to the Service ClusterIP, which --enable-lb (OVN load balancers) or
// --enable-gw-nftable-svc-cluster-ip (gateway share DNAT) then serves.
func (config *Configuration) validateServiceFeatureGates() error {
	if config.EnablePodLbSvc && !config.EnableOvnLB && !config.EnableGwNftableSvcClusterIP {
		klog.Warning("--enable-lb-svc DNATs the external address to the Service ClusterIP, but both ClusterIP data planes are off (unless kube-proxy still serves them, nothing resolves the ClusterIP)")
	}
	if config.EnablePodLbSvc && config.EnableGwNftableLbSvc {
		return errors.New("--enable-lb-svc and --enable-gw-nftable-lb-svc are mutually exclusive")
	}
	if config.EnableGwNftableSvcClusterIP && config.EnableOvnLB {
		return errors.New("--enable-gw-nftable-svc-cluster-ip and --enable-lb are mutually exclusive")
	}
	return nil
}

func (config *Configuration) initKubeClient() error {
	var cfg *rest.Config
	var err error
	if config.KubeConfigFile == "" {
		klog.Infof("no --kubeconfig, use in-cluster kubernetes config")
		cfg, err = rest.InClusterConfig()
	} else {
		cfg, err = clientcmd.BuildConfigFromFlags("", config.KubeConfigFile)
	}
	if err != nil {
		klog.Errorf("failed to build kubeconfig %v", err)
		return err
	}

	// try to connect to apiserver's tcp port
	if err = util.DialAPIServer(cfg.Host, 3*time.Second, 10); err != nil {
		klog.Errorf("failed to dial apiserver: %v", err)
		return err
	}

	cfg.QPS = 1000
	cfg.Burst = 2000
	// use cmd arg to modify timeout later
	cfg.Timeout = 30 * time.Second
	if config.EnableOVNIPSec && config.CertManagerIPSecCert {
		if config.CertManagerClient, err = cmclient.NewForConfig(cfg); err != nil {
			return err
		}
	}

	AttachNetClient, err := attachnetclientset.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init attach network client failed %v", err)
		return err
	}
	config.AttachNetClient = AttachNetClient

	// get the kubevirt client, using which kubevirt resources can be managed.
	virtClient, err := kubecli.GetKubevirtClientFromRESTConfig(cfg)
	if err != nil {
		klog.Errorf("init kubevirt client failed %v", err)
		return err
	}
	config.KubevirtClient = virtClient

	AnpClient, err := anpclientset.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init admin network policy client failed %v", err)
		return err
	}
	config.AnpClient = AnpClient

	kubeOvnClient, err := clientset.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init kubeovn client failed %v", err)
		return err
	}
	config.KubeOvnClient = kubeOvnClient

	ExtClient, err := extClientSet.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init extension client failed %v", err)
		return err
	}
	config.ExtClient = ExtClient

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

func (config *Configuration) initKubeFactoryClient() error {
	var cfg *rest.Config
	var err error
	if config.KubeConfigFile == "" {
		klog.Infof("no --kubeconfig, use in-cluster kubernetes config")
		cfg, err = rest.InClusterConfig()
	} else {
		cfg, err = clientcmd.BuildConfigFromFlags("", config.KubeConfigFile)
	}
	if err != nil {
		klog.Errorf("failed to build kubeconfig %v", err)
		return err
	}
	cfg.QPS = 1000
	cfg.Burst = 2000

	config.KubeRestConfig = cfg

	kubeOvnClient, err := clientset.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init kubeovn client failed %v", err)
		return err
	}
	config.KubeOvnFactoryClient = kubeOvnClient

	cfg.ContentType = util.ContentTypeProtobuf
	cfg.AcceptContentTypes = util.AcceptContentTypes
	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("init kubernetes client failed %v", err)
		return err
	}
	config.KubeFactoryClient = kubeClient
	return nil
}
