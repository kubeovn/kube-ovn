package ko

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/exp/collection/set"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

const (
	lbOwnerUIDKey       = "kube-ovn.io/lb-owner-uid"
	lbOwnerKindKey      = "kube-ovn.io/lb-owner-kind"
	lbOwnerNamespaceKey = "kube-ovn.io/lb-owner-namespace"
	lbOwnerNameKey      = "kube-ovn.io/lb-owner-name"
	lbVersionKey        = "kube-ovn.io/service-lb-version"
	lbOwnerService      = "service"
	lbOwnerDnat         = "ovndnatrule"
	lbOwnerSwitchRule   = "switchlbrule"
	lbOwnerRouterRule   = "routerlbrule"
)

var (
	legacyClusterLB = regexp.MustCompile(`^cluster-(tcp|udp|sctp)(-session)?-loadbalancer$`)
	legacyVpcLB     = regexp.MustCompile(`^vpc-(.+)-(tcp|udp|sctp)-(load|sess-load)$`)
)

type loadBalancerInventory struct {
	Name           string                  `json:"name"`
	UUID           string                  `json:"uuid"`
	Protocol       string                  `json:"protocol,omitempty"`
	VIPs           map[string]string       `json:"vips,omitempty"`
	IPPortMappings map[string]string       `json:"ipPortMappings,omitempty"`
	ExternalIDs    map[string]string       `json:"externalIDs,omitempty"`
	Options        map[string]string       `json:"options,omitempty"`
	Attachments    []string                `json:"attachments,omitempty"`
	Owners         []loadBalancerOwner     `json:"owners,omitempty"`
	VIPOwnership   map[string]vipOwnership `json:"vipOwnership,omitempty"`
	InvalidOwner   bool                    `json:"invalidOwner"`
	Ambiguous      bool                    `json:"ambiguous"`
	Orphan         bool                    `json:"orphan"`
	LegacyShared   bool                    `json:"legacyShared"`
	MixedOwnership bool                    `json:"mixedOwnership"`
	UnresolvedDNAT *loadBalancerOwner      `json:"unresolvedDNAT,omitempty"`
}

type loadBalancerOwner struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

type vipOwnership struct {
	Candidates []loadBalancerOwner `json:"candidates,omitempty"`
	Ambiguous  bool                `json:"ambiguous"`
	Orphan     bool                `json:"orphan"`
	Unknown    bool                `json:"unknown,omitempty"`
}

type loadBalancerVIPKey struct {
	address  netip.Addr
	port     int32
	protocol string
}

type loadBalancerObjects struct {
	owners     set.Set[loadBalancerOwner]
	serviceVIP map[loadBalancerVIPKey][]serviceVIPOwner
	legacyVPC  map[string]set.Set[string]
	defaultVPC string
	dnatByName map[string]dnatVIPs
}

type serviceVIPOwner struct {
	owner loadBalancerOwner
	vpc   string
}

// An unowned DNAT row can be identified by its name and recorded VIPs. Partial
// status cannot establish the ownership of all VIPs in a colliding row.
type dnatVIPs struct {
	owner loadBalancerOwner
	vips  set.Set[loadBalancerVIPKey]
	known bool
}

func (a *Application) inventoryLoadBalancers(ctx context.Context, client *Client, _ []string) error {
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
	objects, err := client.loadBalancerObjects(ctx)
	if err != nil {
		return err
	}
	result := make([]loadBalancerInventory, 0, len(rows))
	for _, row := range rows {
		name, _ := row["name"].(string)
		uuid := ovsUUID(row["_uuid"])
		if uuid == "" {
			return fmt.Errorf("missing or invalid UUID for load balancer %q", name)
		}
		protocol := "tcp" // OVN defaults to TCP when protocol is empty.
		if protocols := ovsStrings(row["protocol"]); len(protocols) > 0 {
			protocol = protocols[0]
		}
		lb := loadBalancerInventory{
			Name: name, UUID: uuid, Protocol: protocol, VIPs: ovsMap(row["vips"]),
			IPPortMappings: ovsMap(row["ip_port_mappings"]), ExternalIDs: ovsMap(row["external_ids"]),
			Options: ovsMap(row["options"]), Attachments: attachments[uuid],
		}
		objects.correlate(&lb)
		result = append(result, lb)
	}
	slices.SortFunc(result, func(a, b loadBalancerInventory) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.UUID, b.UUID))
	})
	if err := json.MarshalWrite(a.streams.Out, result, json.Deterministic(true)); err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.streams.Out)
	return err
}

