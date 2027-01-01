// +kubebuilder:object:generate=true
// +groupName=kubeovn.io
package v2alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: "kubeovn.io", Version: "v2alpha1"}

// +kubebuilder:object:root=true
type FabricProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              FabricProfileSpec   `json:"spec"`
	Status            FabricProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type FabricProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FabricProfile `json:"items"`
}

// +kubebuilder:object:root=true
type Network struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NetworkSpec   `json:"spec"`
	Status            NetworkStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NetworkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Network `json:"items"`
}

// +kubebuilder:object:root=true
type Subnet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SubnetSpec   `json:"spec"`
	Status            SubnetStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SubnetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Subnet `json:"items"`
}

// +kubebuilder:object:root=true
type EgressPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              EgressPolicySpec   `json:"spec"`
	Status            EgressPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type EgressPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []EgressPolicy `json:"items"`
}

// +kubebuilder:object:root=true
type NetworkBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NetworkBindingSpec   `json:"spec"`
	Status            NetworkBindingStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NetworkBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkBinding `json:"items"`
}

// +kubebuilder:object:root=true
type ClusterPodRoutePolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ClusterPodRoutePolicySpec   `json:"spec"`
	Status            ClusterPodRoutePolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ClusterPodRoutePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterPodRoutePolicy `json:"items"`
}

// +kubebuilder:object:root=true
type PodRoutePolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PodRoutePolicySpec   `json:"spec"`
	Status            PodRoutePolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PodRoutePolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PodRoutePolicy `json:"items"`
}

// +kubebuilder:object:root=true
type FabricAllocation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              FabricAllocationSpec   `json:"spec"`
	Status            FabricAllocationStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type FabricAllocationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FabricAllocation `json:"items"`
}

// +kubebuilder:object:root=true
type NodeSubnetBlock struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NodeSubnetBlockSpec   `json:"spec"`
	Status            NodeSubnetBlockStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NodeSubnetBlockList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeSubnetBlock `json:"items"`
}

// +kubebuilder:object:root=true
type NodeNetworkState struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NodeNetworkStateSpec   `json:"spec"`
	Status            NodeNetworkStateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NodeNetworkStateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeNetworkState `json:"items"`
}

// +kubebuilder:object:root=true
type PodAttachment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              PodAttachmentSpec   `json:"spec"`
	Status            PodAttachmentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type PodAttachmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PodAttachment `json:"items"`
}

// +kubebuilder:object:root=true
type AddressLease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AddressLeaseSpec   `json:"spec"`
	Status            AddressLeaseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type AddressLeaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AddressLease `json:"items"`
}

// +kubebuilder:object:root=true
type MACLease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MACLeaseSpec   `json:"spec"`
	Status            MACLeaseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type MACLeaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MACLease `json:"items"`
}

func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&FabricProfile{},
		&FabricProfileList{},
		&Network{},
		&NetworkList{},
		&Subnet{},
		&SubnetList{},
		&EgressPolicy{},
		&EgressPolicyList{},
		&NetworkBinding{},
		&NetworkBindingList{},
		&ClusterPodRoutePolicy{},
		&ClusterPodRoutePolicyList{},
		&PodRoutePolicy{},
		&PodRoutePolicyList{},
		&FabricAllocation{},
		&FabricAllocationList{},
		&NodeSubnetBlock{},
		&NodeSubnetBlockList{},
		&NodeNetworkState{},
		&NodeNetworkStateList{},
		&PodAttachment{},
		&PodAttachmentList{},
		&AddressLease{},
		&AddressLeaseList{},
		&MACLease{},
		&MACLeaseList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

type PeerAuthSecretRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Key       string `json:"key"`
}

