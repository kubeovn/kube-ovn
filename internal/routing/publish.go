package routing

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/google/uuid"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
)

type pathKey struct {
	family  bgp.Family
	nlri    string
	nextHop netip.Addr
	seq     uint32
	target  string
}

func localPaths(d Domain) (map[pathKey]*apiutil.Path, error) {
	paths := map[pathKey]*apiutil.Path{}
	for _, p := range d.Prefixes {
		prefix := netip.MustParsePrefix(p.CIDR)
		hop := netip.MustParseAddr(p.NextHop)
		n, err := bgp.NewIPAddrPrefix(prefix)
		if err != nil {
			return nil, err
		}
		path := &apiutil.Path{Nlri: n, Family: bgp.RF_IPv4_UC, Attrs: []bgp.PathAttributeInterface{bgp.NewPathAttributeOrigin(0)}}
		var next bgp.PathAttributeInterface
		if prefix.Addr().Is4() {
			next, err = bgp.NewPathAttributeNextHop(hop)
		} else {
			path.Family = bgp.RF_IPv6_UC
			next, err = bgp.NewPathAttributeMpReachNLRI(path.Family, []bgp.PathNLRI{{NLRI: n}}, hop)
		}
		if err != nil {
			return nil, err
		}
		path.Attrs = append(path.Attrs, next)
		paths[pathKey{family: path.Family, nlri: n.String(), nextHop: hop}] = path
	}
	for _, v := range d.VNIs {
		rd, err := bgp.ParseRouteDistinguisher(v.RD)
		if err != nil {
			return nil, err
		}
		var targets []bgp.ExtendedCommunityInterface
		for _, raw := range v.exports() {
			rt, err := bgp.ParseRouteTarget(raw)
			if err != nil {
				return nil, err
			}
			targets = append(targets, rt)
		}
		hop := netip.MustParseAddr(v.VTEP)
		imet, err := bgp.NewEVPNMulticastEthernetTagRoute(rd, 0, hop)
		if err != nil {
			return nil, err
		}
		add := func(n *bgp.EVPNNLRI, seq uint32) error {
			reach, err := bgp.NewPathAttributeMpReachNLRI(bgp.RF_EVPN, []bgp.PathNLRI{{NLRI: n}}, hop)
			if err != nil {
				return err
			}
			communities := append(targets[:len(targets):len(targets)], bgp.NewEncapExtended(bgp.TUNNEL_TYPE_VXLAN))
			if seq > 0 {
				communities = append(communities, bgp.NewMacMobilityExtended(seq, false))
			}
			attrs := []bgp.PathAttributeInterface{bgp.NewPathAttributeOrigin(0), reach, bgp.NewPathAttributeExtendedCommunities(communities)}
			if n == imet {
				id, err := bgp.NewIngressReplTunnelID(hop)
				if err != nil {
					return err
				}
				attrs = append(attrs, bgp.NewPathAttributePmsiTunnel(bgp.PMSI_TUNNEL_TYPE_INGRESS_REPL, false, v.ID, id))
			}
			key := pathKey{family: bgp.RF_EVPN, nlri: n.String(), nextHop: hop, target: strings.Join(v.exports(), ","), seq: seq}
			paths[key] = &apiutil.Path{Family: bgp.RF_EVPN, Nlri: n, Attrs: attrs}
			return nil
		}
		if err := add(imet, 0); err != nil {
			return nil, err
		}
		for _, m := range v.MACs {
			// Always originate the MAC-only route, even for dual-stack bindings.
			for _, s := range append([]string{""}, m.IPs...) {
				var ip netip.Addr
				if s != "" {
					ip = netip.MustParseAddr(s)
				}
				n, err := bgp.NewEVPNMacIPAdvertisementRoute(rd, bgp.EthernetSegmentIdentifier{}, 0, m.Address, ip, []uint32{v.ID})
				if err != nil {
					return nil, err
				}
				if err := add(n, m.Sequence); err != nil {
					return nil, err
				}
			}
		}
	}
	return paths, nil
}

// UUIDs are scoped to this speaker. Withdraw obsolete paths before replacing
// attributes on an existing NLRI to avoid deleting the replacement.
func (s *speaker) publish(d Domain) error {
	desired, err := localPaths(d)
	if err != nil {
		return err
	}
	for key, id := range s.published {
		if desired[key] != nil {
			continue
		}
		if err := s.server.DeletePath(apiutil.DeletePathRequest{UUIDs: []uuid.UUID{id}}); err != nil {
			return fmt.Errorf("withdraw %s: %w", key.nlri, err)
		}
		delete(s.published, key)
	}
	for key, path := range desired {
		if _, ok := s.published[key]; ok {
			continue
		}
		res, err := s.server.AddPath(apiutil.AddPathRequest{Paths: []*apiutil.Path{path}})
		if err != nil {
			return fmt.Errorf("publish %s: %w", key.nlri, err)
		}
		if len(res) != 1 {
			return fmt.Errorf("missing result for %s", key.nlri)
		}
		if res[0].Error != nil {
			return res[0].Error
		}
		if res[0].UUID == uuid.Nil {
			return fmt.Errorf("missing path UUID for %s", key.nlri)
		}
		s.published[key] = res[0].UUID
	}
	return nil
}