func (c *Client) loadBalancerAttachments(ctx context.Context, target Target) (map[string][]string, error) {
	groups, err := c.ovsRows(ctx, target, "ovn-nbctl", "_uuid,name,load_balancer", "Load_Balancer_Group")
	if err != nil {
		return nil, err
	}
	attachments := make(map[string][]string)
	groupMembers := make(map[string][]string, len(groups))
	for _, group := range groups {
		name, _ := group["name"].(string)
		uuid := ovsUUID(group["_uuid"])
		members := ovsUUIDs(group["load_balancer"])
		groupMembers[uuid] = members
		for _, member := range members {
			attachments[member] = append(attachments[member], "Load_Balancer_Group:"+cmp.Or(name, uuid))
		}
	}
	for _, table := range []string{"Logical_Switch", "Logical_Router"} {
		rows, err := c.ovsRows(ctx, target, "ovn-nbctl", "name,load_balancer,load_balancer_group", table)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			name, _ := row["name"].(string)
			members := ovsUUIDs(row["load_balancer"])
			for _, group := range ovsUUIDs(row["load_balancer_group"]) {
				members = append(members, groupMembers[group]...)
			}
			for _, uuid := range members {
				attachments[uuid] = append(attachments[uuid], table+":"+name)
			}
		}
	}
	for uuid, parents := range attachments {
		slices.Sort(parents)
		attachments[uuid] = slices.Compact(parents)
	}
	return attachments, nil
}

func ovsUUIDs(value any) []string {
	if uuid := ovsUUID(value); uuid != "" {
		return []string{uuid}
	}
	if pair, ok := value.([]any); ok && len(pair) == 2 && pair[0] == "set" {
		elements, _ := pair[1].([]any)
		uuids := make([]string, 0, len(elements))
		for _, element := range elements {
			if uuid := ovsUUID(element); uuid != "" {
				uuids = append(uuids, uuid)
			}
		}
		return uuids
	}
	return nil
}

func (c *Client) loadBalancerObjects(ctx context.Context) (*loadBalancerObjects, error) {
	objects := &loadBalancerObjects{
		owners: set.Of[loadBalancerOwner](), serviceVIP: make(map[loadBalancerVIPKey][]serviceVIPOwner),
		legacyVPC: make(map[string]set.Set[string]), defaultVPC: "ovn-cluster", dnatByName: make(map[string]dnatVIPs),
	}
	vpcs, err := c.listLoadBalancerCRs(ctx, "vpcs")
	if err != nil {
		return nil, err
	}
	if err := objects.indexVPCs(vpcs); err != nil {
		return nil, err
	}
	services, err := c.Kubernetes.CoreV1().Services(corev1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Services for load balancer inventory: %w", err)
	}
	for i := range services.Items {
		objects.indexService(&services.Items[i])
	}
	for _, resource := range []struct{ kind, plural string }{
		{lbOwnerDnat, "ovn-dnat-rules"}, {lbOwnerSwitchRule, "switch-lb-rules"}, {lbOwnerRouterRule, "router-lb-rules"},
	} {
		rules, err := c.listLoadBalancerCRs(ctx, resource.plural)
		if err != nil {
			return nil, err
		}
		for _, rule := range rules {
			owner := loadBalancerOwner{Kind: resource.kind, Name: rule.GetName(), UID: string(rule.GetUID())}
			objects.owners.Insert(owner)
			if resource.kind == lbOwnerDnat {
				var dnat kubeovnv1.OvnDnatRule
				if err := runtime.DefaultUnstructuredConverter.FromUnstructured(rule.Object, &dnat); err != nil {
					return nil, fmt.Errorf("read DNAT rule %s for load balancer inventory: %w", rule.GetName(), err)
				}
				objects.indexDnat(&dnat, owner)
			}
		}
	}
	return objects, nil
}

func (c *Client) listLoadBalancerCRs(ctx context.Context, resource string) ([]unstructured.Unstructured, error) {
	gvr := schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: resource}
	list, err := c.Dynamic.Resource(gvr).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s for load balancer inventory: %w", resource, err)
	}
	return list.Items, nil
}

