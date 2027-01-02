package node

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/kubeovn/kube-ovn/v2/test"
)

func linkFixture() (model.Snapshot, model.Pod, wire.Request) {
	snapshot := model.Snapshot{WorkloadPorts: map[string]string{"primary": "ip", "extra": "ether"}, Segments: []model.Segment{
		{Switch: "ip"},
		{Switch: "ether", Spec: api.SubnetSpec{AddressMode: "MACOnly", AllowedEtherTypes: []string{"0x88b5"}}},
	}}
	pod := model.Pod{Ports: []model.Port{
		{Name: "extra", Interface: "net1", Switch: "ether", MAC: "02:00:00:00:00:02", MTU: 1400},
		{
			Name: "primary", Interface: "eth0", Switch: "ip", Primary: true, MAC: "02:00:00:00:00:01", MTU: 1400,
			Addresses: []netip.Prefix{netip.MustParsePrefix("10.10.0.2/24"), netip.MustParsePrefix("fd00::2/64"), netip.MustParsePrefix("10.10.0.3/24")},
			Routes: []api.AttachedRoute{
				{Dst: "0.0.0.0/0", Via: "10.10.0.1"},
				{Dst: "::/0", Via: "fd00::1"},
				{Dst: "192.0.2.0/24", Via: "10.10.0.5", Metric: 8},
			},
		},
	}}
	req := wire.Request{ContainerID: "sandbox", IfName: "ens3", Netns: "/cni/namespace"}
	return snapshot, pod, req
}

func TestLinkPlan(t *testing.T) {
	snapshot, pod, req := linkFixture()
	links, err := endpoints(snapshot, pod, req)
	if err != nil {
		t.Fatal(err)
	}
	if links[0].port.Interface != req.IfName || links[1].port.Interface != "net1" || pod.Ports[1].Interface != "eth0" {
		t.Fatal("incorrect primary mapping or changed journal")
	}
	req.ContainerID = "other"
	host, alias := linkIdentity(pod.Ports[1], req)
	if host == links[0].host || alias == links[0].alias || len(host) >= unix.IFNAMSIZ {
		t.Fatal("host name or alias collision")
	}
	req.IfName = "net1"
	if _, err := endpoints(snapshot, pod, req); err == nil {
		t.Fatal("accepted an interface name collision")
	}
}

// An unbound logical port has an empty host. Bind can fail after OVS has
// already attached the interface, so cleanup must remove both ports.
type testPorts struct {
	hosts        map[string]string
	failNextBind string
}

func (p *testPorts) PutPort(_ context.Context, port model.Port, seg model.Segment) error {
	if seg.Switch != port.Switch {
		return fmt.Errorf("wrong switch %q for %s", seg.Switch, port.Name)
	}
	if _, exists := p.hosts[port.Name]; !exists {
		p.hosts[port.Name] = ""
	}
	return nil
}

func (p *testPorts) Bind(_ context.Context, host, port string) error {
	if old, exists := p.hosts[port]; !exists || old != "" && old != host {
		return fmt.Errorf("cannot bind %s to %s", port, host)
	}
	p.hosts[port] = host
	if p.failNextBind == port {
		p.failNextBind = ""
		return errors.New("injected bind failure")
	}
	return nil
}

func (p *testPorts) Check(_ context.Context, host, port string) error {
	if host == "" || p.hosts[port] != host {
		return fmt.Errorf("unexpected binding for %s: %s", port, host)
	}
	return nil
}

func (p *testPorts) DeletePort(_ context.Context, port, host string) error {
	if old := p.hosts[port]; old != "" && old != host {
		return fmt.Errorf("wrong host for %s: %s", port, host)
	}
	delete(p.hosts, port)
	return nil
}

