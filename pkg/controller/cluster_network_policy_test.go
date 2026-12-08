package controller

import (
	"testing"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/network-policy-api/apis/v1alpha2"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestGetCnpPortGroupName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cnp    *v1alpha2.ClusterNetworkPolicy
		result string
	}{
		{
			name: "basic",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Name: "test",
			},
			result: "test",
		},
		{
			name: "dash",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Name: "test-123",
			},
			result: "test.123",
		},
		{
			name: "starts with integer and has dash",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Name: "123-test",
			},
			result: "cnp123.test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getCnpPortGroupName(tt.cnp)
			require.Equal(t, tt.result, result)
		})
	}
}

func TestShouldUpdateCnpPortGroup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		oldCnp *v1alpha2.ClusterNetworkPolicy
		newCnp *v1alpha2.ClusterNetworkPolicy
		result bool
	}{
		{
			name:   "no change",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{},
			newCnp: &v1alpha2.ClusterNetworkPolicy{},
			result: false,
		},
		{
			name: "subject changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Subject: v1alpha2.ClusterNetworkPolicySubject{
						Namespaces: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"label1": "value",
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Subject: v1alpha2.ClusterNetworkPolicySubject{
						Namespaces: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"label1": "value",
								"label2": "value",
							},
						},
					},
				},
			},
			result: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shouldUpdateCnpPortGroup(tt.oldCnp, tt.newCnp)
			require.Equal(t, tt.result, result)
		})
	}
}

func TestGetCnpAddressSetsToUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		oldCnp  *v1alpha2.ClusterNetworkPolicy
		newCnp  *v1alpha2.ClusterNetworkPolicy
		ingress bool
		egress  bool
	}{
		{
			name:    "no change",
			oldCnp:  &v1alpha2.ClusterNetworkPolicy{},
			newCnp:  &v1alpha2.ClusterNetworkPolicy{},
			ingress: false,
			egress:  false,
		},
		{
			name: "changed ingress peer",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "test",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label1": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "test",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label2": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			ingress: true,
			egress:  false,
		},
		{
			name: "changed ingress name",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "test",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label1": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "changed",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label2": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			ingress: true,
			egress:  false,
		},
		{
			name: "changed egress peer",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label1": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label2": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			ingress: false,
			egress:  true,
		},
		{
			name: "changed egress name",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label1": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "changed",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label2": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			ingress: false,
			egress:  true,
		},
		{
			name: "changed ingress/egress",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "test1",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label1": "value",
										},
									},
								},
							},
						},
					},
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test2",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label2": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "test3",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label3": "value",
										},
									},
								},
							},
						},
					},
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test4",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Namespaces: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"label4": "value",
										},
									},
								},
							},
						},
					},
				},
			},
			ingress: true,
			egress:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ingressChanged, egressChanged := getCnpAddressSetsToUpdate(tt.oldCnp, tt.newCnp)
			require.Equal(t, tt.ingress, !isCnpRulesArrayEmpty(ingressChanged))
			require.Equal(t, tt.egress, !isCnpRulesArrayEmpty(egressChanged))
		})
	}
}

