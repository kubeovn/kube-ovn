package node

import (
	"net"
	"net/netip"
	"testing"

	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestMultiInterfaceResult(t *testing.T) {
	snapshot, pod, req := linkFixture()
	links, err := endpoints(snapshot, pod, req)
	if err != nil {
		t.Fatal(err)
	}
	if links[0].addresses[1].Flags&unix.IFA_F_NODAD == 0 {
		t.Fatal("IPv6 address may remain tentative during ADD")
	}
	host := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{HardwareAddr: net.HardwareAddr{2, 1, 2, 3, 4, 5}}}
	result := &current.Result{}
	for _, e := range links {
		e.appendResult(result, host, req.Netns)
	}
	if len(result.Interfaces) != 4 || len(result.IPs) != 3 || len(result.Routes) != 3 {
		t.Fatal(result)
	}
	for i, want := range []string{links[0].host, req.IfName, links[1].host, "net1"} {
		nic := result.Interfaces[i]
		if nic.Name != want || nic.Mtu != 1400 || (nic.Sandbox == req.Netns) != (i%2 == 1) {
			t.Fatalf("interface %d: %+v", i, nic)
		}
	}
	for i, gw := range []string{"10.10.0.1", "fd00::1", "10.10.0.1"} {
		ip := result.IPs[i]
		if ip.Interface == nil || *ip.Interface != 1 || ip.Gateway.String() != gw || ip.Address.String() != pod.Ports[1].Addresses[i].String() {
			t.Fatalf("address %d: %+v", i, ip)
		}
	}
	if r := result.Routes[2]; r.Priority != 8 || r.Dst.String() != "192.0.2.0/24" || r.GW.String() != "10.10.0.5" {
		t.Fatalf("route: %+v", r)
	}
}

func TestInvalidLinkPlans(t *testing.T) {
	for name, change := range map[string]func([]model.Port){
		"no primary":          func(p []model.Port) { p[1].Primary = false },
		"two primary":         func(p []model.Port) { p[0].Primary = true },
		"missing switch":      func(p []model.Port) { p[0].Switch = "unknown" },
		"invalid MTU":         func(p []model.Port) { p[1].MTU = 0 },
		"duplicate host peer": func(p []model.Port) { p[0].Name = p[1].Name },
		"loopback":            func(p []model.Port) { p[0].Interface = "lo" },
		"multicast MAC":       func(p []model.Port) { p[1].MAC = "01:00:5e:00:00:01" },
		"zero MAC":            func(p []model.Port) { p[1].MAC = "00:00:00:00:00:00" },
		"invalid address":     func(p []model.Port) { p[1].Addresses[0] = netip.Prefix{} },
		"mixed families":      func(p []model.Port) { p[1].Routes[0].Via = "fd00::1" },
		"invalid metric":      func(p []model.Port) { p[1].Routes[0].Metric = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			s, pod, req := linkFixture()
			change(pod.Ports)
			if _, err := endpoints(s, pod, req); err == nil {
				t.Fatal("invalid link plan accepted")
			}
		})
	}
}
