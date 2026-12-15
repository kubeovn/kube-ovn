package v1

import (
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/internal"
)

const (
	ProtocolIPv4 = "IPv4"
	ProtocolIPv6 = "IPv6"
	ProtocolDual = "Dual"
	// ProtocolMac identifies a "mac-only" subnet: an underlay subnet created
	// without a CIDR (BYO-DHCP / external DHCP) that allocates only a MAC address
	// per pod NIC. The guest obtains its IP from an external DHCP server.
	ProtocolMac = "Mac"
)

const (
	GWDistributedType = "distributed"
	GWCentralizedType = "centralized"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type SubnetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []Subnet `json:"items"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient:nonNamespaced
// +kubebuilder:resource:scope="Cluster",shortName="subnet",path="subnets"
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Provider",type="string",JSONPath=".spec.provider"
// +kubebuilder:printcolumn:name="Vpc",type="string",JSONPath=".spec.vpc"
// +kubebuilder:printcolumn:name="Vlan",type="string",JSONPath=".spec.vlan"
// +kubebuilder:printcolumn:name="Protocol",type="string",JSONPath=".spec.protocol"
// +kubebuilder:printcolumn:name="CIDR",type="string",JSONPath=".spec.cidrBlock"
// +kubebuilder:printcolumn:name="Private",type="boolean",JSONPath=".spec.private"
// +kubebuilder:printcolumn:name="NAT",type="boolean",JSONPath=".spec.natOutgoing"
// +kubebuilder:printcolumn:name="Default",type="boolean",JSONPath=".spec.default"
// +kubebuilder:printcolumn:name="GatewayType",type="string",JSONPath=".spec.gatewayType"
// +kubebuilder:printcolumn:name="V4Used",type="number",JSONPath=".status.v4usingIPs"
// +kubebuilder:printcolumn:name="V4Available",type="number",JSONPath=".status.v4availableIPs"
// +kubebuilder:printcolumn:name="V6Used",type="number",JSONPath=".status.v6usingIPs"
// +kubebuilder:printcolumn:name="V6Available",type="number",JSONPath=".status.v6availableIPs"
// +kubebuilder:printcolumn:name="ExcludeIPs",type="string",JSONPath=".spec.excludeIps"
// +kubebuilder:printcolumn:name="U2OInterconnectionIP",type="string",JSONPath=".status.u2oInterconnectionIP"
type Subnet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   SubnetSpec   `json:"spec"`
	Status SubnetStatus `json:"status"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.externalLBInterface) || size(self.externalLBInterface) == 0 || ((has(self.enableExternalLBAddress) && self.enableExternalLBAddress) && (has(self.vlan) && size(self.vlan) > 0) && (has(self.cidrBlock) && size(self.cidrBlock) > 0) && (!has(self.protocol) || size(self.protocol) == 0 || self.protocol in ['IPv4', 'IPv6', 'Dual']))",message="externalLBInterface requires enableExternalLBAddress and an IPv4, IPv6, or dual-stack underlay subnet"
