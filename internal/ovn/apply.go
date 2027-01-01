package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"syscall"

	"github.com/kubeovn/kube-ovn/v2/internal/egress"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	nl "github.com/vishvananda/netlink"
)

func transaction(plan, previous model.Snapshot) (batch, error) {
	b, err := switches(plan)
	if err != nil {
		return nil, err
	}
	gateways, err := egress.OVN(plan)
	if err != nil {
		return nil, err
	}
	var clean batch
	for _, port := range egress.Ports(previous) {
		clean.add("--if-exists", "lrp-del", port)
	}
	for _, name := range egress.Routers(previous) {
		clean.add("--if-exists", "lr-del", name)
	}
	for _, name := range egress.Switches(previous) {
		clean.add("--if-exists", "ls-del", name)
	}
	for _, v := range previous.Services {
		clean.add("--if-exists", "lb-del", "lb-"+model.ID(v.Switch, v.Address, v.Protocol))
	}
	for _, old := range previous.Segments {
		if slices.ContainsFunc(plan.Segments, func(s model.Segment) bool { return s.Switch == old.Switch }) {
			continue
		}
		clean.add("--if-exists", "ls-del", old.Switch)
		clean.add("--if-exists", "lrp-del", "rp-"+old.Switch)
		if !slices.ContainsFunc(plan.Segments, func(s model.Segment) bool { return s.Router == old.Router }) {
			clean.add("--if-exists", "lr-del", old.Router)
		}
	}
	return append(append(clean, b...), gateways...), nil
}

func (c Client) Apply(ctx context.Context, plan, previous model.Snapshot) error {
	b, err := transaction(plan, previous)
	if err != nil {
		return err
	}
	if err = c.linux(ctx, plan); err != nil {
		return err
	}
	if err = hostRoutes(plan, previous); err != nil {
		return err
	}
	if err = egress.Apply(ctx, plan); err != nil {
		return err
	}
	if err = c.commit(ctx, b); err != nil {
		return err
	}
	return c.cleanup(ctx, plan, previous)
}

func (c Client) cleanup(ctx context.Context, plan, old model.Snapshot) error {
	used := map[string]bool{}
	for _, s := range plan.Segments {
		used[s.HostName] = true
		used[s.VRF] = true
		if s.BridgeActive || s.Transit {
			used["kb"+model.ID(s.UID)[:10]] = true
		}
		if s.VNI != 0 {
			used["ev"+strconv.Itoa(s.VNI)] = true
		}
	}
	for _, s := range old.Segments {
		if s.HostName != "" && !used[s.HostName] {
			if _, err := c.ctl(ctx, "ovs", "--if-exists", "del-port", "br-int", s.HostName); err != nil {
				return err
			}
		}
		if br := "kb" + model.ID(s.UID)[:10]; (s.BridgeActive || s.Transit) && !used[br] {
			if _, err := c.ctl(ctx, "ovs", "--if-exists", "del-br", br); err != nil {
				return err
			}
		}
		if s.VNI != 0 && !used[fmt.Sprint("ev", s.VNI)] {
			for _, prefix := range []string{"ev", "ea", "eb"} {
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
		if seg.Spec.Type != "L3" || seg.Spec.L3Mode == "Route" {
			continue
		}
		for _, r := range seg.Routes {
			p, err := netip.ParsePrefix(r.Dst)
			if err != nil || p.Bits() == 0 {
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
			paths[key] = nl.Route{Protocol: 196, Priority: 427, Table: seg.Table, Dst: &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}, Gw: gw.AsSlice()}
		}
	}
	return paths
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
