package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/cni/pkg/utils"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/routing"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const (
	vethType          = "veth"
	cleanupTimeout    = 30 * time.Second
	defaultIPv6Metric = 1024
	vethPrefix        = "kv"
	vethIDLength      = unix.IFNAMSIZ - 1 - len(vethPrefix)
)

type portManager interface {
	PutPort(context.Context, model.Port, model.Segment) error
	Bind(ctx context.Context, host, port string) error
	Check(ctx context.Context, host, port string) error
	DeletePort(ctx context.Context, port, host string) error
}

type endpoint struct {
	port        model.Port
	segment     model.Segment
	host, alias string
	mac         net.HardwareAddr
	addresses   []netlink.Addr
	routes      []*types.Route
}

func linkIdentity(p model.Port, req wire.Request) (string, string) {
	id := model.ID(req.ContainerID, req.IfName, p.Name)
	return vethPrefix + id[:vethIDLength], model.Key + "pod/" + id
}

func endpoints(snapshot model.Snapshot, pod model.Pod, req wire.Request) ([]endpoint, error) {
	segments := make(map[string]model.Segment, len(snapshot.Segments))
	for _, s := range snapshot.Segments {
		segments[s.Switch] = s
	}
	var result []endpoint
	primary := -1
	names, hosts := map[string]bool{}, map[string]bool{}
	for i, p := range pod.Ports {
		if p.Primary {
			if primary >= 0 {
				return nil, errors.New("multiple primary interfaces")
			}
			primary = i
			p.Interface = req.IfName
		}
		if utils.ValidateInterfaceName(p.Interface) != nil || strings.ContainsAny(p.Interface, "%\x00") || p.Interface == "lo" || names[p.Interface] {
			return nil, fmt.Errorf("invalid or duplicate interface %q", p.Interface)
		}
		names[p.Interface] = true
		host, alias := linkIdentity(p, req)
		seg, ok := segments[p.Switch]
		if !ok || p.Name == "" || p.MTU <= 0 || hosts[host] {
			return nil, fmt.Errorf("invalid port %q on switch %q", p.Name, p.Switch)
		}
		hosts[host] = true
		mac, err := net.ParseMAC(p.MAC)
		if err != nil || !routing.ValidUnicastMAC(mac) {
			return nil, fmt.Errorf("invalid MAC %q on %s", p.MAC, p.Interface)
		}
		e := endpoint{port: p, segment: seg, host: host, alias: alias, mac: mac}
		for _, prefix := range p.Addresses {
			if !prefix.IsValid() {
				return nil, fmt.Errorf("invalid address on %s", p.Interface)
			}
			addr := netlink.Addr{IPNet: &net.IPNet{IP: prefix.Addr().AsSlice(), Mask: net.CIDRMask(prefix.Bits(), prefix.Addr().BitLen())}}
			if prefix.Addr().Is6() {
				addr.Flags = unix.IFA_F_NODAD
			}
			e.addresses = append(e.addresses, addr)
		}
		for _, route := range p.Routes {
			_, dst, err := net.ParseCIDR(route.Dst)
			via, viaErr := netip.ParseAddr(route.Via)
			if err != nil || viaErr != nil || (dst.IP.To4() != nil) != via.Is4() || route.Metric < 0 || route.Metric > math.MaxUint32 {
				return nil, fmt.Errorf("invalid route %s via %s on %s", route.Dst, route.Via, p.Interface)
			}
			e.routes = append(e.routes, &types.Route{Dst: *dst, GW: via.AsSlice(), Priority: int(route.Metric)})
		}
		result = append(result, e)
	}
	if primary < 0 {
		return nil, errors.New("missing primary interface")
	}
	// Runtimes read the first IP as the pod IP. Preserve address order within each NIC.
	first := result[primary]
	copy(result[1:], result[:primary])
	result[0] = first
	return result, nil
}