// +kubebuilder:validation:XValidation:rule="!has(self.externalLBInterface) || size(self.externalLBInterface) == 0 || (!has(self.provider) || size(self.provider) == 0 || self.provider == 'ovn' || (self.provider.split('.').size() == 3 && self.provider.split('.')[2] == 'ovn'))",message="externalLBInterface requires an OVN provider"
// +kubebuilder:validation:XValidation:rule="!has(self.externalLBInterface) || size(self.externalLBInterface) == 0 || ((!has(self.routed) || !self.routed) && (!has(self.logicalGateway) || !self.logicalGateway) && (!has(self.u2oInterconnection) || !self.u2oInterconnection) && (!has(self.enableLb) || self.enableLb))",message="externalLBInterface is incompatible with routed mode, logicalGateway, u2oInterconnection, or disabled enableLb"
type SubnetSpec struct {
	// Whether this is the default subnet.
	Default bool `json:"default"`
	// VPC name for the subnet. Immutable after creation.
	Vpc string `json:"vpc,omitempty"`
	// Network protocol (IPv4, IPv6, Dual, or Mac). When unset, the controller derives it from the subnet.
	// +kubebuilder:validation:Enum="";IPv4;IPv6;Dual;Mac
	Protocol string `json:"protocol,omitempty"`
	// List of namespaces associated with this subnet.
	Namespaces []string `json:"namespaces,omitempty"`
	// CIDR block for the subnet. Immutable after creation.
	CIDRBlock string `json:"cidrBlock,omitempty"`
	// Gateway IP address for the subnet.
	Gateway string `json:"gateway,omitempty"`
	// IP addresses to exclude from allocation.
	ExcludeIps []string `json:"excludeIps,omitempty"`
	// Provider network name.
	Provider string `json:"provider,omitempty"`

	// Gateway type (distributed or centralized).
	GatewayType string `json:"gatewayType,omitempty"`
	// Gateway node(s) for centralized gateway type.
	GatewayNode string `json:"gatewayNode"`
	// Selectors to choose gateway nodes.
	GatewayNodeSelectors []metav1.LabelSelector `json:"gatewayNodeSelectors,omitempty"`
	// Enable NAT outgoing for the subnet.
	NatOutgoing bool `json:"natOutgoing"`

	// External egress gateway IPs.
	ExternalEgressGateway string `json:"externalEgressGateway,omitempty"`
	// Policy routing priority.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=32765
	PolicyRoutingPriority uint32 `json:"policyRoutingPriority,omitempty"`
	// Policy routing table ID.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2147483647
	// +kubebuilder:validation:XValidation:rule="!(self in [252, 253, 254, 255])",message="Policy routing table IDs 252 through 255 are reserved"
	PolicyRoutingTableID uint32 `json:"policyRoutingTableID,omitempty"`
	// MTU for pods in this subnet. Zero uses the default.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:validation:XValidation:rule="self == 0 || self >= 68",message="MTU must be 0 or at least 68"
	Mtu uint32 `json:"mtu,omitempty"`

	// Whether the subnet is private.
	Private bool `json:"private"`
	// Routed configures pods with /32 (IPv4) or /128 (IPv6) addresses and
	// on-link routes to the gateway. Same-subnet traffic is forced through the
	// OVN logical router instead of direct L2. Requires an OVN logical router
	// port (overlay, or underlay with logicalGateway / u2oInterconnection).
	// Existing pods must be recreated after enabling or disabling this field.
	Routed bool `json:"routed,omitempty"`
	// Allowed subnets for east-west traffic.
	AllowSubnets []string `json:"allowSubnets,omitempty"`

	// VLAN ID or provider network name.
	Vlan string `json:"vlan,omitempty"`
	// Virtual IP addresses for the subnet.
	Vips []string `json:"vips,omitempty"`

	// Enable logical gateway.
	LogicalGateway bool `json:"logicalGateway,omitempty"`
	// Disable gateway readiness check.
	DisableGatewayCheck bool `json:"disableGatewayCheck,omitempty"`
	// Disable interconnection for the subnet.
	DisableInterConnection bool `json:"disableInterConnection,omitempty"`

	// Enable DHCP for the subnet.
	EnableDHCP bool `json:"enableDHCP,omitempty"`
	// DHCPv4 options UUID.
	DHCPv4Options string `json:"dhcpV4Options,omitempty"`
	// DHCPv6 options UUID.
	DHCPv6Options string `json:"dhcpV6Options,omitempty"`

	// Enable IPv6 Router Advertisement.
	EnableIPv6RA bool `json:"enableIPv6RA,omitempty"`
	// IPv6 RA configuration options.
	IPv6RAConfigs string `json:"ipv6RAConfigs,omitempty"`

	// ACL rules for the subnet.
	Acls []ACL `json:"acls,omitempty"`
	// Allow east-west traffic across subnets.
	AllowEWTraffic bool `json:"allowEWTraffic,omitempty"`

	// NAT outgoing policy rules.
	NatOutgoingPolicyRules []NatOutgoingPolicyRule `json:"natOutgoingPolicyRules,omitempty"`

	// Underlay to overlay interconnection IP.
	U2OInterconnectionIP string `json:"u2oInterconnectionIP,omitempty"`
	// Enable underlay to overlay interconnection.
	U2OInterconnection bool `json:"u2oInterconnection,omitempty"`
	// Feature configurations for underlay to overlay interconnection.
	U2OFeatures U2OFeatures `json:"u2oFeatures,omitempty"`
	// Enable LoadBalancer on this subnet.
	EnableLb *bool `json:"enableLb,omitempty"`
	// Enable ECMP for centralized gateway.
	EnableEcmp bool `json:"enableEcmp,omitempty"`
	// Enable multicast snoop.
	EnableMulticastSnoop bool `json:"enableMulticastSnoop,omitempty"`
	// Enable external LB address support.
	EnableExternalLBAddress bool `json:"enableExternalLBAddress,omitempty"`
	// ExternalLBInterface creates an addressless internal interface for ARP
	// and IPv6 Neighbor Discovery on eligible nodes for external L2
	// LoadBalancer speakers. Requires an IP underlay subnet with
	// enableExternalLBAddress and no logical gateway.
	// +optional
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^$|^[a-zA-Z0-9][a-zA-Z0-9_-]{0,14}$`
	// +kubebuilder:validation:XValidation:rule="self == '' || !(self in ['lo', 'br-int', 'ovn0'])",message="externalLBInterface must not be a reserved interface name"
	ExternalLBInterface string `json:"externalLBInterface,omitempty"`

	// Route table associated with the subnet.
	RouteTable string `json:"routeTable,omitempty"`
	// Namespace label selectors to associate with this subnet.
	NamespaceSelectors []metav1.LabelSelector `json:"namespaceSelectors,omitempty"`
	// Node network name for underlay.
	NodeNetwork string `json:"nodeNetwork,omitempty"`
}

type U2OFeatures struct {
	// OverlayOnlyRouting controls whether only overlay CIDRs use U2O routing.
	OverlayOnlyRouting bool `json:"overlayOnlyRouting,omitempty"`
}

type ACL struct {
	// +kubebuilder:validation:Enum=from-lport;to-lport
	Direction string `json:"direction,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=32767
	Priority int    `json:"priority,omitempty"`
	Match    string `json:"match,omitempty"`
	// +kubebuilder:validation:Enum=allow-related;allow-stateless;allow;drop;reject;pass
	Action string `json:"action,omitempty"`
}

