package model

import (
	"cmp"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
)

func (s Snapshot) BGP(defaultPort int, pods []Pod) (routing.Plan, error) {
	var plan routing.Plan
	for _, seg := range s.Segments {
		var vrf, id string
		var source api.Source
		var peers []api.Peer
		var asn, admin int64
		table := unix.RT_TABLE_MAIN
		if seg.VNI != 0 {
			f := s.Profiles[seg.Fabric]
			asn = f.LocalASN
			peers = f.Peers
			id = f.RouterID
			source = seg.Source
			for _, o := range f.Overrides {
				if o.NodeName != s.Host.Name {
					continue
				}
				asn = cmp.Or(o.LocalASN, asn)
				id = cmp.Or(o.RouterID, id)
				if o.Peers != nil {
					peers = o.Peers
				}
			}
			admin = cmp.Or(f.RTAdmin, asn)
		} else if n, ok := s.Native[seg.UID]; ok {
			vrf = seg.VRF
			table = seg.Table
			source = n.Source
			id = n.RouterID
			peers = n.Peers
			asn = n.LocalASN
		} else {
			continue
		}
		index := slices.IndexFunc(plan.Domains, func(d routing.Domain) bool { return d.VRF == vrf })
		if index < 0 {
			if addr, _ := netip.ParseAddr(source.Address); addr.Is6() && id == "" {
				return plan, fmt.Errorf("configure an IPv4 routerID on node %s for IPv6 source %s", s.Host.Name, addr)
			}
			plan.Domains = append(plan.Domains, routing.Domain{VRF: vrf, Table: uint32(table), ASN: uint32(asn), RouterID: cmp.Or(id, source.Address)})
			index = len(plan.Domains) - 1
		}
		d := &plan.Domains[index]
		if d.ASN != uint32(asn) || id != "" && d.RouterID != id {
			return plan, fmt.Errorf("conflicting BGP identity in table %d", table)
		}
		for _, p := range peers {
			if !Match(p.NodeSelector, s.Host.Labels) {
				continue
			}
			local := p.SourceAddress
			if local == "" {
				// A router ID can identify a speaker on an IPv6-only network,
				// but cannot be used to open an IPv6 TCP connection.
				remote, err := netip.ParseAddr(p.Address)
				if err != nil {
					return plan, err
				}
				local = d.RouterID
				if seg.VNI == 0 || remote.Is6() {
					addr, err := s.Host.sourceFor(source, remote)
					if err != nil {
						return plan, err
					}
					local = addr.String()
				}
			}
			peer := routing.Peer{Address: p.Address, SourceAddress: local, RemoteASN: uint32(p.RemoteASN), RemotePort: uint16(cmp.Or(p.RemotePort, int64(defaultPort))), Families: p.Families, HoldSeconds: uint32(p.HoldSeconds), KeepaliveSeconds: uint32(p.KeepaliveSeconds), EBGPMultiHop: uint32(p.EbgpMultiHop), BFDProfile: p.BfdProfile, ImportRTs: p.ImportRTs, ExportRTs: p.ExportRTs, ImportPrefixes: p.ImportPrefixes, ExportPrefixes: p.ExportPrefixes}
			if len(peer.Families) == 0 {
				peer.Families = []string{routing.FamilyUnicast}
			}
			if p.AuthSecretRef != nil {
				peer.AuthSecretRef = &routing.SecretRef{Namespace: p.AuthSecretRef.Namespace, Name: p.AuthSecretRef.Name, Key: p.AuthSecretRef.Key}
			}
			if i := slices.IndexFunc(d.Peers, func(v routing.Peer) bool { return v.Address == p.Address }); i >= 0 {
				if !reflect.DeepEqual(d.Peers[i], peer) {
					return plan, fmt.Errorf("conflicting BGP peer %s", p.Address)
				}
				continue
			}
			d.Peers = append(d.Peers, peer)
		}
		if seg.VNI == 0 {
			for _, cidr := range seg.Prefixes {
				hop, err := s.Host.sourceFor(source, cidr.Addr())
				if err != nil {
					return plan, err
				}
				d.Prefixes = append(d.Prefixes, routing.Prefix{CIDR: cidr.String(), NextHop: hop.String()})
			}
			continue
		}
		v := routing.VNI{
			ImportRTs: seg.Spec.ImportRTs,
			ExportRTs: seg.Spec.ExportRTs,
			ID:        uint32(seg.VNI),
			VTEP:      source.Address,
			Port:      uint16(seg.UDP),
			VXLAN:     VXLANPrefix + strconv.Itoa(seg.VNI),
			Bridge:    EVPNBridgePrefix + strconv.Itoa(seg.VNI),
			RT:        fmt.Sprintf("%d:%d", admin, seg.VNI),
		}
		add := func(mac string, ips []netip.Addr) {
			entry := routing.MAC{Address: mac}
			for _, ip := range ips {
				entry.IPs = append(entry.IPs, ip.String())
			}
			v.MACs = append(v.MACs, entry)
		}
		if len(seg.ServiceGateways) > 0 {
			add(seg.GatewayMAC, seg.ServiceGateways)
		}
		if seg.Transit {
			add(seg.GatewayMAC, seg.Gateways)
		}
		if seg.HostName != "" {
			add(seg.HostMAC, seg.Hosts)
		}
		for _, pod := range pods {
			for _, port := range pod.Ports {
				if port.Switch == seg.Switch && s.WorkloadPorts[port.Name] == seg.Switch {
					var ips []netip.Addr
					for _, a := range port.Addresses {
						ips = append(ips, a.Addr())
					}
					add(port.MAC, ips)
				}
			}
		}
		slices.SortFunc(v.MACs, func(a, b routing.MAC) int { return cmp.Compare(a.Address, b.Address) })
		d.VNIs = append(d.VNIs, v)
	}
	for i := range plan.Domains {
		d := &plan.Domains[i]
		if err := assignRDs(d); err != nil {
			return plan, err
		}
		for j := range d.Peers {
			p := &d.Peers[j]
			if !slices.Contains(p.Families, routing.FamilyUnicast) {
				continue
			}
			if len(p.ExportPrefixes) == 0 {
				for _, prefix := range d.Prefixes {
					p.ExportPrefixes = append(p.ExportPrefixes, prefix.CIDR)
				}
			}
			if len(p.ImportPrefixes) == 0 {
				for _, seg := range s.Segments {
					if seg.Transit && seg.VRF == d.VRF {
						p.ImportPrefixes = append(p.ImportPrefixes, seg.NativeCIDRs...)
					}
				}
			}
		}
	}
	return plan, routing.Validate(plan, s.Backend)
}

