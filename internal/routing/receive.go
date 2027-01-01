package routing

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"

	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
)

type entryKind uint8

const (
	flood entryKind = iota
	fdb
	neighbor
	route
)

// Keys identify a kernel entry independent of the advertising RD or RR.
type forwardingKey struct {
	kind   entryKind
	device string
	table  uint32
	dst    string
}

type forwardingValue struct {
	hop  netip.Addr
	mac  string
	port int
	vni  uint32
}

type forwarding map[forwardingKey]forwardingValue

type macBinding struct {
	vni          VNI
	remote       netip.Addr
	sequence     uint32
	ips          map[netip.Addr]bool
	conflict     bool
	sticky       bool
	multipleHops bool
}

type rib struct {
	entries  forwarding
	bindings map[forwardingKey]*macBinding
}

func newRIB() *rib {
	return &rib{entries: forwarding{}, bindings: map[forwardingKey]*macBinding{}}
}

func (r *rib) finish() (forwarding, error) {
	var problems []error
	conflicts := map[forwardingKey]bool{}
	for key, b := range r.bindings {
		if b.conflict || b.sticky && b.multipleHops {
			problems = append(problems, fmt.Errorf("conflicting MAC %s on %s", key.dst, key.device))
			continue
		}
		v := b.vni
		r.entries[key] = forwardingValue{hop: b.remote, port: v.port(), vni: v.ID, mac: key.dst}
		for ip := range b.ips {
			nk := forwardingKey{kind: neighbor, device: v.Bridge, dst: ip.String()}
			if old, ok := r.entries[nk]; ok && old.mac != key.dst {
				problems = append(problems, fmt.Errorf("conflicting IP %s on %s", ip, v.Bridge))
				conflicts[nk] = true
				delete(r.entries, nk)
			}
			if !conflicts[nk] {
				r.entries[nk] = forwardingValue{hop: ip, mac: key.dst}
			}
		}
	}
	return r.entries, errors.Join(problems...)
}

func (r *rib) learn(d Domain, p Peer, path *apiutil.Path) {
	if !path.Best || path.Stale || path.Withdrawal || path.Filtered || path.IsNexthopInvalid {
		return
	}
	var hop netip.Addr
	var communities []bgp.ExtendedCommunityInterface
	var tunnel *bgp.PathAttributePmsiTunnel
	for _, attr := range path.Attrs {
		switch a := attr.(type) {
		case *bgp.PathAttributeMpReachNLRI:
			hop = a.Nexthop
		case *bgp.PathAttributeNextHop:
			hop = a.Value
		case *bgp.PathAttributeExtendedCommunities:
			communities = a.Value
		case *bgp.PathAttributePmsiTunnel:
			tunnel = a
		}
	}
	if !validAddr(hop) || hop.IsLoopback() || hop.IsLinkLocalUnicast() {
		return
	}
	switch n := path.Nlri.(type) {
	case *bgp.IPAddrPrefix:
		if !slices.Contains(p.Families, FamilyUnicast) || n.Prefix.Addr().BitLen() != hop.BitLen() || !permitPrefix(p.ImportPrefixes, n.Prefix) {
			return
		}
		for _, local := range d.Prefixes {
			if local.CIDR == n.Prefix.String() || local.NextHop == hop.String() {
				return
			}
		}
		r.entries[forwardingKey{kind: route, device: d.VRF, table: d.Table, dst: n.Prefix.String()}] = forwardingValue{hop: hop}
	case *bgp.EVPNNLRI:
		if !slices.Contains(p.Families, FamilyEVPN) {
			return
		}
		var vxlan, sticky bool
		var seq uint32
		var targets []string
		for _, ec := range communities {
			switch c := ec.(type) {
			case *bgp.EncapExtended:
				vxlan = c.TunnelType == bgp.TUNNEL_TYPE_VXLAN
			case *bgp.MacMobilityExtended:
				seq, sticky = c.Sequence, c.IsSticky
			default:
				_, sub := ec.GetTypes()
				if sub == bgp.EC_SUBTYPE_ROUTE_TARGET {
					targets = append(targets, ec.String())
				}
			}
		}
		if !vxlan {
			return
		}
		for _, v := range d.VNIs {
			if hop == netip.MustParseAddr(v.VTEP) {
				continue
			}
			if !slices.ContainsFunc(v.imports(), func(rt string) bool {
				target, err := bgp.ParseRouteTarget(rt)
				return err == nil && permitRT(p.ImportRTs, rt) && slices.Contains(targets, target.String())
			}) {
				continue
			}
			switch ad := n.RouteTypeData.(type) {
			case *bgp.EVPNMulticastEthernetTagRoute:
				if ad.ETag != 0 || ad.IPAddress != hop || tunnel == nil || tunnel.TunnelType != bgp.PMSI_TUNNEL_TYPE_INGRESS_REPL || tunnel.Label != v.ID {
					continue
				}
				id, ok := tunnel.TunnelID.(*bgp.IngressReplTunnelID)
				if !ok || id.Value != hop {
					continue
				}
				r.entries[forwardingKey{kind: flood, device: v.VXLAN, dst: hop.String()}] = forwardingValue{hop: hop, port: v.port(), vni: v.ID, mac: zeroMAC}
			case *bgp.EVPNMacIPAdvertisementRoute:
				if ad.ETag != 0 || ad.ESI.Type != 0 || len(bytes.Trim(ad.ESI.Value, "\x00")) != 0 || len(ad.Labels) != 1 || ad.Labels[0] != v.ID || !ValidUnicastMAC(ad.MacAddress) {
					continue
				}
				if ad.IPAddressLength != 0 && !validAddr(ad.IPAddress) {
					continue
				}
				r.bind(v, ad, hop, seq, sticky)
			}
		}
	}
}