func TestSandboxLinks(t *testing.T) {
	if os.Getenv("KOVN_TEST_LINK_CHILD") == "" {
		cmd := exec.Command("unshare", "-Urn", os.Args[0], "-test.run=^TestSandboxLinks$", "-test.v")
		cmd.Env = append(os.Environ(), "KOVN_TEST_LINK_CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			if strings.HasPrefix(string(out), "unshare:") || os.IsNotExist(err) {
				t.Skipf("requires unshare -Urn: %s", out)
			}
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	snapshot, pod, req := linkFixture()
	pod.Ports[1].Routes[1].Via = "fe80::1"
	host, _ := linkIdentity(pod.Ports[1], req)
	space, err := ns.TempNetNS()
	if err != nil {
		t.Fatal(err)
	}
	defer space.Close()
	fd, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", space.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	target := netns.NsHandle(fd.Fd())
	route, err := nl.GetNetlinkSocketAt(target, netns.None(), unix.NETLINK_ROUTE)
	if err != nil {
		t.Fatal(err)
	}
	defer route.Close()
	sandbox := &wire.Sandbox{Namespace: target, RouteFD: route.GetFd()}
	ctx := t.Context()
	ovs := &testPorts{hosts: map[string]string{}, failNextBind: "extra"}
	_, bindErr := connect(ctx, ovs, snapshot, pod, req, sandbox)
	if bindErr == nil || !strings.Contains(bindErr.Error(), "injected bind failure") {
		t.Fatalf("expected bind failure, got %v", bindErr)
	}
	if len(ovs.hosts) != 0 {
		t.Fatalf("failed to roll back logical ports: %v", ovs.hosts)
	}
	for _, port := range pod.Ports {
		link, err := ownedVeth(linkIdentity(port, req))
		if err != nil || link != nil {
			t.Fatalf("leaked veth: %v %v", link, err)
		}
	}
	result, err := connect(ctx, ovs, snapshot, pod, req, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Interfaces) != 4 || len(result.IPs) != 3 || len(result.Routes) != 3 || result.Interfaces[1].Name != req.IfName || result.Interfaces[3].Name != "net1" || *result.IPs[2].Interface != 1 || result.IPs[0].Gateway.String() != "10.10.0.1" || result.IPs[1].Gateway.String() != "fe80::1" || result.Routes[2].Priority != 8 {
		t.Fatalf("unexpected CNI result: %+v", result)
	}
	if err := check(ctx, ovs, snapshot, pod, req, sandbox); err != nil {
		t.Fatal(err)
	}
	h, err := netlink.NewHandleAt(target, unix.NETLINK_ROUTE)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	link, err := h.LinkByName(req.IfName)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.AddrDel(link, &netlink.Addr{IPNet: &result.IPs[2].Address}); err != nil {
		t.Fatal(err)
	}
	if err := check(ctx, ovs, snapshot, pod, req, sandbox); err == nil || !strings.Contains(err.Error(), "missing address") {
		t.Fatalf("undetected address drift: %v", err)
	}
	r := result.Routes[2]
	if err := h.RouteDel(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: &r.Dst, Gw: r.GW, Priority: r.Priority}); err != nil {
		t.Fatal(err)
	}
	retry, err := connect(ctx, ovs, snapshot, pod, req, sandbox)
	if err != nil || !reflect.DeepEqual(result, retry) {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if err := check(ctx, ovs, snapshot, pod, req, sandbox); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := disconnect(ctx, ovs, pod, req); err != nil {
			t.Fatal(err)
		}
	}
	if len(ovs.hosts) != 0 {
		t.Fatalf("logical ports survived DEL: %v", ovs.hosts)
	}
	if _, err := h.LinkByName(req.IfName); err == nil {
		t.Fatal("pod link survived DEL")
	}
	t.Run("Lifecycle", func(t *testing.T) {
		test.RequireNamespaceType(t, int(fd.Fd()))
		testLifecycle(t, t.TempDir(), fd.Name())
	})
	foreign := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: host}, PeerName: "other"}
	if err := netlink.LinkAdd(foreign); err != nil {
		t.Fatal(err)
	}
	if err := disconnect(ctx, ovs, pod, req); err == nil {
		t.Fatal("accepted foreign link")
	}
	if _, err := netlink.LinkByName(host); err != nil {
		t.Fatal("deleted foreign link", err)
	}
}