type Peer struct {
	Address          string                `json:"address"`
	RemotePort       int64                 `json:"remotePort,omitempty"`
	RemoteASN        int64                 `json:"remoteASN"`
	Families         []string              `json:"families"`
	SourceAddress    string                `json:"sourceAddress,omitempty"`
	NodeSelector     *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	BfdProfile       string                `json:"bfdProfile,omitempty"`
	HoldSeconds      int64                 `json:"holdSeconds,omitempty"`
	KeepaliveSeconds int64                 `json:"keepaliveSeconds,omitempty"`
	EbgpMultiHop     int64                 `json:"ebgpMultiHop,omitempty"`
	AuthSecretRef    *PeerAuthSecretRef    `json:"authSecretRef,omitempty"`
	ImportPrefixes   []string              `json:"importPrefixes,omitempty"`
	ExportPrefixes   []string              `json:"exportPrefixes,omitempty"`
	ImportRTs        []string              `json:"importRTs,omitempty"`
	ExportRTs        []string              `json:"exportRTs,omitempty"`
}

type FabricProfileSpecOverride struct {
	NodeName string `json:"nodeName"`
	RouterID string `json:"routerID,omitempty"`
	LocalASN int64  `json:"localASN,omitempty"`
	Peers    []Peer `json:"peers,omitempty"`
}

type FabricProfileSpec struct {
	LocalASN          int64                       `json:"localASN"`
	RTAdmin           int64                       `json:"rtAdmin,omitempty"`
	RouterID          string                      `json:"routerID,omitempty"`
	AllowedInterfaces []string                    `json:"allowedInterfaces,omitempty"`
	VXLANPort         int64                       `json:"vxlanPort,omitempty"`
	Peers             []Peer                      `json:"peers"`
	Overrides         []FabricProfileSpecOverride `json:"overrides,omitempty"`
}

type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
}

type Failure struct {
	Stage     string `json:"stage"`
	Reason    string `json:"reason"`
	ObjectUID string `json:"objectUID,omitempty"`
	Message   string `json:"message,omitempty"`
}

type FabricProfileStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	ReadyNodes         int64       `json:"readyNodes,omitempty"`
}

type NetworkSpecHostRouting struct {
	Mode  string `json:"mode"`
	Table int64  `json:"table,omitempty"`
}

type Source struct {
	Interface   string `json:"interface"`
	Address     string `json:"address,omitempty"`
	AddressCIDR string `json:"addressCIDR,omitempty"`
	Family      string `json:"family,omitempty"`
}

type TransportOverride struct {
	Source       Source                `json:"source"`
	NodeName     string                `json:"nodeName,omitempty"`
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	Priority     int64                 `json:"priority,omitempty"`
}

type Transit struct {
	VNI           int64    `json:"vni"`
	CIDR          string   `json:"cidr"`
	SecondaryCIDR string   `json:"secondaryCIDR,omitempty"`
	ImportRTs     []string `json:"importRTs,omitempty"`
	ExportRTs     []string `json:"exportRTs,omitempty"`
}

type Transport struct {
	Name      string              `json:"name"`
	Source    Source              `json:"source"`
	Overrides []TransportOverride `json:"overrides,omitempty"`
	Transit   *Transit            `json:"transit,omitempty"`
}

type RouteNode struct {
	Node     string `json:"node"`
	Source   Source `json:"source"`
	LocalASN int64  `json:"localASN"`
	RouterID string `json:"routerID,omitempty"`
	Peers    []Peer `json:"peers"`
}

type RouteProfile struct {
	Name              string      `json:"name"`
	LinkPool          string      `json:"linkPool"`
	SecondaryLinkPool string      `json:"secondaryLinkPool,omitempty"`
	Nodes             []RouteNode `json:"nodes"`
}

type NetworkSpecBoundary struct {
	NodeSelector   *metav1.LabelSelector `json:"nodeSelector"`
	VRF            string                `json:"vrf"`
	Table          int64                 `json:"table"`
	VNI            int64                 `json:"vni"`
	TransportRef   string                `json:"transportRef"`
	ImportPrefixes []string              `json:"importPrefixes,omitempty"`
	ExportPrefixes []string              `json:"exportPrefixes,omitempty"`
	ImportRTs      []string              `json:"importRTs,omitempty"`
	ExportRTs      []string              `json:"exportRTs,omitempty"`
}

