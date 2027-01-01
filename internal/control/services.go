package control

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	networking "k8s.io/api/networking/v1"
)

func networkService(n api.Network, sub api.SubnetSpec) bool {
	return n.Spec.ServiceScope == api.ServiceScopeNetwork && (sub.ServiceScope == "" || sub.ServiceScope == api.ServiceScopeNetwork) &&
		sub.AddressMode != api.AddressModeMACOnly && (sub.Type != api.SubnetTypeL2 || sub.ServiceRange != "")
}

func (t *topology) serviceGateways(ctx context.Context, seg *model.Segment, n api.Network, h model.Host) error {
	if seg.Spec.ServiceRange == "" || seg.Spec.ServiceScope == api.ServiceScopeDisabled {
		return nil
	}
	index, err := t.ordinal(ctx, serviceScope+"/"+seg.UID, h.UID)
	if err != nil {
		return err
	}
	if !networkService(n, seg.Spec) {
		seg.Router = servicePrefix + seg.Switch
	}
	for _, raw := range []string{seg.Spec.ServiceRange, seg.Spec.SecondaryServiceRange} {
		if raw == "" {
			continue
		}
		pool, err := ipam.Parse(raw)
		if err != nil {
			return err
		}
		ip, err := pool.At(index)
		if err != nil {
			return err
		}
		p, err := seg.Prefix(ip)
		if err != nil {
			return err
		}
		if ip == p.Masked().Addr() || ip.Is4() && ip == ipam.RangeOf(p).Last || slices.ContainsFunc(seg.ServiceGateways, func(other netip.Addr) bool { return other.BitLen() == ip.BitLen() }) {
			return fmt.Errorf("invalid service router address %s", ip)
		}
		seg.ServiceGateways = append(seg.ServiceGateways, ip)
	}
	if len(seg.ServiceGateways) != len(seg.Prefixes) {
		return fmt.Errorf("missing service gateway family on %s", seg.Name)
	}
	return nil
}

// Reserve the cluster's ServiceCIDRs on L2 primary interfaces even when
// their default gateway is external. New Services then require no Pod churn.
func (t *topology) servicePaths(ctx context.Context, plan *model.Snapshot) error {
	var ranges networking.ServiceCIDRList
	if err := t.List(ctx, &ranges); err != nil {
		return err
	}
	var cidrs []netip.Prefix
	for _, r := range ranges.Items {
		for _, raw := range r.Spec.CIDRs {
			p, err := netip.ParsePrefix(raw)
			if err != nil {
				return err
			}
			if !slices.Contains(cidrs, p) {
				cidrs = append(cidrs, p)
			}
		}
	}
	for i := range plan.Segments {
		seg := &plan.Segments[i]
		if seg.Transit || seg.Spec.Type == api.SubnetTypeL2 && len(seg.ServiceGateways) == 0 {
			continue
		}
		for _, dst := range cidrs {
			if !slices.ContainsFunc(seg.Prefixes, func(p netip.Prefix) bool { return p.Addr().BitLen() == dst.Addr().BitLen() }) {
				continue
			}
			if slices.ContainsFunc(seg.Prefixes, dst.Overlaps) {
				return fmt.Errorf("ServiceCIDR %s overlaps %s", dst, seg.Name)
			}
			seg.Routes = append(seg.Routes, model.Route{Dst: dst.String(), Via: model.DiscardNextHop, Table: seg.Switch, Service: true})
			if seg.Spec.Type == api.SubnetTypeL2 {
				seg.ServiceRoutes = append(seg.ServiceRoutes, dst)
			}
		}
		if seg.Spec.ServiceScope != api.ServiceScopeNetwork {
			continue
		}
		for _, other := range t.subnets {
			if other.Spec.NetworkRef != seg.Network || other.Name == seg.Name || other.DeletionTimestamp != nil ||
				other.Spec.ServiceScope == api.ServiceScopeDisabled || other.Spec.ServiceScope == api.ServiceScopeSubnet ||
				other.Spec.Type == api.SubnetTypeL2 && other.Spec.ServiceRange == "" {
				continue
			}
			for _, raw := range other.Spec.CIDRs {
				p, err := netip.ParsePrefix(raw)
				if err != nil {
					return err
				}
				if seg.Spec.Type == api.SubnetTypeL2 {
					seg.ServiceRoutes = append(seg.ServiceRoutes, p)
				}
				if other.Spec.Type == api.SubnetTypeL2 {
					seg.L2Destinations = append(seg.L2Destinations, p)
				}
			}
		}
	}
	return nil
}

// An L2 address has no node prefix. Route cross-subnet Service traffic to
// the router on the node that holds the attachment.
func (t *topology) l2Destinations(ctx context.Context, plan *model.Snapshot) error {
	for i := range plan.Segments {
		seg := &plan.Segments[i]
		if len(seg.L2Destinations) == 0 || seg.Spec.L3Mode == api.L3ModeRoute {
			continue
		}
		for _, n := range t.networks {
			if n.Name != seg.Network {
				continue
			}
			for _, tr := range n.Spec.Transports {
				if tr.Name != seg.Spec.TransportRef || tr.Transit == nil {
					continue
				}
				id := model.ID(n.UID, tr.Name)
				for _, s := range t.subnets {
					if s.Spec.NetworkRef != n.Name || s.Spec.Type != api.SubnetTypeL2 || s.Name == seg.Name || !networkService(n, s.Spec) || s.DeletionTimestamp != nil {
						continue
					}
					for _, addr := range t.sources[string(s.UID)] {
						if addr.NodeUID == plan.Host.UID {
							continue
						}
						_, hops, err := t.transit(ctx, id, addr.NodeUID, tr.Transit)
						if err != nil {
							return err
						}
						for _, hop := range hops {
							if addr.IP.BitLen() == hop.BitLen() {
								dst := netip.PrefixFrom(addr.IP, addr.IP.BitLen())
								seg.Routes = append(seg.Routes, model.Route{Dst: dst.String(), Via: hop.String(), Out: transitPortPrefix + id, Table: seg.Switch, Service: true})
							}
						}
					}
				}
			}
		}
	}
	return nil
}