func (objects *loadBalancerObjects) indexVPCs(vpcs []unstructured.Unstructured) error {
	for _, vpc := range vpcs {
		isDefault, _, err := unstructured.NestedBool(vpc.Object, "status", "default")
		if err != nil {
			return fmt.Errorf("read VPC %q default status: %w", vpc.GetName(), err)
		}
		if isDefault {
			objects.defaultVPC = vpc.GetName()
		}
		for _, field := range []string{"tcpLoadBalancer", "udpLoadBalancer", "sctpLoadBalancer", "tcpSessionLoadBalancer", "udpSessionLoadBalancer", "sctpSessionLoadBalancer"} {
			name, _, err := unstructured.NestedString(vpc.Object, "status", field)
			if err != nil {
				return fmt.Errorf("read VPC %q status %s: %w", vpc.GetName(), field, err)
			}
			if name == "" {
				continue
			}
			if objects.legacyVPC[name] == nil {
				objects.legacyVPC[name] = set.Of[string]()
			}
			objects.legacyVPC[name].Insert(vpc.GetName())
		}
	}
	return nil
}

func (objects *loadBalancerObjects) indexService(svc *corev1.Service) {
	owner := loadBalancerOwner{Kind: lbOwnerService, Namespace: svc.Namespace, Name: svc.Name, UID: string(svc.UID)}
	if owner.UID == "" {
		return
	}
	objects.owners.Insert(owner)
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return
	}
	vpc := cmp.Or(svc.Annotations[annotationPrefix+"vpc"], svc.Annotations[annotationPrefix+"logical_router"], objects.defaultVPC)
	var addresses set.Set[string]
	switch {
	case svc.Annotations[annotationPrefix+"switch_lb_vip"] != "":
		addresses = set.Of(strings.Split(svc.Annotations[annotationPrefix+"switch_lb_vip"], ",")...)
	case svc.Annotations[annotationPrefix+"router_lb_vip"] != "":
		addresses = set.Of(strings.Split(svc.Annotations[annotationPrefix+"router_lb_vip"], ",")...)
	default:
		addresses = set.Of(svc.Spec.ClusterIPs...)
		addresses.Insert(svc.Spec.ClusterIP)
	}
	if svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
		for _, ingress := range svc.Status.LoadBalancer.Ingress {
			addresses.Insert(ingress.IP)
		}
	}
	for address := range addresses.All() {
		ip, err := netip.ParseAddr(strings.TrimSpace(address))
		if err != nil {
			continue
		}
		for _, port := range svc.Spec.Ports {
			key := loadBalancerVIPKey{ip.Unmap(), port.Port, strings.ToLower(string(cmp.Or(port.Protocol, corev1.ProtocolTCP)))}
			objects.serviceVIP[key] = append(objects.serviceVIP[key], serviceVIPOwner{owner, vpc})
		}
	}
}

func (objects *loadBalancerObjects) indexDnat(dnat *kubeovnv1.OvnDnatRule, owner loadBalancerOwner) {
	candidate := dnatVIPs{owner: owner, vips: set.Of[loadBalancerVIPKey]()}
	port, err := strconv.ParseUint(cmp.Or(dnat.Status.ExternalPort, dnat.Spec.ExternalPort), 10, 16)
	protocol := strings.ToLower(cmp.Or(dnat.Status.Protocol, dnat.Spec.Protocol, "tcp"))
	if err == nil && port != 0 && (protocol == "tcp" || protocol == "udp") {
		for _, address := range []string{dnat.Status.V4Eip, dnat.Status.V6Eip} {
			if ip, err := netip.ParseAddr(address); err == nil {
				candidate.vips.Insert(loadBalancerVIPKey{ip.Unmap(), int32(port), protocol})
			}
		}
	}
	// An incomplete status can be left behind by an interrupted first reconcile.
	// A rule with no confirmed status must not cause a VIP to be reported orphaned.
	candidate.known = owner.UID != "" && dnat.Status.Ready && len(candidate.vips) != 0 &&
		dnat.Status.ExternalPort != "" && dnat.Status.Protocol != "" &&
		(dnat.Spec.ExternalPort == "" || dnat.Status.ExternalPort == dnat.Spec.ExternalPort) &&
		(dnat.Spec.Protocol == "" || strings.EqualFold(dnat.Status.Protocol, dnat.Spec.Protocol))
	objects.dnatByName[dnat.Name] = candidate
}