type NetworkSpec struct {
	HostRouting       NetworkSpecHostRouting `json:"hostRouting"`
	NodeSelector      *metav1.LabelSelector  `json:"nodeSelector,omitempty"`
	AllowedNamespaces *metav1.LabelSelector  `json:"allowedNamespaces,omitempty"`
	DefaultSubnet     string                 `json:"defaultSubnet,omitempty"`
	ServiceScope      string                 `json:"serviceScope,omitempty"`
	FabricRef         string                 `json:"fabricRef,omitempty"`
	Transports        []Transport            `json:"transports,omitempty"`
	RouteProfiles     []RouteProfile         `json:"routeProfiles,omitempty"`
	Boundary          *NetworkSpecBoundary   `json:"boundary,omitempty"`
}

type NetworkStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	ReadyNodes         int64       `json:"readyNodes,omitempty"`
	Table              int64       `json:"table,omitempty"`
	DefaultSubnetUID   string      `json:"defaultSubnetUID,omitempty"`
	FabricUID          string      `json:"fabricUID,omitempty"`
}

type NodePrefixLength struct {
	IPv4 int64 `json:"ipv4,omitempty"`
	IPv6 int64 `json:"ipv6,omitempty"`
}

type IPAM struct {
	Ranges          []string `json:"ranges,omitempty"`
	Reserved        []string `json:"reserved,omitempty"`
	Excluded        []string `json:"excluded,omitempty"`
	PrimaryEligible *bool    `json:"primaryEligible,omitempty"`
}

type DHCPIPv4 struct {
	Mode               string `json:"mode,omitempty"`
	LeaseSeconds       int64  `json:"leaseSeconds,omitempty"`
	ServerAddressRange string `json:"serverAddressRange,omitempty"`
	Server             string `json:"server,omitempty"`
	ReservationRef     string `json:"reservationRef,omitempty"`
}

type DHCPIPv6 struct {
	Mode string `json:"mode,omitempty"`
}

type DHCP struct {
	IPv4 *DHCPIPv4 `json:"ipv4,omitempty"`
	IPv6 *DHCPIPv6 `json:"ipv6,omitempty"`
}

type SubnetSpecHostAccess struct {
	Enabled        bool   `json:"enabled"`
	Range          string `json:"range,omitempty"`
	SecondaryRange string `json:"secondaryRange,omitempty"`
}

type SubnetSpecGateway struct {
	Mode             string `json:"mode"`
	Address          string `json:"address,omitempty"`
	SecondaryAddress string `json:"secondaryAddress,omitempty"`
}

type SubnetSpecBridge struct {
	Physnet      string                `json:"physnet"`
	Interface    string                `json:"interface"`
	VLAN         int64                 `json:"vlan,omitempty"`
	Mode         string                `json:"mode,omitempty"`
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
}

type SubnetSpecMulticast struct {
	Mode               string   `json:"mode"`
	GroupCIDRs         []string `json:"groupCIDRs,omitempty"`
	DestinationSubnets []string `json:"destinationSubnets,omitempty"`
	PacketsPerSecond   int64    `json:"packetsPerSecond,omitempty"`
	QuerierAddress     string   `json:"querierAddress,omitempty"`
	QuerierMAC         string   `json:"querierMAC,omitempty"`
	TransitRef         string   `json:"transitRef,omitempty"`
}

type SubnetSpec struct {
	ServiceRange          string                `json:"serviceRange,omitempty"`
	SecondaryServiceRange string                `json:"secondaryServiceRange,omitempty"`
	NetworkRef            string                `json:"networkRef"`
	Type                  string                `json:"type"`
	AddressMode           string                `json:"addressMode,omitempty"`
	NodeSelector          *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	ServiceScope          string                `json:"serviceScope,omitempty"`
	AllowedEtherTypes     []string              `json:"allowedEtherTypes,omitempty"`
	VNI                   int64                 `json:"vni,omitempty"`
	TransportRef          string                `json:"transportRef,omitempty"`
	ImportRTs             []string              `json:"importRTs,omitempty"`
	ExportRTs             []string              `json:"exportRTs,omitempty"`
	L3Mode                string                `json:"l3Mode,omitempty"`
	NativeInteropRef      string                `json:"nativeInteropRef,omitempty"`
	RouteRef              string                `json:"routeRef,omitempty"`
	NodePrefixLength      *NodePrefixLength     `json:"nodePrefixLength,omitempty"`
	CIDRs                 []string              `json:"cidrs,omitempty"`
	MTU                   int64                 `json:"mtu,omitempty"`
	EgressRef             string                `json:"egressRef,omitempty"`
	IPAM                  *IPAM                 `json:"ipam,omitempty"`
	DHCP                  *DHCP                 `json:"dhcp,omitempty"`
	HostAccess            *SubnetSpecHostAccess `json:"hostAccess,omitempty"`
	Gateway               *SubnetSpecGateway    `json:"gateway,omitempty"`
	Bridge                *SubnetSpecBridge     `json:"bridge,omitempty"`
	Multicast             *SubnetSpecMulticast  `json:"multicast,omitempty"`
}

