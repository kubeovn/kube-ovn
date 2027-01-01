package control

import (
	"context"
	"fmt"
	"net/netip"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func nativeRef(spec api.SubnetSpec) string {
	if spec.L3Mode == api.L3ModeRoute {
		return spec.RouteRef
	}
	return spec.NativeInteropRef
}

func nativePool(e *api.EgressPolicySpec) *api.Transit {
	return &api.Transit{CIDR: e.NativeTransit.CIDR, SecondaryCIDR: e.NativeTransit.SecondaryCIDR}
}

// One router-to-host link per route profile keeps unencapsulated traffic
// off the service subnet's host port and its egress NAT rules.
func (t *topology) nativeLink(ctx context.Context, n api.Network, link model.Segment, ref string, h model.Host) (model.Segment, error) {
	for _, profile := range n.Spec.RouteProfiles {
		if profile.Name != ref {
			continue
		}
		for _, node := range profile.Nodes {
			if node.Node != h.Name {
				continue
			}
			src, err := source(api.Transport{Source: node.Source}, h)
			if err != nil {
				return link, err
			}
			node.Source = src
			link.RouteNode = node
			for _, sub := range t.subnets {
				if sub.DeletionTimestamp == nil && sub.Spec.NetworkRef == n.Name && nativeRef(sub.Spec) == ref {
					link.NativeCIDRs = append(link.NativeCIDRs, sub.Spec.CIDRs...)
				}
			}
			link.Transit = true
			link.UID = model.ID(n.UID, nativeScope, ref)
			link.Name = "native-" + link.UID
			link.Switch = nativeSwitchPrefix + link.UID
			link.HostName = nativeLinkPrefix + link.UID[:hostIDLength]
			link.HostMAC = model.MAC(link.UID, h.UID, hostMACKey)
			link.GatewayMAC = model.MAC(link.UID, h.UID, routerMACKey)
			index, err := t.ordinal(ctx, nativeScope+"/"+link.UID, h.UID)
			if err != nil {
				return link, err
			}
			for _, cidr := range []string{profile.LinkPool, profile.SecondaryLinkPool} {
				if cidr == "" {
					continue
				}
				aggregate, err := netip.ParsePrefix(cidr)
				if err != nil {
					return link, err
				}
				prefix, err := ipam.Block(aggregate, aggregate.Addr().BitLen()-2, index)
				if err != nil {
					return link, err
				}
				gw := prefix.Addr().Next()
				link.Prefixes = append(link.Prefixes, prefix)
				link.Gateways = append(link.Gateways, gw)
				link.Hosts = append(link.Hosts, gw.Next())
			}
			return link, nil
		}
	}
	return link, fmt.Errorf("no native route profile %s on %s", ref, h.Name)
}