func TestShouldRecreateCnpACLs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		oldCnp *v1alpha2.ClusterNetworkPolicy
		newCnp *v1alpha2.ClusterNetworkPolicy
		result bool
	}{
		{
			name:   "no change",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{},
			newCnp: &v1alpha2.ClusterNetworkPolicy{},
			result: false,
		},
		{
			name: "tier changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier: v1alpha2.BaselineTier,
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier: v1alpha2.AdminTier,
				},
			},
			result: true,
		},
		{
			name: "priority changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: 1,
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: 2,
				},
			},
			result: true,
		},
		{
			name: "logging changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Annotations: map[string]string{
					util.ACLActionsLogAnnotation: "true",
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Annotations: map[string]string{
					util.ACLActionsLogAnnotation: "false",
				},
			},
			result: true,
		},
		{
			name: "ingress count changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name:   "test1",
							Action: "test1",
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name:   "test1",
							Action: "test1",
						},
						{
							Name:   "test2",
							Action: "test2",
						},
					},
				},
			},
			result: true,
		},
		{
			name: "egress count changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name:   "test1",
							Action: "test1",
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name:   "test1",
							Action: "test1",
						},
						{
							Name:   "test2",
							Action: "test2",
						},
					},
				},
			},
			result: true,
		},
		{
			name: "ingress action changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Action: v1alpha2.ClusterNetworkPolicyRuleActionDeny,
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Action: v1alpha2.ClusterNetworkPolicyRuleActionAccept,
						},
					},
				},
			},
			result: true,
		},
		{
			name: "egress action changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Action: v1alpha2.ClusterNetworkPolicyRuleActionDeny,
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Action: v1alpha2.ClusterNetworkPolicyRuleActionAccept,
						},
					},
				},
			},
			result: true,
		},
		{
			name: "ingress port changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Ports: &[]v1alpha2.ClusterNetworkPolicyPort{
								{
									PortNumber: &v1alpha2.Port{
										Protocol: "TCP",
										Port:     1000,
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Ports: &[]v1alpha2.ClusterNetworkPolicyPort{
								{
									PortNumber: &v1alpha2.Port{
										Protocol: "TCP",
										Port:     2000,
									},
								},
							},
						},
					},
				},
			},
			result: true,
		},
		{
			name: "egress port changed",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Ports: &[]v1alpha2.ClusterNetworkPolicyPort{
								{
									PortNumber: &v1alpha2.Port{
										Protocol: "TCP",
										Port:     1000,
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Ports: &[]v1alpha2.ClusterNetworkPolicyPort{
								{
									PortNumber: &v1alpha2.Port{
										Protocol: "TCP",
										Port:     2000,
									},
								},
							},
						},
					},
				},
			},
			result: true,
		},
		{
			name: "no change",
			oldCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: 1000,
				},
			},
			newCnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: 1000,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := shouldRecreateCnpACLs(tt.oldCnp, tt.newCnp)
			require.Equal(t, tt.result, result)
		})
	}
}

func TestGetCnpPriorityMap(t *testing.T) {
	t.Parallel()

	ctrl := &Controller{anpPrioNameMap: map[int32]string{10: "admin"}, bnpPrioNameMap: map[int32]string{10: "baseline"}}
	admin, err := ctrl.getCnpPriorityMap(v1alpha2.AdminTier)
	require.NoError(t, err)
	require.Equal(t, ctrl.anpPrioNameMap, admin)
	baseline, err := ctrl.getCnpPriorityMap(v1alpha2.BaselineTier)
	require.NoError(t, err)
	require.Equal(t, ctrl.bnpPrioNameMap, baseline)
	_, err = ctrl.getCnpPriorityMap("unknown")
	require.Error(t, err)
}

