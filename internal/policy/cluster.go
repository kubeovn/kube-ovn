package policy

import (
	"context"
	"fmt"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kubeovn/kube-ovn/v2/internal/db/nb"
)

const (
	tierAdminName    = "Admin"
	tierBaselineName = "Baseline"
	actionAccept     = "Accept"
	actionDeny       = "Deny"
	actionPass       = "Pass"

	clusterAPIVersion  = "policy.networking.k8s.io/v1beta1"
	clusterListKind    = "ClusterNetworkPolicyList"
	maxClusterPriority = 1000
	// Each policy occupies a non-overlapping range of OVN priorities.
	clusterPriorityBase  = 30000
	maxRulesPerDirection = 25
)

type clusterPolicy struct {
	name    string
	subject networking.NetworkPolicyPeer
	rules   []rule
}

// Read the optional standard v1beta1 API without registering an informer
// or depending on a CRD when the feature gate is off.
type clusterSpec struct {
	Tier     string        `json:"tier"`
	Priority int32         `json:"priority"`
	Subject  clusterPeer   `json:"subject"`
	Ingress  []clusterRule `json:"ingress"`
	Egress   []clusterRule `json:"egress"`
}

type clusterPeer struct {
	Namespaces *metav1.LabelSelector `json:"namespaces"`
	Pods       *struct {
		NamespaceSelector metav1.LabelSelector `json:"namespaceSelector"`
		PodSelector       metav1.LabelSelector `json:"podSelector"`
	} `json:"pods"`
	Networks []string `json:"networks"`
}

type clusterRule struct {
	Action    string        `json:"action"`
	From      []clusterPeer `json:"from"`
	To        []clusterPeer `json:"to"`
	Protocols []struct {
		TCP  *attributes `json:"tcp"`
		UDP  *attributes `json:"udp"`
		SCTP *attributes `json:"sctp"`
	} `json:"protocols"`
}

type attributes struct {
	DestinationPort *struct {
		Number int32 `json:"number"`
		Range  *struct {
			Start int32 `json:"start"`
			End   int32 `json:"end"`
		} `json:"range"`
	} `json:"destinationPort"`
}

func readClusterPolicies(ctx context.Context, r client.Reader) ([]clusterPolicy, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(clusterAPIVersion)
	list.SetKind(clusterListKind)
	if err := r.List(ctx, list); err != nil {
		return nil, err
	}
	var policies []clusterPolicy
	priorities := map[string]string{}
	for _, item := range list.Items {
		var spec clusterSpec
		raw, ok := item.Object["spec"].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("missing spec in %s", item.GetName())
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &spec); err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%s/%d", spec.Tier, spec.Priority)
		if other, ok := priorities[key]; ok {
			return nil, fmt.Errorf("conflicting priority %s in %s and %s", key, other, item.GetName())
		}
		priorities[key] = item.GetName()
		policy, err := spec.compile(item.GetName())
		if err != nil {
			return nil, fmt.Errorf("ClusterNetworkPolicy %s: %w", item.GetName(), err)
		}
		policies = append(policies, policy)
	}
	return policies, nil
}

func (peer clusterPeer) selector() (networking.NetworkPolicyPeer, bool) {
	switch {
	case peer.Namespaces != nil:
		return networking.NetworkPolicyPeer{NamespaceSelector: peer.Namespaces}, true
	case peer.Pods != nil:
		return networking.NetworkPolicyPeer{NamespaceSelector: &peer.Pods.NamespaceSelector, PodSelector: &peer.Pods.PodSelector}, true
	default:
		return networking.NetworkPolicyPeer{}, false
	}
}

func (spec clusterSpec) compile(name string) (clusterPolicy, error) {
	result := clusterPolicy{name: name}
	tier := map[string]int{tierAdminName: adminTier, tierBaselineName: baselineTier}[spec.Tier]
	subject, ok := spec.Subject.selector()
	if !ok || tier == 0 || spec.Priority < 0 || spec.Priority > maxClusterPriority || len(spec.Ingress) > maxRulesPerDirection || len(spec.Egress) > maxRulesPerDirection {
		return result, fmt.Errorf("invalid subject, tier, priority or rule count")
	}
	result.subject = subject
	for direction, rules := range map[string][]clusterRule{ingress: spec.Ingress, egress: spec.Egress} {
		for i, src := range rules {
			action := map[string]string{actionAccept: nb.ACLActionAllowRelated, actionDeny: nb.ACLActionDrop, actionPass: nb.ACLActionPass}[src.Action]
			if action == "" {
				return result, fmt.Errorf("unknown action %q", src.Action)
			}
			// Passing beyond Baseline evaluates the Kubernetes default action.
			if tier == baselineTier && action == nb.ACLActionPass {
				action = nb.ACLActionAllowRelated
			}
			r := rule{direction: direction, action: action, tier: tier, priority: clusterPriorityBase - maxRulesPerDirection*int(spec.Priority) - i}
			if !src.populate(&r) {
				// Unknown peers must fail closed for the entire rule, including
				// Pass, even when a recognized peer precedes the unknown one.
				if src.Action == actionAccept {
					continue
				}
				r.action, r.peers, r.ports = nb.ACLActionDrop, nil, nil
			}
			result.rules = append(result.rules, r)
		}
	}
	return result, nil
}

func (src clusterRule) populate(r *rule) bool {
	peers := src.From
	if r.direction == egress {
		peers = src.To
	}
	if len(peers) == 0 {
		return false
	}
	for _, peer := range peers {
		if selector, ok := peer.selector(); ok {
			r.peers = append(r.peers, selector)
		} else if r.direction == egress && len(peer.Networks) > 0 {
			for _, network := range peer.Networks {
				r.peers = append(r.peers, networking.NetworkPolicyPeer{IPBlock: &networking.IPBlock{CIDR: network}})
			}
		} else {
			return false
		}
	}
	for _, entry := range src.Protocols {
		proto, attr := core.ProtocolTCP, entry.TCP
		if entry.UDP != nil {
			proto, attr = core.ProtocolUDP, entry.UDP
		}
		if entry.SCTP != nil {
			proto, attr = core.ProtocolSCTP, entry.SCTP
		}
		if attr == nil {
			return false
		}
		port := networking.NetworkPolicyPort{Protocol: &proto}
		if dst := attr.DestinationPort; dst != nil {
			number := intstr.FromInt32(dst.Number)
			if dst.Range != nil {
				number = intstr.FromInt32(dst.Range.Start)
				port.EndPort = &dst.Range.End
			}
			port.Port = &number
		}
		r.ports = append(r.ports, port)
	}
	return true
}
