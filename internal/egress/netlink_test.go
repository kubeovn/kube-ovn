package egress

import (
	"net"
	"net/netip"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"golang.org/x/sys/unix"
)

// Require an explicit opt-in and isolate all kernel writes on a new network namespace.
func privateNetwork(t *testing.T) {
	t.Helper()
	if os.Getenv("FABRIC_NFT_TEST") != "1" {
		t.Skip("requires nftables inet NAT and a private network namespace")
	}
	runtime.LockOSThread()
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		t.Fatalf("cannot create private network namespace: %v", err)
	}
	// Leave the thread locked. Go retires it and the namespace on test exit.
	t.Setenv("PATH", t.TempDir())
}

func TestNetlinkTransaction(t *testing.T) {
	privateNetwork(t)
	s := testGateway()
	seg := &s.Segments[0]
	seg.Egress.SNAT.Backend = api.SNATBackendHost
	seg.Egress.SNAT.NodePolicies = []api.NodePolicy{{Name: "local", Rules: []api.SNATRule{
		{Match: &api.FlowMatch{Protocol: "TCP", DestinationPorts: []int64{443, 8443, 443}, DestinationCIDRs: []string{"198.18.0.0/16", "198.18.1.0/24", "203.0.113.0/24", "fd00::/8", "ffff::/16"}}, Action: "SNAT", Source: &api.SNATSource{Type: "InterfaceAddress", Selection: "LowestIP"}},
		{Match: &api.FlowMatch{Protocol: "UDP"}, Action: "NoSNAT"},
		{Action: "SNAT", Source: &api.SNATSource{Type: "Masquerade"}},
	}}}
	for _, ip := range []string{"10.40.2.11", "fd00::a", "fd00::b"} {
		seg.EgressSources = append(seg.EgressSources, model.EgressSource{IP: netip.MustParseAddr(ip)})
	}
	lookup := func(model.Segment, map[string]bool) (domain, error) {
		d := testDomain()
		d.addresses["wan-c"] = append(d.addresses["wan-c"], netip.MustParseAddr("2001:db8::10"))
		d.routes = append(d.routes, path{iface: "wan-c", prefix: netip.MustParsePrefix("::/0"), gateway: netip.MustParseAddr("fe80::1")})
		return d, nil
	}
	b, err := compile(s, lookup)
	if err != nil || len(b.errors) > 0 || len(b.sets) == 0 {
		t.Fatalf("compile: %v, %+v", err, b)
	}
	b.apiMasquerade("kh0", netip.MustParsePrefix("10.40.2.0/24"), netip.MustParseAddrPort("192.0.2.240:6443"))
	ctx := t.Context()
	conn, err := nftables.New()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	owned, err := conn.ListTableOfFamily(table, nftables.TableFamilyINet)
	if err != nil {
		t.Fatal(err)
	}
	sets, err := conn.GetSets(owned)
	if err != nil || len(sets) != len(b.sets) {
		t.Fatalf("sets %d, want %d: %v", len(sets), len(b.sets), err)
	}
	invalid := startBatch()
	invalid.rule(classifyChain, expressions{&expr.Cmp{Register: register, Data: []byte{1}}})
	if err := invalid.commit(ctx); err == nil {
		t.Fatal("kernel accepted an uninitialized register")
	}
	if _, err := conn.ListChain(owned, translateChain); err != nil {
		t.Fatalf("lost previous NAT chain on failed transaction: %v", err)
	}
	for range 2 {
		if err := Apply(ctx, model.Snapshot{}); err != nil {
			t.Fatal(err)
		}
	}
	tables, err := conn.ListTables()
	if err != nil || len(tables) != 0 {
		t.Fatalf("cleanup: %v %v", tables, err)
	}
}

// Exercise route, interface, address set, port set and conntrack expressions
// in the kernel. All three namespaces disappear when the test thread exits.
func TestNetlinkSNAT(t *testing.T) {
	privateNetwork(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	gatewayNS, err := netns.Get()
	must(err)
	defer gatewayNS.Close()
	must(os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o600))
	configure := func(name, cidr string) netlink.Link {
		t.Helper()
		link, err := netlink.LinkByName(name)
		must(err)
		addr, err := netlink.ParseAddr(cidr)
		must(err)
		must(netlink.AddrAdd(link, addr))
		must(netlink.LinkSetUp(link))
		return link
	}
	endpoint := func(name, local, remote, gw, listen string) *net.UDPConn {
		t.Helper()
		peer := name + "-peer"
		ns, err := netns.New()
		must(err)
		defer ns.Close()
		must(netns.Set(gatewayNS))
		must(netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: name}, PeerName: peer, PeerNamespace: netlink.NsFd(ns)}))
		configure(name, local)
		must(netns.Set(ns))
		link := configure(peer, remote)
		if gw != "" {
			must(netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gw).To4()}))
		} else {
			configure("lo", "198.18.1.10/32")
		}
		addr, err := net.ResolveUDPAddr("udp4", listen)
		must(err)
		socket, err := net.ListenUDP("udp4", addr)
		must(err)
		t.Cleanup(func() { _ = socket.Close() })
		must(netns.Set(gatewayNS))
		return socket
	}
	pod := endpoint("eg-c", "10.40.2.1/24", "10.40.2.10/24", "10.40.2.1", "10.40.2.10:0")
	wan := endpoint("wan-c", "203.0.113.31/24", "203.0.113.1/24", "", "198.18.1.10:8443")
	_, dst, err := net.ParseCIDR("198.18.0.0/16")
	must(err)
	must(netlink.RouteAdd(&netlink.Route{Dst: dst, Gw: net.ParseIP("203.0.113.1").To4()}))
	s := testGateway()
	seg := &s.Segments[0]
	seg.EgressSources = append(seg.EgressSources, model.EgressSource{IP: netip.MustParseAddr("10.40.2.11")})
	seg.Egress.SNAT.Backend = api.SNATBackendHost
	seg.Egress.SNAT.NodePolicies = []api.NodePolicy{{Name: "local", Rules: []api.SNATRule{{
		Match: &api.FlowMatch{
			Protocol: "UDP", DestinationPorts: []int64{443, 8443},
			DestinationCIDRs: []string{"198.18.1.0/24", "198.18.3.0/24"},
			OutputInterface:  "wan-c", Route: &api.FlowMatchRoute{NextHop: "203.0.113.1"},
		},
		Action: "SNAT", Source: &api.SNATSource{Type: "Fixed", Address: "203.0.113.31"},
	}}}}
	must(Apply(t.Context(), s))
	exchange := func(from, to *net.UDPConn, dst net.Addr) net.Addr {
		t.Helper()
		must(to.SetReadDeadline(time.Now().Add(5 * time.Second)))
		_, err := from.WriteTo([]byte("probe"), dst)
		must(err)
		var data [16]byte
		n, peer, err := to.ReadFrom(data[:])
		must(err)
		if string(data[:n]) != "probe" {
			t.Fatalf("unexpected payload: %q", data[:n])
		}
		return peer
	}
	translated := exchange(pod, wan, wan.LocalAddr())
	if translated.(*net.UDPAddr).IP.String() != "203.0.113.31" {
		t.Fatalf("wrong SNAT source %s", translated)
	}
	if reply := exchange(wan, pod, translated); reply.String() != wan.LocalAddr().String() {
		t.Fatalf("unexpected reply %s", reply)
	}
}