type NatOutgoingPolicyRule struct {
	Match NatOutGoingPolicyMatch `json:"match"`
	// +kubebuilder:validation:Enum=nat;forward
	Action string `json:"action"`
}

type NatOutGoingPolicyMatch struct {
	SrcIPs string `json:"srcIPs,omitempty"`
	DstIPs string `json:"dstIPs,omitempty"`
}

type NatOutgoingPolicyRuleStatus struct {
	RuleID                string `json:"ruleID"`
	NatOutgoingPolicyRule `json:",inline"`
}
type SubnetStatus struct {
	// Conditions represents the latest state of the object
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	V4AvailableIPs     internal.BigInt `json:"v4availableIPs"`
	V4AvailableIPRange string          `json:"v4availableIPrange"`
	V4UsingIPs         internal.BigInt `json:"v4usingIPs"`
	V4UsingIPRange     string          `json:"v4usingIPrange"`
	V6AvailableIPs     internal.BigInt `json:"v6availableIPs"`
	V6AvailableIPRange string          `json:"v6availableIPrange"`
	V6UsingIPs         internal.BigInt `json:"v6usingIPs"`
	V6UsingIPRange     string          `json:"v6usingIPrange"`
	ActivateGateway    string          `json:"activateGateway"`
	DHCPv4OptionsUUID  string          `json:"dhcpV4OptionsUUID"`
	DHCPv6OptionsUUID  string          `json:"dhcpV6OptionsUUID"`
	// GatewayMAC is the mac address of the subnet's logical router port, recorded so
	// the validating webhook can independently verify a switch_lb_rule vip mac repair
	// (see pkg/webhook/vip.go) without needing access to the controller's in-memory IPAM.
	GatewayMAC string `json:"gatewayMAC,omitempty"`
	// Underlay to overlay interconnection IP.
	U2OInterconnectionIP  string `json:"u2oInterconnectionIP"`
	U2OInterconnectionMAC string `json:"u2oInterconnectionMAC"`
	U2OInterconnectionVPC string `json:"u2oInterconnectionVPC"`
	// NAT outgoing policy rules.
	NatOutgoingPolicyRules []NatOutgoingPolicyRuleStatus `json:"natOutgoingPolicyRules"`
	McastQuerierIP         string                        `json:"mcastQuerierIP"`
	McastQuerierMAC        string                        `json:"mcastQuerierMAC"`
}

func (s *SubnetStatus) addCondition(ctype ConditionType, status corev1.ConditionStatus, reason, message string) {
	now := metav1.Now()
	c := &Condition{
		Type:               ctype,
		LastUpdateTime:     now,
		LastTransitionTime: now,
		Status:             status,
		Reason:             reason,
		Message:            message,
	}
	s.Conditions = append(s.Conditions, *c)
}

// setConditionValue updates or creates a new condition
func (s *SubnetStatus) setConditionValue(ctype ConditionType, status corev1.ConditionStatus, reason, message string) {
	var c *Condition
	for i := range s.Conditions {
		if s.Conditions[i].Type == ctype {
			c = &s.Conditions[i]
		}
	}
	if c == nil {
		s.addCondition(ctype, status, reason, message)
	} else {
		// check message ?
		if c.Status == status && c.Reason == reason && c.Message == message {
			return
		}
		now := metav1.Now()
		c.LastUpdateTime = now
		if c.Status != status {
			c.LastTransitionTime = now
		}
		c.Status = status
		c.Reason = reason
		c.Message = message
	}
}

