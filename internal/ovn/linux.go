package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/db"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	nl "github.com/vishvananda/netlink"
	rtnl "github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	alias             = api.GroupName + "/fabric"
	linkAttempts      = 50
	linkRetryInterval = 100 * time.Millisecond
)

func bridgeName(uid string) string {
	return db.FabricBridgePrefix + model.ID(uid)[:db.FabricBridgeIDLength]
}

func owned(link nl.Link, master nl.Link) (nl.Link, error) {
	name := link.Attrs().Name
	current, err := nl.LinkByName(name)
	var missing nl.LinkNotFoundError
	if errors.As(err, &missing) {
		link.Attrs().Alias = alias
		if err = nl.LinkAdd(link); err != nil {
			return nil, fmt.Errorf("create %s: %w", name, err)
		}
		current, err = nl.LinkByName(name)
		if err == nil && current.Attrs().Alias != alias {
			if err = nl.LinkSetAlias(current, alias); err != nil {
				return nil, err
			}
			current, err = nl.LinkByName(name)
		}
	}
	if err != nil {
		return nil, err
	}
	if current.Type() != link.Type() || current.Attrs().Alias != alias {
		return nil, fmt.Errorf("foreign link %s", name)
	}
	if master != nil && current.Attrs().MasterIndex != master.Attrs().Index {
		if err = nl.LinkSetMaster(current, master); err != nil {
			return nil, err
		}
	}
	return current, nl.LinkSetUp(current)
}

func (c Client) aux(ctx context.Context, s model.Segment, port int) error {
	id := strconv.Itoa(s.VNI)
	bridge, err := owned(&nl.Bridge{LinkAttrs: nl.LinkAttrs{Name: model.EVPNBridgePrefix + id}}, nil)
	if err != nil {
		return err
	}
	_, err = owned(&nl.Dummy{LinkAttrs: nl.LinkAttrs{Name: model.AdvertisePrefix + id}}, bridge)
	if err != nil {
		return err
	}
	var sys nl.Link
	for range linkAttempts {
		sys, err = nl.LinkByName("vxlan_sys_" + strconv.Itoa(s.UDP))
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(linkRetryInterval):
		}
	}
	if err != nil {
		return fmt.Errorf("OVS VXLAN UDP %d: %w", s.UDP, err)
	}
	want := &nl.Vxlan{LinkAttrs: nl.LinkAttrs{Name: model.VXLANPrefix + id}, VxlanId: s.VNI, VtepDevIndex: sys.Attrs().Index, Port: port, SrcAddr: net.ParseIP(s.Source.Address), Learning: false}
	link, err := owned(want, bridge)
	if err != nil {
		return err
	}
	actual := link.(*nl.Vxlan)
	if actual.VxlanId != s.VNI || actual.Port != port || actual.Learning || !actual.SrcAddr.Equal(want.SrcAddr) || actual.VtepDevIndex != want.VtepDevIndex {
		return fmt.Errorf("VXLAN device %s needs drain before reconfiguration", want.Name)
	}
	return nil
}

func (c Client) host(ctx context.Context, s model.Segment) error {
	var vrf nl.Link
	if s.VRF != "" {
		var err error
		vrf, err = owned(&nl.Vrf{LinkAttrs: nl.LinkAttrs{Name: s.VRF}, Table: uint32(s.Table)}, nil)
		if err != nil {
			return err
		}
		if vrf.(*nl.Vrf).Table != uint32(s.Table) {
			return fmt.Errorf("VRF table mismatch on %s", s.VRF)
		}
	}
	if s.RouteNode.Source.Interface != "" {
		upstream, err := nl.LinkByName(s.RouteNode.Source.Interface)
		if err != nil {
			return err
		}
		index := 0
		if vrf != nil {
			index = vrf.Attrs().Index
		}
		if upstream.Attrs().MasterIndex != index {
			return fmt.Errorf("uplink %s is outside table %d", upstream.Attrs().Name, s.Table)
		}
	}
	if s.HostName == "" {
		return nil
	}
	port := db.Port{Bridge: db.IntegrationBridge, Name: s.HostName, IfaceID: db.HostPortPrefix + s.Switch, MTU: s.MTU, MAC: s.HostMAC}
	if err := c.DB.EnsurePort(ctx, port); err != nil {
		return err
	}
	link, err := nl.LinkByName(s.HostName)
	if err != nil {
		return err
	}
	if vrf != nil {
		if link.Attrs().MasterIndex != vrf.Attrs().Index {
			if err = nl.LinkSetMaster(link, vrf); err != nil {
				return err
			}
		}
	} else if link.Attrs().MasterIndex != 0 {
		return fmt.Errorf("main interface %s already enslaved", s.HostName)
	}
	if err = nl.LinkSetUp(link); err != nil {
		return err
	}
	current, err := nl.AddrList(link, nl.FAMILY_ALL)
	if err != nil {
		return err
	}
	for _, a := range current {
		if !a.IP.IsGlobalUnicast() {
			continue
		}
		if !slices.ContainsFunc(s.Hosts, func(ip netip.Addr) bool { return a.IP.Equal(ip.AsSlice()) }) {
			if err = nl.AddrDel(link, &a); err != nil {
				return err
			}
		}
	}
	for _, a := range s.Hosts {
		p, err := s.Prefix(a)
		if err != nil {
			return err
		}
		addr, err := nl.ParseAddr(p.String())
		if err != nil {
			return err
		}
		if err = nl.AddrReplace(link, addr); err != nil {
			return err
		}
	}
	if s.Spec.Type == api.SubnetTypeL3 || s.Transit {
		if err := disableRPFilter(link.Attrs().Index); err != nil {
			return fmt.Errorf("disable rp_filter on %s: %w", s.HostName, err)
		}
	}
	return nil
}

