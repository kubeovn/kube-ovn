package v1

import (
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type VpcNatGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []VpcNatGateway `json:"items"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient:nonNamespaced
// +resourceName=vpc-nat-gateways
// +kubebuilder:resource:scope="Cluster",shortName="vpc-nat-gw",path="vpc-nat-gateways",singular="vpc-nat-gateway"
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Namespace",type="string",JSONPath=".spec.namespace"
// +kubebuilder:printcolumn:name="Vpc",type="string",JSONPath=".spec.vpc"
// +kubebuilder:printcolumn:name="Subnet",type="string",JSONPath=".spec.subnet"
// +kubebuilder:printcolumn:name="IPs",type="string",JSONPath=".status.lanIp"
// +kubebuilder:printcolumn:name="Replicas",type="integer",JSONPath=".spec.replicas"
// +kubebuilder:printcolumn:name="Ready",type="boolean",JSONPath=".status.ready"
// +kubebuilder:printcolumn:name="BFD",type="boolean",JSONPath=".spec.bfd.enabled"
// +kubebuilder:printcolumn:name="ConntrackSync",type="boolean",JSONPath=".spec.conntrackSync.enabled"
// +kubebuilder:printcolumn:name="Active",type="string",JSONPath=".status.activeInstance",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
//
// VpcNatGateway represents a NAT gateway for a VPC, implemented by a StatefulSet in non-HA mode or a Deployment in HA mode.
//
// Architecture note:
// The NAT gateway Pod does NOT support hot updates. Any changes to Spec fields (ExternalSubnets,
// Selector, Tolerations, Affinity, etc.) will trigger a StatefulSet template update,
// which causes the Pod to be recreated via RollingUpdate strategy. This is by design because:
//  1. Network configuration (routes, iptables rules) is initialized at Pod startup
//  2. Runtime state (vpc_cidrs, init status) is managed by separate handlers and will be
//     automatically restored after Pod recreation through the normal reconciliation flow
//
// QoSPolicy updates are applied without restarting the Pod. Every other Spec change,
// including the one-time persistence of a dynamically allocated LanIP, updates the
// workload template and therefore recreates the Pod.
type VpcNatGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   VpcNatGatewaySpec   `json:"spec"`
	Status VpcNatGatewayStatus `json:"status"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.haMode) || self.haMode != 'ActiveBackup' || (has(self.replicas) && self.replicas > 1)",message="ActiveBackup requires replicas greater than 1"
// +kubebuilder:validation:XValidation:rule="!has(self.conntrackSync) || !has(self.conntrackSync.enabled) || !self.conntrackSync.enabled || (has(self.replicas) && self.replicas > 1)",message="Conntrack synchronization requires replicas greater than 1"
// +kubebuilder:validation:XValidation:rule="!has(self.haMode) || self.haMode != 'ActiveBackup' || !has(self.bgpSpeaker) || !has(self.bgpSpeaker.enabled) || !self.bgpSpeaker.enabled || !has(self.bgpSpeaker.enableGracefulRestart) || !self.bgpSpeaker.enableGracefulRestart",message="ActiveBackup cannot be used with BGP graceful restart"
// +kubebuilder:validation:XValidation:rule="!has(self.haMode) || self.haMode != 'ActiveBackup' || !has(self.bgpSpeaker) || !has(self.bgpSpeaker.enabled) || !self.bgpSpeaker.enabled || !has(self.bgpSpeaker.extraArgs) || [self.bgpSpeaker.extraArgs.filter(a, a == '--graceful-restart' || a.startsWith('--graceful-restart='))].all(flags, size(flags) == 0 || flags[size(flags) - 1] in ['--graceful-restart=0', '--graceful-restart=f', '--graceful-restart=F', '--graceful-restart=false', '--graceful-restart=False', '--graceful-restart=FALSE'])",message="ActiveBackup cannot be used with --graceful-restart in BGP extraArgs"
type VpcNatGatewaySpec struct {
	// Namespace where the NAT gateway StatefulSet/Pod will be created.
	// If empty, defaults to the kube-ovn controller's own namespace (typically kube-system).
	// +kubebuilder:validation:Optional
	Namespace string `json:"namespace,omitempty"`
	// VPC name for the NAT gateway. This field is immutable after creation.
	Vpc string `json:"vpc"`
	// Subnet name for the NAT gateway. This field is immutable after creation.
	Subnet string `json:"subnet"`
	// External subnets accessible through the NAT gateway
	ExternalSubnets []string `json:"externalSubnets"`
	// LAN IP address for the NAT gateway. Used only when Replicas = 1 (non-HA mode).
	// If empty, an address is allocated dynamically and persisted here after it is observed on the Pod.
	// Once set, this field is immutable.
	// In HA mode (Replicas > 1) this field is ignored and cannot be used to pin addresses: every
	// replica allocates its own address dynamically, and the controller re-points the OVN policy
	// routes and BFD sessions whenever a replica is replaced.
	// iptables EIP/FIP/DNAT/SNAT do not fully support IPv6 yet. Once they do, consider
	// adding a v6LanIp field to pin the IPv6 LAN address separately.
	LanIP string `json:"lanIp"`
	// Number of gateway replicas for HA support.
	// When > 1, uses Deployment workload with pod anti-affinity to distribute instances across nodes.
	// When = 1 or unset, uses StatefulSet workload (legacy mode) for backward compatibility.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	Replicas int32 `json:"replicas,omitempty"`
	// Pod selector for the NAT gateway
	Selector    []string            `json:"selector"`
	Tolerations []corev1.Toleration `json:"tolerations"`
	Affinity    corev1.Affinity     `json:"affinity"`
	// QoS policy name to apply to the NAT gateway
	QoSPolicy string `json:"qosPolicy"`
	// BGP speaker configuration
	BgpSpeaker VpcBgpSpeaker `json:"bgpSpeaker"`
	// BFD configuration for health monitoring and automatic failover (HA mode only)
	BFD VpcNatGatewayBFDConfig `json:"bfd,omitempty"`
	// Conntrack synchronization between replicas (HA mode only)
	ConntrackSync VpcNatGatewayConntrackSyncConfig `json:"conntrackSync,omitempty"`
	// How the replicas share the traffic (HA mode only).
	// ActiveActive spreads the traffic over every replica. ActiveBackup elects a single active
	// replica: it alone is the OVN next hop and holds the EIPs, so ARP and BGP announce them from
	// it only, while the other replicas keep the NAT rules and stand by.
	// +kubebuilder:default=ActiveActive
	// +kubebuilder:validation:Enum=ActiveActive;ActiveBackup
	HAMode VpcNatGatewayHAMode `json:"haMode,omitempty"`
	// Internal subnets by name (resolved to CIDRs) for OVN route injection.
	// Traffic from these subnets destined for 0.0.0.0/0 or ::/0 will be routed to NAT gateway instances.
	// This field is cumulative with internalCIDRs.
	InternalSubnets []string `json:"internalSubnets,omitempty"`
	// Internal CIDRs for OVN route injection.
	// Traffic from these CIDRs destined for 0.0.0.0/0 or ::/0 will be routed to NAT gateway instances.
	// This field is cumulative with internalSubnets.
	InternalCIDRs []string `json:"internalCIDRs,omitempty"`
	// Static routes for the NAT gateway
	Routes []Route `json:"routes"`
	// Disable default EIP assignment
	NoDefaultEIP bool `json:"noDefaultEIP"`
	// User-defined annotations for the StatefulSet NAT gateway Pod template.
	// Only effective at creation time; updates to this field are not detected.
	Annotations map[string]string `json:"annotations,omitempty"`
}

