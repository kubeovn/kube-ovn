package util

import (
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubevirtv1 "kubevirt.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

const (
	CniTypeName = "kube-ovn"

	DeprecatedFinalizerName    = "kube-ovn-controller"
	KubeOVNControllerFinalizer = "kubeovn.io/kube-ovn-controller"
	// NftableLbSvcRecordFinalizer protects a Service's nftable LB accounting record from being
	// deleted while the Service still programs the identity: the terminating record stays listable
	// so the data plane can still be reclaimed later.
	NftableLbSvcRecordFinalizer = "kubeovn.io/nftable-lb-svc-record"

	AllocatedAnnotation          = "ovn.kubernetes.io/allocated"
	ServiceCIDRHashAnnotation    = "ovn.kubernetes.io/service-cidr-hash"
	RoutedAnnotation             = "ovn.kubernetes.io/routed"
	RoutesAnnotation             = "ovn.kubernetes.io/routes"
	MacAddressAnnotation         = "ovn.kubernetes.io/mac_address"
	IPAddressAnnotation          = "ovn.kubernetes.io/ip_address"
	IPFamilyAnnotation           = "ovn.kubernetes.io/ip_family"
	CidrAnnotation               = "ovn.kubernetes.io/cidr"
	GatewayAnnotation            = "ovn.kubernetes.io/gateway"
	IPPoolAnnotation             = "ovn.kubernetes.io/ip_pool"
	BgpAnnotation                = "ovn.kubernetes.io/bgp"
	SnatAnnotation               = "ovn.kubernetes.io/snat"
	EipAnnotation                = "ovn.kubernetes.io/eip"
	FipFinalizer                 = "ovn.kubernetes.io/fip"
	VipAnnotation                = "ovn.kubernetes.io/vip" // removed in v1.17, ignored: pod static ip via vip is no longer supported
	AAPsAnnotation               = "ovn.kubernetes.io/aaps"
	ChassisAnnotation            = "ovn.kubernetes.io/chassis"
	VMAnnotation                 = "ovn.kubernetes.io/virtualmachine"
	ActivationStrategyAnnotation = "ovn.kubernetes.io/activation_strategy"

	// VpcNatGatewayAnnotation names a vpc-nat-gw: the gateway a Pod/StatefulSet/Deployment
	// implements, and the gateway that serves a Service handled by the nftable LB service
	// feature (a LoadBalancer Service also carries the eip annotation its ingress IP comes
	// from). A Service without it is not handled.
	VpcNatGatewayAnnotation     = "ovn.kubernetes.io/vpc_nat_gw"
	VpcNatGatewayInitAnnotation = "ovn.kubernetes.io/vpc_nat_gw_init"
	// VpcNatGatewayInitInstanceAnnotation records the container instance the init command
	// completed on, so a replacement instance initializes again.
	VpcNatGatewayInitInstanceAnnotation = "ovn.kubernetes.io/vpc_nat_gw_init_instance"
	// VpcNatGatewayActiveAnnotation records the role of a replica of an ActiveBackup NAT gateway:
	// "true" once it holds the EIPs as the active replica, "false" once its EIPs are removed.
	VpcNatGatewayActiveAnnotation = "ovn.kubernetes.io/vpc_nat_gw_active"
	// Deprecated: container restarts are detected from Pod status.
	VpcNatGatewayContainerRestartAnnotation = "ovn.kubernetes.io/vpc_nat_gw_container_restarted"
	VpcNatGatewayActivatedAnnotation        = "ovn.kubernetes.io/vpc_nat_gw_activated"
	VpcEipsAnnotation                       = "ovn.kubernetes.io/vpc_eips"
	VpcFloatingIPMd5Annotation              = "ovn.kubernetes.io/vpc_floating_ips"
	VpcDnatMd5Annotation                    = "ovn.kubernetes.io/vpc_dnat_md5"
	VpcSnatMd5Annotation                    = "ovn.kubernetes.io/vpc_snat_md5"
	VpcCIDRsAnnotation                      = "ovn.kubernetes.io/vpc_cidrs"
	VpcCIDRsAnnotationTemplate              = "%s.kubernetes.io/vpc_cidrs"
	VpcLbAnnotation                         = "ovn.kubernetes.io/vpc_lb"
	VpcExternalLabel                        = "ovn.kubernetes.io/vpc_external"
	VpcEipAnnotation                        = "ovn.kubernetes.io/vpc_eip"
	VpcDnatEPortLabel                       = "ovn.kubernetes.io/vpc_dnat_eport"
	VpcNatAnnotation                        = "ovn.kubernetes.io/vpc_nat"
	OvnEipTypeLabel                         = "ovn.kubernetes.io/ovn_eip_type"
	EipV4IpLabel                            = "ovn.kubernetes.io/eip_v4_ip"
	EipUIDLabel                             = "ovn.kubernetes.io/eip_uid"
	EipV6IpLabel                            = "ovn.kubernetes.io/eip_v6_ip"

	RouterLBRuleVipsAnnotation = "ovn.kubernetes.io/router_lb_vip"
	SwitchLBRuleVipsAnnotation = "ovn.kubernetes.io/switch_lb_vip"
	SwitchLBRuleVip            = "switch_lb_vip"
	SwitchLBRuleSubnet         = "switch_lb_subnet"
	VipAttachSubnetsAnnotation = "ovn.kubernetes.io/vip-last-attach-subnets"

	LogicalRouterAnnotation = "ovn.kubernetes.io/logical_router"
	VpcAnnotation           = "ovn.kubernetes.io/vpc"

	Layer2ForwardAnnotationTemplate = "%s.kubernetes.io/layer2_forward"
	PortSecurityAnnotationTemplate  = "%s.kubernetes.io/port_security"
	PortVipAnnotationTemplate       = "%s.kubernetes.io/port_vips"
	PortSecurityAnnotation          = "ovn.kubernetes.io/port_security"
	NorthGatewayAnnotation          = "ovn.kubernetes.io/north_gateway"

	AllocatedAnnotationSuffix   = ".kubernetes.io/allocated"
	AllocatedAnnotationTemplate = "%s.kubernetes.io/allocated"
	RoutedAnnotationTemplate    = "%s.kubernetes.io/routed"
	// RoutedSubnetAnnotationTemplate marks that the pod's subnet uses routed
	// mode (/32 or /128 addresses with on-link gateway routes). Distinct from
	// RoutedAnnotationTemplate, which means OVN routes are ready for the pod.
	RoutedSubnetAnnotationTemplate  = "%s.kubernetes.io/routed_subnet"
	RoutesAnnotationTemplate        = "%s.kubernetes.io/routes"
	MacAddressAnnotationTemplate    = "%s.kubernetes.io/mac_address"
	IPAddressAnnotationTemplate     = "%s.kubernetes.io/ip_address"
	IPFamilyAnnotationTemplate      = "%s.kubernetes.io/ip_family"
	CidrAnnotationTemplate          = "%s.kubernetes.io/cidr"
	GatewayAnnotationTemplate       = "%s.kubernetes.io/gateway"
	IPPoolAnnotationTemplate        = "%s.kubernetes.io/ip_pool"
	LogicalSwitchAnnotationTemplate = "%s.kubernetes.io/logical_switch"
	LogicalRouterAnnotationTemplate = "%s.kubernetes.io/logical_router"
	VlanIDAnnotationTemplate        = "%s.kubernetes.io/vlan_id"
	IngressRateAnnotationTemplate   = "%s.kubernetes.io/ingress_rate"
	EgressRateAnnotationTemplate    = "%s.kubernetes.io/egress_rate"
	IngressBurstAnnotationTemplate  = "%s.kubernetes.io/ingress_burst"
	EgressBurstAnnotationTemplate   = "%s.kubernetes.io/egress_burst"
	SecurityGroupAnnotationTemplate = "%s.kubernetes.io/security_groups"
	DefaultRouteAnnotationTemplate  = "%s.kubernetes.io/default_route"
	VfRepresentorNameTemplate       = "%s.kubernetes.io/vf_representor"
	VfNameTemplate                  = "%s.kubernetes.io/vf"
	ActivationStrategyTemplate      = "%s.kubernetes.io/activation_strategy"
	DHCPv4OptionsAnnotationTemplate = "%s.kubernetes.io/dhcp-v4-options"
	DHCPv6OptionsAnnotationTemplate = "%s.kubernetes.io/dhcp-v6-options"

	ProviderNetworkTemplate           = "%s.kubernetes.io/provider_network"
	ProviderNetworkErrMessageTemplate = "%s.provider-network.kubernetes.io/err_mesg"
	ProviderNetworkReadyTemplate      = "%s.provider-network.kubernetes.io/ready"
	ProviderNetworkExcludeTemplate    = "%s.provider-network.kubernetes.io/exclude"
	ProviderNetworkInterfaceTemplate  = "%s.provider-network.kubernetes.io/interface"
	ProviderNetworkMtuTemplate        = "%s.provider-network.kubernetes.io/mtu"
	MirrorControlAnnotationTemplate   = "%s.kubernetes.io/mirror"
	PodNicAnnotationTemplate          = "%s.kubernetes.io/pod_nic_type"
	VMAnnotationTemplate              = "%s.kubernetes.io/virtualmachine"

	ExcludeIpsAnnotation = "ovn.kubernetes.io/exclude_ips"

	IngressRateAnnotation  = "ovn.kubernetes.io/ingress_rate"
	EgressRateAnnotation   = "ovn.kubernetes.io/egress_rate"
	IngressBurstAnnotation = "ovn.kubernetes.io/ingress_burst"
	EgressBurstAnnotation  = "ovn.kubernetes.io/egress_burst"

	PortNameAnnotation      = "ovn.kubernetes.io/port_name"
	LogicalSwitchAnnotation = "ovn.kubernetes.io/logical_switch"

	TunnelInterfaceAnnotation = "ovn.kubernetes.io/tunnel_interface"
	NodeNetworksAnnotation    = "ovn.kubernetes.io/node_networks"

	OvsDpTypeLabel = "ovn.kubernetes.io/ovs_dp_type"

	VpcNameLabel           = "ovn.kubernetes.io/vpc"
	SubnetNameLabel        = "ovn.kubernetes.io/subnet"
	ICGatewayLabel         = "ovn.kubernetes.io/ic-gw"
	ExGatewayLabel         = "ovn.kubernetes.io/external-gw"
	VpcNatGatewayLabel     = "ovn.kubernetes.io/vpc-nat-gw"
	IPReservedLabel        = "ovn.kubernetes.io/ip_reserved"
	VpcNatGatewayNameLabel = "ovn.kubernetes.io/vpc-nat-gw-name"
	NftableLbSvcNsLabel    = "ovn.kubernetes.io/nftable-lb-svc-ns"
	NftableLbSvcNameLabel  = "ovn.kubernetes.io/nftable-lb-svc-name"
	// NftableLbSvcUIDLabel records the UID of the Service incarnation an accounting record was
	// generated for. The controller selects records by namespace and name (a successor adopts
	// its predecessor's records and converges them); the UID is provenance, and the webhook
	// keeps it, like the other owner labels, writable by the controller only.
	NftableLbSvcUIDLabel               = "ovn.kubernetes.io/nftable-lb-svc-uid"
	NftableLbSvcRecordLabel            = "ovn.kubernetes.io/nftable-lb-svc-record"
	VpcLbLabel                         = "ovn.kubernetes.io/vpc_lb"
	VpcDNSNameLabel                    = "ovn.kubernetes.io/vpc-dns"
	QoSLabel                           = "ovn.kubernetes.io/qos"
	QoSPolicyUIDLabel                  = "ovn.kubernetes.io/qos_uid"
	NodeNameLabel                      = "ovn.kubernetes.io/node-name"
	NetworkPolicyLogAnnotation         = "ovn.kubernetes.io/enable_log"
	NetworkPolicyEnforcementAnnotation = "ovn.kubernetes.io/network_policy_enforcement"
	NetworkPolicyForAnnotation         = "ovn.kubernetes.io/network_policy_for"
	ACLActionsLogAnnotation            = "ovn.kubernetes.io/log_acl_actions"
	ACLLogMeterAnnotation              = "ovn.kubernetes.io/acl_log_meter_rate"

	VpcEgressGatewayLabel  = "ovn.kubernetes.io/vpc-egress-gateway"
	GenerateHashAnnotation = "ovn.kubernetes.io/generate-hash"

	ServiceExternalIPFromSubnetAnnotation = "ovn.kubernetes.io/service_external_ip_from_subnet"
	ServiceHealthCheck                    = "ovn.kubernetes.io/service_health_check"

	// Options of the OVN load balancer health check of a Service generated by a SwitchLBRule or RouterLBRule
	ServiceHealthCheckIntervalAnnotation     = "ovn.kubernetes.io/service_health_check_interval"
	ServiceHealthCheckTimeoutAnnotation      = "ovn.kubernetes.io/service_health_check_timeout"
	ServiceHealthCheckSuccessCountAnnotation = "ovn.kubernetes.io/service_health_check_success_count"
	ServiceHealthCheckFailureCountAnnotation = "ovn.kubernetes.io/service_health_check_failure_count"

	// Default options of OVN load balancer health checks, the same as the CRD defaults of LBRuleHealthCheck
	DefaultLBHealthCheckInterval     = 5
	DefaultLBHealthCheckTimeout      = 20
	DefaultLBHealthCheckSuccessCount = 3
	DefaultLBHealthCheckFailureCount = 3
	// UDP overrides of the defaults: OVN counts a UDP probe as successful only when its timeout expires
	// without an ICMP port unreachable, and new service monitors start offline.
	DefaultLBHealthCheckUDPTimeout      = 2
	DefaultLBHealthCheckUDPSuccessCount = 1
	// MaxLBHealthCheckSeconds is the upper bound of the health check interval and timeout
	MaxLBHealthCheckSeconds = 3600

	ProtocolTCP  = "tcp"
	ProtocolUDP  = "udp"
	ProtocolSCTP = "sctp"

	NetworkTypeVlan   = "vlan"
	NetworkTypeGeneve = "geneve"
	NetworkTypeVxlan  = "vxlan"
	NetworkTypeStt    = "stt"

	LoNic         = "lo"
	BindMountPath = "/run/netns"

	NodeNic           = "ovn0"
	NodeLspPrefix     = "node-"
	NodeAllowPriority = "3000"

	VxlanNic  = "vxlan_sys_4789"
	GeneveNic = "genev_sys_6081"

	// User rules occupy OVN priorities 2100 through 18483.
	SecurityGroupHighestPriority = "18484"
	// User rules subtract their API priority (at least 1) from the upper bound.
	SecurityGroupBasePriority  = SecurityGroupHighestPriority
	SecurityGroupAllowPriority = "2004"
	SecurityGroupDropPriority  = "2003"

	// SecurityGroup API limits for priority and tier
	SecurityGroupPriorityMax = 16384
	SecurityGroupPriorityMin = 1

	SecurityGroupOvnTierBase    = 2
	SecurityGroupAPITierMinimum = 0
	SecurityGroupAPITierMaximum = 1

	IngressAllowPriority = "2001"
	IngressDefaultDrop   = "2000"

	EgressAllowPriority = "2001"
	EgressDefaultDrop   = "2000"

	AllowEWTrafficPriority = "1900"

	// Routed subnet ACL priorities (gateway-only L2). Kept above typical
	// user ACL priorities (often ~1000) and SubnetAllowPriority so the
	// allow-list / default-deny policy cannot be bypassed by Spec.Acls;
	// Spec.Acls are rejected entirely when routed is enabled.
	RoutedAllowPriority       = "2100"
	RoutedDefaultDropPriority = "2000"

	SubnetAllowPriority = "1001"
	DefaultDropPriority = "1000"

	GwChassisMaxPriority = 100

	// ClusterNetworkPolicy
	CnpMaxRules       = 25
	CnpMaxPriority    = 399
	CnpACLMaxPriority = 30000
	CnpMaxDomains     = 25
	CnpMaxNetworks    = 25

	AnpMaxRules        = 100
	AnpMaxPriority     = 99
	AnpACLMaxPriority  = 30000
	BanpACLMaxPriority = 1800
	AnpACLTier         = 1
	NetpolACLTier      = 2
	BanpACLTier        = 3

	DefaultMTU         = 1500
	GeneveHeaderLength = 100
	VxlanHeaderLength  = 50
	SttHeaderLength    = 72
	TCPIPHeaderLength  = 40
	// IPv6MinMTU is the minimum MTU required by IPv6 (RFC 8200).
	// Linux refuses to initialize inet6_dev on interfaces below this value,
	// silently dropping every IPv6 packet.
	IPv6MinMTU = 1280

	OvnProvider                         = "ovn"
	DefaultNetworkAnnotation            = "v1.multus-cni.io/default-network"
	AttachNetworkResourceNameAnnotation = "k8s.v1.cni.cncf.io/resourceName"

	SRIOVResourceName = "mellanox.com/cx5_sriov_switchdev"

	SriovNicType = "sriov"

	InterconnectionConfig  = "ovn-ic-config"
	ExternalGatewayConfig  = "ovn-external-gw-config"
	InterconnectionSwitch  = "ts"
	ExternalGatewaySwitch  = "ovn-external"
	VpcNatGatewayConfig    = "ovn-vpc-nat-gw-config"
	VpcLbNetworkAttachment = "ovn-vpc-lb"
	VpcDNSConfig           = "vpc-dns-config"
	VpcDNSDepTemplate      = "vpc-dns-dep"
	VpcNatConfig           = "ovn-vpc-nat-config"

	DefaultSecurityGroupName = "default-securitygroup"

	DefaultVpc    = "ovn-cluster"
	DefaultSubnet = "ovn-default"

	NormalRouteType    = "normal"
	EcmpRouteType      = "ecmp"
	StaticRouteBfdEcmp = "ecmp_symmetric_reply"

	Vip = "vip"

	OvnEipTypeLRP = "lrp"
	OvnEipTypeLSP = "lsp"
	OvnEipTypeNAT = "nat"

	FipUsingEip  = "fip"
	SnatUsingEip = "snat"
	DnatUsingEip = "dnat"

	OvnFip      = "ovn"
	IptablesFip = "iptables"

	GatewayRouterPolicyPriority         = 29000
	EgressGatewayDropPolicyPriority     = 29090
	EgressGatewayPolicyPriority         = 29100
	EgressGatewayLocalPolicyPriority    = 29150
	NatGatewayStandbyPolicyPriority     = 29180 // shadowed by the drop policy, only makes OVN probe the standby replicas
	NatGatewayDropPolicyPriority        = 29190
	NatGatewayPolicyPriority            = 29200
	NatGatewayVipPolicyPriority         = 29210 // routes VPC traffic destined for a share DNAT VIP to the gateway
	NorthGatewayRoutePolicyPriority     = 29250
	U2OSubnetPolicyPriority             = 29400
	OvnICPolicyPriority                 = 29500
	ServiceProxyFallbackReroutePriority = 29800
	ServiceProxyFallbackDropPriority    = 29900
	NodeRouterPolicyPriority            = 30000
	U2OPhysicalGatewayPolicyPriority    = 30050
	U2OSameSubnetPolicyPriority         = 30060
	NodeLocalDNSPolicyPriority          = 30100
	SubnetRouterPolicyPriority          = 31000

	OffloadType = "offload-port"
	DpdkType    = "dpdk-port"
	VethType    = "veth-pair"

	MirrorsRetryMaxTimes = 5
	MirrorsRetryInterval = 1

	ChassisRetryMaxTimes           = 5
	ChassisCniDaemonRetryInterval  = 1
	ChassisControllerRetryInterval = 3

	MirrorControlAnnotation = "ovn.kubernetes.io/mirror"
	MirrorDefaultName       = "m0"

	DenyAllSecurityGroup = "kubeovn_deny_all"

	NetemQosLatencyAnnotation = "ovn.kubernetes.io/latency"
	NetemQosLimitAnnotation   = "ovn.kubernetes.io/limit"
	NetemQosLossAnnotation    = "ovn.kubernetes.io/loss"
	NetemQosJitterAnnotation  = "ovn.kubernetes.io/jitter"

	NetemQosLatencyAnnotationTemplate = "%s.kubernetes.io/latency"
	NetemQosLimitAnnotationTemplate   = "%s.kubernetes.io/limit"
	NetemQosLossAnnotationTemplate    = "%s.kubernetes.io/loss"
	NetemQosJitterAnnotationTemplate  = "%s.kubernetes.io/jitter"

	AttachmentProvider = "ovn.kubernetes.io/attachmentprovider"
	LbSvcPodImg        = "ovn.kubernetes.io/lb_svc_img"

	OvnICKey       = "origin"
	OvnICConnected = "connected"
	OvnICStatic    = "static"
	OvnICNone      = ""

	MatchV4Src = "ip4.src"
	MatchV4Dst = "ip4.dst"
	MatchV6Src = "ip6.src"
	MatchV6Dst = "ip6.dst"

	U2OInterconnName = "u2o-interconnection.%s.%s"
	U2OExcludeIPAg   = "%s.u2o_exclude_ip.%s"
	U2OOverlayCIDRs  = "%s.u2o_overlay_cidrs.%s"

	McastQuerierName = "mcast-querier.%s"

	DefaultServiceSessionStickinessTimeout = 10800

	OvnSubnetGatewayIptables = "ovn-subnet-gateway"

	MainRouteTable = ""

	NatPolicyRuleActionNat     = "nat"
	NatPolicyRuleActionForward = "forward"
	NatPolicyRuleIDLength      = 12

	NAT                        = "nat"
	Mangle                     = "mangle"
	Raw                        = "raw"
	Prerouting                 = "PREROUTING"
	Postrouting                = "POSTROUTING"
	Output                     = "OUTPUT"
	OvnPrerouting              = "OVN-PREROUTING"
	OvnPostrouting             = "OVN-POSTROUTING"
	OvnOutput                  = "OVN-OUTPUT"
	OvnMasquerade              = "OVN-MASQUERADE"
	OvnNatOutGoingPolicy       = "OVN-NAT-POLICY"
	OvnNatOutGoingPolicySubnet = "OVN-NAT-PSUBNET-"

	TProxyListenPort = 8102
	TProxyRouteTable = 10001

	TProxyOutputMark     = 0x90003
	TProxyOutputMask     = 0x90003
	TProxyPreroutingMark = 0x90004
	TProxyPreroutingMask = 0x90004

	HealthCheckNamedVipTemplate = "%s:%s" // ip name, health check vip

	ConsumptionKubevirt       = "kubevirt"
	VhostUserSocketVolumeName = "vhostuser-sockets"

	DefaultOVNIPSecCA       = "ovn-ipsec-ca"
	DefaultOVNIPSecSigner   = "ovn-ipsec-signer"
	DefaultOVSCACertPath    = "/var/lib/openvswitch/pki/switchca/cacert.pem"
	DefaultOVSCACertKeyPath = "/var/lib/openvswitch/pki/switchca/private/cakey.pem"

	SignerName = "kubeovn.io/signer"

	UnderlaySvcLocalOpenFlowPriority = 10000
	U2OKeepSrcMacPriority            = 10001

	UnderlaySvcLocalOpenFlowCookieV4 = 0x1000
	UnderlaySvcLocalOpenFlowCookieV6 = 0x1001

	MasqueradeExternalLBAccessMac = "00:00:00:01:00:01"
	MasqueradeCheckIP             = "0.0.0.0"
)

const (
	EnvKubernetesServiceHost = "KUBERNETES_SERVICE_HOST"
	EnvKubernetesServicePort = "KUBERNETES_SERVICE_PORT"

	EnvPodName           = "POD_NAME"
	EnvPodNamespace      = "POD_NAMESPACE"
	EnvPodServiceAccount = "POD_SERVICE_ACCOUNT"
	EnvPodIP             = "POD_IP"
	EnvPodIPs            = "POD_IPS"
	EnvNodeName          = "NODE_NAME"
	EnvHostIP            = "HOST_IP"
	EnvHostIPs           = "HOST_IPS"

	// KubeOvnControllerServiceAccountName is the service account only kube-ovn-controller
	// runs as (see charts/kube-ovn-v2/templates/rbac/ovn-sa.yaml and
	// controller/controller-deployment.yaml); it is distinct from the "ovn" service
	// account shared by the webhook, ic-controller and speaker. The validating webhook
	// uses it to recognize requests from the controller itself.
	KubeOvnControllerServiceAccountName = "kube-ovn-controller"

	EnvSSLEnabled                  = "ENABLE_SSL"
	EnvKubeOVNBGPSpeakerConfigFile = "KUBE_OVN_BGP_SPEAKER_CONFIG_FILE"
	EnvKubeOVNTLSRotationInterval  = "KUBE_OVN_TLS_ROTATION_INTERVAL"
	EnvKubeOVNTLSClusterDomain     = "KUBE_OVN_TLS_CLUSTER_DOMAIN"
	EnvKubeOVNTLSCentralNamespace  = "KUBE_OVN_TLS_CENTRAL_NAMESPACE"
	EnvMetricsTLSCertDir           = "KUBE_OVN_METRICS_TLS_CERT_DIR"
	EnvGatewayName                 = "GATEWAY_NAME"
)

const (
	DatabaseICNB = "OVN_IC_Northbound"
	DatabaseICSB = "OVN_IC_Southbound"
)

const (
	NBDatabasePort = int32(6641)
	SBDatabasePort = int32(6642)
	NBRaftPort     = int32(6643)
	SBRaftPort     = int32(6644)
)

const (
	ICNBDatabasePort = int32(6645)
	ICSBDatabasePort = int32(6646)
	ICNBRaftPort     = int32(6647)
	ICSBRaftPort     = int32(6648)
)

const (
	SslCACert   = "/var/run/tls/cacert"
	SslCertPath = "/var/run/tls/cert"
	SslKeyPath  = "/var/run/tls/key"
)

const (
	ContentTypeJSON     = "application/json"
	ContentTypeProtobuf = runtime.ContentTypeProtobuf
	AcceptContentTypes  = runtime.ContentTypeProtobuf + "," + "application/json"
)

// ServiceHealthCheckOptionAnnotations lists the Service annotations carrying the OVN load balancer health check options
var ServiceHealthCheckOptionAnnotations = []string{
	ServiceHealthCheckIntervalAnnotation,
	ServiceHealthCheckTimeoutAnnotation,
	ServiceHealthCheckSuccessCountAnnotation,
	ServiceHealthCheckFailureCountAnnotation,
}

// Readonly kinds of Kubernetes objects
var (
	KindNode = ObjectKind[*corev1.Node]()
	KindPod  = ObjectKind[*corev1.Pod]()

	KindDeployment  = ObjectKind[*appsv1.Deployment]()
	KindDaemonSet   = ObjectKind[*appsv1.DaemonSet]()
	KindStatefulSet = ObjectKind[*appsv1.StatefulSet]()
	KindJob         = ObjectKind[*batchv1.Job]()
	KindCronJob     = ObjectKind[*batchv1.CronJob]()

	KindIP               = ObjectKind[*kubeovnv1.IP]()
	KindIptablesEIP      = ObjectKind[*kubeovnv1.IptablesEIP]()
	KindIptablesDnatRule = ObjectKind[*kubeovnv1.IptablesDnatRule]()
	KindIptablesSnatRule = ObjectKind[*kubeovnv1.IptablesSnatRule]()
	KindIptablesFIPRule  = ObjectKind[*kubeovnv1.IptablesFIPRule]()
	KindOvnEip           = ObjectKind[*kubeovnv1.OvnEip]()
	KindOvnFip           = ObjectKind[*kubeovnv1.OvnFip]()
	KindOvnDnatRule      = ObjectKind[*kubeovnv1.OvnDnatRule]()
	KindOvnSnatRule      = ObjectKind[*kubeovnv1.OvnSnatRule]()
	KindSubnet           = ObjectKind[*kubeovnv1.Subnet]()
	KindVip              = ObjectKind[*kubeovnv1.Vip]()
	KindRouterLBRule     = ObjectKind[*kubeovnv1.RouterLBRule]()
	KindSwitchLBRule     = ObjectKind[*kubeovnv1.SwitchLBRule]()
	KindVpc              = ObjectKind[*kubeovnv1.Vpc]()
	KindVpcEgressGateway = ObjectKind[*kubeovnv1.VpcEgressGateway]()
	KindVpcNatGateway    = ObjectKind[*kubeovnv1.VpcNatGateway]()

	KindVirtualMachine                  = ObjectKind[*kubevirtv1.VirtualMachine]()
	KindVirtualMachineInstance          = ObjectKind[*kubevirtv1.VirtualMachineInstance]()
	KindVirtualMachineInstanceMigration = ObjectKind[*kubevirtv1.VirtualMachineInstanceMigration]()
)