func TestValidateCnpConfig(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController

	var tooBigIngressList []v1alpha2.ClusterNetworkPolicyIngressRule
	for range util.CnpMaxRules + 1 {
		tooBigIngressList = append(tooBigIngressList, v1alpha2.ClusterNetworkPolicyIngressRule{Name: "test"})
	}

	var tooBigEgressList []v1alpha2.ClusterNetworkPolicyEgressRule
	for range util.CnpMaxRules + 1 {
		tooBigEgressList = append(tooBigEgressList, v1alpha2.ClusterNetworkPolicyEgressRule{Name: "test"})
	}

	var tooManyDomains []v1alpha2.DomainName
	for range util.CnpMaxNetworks + 1 {
		tooManyDomains = append(tooManyDomains, "kube-ovn.io")
	}

	var tooManyNetworks []v1alpha2.CIDR
	for range util.CnpMaxNetworks + 1 {
		tooManyNetworks = append(tooManyNetworks, "10.0.0.0/24")
	}

	tests := []struct {
		name        string
		priorityMap map[int32]string
		cnp         *v1alpha2.ClusterNetworkPolicy
		error       bool
	}{
		{
			name:        "no egress rule",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 99,
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "test",
						},
					},
				},
			},
			error: false,
		},
		{
			name:        "no ingress rule",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 99,
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
						},
					},
				},
			},
			error: false,
		},
		{
			name:        "no ingress or egress rule",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 99,
				},
			},
			error: false,
		},
		{
			name:        "too many ingress rules",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 99,
					Ingress:  tooBigIngressList,
				},
			},
			error: true,
		},
		{
			name:        "too many egress rules",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 99,
					Egress:   tooBigEgressList,
				},
			},
			error: true,
		},
		{
			name:        "too many egress/ingress rules",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 99,
					Ingress:  tooBigIngressList,
					Egress:   tooBigEgressList,
				},
			},
			error: true,
		},
		{
			name:        "just enough egress/ingress rules",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 99,
					Ingress:  tooBigIngressList[:util.CnpMaxRules], // We have one too much, remove it
					Egress:   tooBigEgressList[:util.CnpMaxRules],  // We have one too much, remove it
				},
			},
			error: false,
		},
		{
			name:        "priority error",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 1000,
				},
			},
			error: true,
		},
		{
			name:        "domain and networks error",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier: v1alpha2.BaselineTier,
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: tooManyDomains,
									Networks:    tooManyNetworks,
								},
							},
						},
					},
				},
			},
			error: true,
		},
		{
			name:        "baseline priority conflict",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.BaselineTier,
					Priority: 10,
				},
			},
			error: true,
		},
		{
			name:        "admin priority conflict",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Tier:     v1alpha2.AdminTier,
					Priority: 10,
				},
			},
			error: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl.anpPrioNameMap = tt.priorityMap
			ctrl.bnpPrioNameMap = tt.priorityMap

			err := ctrl.validateCnpConfig(tt.cnp)
			if tt.error {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCheckNetworkAndDomainRules(t *testing.T) {
	t.Parallel()

	var tooManyDomains []v1alpha2.DomainName
	for range util.CnpMaxNetworks + 1 {
		tooManyDomains = append(tooManyDomains, "kube-ovn.io")
	}

	var tooManyNetworks []v1alpha2.CIDR
	for range util.CnpMaxNetworks + 1 {
		tooManyNetworks = append(tooManyNetworks, "10.0.0.0/24")
	}

	tests := []struct {
		name        string
		priorityMap map[int32]string
		cnp         *v1alpha2.ClusterNetworkPolicy
		error       bool
	}{
		{
			name: "too many domains",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: tooManyDomains,
								},
							},
						},
					},
				},
			},
			error: true,
		},
		{
			name: "too many networks",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Networks: tooManyNetworks,
								},
							},
						},
					},
				},
			},
			error: true,
		},
		{
			name: "too many domains and networks",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: tooManyDomains,
									Networks:    tooManyNetworks,
								},
							},
						},
					},
				},
			},
			error: true,
		},
		{
			name: "just enough domains and networks",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: tooManyDomains[:util.CnpMaxDomains],
									Networks:    tooManyNetworks[:util.CnpMaxNetworks],
								},
							},
						},
					},
				},
			},
			error: false,
		},
		{
			name:  "no domains and networks",
			cnp:   &v1alpha2.ClusterNetworkPolicy{},
			error: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkNetworkAndDomainRules(tt.cnp)
			if tt.error {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCheckCnpPriorities(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		priorityMap map[int32]string
		cnp         *v1alpha2.ClusterNetworkPolicy
		error       bool
	}{
		{
			name:  "no priorityMap",
			cnp:   &v1alpha2.ClusterNetworkPolicy{},
			error: true,
		},
		{
			name:        "no cnp",
			priorityMap: make(map[int32]string),
			error:       true,
		},
		{
			name:  "no priorityMap and cnp",
			error: true,
		},
		{
			name:        "cnp priority conflict",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{Priority: 10},
			},
			error: true,
		},
		{
			name:        "cnp no priority conflict",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{Priority: 99},
			},
			error: false,
		},
		{
			name:        "cnp priority too high",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{Priority: 400},
			},
			error: true,
		},
		{
			name:        "cnp priority map empty",
			priorityMap: map[int32]string{},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{Priority: 99},
			},
			error: false,
		},
		{
			name:        "cnp priority negative",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{Priority: -1},
			},
			error: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkCnpPriorities(tt.priorityMap, tt.cnp)
			if tt.error {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestFetchCnpCIDRAddresses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		networks []v1alpha2.CIDR
		v4Addrs  []string
		v6Addrs  []string
	}{
		{
			name: "nil",
		},
		{
			name:     "empty",
			networks: []v1alpha2.CIDR{},
		},
		{
			name:     "ipv4 only",
			networks: []v1alpha2.CIDR{"1.1.1.0/24"},
			v4Addrs:  []string{"1.1.1.0/24"},
		},
		{
			name:     "ipv6 only",
			networks: []v1alpha2.CIDR{"fd00::/64"},
			v6Addrs:  []string{"fd00::/64"},
		},
		{
			name:     "mixed",
			networks: []v1alpha2.CIDR{"1.1.1.0/24", "fd00::/64"},
			v4Addrs:  []string{"1.1.1.0/24"},
			v6Addrs:  []string{"fd00::/64"},
		},
		{
			name:     "invalid ipv4 cidr",
			networks: []v1alpha2.CIDR{"1.1.1.0/33", "fd00::/64"},
			v6Addrs:  []string{"fd00::/64"},
		},
		{
			name:     "invalid ipv6 cidr",
			networks: []v1alpha2.CIDR{"1.1.1.0/24", "fd00::/129"},
			v4Addrs:  []string{"1.1.1.0/24"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v4Addrs, v6Addrs := fetchCnpCIDRAddresses(tt.networks)
			require.Equal(t, tt.v4Addrs, v4Addrs)
			require.Equal(t, tt.v6Addrs, v6Addrs)
		})
	}
}

