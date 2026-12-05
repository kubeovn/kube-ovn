package ko

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	lbOwnerUIDKey       = "kube-ovn.io/lb-owner-uid"
	lbOwnerKindKey      = "kube-ovn.io/lb-owner-kind"
	lbOwnerNamespaceKey = "kube-ovn.io/lb-owner-namespace"
	lbOwnerNameKey      = "kube-ovn.io/lb-owner-name"
	lbVPCKey            = "kube-ovn.io/lb-vpc"
	lbScopeKey          = "kube-ovn.io/lb-attachment-scope"
	lbVersionKey        = "kube-ovn.io/service-lb-version"
	lbOwnerService      = "service"
	lbOwnerDnat         = "ovndnatrule"
)

var ovnDnatRuleResource = schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "ovn-dnat-rules"}

type loadBalancerInventory struct {
	Name          string                      `json:"name"`
	UUID          string                      `json:"uuid"`
	Protocol      string                      `json:"protocol,omitempty"`
	VIPs          map[string]string           `json:"vips,omitempty"`
	IPPortMapping map[string]string           `json:"ipPortMappings,omitempty"`
	ExternalIDs   map[string]string           `json:"externalIDs,omitempty"`
	Options       map[string]string           `json:"options,omitempty"`
	Attachments   []string                    `json:"attachments,omitempty"`
	Owners        []loadBalancerOwnerEvidence `json:"owners,omitempty"`
	Ambiguous     bool                        `json:"ambiguous"`
	Orphan        bool                        `json:"orphan"`
	LegacyShared  bool                        `json:"legacyShared"`
}

type loadBalancerOwnerEvidence struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	UID       string `json:"uid,omitempty"`
	Source    string `json:"source"`
}

type loadBalancerServiceCandidate struct {
	namespace string
	name      string
	uid       string
	vpc       string
	vips      []string
}

type loadBalancerDnatCandidate struct {
	name string
	uid  string
	vpc  string
}

func (a *Application) inventoryLoadBalancers(ctx context.Context, client *Client) error {
	target, err := client.leader(ctx, "nb")
	if err != nil {
		return err
	}
	rows, err := client.ovsRows(ctx, target, "ovn-nbctl", "_uuid,name,protocol,vips,ip_port_mappings,external_ids,options", "Load_Balancer")
	if err != nil {
		return err
	}
	attachments, err := client.loadBalancerAttachments(ctx, target)
	if err != nil {
		return err
	}
	services, err := client.loadBalancerServices(ctx)
	if err != nil {
		return err
	}
	dnats, err := client.loadBalancerDnats(ctx)
	if err != nil {
		return err
	}

	result := make([]loadBalancerInventory, 0, len(rows))
	for _, row := range rows {
		inventory := loadBalancerInventory{
			Name:          rowString(row["name"]),
			UUID:          rowUUID(row["_uuid"]),
			Protocol:      firstString(ovsStrings(row["protocol"])),
			VIPs:          ovsMap(row["vips"]),
			IPPortMapping: ovsMap(row["ip_port_mappings"]),
			ExternalIDs:   ovsMap(row["external_ids"]),
			Options:       ovsMap(row["options"]),
		}
		inventory.Attachments = slices.Clone(attachments[inventory.UUID])
		inventory.Owners = loadBalancerOwners(inventory, services, dnats)
		inventory.Ambiguous = len(inventory.Owners) > 1
		inventory.Orphan = len(inventory.Owners) == 0 && inventory.ExternalIDs["vendor"] == "kube-ovn"
		inventory.LegacyShared = isLegacySharedLoadBalancer(inventory.Name)
		result = append(result, inventory)
	}
	slices.SortFunc(result, func(a, b loadBalancerInventory) int { return strings.Compare(a.Name, b.Name) })
	return jsonv2.MarshalWrite(a.streams.Out, result)
}

func (c *Client) loadBalancerAttachments(ctx context.Context, target Target) (map[string][]string, error) {
	attachments := make(map[string][]string)
	for _, table := range []string{"Logical_Switch", "Logical_Router"} {
		rows, err := c.ovsRows(ctx, target, "ovn-nbctl", "_uuid,name,load_balancer", table)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			parent := rowString(row["name"])
			for _, uuid := range ovsUUIDs(row["load_balancer"]) {
				attachments[uuid] = append(attachments[uuid], table+":"+parent)
			}
		}
	}
	for uuid := range attachments {
		slices.Sort(attachments[uuid])
	}
	return attachments, nil
}