type SubnetStatusAllocations struct {
	CIDR     string `json:"cidr"`
	NodeUID  string `json:"nodeUID"`
	Epoch    int64  `json:"epoch"`
	Phase    string `json:"phase"`
	BlockUID string `json:"blockUID,omitempty"`
}

type SubnetStatus struct {
	ObservedGeneration    int64                     `json:"observedGeneration,omitempty"`
	Phase                 string                    `json:"phase,omitempty"`
	Conditions            []Condition               `json:"conditions,omitempty"`
	LastFailure           *Failure                  `json:"lastFailure,omitempty"`
	NetworkUID            string                    `json:"networkUID,omitempty"`
	ReadyNodes            int64                     `json:"readyNodes,omitempty"`
	Allocations           []SubnetStatusAllocations `json:"allocations,omitempty"`
	EffectiveMTU          int64                     `json:"effectiveMTU,omitempty"`
	EffectiveServiceScope string                    `json:"effectiveServiceScope,omitempty"`
}

type FlowMatchRoute struct {
	Table    int64  `json:"table,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
	NextHop  string `json:"nextHop,omitempty"`
	Protocol string `json:"protocol,omitempty"`
}

type FlowMatch struct {
	SourceNodeSelector *metav1.LabelSelector `json:"sourceNodeSelector,omitempty"`
	SourceCIDRs        []string              `json:"sourceCIDRs,omitempty"`
	DestinationCIDRs   []string              `json:"destinationCIDRs,omitempty"`
	Protocol           string                `json:"protocol,omitempty"`
	DestinationPorts   []int64               `json:"destinationPorts,omitempty"`
	OutputInterface    string                `json:"outputInterface,omitempty"`
	Route              *FlowMatchRoute       `json:"route,omitempty"`
}

type SNATSource struct {
	Type        string `json:"type"`
	Address     string `json:"address,omitempty"`
	Interface   string `json:"interface,omitempty"`
	AddressCIDR string `json:"addressCIDR,omitempty"`
	Selection   string `json:"selection,omitempty"`
}

type SNATRule struct {
	Action          string       `json:"action"`
	Match           *FlowMatch   `json:"match,omitempty"`
	Source          *SNATSource  `json:"source,omitempty"`
	FallbackSources []SNATSource `json:"fallbackSources,omitempty"`
}

type NodePolicy struct {
	Name         string                `json:"name"`
	Priority     int64                 `json:"priority,omitempty"`
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	NodeName     string                `json:"nodeName,omitempty"`
	Rules        []SNATRule            `json:"rules"`
}

type EgressPolicySpecSNAT struct {
	Enabled       bool         `json:"enabled"`
	Backend       string       `json:"backend,omitempty"`
	Pool          string       `json:"pool,omitempty"`
	SecondaryPool string       `json:"secondaryPool,omitempty"`
	Ownership     string       `json:"ownership,omitempty"`
	NodePolicies  []NodePolicy `json:"nodePolicies,omitempty"`
}

type EgressPolicySpecUplink struct {
	Physnet          string `json:"physnet"`
	VLAN             int64  `json:"vlan,omitempty"`
	NextHop          string `json:"nextHop"`
	CIDR             string `json:"cidr"`
	SecondaryCIDR    string `json:"secondaryCIDR,omitempty"`
	SecondaryNextHop string `json:"secondaryNextHop,omitempty"`
}

type EgressPolicySpecNativeTransit struct {
	Physnet       string `json:"physnet"`
	VLAN          int64  `json:"vlan"`
	CIDR          string `json:"cidr"`
	SecondaryCIDR string `json:"secondaryCIDR,omitempty"`
}

type EgressPolicySpec struct {
	NetworkRef      string                         `json:"networkRef"`
	Mode            string                         `json:"mode"`
	GatewaySelector *metav1.LabelSelector          `json:"gatewaySelector,omitempty"`
	ECMP            bool                           `json:"ecmp,omitempty"`
	SNAT            EgressPolicySpecSNAT           `json:"snat"`
	Uplink          *EgressPolicySpecUplink        `json:"uplink,omitempty"`
	NativeTransit   *EgressPolicySpecNativeTransit `json:"nativeTransit,omitempty"`
}

type EgressPolicyStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	ActiveGateways     []string    `json:"activeGateways,omitempty"`
}

type WorkloadRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

type AddressRequest struct {
	Family  string `json:"family"`
	Mode    string `json:"mode"`
	Primary bool   `json:"primary,omitempty"`
	Address string `json:"address,omitempty"`
	Count   int64  `json:"count,omitempty"`
}

type Attachment struct {
	InterfaceName   string           `json:"interfaceName"`
	Primary         bool             `json:"primary,omitempty"`
	NetworkRef      string           `json:"networkRef,omitempty"`
	SubnetRef       string           `json:"subnetRef,omitempty"`
	MAC             string           `json:"mac,omitempty"`
	AddressRequests []AddressRequest `json:"addressRequests,omitempty"`
}

type NetworkBindingSpec struct {
	Priority    int64                 `json:"priority,omitempty"`
	PodSelector *metav1.LabelSelector `json:"podSelector,omitempty"`
	WorkloadRef *WorkloadRef          `json:"workloadRef,omitempty"`
	Attachments []Attachment          `json:"attachments"`
}

type NetworkBindingStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	MatchedPods        int64       `json:"matchedPods,omitempty"`
}

type PodRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

type RouteTarget struct {
	NetworkRef        string                `json:"networkRef,omitempty"`
	SubnetRef         string                `json:"subnetRef,omitempty"`
	WorkloadRef       *WorkloadRef          `json:"workloadRef,omitempty"`
	PodSelector       *metav1.LabelSelector `json:"podSelector,omitempty"`
	NodeSelector      *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	InterfaceName     string                `json:"interfaceName,omitempty"`
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`
	PodRef            *PodRef               `json:"podRef,omitempty"`
}