func TestGetCnpName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		arg  string
		ret  string
	}{
		{
			"normal",
			"foo",
			"foo",
		},
		{
			"start with digit",
			"123",
			"cnp123",
		},
		{
			"start with hyphen",
			"-foo",
			"cnp-foo",
		},
		{
			"start with underscore",
			"_foo",
			"cnp_foo",
		},
		{
			"start with dot",
			".foo",
			"cnp.foo",
		},
		{
			"start with slash",
			"/foo",
			"cnp/foo",
		},
		{
			"start with colon",
			":foo",
			"cnp:foo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := getCnpName(tt.arg)
			require.Equal(t, tt.ret, ret)
		})
	}
}

func TestGetCnpACLAction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		arg  v1alpha2.ClusterNetworkPolicyRuleAction
		ret  ovnnb.ACLAction
	}{
		{
			"allow",
			v1alpha2.ClusterNetworkPolicyRuleActionAccept,
			ovnnb.ACLActionAllowRelated,
		},
		{
			"pass",
			v1alpha2.ClusterNetworkPolicyRuleActionPass,
			ovnnb.ACLActionPass,
		},
		{
			"deny",
			v1alpha2.ClusterNetworkPolicyRuleActionDeny,
			ovnnb.ACLActionDrop,
		},
		{
			"unknown",
			"foo",
			ovnnb.ACLActionDrop,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := getCnpACLAction(tt.arg)
			require.Equal(t, tt.ret, ret)
		})
	}
}

