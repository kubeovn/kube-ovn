package controller

import (
	"cmp"
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"golang.org/x/exp/collection/set"
	"golang.org/x/exp/collection/sorted"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	serviceLBOwnerExternalID = ovs.LoadBalancerOwnerUIDExternalID
	serviceLBOwnerKindID     = ovs.LoadBalancerOwnerKindExternalID
	serviceLBNamespaceID     = ovs.LoadBalancerOwnerNamespaceExternalID
	serviceLBNameExternalID  = ovs.LoadBalancerOwnerNameExternalID
	serviceLBVPCExternalID   = ovs.LoadBalancerVPCExternalID
	serviceLBScopeExternalID = ovs.LoadBalancerAttachmentScopeExternalID
	serviceLBVersionID       = ovs.LoadBalancerOwnerVersionExternalID
	serviceLBVersion         = "v1"
	maxOVNLBSessionTimeout   = 65535
	serviceTemplateVarRoot   = "kube_ovn_svc_"

	serviceLBOwnerKind      = ovs.LoadBalancerOwnerKindService
	switchLBRuleLBOwnerKind = ovs.LoadBalancerOwnerKindSwitchLBRule
	routerLBRuleLBOwnerKind = ovs.LoadBalancerOwnerKindRouterLBRule
)

type serviceLBOwner struct {
	kind      string
	namespace string
	name      string
	uid       string
}

type serviceLBTrafficClass string

const (
	serviceLBInternalTraffic serviceLBTrafficClass = "internal"
	serviceLBExternalTraffic serviceLBTrafficClass = "external"
	serviceLBNodePortTraffic serviceLBTrafficClass = "nodeport"
)

func subnetEnablesServiceLB(subnet *kubeovnv1.Subnet, defaultEnable bool) bool {
	if subnet.Spec.EnableLb != nil {
		return *subnet.Spec.EnableLb
	}
	return defaultEnable
}

func serviceUsesScopedLB(svc *v1.Service) bool {
	if svc.Spec.Type == v1.ServiceTypeExternalName {
		return false
	}
	if svc.Annotations[util.SwitchLBRuleVipsAnnotation] != "" || svc.Annotations[util.RouterLBRuleVipsAnnotation] != "" {
		return true
	}
	return svc.Spec.ClusterIP != v1.ClusterIPNone
}

func serviceRejectsEmptyBackends(svc *v1.Service, trafficClass serviceLBTrafficClass) bool {
	// Legacy VPC load balancers are shared across services and do not carry the
	// service-scoped reject option. Keep their headless Service behavior, which
	// removes an empty VIP instead of retaining it without a rejection action.
	if !serviceUsesScopedLB(svc) {
		return false
	}
	// Keep distributed and external-local template load balancers' drop semantics.
	// Other service-scoped load balancers reject an empty backend set so their VIP
	// remains present and OVN rejects new connections until an endpoint returns.
	if (trafficClass == serviceLBInternalTraffic && serviceUsesDistributedLB(svc)) ||
		(trafficClass == serviceLBExternalTraffic && serviceUsesExternalLocalTemplate(svc)) {
		return false
	}
	switch serviceScopedLBOwner(svc).kind {
	case serviceLBOwnerKind, switchLBRuleLBOwnerKind, routerLBRuleLBOwnerKind:
		return true
	default:
		return false
	}
}

func serviceScopedLBOwner(svc *v1.Service) serviceLBOwner {
	owner := serviceLBOwner{
		kind:      serviceLBOwnerKind,
		namespace: svc.Namespace,
		name:      svc.Name,
		uid:       string(svc.UID),
	}

	// Generated rule Services are owned by the cluster-scoped SwitchLBRule or
	// RouterLBRule. Read the controller owner reference: a user-writable
	// annotation could otherwise take over another object's deterministic
	// load balancer name.
	ref := metav1.GetControllerOf(svc)
	if ref == nil || ref.Name == "" || ref.UID == "" {
		return owner
	}
	if ref.APIVersion != kubeovnv1.SchemeGroupVersion.String() {
		return owner
	}
	switch ref.Kind {
	case util.KindSwitchLBRule:
		if svc.Name != generateSvcName(ref.Name) {
			return owner
		}
		owner.kind = switchLBRuleLBOwnerKind
	case util.KindRouterLBRule:
		if svc.Name != generateRlrSvcName(ref.Name) {
			return owner
		}
		owner.kind = routerLBRuleLBOwnerKind
	default:
		return owner
	}
	owner.name, owner.uid = ref.Name, string(ref.UID)
	return owner
}

func setServiceScopedLBOwner(svc *v1.Service, kind, name, uid string) {
	if svc == nil {
		return
	}
	var ownerKind string
	switch kind {
	case switchLBRuleLBOwnerKind:
		ownerKind = util.KindSwitchLBRule
	case routerLBRuleLBOwnerKind:
		ownerKind = util.KindRouterLBRule
	default:
		return
	}
	desired := metav1.OwnerReference{
		APIVersion: kubeovnv1.SchemeGroupVersion.String(),
		Kind:       ownerKind,
		Name:       name,
		UID:        types.UID(uid),
		Controller: new(true),
	}
	refs := slices.Clone(svc.OwnerReferences)
	index := slices.IndexFunc(refs, func(ref metav1.OwnerReference) bool {
		return (ref.Controller != nil && *ref.Controller) ||
			(ref.APIVersion == kubeovnv1.SchemeGroupVersion.String() &&
				(ref.Kind == util.KindSwitchLBRule || ref.Kind == util.KindRouterLBRule))
	})
	if index >= 0 {
		refs[index] = desired
	} else {
		refs = append(refs, desired)
	}
	svc.OwnerReferences = refs
}

func (owner serviceLBOwner) ownsLoadBalancer(lb *ovnnb.LoadBalancer) bool {
	return owner.uid != "" &&
		lb.ExternalIDs[serviceLBOwnerExternalID] == owner.uid &&
		lb.ExternalIDs[serviceLBOwnerKindID] == owner.kind &&
		lb.ExternalIDs[serviceLBNamespaceID] == owner.namespace &&
		lb.ExternalIDs[serviceLBNameExternalID] == owner.name &&
		lb.ExternalIDs[serviceLBVersionID] == serviceLBVersion
}

