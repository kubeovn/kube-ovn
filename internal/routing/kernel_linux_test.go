package routing

import (
	"net/netip"
	"os"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestEVPNForwarding(t *testing.T) {
	if os.Getenv("FABRIC_EVPN_TEST") != "1" {
		t.Skip("requires a private network namespace with VXLAN support")
	}
	const (
		device = "ev21001"
		vni    = 21001
		mac    = "02:00:00:00:00:01"
	)
	vx := &netlink.Vxlan{LinkAttrs: netlink.LinkAttrs{Name: device}, VxlanId: vni, Port: 20001}
	if err := netlink.LinkAdd(vx); err != nil {
		t.Fatal(err)
	}
	defer netlink.LinkDel(vx)
	if err := netlink.LinkSetUp(vx); err != nil {
		t.Fatal(err)
	}
	hop := netip.MustParseAddr("192.0.2.2")
	want := forwarding{
		{kind: flood, device: device, dst: hop.String()}: {hop: hop, vni: vni, port: DefaultVXLANPort, mac: zeroMAC},
		{kind: fdb, device: device, dst: mac}:            {hop: hop, vni: vni, port: DefaultVXLANPort, mac: mac},
	}
	table := newKernelTable()
	check := func(expected map[string]int) {
		t.Helper()
		entries, err := netlink.NeighList(vx.Index, unix.AF_BRIDGE)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.IP.Equal(hop.AsSlice()) {
				continue
			}
			address := e.HardwareAddr.String()
			flags, ok := expected[address]
			if !ok || e.Flags&flags != flags {
				t.Fatalf("unexpected VXLAN entry: %+v", e)
			}
			delete(expected, address)
		}
		if len(expected) != 0 {
			t.Fatalf("missing entries: %v", expected)
		}
	}
	if err := table.reconcile(want); err != nil {
		t.Fatal(err)
	}
	check(map[string]int{mac: unix.NTF_EXT_LEARNED, zeroMAC: unix.NTF_SELF})
	if err := table.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	check(nil)
}