// RemoveCondition removes the condition with the provided type.
func (s *SubnetStatus) RemoveCondition(ctype ConditionType) {
	for i, c := range s.Conditions {
		if c.Type == ctype {
			s.Conditions[i] = s.Conditions[len(s.Conditions)-1]
			s.Conditions = s.Conditions[:len(s.Conditions)-1]
			break
		}
	}
}

// GetCondition get existing condition
func (s *SubnetStatus) GetCondition(ctype ConditionType) *Condition {
	for i := range s.Conditions {
		if s.Conditions[i].Type == ctype {
			return &s.Conditions[i]
		}
	}
	return nil
}

// IsConditionTrue - if condition is true
func (s *SubnetStatus) IsConditionTrue(ctype ConditionType) bool {
	if c := s.GetCondition(ctype); c != nil {
		return c.Status == corev1.ConditionTrue
	}
	return false
}

// IsReady returns true if ready condition is set
func (s *SubnetStatus) IsReady() bool { return s.IsConditionTrue(Ready) }

// IsNotReady returns true if ready condition is set
func (s *SubnetStatus) IsNotReady() bool { return !s.IsConditionTrue(Ready) }

// IsValidated returns true if ready condition is set
func (s *SubnetStatus) IsValidated() bool { return s.IsConditionTrue(Validated) }

// IsNotValidated returns true if ready condition is set
func (s *SubnetStatus) IsNotValidated() bool { return !s.IsConditionTrue(Validated) }

// ConditionReason - return condition reason
func (s *SubnetStatus) ConditionReason(ctype ConditionType) string {
	if c := s.GetCondition(ctype); c != nil {
		return c.Reason
	}
	return ""
}

// Ready - shortcut to set ready condition to true
func (s *SubnetStatus) Ready(reason, message string) {
	s.SetCondition(Ready, reason, message)
}

// NotReady - shortcut to set ready condition to false
func (s *SubnetStatus) NotReady(reason, message string) {
	s.ClearCondition(Ready, reason, message)
}

// Validated - shortcut to set validated condition to true
func (s *SubnetStatus) Validated(reason, message string) {
	s.SetCondition(Validated, reason, message)
}

// NotValidated - shortcut to set validated condition to false
func (s *SubnetStatus) NotValidated(reason, message string) {
	s.ClearCondition(Validated, reason, message)
}

// SetError - shortcut to set error condition
func (s *SubnetStatus) SetError(reason, message string) {
	s.SetCondition(Error, reason, message)
}

// ClearError - shortcut to set error condition
func (s *SubnetStatus) ClearError() {
	s.ClearCondition(Error, "NoError", "No error seen")
}

// EnsureCondition useful for adding default conditions
func (s *SubnetStatus) EnsureCondition(ctype ConditionType) {
	if c := s.GetCondition(ctype); c != nil {
		return
	}
	s.addCondition(ctype, corev1.ConditionUnknown, ReasonInit, "Not Observed")
}

// EnsureStandardConditions - helper to inject standard conditions
func (s *SubnetStatus) EnsureStandardConditions() {
	s.EnsureCondition(Ready)
	s.EnsureCondition(Validated)
	s.EnsureCondition(Error)
}

// ClearCondition updates or creates a new condition
func (s *SubnetStatus) ClearCondition(ctype ConditionType, reason, message string) {
	s.setConditionValue(ctype, corev1.ConditionFalse, reason, message)
}

// SetCondition updates or creates a new condition
func (s *SubnetStatus) SetCondition(ctype ConditionType, reason, message string) {
	s.setConditionValue(ctype, corev1.ConditionTrue, reason, message)
}

// RemoveAllConditions updates or creates a new condition
func (s *SubnetStatus) RemoveAllConditions() {
	s.Conditions = []Condition{}
}

// ClearAllConditions updates or creates a new condition
func (s *SubnetStatus) ClearAllConditions() {
	for i := range s.Conditions {
		s.Conditions[i].Status = corev1.ConditionFalse
	}
}

func (s *SubnetStatus) Bytes() ([]byte, error) {
	// {"availableIPs":65527,"usingIPs":9} => {"status": {"availableIPs":65527,"usingIPs":9}}
	bytes, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	newStr := fmt.Sprintf(`{"status": %s}`, string(bytes))
	klog.V(5).Info("status body", newStr)
	return []byte(newStr), nil
}