// Use the configured source for its family. On a dual-stack interface
// the opposite family must have one unambiguous unicast address.
func (h Host) sourceFor(source api.Source, destination netip.Addr) (netip.Addr, error) {
	ip, err := netip.ParseAddr(source.Address)
	if err != nil || ip.BitLen() == destination.BitLen() {
		return ip, err
	}
	var matches []netip.Addr
	for _, candidate := range h.Addresses[source.Interface] {
		if candidate.IsGlobalUnicast() && !candidate.Is4In6() && candidate.BitLen() == destination.BitLen() {
			matches = append(matches, candidate)
		}
	}
	if len(matches) != 1 {
		return netip.Addr{}, fmt.Errorf("need one %s address on %s for %s", Family(destination), source.Interface, destination)
	}
	return matches[0], nil
}

// IPv4-address RDs have a 16-bit assigned number, but VNIs have 24 bits.
// Reserve each preferred suffix before handling collisions in VNI order.
func assignRDs(d *routing.Domain) error {
	const limit = 1 << 16
	if len(d.VNIs) > limit {
		return fmt.Errorf("too many VNIs for router ID %s", d.RouterID)
	}
	slices.SortFunc(d.VNIs, func(a, b routing.VNI) int { return cmp.Compare(a.ID, b.ID) })
	used := make(map[uint32]bool, len(d.VNIs))
	var collisions []int
	for i, v := range d.VNIs {
		preferred := v.ID % limit
		if used[preferred] {
			collisions = append(collisions, i)
			continue
		}
		used[preferred] = true
		d.VNIs[i].RD = fmt.Sprintf("%s:%d", d.RouterID, preferred)
	}
	var next uint32
	for _, i := range collisions {
		for used[next] {
			next++
		}
		d.VNIs[i].RD = fmt.Sprintf("%s:%d", d.RouterID, next)
		next++
	}
	return nil
}
