package v2alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// FabricMode selects the data-plane topology owned by this API profile.
type FabricMode string

const FabricModeNodeLocal FabricMode = "NodeLocal"

// ControlPlaneMode selects the shared-state source for topology intent.
type ControlPlaneMode string

const ControlPlaneModeKubernetes ControlPlaneMode = "Kubernetes"

// EncapsulationMode selects the node-to-node tunnel used by the interconnect.
type EncapsulationMode string

const EncapsulationModeGeneve EncapsulationMode = "Geneve"

// SegmentTopology selects whether a segment has one address domain or a
// disjoint child prefix per participating zone.
type SegmentTopology string

const (
	SegmentTopologyShared        SegmentTopology = "Shared"
	SegmentTopologyNodePartition SegmentTopology = "NodePartitioned"
)

// PodInterfaceMode selects the address length and default routing contract in a
// segment. HostRoute uses /32 and /128 on the workload interface.
type PodInterfaceMode string

const (
	PodInterfaceModeOnLink    PodInterfaceMode = "OnLink"
	PodInterfaceModeHostRoute PodInterfaceMode = "HostRoute"
)

// ZoneLifecycle controls admission of a node-local OVN zone.
type ZoneLifecycle string

const (
	ZoneLifecycleActive   ZoneLifecycle = "Active"
	ZoneLifecycleDraining ZoneLifecycle = "Draining"
)

// SliceLifecycle controls delivery through one segment-zone attachment.
type SliceLifecycle string

const (
	SliceLifecycleActive   SliceLifecycle = "Active"
	SliceLifecycleDraining SliceLifecycle = "Draining"
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=nf
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Mode",type="string",JSONPath=".spec.mode"
// +kubebuilder:printcolumn:name="Encapsulation",type="string",JSONPath=".spec.encapsulation"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type NetworkFabric struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              NetworkFabricSpec   `json:"spec"`
	Status            NetworkFabricStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NetworkFabricList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkFabric `json:"items"`
}

type NetworkFabricSpec struct {
	// Mode is fixed for the lifetime of a fabric.
	// +kubebuilder:validation:Enum=NodeLocal
	Mode FabricMode `json:"mode"`
	// ControlPlane declares that Kubernetes API objects are the shared source of intent.
	// +kubebuilder:validation:Enum=Kubernetes
	ControlPlane ControlPlaneMode `json:"controlPlane"`
	// Encapsulation is used for Transit Switch and router-facing transport links.
	// +kubebuilder:validation:Enum=Geneve
	Encapsulation EncapsulationMode `json:"encapsulation"`
	// NodeSelector limits the nodes that can become local OVN zones.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	// TransportPools are reserved for the router-facing interconnect and never
	// overlap a workload address pool.
	TransportPools AddressPools `json:"transportPools"`
}

type NetworkFabricStatus struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Phase              string             `json:"phase,omitempty"`
	ZoneRefs           []string           `json:"zoneRefs,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=rd
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Fabric",type="string",JSONPath=".spec.fabricRef"
// +kubebuilder:printcolumn:name="Segments",type="integer",JSONPath=".status.segmentCount"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type RoutingDomain struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              RoutingDomainSpec   `json:"spec"`
	Status            RoutingDomainStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RoutingDomainList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RoutingDomain `json:"items"`
}

type RoutingDomainSpec struct {
	FabricRef string `json:"fabricRef"`
	// DefaultSegmentRef identifies the segment used when an attachment omits a segment.
	// +optional
	DefaultSegmentRef string `json:"defaultSegmentRef,omitempty"`
	// AllowInterSegmentTraffic controls whether connected segments may route to each other.
	AllowInterSegmentTraffic bool `json:"allowInterSegmentTraffic"`
}

type RoutingDomainStatus struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Phase              string             `json:"phase,omitempty"`
	SegmentCount       int32              `json:"segmentCount,omitempty"`
	LocalRouterCount   int32              `json:"localRouterCount,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=ns
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Domain",type="string",JSONPath=".spec.routingDomainRef"
// +kubebuilder:printcolumn:name="Topology",type="string",JSONPath=".spec.topology"
// +kubebuilder:printcolumn:name="PodInterface",type="string",JSONPath=".spec.podInterface"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type NetworkSegment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              NetworkSegmentSpec   `json:"spec"`
	Status            NetworkSegmentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NetworkSegmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkSegment `json:"items"`
}