func (c *Client) loadBalancerServices(ctx context.Context) ([]loadBalancerServiceCandidate, error) {
	services, err := c.Kubernetes.CoreV1().Services(corev1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list services for load balancer inventory: %w", err)
	}
	result := make([]loadBalancerServiceCandidate, 0, len(services.Items))
	for i := range services.Items {
		svc := &services.Items[i]
		vpc := svc.Annotations[util.VpcAnnotation]
		if vpc == "" {
			vpc = svc.Annotations[util.LogicalRouterAnnotation]
		}
		vips := append([]string(nil), svc.Spec.ClusterIPs...)
		vips = append(vips, svc.Spec.ExternalIPs...)
		for _, ingress := range svc.Status.LoadBalancer.Ingress {
			if ingress.IP != "" {
				vips = append(vips, ingress.IP)
			}
		}
		result = append(result, loadBalancerServiceCandidate{namespace: svc.Namespace, name: svc.Name, uid: string(svc.UID), vpc: vpc, vips: vips})
	}
	return result, nil
}

func (c *Client) loadBalancerDnats(ctx context.Context) ([]loadBalancerDnatCandidate, error) {
	rules, err := c.Dynamic.Resource(ovnDnatRuleResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list OvnDnatRules for load balancer inventory: %w", err)
	}
	result := make([]loadBalancerDnatCandidate, 0, len(rules.Items))
	for i := range rules.Items {
		rule := &rules.Items[i]
		vpc, _, _ := unstructured.NestedString(rule.Object, "status", "vpc")
		if vpc == "" {
			vpc, _, _ = unstructured.NestedString(rule.Object, "spec", "vpc")
		}
		result = append(result, loadBalancerDnatCandidate{name: rule.GetName(), uid: string(rule.GetUID()), vpc: vpc})
	}
	return result, nil
}

func loadBalancerOwners(inventory loadBalancerInventory, services []loadBalancerServiceCandidate, dnats []loadBalancerDnatCandidate) []loadBalancerOwnerEvidence {
	ids := inventory.ExternalIDs
	kind, name, uid := ids[lbOwnerKindKey], ids[lbOwnerNameKey], ids[lbOwnerUIDKey]
	if kind != "" || name != "" || uid != "" {
		if kind == lbOwnerService {
			for _, svc := range services {
				if svc.namespace == ids[lbOwnerNamespaceKey] && svc.name == name && (uid == "" || svc.uid == uid) {
					return []loadBalancerOwnerEvidence{{Kind: kind, Namespace: svc.namespace, Name: svc.name, UID: svc.uid, Source: "external_ids"}}
				}
			}
		}
		if kind == lbOwnerDnat {
			for _, dnat := range dnats {
				if dnat.name == name && (uid == "" || dnat.uid == uid) {
					return []loadBalancerOwnerEvidence{{Kind: kind, Name: dnat.name, UID: dnat.uid, Source: "external_ids"}}
				}
			}
		}
		return nil
	}

	var owners []loadBalancerOwnerEvidence
	for vip := range inventory.VIPs {
		host, _, err := net.SplitHostPort(vip)
		if err != nil {
			continue
		}
		for _, svc := range services {
			if svc.name == "" {
				continue
			}
			if serviceOwnsVIP(svc, host) {
				owners = appendUniqueOwner(owners, loadBalancerOwnerEvidence{Kind: lbOwnerService, Namespace: svc.namespace, Name: svc.name, UID: svc.uid, Source: "vip"})
			}
		}
	}
	return owners
}

func serviceOwnsVIP(svc loadBalancerServiceCandidate, host string) bool {
	return slices.Contains(svc.vips, host)
}

func appendUniqueOwner(owners []loadBalancerOwnerEvidence, candidate loadBalancerOwnerEvidence) []loadBalancerOwnerEvidence {
	for _, owner := range owners {
		if owner.Kind == candidate.Kind && owner.Namespace == candidate.Namespace && owner.Name == candidate.Name && owner.UID == candidate.UID {
			return owners
		}
	}
	return append(owners, candidate)
}

func rowString(value any) string {
	result, _ := value.(string)
	return result
}

func firstString(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func rowUUID(value any) string {
	if pair, ok := value.([]any); ok && len(pair) == 2 && pair[0] == "uuid" {
		return rowString(pair[1])
	}
	return rowString(value)
}

func ovsUUIDs(value any) []string {
	if pair, ok := value.([]any); ok && len(pair) == 2 && pair[0] == "set" {
		values, _ := pair[1].([]any)
		result := make([]string, 0, len(values))
		for _, value := range values {
			if uuid := rowUUID(value); uuid != "" {
				result = append(result, uuid)
			}
		}
		return result
	}
	if uuid := rowUUID(value); uuid != "" {
		return []string{uuid}
	}
	return nil
}

func isLegacySharedLoadBalancer(name string) bool {
	return strings.HasPrefix(name, "cluster-") || strings.HasPrefix(name, "vpc-")
}
