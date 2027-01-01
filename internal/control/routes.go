package control

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/admission"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	maxInterfaceRoutes = 512
)

type routePolicy struct {
	uid           string
	gen, priority int64
	target        *api.RouteTarget
	rules         []api.RouteRule
}

func (c *Controller) routesForPod(ctx context.Context, p *core.Pod, plan model.Snapshot, ports []model.Port) error {
	var ns core.Namespace
	var tenant api.PodRoutePolicyList
	var global api.ClusterPodRoutePolicyList
	if err := c.Get(ctx, client.ObjectKey{Name: p.Namespace}, &ns); err != nil {
		return err
	}
	if err := c.List(ctx, &tenant, client.InNamespace(p.Namespace)); err != nil {
		return err
	}
	if err := c.List(ctx, &global); err != nil {
		return err
	}
	var policies []routePolicy
	for _, r := range tenant.Items {
		policies = append(policies, routePolicy{string(r.UID), r.Generation, r.Spec.Priority, r.Spec.Target, r.Spec.Routes})
	}
	for _, r := range global.Items {
		policies = append(policies, routePolicy{string(r.UID), r.Generation, r.Spec.Priority, &r.Spec.Target, r.Spec.Routes})
	}
	slices.SortFunc(policies, func(a, b routePolicy) int {
		if a.priority == b.priority {
			return strings.Compare(a.uid, b.uid)
		}
		return cmp.Compare(a.priority, b.priority)
	})
	routes := map[string]api.AttachedRoute{}
	segments := map[string]model.Segment{}
	for _, s := range plan.Segments {
		segments[s.Switch] = s
	}
	var connected []netip.Prefix
	for _, port := range ports {
		for _, addr := range port.Addresses {
			connected = append(connected, addr.Masked())
			if !port.Primary {
				continue
			}
			gateway := segments[port.Switch].Gateway(model.Family(addr.Addr()))
			if !gateway.IsValid() {
				continue
			}
			dst := netip.PrefixFrom(gateway, 0).Masked().String()
			routes[dst] = api.AttachedRoute{Dst: dst, Via: gateway.String(), InterfaceName: port.Interface}
		}
	}
	var protected []netip.Prefix
	for _, port := range ports {
		if !port.Primary {
			continue
		}
		seg := segments[port.Switch]
		for _, prefix := range seg.ServiceRoutes {
			if slices.ContainsFunc(connected, prefix.Overlaps) {
				continue
			}
			for _, via := range seg.ServiceGateways {
				if via.BitLen() != prefix.Addr().BitLen() || !slices.ContainsFunc(port.Addresses, func(a netip.Prefix) bool { return a.Contains(via) }) {
					continue
				}
				routes[prefix.String()] = api.AttachedRoute{Dst: prefix.String(), Via: via.String(), InterfaceName: port.Interface}
				protected = append(protected, prefix)
			}
		}
	}
	precedence := map[string]int64{}
	for _, policy := range policies {
		t := policy.target
		if t != nil {
			if !model.Match(t.NamespaceSelector, ns.Labels) || !model.Match(t.NodeSelector, plan.Host.Labels) || !model.Match(t.PodSelector, p.Labels) {
				continue
			}
			if v := t.PodRef; v != nil && (v.Name != p.Name || v.UID != string(p.UID) || v.Namespace != "" && v.Namespace != p.Namespace) {
				continue
			}
			match, err := admission.Workload(ctx, c.Client, p, t.WorkloadRef)
			if err != nil {
				return err
			}
			if !match {
				continue
			}
		}
		var port *model.Port
		for i, v := range ports {
			s := segments[v.Switch]
			if t == nil && !v.Primary {
				continue
			}
			if t != nil && (t.InterfaceName != "" && t.InterfaceName != v.Interface || t.NetworkRef != "" && t.NetworkRef != s.Network || t.SubnetRef != "" && t.SubnetRef != s.Name) {
				continue
			}
			if port != nil {
				return fmt.Errorf("ambiguous route target in %s", policy.uid)
			}
			port = &ports[i]
		}
		if port == nil {
			continue
		}
		for _, rule := range policy.rules {
			prefix, err := netip.ParsePrefix(rule.Dst)
			if err != nil {
				return err
			}
			prefix = prefix.Masked()
			if slices.ContainsFunc(protected, func(p netip.Prefix) bool { return prefix.Bits() >= p.Bits() && p.Contains(prefix.Addr()) }) || slices.Contains(connected, prefix) || prefix.Addr().IsMulticast() || prefix.Addr().IsLinkLocalUnicast() {
				return fmt.Errorf("protected route %s", prefix)
			}
			via, err := netip.ParseAddr(rule.Via)
			if rule.Via == api.RouteViaSubnetGateway {
				via = segments[port.Switch].Gateway(model.Family(prefix.Addr()))
			} else if err != nil {
				return err
			}
			if !via.IsValid() || via.BitLen() != prefix.Addr().BitLen() || !slices.ContainsFunc(port.Addresses, func(p netip.Prefix) bool { return p.Contains(via) && p.Addr() != via }) {
				return fmt.Errorf("unreachable gateway %s", via)
			}
			key := prefix.String()
			r := api.AttachedRoute{Dst: key, Via: via.String(), Metric: rule.Metric, InterfaceName: port.Interface, PolicyUID: policy.uid, PolicyGeneration: policy.gen}
			if old, ok := routes[key]; ok {
				if rule.Action == api.RouteActionReplace && rule.Metric == 0 {
					r.Metric = old.Metric
				}
				if old.Via == r.Via && old.InterfaceName == r.InterfaceName && old.Metric == r.Metric {
					continue
				}
				if rule.Action != api.RouteActionReplace || old.PolicyUID != "" && precedence[key] == policy.priority {
					return fmt.Errorf("route conflict for %s", key)
				}
			} else if rule.Action == api.RouteActionReplace {
				return fmt.Errorf("cannot replace absent route %s", key)
			}
			routes[key] = r
			precedence[key] = policy.priority
		}
	}
	for i := range ports {
		for _, route := range routes {
			if route.InterfaceName == ports[i].Interface {
				ports[i].Routes = append(ports[i].Routes, route)
			}
		}
		slices.SortFunc(ports[i].Routes, func(a, b api.AttachedRoute) int { return strings.Compare(a.Dst, b.Dst) })
		if len(ports[i].Routes) > maxInterfaceRoutes {
			return fmt.Errorf("too many routes on %s", ports[i].Interface)
		}
	}
	return nil
}
