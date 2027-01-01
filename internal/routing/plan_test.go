package routing

import (
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
)

func TestRoutingPlanValidation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		edit          func(*Domain)
		goErr, frrErr string
	}{
		{"valid", func(*Domain) {}, "", ""},
		{"reserved table", func(d *Domain) { d.VRF = "blue" }, "invalid VRF", "invalid VRF"},
		{"EVPN in VRF", func(d *Domain) { d.VRF = "blue"; d.Table = 1001 }, "incompatible", "incompatible"},
		{"duplicate VNI", func(d *Domain) { d.VNIs = append(d.VNIs, d.VNIs[0]) }, "invalid VNI", "invalid VNI"},
		{"invalid MAC", func(d *Domain) { d.VNIs[0].MACs[0].Address = "ff:ff:ff:ff:ff:ff" }, "invalid MAC", "invalid MAC"},
		{"invalid IP", func(d *Domain) { d.VNIs[0].MACs[0].IPs = []string{"::"} }, "invalid advertised IP", "invalid advertised IP"},
		{"wrong family", func(d *Domain) { d.Prefixes[0].NextHop = "fd00::1" }, "invalid route", "invalid route"},
		{"prefix conflict", func(d *Domain) { d.Prefixes[2].CIDR = d.Prefixes[0].CIDR; d.Prefixes[2].NextHop = "192.0.2.15" }, "conflicting routes", "conflicting routes"},
		{"bad filter", func(d *Domain) { d.Peers[0].ImportPrefixes = []string{"10.1.1.1/24"} }, "invalid prefix filter", "invalid prefix filter"},
		{"bad RT", func(d *Domain) { d.Peers[0].ExportRTs = []string{"x"} }, "invalid route target", "invalid route target"},
		{"duplicate family", func(d *Domain) { d.Peers[0].Families = []string{"evpn", "evpn"} }, "invalid address family", "invalid address family"},
		{"bad keepalive", func(d *Domain) { d.Peers[0].KeepaliveSeconds = 180 }, "invalid BGP timers", "invalid BGP timers"},
		{"iBGP multihop", func(d *Domain) { d.Peers[0].EBGPMultiHop = 3 }, "multihop", "multihop"},
		{"incomplete secret", func(d *Domain) { d.Peers[0].AuthSecretRef = &SecretRef{Name: "key"} }, "incomplete authentication", "incomplete authentication"},
		{"password", func(d *Domain) { d.Peers[0].Password = "test" }, "", "Secret reference"},
		{"BFD", func(d *Domain) { d.Peers[0].BFDProfile = "fast" }, "BFD", ""},
		{"port limit", func(d *Domain) { d.Peers[0].RemotePort = 16385 }, "", "remote port"},
		{"VNI limit", func(d *Domain) { d.VNIs = make([]VNI, 11) }, "invalid VNI", "at most 10"},
		{"restricted import", func(d *Domain) { d.Peers[0].ImportRTs = []string{"65000:123"} }, "", "cannot isolate"},
		{"partial export", func(d *Domain) {
			d.VNIs[0].ExportRTs = []string{"65000:1", "65000:2"}
			d.Peers[0].ExportRTs = []string{"65000:1"}
		}, "only some export", "cannot isolate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDomain()
			tc.edit(&d)
			for backend, want := range map[string]string{"frr-k8s": tc.frrErr, "gobgp": tc.goErr} {
				err := Validate(Plan{Domains: []Domain{d}}, backend)
				if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
					t.Errorf("%s: got %v, want %q", backend, err, want)
				}
			}
		})
	}
}

func advertisement(mac byte, ip string) *bgp.EVPNMacIPAdvertisementRoute {
	ad := &bgp.EVPNMacIPAdvertisementRoute{MacAddress: net.HardwareAddr{2, 0, 0, 0, 0, mac}}
	if ip != "" {
		ad.IPAddress = netip.MustParseAddr(ip)
		ad.IPAddressLength = uint8(ad.IPAddress.BitLen())
	}
	return ad
}

func TestMACMobility(t *testing.T) {
	v := testDomain().VNIs[0]
	a, b := netip.MustParseAddr("192.0.2.20"), netip.MustParseAddr("192.0.2.21")
	r := newRIB()
	r.bind(v, advertisement(1, "10.60.0.1"), a, 10, false)
	r.bind(v, advertisement(1, "10.60.0.2"), b, 11, false)
	r.bind(v, advertisement(1, "fd00::2"), b, 11, false)
	r.bind(v, advertisement(1, "10.60.0.1"), a, 10, false)
	r.bind(v, advertisement(2, ""), a, 0, false)
	entries, err := r.finish()
	if err != nil || len(entries) != 4 {
		t.Fatal(entries, err)
	}
	mac := "02:00:00:00:00:01"
	if got := entries[forwardingKey{kind: fdb, device: v.VXLAN, dst: mac}]; got.hop != b || got.vni != v.ID || got.port != 8472 {
		t.Fatal(got)
	}
	for _, ip := range []string{"10.60.0.2", "fd00::2"} {
		if got := entries[forwardingKey{kind: neighbor, device: v.Bridge, dst: ip}]; got.mac != mac {
			t.Fatalf("%s: %v", ip, got)
		}
	}
}

func TestStickyMACConflictIsOrderIndependent(t *testing.T) {
	v := testDomain().VNIs[0]
	a, b := netip.MustParseAddr("192.0.2.20"), netip.MustParseAddr("192.0.2.21")
	for _, order := range [][]uint32{{1, 2}, {2, 1}, {1, 2, 3}, {3, 2, 1}, {2, 1, 3}, {3, 1, 2}} {
		r := newRIB()
		for _, seq := range order {
			hop := a
			if seq == 2 {
				hop = b
			}
			r.bind(v, advertisement(1, "10.60.0.1"), hop, seq, seq == 1)
		}
		if entries, err := r.finish(); err == nil || len(entries) != 0 {
			t.Fatalf("order %v: %v %v", order, entries, err)
		}
	}
}

func TestConflictingAdvertisements(t *testing.T) {
	v := testDomain().VNIs[0]
	a, b := netip.MustParseAddr("192.0.2.20"), netip.MustParseAddr("192.0.2.21")
	for _, tc := range []struct {
		name   string
		second *bgp.EVPNMacIPAdvertisementRoute
		hop    netip.Addr
		want   int
	}{
		{"equal sequence", advertisement(1, "10.60.0.1"), b, 0},
		{"local IP on secondary address", advertisement(1, v.MACs[0].IPs[0]), a, 0},
		{"local MAC", advertisement(0x11, "10.60.0.2"), b, 2},
		{"two remote MACs", advertisement(2, "10.60.0.1"), b, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRIB()
			r.bind(v, advertisement(1, "10.60.0.1"), a, 1, false)
			r.bind(v, tc.second, tc.hop, 1, false)
			entries, err := r.finish()
			if err == nil || len(entries) != tc.want {
				t.Fatalf("forwarded conflicting advertisement: %v, %v", entries, err)
			}
			if tc.name == "two remote MACs" {
				for key := range entries {
					if key.kind != fdb {
						t.Errorf("ambiguous neighbor: %v", key)
					}
				}
			}
		})
	}
}
