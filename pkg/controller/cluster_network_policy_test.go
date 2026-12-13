package controller

import (
	"testing"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/network-policy-api/apis/v1beta1"

	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestGetCnpPortGroupName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cnp    *v1beta1.ClusterNetworkPolicy
		result string
	}{
		{
			name: "basic",
			cnp: &v1beta1.ClusterNetworkPolicy{
				Name: "test",
			},
			result: "test",
		},
		{
			name: "dash",
			cnp: &v1beta1.ClusterNetworkPolicy{
				Name: "test-123",
			},
			result: "test.123",
		},
		{
			name: "starts with integer and has dash",
			cnp: &v1beta1.ClusterNetworkPolicy{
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
		oldCnp *v1beta1.ClusterNetworkPolicy
		newCnp *v1beta1.ClusterNetworkPolicy
		result bool
	}{
		{
			name:   "no change",
			oldCnp: &v1beta1.ClusterNetworkPolicy{},
			newCnp: &v1beta1.ClusterNetworkPolicy{},
			result: false,
		},
		{
			name: "subject changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Subject: v1beta1.ClusterNetworkPolicySubject{
						Namespaces: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"label1": "value",
							},
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Subject: v1beta1.ClusterNetworkPolicySubject{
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
		oldCnp  *v1beta1.ClusterNetworkPolicy
		newCnp  *v1beta1.ClusterNetworkPolicy
		ingress bool
		egress  bool
	}{
		{
			name:    "no change",
			oldCnp:  &v1beta1.ClusterNetworkPolicy{},
			newCnp:  &v1beta1.ClusterNetworkPolicy{},
			ingress: false,
			egress:  false,
		},
		{
			name: "changed ingress peer",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "test",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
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
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "test",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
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
			// A renamed rule is handled by recreating the ACLs (see shouldRecreateCnpACLs),
			// not by the address set update path.
			name: "changed ingress name",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "test",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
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
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "changed",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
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
			ingress: false,
			egress:  false,
		},
		{
			name: "changed egress peer",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			// A renamed rule is handled by recreating the ACLs (see shouldRecreateCnpACLs),
			// not by the address set update path.
			name: "changed egress name",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "changed",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			ingress: false,
			egress:  false,
		},
		{
			name: "changed ingress/egress",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "test1",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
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
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test2",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "test3",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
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
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test4",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
		oldCnp *v1beta1.ClusterNetworkPolicy
		newCnp *v1beta1.ClusterNetworkPolicy
		result bool
	}{
		{
			name:   "no change",
			oldCnp: &v1beta1.ClusterNetworkPolicy{},
			newCnp: &v1beta1.ClusterNetworkPolicy{},
			result: false,
		},
		{
			name: "tier changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier: v1beta1.BaselineTier,
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier: v1beta1.AdminTier,
				},
			},
			result: true,
		},
		{
			name: "priority changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Priority: 1,
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Priority: 2,
				},
			},
			result: true,
		},
		{
			name: "logging changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Annotations: map[string]string{
					util.ACLActionsLogAnnotation: "true",
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Annotations: map[string]string{
					util.ACLActionsLogAnnotation: "false",
				},
			},
			result: true,
		},
		{
			name: "ingress count changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name:   "test1",
							Action: "test1",
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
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
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name:   "test1",
							Action: "test1",
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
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
			// The rule name is part of the acl name and of the address set name referenced by
			// the acl match, so a renamed rule must recreate the acls.
			name: "ingress rule renamed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "old-name",
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "new-name",
						},
					},
				},
			},
			result: true,
		},
		{
			name: "egress rule renamed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "old-name",
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "new-name",
						},
					},
				},
			},
			result: true,
		},
		{
			name: "ingress action changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionDeny,
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionAccept,
						},
					},
				},
			},
			result: true,
		},
		{
			name: "egress action changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionDeny,
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionAccept,
						},
					},
				},
			},
			result: true,
		},
		{
			name: "ingress port changed",
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Protocols: []v1beta1.ClusterNetworkPolicyProtocol{
								{
									TCP: &v1beta1.ClusterNetworkPolicyProtocolTCP{
										DestinationPort: &v1beta1.Port{Number: 1000},
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Protocols: []v1beta1.ClusterNetworkPolicyProtocol{
								{
									TCP: &v1beta1.ClusterNetworkPolicyProtocolTCP{
										DestinationPort: &v1beta1.Port{Number: 2000},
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
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Protocols: []v1beta1.ClusterNetworkPolicyProtocol{
								{
									TCP: &v1beta1.ClusterNetworkPolicyProtocolTCP{
										DestinationPort: &v1beta1.Port{Number: 1000},
									},
								},
							},
						},
					},
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Protocols: []v1beta1.ClusterNetworkPolicyProtocol{
								{
									TCP: &v1beta1.ClusterNetworkPolicyProtocolTCP{
										DestinationPort: &v1beta1.Port{Number: 2000},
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
			oldCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Priority: 1000,
				},
			},
			newCnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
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
	admin, err := ctrl.getCnpPriorityMap(v1beta1.AdminTier)
	require.NoError(t, err)
	require.Equal(t, ctrl.anpPrioNameMap, admin)
	baseline, err := ctrl.getCnpPriorityMap(v1beta1.BaselineTier)
	require.NoError(t, err)
	require.Equal(t, ctrl.bnpPrioNameMap, baseline)
	_, err = ctrl.getCnpPriorityMap("unknown")
	require.Error(t, err)
}

func TestValidateCnpConfig(t *testing.T) {
	t.Parallel()

	fakeController := newFakeController(t)
	ctrl := fakeController.fakeController

	var tooBigIngressList []v1beta1.ClusterNetworkPolicyIngressRule
	for range util.CnpMaxRules + 1 {
		tooBigIngressList = append(tooBigIngressList, v1beta1.ClusterNetworkPolicyIngressRule{Name: "test"})
	}

	var tooBigEgressList []v1beta1.ClusterNetworkPolicyEgressRule
	for range util.CnpMaxRules + 1 {
		tooBigEgressList = append(tooBigEgressList, v1beta1.ClusterNetworkPolicyEgressRule{Name: "test"})
	}

	var tooManyDomains []v1beta1.DomainName
	for range util.CnpMaxNetworks + 1 {
		tooManyDomains = append(tooManyDomains, "kube-ovn.io")
	}

	var tooManyNetworks []v1beta1.CIDR
	for range util.CnpMaxNetworks + 1 {
		tooManyNetworks = append(tooManyNetworks, "10.0.0.0/24")
	}

	tests := []struct {
		name        string
		priorityMap map[int32]string
		cnp         *v1beta1.ClusterNetworkPolicy
		error       bool
	}{
		{
			name:        "no egress rule",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
					Priority: 99,
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
					Priority: 99,
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
					Priority: 99,
				},
			},
			error: false,
		},
		{
			name:        "too many ingress rules",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
					Priority: 99,
					Ingress:  tooBigIngressList,
				},
			},
			error: true,
		},
		{
			name:        "too many egress rules",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
					Priority: 99,
					Egress:   tooBigEgressList,
				},
			},
			error: true,
		},
		{
			name:        "too many egress/ingress rules",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
					Priority: 1000,
				},
			},
			error: true,
		},
		{
			name:        "domain and networks error",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier: v1beta1.BaselineTier,
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.BaselineTier,
					Priority: 10,
				},
			},
			error: true,
		},
		{
			name:        "admin priority conflict",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Tier:     v1beta1.AdminTier,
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

	var tooManyDomains []v1beta1.DomainName
	for range util.CnpMaxNetworks + 1 {
		tooManyDomains = append(tooManyDomains, "kube-ovn.io")
	}

	var tooManyNetworks []v1beta1.CIDR
	for range util.CnpMaxNetworks + 1 {
		tooManyNetworks = append(tooManyNetworks, "10.0.0.0/24")
	}

	tests := []struct {
		name        string
		priorityMap map[int32]string
		cnp         *v1beta1.ClusterNetworkPolicy
		error       bool
	}{
		{
			name: "too many domains",
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionAccept,
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionAccept,
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionAccept,
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			cnp:   &v1beta1.ClusterNetworkPolicy{},
			error: false,
		},
		{
			name: "domain names require accept action",
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Action: v1beta1.ClusterNetworkPolicyRuleActionDeny,
							To:     []v1beta1.ClusterNetworkPolicyEgressPeer{{DomainNames: []v1beta1.DomainName{"example.test."}}},
						},
					},
				},
			},
			error: true,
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
		cnp         *v1beta1.ClusterNetworkPolicy
		error       bool
	}{
		{
			name:  "no priorityMap",
			cnp:   &v1beta1.ClusterNetworkPolicy{},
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{Priority: 10},
			},
			error: true,
		},
		{
			name:        "cnp no priority conflict",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{Priority: 99},
			},
			error: false,
		},
		{
			name:        "cnp priority too high",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{Priority: 400},
			},
			error: true,
		},
		{
			name:        "cnp priority map empty",
			priorityMap: map[int32]string{},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{Priority: 99},
			},
			error: false,
		},
		{
			name:        "cnp priority negative",
			priorityMap: map[int32]string{10: "test"},
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{Priority: -1},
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
		networks []v1beta1.CIDR
		v4Addrs  []string
		v6Addrs  []string
	}{
		{
			name: "nil",
		},
		{
			name:     "empty",
			networks: []v1beta1.CIDR{},
		},
		{
			name:     "ipv4 only",
			networks: []v1beta1.CIDR{"1.1.1.0/24"},
			v4Addrs:  []string{"1.1.1.0/24"},
		},
		{
			name:     "ipv6 only",
			networks: []v1beta1.CIDR{"fd00::/64"},
			v6Addrs:  []string{"fd00::/64"},
		},
		{
			name:     "mixed",
			networks: []v1beta1.CIDR{"1.1.1.0/24", "fd00::/64"},
			v4Addrs:  []string{"1.1.1.0/24"},
			v6Addrs:  []string{"fd00::/64"},
		},
		{
			name:     "invalid ipv4 cidr",
			networks: []v1beta1.CIDR{"1.1.1.0/33", "fd00::/64"},
			v6Addrs:  []string{"fd00::/64"},
		},
		{
			name:     "invalid ipv6 cidr",
			networks: []v1beta1.CIDR{"1.1.1.0/24", "fd00::/129"},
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
		arg  v1beta1.ClusterNetworkPolicyRuleAction
		ret  ovnnb.ACLAction
	}{
		{
			"allow",
			v1beta1.ClusterNetworkPolicyRuleActionAccept,
			ovnnb.ACLActionAllowRelated,
		},
		{
			"pass",
			v1beta1.ClusterNetworkPolicyRuleActionPass,
			ovnnb.ACLActionPass,
		},
		{
			"deny",
			v1beta1.ClusterNetworkPolicyRuleActionDeny,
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
		tier     v1beta1.Tier
		priority int32
	}{
		{name: "unchanged", tier: v1beta1.AdminTier, priority: 10},
		{name: "priority change", tier: v1beta1.AdminTier, priority: 11},
		{name: "tier change", tier: v1beta1.BaselineTier, priority: 10},
		{name: "tier and priority change", tier: v1beta1.BaselineTier, priority: 11},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctrl := &Controller{
				anpPrioNameMap: map[int32]string{0: "legacy", 10: "policy"},
				anpNamePrioMap: map[string]int32{"legacy": 0},
				bnpPrioNameMap: map[int32]string{0: "baseline"},
				cnpPriorityByName: map[string]cnpPriorityEntry{
					"policy":   {uid: "policy-uid", tier: v1beta1.AdminTier, priority: 10},
					"baseline": {tier: v1beta1.BaselineTier, priority: 0},
				},
			}
			cnp := &v1beta1.ClusterNetworkPolicy{
				Name: "policy", UID: "policy-uid",
				Spec: v1beta1.ClusterNetworkPolicySpec{Tier: test.tier, Priority: test.priority},
			}
			require.NoError(t, ctrl.updateCnpPriorityMapEntries(cnp))
			require.Equal(t, cnpPriorityEntry{uid: cnp.UID, tier: test.tier, priority: test.priority}, ctrl.cnpPriorityByName[cnp.Name])
			index, err := ctrl.getCnpPriorityMap(test.tier)
			require.NoError(t, err)
			require.Equal(t, cnp.Name, index[test.priority])
			if test.tier != v1beta1.AdminTier || test.priority != 10 {
				require.NotContains(t, ctrl.anpPrioNameMap, int32(10))
			}
			require.Equal(t, "legacy", ctrl.anpPrioNameMap[0])
			require.Equal(t, "baseline", ctrl.bnpPrioNameMap[0])
		})
	}
}