type RouteRule struct {
	Action string `json:"action"`
	Dst    string `json:"dst"`
	Via    string `json:"via"`
	Metric int64  `json:"metric,omitempty"`
}

type ClusterPodRoutePolicySpec struct {
	Priority int64       `json:"priority,omitempty"`
	Target   RouteTarget `json:"target"`
	Routes   []RouteRule `json:"routes"`
}

type ClusterPodRoutePolicyStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	MatchedPods        int64       `json:"matchedPods,omitempty"`
}

type PodRoutePolicySpec struct {
	Priority int64        `json:"priority,omitempty"`
	Target   *RouteTarget `json:"target,omitempty"`
	Routes   []RouteRule  `json:"routes"`
}

type PodRoutePolicyStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	MatchedPods        int64       `json:"matchedPods,omitempty"`
}

type FabricAllocationSpec struct {
	Domain     string `json:"domain"`
	Key        string `json:"key"`
	OwnerUID   string `json:"ownerUID"`
	Epoch      int64  `json:"epoch"`
	Purpose    string `json:"purpose"`
	NetworkUID string `json:"networkUID,omitempty"`
	ObjectUID  string `json:"objectUID,omitempty"`
}

type FabricAllocationStatusIntervals struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	OwnerUID string `json:"ownerUID"`
	Epoch    int64  `json:"epoch"`
	Purpose  string `json:"purpose"`
	Phase    string `json:"phase"`
}

type Cleanup struct {
	Revision     int64    `json:"revision"`
	PendingNodes []string `json:"pendingNodes"`
	ConfirmedAt  string   `json:"confirmedAt,omitempty"`
}