func serviceOwnsScopedLB(svc *v1.Service, lb *ovnnb.LoadBalancer) bool {
	return serviceScopedLBOwner(svc).ownsLoadBalancer(lb)
}

func serviceMayDeleteVIP(svc *v1.Service, lb *ovnnb.LoadBalancer) bool {
	return lb != nil && !ovs.LoadBalancerHasForeignVendor(lb) && (!ovs.LoadBalancerHasOwnerMetadata(lb) || serviceOwnsScopedLB(svc, lb))
}

func serviceUsesDistributedLB(svc *v1.Service) bool {
	return svc.Spec.InternalTrafficPolicy != nil && *svc.Spec.InternalTrafficPolicy == v1.ServiceInternalTrafficPolicyLocal
}

func serviceUsesTemplateLB(svc *v1.Service) bool {
	return serviceUsesTrafficDistribution(svc) && !serviceUsesDistributedLB(svc)
}

// serviceHasNodePorts reports whether an ordinary Service has allocated NodePorts.
func serviceHasNodePorts(svc *v1.Service) bool {
	return serviceUsesScopedLB(svc) && serviceScopedLBOwner(svc).kind == serviceLBOwnerKind &&
		(svc.Spec.Type == v1.ServiceTypeNodePort || svc.Spec.Type == v1.ServiceTypeLoadBalancer) &&
		slices.ContainsFunc(svc.Spec.Ports, func(port v1.ServicePort) bool { return port.NodePort != 0 })
}

func serviceUsesTrafficDistribution(svc *v1.Service) bool {
	return svc.Spec.Type == v1.ServiceTypeClusterIP && svc.Spec.TrafficDistribution != nil &&
		svc.Annotations[util.SwitchLBRuleVipsAnnotation] == "" &&
		svc.Annotations[util.RouterLBRuleVipsAnnotation] == ""
}

func serviceSessionAffinityTimeout(svc *v1.Service) (int, error) {
	if svc.Spec.SessionAffinity != v1.ServiceAffinityClientIP {
		return util.DefaultServiceSessionStickinessTimeout, nil
	}

	timeout := util.DefaultServiceSessionStickinessTimeout
	if config := svc.Spec.SessionAffinityConfig; config != nil && config.ClientIP != nil && config.ClientIP.TimeoutSeconds != nil {
		timeout = int(*config.ClientIP.TimeoutSeconds)
	}
	if timeout < 1 || timeout > maxOVNLBSessionTimeout {
		return 0, fmt.Errorf("service %s/%s session affinity timeout %d is outside OVN's supported range [1, %d] seconds", svc.Namespace, svc.Name, timeout, maxOVNLBSessionTimeout)
	}
	return timeout, nil
}

func serviceScopedLBSelectionFields(svc *v1.Service, protocol v1.Protocol, timeout int, family string) []string {
	if svc.Spec.SessionAffinity != v1.ServiceAffinityClientIP {
		return nil
	}

	// Datagram clients create a new flow for every request. Keep their fallback
	// selection keyed by source address so each request reaches the affinity
	// learning flow's backend. The default TCP timeout also needs source-based
	// selection because every HTTP request opens a new connection. Explicit TCP
	// timeouts keep OVN's flow hash so the backend can change after expiry.
	if protocol == v1.ProtocolTCP && timeout != util.DefaultServiceSessionStickinessTimeout {
		return nil
	}
	if protocol != v1.ProtocolTCP && protocol != v1.ProtocolUDP && protocol != v1.ProtocolSCTP {
		return nil
	}

	// A family-specific LB may serve an ingress address whose family differs
	// from the ClusterIP. Select fields for that LB before inferring VIP families.
	switch family {
	case "ipv4":
		return []string{ovnnb.LoadBalancerSelectionFieldsIPSrc}
	case "ipv6":
		return []string{ovnnb.LoadBalancerSelectionFieldsIpv6Src}
	}
	// Rule VIPs replace ClusterIPs in the endpoint reconciliation profile.
	ips := slices.Values(util.ServiceClusterIPs(*svc))
	if vip := svc.Annotations[util.SwitchLBRuleVipsAnnotation]; vip != "" {
		ips = slices.Values([]string{vip})
	} else if vips := svc.Annotations[util.RouterLBRuleVipsAnnotation]; vips != "" {
		ips = strings.SplitSeq(vips, ",")
	}
	fields := make([]string, 0, 2)
	for ip := range ips {
		switch strings.ToLower(util.CheckProtocol(strings.TrimSpace(ip))) {
		case "ipv4":
			if !slices.Contains(fields, ovnnb.LoadBalancerSelectionFieldsIPSrc) {
				fields = append(fields, ovnnb.LoadBalancerSelectionFieldsIPSrc)
			}
		case "ipv6":
			if !slices.Contains(fields, ovnnb.LoadBalancerSelectionFieldsIpv6Src) {
				fields = append(fields, ovnnb.LoadBalancerSelectionFieldsIpv6Src)
			}
		}
	}
	if len(fields) != 0 {
		return fields
	}
	return []string{
		ovnnb.LoadBalancerSelectionFieldsIPSrc,
		ovnnb.LoadBalancerSelectionFieldsIpv6Src,
	}
}

func serviceScopedLBName(svc *v1.Service, protocol v1.Protocol) string {
	return serviceScopedLBNameForTrafficClassAndFamily(svc, protocol, serviceLBInternalTraffic, "")
}

func serviceScopedLBNameForTrafficClass(svc *v1.Service, protocol v1.Protocol, trafficClass serviceLBTrafficClass) string {
	owner := serviceScopedLBOwner(svc)
	name := fmt.Sprintf("%s:%s/%s:%s", owner.kind, owner.namespace, owner.name, strings.ToLower(string(protocol)))
	return name + ":" + string(trafficClass)
}