// VpcNatGatewayHAMode is the way the replicas of a NAT gateway share the traffic.
type VpcNatGatewayHAMode string

const (
	VpcNatGatewayHAModeActiveActive VpcNatGatewayHAMode = "ActiveActive"
	VpcNatGatewayHAModeActiveBackup VpcNatGatewayHAMode = "ActiveBackup"
)

type VpcBgpSpeaker struct {
	// Whether to enable BGP speaker
	Enabled bool `json:"enabled"`
	// BGP ASN
	// +kubebuilder:validation:Format=int64
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	ASN uint32 `json:"asn"`
	// BGP remote ASN
	// +kubebuilder:validation:Format=int64
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	RemoteASN uint32 `json:"remoteAsn"`
	// BGP neighbors
	Neighbors []string `json:"neighbors"`
	// BGP hold time
	HoldTime metav1.Duration `json:"holdTime"`
	// BGP router ID
	RouterID string `json:"routerId"`
	// BGP password
	Password string `json:"password"` // #nosec G117
	// Enable graceful restart
	EnableGracefulRestart bool `json:"enableGracefulRestart"`
	// Extra arguments for BGP speaker
	// Bounded for the ActiveBackup CEL rule that inspects the argument list.
	// +kubebuilder:validation:MaxItems=65535
	ExtraArgs []string `json:"extraArgs"`
}

// VpcNatGatewayBFDConfig configures BFD (Bidirectional Forwarding Detection) for health monitoring.
// BFD enables fast failure detection and automatic failover in HA mode.
type VpcNatGatewayBFDConfig struct {
	// Enable BFD health monitoring
	// When enabled, each gateway instance establishes a BFD session with the VPC's BFD port.
	// The VPC's spec.bfd.enabled must also be set to true.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`
	// BFD minimum receive interval in milliseconds
	// This is the minimum interval at which this gateway expects to receive BFD control packets.
	// +kubebuilder:default=1000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600000
	MinRX int32 `json:"minRX,omitempty"`
	// BFD minimum transmit interval in milliseconds
	// This is the minimum interval at which this gateway will send BFD control packets.
	// +kubebuilder:default=1000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600000
	MinTX int32 `json:"minTX,omitempty"`
	// BFD detection multiplier
	// Number of missed BFD packets before declaring the session down.
	// Detection time = MinRX * Multiplier
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=255
	Multiplier int32 `json:"multiplier,omitempty"`
}

