package ipam

import (
	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
	"net/netip"
	"slices"
	"testing"
)

func TestSlotIsolation(t *testing.T) {
	s := model.Segment{UID: "a", Node: "node1", Spec: api.SubnetSpec{Type: "L2", CIDRs: []string{"10.0.0.0/24"}, IPAM: &api.IPAM{Reserved: []string{"10.0.0.4-10.0.0.6"}, Excluded: []string{"10.0.0.7"}}}, Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}}
	slots, err := Slots(s, []string{"10.0.0.6", "10.0.0.7"}, 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(slots) != 9 || slots[0].Auto || slots[0].Address != "10.0.0.6" || slices.ContainsFunc(slots, func(v Slot) bool { return v.Address == "10.0.0.7" || v.Node != "" }) {
		t.Fatalf("unexpected devices: %+v", slots)
	}
	second := s
	second.Node = "node2"
	again, _ := Slots(second, []string{"10.0.0.6"}, 8)
	if !slices.Equal(slots, again) {
		t.Fatal("L2 must share one device pool")
	}
}
func TestBlock(t *testing.T) {
	v6 := netip.MustParsePrefix("fd00::/48")
	block, err := Block(v6, 64, 65535)
	if err != nil || block.String() != "fd00:0:0:ffff::/64" {
		t.Fatal(block, err)
	}
	if _, err = Block(v6, 64, 65536); err == nil {
		t.Fatal("block overflow")
	}
	s := model.Segment{Spec: api.SubnetSpec{Type: "L3", CIDRs: []string{"fd00::/48"}, IPAM: &api.IPAM{Excluded: []string{"fd00::/65"}}}, Prefixes: []netip.Prefix{netip.MustParsePrefix("fd00::/64")}}
	slots, err := Slots(s, nil, 4)
	if err != nil || slots[0].Address != "fd00::8000:0:0:0" {
		t.Fatal(slots, err)
	}
}