func serviceScopedLBNameForTrafficClassAndFamily(svc *v1.Service, protocol v1.Protocol, trafficClass serviceLBTrafficClass, family string) string {
	name := serviceScopedLBNameForTrafficClass(svc, protocol, trafficClass)
	if family == "" {
		return name
	}
	return name + ":" + strings.ToLower(family)
}

func serviceScopedInternalLBFamilies(svc *v1.Service) []string {
	if !serviceUsesTemplateLB(svc) {
		return []string{""}
	}
	families := serviceTemplateLBAddressFamilies(svc)
	if len(families) == 0 {
		return []string{""}
	}
	return families
}

func serviceScopedExternalLBName(svc *v1.Service, protocol v1.Protocol, vip string) string {
	family := ""
	if !slices.Contains(serviceScopedExternalLBFamilies(svc), "") {
		family = strings.ToLower(util.CheckProtocol(vip))
	}
	return serviceScopedLBNameForTrafficClassAndFamily(svc, protocol, serviceLBExternalTraffic, family)
}

func serviceScopedExternalLBFamilies(svc *v1.Service) []string {
	if svc.Spec.Type != v1.ServiceTypeLoadBalancer {
		return []string{""}
	}
	seen := make(set.Set[string])
	families := make([]string, 0, 2)
	add := func(ip string) {
		family := strings.ToLower(util.CheckProtocol(ip))
		if family == "" {
			return
		}
		if _, ok := seen[family]; ok {
			return
		}
		seen[family] = struct{}{}
		families = append(families, family)
	}
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		add(ingress.IP)
	}
	for _, ip := range util.ServiceClusterIPs(*svc) {
		add(ip)
	}
	if len(families) == 0 {
		return []string{""}
	}
	return families
}

func serviceTemplateLBAddressFamilies(svc *v1.Service) []string {
	families := make([]string, 0, len(svc.Spec.ClusterIPs))
	seen := make(set.Set[string], len(svc.Spec.ClusterIPs))
	for _, clusterIP := range util.ServiceClusterIPs(*svc) {
		family := strings.ToLower(util.CheckProtocol(clusterIP))
		if family == "" {
			continue
		}
		if _, ok := seen[family]; ok {
			continue
		}
		seen[family] = struct{}{}
		families = append(families, family)
	}
	return families
}

func serviceScopedLBExternalIDs(svc *v1.Service, vpcName string, trafficClass serviceLBTrafficClass) map[string]string {
	owner := serviceScopedLBOwner(svc)
	return map[string]string{
		"vendor":                 util.CniTypeName,
		serviceLBOwnerExternalID: owner.uid,
		serviceLBOwnerKindID:     owner.kind,
		serviceLBNamespaceID:     owner.namespace,
		serviceLBNameExternalID:  owner.name,
		serviceLBVPCExternalID:   vpcName,
		serviceLBScopeExternalID: serviceScopedLBAttachmentScope(svc, trafficClass),
		serviceLBVersionID:       serviceLBVersion,
	}
}

func serviceScopedLBAttachmentScope(svc *v1.Service, trafficClass serviceLBTrafficClass) string {
	switch serviceScopedLBOwner(svc).kind {
	case switchLBRuleLBOwnerKind:
		return "logical-switch/external"
	case routerLBRuleLBOwnerKind:
		return "logical-router/external"
	default:
		return "logical-switch/" + string(trafficClass)
	}
}

func vpcLoadBalancerNames(vpc *kubeovnv1.Vpc) (map[v1.Protocol]string, map[v1.Protocol]string) {
	regular := map[v1.Protocol]string{
		v1.ProtocolTCP:  vpc.Status.TCPLoadBalancer,
		v1.ProtocolUDP:  vpc.Status.UDPLoadBalancer,
		v1.ProtocolSCTP: vpc.Status.SctpLoadBalancer,
	}
	session := map[v1.Protocol]string{
		v1.ProtocolTCP:  vpc.Status.TCPSessionLoadBalancer,
		v1.ProtocolUDP:  vpc.Status.UDPSessionLoadBalancer,
		v1.ProtocolSCTP: vpc.Status.SctpSessionLoadBalancer,
	}
	return regular, session
}

func (c *Controller) configuredLegacyVpcLoadBalancerNames(vpc *kubeovnv1.Vpc) (map[v1.Protocol]string, map[v1.Protocol]string) {
	regular, session := vpcLoadBalancerNames(vpc)
	expected := c.GenVpcLoadBalancer(vpc.Name)
	expectedRegular := map[v1.Protocol]string{
		v1.ProtocolTCP:  expected.TCPLoadBalancer,
		v1.ProtocolUDP:  expected.UDPLoadBalancer,
		v1.ProtocolSCTP: expected.SctpLoadBalancer,
	}
	expectedSession := map[v1.Protocol]string{
		v1.ProtocolTCP:  expected.TCPSessLoadBalancer,
		v1.ProtocolUDP:  expected.UDPSessLoadBalancer,
		v1.ProtocolSCTP: expected.SctpSessLoadBalancer,
	}
	for protocol, name := range regular {
		if name != expectedRegular[protocol] {
			regular[protocol] = ""
		}
	}
	for protocol, name := range session {
		if name != expectedSession[protocol] {
			session[protocol] = ""
		}
	}
	return regular, session
}

func (c *Controller) legacyVpcLoadBalancerNames(vpc *kubeovnv1.Vpc) (map[v1.Protocol]string, map[v1.Protocol]string, error) {
	regular, session := c.configuredLegacyVpcLoadBalancerNames(vpc)
	err := c.excludeDnatLoadBalancerNames(regular, session)
	return regular, session, err
}

func (c *Controller) excludeDnatLoadBalancerNames(groups ...map[v1.Protocol]string) error {
	for _, names := range groups {
		for protocol, name := range names {
			claimed, err := c.loadBalancerHasDnatRule(name)
			if err != nil {
				return err
			}
			if claimed {
				names[protocol] = ""
			}
		}
	}
	return nil
}