// VpcNatGatewayConntrackSyncConfig configures conntrack state synchronization between
// NAT gateway replicas. It is only meaningful in HA mode (Replicas > 1): each replica runs a
// conntrackd sidecar that multicasts its NAT conntrack entries to the other replicas over the
// gateway subnet, so that a flow NATed by one replica can be handled by any other one.
//
// The replicas synchronize their IPv4 TCP, UDP and ICMP entries only, over an IPv4 channel bound
// to the address of the gateway subnet interface. The gateway translates IPv4 alone, so an IPv6
// flow crossing it is routed rather than NATed and the replica handling its reply needs no state;
// entries of any other protocol stay local as well. The gateway subnet therefore has to carry
// IPv4, dual-stack included.
//
// conntrackd is designed for failover rather than for real-time sharing between active replicas:
// when a reply comes back through a replica that has not yet received the entry, the first reply
// packet may be dropped. TCP recovers through retransmission, single-packet UDP exchanges may not.
//
// Two replicas SNATing to the same EIP can also pick the same source port towards the same
// destination, in which case the entry of one of them fails to be inserted on the other. The
// gateways rely on --random-fully to keep such collisions rare; partitioning the source port
// range between the replicas is left for later.
type VpcNatGatewayConntrackSyncConfig struct {
	// Enable conntrack synchronization between the gateway replicas.
	// Only supported in HA mode (replicas > 1); toggling it recreates the gateway Pods.
	// +kubebuilder:default=false
	Enabled bool `json:"enabled"`
	// IPv4 multicast group used to synchronize conntrack entries, preferably in 239.0.0.0/8.
	// When empty, a group in 239.0.0.0/8 is derived from the gateway UID so that two gateways
	// sharing a subnet do not exchange state.
	// +kubebuilder:validation:Optional
	MulticastGroup string `json:"multicastGroup,omitempty"`
	// UDP port used to synchronize conntrack entries.
	// +kubebuilder:default=3780
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`
}

// TODO: Consider removing redundant Status fields since statefulset template changes always trigger Pod recreation.
type VpcNatGatewayStatus struct {
	// QoS policy applied to the NAT gateway
	QoSPolicy string `json:"qosPolicy" patchStrategy:"merge"`
	// External subnets configured for the NAT gateway
	ExternalSubnets []string `json:"externalSubnets" patchStrategy:"merge"`
	// Pod selector configured for the NAT gateway
	Selector []string `json:"selector" patchStrategy:"merge"`
	// Number of gateway replicas
	Replicas int32 `json:"replicas"`
	// Ready state of the NAT gateway
	Ready bool `json:"ready"`
	// LAN IP address(es) observed on the NAT gateway Pods.
	// For non-HA, this is the single address persisted to spec.lanIp.
	// For HA, this is a comma-separated, sorted list of all observed addresses.
	LanIP       string              `json:"lanIp"`
	Tolerations []corev1.Toleration `json:"tolerations" patchStrategy:"merge"`
	Affinity    corev1.Affinity     `json:"affinity" patchStrategy:"merge"`
	// Workload information (Deployment or StatefulSet)
	Workload VpcNatWorkload `json:"workload,omitempty"`
	// Internal subnets configured for OVN route injection
	InternalSubnets []string `json:"internalSubnets,omitempty"`
	// Internal CIDRs configured for OVN route injection
	InternalCIDRs []string `json:"internalCIDRs,omitempty"`
	// Conntrack synchronization state observed on the gateway replicas
	ConntrackSync VpcNatGatewayConntrackSyncStatus `json:"conntrackSync,omitempty"`
	// Name of the active Pod in ActiveBackup mode, empty when none is elected
	ActiveInstance string `json:"activeInstance"`
}

// VpcNatGatewayConntrackSyncStatus reports the conntrack synchronization state of a NAT gateway.
type VpcNatGatewayConntrackSyncStatus struct {
	// Whether conntrack synchronization is configured on the gateway
	Enabled bool `json:"enabled"`
	// Multicast group the replicas synchronize over, derived from the gateway UID when
	// spec.conntrackSync.multicastGroup is empty
	MulticastGroup string `json:"multicastGroup,omitempty"`
	// UDP port the replicas synchronize over
	Port int32 `json:"port,omitempty"`
	// Whether the conntrackd container is ready on every gateway replica
	Ready bool `json:"ready"`
}

// VpcNatWorkload contains information about the underlying Kubernetes workload (Deployment or StatefulSet)
type VpcNatWorkload struct {
	// API version of the workload (e.g., "apps/v1")
	APIVersion string `json:"apiVersion,omitempty"`
	// Kind of the workload ("Deployment" or "StatefulSet")
	Kind string `json:"kind,omitempty"`
	// Name of the workload
	Name string `json:"name,omitempty"`
	// Nodes where gateway instances are running
	Nodes []string `json:"nodes,omitempty"`
}

type Route struct {
	// Route CIDR or a single IP address for a host route
	CIDR string `json:"cidr"`
	// Next hop IP
	NextHopIP string `json:"nextHopIP"`
}

func (s *VpcNatGatewayStatus) Bytes() ([]byte, error) {
	bytes, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	newStr := fmt.Sprintf(`{"status": %s}`, string(bytes))
	klog.V(5).Info("status body", newStr)
	return []byte(newStr), nil
}
