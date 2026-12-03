package speaker

import (
	"cmp"
	"fmt"
	"net"

	"golang.org/x/exp/collection/sorted"

	"github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
	"github.com/vishvananda/netlink"
	"golang.org/x/exp/collection/set"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// reconcileRoutes configures the BGP speaker to announce only the routes we are expected to announce
// and to withdraw the ones that should not be announced anymore
func (c *Controller) reconcileRoutes(expectedPrefixes prefixMap) error {
	if (c.config.ExtendedNexthop != nil && *c.config.ExtendedNexthop) || len(c.config.NeighborAddresses) != 0 {
		err := c.reconcileIPFamily(api.Family_AFI_IP, expectedPrefixes)
		if err != nil {
			return fmt.Errorf("failed to reconcile IPv4 routes: %w", err)
		}
	}

	if (c.config.ExtendedNexthop != nil && *c.config.ExtendedNexthop) || len(c.config.NeighborIPv6Addresses) != 0 {
		err := c.reconcileIPFamily(api.Family_AFI_IP6, expectedPrefixes)
		if err != nil {
			return fmt.Errorf("failed to reconcile IPv6 routes: %w", err)
		}
	}

	return nil
}

// reconcileIPFamily announces prefixes we are not currently announcing and withdraws prefixes we should
// not be announcing for a given IP family (IPv4/IPv6)
func (c *Controller) reconcileIPFamily(afi api.Family_Afi, expectedPrefixes prefixMap) error {
	// Craft a BGP path listing request for this AFI
	listPathRequest := apiutil.ListPathRequest{
		TableType: api.TableType_TABLE_TYPE_GLOBAL,
		Family:    apiutil.ToFamily(&api.Family{Afi: afi, Safi: api.Family_SAFI_UNICAST}),
	}
	currentNextHops := c.currentNextHops(afi)

	// Anonymous function that stores the prefixes we are announcing for this AFI
	existingPrefixes := sorted.NewSet[string](cmp.Compare)
	fn := func(prefix bgp.NLRI, paths []*apiutil.Path) {
		existingNextHops := make(set.Set[string])
		for _, path := range paths {
			if path.PeerASN != 0 {
				continue
			}
			nextHop := getNextHopFromPathAttributes(path.Attrs)
			klog.V(5).Infof("announcing route with prefix %s and nexthop: %s", prefix, nextHop)
			existingNextHops.Insert(nextHop.String())
		}
		if existingNextHops.Len() > 0 && existingNextHops.Difference(currentNextHops).Len() == 0 {
			existingPrefixes.Insert(prefix.String())
		}
	}

	// Ask the BGP speaker what route we're announcing for the IP family selected
	if err := c.config.BgpServer.ListPath(listPathRequest, fn); err != nil {
		return fmt.Errorf("failed to list existing %s routes: %w", afi, err)
	}

	klog.V(5).Infof("currently announcing %s routes: %v", afi, func() []string {
		items := make([]string, 0, existingPrefixes.Len())
		for item := range existingPrefixes.All() {
			items = append(items, item)
		}
		return items
	}())

	// Announce routes we should be announcing and withdraw the ones that are no longer valid
	c.announceAndWithdraw(expectedPrefixes[afi], set.Collect(existingPrefixes.All()))
	return nil
}

func (c *Controller) currentNextHops(afi api.Family_Afi) set.Set[string] {
	neighborAddresses := c.config.NeighborAddresses
	if c.config.ExtendedNexthop != nil && *c.config.ExtendedNexthop {
		neighborAddresses = append(append([]IP{}, neighborAddresses...), c.config.NeighborIPv6Addresses...)
	} else if afi == api.Family_AFI_IP6 {
		neighborAddresses = c.config.NeighborIPv6Addresses
	}

	nextHops := make(set.Set[string])
	for _, neighborAddress := range neighborAddresses {
		nextHops.Insert(c.getNextHopAttribute(neighborAddress.IP).String())
	}
	return nextHops
}

// announceAndWithdraw commands the BGP speaker to start announcing new routes and to withdraw others
func (c *Controller) announceAndWithdraw(expected, existing set.Set[string]) {
	// Announce routes that need to be added
	toAdd := expected.Difference(existing)
	klog.V(5).Infof("new routes we will announce: %v", func() []string {
		items := make([]string, 0, toAdd.Len())
		for item := range toAdd.All() {
			items = append(items, item)
		}
		return items
	}())
	for route := range toAdd.All() {
		if err := c.addRoute(route); err != nil {
			klog.Error(err)
		}
	}

	// Withdraw routes that should be deleted
	toDel := existing.Difference(expected)
	klog.V(5).Infof("announced routes we will withdraw: %v", func() []string {
		items := make([]string, 0, toDel.Len())
		for item := range toDel.All() {
			items = append(items, item)
		}
		return items
	}())
	for route := range toDel.All() {
		if err := c.delRoute(route); err != nil {
			klog.Error(err)
		}
	}
}

// addRoute adds a new route to advertise from our BGP speaker
func (c *Controller) addRoute(route string) error {
	// Get paths used to announce all the next hops possible
	paths, err := c.getPathRequest(route)
	if err != nil {
		return fmt.Errorf("failed to get NLRI and attributes: %w", err)
	}

	// Announce every next hop we have
	for _, p := range paths {
		if _, err = c.config.BgpServer.AddPath(apiutil.AddPathRequest{
			Paths: p,
		}); err != nil {
			return fmt.Errorf("failed to add paths %+v: %w", p, err)
		}
	}

	return nil
}

// delRoute removes a route we are currently advertising from our BGP speaker
func (c *Controller) delRoute(route string) error {
	// Get paths used to withdraw all the next hops possible
	paths, err := c.getPathRequest(route)
	if err != nil {
		return fmt.Errorf("failed to get NLRI and attributes: %w", err)
	}

	// Withdraw every next hop we have
	for _, p := range paths {
		if err = c.config.BgpServer.DeletePath(apiutil.DeletePathRequest{
			Paths: p,
		}); err != nil {
			return fmt.Errorf("failed to delete paths %+v: %w", p, err)
		}
	}

	return nil
}

// getPathRequest returns paths to be used in add/delete path requests for a given route
func (c *Controller) getPathRequest(route string) ([][]*apiutil.Path, error) {
	// Should this route be advertised to IPv4 or IPv6 peers
	// If extended-nexthop is enabled, we advertise IPv4 NLRIs to IPv6 peers and IPv6 NLRIs to IPv4 peers
	neighborAddresses := c.config.NeighborAddresses
	if c.config.ExtendedNexthop != nil && *c.config.ExtendedNexthop {
		neighborAddresses = append(append([]IP{}, neighborAddresses...), c.config.NeighborIPv6Addresses...)
	} else if util.CheckProtocol(route) == kubeovnv1.ProtocolIPv6 {
		neighborAddresses = c.config.NeighborIPv6Addresses
	}

	// Get the route we're about to advertise and transform it to an NLRI
	prefix, err := parsePrefix(route)
	if err != nil {
		return nil, fmt.Errorf("failed to parse route: %w", err)
	}

	// Create paths to be used in add/delete path request
	paths := make([][]*apiutil.Path, 0, len(neighborAddresses))
	family := &api.Family{Afi: prefixToAFI(prefix), Safi: api.Family_SAFI_UNICAST}
	for _, addr := range neighborAddresses {
		path := &api.Path{
			Family: family,
			Nlri: &api.NLRI{
				Nlri: &api.NLRI_Prefix{
					Prefix: &api.IPAddressPrefix{
						Prefix:    prefix.Addr().String(),
						PrefixLen: uint32(prefix.Bits()), // #nosec G115
					},
				},
			},
			Pattrs: []*api.Attribute{{
				Attr: &api.Attribute_Origin{
					Origin: &api.OriginAttribute{
						Origin: 0,
					},
				},
			}, {
				Attr: &api.Attribute_NextHop{
					NextHop: &api.NextHopAttribute{
						NextHop: c.getNextHopAttribute(addr.IP).String(),
					},
				},
			}},
		}

		nativeNlri, err := apiutil.GetNativeNlri(path)
		if err != nil {
			return nil, fmt.Errorf("invalid nlri: %w", err)
		}
		nativeAttrs, err := apiutil.GetNativePathAttributes(path)
		if err != nil {
			return nil, fmt.Errorf("invalid path attributes: %w", err)
		}

		paths = append(paths, []*apiutil.Path{{
			Family: bgp.NewFamily(uint16(path.Family.Afi), uint8(path.Family.Safi)), // #nosec G115
			Nlri:   nativeNlri,
			Attrs:  nativeAttrs,
		}})
	}

	return paths, nil
}

// getNextHopAttribute returns the next hop we should advertise for a specific BGP neighbor.
//
// Precedence:
//  1. Explicit NextHops override (per address family) - always wins, intended for the
//     OVN LRP EIP use case where traffic must be forwarded to an address that differs
//     from the address used to establish the BGP session with the neighbor.
//  2. When source address whitelisting is enabled, the startup-selected local address is reused.
//  3. Otherwise, resolve the source address dynamically via route lookup (historical behavior).
//  4. NodeIPs fallback: preserved as historical behavior, only applied when the resolved
//     next hop equals the Pod IP (i.e. non-host-network case). This does not broaden the
//     original node-ips semantics.
func (c *Controller) getNextHopAttribute(neighborAddress net.IP) net.IP {
	if nextHops := c.config.NextHops; nextHops != nil {
		proto := util.CheckProtocol(neighborAddress.String())
		if override := nextHops[proto].IP; override != nil {
			return override
		}
	}

	if localAddr := c.config.getNeighborLocalAddress(neighborAddress); localAddr != nil {
		return localAddr
	}

	nextHop := c.config.RouterID.IP // If no route is found, fallback to router ID

	// Retrieve the route we use to speak to this neighbor and consider the source as next hop.
	routeLookup := netlink.RouteGet
	if c.config.routeLookup != nil {
		routeLookup = c.config.routeLookup
	}
	routes, err := routeLookup(neighborAddress)
	if err == nil && len(routes) == 1 && routes[0].Src != nil {
		nextHop = routes[0].Src
	}

	proto := util.CheckProtocol(nextHop.String()) // Is next hop IPv4 or IPv6

	// Historical node-ips fallback: node-ips was introduced for the non-host-network case
	// where the selected next hop equals the Pod IP. Keep that condition intact so this
	// option's meaning is not silently broadened; use the explicit NextHops override above
	// for the OVN EIP use case instead.
	if nextHop.Equal(c.config.PodIPs[proto]) {
		if nodeIP := c.config.NodeIPs[proto].IP; nodeIP != nil {
			nextHop = nodeIP
		}
	}

	return nextHop
}

// getNextHopFromPathAttributes returns the next hop from BGP path attributes
func getNextHopFromPathAttributes(attrs []bgp.PathAttributeInterface) net.IP {
	for _, attr := range attrs {
		switch a := attr.(type) {
		case *bgp.PathAttributeNextHop:
			return a.Value.AsSlice()
		case *bgp.PathAttributeMpReachNLRI:
			return a.Nexthop.AsSlice()
		}
	}
	return nil
}