func (r *rib) bind(v VNI, ad *bgp.EVPNMacIPAdvertisementRoute, hop netip.Addr, seq uint32, sticky bool) {
	key := forwardingKey{kind: fdb, device: v.VXLAN, dst: ad.MacAddress.String()}
	b := r.bindings[key]
	if b == nil {
		b = &macBinding{vni: v, remote: hop, sequence: seq, ips: map[netip.Addr]bool{}}
		r.bindings[key] = b
	}
	// Sticky ownership spans all sequences in this RIB snapshot. Ordinary
	// mobility conflicts only apply at the highest sequence.
	b.sticky = b.sticky || sticky
	b.multipleHops = b.multipleHops || b.remote != hop
	if seq > b.sequence {
		b.remote, b.sequence, b.conflict = hop, seq, false
		clear(b.ips)
	}
	if b.remote != hop && seq == b.sequence {
		b.conflict = true
	}
	if seq != b.sequence || b.conflict {
		return
	}
	// Each address on a MAC arrives in a separate EVPN type 2 route.
	ip := ad.IPAddress.String()
	for _, local := range v.MACs {
		mac, _ := net.ParseMAC(local.Address)
		if bytes.Equal(mac, ad.MacAddress) || slices.Contains(local.IPs, ip) {
			b.conflict = true
			return
		}
	}
	if validAddr(ad.IPAddress) {
		b.ips[ad.IPAddress] = true
	}
}

func (s *speaker) read(r *rib) error {
	peers := map[netip.Addr]Peer{}
	for _, p := range s.domain.Peers {
		peers[netip.MustParseAddr(p.Address)] = p
	}
	for _, family := range []bgp.Family{bgp.RF_EVPN, bgp.RF_IPv4_UC, bgp.RF_IPv6_UC} {
		err := s.server.ListPath(apiutil.ListPathRequest{TableType: api.TableType_TABLE_TYPE_GLOBAL, Family: family}, func(_ bgp.NLRI, paths []*apiutil.Path) {
			for _, path := range paths {
				if p, ok := peers[path.PeerAddress]; ok && p.RemoteASN == path.PeerASN {
					r.learn(s.domain, p, path)
				}
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}