func TestUpdateCnpPriorityMapEntries(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		tier     v1alpha2.Tier
		priority int32
	}{
		{name: "unchanged", tier: v1alpha2.AdminTier, priority: 10},
		{name: "priority change", tier: v1alpha2.AdminTier, priority: 11},
		{name: "tier change", tier: v1alpha2.BaselineTier, priority: 10},
		{name: "tier and priority change", tier: v1alpha2.BaselineTier, priority: 11},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := &Controller{
				anpPrioNameMap: map[int32]string{0: "legacy", 10: "policy"},
				anpNamePrioMap: map[string]int32{"legacy": 0},
				bnpPrioNameMap: map[int32]string{0: "baseline"},
				cnpPriorityByName: map[string]cnpPriorityEntry{
					"policy":   {uid: "policy-uid", tier: v1alpha2.AdminTier, priority: 10},
					"baseline": {tier: v1alpha2.BaselineTier, priority: 0},
				},
			}
			cnp := &v1alpha2.ClusterNetworkPolicy{
				Name: "policy", UID: "policy-uid",
				Spec: v1alpha2.ClusterNetworkPolicySpec{Tier: test.tier, Priority: test.priority},
			}
			require.NoError(t, ctrl.updateCnpPriorityMapEntries(cnp))
			require.Equal(t, cnpPriorityEntry{uid: cnp.UID, tier: test.tier, priority: test.priority}, ctrl.cnpPriorityByName[cnp.Name])
			index, err := ctrl.getCnpPriorityMap(test.tier)
			require.NoError(t, err)
			require.Equal(t, cnp.Name, index[test.priority])
			if test.tier != v1alpha2.AdminTier || test.priority != 10 {
				require.NotContains(t, ctrl.anpPrioNameMap, int32(10))
			}
			require.Equal(t, "legacy", ctrl.anpPrioNameMap[0])
			require.Equal(t, "baseline", ctrl.bnpPrioNameMap[0])
		})
	}
}

func TestRemoveCnpPriorityMapEntry(t *testing.T) {
	for _, tt := range []struct {
		name      string
		entries   map[string]cnpPriorityEntry
		owner     string
		wantOwner string
		wantError bool
	}{
		{name: "absent", owner: "other", wantOwner: "other"},
		{name: "owner", entries: map[string]cnpPriorityEntry{"policy": {tier: v1alpha2.AdminTier, priority: 0}}, owner: "policy"},
		{name: "other owner", entries: map[string]cnpPriorityEntry{"policy": {tier: v1alpha2.AdminTier, priority: 0}}, owner: "other", wantOwner: "other"},
		{name: "invalid recorded tier", entries: map[string]cnpPriorityEntry{"policy": {tier: "unknown", priority: 0}}, owner: "policy", wantOwner: "policy", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Controller{
				anpPrioNameMap:    map[int32]string{0: tt.owner},
				cnpPriorityByName: tt.entries,
			}
			err := c.removeCnpPriorityMapEntry("policy")
			if tt.wantError {
				require.Error(t, err)
				require.Contains(t, c.cnpPriorityByName, "policy")
			} else {
				require.NoError(t, err)
				require.NotContains(t, c.cnpPriorityByName, "policy")
			}
			require.Equal(t, tt.wantOwner, c.anpPrioNameMap[0])
		})
	}
}

func TestGetCnpACLTier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		tier   v1alpha2.Tier
		result int
	}{
		{
			"base",
			v1alpha2.BaselineTier,
			util.BanpACLTier,
		},
		{
			"admin",
			v1alpha2.AdminTier,
			util.AnpACLTier,
		},
		{
			"unknown",
			"unknown",
			util.BanpACLTier,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := getCnpACLTier(tt.tier)
			require.Equal(t, tt.result, ret)
		})
	}
}

func TestGetCnpDomainsNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cnp    *v1alpha2.ClusterNetworkPolicy
		result []string
	}{
		{
			"nothing",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{},
			},
			[]string(nil),
		},
		{
			"one domain",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1alpha2.DomainName{
										"kube-ovn.io",
									},
								},
							},
						},
					},
				},
			},
			[]string{"kube-ovn.io"},
		},
		{
			"two domains",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1alpha2.DomainName{
										"kube-ovn.io",
										"google.com",
									},
								},
							},
						},
					},
				},
			},
			[]string{"kube-ovn.io", "google.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := getCnpDomainsNames(tt.cnp)
			require.Equal(t, tt.result, ret)
		})
	}
}

func TestHasCnpDomainNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cnp    *v1alpha2.ClusterNetworkPolicy
		result bool
	}{
		{
			"nothing",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{},
			},
			false,
		},
		{
			"one domain",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1alpha2.DomainName{
										"kube-ovn.io",
									},
								},
							},
						},
					},
				},
			},
			true,
		},
		{
			"two domains",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1alpha2.DomainName{
										"kube-ovn.io",
										"google.com",
									},
								},
							},
						},
					},
				},
			},
			true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := hasCnpDomainNames(tt.cnp)
			require.Equal(t, tt.result, ret)
		})
	}
}

func TestGetCnpAclPriority(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cnp    *v1alpha2.ClusterNetworkPolicy
		index  int
		result int
	}{
		{
			"min priority and first rule",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: 0,
				},
			},
			0,
			30000,
		},
		{
			"min priority and last rule",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: 0,
				},
			},
			util.CnpMaxRules - 1,
			29976,
		},
		{
			"max priority and first rule",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: util.CnpMaxPriority,
				},
			},
			0,
			20025,
		},
		{
			"max priority and last rule",
			&v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Priority: util.CnpMaxPriority,
				},
			},
			util.CnpMaxRules - 1,
			20001,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := getCnpACLPriority(tt.cnp, tt.index)
			require.Equal(t, tt.result, ret)
		})
	}
}

func TestGetCnpAclName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		cnpName   string
		protocol  string
		direction string
		index     int
		result    string
	}{
		{
			name:      "ingress ipv4 10",
			cnpName:   "test1",
			protocol:  kubeovnv1.ProtocolIPv4,
			direction: "ingress",
			index:     10,
			result:    "cnp/test1/ingress/IPv4/10",
		},
		{
			name:      "egress ipv6 10",
			cnpName:   "test1",
			protocol:  kubeovnv1.ProtocolIPv6,
			direction: "egress",
			index:     10,
			result:    "cnp/test1/egress/IPv6/10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := getCnpACLName(tt.cnpName, tt.protocol, tt.direction, tt.index)
			require.Equal(t, tt.result, ret)
		})
	}
}

func TestIsCnpRulesArrayEmpty(t *testing.T) {
	t.Parallel()

	var empty [util.CnpMaxRules]ChangedName
	var full [util.CnpMaxRules]ChangedName
	var partial [util.CnpMaxRules]ChangedName

	for i := range full {
		full[i] = ChangedName{curRuleName: "abc"}
	}

	for i := range partial {
		if i%2 == 0 {
			continue
		}
		partial[i] = ChangedName{curRuleName: "abc"}
	}

	tests := []struct {
		name   string
		rules  [util.CnpMaxRules]ChangedName
		result bool
	}{
		{
			name:   "empty",
			rules:  empty,
			result: true,
		},
		{
			name:   "full",
			rules:  full,
			result: false,
		},
		{
			name:   "partial",
			rules:  partial,
			result: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ret := isCnpRulesArrayEmpty(tt.rules)
			require.Equal(t, tt.result, ret)
		})
	}
}

