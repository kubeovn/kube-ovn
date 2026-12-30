package controller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	sourceRangesSeparator = ","

	reasonSourceRangesValid   = "SourceRangesValid"
	reasonSourceRangesInvalid = "SourceRangesInvalid"
)

// parseSourceRanges returns the masked, sorted and deduplicated CIDRs.
func parseSourceRanges(ranges []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(ranges))
	for _, value := range ranges {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("parse source range %q: %w", value, err)
		}
		if prefix.Addr().Is4In6() {
			return nil, fmt.Errorf("source range %q is an IPv4-mapped IPv6 CIDR", value)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	slices.SortFunc(prefixes, netip.Prefix.Compare)
	return slices.Compact(prefixes), nil
}

// setRouterLBRuleSourceFilter publishes the filter on the generated Service, or removes a previous one.
func setRouterLBRuleSourceFilter(svc *v1.Service, ranges []netip.Prefix, externalSubnet string) {
	if len(ranges) == 0 {
		delete(svc.Annotations, util.RouterLBRuleSourceRangesAnnotation)
		delete(svc.Annotations, util.RouterLBRuleExternalSubnetAnnotation)
		return
	}
	svc.Annotations[util.RouterLBRuleSourceRangesAnnotation] = joinPrefixes(ranges, sourceRangesSeparator)
	svc.Annotations[util.RouterLBRuleExternalSubnetAnnotation] = externalSubnet
}

func routerLBRuleSourceFilterChanged(oldSvc, newSvc *v1.Service) bool {
	return oldSvc.Annotations[util.RouterLBRuleSourceRangesAnnotation] != newSvc.Annotations[util.RouterLBRuleSourceRangesAnnotation] ||
		oldSvc.Annotations[util.RouterLBRuleExternalSubnetAnnotation] != newSvc.Annotations[util.RouterLBRuleExternalSubnetAnnotation]
}

func setRouterLBRuleCondition(rlr *kubeovnv1.RouterLBRule, status v1.ConditionStatus, reason, message string) {
	conditions := kubeovnv1.Conditions(rlr.Status.Conditions)
	conditions.SetCondition(kubeovnv1.Validated, status, reason, message, rlr.Generation)
	rlr.Status.Conditions = conditions
}

func (c *Controller) rejectRouterLBRuleSourceRanges(rlr *kubeovnv1.RouterLBRule, reason error) error {
	rejected := rlr.DeepCopy()
	setRouterLBRuleCondition(rejected, v1.ConditionFalse, reasonSourceRangesInvalid, reason.Error())
	if _, err := c.config.KubeOvnClient.KubeovnV1().RouterLBRules().UpdateStatus(context.Background(), rejected, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update status of RouterLBRule %s: %w", rlr.Name, err)
	}
	return nil
}

// reconcileRouterLBRuleSourceRanges adds the source filter to the transaction that publishes the VIP.
func (c *Controller) reconcileRouterLBRuleSourceRanges(ctx *endpointSliceReconcileContext) error {
	svc := ctx.service
	value := svc.Annotations[util.RouterLBRuleSourceRangesAnnotation]
	if value == "" || serviceScopedLBOwner(svc).kind != routerLBRuleLBOwnerKind {
		return nil
	}
	if ctx.lbReconciliation == nil {
		return errors.New("RouterLBRule source ranges require atomic reconciliation")
	}
	// The annotation is user-writable and ends up in an ACL match, so parse it again.
	ranges, err := parseSourceRanges(strings.Split(value, sourceRangesSeparator))
	if err != nil {
		return fmt.Errorf("service %s/%s: %w", svc.Namespace, svc.Name, err)
	}
	logicalSwitch := svc.Annotations[util.RouterLBRuleExternalSubnetAnnotation]
	// A guard for a missing switch is never created, which would leave the VIP open.
	exists, err := c.OVNNbClient.LogicalSwitchExists(logicalSwitch)
	if err != nil {
		return fmt.Errorf("get external logical switch %q: %w", logicalSwitch, err)
	}
	if !exists {
		return fmt.Errorf("external logical switch %q of service %s/%s does not exist", logicalSwitch, svc.Namespace, svc.Name)
	}
	batch := &ctx.lbReconciliation.batch
	for _, vip := range ctx.profile.lbVips {
		guards, err := sourceRangeGuards(logicalSwitch, vip, svc.Spec.Ports, ranges)
		if err != nil {
			return err
		}
		batch.IngressGuards = append(batch.IngressGuards, guards...)
	}
	return nil
}

