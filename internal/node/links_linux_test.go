package node

import (
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"github.com/kubeovn/kube-ovn/v2/internal/ovn"
	"github.com/kubeovn/kube-ovn/v2/internal/wire"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

func linkFixture() (model.Snapshot, model.Pod, wire.Request) {
	snapshot := model.Snapshot{Segments: []model.Segment{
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
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	snapshot, pod, req := linkFixture()
	host, _ := linkIdentity(pod.Ports[1], req)
	t.Setenv("PRIMARY_VETH", host)
	mock := `#!/bin/sh
case "$*" in
  *"wait-until Logical_Switch_Port extra "*) test -z "$FAIL_BIND" || { echo "injected bind failure"; exit 1; } ;;
  *"get Interface $PRIMARY_VETH "*) echo primary ;;
  *"get Interface "*) echo extra ;;
  *"get Logical_Switch_Port "*) echo true ;;
  *"lsp-del "*) echo "$*" >> "$DELETIONS" ;;
esac
`
	log := filepath.Join(dir, "deleted")
	t.Setenv("DELETIONS", log)
	for _, exe := range []string{"ovs-vsctl", "ovn-nbctl"} {
		if err := os.WriteFile(filepath.Join(dir, exe), []byte(mock), 0o700); err != nil {
			t.Fatal(err)
		}
	}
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
	ctx, ovs := t.Context(), ovn.Client{Run: dir}
	t.Setenv("FAIL_BIND", "1")
	_, bindErr := connect(ctx, ovs, snapshot, pod, req, fd)
	if bindErr == nil || !strings.Contains(bindErr.Error(), "injected bind failure") {
		t.Fatalf("expected bind failure, got %v", bindErr)
	}
	data, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(data), "lsp-del extra") || !strings.Contains(string(data), "lsp-del primary") {
		t.Fatalf("failed to roll back logical ports: %q %v, bind: %v", data, err, bindErr)
	}
	for _, port := range pod.Ports {
		link, err := ownedVeth(linkIdentity(port, req))
		if err != nil || link != nil {
			t.Fatalf("leaked veth: %v %v", link, err)
		}
	}
	t.Setenv("FAIL_BIND", "")
	result, err := connect(ctx, ovs, snapshot, pod, req, fd)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Interfaces) != 4 || len(result.IPs) != 3 || len(result.Routes) != 3 || result.Interfaces[1].Name != req.IfName || result.Interfaces[3].Name != "net1" || *result.IPs[2].Interface != 1 || result.IPs[1].Gateway.String() != "fd00::1" || result.Routes[2].Priority != 8 {
		t.Fatalf("unexpected CNI result: %+v", result)
	}
	if err := check(ctx, ovs, snapshot, pod, req, fd); err != nil {
		t.Fatal(err)
	}
	h, err := netlink.NewHandleAt(netns.NsHandle(fd.Fd()), unix.NETLINK_ROUTE)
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
	if err := check(ctx, ovs, snapshot, pod, req, fd); err == nil || !strings.Contains(err.Error(), "missing address") {
		t.Fatalf("undetected address drift: %v", err)
	}
	r := result.Routes[2]
	if err := h.RouteDel(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: &r.Dst, Gw: r.GW, Priority: r.Priority}); err != nil {
		t.Fatal(err)
	}
	retry, err := connect(ctx, ovs, snapshot, pod, req, fd)
	if err != nil || !reflect.DeepEqual(result, retry) {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if err := check(ctx, ovs, snapshot, pod, req, fd); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := disconnect(ctx, ovs, pod, req); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.LinkByName(req.IfName); err == nil {
		t.Fatal("pod link survived DEL")
	}
	t.Run("Lifecycle", func(t *testing.T) { testLifecycle(t, dir, fd.Name()) })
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
