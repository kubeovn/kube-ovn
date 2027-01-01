package ipam

import (
	"net/netip"
	"testing"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestRangeEndpoints(t *testing.T) {
	for _, value := range []string{"", "10.1.0.1/24", "10.0.0.2-10.0.0.1", "::ffff:192.0.2.1", "fe80::1%eth0", "fd00::1-192.0.2.1", "fd00::1-"} {
		if _, err := Parse(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	for _, value := range []string{"255.255.255.252/30", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:fffc/126", "fd00::1-fd00::4"} {
		r, err := Parse(value)
		if err != nil {
			t.Fatal(err)
		}
		for i := -1; i <= 4; i++ {
			got, err := r.At(i)
			if i < 0 || i > 3 {
				if err == nil {
					t.Errorf("%s index %d crossed interval", value, i)
				}
				continue
			}
			if err != nil || !r.Contains(got) || i == 0 && got != r.First || i == 3 && got != r.Last {
				t.Errorf("%s index %d: %s %v", value, i, got, err)
			}
		}
	}
}

func TestPoolInfrastructureExclusions(t *testing.T) {
	spec := api.SubnetSpec{
		Type: "L2", CIDRs: []string{"10.0.0.0/24", "fd00::/64"},
		Gateway:      &api.SubnetSpecGateway{Address: "10.0.0.1", SecondaryAddress: "fd00::1"},
		HostAccess:   &api.SubnetSpecHostAccess{Enabled: true, Range: "10.0.0.2-10.0.0.4"},
		Multicast:    &api.SubnetSpecMulticast{QuerierAddress: "10.0.0.5"},
		DHCP:         &api.DHCP{IPv4: &api.DHCPIPv4{ServerAddressRange: "10.0.0.6"}},
		ServiceRange: "10.0.0.7", IPAM: &api.IPAM{Reserved: []string{"10.0.0.8"}, Excluded: []string{"fd00::2-fd00::ffff:ffff:ffff"}},
	}
	slots, err := Slots(model.Segment{UID: "s", Spec: spec, Prefixes: []netip.Prefix{netip.MustParsePrefix(spec.CIDRs[0]), netip.MustParsePrefix(spec.CIDRs[1])}}, nil, 1)
	if err != nil || len(slots) != 2 || slots[0].Address != "10.0.0.9" || slots[1].Address != "fd00::1:0:0:0" {
		t.Fatalf("auto: %+v, %v", slots, err)
	}
	for _, ipam := range []api.IPAM{
		{Ranges: []string{"10.0.0.0/25", "10.0.0.1"}},
		{Ranges: []string{"10.0.1.0/24"}},
		{Reserved: []string{"10.0.0.2"}},
		{Reserved: []string{"10.0.0.8"}, Excluded: []string{"10.0.0.8"}},
		{Excluded: []string{"fd00::1"}},
		{Excluded: []string{"invalid"}},
	} {
		spec.IPAM = &ipam
		if _, err := New(spec); err == nil {
			t.Errorf("accepted %+v", ipam)
		}
	}
}

func TestLinkLocalExternalGateway(t *testing.T) {
	spec := api.SubnetSpec{
		Type: "L2", CIDRs: []string{"fd00::/64"},
		Gateway: &api.SubnetSpecGateway{Mode: "External", Address: "fe80::1"},
	}
	pool, err := New(spec)
	if err != nil || len(pool.System) != 0 {
		t.Fatalf("unexpected gateway reservation: %v %v", pool, err)
	}
	spec.CIDRs = []string{"fe80::/64"}
	pool, err = New(spec)
	if err != nil || pool.Allowed(netip.MustParseAddr("fe80::1"), false) {
		t.Fatalf("gateway available for allocation: %v %v", pool, err)
	}
	spec.CIDRs = []string{"10.0.0.0/24"}
	if _, err := New(spec); err == nil {
		t.Fatal("accepted IPv6 gateway on an IPv4-only network")
	}
}