// A DNAT rule can claim a legacy-looking name before its worker sets owner metadata.
func (c *Controller) loadBalancerHasDnatRule(name string) (bool, error) {
	if name == "" || c.ovnDnatRulesLister == nil {
		return false, nil
	}
	_, err := c.ovnDnatRulesLister.Get(name)
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check DNAT rule for load balancer %s: %w", name, err)
	}
	return true, nil
}

func (c *Controller) ensureServiceScopedLB(svc *v1.Service, protocol v1.Protocol, family string) (string, error) {
	return c.ensureServiceScopedLBForTrafficClass(svc, protocol, serviceLBInternalTraffic, family)
}

func (c *Controller) ensureServiceScopedLBForTrafficClass(svc *v1.Service, protocol v1.Protocol, trafficClass serviceLBTrafficClass, family string) (string, error) {
	name := serviceScopedLBNameForTrafficClassAndFamily(svc, protocol, trafficClass, family)
	vpcName := serviceVPCName(svc, c.config.ClusterRouter)
	timeout, err := serviceSessionAffinityTimeout(svc)
	if err != nil {
		return "", err
	}
	distributed := trafficClass == serviceLBInternalTraffic && serviceUsesDistributedLB(svc)
	options := make(map[string]string)
	deleteOptions := make([]string, 0, 2)
	if serviceRejectsEmptyBackends(svc, trafficClass) {
		options["reject"] = "true"
	} else {
		deleteOptions = append(deleteOptions, "reject")
	}
	if svc.Spec.SessionAffinity == v1.ServiceAffinityClientIP {
		options["affinity_timeout"] = strconv.Itoa(timeout)
	} else {
		deleteOptions = append(deleteOptions, "affinity_timeout")
	}
	if distributed {
		options["distributed"] = "true"
	} else {
		deleteOptions = append(deleteOptions, "distributed")
	}
	selectionFields := serviceScopedLBSelectionFields(svc, protocol, timeout, family)
	if serviceLB, ok := c.OVNNbClient.(interface {
		ReconcileLoadBalancer(config ovs.LoadBalancerConfig) error
	}); ok {
		switch {
		case serviceUsesTemplateLB(svc) && trafficClass == serviceLBInternalTraffic:
			options["template"] = "true"
			if family != "" {
				options["address-family"] = family
			}
		case serviceUsesExternalLocalTemplate(svc) && trafficClass == serviceLBExternalTraffic:
			options["template"] = "true"
			if family != "" {
				options["address-family"] = family
			}
		case distributed || trafficClass == serviceLBExternalTraffic:
			options["template"] = "false"
		}
		if err := serviceLB.ReconcileLoadBalancer(ovs.LoadBalancerConfig{
			Name:            name,
			Protocol:        strings.ToLower(string(protocol)),
			SelectionFields: selectionFields,
			ExternalIDs:     serviceScopedLBExternalIDs(svc, vpcName, trafficClass),
			Options:         options,
			DeleteOptions:   deleteOptions,
		}); err != nil {
			return "", fmt.Errorf("reconcile service-scoped load balancer %s: %w", name, err)
		}
		return name, nil
	}
	if err := c.OVNNbClient.CreateLoadBalancer(name, strings.ToLower(string(protocol))); err != nil {
		return "", fmt.Errorf("create service-scoped load balancer %s: %w", name, err)
	}
	if err := c.OVNNbClient.SetLoadBalancerSelectionFields(name, selectionFields); err != nil {
		return "", fmt.Errorf("set selection fields on service-scoped load balancer %s: %w", name, err)
	}
	if err := c.OVNNbClient.SetLoadBalancerExternalIDs(name, serviceScopedLBExternalIDs(svc, vpcName, trafficClass)); err != nil {
		return "", fmt.Errorf("set ownership metadata on service-scoped load balancer %s: %w", name, err)
	}
	if svc.Spec.SessionAffinity == v1.ServiceAffinityClientIP {
		if err := c.OVNNbClient.SetLoadBalancerAffinityTimeout(name, timeout); err != nil {
			return "", fmt.Errorf("set affinity timeout on service-scoped load balancer %s: %w", name, err)
		}
	} else if err := c.OVNNbClient.DeleteLoadBalancerAffinityTimeout(name); err != nil {
		return "", fmt.Errorf("delete affinity timeout on service-scoped load balancer %s: %w", name, err)
	}
	if err := c.OVNNbClient.SetLoadBalancerDistributed(name, distributed); err != nil {
		return "", fmt.Errorf("set distributed mode on service-scoped load balancer %s: %w", name, err)
	}
	switch {
	case serviceUsesTemplateLB(svc) && trafficClass == serviceLBInternalTraffic:
		if err := c.OVNNbClient.SetLoadBalancerTemplate(name, true); err != nil {
			return "", fmt.Errorf("set template mode on service-scoped load balancer %s: %w", name, err)
		}
		if err := c.OVNNbClient.SetLoadBalancerAddressFamily(name, family); err != nil {
			return "", fmt.Errorf("set address family on service-scoped load balancer %s: %w", name, err)
		}
	case serviceUsesExternalLocalTemplate(svc) && trafficClass == serviceLBExternalTraffic:
		if err := c.OVNNbClient.SetLoadBalancerTemplate(name, true); err != nil {
			return "", fmt.Errorf("set template mode on external local service-scoped load balancer %s: %w", name, err)
		}
		if family != "" {
			if err := c.OVNNbClient.SetLoadBalancerAddressFamily(name, family); err != nil {
				return "", fmt.Errorf("set address family on external local service-scoped load balancer %s: %w", name, err)
			}
		}
	case distributed || trafficClass == serviceLBExternalTraffic:
		if err := c.OVNNbClient.SetLoadBalancerTemplate(name, false); err != nil {
			return "", fmt.Errorf("clear template mode on service-scoped load balancer %s: %w", name, err)
		}
	}
	return name, nil
}