func (e endpoint) appendResult(res *current.Result, host netlink.Link, sandbox string) {
	res.Interfaces = append(res.Interfaces,
		&current.Interface{Name: e.host, Mac: host.Attrs().HardwareAddr.String(), Mtu: e.port.MTU},
		&current.Interface{Name: e.port.Interface, Mac: e.mac.String(), Mtu: e.port.MTU, Sandbox: sandbox})
	index := len(res.Interfaces) - 1
	for _, addr := range e.addresses {
		ip := &current.IPConfig{Interface: &index, Address: *addr.IPNet}
		for _, r := range e.routes {
			linkLocal := addr.IP.To4() == nil && r.GW.To4() == nil && r.GW.IsLinkLocalUnicast()
			if ones, _ := r.Dst.Mask.Size(); ones == 0 && (addr.Contains(r.GW) || linkLocal) {
				ip.Gateway = r.GW
				break
			}
		}
		res.IPs = append(res.IPs, ip)
	}
	res.Routes = append(res.Routes, e.routes...)
}

func connect(ctx context.Context, ovs portManager, snapshot model.Snapshot, pod model.Pod, req wire.Request, sandbox *wire.Sandbox) (*current.Result, error) {
	return wireLinks(ctx, ovs, snapshot, pod, req, sandbox, true)
}

func check(ctx context.Context, ovs portManager, snapshot model.Snapshot, pod model.Pod, req wire.Request, sandbox *wire.Sandbox) error {
	_, err := wireLinks(ctx, ovs, snapshot, pod, req, sandbox, false)
	return err
}