// Set only this interface's IPv4 rp_filter. Container runtimes mount
// /proc/sys read-only, but RTM_SETLINK works with CAP_NET_ADMIN.
func disableRPFilter(index int) error {
	const ipv4DevconfRPFilter = 8 // IPV4_DEVCONF_RP_FILTER in linux/ip.h
	req := rtnl.NewNetlinkRequest(unix.RTM_SETLINK, unix.NLM_F_ACK)
	msg := rtnl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(index)
	req.AddData(msg)
	spec := rtnl.NewRtAttr(unix.IFLA_AF_SPEC, nil)
	ipv4 := spec.AddRtAttr(unix.AF_INET, nil)
	conf := ipv4.AddRtAttr(unix.IFLA_INET_CONF, nil)
	conf.AddRtAttr(ipv4DevconfRPFilter, rtnl.Uint32Attr(0))
	req.AddData(spec)
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	return err
}

// A former external bridge can survive as an isolated EVPN anchor. Detach
// the old NIC before changing its network mapping or enabling a new gateway.
func (c Client) detachUplinks(ctx context.Context, plan, previous model.Snapshot) error {
	for _, old := range previous.Segments {
		if !old.BridgeActive || old.Spec.Bridge == nil {
			continue
		}
		before := old.Spec.Bridge
		if slices.ContainsFunc(plan.Segments, func(s model.Segment) bool {
			after := s.Spec.Bridge
			return s.UID == old.UID && s.BridgeActive && after != nil && after.Interface == before.Interface && after.VLAN == before.VLAN && after.Physnet == before.Physnet
		}) {
			continue
		}
		if err := c.DB.DeletePort(ctx, bridgeName(old.UID), before.Interface, ""); err != nil && !errors.Is(err, db.ErrForeign) {
			return err
		}
	}
	return nil
}

func (c Client) linux(ctx context.Context, s model.Snapshot) error {
	var ports, locals, mappings []string
	used := map[int]bool{}
	for _, seg := range s.Segments {
		if seg.VNI > 0 {
			if !used[seg.UDP] {
				ports = append(ports, strconv.Itoa(seg.UDP))
				used[seg.UDP] = true
			}
			locals = append(locals, fmt.Sprintf("%d-%s", seg.VNI, seg.Source.Address))
		}
		if seg.BridgeActive || seg.VNI > 0 {
			br := bridgeName(seg.UID)
			var uplink string
			var vlan int64
			physnet := anchorPrefix + seg.Switch
			if seg.BridgeActive {
				bind := seg.Spec.Bridge
				nic, err := nl.LinkByName(bind.Interface)
				if err != nil {
					return err
				}
				addrs, err := nl.AddrList(nic, nl.FAMILY_ALL)
				if err != nil {
					return err
				}
				if slices.ContainsFunc(addrs, func(a nl.Addr) bool { return a.IP.IsGlobalUnicast() }) {
					return fmt.Errorf("refusing to bridge addressed uplink %s", bind.Interface)
				}
				physnet = bind.Physnet
				uplink, vlan = bind.Interface, bind.VLAN
			}
			if err := c.DB.EnsureBridge(ctx, br, uplink, vlan); err != nil {
				return err
			}
			mappings = append(mappings, physnet+":"+br)
		}
	}
	if err := c.DB.ConfigureEVPN(ctx, ports, locals, mappings); err != nil {
		return err
	}
	dynamic := map[int]int{}
	for _, seg := range s.Segments {
		if seg.VNI == 0 {
			continue
		}
		if link, err := nl.LinkByName(fmt.Sprint(model.VXLANPrefix, seg.VNI)); err == nil {
			vx, ok := link.(*nl.Vxlan)
			if !ok || vx.Port < c.AuxMin || vx.Port > c.AuxMax || used[vx.Port] {
				return fmt.Errorf("auxiliary port conflict for VNI %d", seg.VNI)
			}
			used[vx.Port] = true
			dynamic[seg.VNI] = vx.Port
		}
	}
	for _, seg := range s.Segments {
		if err := c.host(ctx, seg); err != nil {
			return err
		}
		if seg.VNI == 0 {
			continue
		}
		port := dynamic[seg.VNI]
		if port == 0 {
			size := c.AuxMax - c.AuxMin + 1
			for i := 0; i < size; i++ {
				candidate := c.AuxMin + (seg.VNI+i)%size
				if !used[candidate] {
					port = candidate
					break
				}
			}
			if port == 0 {
				return errors.New("auxiliary UDP port pool exhausted")
			}
			used[port] = true
		}
		if err := c.aux(ctx, seg, port); err != nil {
			return err
		}
	}
	return nil
}