func (objects *loadBalancerObjects) correlate(lb *loadBalancerInventory) {
	ids := lb.ExternalIDs
	if vendor := ids["vendor"]; vendor != "" && vendor != "kube-ovn" {
		return
	}
	owner := loadBalancerOwner{Kind: ids[lbOwnerKindKey], Namespace: ids[lbOwnerNamespaceKey], Name: ids[lbOwnerNameKey], UID: ids[lbOwnerUIDKey]}
	if owner != (loadBalancerOwner{}) || ids[lbVersionKey] != "" {
		objects.correlateOwner(lb, owner)
		return
	}

	vpcs := objects.legacyVPC[lb.Name]
	if vpcs == nil {
		switch matches := legacyVpcLB.FindStringSubmatch(lb.Name); {
		case len(matches) > 0:
			vpcs = set.Of(matches[1])
		case legacyClusterLB.MatchString(lb.Name):
			vpcs = set.Of(objects.defaultVPC)
		}
	}
	lb.LegacyShared = len(vpcs) != 0
	dnat, hasDnat := objects.dnatByName[lb.Name]
	if lb.LegacyShared || hasDnat {
		objects.correlateLegacyVIPs(lb, vpcs, dnat, hasDnat)
	} else {
		lb.Orphan = ids["vendor"] == "kube-ovn"
	}
}

func (objects *loadBalancerObjects) correlateOwner(lb *loadBalancerInventory, owner loadBalancerOwner) {
	lb.InvalidOwner = owner.Name == "" || owner.UID == ""
	switch owner.Kind {
	case lbOwnerService:
		lb.InvalidOwner = lb.InvalidOwner || owner.Namespace == ""
	case lbOwnerDnat:
		lb.InvalidOwner = lb.InvalidOwner || owner.Namespace != ""
	case lbOwnerSwitchRule, lbOwnerRouterRule:
		// Rule-owned LBs may record the generated Service namespace.
		owner.Namespace = ""
	default:
		lb.InvalidOwner = true
	}
	if lb.InvalidOwner {
		return
	}
	lb.Orphan = !objects.owners.Contains(owner)
	if !lb.Orphan {
		lb.Owners = []loadBalancerOwner{owner}
	}
}

func (objects *loadBalancerObjects) correlateLegacyVIPs(lb *loadBalancerInventory, vpcs set.Set[string], dnat dnatVIPs, hasDnat bool) {
	lb.Orphan = !hasDnat
	lb.VIPOwnership = make(map[string]vipOwnership, len(lb.VIPs))
	if hasDnat && !dnat.known {
		lb.UnresolvedDNAT = &dnat.owner
	}
	var dnatMatched, serviceMatched bool
	for vip := range lb.VIPs {
		candidates := set.Of[loadBalancerOwner]()
		if endpoint, err := netip.ParseAddrPort(vip); err == nil {
			key := loadBalancerVIPKey{endpoint.Addr().Unmap(), int32(endpoint.Port()), lb.Protocol}
			for _, candidate := range objects.serviceVIP[key] {
				if vpcs.Contains(candidate.vpc) {
					candidates.Insert(candidate.owner)
					serviceMatched = true
				}
			}
			if hasDnat && dnat.vips.Contains(key) && dnat.owner.UID != "" {
				candidates.Insert(dnat.owner)
				dnatMatched = true
			}
		}
		unknown := hasDnat && !dnat.known
		lb.VIPOwnership[vip] = vipOwnership{
			Candidates: sortedLoadBalancerOwners(candidates), Ambiguous: len(candidates) > 1,
			Orphan: len(candidates) == 0 && !unknown, Unknown: unknown,
		}
		lb.Ambiguous = lb.Ambiguous || len(candidates) > 1
		lb.Orphan = lb.Orphan && len(candidates) == 0
	}
	lb.MixedOwnership = dnatMatched && serviceMatched
}

func sortedLoadBalancerOwners(owners set.Set[loadBalancerOwner]) []loadBalancerOwner {
	return slices.SortedFunc(owners.All(), func(a, b loadBalancerOwner) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Namespace, b.Namespace),
			strings.Compare(a.Name, b.Name), strings.Compare(a.UID, b.UID))
	})
}
