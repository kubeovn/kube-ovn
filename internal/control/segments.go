package control

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/types"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/ipam"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

const (
	routerPrefix        = "lr-"
	switchPrefix        = "ls-"
	transitSwitchPrefix = "tr-"
	nativeSwitchPrefix  = "rt-"
	hostLinkPrefix      = "kh"
	nativeLinkPrefix    = "kr"
	routerMACKey        = "lr"
	hostMACKey          = "host"
	servicePrefix       = "svc-"
	gatewayPrefix       = "gateway-"
	transitPortPrefix   = model.RouterPortPrefix + transitSwitchPrefix
	hostIDLength        = 12
	defaultMTU          = 1400
)

func (t *topology) plan(ctx context.Context, h model.Host, backend string) (model.Snapshot, error) {
	t.reserved = map[types.UID]bool{}
	plan := model.Snapshot{Host: h, Backend: backend, Profiles: map[string]api.FabricProfileSpec{}, Native: map[string]api.RouteNode{}}
	for _, n := range t.networks {
		if n.DeletionTimestamp != nil || !model.Match(n.Spec.NodeSelector, h.Labels) {
			continue
		}
		vrf, table, err := t.domain(ctx, n)
		if err != nil {
			return plan, err
		}
		base := model.Segment{NetworkUID: string(n.UID), Network: n.Name, Router: routerPrefix + model.ID(n.UID), VRF: vrf, Table: table, Node: h.Name, Fabric: n.Spec.FabricRef, MTU: defaultMTU}
		receivers := map[string]bool{}
		localTransit := false
		links := map[string]model.Segment{}
		var access []model.Segment
		for _, s := range t.subnets {
			if s.Spec.NetworkRef != n.Name || s.DeletionTimestamp != nil {
				continue
			}
			needsTransit := s.Spec.Type == api.SubnetTypeL3 && s.Spec.L3Mode != api.L3ModeRoute || s.Spec.Type == api.SubnetTypeL2 && networkService(n, s.Spec)
			if needsTransit {
				receivers[s.Spec.TransportRef] = true
			}
			if !model.Match(s.Spec.NodeSelector, h.Labels) {
				continue
			}
			localTransit = localTransit || needsTransit
			seg := base
			seg.Name = s.Name
			seg.UID = string(s.UID)
			seg.SubnetGeneration = s.Generation
			seg.Switch = switchPrefix + model.ID(s.UID)
			seg.Spec = s.Spec
			if seg.Spec.ServiceScope == "" {
				seg.Spec.ServiceScope = n.Spec.ServiceScope
			}
			if n.Spec.ServiceScope == api.ServiceScopeSubnet && seg.Spec.ServiceScope == api.ServiceScopeNetwork {
				seg.Spec.ServiceScope = api.ServiceScopeSubnet
			}
			if n.Spec.ServiceScope == api.ServiceScopeDisabled {
				seg.Spec.ServiceScope = api.ServiceScopeDisabled
			}
			if s.Spec.MTU != 0 {
				seg.MTU = int(s.Spec.MTU)
			}
			seg.GatewayMAC = model.MAC(s.UID, h.UID, routerMACKey)
			seg.HostMAC = model.MAC(s.UID, h.UID, hostMACKey)
			seg.Prefixes, err = t.block(ctx, &n, &s, h.UID)
			if err != nil {
				return plan, err
			}
			if s.Spec.Type == api.SubnetTypeL3 {
				seg.HostName = hostLinkPrefix + model.ID(s.UID)[:hostIDLength]
				for _, p := range seg.Prefixes {
					gw := p.Addr().Next()
					seg.Gateways = append(seg.Gateways, gw)
					seg.Hosts = append(seg.Hosts, gw.Next())
				}
				if s.Spec.EgressRef != "" {
					e, ok := t.egress[s.Spec.EgressRef]
					if !ok || e.NetworkRef != n.Name {
						return plan, fmt.Errorf("missing egress policy %s", s.Spec.EgressRef)
					}
					seg.Egress = &e
					seg.EgressUID = t.egressIDs[s.Spec.EgressRef]
					seg.EgressSources = t.sources[seg.UID]
					if e.Mode == api.EgressModeLocal || model.Match(e.GatewaySelector, h.Labels) {
						index, err := t.ordinal(ctx, gatewayScope+"/"+string(n.UID), h.UID)
						if err != nil {
							return plan, err
						}
						seg.GatewayIndex = index + 1
					}
				}
				if ref := nativeRef(s.Spec); ref != "" {
					if _, ok := links[ref]; !ok {
						link, err := t.nativeLink(ctx, n, base, ref, h)
						if err != nil {
							return plan, err
						}
						links[ref] = link
						access = append(access, link)
					}
					plan.Native[seg.UID] = links[ref].RouteNode
					if e := seg.Egress; e != nil && e.Mode == api.EgressModeCentralized && seg.Spec.L3Mode == api.L3ModeRoute {
						if e.NativeTransit == nil {
							return plan, fmt.Errorf("centralized Route egress %s requires nativeTransit", s.Name)
						}
						id := model.ID(n.UID, egressScope, seg.EgressUID)
						if !slices.ContainsFunc(access, func(v model.Segment) bool { return v.UID == id }) {
							tr := base
							tr.Transit = true
							tr.NativeTransit = e.NativeTransit
							tr.UID = id
							tr.Name = gatewayPrefix + id
							tr.Switch = transitSwitchPrefix + id
							tr.GatewayMAC = model.MAC(id, h.UID)
							tr.Prefixes, tr.Gateways, err = t.transit(ctx, id, h.UID, nativePool(e))
							if err != nil {
								return plan, err
							}
							access = append(access, tr)
						}
					}
				}
			} else {
				if err = t.layer2(ctx, &seg, &n, &s, h); err != nil {
					return plan, err
				}
			}
			access = append(access, seg)
		}
		if len(access) == 0 {
			continue
		}
		for _, tr := range n.Spec.Transports {
			if !localTransit || !receivers[tr.Name] {
				continue
			}
			if tr.Transit == nil {
				return plan, fmt.Errorf("missing transit on %s", tr.Name)
			}
			seg := base
			seg.Name = tr.Name
			seg.Transit = true
			seg.UID = model.ID(n.UID, tr.Name)
			seg.Switch = transitSwitchPrefix + seg.UID
			seg.GatewayMAC = model.MAC(n.UID, tr.Name, h.UID)
			seg.Spec.TransportRef = tr.Name
			seg.Spec.ImportRTs = tr.Transit.ImportRTs
			seg.Spec.ExportRTs = tr.Transit.ExportRTs
			seg.VNI = int(tr.Transit.VNI)
			seg.Prefixes, seg.Gateways, err = t.transit(ctx, seg.UID, h.UID, tr.Transit)
			if err != nil {
				return plan, err
			}
			access = append(access, seg)
		}
		for i := range access {
			seg := &access[i]
			if seg.VNI != 0 {
				f, ok := t.profiles[seg.Fabric]
				if !ok {
					return plan, fmt.Errorf("missing fabric %s", seg.Fabric)
				}
				plan.Profiles[seg.Fabric] = f
				seg.UDP = int(f.VXLANPort)
				if seg.UDP == 0 {
					seg.UDP = routing.DefaultVXLANPort
				}
				for _, tr := range n.Spec.Transports {
					if tr.Name == seg.Spec.TransportRef {
						seg.Source, err = source(tr, h)
						if err != nil {
							return plan, err
						}
					}
				}
				if seg.Source.Address == "" || len(f.AllowedInterfaces) > 0 && !slices.Contains(f.AllowedInterfaces, seg.Source.Interface) {
					return plan, fmt.Errorf("no permitted VTEP on %s", seg.Name)
				}
				for domain, key := range map[string]string{api.DomainFabricVNI: seg.Fabric, api.DomainNodeVNI: h.UID} {
					if err = t.reserve(ctx, domain, key+"/"+strconv.Itoa(seg.VNI), seg.NetworkUID, seg.UID); err != nil {
						return plan, err
					}
				}
			}
			if seg.Spec.Type == api.SubnetTypeL3 || seg.Spec.Type == api.SubnetTypeL2 && networkService(n, seg.Spec) {
				if err := t.routes(ctx, seg, &n, h, links); err != nil {
					return plan, err
				}
			}
		}
		plan.Segments = append(plan.Segments, access...)
	}
	err := t.servicePaths(ctx, &plan)
	return plan, err
}