func sandboxHandle(routeFD int) (*netlink.Handle, error) {
	opts := netlink.HandleOptions{RetryInterrupted: true}
	// The handle owns its socket. The wire receiver owns the original FD.
	fd, err := unix.FcntlInt(uintptr(routeFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	sock, err := nl.NewNetlinkSocketFromFd(fd)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return netlink.NewHandleFromSockets(map[int]*nl.SocketHandle{
		unix.NETLINK_ROUTE: {Socket: sock},
	}, opts), nil
}

func wireLinks(ctx context.Context, ovs portManager, snapshot model.Snapshot, pod model.Pod, req wire.Request, sandbox *wire.Sandbox, add bool) (result *current.Result, err error) {
	links, err := endpoints(snapshot, pod, req)
	if err != nil {
		return nil, err
	}
	target := sandbox.Namespace
	hostNS, err := netns.Get()
	if err != nil {
		return nil, err
	}
	defer hostNS.Close()
	if !target.IsOpen() || target.Equal(hostNS) {
		return nil, errors.New("expected a separate pod network namespace")
	}
	h, err := sandboxHandle(sandbox.RouteFD)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	// A retry may find a fully functional attachment. Roll back only the
	// pairs created by this call, including the port whose bind failed.
	var created model.Pod
	defer func() {
		if err == nil || len(created.Ports) == 0 {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		err = errors.Join(err, disconnect(cleanup, ovs, created, req))
	}()
	result = &current.Result{CNIVersion: current.ImplementedSpecVersion}
	for _, e := range links {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		host, err := ownedVeth(e.host, e.alias)
		if err != nil {
			return nil, err
		}
		if host == nil {
			if !add {
				return nil, fmt.Errorf("missing host veth %s", e.host)
			}
			host, err = e.createPair(target)
			if err != nil {
				return nil, fmt.Errorf("create %s: %w", e.port.Interface, err)
			}
			created.Ports = append(created.Ports, e.port)
		}
		if err := e.configure(h, target, host, add); err != nil {
			return nil, fmt.Errorf("%s: %w", e.port.Interface, err)
		}
		if !add {
			if err := ovs.Check(ctx, e.host, e.port.Name); err != nil {
				return nil, err
			}
			continue
		}
		if err := ovs.PutPort(ctx, e.port, e.segment); err != nil {
			return nil, err
		}
		if err := ovs.Bind(ctx, e.host, e.port.Name); err != nil {
			return nil, err
		}
		e.appendResult(result, host, req.Netns)
	}
	return result, nil
}

func (e endpoint) createPair(target netns.NsHandle) (netlink.Link, error) {
	pair := &netlink.Veth{
		LinkAttrs:        netlink.LinkAttrs{Name: e.host, Alias: e.alias, MTU: e.port.MTU},
		PeerName:         e.port.Interface,
		PeerHardwareAddr: e.mac,
		PeerMTU:          uint32(e.port.MTU),
		PeerNamespace:    netlink.NsFd(target),
	}
	if err := netlink.LinkAdd(pair); err != nil {
		return nil, err
	}
	host, err := netlink.LinkByName(e.host)
	if err != nil {
		return nil, errors.Join(err, netlink.LinkDel(pair))
	}
	// Some kernels ignore IFLA_IFALIAS during veth creation.
	if host.Attrs().Alias != e.alias {
		if err := netlink.LinkSetAlias(host, e.alias); err != nil {
			return nil, errors.Join(err, netlink.LinkDel(host))
		}
	}
	return host, nil
}

func ownedVeth(name, alias string) (netlink.Link, error) {
	link, err := netlink.LinkByName(name)
	var missing netlink.LinkNotFoundError
	if errors.As(err, &missing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if link.Type() != vethType || link.Attrs().Alias != alias {
		return nil, fmt.Errorf("foreign link %s (%s, alias %q, expected %q)", name, link.Type(), link.Attrs().Alias, alias)
	}
	return link, nil
}

func (e endpoint) configure(h *netlink.Handle, target netns.NsHandle, host netlink.Link, add bool) error {
	peer, err := h.LinkByName(e.port.Interface)
	if err != nil {
		return err
	}
	nsid, err := netlink.GetNetNsIdByFd(int(target))
	if err != nil {
		return err
	}
	a, b := host.Attrs(), peer.Attrs()
	if peer.Type() != vethType || nsid < 0 || a.NetNsID != nsid || b.ParentIndex != a.Index || a.ParentIndex != b.Index {
		return fmt.Errorf("unexpected peer of %s", a.Name)
	}
	if a.MTU != e.port.MTU || b.MTU != e.port.MTU || !bytes.Equal(b.HardwareAddr, e.mac) {
		return fmt.Errorf("expected MTU %d and MAC %s", e.port.MTU, e.mac)
	}
	if add {
		if len(e.addresses) == 0 {
			// MAC-only attachments must not acquire IPv6 link-local addresses.
			if err := h.LinkSetIP6AddrGenMode(peer, nl.IN6_ADDR_GEN_MODE_NONE); err != nil && !errors.Is(err, unix.EAFNOSUPPORT) {
				return err
			}
		}
		if err := netlink.LinkSetUp(host); err != nil {
			return err
		}
		if err := h.LinkSetUp(peer); err != nil {
			return err
		}
	} else if a.Flags&net.FlagUp == 0 || b.Flags&net.FlagUp == 0 {
		return errors.New("veth is down")
	}
	addrs, err := h.AddrList(peer, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	if len(e.addresses) == 0 && len(addrs) > 0 {
		return errors.New("unexpected IP on MAC-only interface")
	}
	for _, addr := range e.addresses {
		if slices.ContainsFunc(addrs, addr.Equal) {
			continue
		}
		if !add {
			return fmt.Errorf("missing address %s", addr.IPNet)
		}
		if err := h.AddrAdd(peer, &addr); err != nil {
			return fmt.Errorf("add %s: %w", addr.IPNet, err)
		}
	}
	routes, err := h.RouteList(peer, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	for _, r := range e.routes {
		metric := r.Priority
		if metric == 0 && r.GW.To4() == nil {
			metric = defaultIPv6Metric
		}
		if slices.ContainsFunc(routes, func(actual netlink.Route) bool {
			return actual.Dst.String() == r.Dst.String() && actual.Gw.Equal(r.GW) && actual.Priority == metric
		}) {
			continue
		}
		if !add {
			return fmt.Errorf("missing route %s via %s metric %d", r.Dst.String(), r.GW, metric)
		}
		// Do not replace routes installed by other attachments.
		if err := h.RouteAdd(&netlink.Route{Dst: &r.Dst, Gw: r.GW, Priority: metric, LinkIndex: b.Index}); err != nil {
			return fmt.Errorf("add route %s via %s: %w", r.Dst.String(), r.GW, err)
		}
	}
	return nil
}

func disconnect(ctx context.Context, ovs portManager, pod model.Pod, req wire.Request) error {
	var errs []error
	for _, p := range slices.Backward(pod.Ports) {
		name, alias := linkIdentity(p, req)
		host, err := ownedVeth(name, alias)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// The namespace can already be gone. The journal identifies the
		// sandbox that owns the logical port even when the veth disappeared.
		if err := ovs.DeletePort(ctx, p.Name, name); err != nil {
			errs = append(errs, err)
		}
		if host != nil {
			if err := netlink.LinkDel(host); err != nil && !errors.Is(err, unix.ENODEV) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