func (c *Controller) ensureServiceScopedLBExternalTraffic(svc *v1.Service, protocol v1.Protocol) (string, error) {
	var last string
	for _, family := range serviceScopedExternalLBFamilies(svc) {
		lb, err := c.ensureServiceScopedLBForTrafficClass(svc, protocol, serviceLBExternalTraffic, family)
		if err != nil {
			return "", err
		}
		last = lb
	}
	if last == "" {
		return c.ensureServiceScopedLBForTrafficClass(svc, protocol, serviceLBExternalTraffic, "")
	}
	return last, nil
}

func serviceVPCName(svc *v1.Service, defaultVPC string) string {
	if name := svc.Annotations[util.VpcAnnotation]; name != "" {
		return name
	}
	if name := svc.Annotations[util.LogicalRouterAnnotation]; name != "" {
		return name
	}
	return defaultVPC
}

func (c *Controller) serviceScopedLoadBalancerNamesForVPC(vpcName string) ([]string, error) {
	services, err := c.servicesLister.Services(v1.NamespaceAll).List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list services for scoped load balancers in vpc %s: %w", vpcName, err)
	}
	names := make(set.Set[string])
	for _, svc := range services {
		if !serviceUsesScopedLB(svc) {
			continue
		}
		ownerKind := serviceScopedLBOwner(svc).kind
		if ownerKind != serviceLBOwnerKind && ownerKind != routerLBRuleLBOwnerKind && ownerKind != switchLBRuleLBOwnerKind {
			continue
		}
		vpc := serviceVPCName(svc, c.config.ClusterRouter)
		if ownerKind == switchLBRuleLBOwnerKind {
			// SwitchLBRule services resolve their VPC from the rule; never default to the cluster VPC.
			vpc = svc.Annotations[util.VpcAnnotation]
			if vpc == "" {
				vpc = svc.Annotations[util.LogicalRouterAnnotation]
			}
		}
		if vpc != vpcName {
			continue
		}
		for _, name := range serviceScopedLBNames(svc) {
			// NodePort attachments must be committed together with their
			// ingress guards by the owning Service, including on new subnets.
			if strings.HasSuffix(name, ":"+string(serviceLBNodePortTraffic)) {
				continue
			}
			names[name] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(names)), nil
}

func (c *Controller) attachServiceScopedLoadBalancersToRouter(vpcName string, lbNames ...string) error {
	if vpcName == "" || len(lbNames) == 0 {
		return nil
	}
	if err := c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpcName, ovsdb.MutateOperationInsert, lbNames...); err != nil {
		return fmt.Errorf("attach service-scoped load balancers to logical router %s: %w", vpcName, err)
	}
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list logical routers for service-scoped load balancer attachment: %w", err)
	}
	for _, vpc := range vpcs {
		if vpc.Name == vpcName {
			continue
		}
		if err := c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpc.Name, ovsdb.MutateOperationDelete, lbNames...); err != nil {
			return fmt.Errorf("detach service-scoped load balancers from logical router %s: %w", vpc.Name, err)
		}
	}
	return nil
}

func (c *Controller) detachServiceScopedLoadBalancersFromRouters(lbNames ...string) error {
	if len(lbNames) == 0 {
		return nil
	}
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list logical routers for service-scoped load balancer detachment: %w", err)
	}
	for _, vpc := range vpcs {
		if err := c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpc.Name, ovsdb.MutateOperationDelete, lbNames...); err != nil {
			return fmt.Errorf("detach service-scoped load balancers from logical router %s: %w", vpc.Name, err)
		}
	}
	return nil
}

func (c *Controller) serviceScopedSwitchNamesForVPC(vpcName string) (insertSwitches, deleteSwitches []string, err error) {
	subnets, err := c.subnetsLister.List(labels.Everything())
	if err != nil {
		return nil, nil, fmt.Errorf("list subnets for service-scoped load balancers in vpc %s: %w", vpcName, err)
	}
	for _, subnet := range subnets {
		if subnet.Name == c.config.NodeSwitch || !isOvnSubnet(subnet) {
			continue
		}
		if subnet.Spec.Vpc == vpcName && subnetEnablesServiceLB(subnet, c.config.EnableOvnLB) {
			insertSwitches = append(insertSwitches, subnet.Name)
		} else {
			deleteSwitches = append(deleteSwitches, subnet.Name)
		}
	}
	slices.Sort(insertSwitches)
	slices.Sort(deleteSwitches)
	return insertSwitches, deleteSwitches, nil
}

func (c *Controller) reconcileServiceScopedLoadBalancerAttachments(vpcName string, lbNames ...string) error {
	insertSwitches, deleteSwitches, err := c.serviceScopedSwitchNamesForVPC(vpcName)
	if err != nil {
		return err
	}
	for _, logicalSwitch := range insertSwitches {
		if err := c.updateServiceScopedSwitchLoadBalancers(logicalSwitch, ovsdb.MutateOperationInsert, lbNames...); err != nil {
			return fmt.Errorf("attach service-scoped load balancers to subnet %s: %w", logicalSwitch, err)
		}
	}
	for _, logicalSwitch := range deleteSwitches {
		if err := c.updateServiceScopedSwitchLoadBalancers(logicalSwitch, ovsdb.MutateOperationDelete, lbNames...); err != nil {
			return fmt.Errorf("detach service-scoped load balancers from subnet %s: %w", logicalSwitch, err)
		}
	}
	return nil
}

func (c *Controller) updateServiceScopedSwitchLoadBalancers(lsName string, op ovsdb.Mutator, lbNames ...string) error {
	if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(lsName, op, lbNames...); err != nil {
		if isMissingLogicalSwitchError(err) {
			klog.Infof("skip updating service-scoped load balancers on missing logical switch %s", lsName)
			return nil
		}
		return err
	}
	return nil
}

func isMissingLogicalSwitchError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not found logical switch")
}

func (c *Controller) switchLBRuleDesiredSwitches(vpcName, logicalSwitch string, attachSubnets []string) ([]string, error) {
	desiredSwitches := sortedStringSet(append([]string{logicalSwitch}, attachSubnets...)...)
	if vpcName != "" {
		insertSwitches, _, err := c.serviceScopedSwitchNamesForVPC(vpcName)
		if err != nil {
			return nil, err
		}
		for _, switchName := range insertSwitches {
			desiredSwitches.Insert(switchName)
		}
	}
	switches := make([]string, 0)
	for switchName := range desiredSwitches.All() {
		switches = append(switches, switchName)
	}
	return switches, nil
}

