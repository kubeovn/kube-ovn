package model

import (
	"cmp"
	"fmt"
	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
)

func (s Snapshot) BGP(defaultPort int, pods []Pod) (routing.Plan, error) {
	var plan routing.Plan
	for _, seg := range s.Segments {
		var vrf, id, source string
		var peers []api.Peer
		var asn, admin int64
		table := 254
		if seg.VNI != 0 {
			f := s.Profiles[seg.Fabric]
			asn = f.LocalASN
			peers = f.Peers
			id = f.RouterID
			source = seg.Source.Address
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
			source = n.Source.Address
			id = n.RouterID
			peers = n.Peers
			asn = n.LocalASN
		} else {
			continue
		}
		index := slices.IndexFunc(plan.Domains, func(d routing.Domain) bool { return d.VRF == vrf })
		if index < 0 {
			plan.Domains = append(plan.Domains, routing.Domain{VRF: vrf, Table: uint32(table), ASN: uint32(asn), RouterID: cmp.Or(id, source)})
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
			peer := routing.Peer{Address: p.Address, SourceAddress: cmp.Or(p.SourceAddress, d.RouterID), RemoteASN: uint32(p.RemoteASN), RemotePort: uint16(cmp.Or(p.RemotePort, int64(defaultPort))), Families: p.Families, HoldSeconds: uint32(p.HoldSeconds), KeepaliveSeconds: uint32(p.KeepaliveSeconds), EBGPMultiHop: uint32(p.EbgpMultiHop), BFDProfile: p.BfdProfile, ImportRTs: p.ImportRTs, ExportRTs: p.ExportRTs, ImportPrefixes: p.ImportPrefixes, ExportPrefixes: p.ExportPrefixes}
			if len(peer.Families) == 0 {
				peer.Families = []string{"unicast"}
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
				hop, err := netip.ParseAddr(source)
				if err != nil || hop.BitLen() != cidr.Addr().BitLen() {
					return plan, fmt.Errorf("missing unicast next hop for %s", cidr)
				}
				d.Prefixes = append(d.Prefixes, routing.Prefix{CIDR: cidr.String(), NextHop: source})
			}
			continue
		}
		v := routing.VNI{ID: uint32(seg.VNI), VTEP: source, Port: uint16(seg.UDP), VXLAN: "ev" + strconv.Itoa(seg.VNI), Bridge: "eb" + strconv.Itoa(seg.VNI), RD: fmt.Sprintf("%s:%d", d.RouterID, seg.VNI%65536), RT: fmt.Sprintf("%d:%d", admin, seg.VNI)}
		add := func(mac string, ips []netip.Addr) {
			entry := routing.MAC{Address: mac}
			for _, ip := range ips {
				entry.IPs = append(entry.IPs, ip.String())
			}
			v.MACs = append(v.MACs, entry)
		}
		if seg.Transit {
			add(seg.GatewayMAC, seg.Gateways)
		}
		if seg.HostName != "" {
			add(seg.HostMAC, seg.Hosts)
		}
		for _, pod := range pods {
			for _, port := range pod.Ports {
				if port.Switch == seg.Switch {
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
		for j := range d.Peers {
			p := &d.Peers[j]
			if !slices.Contains(p.Families, "unicast") {
				continue
			}
			if len(p.ExportPrefixes) == 0 {
				for _, prefix := range d.Prefixes {
					p.ExportPrefixes = append(p.ExportPrefixes, prefix.CIDR)
				}
			}
			if len(p.ImportPrefixes) == 0 {
				for _, seg := range s.Segments {
					if seg.Spec.L3Mode == "Route" && seg.VRF == d.VRF {
						p.ImportPrefixes = append(p.ImportPrefixes, seg.Spec.CIDRs...)
					}
				}
			}
		}
	}
	return plan, routing.Validate(plan, s.Backend)
}