func TestGetCnpACLTier(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		tier   v1beta1.Tier
		result int
	}{
		{
			"base",
			v1beta1.BaselineTier,
			util.BanpACLTier,
		},
		{
			"admin",
			v1beta1.AdminTier,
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
		cnp    *v1beta1.ClusterNetworkPolicy
		result []string
	}{
		{
			"nothing",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{},
			},
			[]string(nil),
		},
		{
			"one domain",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1beta1.DomainName{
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
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1beta1.DomainName{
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
		cnp    *v1beta1.ClusterNetworkPolicy
		result bool
	}{
		{
			"nothing",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{},
			},
			false,
		},
		{
			"one domain",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1beta1.DomainName{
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
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "test",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
								{
									DomainNames: []v1beta1.DomainName{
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
		cnp    *v1beta1.ClusterNetworkPolicy
		index  int
		result int
	}{
		{
			"min priority and first rule",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Priority: 0,
				},
			},
			0,
			30000,
		},
		{
			"min priority and last rule",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Priority: 0,
				},
			},
			util.CnpMaxRules - 1,
			29976,
		},
		{
			"max priority and first rule",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Priority: util.CnpMaxPriority,
				},
			},
			0,
			20025,
		},
		{
			"max priority and last rule",
			&v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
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

	nsPod := v1beta1.NamespacedPod{NamespaceSelector: nsLabels, PodSelector: podLabels}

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
		cnp          *v1beta1.ClusterNetworkPolicy
		nsLabels     map[string]string
		podLabels    map[string]string
		matchIngress bool
		matchEgress  bool
	}{
		{
			name: "match ns",
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
								{
									Namespaces: &metav1.LabelSelector{MatchLabels: map[string]string{
										"ns": "test",
									}},
								},
							},
						},
					},
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "egress",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
								{
									Pods: &v1beta1.NamespacedPod{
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
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "egress",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
								{
									Pods: &v1beta1.NamespacedPod{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
							From: []v1beta1.ClusterNetworkPolicyIngressPeer{
								{
									Pods: &v1beta1.NamespacedPod{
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
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
						{
							Name: "egress",
							To: []v1beta1.ClusterNetworkPolicyEgressPeer{
								{
									Pods: &v1beta1.NamespacedPod{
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
			cnp: &v1beta1.ClusterNetworkPolicy{
				Spec: v1beta1.ClusterNetworkPolicySpec{
					Ingress: []v1beta1.ClusterNetworkPolicyIngressRule{
						{
							Name: "ingress",
						},
					},
					Egress: []v1beta1.ClusterNetworkPolicyEgressRule{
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