type FabricAllocationStatus struct {
	ObservedGeneration int64                             `json:"observedGeneration,omitempty"`
	Phase              string                            `json:"phase,omitempty"`
	Conditions         []Condition                       `json:"conditions,omitempty"`
	LastFailure        *Failure                          `json:"lastFailure,omitempty"`
	Intervals          []FabricAllocationStatusIntervals `json:"intervals,omitempty"`
	Cleanup            *Cleanup                          `json:"cleanup,omitempty"`
}

type NodeSubnetBlockSpec struct {
	NetworkUID string   `json:"networkUID"`
	SubnetUID  string   `json:"subnetUID"`
	NodeUID    string   `json:"nodeUID"`
	Epoch      int64    `json:"epoch"`
	CIDRs      []string `json:"cidrs"`
}

type NodeSubnetBlockStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	GatewayAddresses   []string    `json:"gatewayAddresses,omitempty"`
	HostAddresses      []string    `json:"hostAddresses,omitempty"`
	Interfaces         []string    `json:"interfaces,omitempty"`
	MTU                int64       `json:"mtu,omitempty"`
	Cleanup            *Cleanup    `json:"cleanup,omitempty"`
}

type NodeNetworkStateSpecSubnets struct {
	SubnetUID        string   `json:"subnetUID"`
	Roles            []string `json:"roles"`
	BlockUID         string   `json:"blockUID,omitempty"`
	HostAddresses    []string `json:"hostAddresses,omitempty"`
	ServiceAddresses []string `json:"serviceAddresses,omitempty"`
	DHCPAddresses    []string `json:"dhcpAddresses,omitempty"`
}

type NodeTransport struct {
	Name             string   `json:"name"`
	Source           Source   `json:"source"`
	VNI              int64    `json:"vni,omitempty"`
	TransitAddresses []string `json:"transitAddresses,omitempty"`
}

type Revision struct {
	UID      string `json:"uid"`
	Revision int64  `json:"revision"`
}

type NodeNetworkStateSpec struct {
	NetworkUID   string                        `json:"networkUID"`
	NodeUID      string                        `json:"nodeUID"`
	Revision     int64                         `json:"revision"`
	Roles        []string                      `json:"roles"`
	Subnets      []NodeNetworkStateSpecSubnets `json:"subnets"`
	Transports   []NodeTransport               `json:"transports"`
	Dependencies []Revision                    `json:"dependencies"`
	DesiredState string                        `json:"desiredState,omitempty"`
}

type NodeNetworkStateStatusSubnets struct {
	SubnetUID       string   `json:"subnetUID"`
	Family          string   `json:"family"`
	Phase           string   `json:"phase"`
	MTU             int64    `json:"mtu,omitempty"`
	BlockUID        string   `json:"blockUID,omitempty"`
	Interfaces      []string `json:"interfaces,omitempty"`
	VTEP            string   `json:"vtep,omitempty"`
	MissingNextHops []string `json:"missingNextHops,omitempty"`
}

type AppliedTransport struct {
	Name      string `json:"name"`
	Interface string `json:"interface"`
	VTEP      string `json:"vtep"`
	MTU       int64  `json:"mtu"`
}

type NodeNetworkStateStatus struct {
	ObservedGeneration int64                           `json:"observedGeneration,omitempty"`
	Phase              string                          `json:"phase,omitempty"`
	Conditions         []Condition                     `json:"conditions,omitempty"`
	LastFailure        *Failure                        `json:"lastFailure,omitempty"`
	AppliedRevision    int64                           `json:"appliedRevision,omitempty"`
	Subnets            []NodeNetworkStateStatusSubnets `json:"subnets,omitempty"`
	Transports         []AppliedTransport              `json:"transports,omitempty"`
	PolicyRevision     int64                           `json:"policyRevision,omitempty"`
	ServiceRevision    int64                           `json:"serviceRevision,omitempty"`
	Cleanup            *Cleanup                        `json:"cleanup,omitempty"`
}

