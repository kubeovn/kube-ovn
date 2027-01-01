package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
	nl "github.com/vishvananda/netlink"
)

const alias = "kubeovn.io/fabric"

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
	bridge, err := owned(&nl.Bridge{LinkAttrs: nl.LinkAttrs{Name: "eb" + id}}, nil)
	if err != nil {
		return err
	}
	_, err = owned(&nl.Dummy{LinkAttrs: nl.LinkAttrs{Name: "ea" + id}}, bridge)
	if err != nil {
		return err
	}
	var sys nl.Link
	for range 50 {
		sys, err = nl.LinkByName("vxlan_sys_" + strconv.Itoa(s.UDP))
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if err != nil {
		return fmt.Errorf("OVS VXLAN UDP %d: %w", s.UDP, err)
	}
	want := &nl.Vxlan{LinkAttrs: nl.LinkAttrs{Name: "ev" + id}, VxlanId: s.VNI, VtepDevIndex: sys.Attrs().Index, Port: port, SrcAddr: net.ParseIP(s.Source.Address), Learning: false}
	link, err := owned(want, bridge)
	if err != nil {
		return err
	}
	actual := link.(*nl.Vxlan)
	if actual.VxlanId != s.VNI || actual.Port != port || actual.Learning || !actual.SrcAddr.Equal(want.SrcAddr) || actual.VtepDevIndex != want.VtepDevIndex {
		return fmt.Errorf("VXLAN device ev%s needs drain before reconfiguration", id)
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
	_, err := c.ctl(ctx, "ovs", "--may-exist", "add-port", "br-int", s.HostName, "--", "set", "Interface", s.HostName, "type=internal", "external_ids:iface-id=host-"+s.Switch, fmt.Sprint("mtu_request=", s.MTU), "mac="+strconv.Quote(s.HostMAC))
	if err != nil {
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
	if s.Spec.Type == "L3" || s.Transit {
		path := "/proc/sys/net/ipv4/conf/" + s.HostName + "/rp_filter"
		if err := os.WriteFile(path, []byte("0"), 0o644); err != nil {
			return err
		}
	}
	return nil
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
		if _, err := c.ctl(ctx, "ovs", "--if-exists", "del-port", "kb"+model.ID(old.UID)[:10], before.Interface); err != nil {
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
			br := "kb" + model.ID(seg.UID)[:10]
			args := []string{"--may-exist", "add-br", br}
			physnet := "anchor-" + seg.Switch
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
				args = append(args, "--", "--may-exist", "add-port", br, bind.Interface)
				if bind.VLAN > 0 {
					args = append(args, "--", "set", "Port", bind.Interface, "vlan_mode=trunk", fmt.Sprint("trunks=", bind.VLAN))
				}
			}
			if _, err := c.ctl(ctx, "ovs", args...); err != nil {
				return err
			}
			mappings = append(mappings, physnet+":"+br)
		}
	}
	// Preserve the site's external gateway provider bridges.
	old, err := c.ctl(ctx, "ovs", "--if-exists", "get", "Open_vSwitch", ".", "external_ids:ovn-bridge-mappings")
	if err != nil {
		return err
	}
	for _, v := range strings.Split(strings.Trim(old, "\""), ",") {
		if _, br, ok := strings.Cut(v, ":"); ok && !strings.HasPrefix(br, "kb") {
			mappings = append(mappings, v)
		}
	}
	args := []string{"set", "Open_vSwitch", "."}
	for k, v := range map[string][]string{"ovn-evpn-vxlan-ports": ports, "ovn-evpn-local-ip": locals, "ovn-bridge-mappings": mappings} {
		slices.Sort(v)
		args = append(args, "external_ids:"+k+"="+strconv.Quote(strings.Join(v, ",")))
	}
	if _, err := c.ctl(ctx, "ovs", args...); err != nil {
		return err
	}
	dynamic := map[int]int{}
	for _, seg := range s.Segments {
		if seg.VNI == 0 {
			continue
		}
		if link, err := nl.LinkByName(fmt.Sprint("ev", seg.VNI)); err == nil {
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
