package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type SwitchLBRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []SwitchLBRule `json:"items"`
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient:nonNamespaced
// +resourceName=switch-lb-rules
// +kubebuilder:resource:scope="Cluster",shortName="slr",path="switch-lb-rules",singular="switch-lb-rule"
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="vip",type="string",JSONPath=".spec.vip"
// +kubebuilder:printcolumn:name="port(s)",type="string",JSONPath=".status.ports"
// +kubebuilder:printcolumn:name="service",type="string",JSONPath=".status.service"
// +kubebuilder:printcolumn:name="age",type="date",JSONPath=".metadata.creationTimestamp"
type SwitchLBRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`

	Spec   SwitchLBRuleSpec   `json:"spec"`
	Status SwitchLBRuleStatus `json:"status"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.endpoints) || size(self.endpoints) == 0 || !has(self.ports) || self.ports.all(p, has(p.targetPort) && p.targetPort > 0)",message="targetPort must be specified for all ports when using static endpoints"
type SwitchLBRuleSpec struct {
	Vip             string   `json:"vip"`
	Namespace       string   `json:"namespace"`
	Selector        []string `json:"selector"`
	Endpoints       []string `json:"endpoints"`
	SessionAffinity string   `json:"sessionAffinity,omitempty"`
	// Bounded for the static endpoint CEL rule.
	// +kubebuilder:validation:MaxItems=200000
	Ports []SwitchLBRulePort `json:"ports"`
	// Health check options of the OVN load balancer health check created for the rule VIP
	// +optional
	HealthCheck *LBRuleHealthCheck `json:"healthCheck,omitempty"`
}

// LBRuleHealthCheck configures the OVN load balancer health check of a SwitchLBRule or RouterLBRule
type LBRuleHealthCheck struct {
	// Interval in seconds between two health checks
	// +kubebuilder:default=5
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	Interval int32 `json:"interval,omitempty"`
	// Timeout in seconds of a health check
	// +kubebuilder:default=20
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	Timeout int32 `json:"timeout,omitempty"`
	// Number of successful checks after which a backend is considered online
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	SuccessCount int32 `json:"successCount,omitempty"`
	// Number of failed checks after which a backend is considered offline
	// +kubebuilder:default=3
	// +kubebuilder:validation:Minimum=1
	FailureCount int32 `json:"failureCount,omitempty"`
}

type SwitchLBRulePort struct {
	// Port name
	Name string `json:"name"`
	// Service port number (1-65535)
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

type SwitchLBRuleStatus struct {
	// Conditions represents the latest state of the object
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	Conditions []Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Configured ports
	Ports string `json:"ports" patchStrategy:"merge"`
	// Associated service name
	Service string `json:"service" patchStrategy:"merge"`
}
