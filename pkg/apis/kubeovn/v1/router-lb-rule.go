package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type RouterLBRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []RouterLBRule `json:"items"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient:nonNamespaced
// +resourceName=router-lb-rules
// +kubebuilder:resource:scope="Cluster",shortName="rlr",path="router-lb-rules",singular="router-lb-rule"
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="ovnEip",type="string",JSONPath=".spec.ovnEip"
// +kubebuilder:printcolumn:name="vpc",type="string",JSONPath=".spec.vpc"
// +kubebuilder:printcolumn:name="port(s)",type="string",JSONPath=".status.ports"
// +kubebuilder:printcolumn:name="service",type="string",JSONPath=".status.service"
// +kubebuilder:printcolumn:name="age",type="date",JSONPath=".metadata.creationTimestamp"
type RouterLBRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   RouterLBRuleSpec   `json:"spec"`
	Status RouterLBRuleStatus `json:"status"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.endpoints) || size(self.endpoints) == 0 || !has(self.ports) || self.ports.all(p, has(p.targetPort) && p.targetPort > 0)",message="targetPort must be specified for all ports when using static endpoints"
type RouterLBRuleSpec struct {
	OvnEip          string   `json:"ovnEip"`
	Vpc             string   `json:"vpc"`
	Namespace       string   `json:"namespace"`
	Selector        []string `json:"selector"`
	Endpoints       []string `json:"endpoints"`
	SessionAffinity string   `json:"sessionAffinity,omitempty"`
	// Bounded for the static endpoint CEL rule.
	// +kubebuilder:validation:MaxItems=200000
	Ports []RouterLBRulePort `json:"ports"`
	// Health check options of the OVN load balancer health check created for the rule VIPs
	// +optional
	HealthCheck *LBRuleHealthCheck `json:"healthCheck,omitempty"`
	// CIDRs allowed to reach the VIP through the external subnet. Empty allows every source.
	// +optional
	// +kubebuilder:validation:MaxItems=256
	SourceRanges []string `json:"sourceRanges,omitempty"`
}

type RouterLBRulePort struct {
	Name string `json:"name"`
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// Target port number (1-65535). Zero uses the service port for selector-based backends.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=65535
	TargetPort int32 `json:"targetPort,omitempty"`
	// Protocol (TCP, UDP or SCTP). Empty defaults to TCP.
	// +kubebuilder:validation:Enum="";TCP;UDP;SCTP
	Protocol string `json:"protocol"`
}

type RouterLBRuleStatus struct {
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	Ports   string `json:"ports" patchStrategy:"merge"`
	Service string `json:"service" patchStrategy:"merge"`
}