func (c *Controller) reconcileResourceScopedLoadBalancerAttachments(svc *v1.Service, vpcName, subnetName string, lbNames ...string) error {
	switch serviceScopedLBOwner(svc).kind {
	case switchLBRuleLBOwnerKind:
		logicalSwitch := svc.Annotations[util.LogicalSwitchAnnotation]
		if logicalSwitch == "" {
			logicalSwitch = subnetName
		}
		if logicalSwitch == "" {
			return fmt.Errorf("switch load balancer rule service %s/%s has no logical switch annotation", svc.Namespace, svc.Name)
		}
		attachSubnets, err := c.serviceScopedVipAttachSubnets(svc, logicalSwitch)
		if err != nil {
			return err
		}
		desiredSwitchNames, err := c.switchLBRuleDesiredSwitches(vpcName, logicalSwitch, attachSubnets)
		if err != nil {
			return err
		}
		desiredSwitches := sortedStringSet(desiredSwitchNames...)
		for switchName := range desiredSwitches.All() {
			if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(switchName, ovsdb.MutateOperationInsert, lbNames...); err != nil {
				return fmt.Errorf("attach resource-scoped load balancers to logical switch %s: %w", switchName, err)
			}
		}
		subnets, err := c.subnetsLister.List(labels.Everything())
		if err != nil {
			return fmt.Errorf("list logical switches for resource-scoped load balancer attachment: %w", err)
		}
		for _, subnet := range subnets {
			if !isOvnSubnet(subnet) {
				continue
			}
			if desiredSwitches.Contains(subnet.Name) {
				continue
			}
			if err := c.OVNNbClient.LogicalSwitchUpdateLoadBalancers(subnet.Name, ovsdb.MutateOperationDelete, lbNames...); err != nil {
				return fmt.Errorf("detach resource-scoped load balancers from logical switch %s: %w", subnet.Name, err)
			}
		}
		return nil
	case routerLBRuleLBOwnerKind:
		if vpcName == "" {
			return fmt.Errorf("router load balancer rule service %s/%s has no logical router annotation", svc.Namespace, svc.Name)
		}
		if err := c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpcName, ovsdb.MutateOperationInsert, lbNames...); err != nil {
			return fmt.Errorf("attach resource-scoped load balancers to logical router %s: %w", vpcName, err)
		}
		vpcs, err := c.vpcsLister.List(labels.Everything())
		if err != nil {
			return fmt.Errorf("list logical routers for resource-scoped load balancer attachment: %w", err)
		}
		for _, vpc := range vpcs {
			if vpc.Name == vpcName {
				continue
			}
			if err := c.OVNNbClient.LogicalRouterUpdateLoadBalancers(vpc.Name, ovsdb.MutateOperationDelete, lbNames...); err != nil {
				return fmt.Errorf("detach resource-scoped load balancers from logical router %s: %w", vpc.Name, err)
			}
		}
		// OVN health checks originate in the backend logical-switch datapath.
		// Keep the RLR load balancer attached to the router for external traffic,
		// and to the VPC switches so health-check traffic can reach its backends.
		return c.reconcileServiceScopedLoadBalancerAttachments(vpcName, lbNames...)
	default:
		if err := c.reconcileServiceScopedLoadBalancerAttachments(vpcName, lbNames...); err != nil {
			return err
		}
		// Internal LBs stay switch-only. NodePort LBs on logical-gateway or U2O
		// underlay subnets use the VPC router path; ordinary subnets use switch
		// attachment so the two ingress pipelines do not process the same VIP.
		if svc.Spec.Type != v1.ServiceTypeLoadBalancer {
			return c.detachServiceScopedLoadBalancersFromRouters(lbNames...)
		}

		// ClusterIP traffic is handled on each enabled logical switch, matching
		// the legacy VPC LB attachment. Attaching an internal LB to the router
		// makes host-network Service requests enter OVN through the join port and
		// changes the source address observed by the backend to the join IP.
		externalNames := make(set.Set[string])
		if svc.Spec.Type == v1.ServiceTypeLoadBalancer {
			for _, port := range svc.Spec.Ports {
				for _, family := range serviceScopedExternalLBFamilies(svc) {
					externalNames[serviceScopedLBNameForTrafficClassAndFamily(svc, port.Protocol, serviceLBExternalTraffic, family)] = struct{}{}
				}
			}
		}
		var routerLBNames, nonRouterLBNames []string
		for _, name := range lbNames {
			if _, ok := externalNames[name]; ok {
				routerLBNames = append(routerLBNames, name)
			} else {
				nonRouterLBNames = append(nonRouterLBNames, name)
			}
		}
		if err := c.detachServiceScopedLoadBalancersFromRouters(nonRouterLBNames...); err != nil {
			return err
		}
		if len(routerLBNames) == 0 {
			return nil
		}
		return c.attachServiceScopedLoadBalancersToRouter(vpcName, routerLBNames...)
	}
}

func (c *Controller) serviceScopedVipAttachSubnets(svc *v1.Service, subnetName string) ([]string, error) {
	if c.virtualIpsLister == nil {
		return nil, nil
	}
	vips, err := c.virtualIpsLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list vips for switch load balancer rule service %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	attachSubnets := make([]string, 0)
	for _, vip := range vips {
		if !vip.DeletionTimestamp.IsZero() || vip.Spec.Subnet != subnetName || !vipMatchesServiceAddress(vip, svc) {
			continue
		}
		attachSubnets = append(attachSubnets, vip.Spec.AttachSubnets...)
	}
	return normalizeVipAttachSubnets(attachSubnets), nil
}