func (t *topology) layer2(ctx context.Context, seg *model.Segment, n *api.Network, s *api.Subnet, h model.Host) error {
	seg.VNI = int(s.Spec.VNI)
	if err := t.serviceGateways(ctx, seg, *n, h); err != nil {
		return err
	}
	if d := s.Spec.DHCP; d != nil && d.IPv4 != nil && d.IPv4.Mode == api.DHCPModeOVNNative && d.IPv4.ServerAddressRange != "" {
		pool, err := ipam.Parse(d.IPv4.ServerAddressRange)
		if err != nil {
			return err
		}
		index, err := t.ordinal(ctx, dhcpScope+"/"+seg.UID, h.UID)
		if err != nil {
			return err
		}
		seg.DHCPServer, err = pool.At(index)
		if err != nil {
			return err
		}
	}
	if g := s.Spec.Gateway; g != nil && g.Mode == api.GatewayModeExternal {
		for _, v := range []string{g.Address, g.SecondaryAddress} {
			if v != "" {
				ip, err := netip.ParseAddr(v)
				if err != nil {
					return err
				}
				seg.Gateways = append(seg.Gateways, ip)
			}
		}
	}
	if a := s.Spec.HostAccess; a != nil && a.Enabled {
		seg.HostName = hostLinkPrefix + model.ID(s.UID)[:hostIDLength]
		index, err := t.ordinal(ctx, hostScope+"/"+seg.UID, h.UID)
		if err != nil {
			return err
		}
		for _, v := range []string{a.Range, a.SecondaryRange} {
			if v != "" {
				r, err := ipam.Parse(v)
				if err != nil {
					return err
				}
				ip, err := r.At(index)
				if err != nil {
					return err
				}
				seg.Hosts = append(seg.Hosts, ip)
			}
		}
		if len(seg.Hosts) == 0 {
			return fmt.Errorf("no host range for %s", s.Name)
		}
	}
	if br := s.Spec.Bridge; br != nil {
		for _, candidate := range t.nodes {
			if model.Match(n.Spec.NodeSelector, candidate.Labels) && model.Match(s.Spec.NodeSelector, candidate.Labels) && model.Match(br.NodeSelector, candidate.Labels) {
				seg.BridgeActive = candidate.Name == h.Name
				break
			}
		}
	}
	return nil
}

