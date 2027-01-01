package routing

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/server"
)

const (
	rtPrefix     = "rt:"
	globalPolicy = "global"
	importPolicy = "import"
	exportPolicy = "export"
)

var (
	evpnFamily = &api.Family{Afi: api.Family_AFI_L2VPN, Safi: api.Family_SAFI_EVPN}
	v4Family   = &api.Family{Afi: api.Family_AFI_IP, Safi: api.Family_SAFI_UNICAST}
	v6Family   = &api.Family{Afi: api.Family_AFI_IP6, Safi: api.Family_SAFI_UNICAST}
)

func (p Peer) bgpPeer(vrf string) *api.Peer {
	peer := &api.Peer{
		Conf:      &api.PeerConf{NeighborAddress: p.Address, PeerAsn: p.RemoteASN, AuthPassword: p.Password},
		Transport: &api.Transport{LocalAddress: p.SourceAddress, RemotePort: uint32(p.RemotePort), BindInterface: vrf},
		Timers:    &api.Timers{Config: &api.TimersConfig{HoldTime: uint64(p.HoldSeconds), KeepaliveInterval: uint64(p.KeepaliveSeconds)}},
	}
	if p.EBGPMultiHop > 1 {
		peer.EbgpMultihop = &api.EbgpMultihop{Enabled: true, MultihopTtl: p.EBGPMultiHop}
	}
	add := func(f *api.Family) {
		peer.AfiSafis = append(peer.AfiSafis, &api.AfiSafi{Config: &api.AfiSafiConfig{Family: f, Enabled: true}})
	}
	if slices.Contains(p.Families, FamilyEVPN) {
		add(evpnFamily)
	}
	if slices.Contains(p.Families, FamilyUnicast) {
		add(v4Family)
		add(v6Family)
	}
	return peer
}

// Policies are installed before any session can come up. Both directions
// default to reject and exports always require a locally originated path.
func installPolicy(ctx context.Context, s *server.BgpServer, d Domain) error {
	inbound := &api.Policy{Name: importPolicy, Statements: []*api.Statement{{
		Name: "originate", Conditions: &api.Conditions{RouteType: api.Conditions_ROUTE_TYPE_LOCAL},
		Actions: &api.Actions{RouteAction: api.RouteAction_ROUTE_ACTION_ACCEPT},
	}}}
	outbound := &api.Policy{Name: exportPolicy}
	addSet := func(set *api.DefinedSet) error {
		return s.AddDefinedSet(ctx, &api.AddDefinedSetRequest{DefinedSet: set})
	}
	for i, p := range d.Peers {
		name := fmt.Sprintf("peer-%d", i)
		if err := addSet(&api.DefinedSet{Name: name, DefinedType: api.DefinedType_DEFINED_TYPE_NEIGHBOR, List: []string{p.Address}}); err != nil {
			return err
		}
		for _, policy := range []*api.Policy{inbound, outbound} {
			prefixes, targets := p.ImportPrefixes, p.ImportRTs
			if policy == outbound {
				prefixes, targets = p.ExportPrefixes, p.ExportRTs
			}
			base := name + "-" + policy.Name
			add := func(set *api.DefinedSet, families ...*api.Family) error {
				if err := addSet(set); err != nil {
					return err
				}
				cond := &api.Conditions{NeighborSet: &api.MatchSet{Name: name, Type: api.MatchSet_TYPE_ANY}, AfiSafiIn: families}
				match := &api.MatchSet{Name: set.Name, Type: api.MatchSet_TYPE_ANY}
				action := &api.Actions{RouteAction: api.RouteAction_ROUTE_ACTION_ACCEPT}
				if set.DefinedType == api.DefinedType_DEFINED_TYPE_PREFIX {
					cond.PrefixSet = match
				} else {
					cond.ExtCommunitySet = match
				}
				if policy == outbound {
					cond.RouteType = api.Conditions_ROUTE_TYPE_LOCAL
					action.Nexthop = &api.NexthopAction{Unchanged: true}
				}
				policy.Statements = append(policy.Statements, &api.Statement{Name: set.Name, Conditions: cond, Actions: action})
				return nil
			}
			if slices.Contains(p.Families, FamilyUnicast) && len(prefixes) > 0 {
				for _, family := range []*api.Family{v4Family, v6Family} {
					set := &api.DefinedSet{Name: base + "-" + family.Afi.String(), DefinedType: api.DefinedType_DEFINED_TYPE_PREFIX}
					for _, s := range prefixes {
						prefix := netip.MustParsePrefix(s)
						if prefix.Addr().Is4() != (family == v4Family) {
							continue
						}
						set.Prefixes = append(set.Prefixes, &api.Prefix{IpPrefix: s, MaskLengthMin: uint32(prefix.Bits()), MaskLengthMax: uint32(prefix.Addr().BitLen())})
					}
					if len(set.Prefixes) > 0 {
						if err := add(set, family); err != nil {
							return err
						}
					}
				}
			}
			if slices.Contains(p.Families, FamilyEVPN) {
				set := &api.DefinedSet{Name: base + "-rt", DefinedType: api.DefinedType_DEFINED_TYPE_EXT_COMMUNITY}
				for _, v := range d.VNIs {
					allowed := v.imports()
					if policy == outbound {
						allowed = v.exports()
					}
					for _, rt := range allowed {
						if permitRT(targets, rt) && !slices.Contains(set.List, rtPrefix+rt) {
							set.List = append(set.List, rtPrefix+rt)
						}
					}
				}
				if len(set.List) > 0 {
					if err := add(set, evpnFamily); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, policy := range []*api.Policy{inbound, outbound} {
		assignment := &api.PolicyAssignment{Name: globalPolicy, Direction: api.PolicyDirection_POLICY_DIRECTION_IMPORT, DefaultAction: api.RouteAction_ROUTE_ACTION_REJECT}
		if policy == outbound {
			assignment.Direction = api.PolicyDirection_POLICY_DIRECTION_EXPORT
		}
		if len(policy.Statements) > 0 {
			if err := s.AddPolicy(ctx, &api.AddPolicyRequest{Policy: policy}); err != nil {
				return err
			}
			assignment.Policies = []*api.Policy{{Name: policy.Name}}
		}
		if err := s.SetPolicyAssignment(ctx, &api.SetPolicyAssignmentRequest{Assignment: assignment}); err != nil {
			return err
		}
	}
	return nil
}
