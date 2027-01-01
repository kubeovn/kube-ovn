package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"syscall"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/egress"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	nl "github.com/vishvananda/netlink"
)

const (
	routeProtocol = 196
	returnMetric  = 427
	guardMetric   = 4278198272
)

func routerIPs(s model.Segment) []netip.Addr {
	if s.Spec.Type == api.SubnetTypeL2 {
		return s.ServiceGateways
	}
	return s.Gateways
}

func transaction(plan model.Snapshot) (*db.Topology, error) {
	t, err := switches(plan)
	if err != nil {
		return nil, err
	}
	if err = egress.OVN(plan, t); err != nil {
		return nil, err
	}
	return t, nil
}

func (c Client) commit(ctx context.Context, t *db.Topology, previous model.Snapshot) error {
	objects := db.PreviousObjects{Switches: egress.Switches(previous), Routers: egress.Routers(previous)}
	for _, seg := range previous.Segments {
		objects.Switches = append(objects.Switches, seg.Switch)
		if len(routerIPs(seg)) > 0 {
			objects.Routers = append(objects.Routers, seg.Router)
		}
	}
	for _, v := range previous.Services {
		objects.Balancers = append(objects.Balancers, lbName(v))
	}
	return c.DB.Reconcile(ctx, t, objects)
}

func (c Client) Apply(ctx context.Context, plan, previous model.Snapshot) error {
	return c.apply(ctx, plan, previous, egress.Apply)
}

func (c Client) apply(ctx context.Context, plan, previous model.Snapshot, applyEgress func(context.Context, model.Snapshot) error) error {
	b, err := transaction(plan)
	if err != nil {
		return err
	}
	if err = c.detachUplinks(ctx, plan, previous); err != nil {
		return err
	}
	if err = c.linux(ctx, plan); err != nil {
		return err
	}
	if err = hostRoutes(plan, previous); err != nil {
		return err
	}
	if err = applyEgress(ctx, plan); err != nil {
		return err
	}
	if err = c.commit(ctx, b, previous); err != nil {
		return err
	}
	return c.cleanup(ctx, plan, previous)
}

func (c Client) cleanup(ctx context.Context, plan, old model.Snapshot) error {
	used := map[string]bool{}
	for _, s := range plan.Segments {
		used[s.HostName] = true
		used[s.VRF] = true
		if s.BridgeActive || s.VNI > 0 {
			used[bridgeName(s.UID)] = true
		}
		if s.VNI != 0 {
			used[model.VXLANPrefix+strconv.Itoa(s.VNI)] = true
		}
	}
	for _, s := range old.Segments {
		if s.HostName != "" && !used[s.HostName] {
			if err := c.DB.DeletePort(ctx, db.IntegrationBridge, s.HostName, db.HostPortPrefix+s.Switch); err != nil {
				return err
			}
		}
		if br := bridgeName(s.UID); (s.BridgeActive || s.VNI > 0) && !used[br] {
			if err := c.DB.DeleteBridge(ctx, br); err != nil {
				return err
			}
		}
		if s.VNI != 0 && !used[fmt.Sprint(model.VXLANPrefix, s.VNI)] {
			for _, prefix := range []string{model.VXLANPrefix, model.AdvertisePrefix, model.EVPNBridgePrefix} {
				if err := removeLink(fmt.Sprint(prefix, s.VNI)); err != nil {
					return err
				}
			}
		}
	}
	for _, s := range old.Segments {
		if s.VRF != "" && !used[s.VRF] {
			if err := removeLink(s.VRF); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeLink(name string) error {
	link, err := nl.LinkByName(name)
	var missing nl.LinkNotFoundError
	if errors.As(err, &missing) {
		return nil
	}
	if err != nil {
		return err
	}
	if link.Attrs().Alias != alias {
		return fmt.Errorf("refusing to delete foreign link %s", name)
	}
	return nl.LinkDel(link)
}

// Use one path per remote block. All local L3 access ports in the same
// network lead to the same OVN router. Native routes belong to BGP.
func returnRoutes(s model.Snapshot) map[string]nl.Route {
	paths := map[string]nl.Route{}
	for _, seg := range s.Segments {
		if seg.VRF != "" {
			// A miss in a tenant table must never fall through to main.
			for _, cidr := range []string{model.IPv4DefaultRoute, model.IPv6DefaultRoute} {
				guard(paths, seg.Table, netip.MustParsePrefix(cidr))
			}
		}
		if seg.Spec.Type != api.SubnetTypeL3 {
			continue
		}
		for _, r := range seg.Routes {
			if r.Service {
				continue
			}
			p, err := netip.ParsePrefix(r.Dst)
			if err != nil || p.Bits() == 0 {
				continue
			}
			if r.Via == model.DiscardNextHop || r.BGP {
				guard(paths, seg.Table, p)
				continue
			}
			key := fmt.Sprint(seg.Table, "/", r.Dst)
			if _, found := paths[key]; found {
				continue
			}
			gw := seg.Gateway(model.Family(p.Addr()))
			if !gw.IsValid() {
				continue
			}
			paths[key] = nl.Route{Protocol: routeProtocol, Priority: returnMetric, Table: seg.Table, Dst: &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}, Gw: gw.AsSlice()}
		}
	}
	return paths
}

// A less preferred unreachable route catches stale destinations when BGP
// withdraws the specific route. Connected routes always have precedence.
func guard(paths map[string]nl.Route, table int, p netip.Prefix) {
	paths[fmt.Sprint("guard/", table, "/", p)] = nl.Route{
		Protocol: routeProtocol, Table: table, Priority: guardMetric, Type: syscall.RTN_UNREACHABLE,
		Dst: &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())},
	}
}

func hostRoutes(plan, previous model.Snapshot) error {
	desired := returnRoutes(plan)
	for key, r := range desired {
		if err := nl.RouteReplace(&r); err != nil {
			return fmt.Errorf("host return path %s: %w", key, err)
		}
	}
	for key, r := range returnRoutes(previous) {
		if _, found := desired[key]; found {
			continue
		}
		if err := nl.RouteDel(&r); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	return nil
}