func sourceRangeGuards(logicalSwitch, vip string, ports []v1.ServicePort, ranges []netip.Prefix) ([]ovs.LoadBalancerIngressGuard, error) {
	addr, err := netip.ParseAddr(vip)
	if err != nil {
		return nil, fmt.Errorf("parse VIP %q: %w", vip, err)
	}
	family := "ip4"
	if addr.Is6() {
		family = "ip6"
	}
	allowed := slices.DeleteFunc(slices.Clone(ranges), func(prefix netip.Prefix) bool {
		return prefix.Addr().Is4() != addr.Is4()
	})
	if slices.ContainsFunc(allowed, func(prefix netip.Prefix) bool { return prefix.Bits() == 0 }) {
		return nil, nil
	}

	guards := make([]ovs.LoadBalancerIngressGuard, 0, 2*len(ports))
	for _, port := range ports {
		match := fmt.Sprintf("%s.dst == %s && %s.dst == %d", family, addr, portProtocol(string(port.Protocol)), port.Port)
		guards = append(guards, ovs.LoadBalancerIngressGuard{
			LogicalSwitch: logicalSwitch,
			Match:         match,
			Action:        ovnnb.ACLActionDrop,
			Priority:      ovs.LoadBalancerIngressGuardDropPriority,
		})
		if len(allowed) == 0 {
			continue
		}
		guards = append(guards, ovs.LoadBalancerIngressGuard{
			LogicalSwitch: logicalSwitch,
			Match:         fmt.Sprintf("%s && %s.src == {%s}", match, family, joinPrefixes(allowed, ", ")),
			// Pass keeps the policies in later tiers effective.
			Action:   ovnnb.ACLActionPass,
			Priority: ovs.LoadBalancerIngressGuardPassPriority,
		})
	}
	return guards, nil
}

func joinPrefixes(prefixes []netip.Prefix, separator string) string {
	values := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		values = append(values, prefix.String())
	}
	return strings.Join(values, separator)
}

// gcRouterLBRuleIngressGuards removes the LBs and guards of rules whose deletion was missed.
func (c *Controller) gcRouterLBRuleIngressGuards() error {
	client, ok := c.OVNNbClient.(interface {
		resourceLoadBalancerClient
		ListAcls(string, map[string]string) ([]ovnnb.ACL, error)
	})
	if !ok {
		return nil
	}
	acls, err := client.ListAcls("", map[string]string{
		ovs.LoadBalancerIngressGuardExternalID: "true",
		serviceLBOwnerKindID:                   routerLBRuleLBOwnerKind,
	})
	if err != nil {
		return err
	}
	for _, acl := range acls {
		name, uid := acl.ExternalIDs[serviceLBNameExternalID], acl.ExternalIDs[serviceLBOwnerExternalID]
		if name == "" || uid == "" {
			continue
		}
		live, err := c.routerLBRuleOwnsGuards(name, uid)
		if err != nil {
			return err
		}
		if live {
			continue
		}
		stale := &v1.Service{Namespace: acl.ExternalIDs[serviceLBNamespaceID], Name: generateRlrSvcName(name)}
		setServiceScopedLBOwner(stale, routerLBRuleLBOwnerKind, name, uid)
		if err := client.ReconcileLoadBalancers(newServiceLoadBalancerReconciliation(stale).batch); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) routerLBRuleOwnsGuards(name, uid string) (bool, error) {
	if !c.config.EnableOvnLB {
		return false, nil
	}
	rlr, err := c.routerLBRuleLister.Get(name)
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return string(rlr.UID) == uid, nil
}
