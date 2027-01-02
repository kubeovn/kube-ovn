package v1

import (
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
)

type SgRemoteType string

const (
	SgRemoteTypeAddress SgRemoteType = "address"
	SgRemoteTypeSg      SgRemoteType = "securityGroup"
)

type SgProtocol string

const (
	SgProtocolALL  SgProtocol = "all"
	SgProtocolICMP SgProtocol = "icmp"
	SgProtocolTCP  SgProtocol = "tcp"
	SgProtocolUDP  SgProtocol = "udp"
)

// ValidateSgProtocol checks whether a security group protocol is supported.
// An empty protocol retains the historical meaning of all protocols.
func ValidateSgProtocol(protocol SgProtocol) error {
	switch protocol {
	case "", SgProtocolALL, SgProtocolICMP, SgProtocolTCP, SgProtocolUDP:
		return nil
	default:
		return fmt.Errorf("invalid security group protocol %q: must be one of all, icmp, tcp, or udp", protocol)
	}
}

type SgPolicy string

var (
	SgPolicyAllow = SgPolicy(ovnnb.ACLActionAllow)
	SgPolicyDrop  = SgPolicy(ovnnb.ACLActionDrop)
	// Pass ACL processing to next tier
	SgPolicyPass = SgPolicy(ovnnb.ACLActionPass)
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type SecurityGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []SecurityGroup `json:"items"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient:nonNamespaced
// +resourceName=security-groups
// +kubebuilder:resource:scope="Cluster",shortName="sg",path="security-groups",singular="security-group"
// +kubebuilder:subresource:status
type SecurityGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   SecurityGroupSpec   `json:"spec"`
	Status SecurityGroupStatus `json:"status"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.tier) || self.tier == 0 || ((!has(self.ingressRules) || self.ingressRules.all(r, !has(r.policy) || r.policy != 'pass')) && (!has(self.egressRules) || self.egressRules.all(r, !has(r.policy) || r.policy != 'pass')))",message="Policy pass requires a subsequent tier"
type SecurityGroupSpec struct {
	// Ingress traffic rules for the security group
	// Bounded for the per-rule CEL cost estimate.
	// +kubebuilder:validation:MaxItems=65535
	IngressRules []SecurityGroupRule `json:"ingressRules,omitempty"`
	// Egress traffic rules for the security group
	// Bounded for the per-rule CEL cost estimate.
	// +kubebuilder:validation:MaxItems=65535
	EgressRules []SecurityGroupRule `json:"egressRules,omitempty"`
	// Allow traffic between pods in the same security group
	AllowSameGroupTraffic bool `json:"allowSameGroupTraffic,omitempty"`
	// ACL tier to which the rules are added
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	Tier int `json:"tier,omitempty"`
	// Log the traffic of the group's ports that no security group rule allows
	LogDenied bool `json:"logDenied,omitempty"`
	// Maximum number of denied packets logged per second on each node, 0 for no limit
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	LogDeniedRate int `json:"logDeniedRate,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.protocol) || !(self.protocol in ['tcp', 'udp']) || (has(self.portRangeMin) && has(self.portRangeMax) && self.portRangeMin > 0 && self.portRangeMin <= self.portRangeMax)",message="TCP and UDP rules require an ordered portRangeMin and portRangeMax"
// +kubebuilder:validation:XValidation:rule="!has(self.protocol) || !(self.protocol in ['tcp', 'udp']) || !has(self.localAddress) || size(self.localAddress) == 0 || (has(self.sourcePortRangeMin) && has(self.sourcePortRangeMax) && self.sourcePortRangeMin > 0 && self.sourcePortRangeMin <= self.sourcePortRangeMax)",message="TCP and UDP rules with a localAddress require an ordered sourcePortRangeMin and sourcePortRangeMax"
type SecurityGroupRule struct {
	// IP version (IPv4 or IPv6)
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=ipv4;ipv6
	IPVersion string `json:"ipVersion"`
	// Protocol (tcp, udp, icmp, or all)
	// +kubebuilder:validation:Enum="";all;icmp;tcp;udp
	Protocol SgProtocol `json:"protocol,omitempty"`
	// Rule priority (1-16384)
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16384
	Priority int `json:"priority,omitempty"`
	// Type of remote (address for an IP or CIDR, or securityGroup)
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=address;securityGroup
	RemoteType SgRemoteType `json:"remoteType"`
	// Remote address or CIDR
	RemoteAddress string `json:"remoteAddress,omitempty"`
	// Remote security group name
	RemoteSecurityGroup string `json:"remoteSecurityGroup,omitempty"`
	// Start of port range (1-65535)
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	PortRangeMin int `json:"portRangeMin,omitempty"`
	// End of port range (1-65535)
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	PortRangeMax int `json:"portRangeMax,omitempty"`
	// Local address or CIDR
	LocalAddress string `json:"localAddress,omitempty"`
	// Start of source port range (1-65535)
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	SourcePortRangeMin int `json:"sourcePortRangeMin,omitempty"`
	// End of source port range (1-65535)
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	SourcePortRangeMax int `json:"sourcePortRangeMax,omitempty"`
	// Policy action (allow, pass or deny)
	Policy SgPolicy `json:"policy"`
}

type SecurityGroupStatus struct {
	// OVN port group name
	PortGroup string `json:"portGroup"`
	// Current allow same group traffic setting
	AllowSameGroupTraffic bool `json:"allowSameGroupTraffic"`
	// MD5 hash of ingress rules
	IngressMd5 string `json:"ingressMd5"`
	// MD5 hash of egress rules
	EgressMd5 string `json:"egressMd5"`
	// Last ingress sync success status
	IngressLastSyncSuccess bool `json:"ingressLastSyncSuccess"`
	// Last egress sync success status
	EgressLastSyncSuccess bool `json:"egressLastSyncSuccess"`
}

func (s *SecurityGroupStatus) Bytes() ([]byte, error) {
	bytes, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	newStr := fmt.Sprintf(`{"status": %s}`, string(bytes))
	klog.V(5).Info("status body", newStr)
	return []byte(newStr), nil
}