type PodAttachmentSpec struct {
	NetworkUID      string           `json:"networkUID"`
	SubnetUID       string           `json:"subnetUID"`
	PodUID          string           `json:"podUID"`
	ClaimUID        string           `json:"claimUID"`
	InterfaceName   string           `json:"interfaceName"`
	Primary         bool             `json:"primary"`
	AddressMode     string           `json:"addressMode"`
	AddressRequests []AddressRequest `json:"addressRequests,omitempty"`
	MAC             string           `json:"mac,omitempty"`
	Selection       []Revision       `json:"selection,omitempty"`
}

type PodAttachmentStatusAddresses struct {
	Address      string `json:"address"`
	PrefixLength int64  `json:"prefixLength"`
	Family       string `json:"family"`
	Primary      bool   `json:"primary"`
	LeaseUID     string `json:"leaseUID"`
	Gateway      string `json:"gateway,omitempty"`
}

type AttachedRoute struct {
	Dst              string `json:"dst"`
	InterfaceName    string `json:"interfaceName"`
	Via              string `json:"via,omitempty"`
	Metric           int64  `json:"metric,omitempty"`
	Source           string `json:"source,omitempty"`
	PolicyUID        string `json:"policyUID,omitempty"`
	PolicyGeneration int64  `json:"policyGeneration,omitempty"`
}

type PodAttachmentStatus struct {
	ObservedGeneration int64                          `json:"observedGeneration,omitempty"`
	Phase              string                         `json:"phase,omitempty"`
	Conditions         []Condition                    `json:"conditions,omitempty"`
	LastFailure        *Failure                       `json:"lastFailure,omitempty"`
	NodeUID            string                         `json:"nodeUID,omitempty"`
	Epoch              int64                          `json:"epoch,omitempty"`
	SandboxGeneration  int64                          `json:"sandboxGeneration,omitempty"`
	MAC                string                         `json:"mac,omitempty"`
	MACLeaseUID        string                         `json:"macLeaseUID,omitempty"`
	Addresses          []PodAttachmentStatusAddresses `json:"addresses,omitempty"`
	InterfaceName      string                         `json:"interfaceName,omitempty"`
	LSPUUID            string                         `json:"lspUUID,omitempty"`
	MTU                int64                          `json:"mtu,omitempty"`
	Routes             []AttachedRoute                `json:"routes,omitempty"`
	RouteRevision      int64                          `json:"routeRevision,omitempty"`
	Policies           []Revision                     `json:"policies,omitempty"`
	Cleanup            *Cleanup                       `json:"cleanup,omitempty"`
}

type AddressLeaseSpec struct {
	NetworkUID       string `json:"networkUID"`
	SubnetUID        string `json:"subnetUID"`
	PodUID           string `json:"podUID"`
	ClaimUID         string `json:"claimUID"`
	Namespace        string `json:"namespace"`
	AttachmentUID    string `json:"attachmentUID"`
	NodeUID          string `json:"nodeUID"`
	Epoch            int64  `json:"epoch"`
	Pool             string `json:"pool"`
	Device           string `json:"device"`
	SlotEpoch        int64  `json:"slotEpoch"`
	Address          string `json:"address"`
	Family           string `json:"family"`
	PrimaryInterface bool   `json:"primaryInterface"`
}

type AddressLeaseStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	Cleanup            *Cleanup    `json:"cleanup,omitempty"`
}

type MACLeaseSpec struct {
	NetworkUID         string `json:"networkUID"`
	SubnetUID          string `json:"subnetUID"`
	PodUID             string `json:"podUID"`
	ClaimUID           string `json:"claimUID"`
	Namespace          string `json:"namespace"`
	AttachmentUID      string `json:"attachmentUID"`
	NodeUID            string `json:"nodeUID"`
	Epoch              int64  `json:"epoch"`
	Pool               string `json:"pool"`
	Device             string `json:"device"`
	SlotEpoch          int64  `json:"slotEpoch"`
	BroadcastDomainUID string `json:"broadcastDomainUID"`
	MAC                string `json:"mac"`
}

type MACLeaseStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Phase              string      `json:"phase,omitempty"`
	Conditions         []Condition `json:"conditions,omitempty"`
	LastFailure        *Failure    `json:"lastFailure,omitempty"`
	Cleanup            *Cleanup    `json:"cleanup,omitempty"`
}