func TestDoCnpLabelsMatch(t *testing.T) {
	t.Parallel()

	nsLabelMap := make(map[string]string, 1)
	nsLabelMap["nsName"] = "test-ns"
	nsLabels := metav1.LabelSelector{MatchLabels: nsLabelMap}

	nsCmpLabelMap := make(map[string]string, 1)
	nsCmpLabelMap["nsName"] = "test-ns-cmp"

	t.Run("check namespace label match", func(t *testing.T) {
		isMatch := isLabelsMatch(&nsLabels, nil, nsLabelMap, nil)
		require.True(t, isMatch)

		isMatch = isLabelsMatch(&nsLabels, nil, nsCmpLabelMap, nil)
		require.False(t, isMatch)
	})

	podLabelMap := make(map[string]string, 1)
	podLabelMap["podName"] = "test-pod"
	podLabels := metav1.LabelSelector{MatchLabels: podLabelMap}

	podCmpLabelMap := make(map[string]string, 1)
	podCmpLabelMap["podName"] = "test-pod-cmp"

	nsPod := v1alpha2.NamespacedPod{NamespaceSelector: nsLabels, PodSelector: podLabels}

	t.Run("check pod label match", func(t *testing.T) {
		isMatch := doCnpLabelsMatch(nil, &nsPod, nsLabelMap, podLabelMap)
		require.True(t, isMatch)

		isMatch = doCnpLabelsMatch(nil, &nsPod, nsCmpLabelMap, podLabelMap)
		require.False(t, isMatch)

		isMatch = doCnpLabelsMatch(nil, &nsPod, nsLabelMap, podCmpLabelMap)
		require.False(t, isMatch)

		isMatch = doCnpLabelsMatch(nil, &nsPod, nsCmpLabelMap, podCmpLabelMap)
		require.False(t, isMatch)
	})
}

func TestGetAffectedCnpRules(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		cnp          *v1alpha2.ClusterNetworkPolicy
		nsLabels     map[string]string
		podLabels    map[string]string
		matchIngress bool
		matchEgress  bool
	}{
		{
			name: "match ns",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{MatchLabels: map[string]string{
										"ns": "test",
									}},
								},
							},
						},
					},
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "egress",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Namespaces: &metav1.LabelSelector{MatchLabels: map[string]string{
										"ns": "test",
									}},
								},
							},
						},
					},
				},
			},
			nsLabels: map[string]string{
				"ns": "test",
			},
			matchIngress: true,
			matchEgress:  true,
		},
		{
			name: "match pods",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Pods: &v1alpha2.NamespacedPod{
										NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"ns": "test",
										}},
										PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"pod": "test",
										}},
									},
								},
							},
						},
					},
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "egress",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Pods: &v1alpha2.NamespacedPod{
										NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"ns": "test",
										}},
										PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"pod": "test",
										}},
									},
								},
							},
						},
					},
				},
			},
			nsLabels: map[string]string{
				"ns": "test",
			},
			podLabels: map[string]string{
				"pod": "test",
			},
			matchIngress: true,
			matchEgress:  true,
		},
		{
			name: "does not match pods for ingress",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
							From: []v1alpha2.ClusterNetworkPolicyIngressPeer{
								{
									Pods: &v1alpha2.NamespacedPod{
										NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"ns": "not-test",
										}},
										PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"pod": "test",
										}},
									},
								},
							},
						},
					},
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "egress",
							To: []v1alpha2.ClusterNetworkPolicyEgressPeer{
								{
									Pods: &v1alpha2.NamespacedPod{
										NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"ns": "test",
										}},
										PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{
											"pod": "test",
										}},
									},
								},
							},
						},
					},
				},
			},
			nsLabels: map[string]string{
				"ns": "test",
			},
			podLabels: map[string]string{
				"pod": "test",
			},
			matchIngress: false,
			matchEgress:  true,
		},
		{
			name: "no match",
			cnp: &v1alpha2.ClusterNetworkPolicy{
				Spec: v1alpha2.ClusterNetworkPolicySpec{
					Ingress: []v1alpha2.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
						},
					},
					Egress: []v1alpha2.ClusterNetworkPolicyEgressRule{
						{
							Name: "egress",
						},
					},
				},
			},
			nsLabels: map[string]string{
				"ns": "test",
			},
			podLabels: map[string]string{
				"pod": "test",
			},
			matchIngress: false,
			matchEgress:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ingress, egress := getAffectedCnpRules(tt.cnp, tt.nsLabels, tt.podLabels)
			require.Equal(t, tt.matchIngress, !isCnpRulesArrayEmpty(ingress))
			require.Equal(t, tt.matchEgress, !isCnpRulesArrayEmpty(egress))
		})
	}
}
