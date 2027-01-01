package egress

import (
	"fmt"
	"net/netip"

	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func apiClients(s model.Snapshot) []model.Segment {
	clients := map[string]bool{}
	for _, vip := range s.Services {
		if vip.APIServer && len(vip.Backends) == 1 && vip.Backends[0] == s.APIServer.String() {
			clients[vip.Switch] = true
		}
	}
	var segments []model.Segment
	for _, seg := range s.Segments {
		if clients[seg.Switch] && seg.APIHost(s.APIServer).IsValid() {
			segments = append(segments, seg)
		}
	}
	return segments
}

// The client switch has already translated the VIP. Match the exact
// destination socket, without adding a default route to the host.
func (c gateways) controlPlane(s model.Snapshot) {
	server := s.APIServer
	family := db.OVNIPv4
	if server.Addr().Is6() {
		family = db.OVNIPv6
	}
	for _, seg := range apiClients(s) {
		match := fmt.Sprintf("inport == %q && %s.dst == %s && tcp.dst == %d", model.RouterPortPrefix+seg.Switch, family, server.Addr(), server.Port())
		c.Router(seg.Router).Reroute(apiRoutePriority, match, seg.APIHost(server).String())
	}
}

// The bootstrap endpoint need not carry a route to overlay addresses.
// Hosts already acting as gateways apply their configured SNAT policy.
func (b *batch) controlPlane(s model.Snapshot) {
	for _, seg := range apiClients(s) {
		if hostGateway(s, seg) {
			continue
		}
		for _, prefix := range seg.Prefixes {
			if prefix.Addr().BitLen() == s.APIServer.Addr().BitLen() {
				b.apiMasquerade(seg.HostName, prefix.Masked(), s.APIServer)
			}
		}
	}
}

func (b *batch) apiMasquerade(iface string, source netip.Prefix, server netip.AddrPort) {
	b.rule(translateChain, input(iface), matchPrefix(sourceAddress, source), matchAddress(destinationAddress, server.Addr()),
		b.transport(unix.IPPROTO_TCP, []uint16{server.Port()}), expressions{&expr.Masq{}})
}