type NetworkSegmentSpec struct {
	RoutingDomainRef string `json:"routingDomainRef"`
	// +kubebuilder:validation:Enum=Shared;NodePartitioned
	Topology SegmentTopology `json:"topology"`
	// +kubebuilder:validation:Enum=OnLink;HostRoute
	PodInterface PodInterfaceMode `json:"podInterface"`
	// AddressPools is the allocation source. NodePartitioned segments derive one
	// disjoint child prefix per admitted zone from these pools.
	AddressPools AddressPools `json:"addressPools"`
	// ChildPrefixLengths is required for NodePartitioned and must be empty for Shared.
	// +optional
	ChildPrefixLengths *PrefixLengths `json:"childPrefixLengths,omitempty"`
	// NodeSelector limits which zones may receive a slice for this segment.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	// GatewayPolicy gives each admitted zone an independent LRP address and MAC.
	GatewayPolicy GatewayPolicy `json:"gatewayPolicy"`
}

type NetworkSegmentStatus struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Phase              string             `json:"phase,omitempty"`
	SliceCount         int32              `json:"sliceCount,omitempty"`
	ReadySliceCount    int32              `json:"readySliceCount,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=oz
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Node",type="string",JSONPath=".spec.nodeName"
// +kubebuilder:printcolumn:name="Lifecycle",type="string",JSONPath=".spec.lifecycle"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type OvnZone struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              OvnZoneSpec   `json:"spec"`
	Status            OvnZoneStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type OvnZoneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OvnZone `json:"items"`
}

type OvnZoneSpec struct {
	FabricRef string `json:"fabricRef"`
	NodeName  string `json:"nodeName"`
	// Node UID fences a replacement node from the old zone incarnation.
	NodeUID string `json:"nodeUID"`
	// +kubebuilder:validation:Enum=Active;Draining
	Lifecycle ZoneLifecycle `json:"lifecycle"`
}

type OvnZoneStatus struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Phase              string             `json:"phase,omitempty"`
	Incarnation        string             `json:"incarnation,omitempty"`
	ChassisID          string             `json:"chassisID,omitempty"`
	VtepIPv4           string             `json:"vtepIPv4,omitempty"`
	VtepIPv6           string             `json:"vtepIPv6,omitempty"`
	LocalNBEndpoint    string             `json:"localNBEndpoint,omitempty"`
	LocalSBEndpoint    string             `json:"localSBEndpoint,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=ss
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Segment",type="string",JSONPath=".spec.segmentRef"
// +kubebuilder:printcolumn:name="Zone",type="string",JSONPath=".spec.zoneRef"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type SegmentSlice struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              SegmentSliceSpec   `json:"spec"`
	Status            SegmentSliceStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SegmentSliceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SegmentSlice `json:"items"`
}

type SegmentSliceSpec struct {
	SegmentRef string `json:"segmentRef"`
	ZoneRef    string `json:"zoneRef"`
	// Prefixes is empty for a Shared segment and contains the allocated child
	// prefix for a NodePartitioned segment.
	Prefixes AddressPools   `json:"prefixes"`
	Gateway  GatewayAddress `json:"gateway"`
	// +kubebuilder:validation:Enum=Active;Draining
	Lifecycle SliceLifecycle `json:"lifecycle"`
}

type SegmentSliceStatus struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Phase              string             `json:"phase,omitempty"`
	AppliedRevision    string             `json:"appliedRevision,omitempty"`
	LocalSwitchName    string             `json:"localSwitchName,omitempty"`
	LocalRouterName    string             `json:"localRouterName,omitempty"`
	TransitSwitchName  string             `json:"transitSwitchName,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

type AddressPools struct {
	// +kubebuilder:validation:Format=cidr
	IPv4CIDR string `json:"ipv4CIDR,omitempty"`
	// +kubebuilder:validation:Format=cidr
	IPv6CIDR string `json:"ipv6CIDR,omitempty"`
}

type PrefixLengths struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=32
	IPv4 int32 `json:"ipv4"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=128
	IPv6 int32 `json:"ipv6"`
}

type GatewayPolicy struct {
	// +kubebuilder:validation:Enum=PerZone
	Mode string `json:"mode"`
}

type GatewayAddress struct {
	// +kubebuilder:validation:Format=ipv4
	IPv4 string `json:"ipv4,omitempty"`
	// +kubebuilder:validation:Format=ipv6
	IPv6 string `json:"ipv6,omitempty"`
	MAC  string `json:"mac"`
}
