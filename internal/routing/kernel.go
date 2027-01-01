package routing

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	routeProtocol = 197
	routeMetric   = 120
)

// Recompute from the complete RIB. A withdrawal of one RD thus cannot
// remove another RD's identical forwarding entry.
func (t *kernelTable) reconcile(want forwarding) error {
	// Persist ownership before netlink. A crash may happen on either side
	// of the ACK, so replay desired entries even if they are in the journal.
	for k, v := range want {
		e := kernelEntry{k, v}
		if !t.owned[e] {
			t.owned[e] = true
			t.dirty = true
		}
	}
	if err := t.save(); err != nil {
		return err
	}
	var problems []error
	for _, kind := range []entryKind{route, neighbor, fdb, flood} {
		for e := range t.owned {
			k, old := e.key, e.value
			if k.kind != kind {
				continue
			}
			// Only flood uses APPEND. The other kinds replace old values
			// atomically and need no explicit delete on a next-hop change.
			if v, ok := want[k]; ok && (kind != flood || v == old) {
				continue
			}
			err := t.write(k, old, false)
			var missing netlink.LinkNotFoundError
			if err != nil && !errors.As(err, &missing) && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) && !errors.Is(err, unix.ENODEV) {
				problems = append(problems, fmt.Errorf("withdraw %s on %s: %w", k.dst, k.device, err))
				continue
			}
			delete(t.owned, e)
			delete(t.installed, k)
			t.dirty = true
		}
	}
	for _, kind := range []entryKind{flood, fdb, neighbor, route} {
		for k, v := range want {
			if k.kind != kind {
				continue
			}
			if t.installed[k] == v {
				continue
			}
			if err := t.write(k, v, true); err != nil {
				delete(t.installed, k)
				problems = append(problems, fmt.Errorf("install %s on %s: %w", k.dst, k.device, err))
				continue
			}
			t.installed[k] = v
		}
		if len(problems) > 0 {
			break
		}
	}
	for e := range t.owned {
		if actual, ok := t.installed[e.key]; ok && actual != e.value && actual == want[e.key] && e.key.kind != flood {
			delete(t.owned, e)
			t.dirty = true
		}
	}
	return errors.Join(errors.Join(problems...), t.save())
}

func (k forwardingKey) write(v forwardingValue, add bool) error {
	if k.kind == route {
		prefix := netip.MustParsePrefix(k.dst)
		dst := &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), prefix.Addr().BitLen())}
		rt := &netlink.Route{Table: int(k.table), Protocol: routeProtocol, Priority: routeMetric, Dst: dst, Gw: v.hop.AsSlice()}
		if !add {
			// The installed gateway can be the recursively resolved underlay
			// gateway. Match our protocol, table, metric and destination.
			rt.Gw = nil
			return netlink.RouteDel(rt)
		}
		routes, err := netlink.RouteGetWithOptions(rt.Gw, &netlink.RouteGetOptions{VrfName: k.device})
		if err != nil {
			return err
		}
		for _, r := range routes {
			if r.LinkIndex > 0 && r.Type == unix.RTN_UNICAST && r.Protocol != routeProtocol && r.Table == rt.Table {
				rt.LinkIndex = r.LinkIndex
				if r.Gw != nil {
					rt.Gw = r.Gw
				}
				return netlink.RouteReplace(rt)
			}
		}
		return fmt.Errorf("no underlay route to %s in table %d", v.hop, k.table)
	}
	link, err := netlink.LinkByName(k.device)
	if err != nil {
		return err
	}
	mac, err := net.ParseMAC(v.mac)
	if err != nil {
		return err
	}
	if k.kind == neighbor {
		if link.Type() != "bridge" {
			if !add {
				return nil // the original bridge is gone
			}
			return fmt.Errorf("expected bridge")
		}
		n := &netlink.Neigh{LinkIndex: link.Attrs().Index, IP: v.hop.AsSlice(), HardwareAddr: mac, Flags: unix.NTF_EXT_LEARNED, State: unix.NUD_NOARP}
		if add {
			return netlink.NeighSet(n)
		}
		return netlink.NeighDel(n)
	}
	vx, ok := link.(*netlink.Vxlan)
	if !ok || vx.VxlanId != int(v.vni) {
		if !add {
			return nil // the original VXLAN device is gone
		}
		return fmt.Errorf("expected VXLAN VNI %d", v.vni)
	}
	return writeFDB(vx.Index, mac, v, k.kind == flood, add)
}

// netlink.Neigh has no UDP port field. NDA_PORT is network byte order,
// and IMET needs APPEND since several VTEPs share the all-zero MAC.
func writeFDB(index int, mac net.HardwareAddr, v forwardingValue, imet, add bool) error {
	msg := &netlink.Ndmsg{Family: unix.AF_BRIDGE, Index: uint32(index), State: unix.NUD_NOARP, Flags: unix.NTF_SELF}
	mode := unix.NLM_F_REPLACE
	if imet {
		mode = unix.NLM_F_APPEND
		msg.State |= unix.NUD_PERMANENT
	} else {
		// VXLAN requires REACHABLE or PERMANENT even for static entries.
		msg.State |= unix.NUD_REACHABLE
		msg.Flags |= unix.NTF_EXT_LEARNED
	}
	op, flags := unix.RTM_DELNEIGH, unix.NLM_F_ACK
	if add {
		op = unix.RTM_NEWNEIGH
		flags |= unix.NLM_F_CREATE | mode
	}
	req := nl.NewNetlinkRequest(op, flags)
	req.AddData(msg)
	req.AddData(nl.NewRtAttr(netlink.NDA_LLADDR, mac))
	req.AddData(nl.NewRtAttr(netlink.NDA_DST, v.hop.AsSlice()))
	req.AddData(nl.NewRtAttr(netlink.NDA_PORT, binary.BigEndian.AppendUint16(nil, uint16(v.port))))
	_, err := req.Execute(unix.NETLINK_ROUTE, 0)
	if add && imet && errors.Is(err, unix.EEXIST) {
		return nil
	}
	return err
}