func (t *topology) transit(ctx context.Context, key, uid string, tr *api.Transit) ([]netip.Prefix, []netip.Addr, error) {
	index, err := t.ordinal(ctx, transitScope+"/"+key, uid)
	if err != nil {
		return nil, nil, err
	}
	var prefixes []netip.Prefix
	var ips []netip.Addr
	for _, cidr := range []string{tr.CIDR, tr.SecondaryCIDR} {
		if cidr == "" {
			continue
		}
		p, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, nil, err
		}
		r := ipam.RangeOf(p)
		ip, err := r.At(index + 1)
		if err != nil || ip.Is4() && ip == r.Last {
			return nil, nil, fmt.Errorf("transit exhausted for %s", cidr)
		}
		prefixes = append(prefixes, p)
		ips = append(ips, ip)
	}
	return prefixes, ips, nil
}

func transitSupports(tr *api.Transit, ip netip.Addr) bool {
	for _, raw := range []string{tr.CIDR, tr.SecondaryCIDR} {
		if prefix, err := netip.ParsePrefix(raw); err == nil && prefix.Addr().BitLen() == ip.BitLen() {
			return true
		}
	}
	return false
}

func (t *topology) routes(ctx context.Context, seg *model.Segment, n *api.Network, h model.Host, links map[string]model.Segment) error {
	var tr *api.Transit
	for _, x := range n.Spec.Transports {
		if x.Name == seg.Spec.TransportRef {
			tr = x.Transit
		}
	}
	native := seg.Spec.L3Mode == api.L3ModeRoute
	if !native && tr == nil {
		return fmt.Errorf("unknown L3 transport %s", seg.Spec.TransportRef)
	}
	for _, prefix := range seg.Prefixes {
		if ref := nativeRef(seg.Spec); ref != "" && !links[ref].HasFamily(prefix.Addr()) {
			return fmt.Errorf("route profile %s lacks a %s link pool for subnet %s", ref, model.Family(prefix.Addr()), seg.Name)
		}
		if !native && !transitSupports(tr, prefix.Addr()) {
			return fmt.Errorf("transport %s lacks a %s transit CIDR for subnet %s", seg.Spec.TransportRef, model.Family(prefix.Addr()), seg.Name)
		}
		if e := seg.Egress; native && e != nil && e.Mode == api.EgressModeCentralized && !transitSupports(nativePool(e), prefix.Addr()) {
			return fmt.Errorf("nativeTransit lacks a %s CIDR for subnet %s", model.Family(prefix.Addr()), seg.Name)
		}
	}
	table := seg.Switch
	add := func(dst string, ip netip.Addr, out string, ecmp bool) {
		seg.Routes = append(seg.Routes, model.Route{Dst: dst, Via: ip.String(), Out: out, Table: table, ECMP: ecmp})
	}
	for _, s := range t.subnets {
		if s.Spec.NetworkRef != n.Name || s.Spec.Type != api.SubnetTypeL3 || s.DeletionTimestamp != nil {
			continue
		}
		if seg.Spec.Type == api.SubnetTypeL2 && !networkService(*n, s.Spec) {
			continue
		}
		for _, cidr := range s.Spec.CIDRs {
			p, err := netip.ParsePrefix(cidr)
			if err != nil {
				return err
			}
			if !seg.HasFamily(p.Addr()) {
				continue
			}
			bits := s.Spec.NodePrefixLength.IPv4
			if p.Addr().Is6() {
				bits = s.Spec.NodePrefixLength.IPv6
			}
			if p.Bits() < int(bits) {
				seg.Routes = append(seg.Routes, model.Route{Dst: p.Masked().String(), Via: model.DiscardNextHop, Table: table})
			}
		}
		for _, node := range t.nodes {
			if node.Name == h.Name || !model.Match(n.Spec.NodeSelector, node.Labels) || !model.Match(s.Spec.NodeSelector, node.Labels) {
				continue
			}
			ps, err := t.block(ctx, n, &s, string(node.UID))
			if err != nil {
				return err
			}
			id := model.ID(n.UID, seg.Spec.TransportRef)
			out := transitPortPrefix + id
			var hops []netip.Addr
			if native || s.Spec.L3Mode == api.L3ModeRoute {
				ref := nativeRef(seg.Spec)
				if ref != "" && ref == nativeRef(s.Spec) {
					link := links[ref]
					hops = link.Hosts
					out = model.RouterPortPrefix + link.Switch
				}
			} else {
				_, hops, err = t.transit(ctx, id, string(node.UID), tr)
				if err != nil {
					return err
				}
			}
			for _, p := range ps {
				family := model.Family(p.Addr())
				if !seg.HasFamily(p.Addr()) {
					continue
				}
				if ref := nativeRef(seg.Spec); ref != "" && ref == nativeRef(s.Spec) {
					seg.NativeSources = append(seg.NativeSources, p)
				}
				r := model.Route{Table: table, Dst: p.String(), Via: model.DiscardNextHop, BGP: nativeRef(s.Spec) != ""}
				for _, ip := range hops {
					if model.Family(ip) == family {
						r.Via, r.Out = ip.String(), out
						break
					}
				}
				seg.Routes = append(seg.Routes, r)
			}
		}
	}
	if e := seg.Egress; e != nil && e.Mode == api.EgressModeCentralized && !model.Match(e.GatewaySelector, h.Labels) {
		id := model.ID(n.UID, seg.Spec.TransportRef)
		if native {
			id = model.ID(n.UID, egressScope, seg.EgressUID)
			tr = nativePool(e)
		}
		count := 0
		for _, node := range t.nodes {
			if !model.Match(e.GatewaySelector, node.Labels) || !model.Match(n.Spec.NodeSelector, node.Labels) || !model.Match(seg.Spec.NodeSelector, node.Labels) {
				continue
			}
			_, ips, err := t.transit(ctx, id, string(node.UID), tr)
			if err != nil {
				return err
			}
			for _, ip := range ips {
				if seg.HasFamily(ip) {
					add(netip.PrefixFrom(ip, 0).Masked().String(), ip, transitPortPrefix+id, e.ECMP)
				}
			}
			count++
			if !e.ECMP {
				break
			}
		}
		if count == 0 {
			return fmt.Errorf("no gateway for %s", seg.Name)
		}
		return nil
	}
	if seg.Egress != nil && seg.Egress.SNAT.Backend == api.SNATBackendHost {
		for _, ip := range seg.Hosts {
			add(netip.PrefixFrom(ip, 0).Masked().String(), ip, model.RouterPortPrefix+seg.Switch, false)
		}
	}
	return nil
}