func (c *Controller) deleteServiceScopedLoadBalancers(svc *v1.Service) error {
	if client, ok := c.OVNNbClient.(resourceLoadBalancerClient); ok {
		return client.ReconcileLoadBalancers(newServiceLoadBalancerReconciliation(svc).batch)
	}
	owner := serviceScopedLBOwner(svc)
	if owner.uid == "" {
		return nil
	}
	if err := c.OVNNbClient.DeleteLoadBalancers(owner.ownsLoadBalancer); err != nil {
		return fmt.Errorf("delete service-scoped load balancers for %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	if serviceUsesTrafficDistribution(svc) {
		if err := c.cleanupServiceTrafficDistributionState(svc); err != nil {
			return err
		}
	}
	if serviceUsesExternalLocalTemplate(svc) {
		if err := c.cleanupServiceExternalLocalTemplateState(svc); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) deleteServiceScopedLBTrafficClass(svc *v1.Service, protocol v1.Protocol, trafficClass serviceLBTrafficClass) error {
	owner := serviceScopedLBOwner(svc)
	if owner.uid == "" {
		return nil
	}
	name := serviceScopedLBNameForTrafficClass(svc, protocol, trafficClass)
	if err := c.OVNNbClient.DeleteLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		return owner.ownsLoadBalancer(lb) && (lb.Name == name || strings.HasPrefix(lb.Name, name+":"))
	}); err != nil {
		return fmt.Errorf("delete %s service-scoped load balancer for %s/%s: %w", trafficClass, svc.Namespace, svc.Name, err)
	}
	return nil
}

func (c *Controller) deleteServiceScopedLBExternalTraffic(svc *v1.Service) error {
	protocols := make(set.Set[v1.Protocol], len(svc.Spec.Ports))
	for _, port := range svc.Spec.Ports {
		protocols[port.Protocol] = struct{}{}
	}
	for protocol := range protocols {
		if err := c.deleteServiceScopedLBTrafficClass(svc, protocol, serviceLBExternalTraffic); err != nil {
			return err
		}
	}
	return nil
}

func serviceLBTrafficClassForVIP(classes map[string]serviceLBTrafficClass, vip string) serviceLBTrafficClass {
	if classes[vip] == serviceLBExternalTraffic {
		return serviceLBExternalTraffic
	}
	return serviceLBInternalTraffic
}

func (c *Controller) serviceLBMigrationCandidates(svc *v1.Service, protocol v1.Protocol, vpc *kubeovnv1.Vpc, trafficClass serviceLBTrafficClass) ([]string, error) {
	candidates := make([]string, 0, 6)
	seen := make(set.Set[string], 6)
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		candidates = append(candidates, name)
	}
	regular, session, err := c.legacyVpcLoadBalancerNames(vpc)
	if err != nil {
		return nil, err
	}
	add(regular[protocol])
	add(session[protocol])
	if serviceUsesScopedLB(svc) {
		add(serviceScopedLBNameForTrafficClass(svc, protocol, trafficClass))
		if trafficClass == serviceLBInternalTraffic {
			for _, family := range serviceScopedInternalLBFamilies(svc) {
				add(serviceScopedLBNameForTrafficClassAndFamily(svc, protocol, trafficClass, family))
			}
		}
		if trafficClass == serviceLBExternalTraffic {
			for _, family := range serviceScopedExternalLBFamilies(svc) {
				add(serviceScopedLBNameForTrafficClassAndFamily(svc, protocol, trafficClass, family))
			}
		}
	}
	return candidates, nil
}

func (c *Controller) cleanupLegacyVpcLoadBalancers(vpc *kubeovnv1.Vpc) error {
	regular, session, err := c.legacyVpcLoadBalancerNames(vpc)
	if err != nil {
		return err
	}
	statusFields := map[string]string{
		"tcpLoadBalancer":         regular[v1.ProtocolTCP],
		"udpLoadBalancer":         regular[v1.ProtocolUDP],
		"sctpLoadBalancer":        regular[v1.ProtocolSCTP],
		"tcpSessionLoadBalancer":  session[v1.ProtocolTCP],
		"udpSessionLoadBalancer":  session[v1.ProtocolUDP],
		"sctpSessionLoadBalancer": session[v1.ProtocolSCTP],
	}
	cleared := make(map[string]string)
	for field, name := range statusFields {
		if name == "" {
			continue
		}
		lb, err := c.OVNNbClient.GetLoadBalancer(name, true)
		if err != nil {
			return fmt.Errorf("get legacy vpc load balancer %s: %w", name, err)
		}
		if lb != nil {
			if len(lb.Vips) != 0 || !ovs.LoadBalancerMayBeLegacy(lb) {
				continue
			}
			deleted, err := c.OVNNbClient.DeleteLoadBalancerIfUnchanged(lb)
			if err != nil {
				return fmt.Errorf("delete empty legacy vpc load balancer %s: %w", name, err)
			}
			if !deleted {
				continue
			}
		}
		cleared[field] = ""
	}
	if len(cleared) == 0 {
		return nil
	}
	patch := map[string]any{"status": cleared}
	if vpc.ResourceVersion != "" {
		patch["metadata"] = map[string]string{"resourceVersion": vpc.ResourceVersion}
	}
	body, err := jsonv2.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal legacy load balancer status patch for vpc %s: %w", vpc.Name, err)
	}
	if _, err := c.config.KubeOvnClient.KubeovnV1().Vpcs().Patch(context.Background(), vpc.Name, types.MergePatchType, body, metav1.PatchOptions{}, "status"); err != nil {
		return fmt.Errorf("clear legacy load balancer status for vpc %s: %w", vpc.Name, err)
	}
	return nil
}

func (c *Controller) deleteLegacyVpcVIPs(vpcName string, vips []string) error {
	if vpcName == "" || len(vips) == 0 {
		return nil
	}
	vpc, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get vpc %s for legacy load balancer cleanup: %w", vpcName, err)
	}
	regular, session, err := c.legacyVpcLoadBalancerNames(vpc)
	if err != nil {
		return err
	}
	seen := make(set.Set[string], len(regular)+len(session))
	for _, loadBalancers := range []map[v1.Protocol]string{regular, session} {
		for _, name := range loadBalancers {
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			for _, vip := range vips {
				if err := c.OVNNbClient.LoadBalancerDeleteVip(name, vip, true); err != nil && !k8serrors.IsNotFound(err) {
					return fmt.Errorf("delete vip %s from legacy vpc load balancer %s: %w", vip, name, err)
				}
			}
		}
	}
	return nil
}

func (c *Controller) deleteStaleServiceScopedLoadBalancers(svc *v1.Service) error {
	owner := serviceScopedLBOwner(svc)
	if owner.uid == "" {
		return nil
	}
	desired := make(set.Set[string], len(svc.Spec.Ports)*4)
	for _, name := range serviceScopedLBNames(svc) {
		desired[name] = struct{}{}
	}
	if err := c.OVNNbClient.DeleteLoadBalancers(func(lb *ovnnb.LoadBalancer) bool {
		if !owner.ownsLoadBalancer(lb) {
			return false
		}
		_, ok := desired[lb.Name]
		return !ok
	}); err != nil {
		return fmt.Errorf("delete stale service-scoped load balancers for %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	return nil
}

func (c *Controller) cleanupServiceScopedLBVIPs(svc *v1.Service, desired map[string]set.Set[string]) error {
	owner := serviceScopedLBOwner(svc)
	lbs, err := c.OVNNbClient.ListLoadBalancers(owner.ownsLoadBalancer)
	if err != nil {
		return fmt.Errorf("list service-scoped load balancers for %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	for _, lb := range lbs {
		for vip := range lb.Vips {
			if strings.HasPrefix(vip, "^"+serviceTemplateVarRoot) {
				continue
			}
			if _, ok := desired[lb.Name][vip]; ok {
				continue
			}
			if err := c.OVNNbClient.LoadBalancerDeleteVip(lb.Name, vip, true); err != nil {
				return fmt.Errorf("delete stale vip %s from service-scoped load balancer %s: %w", vip, lb.Name, err)
			}
			if err := c.OVNNbClient.LoadBalancerDeleteIPPortMapping(lb.Name, vip); err != nil {
				return fmt.Errorf("delete stale vip %s mapping from service-scoped load balancer %s: %w", vip, lb.Name, err)
			}
		}
	}
	return nil
}

func (c *Controller) gcServiceTrafficDistributionVariables(services []*v1.Service) error {
	activePrefixes := make(set.Set[string], len(services))
	for _, svc := range services {
		if serviceUsesTemplateLB(svc) {
			activePrefixes[serviceTrafficDistributionVariablePrefix(svc)] = struct{}{}
		}
		if serviceUsesExternalLocalTemplate(svc) {
			activePrefixes[serviceExternalLocalTemplatePrefix(svc)] = struct{}{}
		}
	}
	if err := c.OVNNbClient.DeleteChassisTemplateVariables(func(name string) bool {
		if !strings.HasPrefix(name, serviceTemplateVarRoot) {
			return false
		}
		for prefix := range activePrefixes {
			if strings.HasPrefix(name, prefix) {
				return false
			}
		}
		return true
	}); err != nil {
		return fmt.Errorf("garbage collect service traffic distribution variables: %w", err)
	}
	return nil
}

func (c *Controller) deleteServiceLBMigrationVIP(svc *v1.Service, protocol v1.Protocol, currentLB, vip string, vpc *kubeovnv1.Vpc, trafficClass serviceLBTrafficClass) error {
	seen := make(set.Set[string])
	candidates, err := c.serviceLBMigrationCandidates(svc, protocol, vpc, trafficClass)
	if err != nil {
		return err
	}
	for _, legacyLB := range candidates {
		if legacyLB == "" || legacyLB == currentLB {
			continue
		}
		if _, ok := seen[legacyLB]; ok {
			continue
		}
		seen[legacyLB] = struct{}{}
		lb, err := c.OVNNbClient.GetLoadBalancer(legacyLB, true)
		if err != nil {
			return fmt.Errorf("get old load balancer %s for vip %s: %w", legacyLB, vip, err)
		}
		if !serviceMayDeleteVIP(svc, lb) {
			continue
		}
		if err := c.OVNNbClient.DeleteLoadBalancerVIPsIfUnchanged(lb, []string{vip}); err != nil {
			return fmt.Errorf("delete vip %s from old load balancer %s: %w", vip, legacyLB, err)
		}
	}
	return nil
}

func serviceScopedLBNames(svc *v1.Service) []string {
	names := make([]string, 0, len(svc.Spec.Ports)*2)
	seen := make(set.Set[string], len(svc.Spec.Ports))
	ownerKind := serviceScopedLBOwner(svc).kind
	for _, port := range svc.Spec.Ports {
		trafficClasses := []serviceLBTrafficClass{serviceLBInternalTraffic}
		if ownerKind == switchLBRuleLBOwnerKind || ownerKind == routerLBRuleLBOwnerKind {
			trafficClasses = []serviceLBTrafficClass{serviceLBExternalTraffic}
		} else if svc.Spec.Type == v1.ServiceTypeLoadBalancer || serviceUsesDistributedLB(svc) {
			trafficClasses = append(trafficClasses, serviceLBExternalTraffic)
		}
		if serviceHasNodePorts(svc) {
			trafficClasses = append(trafficClasses, serviceLBNodePortTraffic)
		}
		for _, trafficClass := range trafficClasses {
			if trafficClass == serviceLBNodePortTraffic && port.NodePort == 0 {
				continue
			}
			families := []string{""}
			switch trafficClass {
			case serviceLBInternalTraffic:
				families = serviceScopedInternalLBFamilies(svc)
			case serviceLBExternalTraffic:
				families = serviceScopedExternalLBFamilies(svc)
			}
			for _, family := range families {
				name := serviceScopedLBNameForTrafficClassAndFamily(svc, port.Protocol, trafficClass, family)
				if _, ok := seen[name]; ok {
					continue
				}
				seen[name] = struct{}{}
				names = append(names, name)
			}
		}
	}
	return names
}

func sortedStringSet(items ...string) *sorted.Set[string] {
	values := sorted.NewSet[string](cmp.Compare)
	for _, item := range items {
		values.Insert(item)
	}
	return values
}
