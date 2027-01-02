package ipam

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	dra "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
	"github.com/kubeovn/kube-ovn/v2/internal/model"
)

func TestSlicePublication(t *testing.T) {
	for _, kind := range []string{"L2", "L3", "MACOnly"} {
		t.Run(kind, func(t *testing.T) {
			seg := model.Segment{
				UID: "subnet-a", Node: "worker",
				Spec:     api.SubnetSpec{Type: kind, CIDRs: []string{"10.0.0.0/23"}},
				Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/23")},
			}
			if kind == "MACOnly" {
				seg.Spec = api.SubnetSpec{Type: "L2", AddressMode: "MACOnly"}
			}
			slots, err := Slots(seg, nil, 257)
			if err != nil || len(slots) != 257 {
				t.Fatalf("got %d slots: %v", len(slots), err)
			}
			slices := Slices(slots, 7)
			if len(slices) != 3 {
				t.Fatalf("slices: %d", len(slices))
			}
			for i, s := range slices {
				if s.Spec.Pool.Generation != 7 || s.Spec.Pool.ResourceSliceCount != 3 || s.Spec.Driver != model.Driver ||
					s.Name != fmt.Sprintf("%s-7-%d", slots[0].Pool, i) || len(s.Spec.Devices) != min(128, 257-i*128) {
					t.Fatalf("bad slice %s", s.Name)
				}
				if kind == "L3" {
					if s.Spec.NodeName == nil || *s.Spec.NodeName != "worker" || s.Spec.NodeSelector != nil {
						t.Fatal("routed block must stay on its node")
					}
				} else {
					if s.Spec.NodeName != nil || s.Spec.NodeSelector == nil {
						t.Fatal("shared pool must use node selector")
					}
					req := s.Spec.NodeSelector.NodeSelectorTerms[0].MatchExpressions[0]
					if req.Key != ReadyKey(seg.UID) || req.Operator != core.NodeSelectorOpIn || req.Values[0] != "true" {
						t.Fatal(req)
					}
				}
				for j, d := range s.Spec.Devices {
					got, ok := PublishedSlot(&s, d)
					if !ok || got != slots[i*128+j] || got.PrimaryEligible == (kind == "MACOnly") {
						t.Errorf("bad round trip: %+v", got)
					}
				}
			}
			s := slices[0]
			d := s.Spec.Devices[0]
			d.Name = "forged"
			if _, ok := PublishedSlot(&s, d); ok {
				t.Fatal("accepted forged device identity")
			}
			s.Spec.Pool.Name = "other"
			if _, ok := PublishedSlot(&s, s.Spec.Devices[0]); ok {
				t.Fatal("accepted wrong pool")
			}
		})
	}
}

func TestRejectInvalidPublishedAddress(t *testing.T) {
	for _, tc := range []struct{ family, address string }{
		{"IPv4", "bad"},
		{"IPv6", "192.0.2.1"},
		{"IPv6", "fd00:0::1"},
		{"MAC", "01:00:5e:00:00:01"},
		{"MAC", "00:00:00:00:00:00"},
		{"MAC", "02:aa:bb:cc:dd:ee:ff:00"},
		{"MAC", "02:AA:BB:CC:DD:EE"},
	} {
		slot := Slot{SubnetUID: "s", Family: tc.family, Address: tc.address, Pool: "net-" + model.ID("s", ""), Device: "d-" + model.ID(tc.address)}
		s := Slices([]Slot{slot}, 1)[0]
		if _, ok := PublishedSlot(&s, s.Spec.Devices[0]); ok {
			t.Error("accepted", tc)
		}
	}
}

func TestClaimSelectors(t *testing.T) {
	intent := model.Intent{Interfaces: []model.Selection{
		{SubnetUID: "a", Attachment: api.Attachment{Primary: true, AddressRequests: []api.AddressRequest{{Family: "IPv4", Count: 2}, {Family: "IPv6", Address: "fd00::5"}}}},
		{SubnetUID: "b", Attachment: api.Attachment{MAC: "02:00:00:00:00:01"}},
	}}
	requests := ClaimSpec(intent).Devices.Requests
	if len(requests) != 3 {
		t.Fatal(requests)
	}
	for i, tc := range []struct {
		name      string
		count     int64
		fragments []string
	}{
		{"nic-0-0", 2, []string{`.subnet == "a"`, `.family == "IPv4"`, ".auto == true", ".primaryEligible == true"}},
		{"nic-0-1", 1, []string{`.family == "IPv6"`, `.address == "fd00::5"`, ".primaryEligible == true"}},
		{"nic-1-0", 1, []string{`.subnet == "b"`, `.slot == "mac"`, `.address == "02:00:00:00:00:01"`}},
	} {
		r := requests[i]
		x := r.Exactly
		if r.Name != tc.name || x == nil || x.DeviceClassName != model.Class ||
			x.AllocationMode != dra.DeviceAllocationModeExactCount || x.Count != tc.count || len(x.Selectors) != 1 {
			t.Fatal(r)
		}
		expr := x.Selectors[0].CEL.Expression
		for _, part := range tc.fragments {
			if !strings.Contains(expr, part) {
				t.Errorf("missing %s in %s", part, expr)
			}
		}
		if (i > 0 && strings.Contains(expr, ".auto")) || (i == 2 && strings.Contains(expr, "primaryEligible")) {
			t.Errorf("overconstrained selector: %s", expr)
		}
	}
}

func TestVerifyPrivateAllocation(t *testing.T) {
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", UID: "pod-id"}, Spec: core.PodSpec{NodeName: "node"}}
	attachment := api.Attachment{
		Primary: true,
		AddressRequests: []api.AddressRequest{
			{Family: "IPv4", Count: 2},
			{Family: "IPv6", Address: "fd00::9"},
		},
	}
	intent := model.Intent{ClaimName: "claim", Interfaces: []model.Selection{{SubnetUID: "s", Attachment: attachment}}}
	claim := &dra.ResourceClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "claim", Namespace: "ns",
		OwnerReferences: []metav1.OwnerReference{{Controller: new(true), UID: pod.UID}},
	}}
	claim.Status.ReservedFor = []dra.ResourceClaimConsumerReference{{Resource: "pods", Name: pod.Name, UID: pod.UID}}
	claim.Status.Allocation = &dra.AllocationResult{}
	slots := map[string]Slot{}
	for i, ip := range []string{"10.0.0.3", "10.0.0.4", "fd00::9"} {
		s := Slot{Pool: "pool", Device: fmt.Sprint(i), Node: "node", SubnetUID: "s", Auto: i < 2, PrimaryEligible: true, Address: ip, Family: model.Family(netip.MustParseAddr(ip))}
		slots[s.Key()] = s
		a := &claim.Status.Allocation.Devices
		a.Results = append(a.Results, dra.DeviceRequestAllocationResult{Request: fmt.Sprintf("nic-0-%d", i/2), Driver: model.Driver, Pool: s.Pool, Device: s.Device})
	}
	out, err := Verify(claim, pod, intent, slots)
	if err != nil || len(out) != 3 || out[2].Slot.Address != "fd00::9" {
		t.Fatalf("%v: %v", out, err)
	}
	for name, mutate := range map[string]func(*dra.ResourceClaim){
		"wrong owner": func(c *dra.ResourceClaim) { c.OwnerReferences[0].UID = "stale" },
		"deleting":    func(c *dra.ResourceClaim) { c.DeletionTimestamp = new(metav1.Now()) },
		"unallocated": func(c *dra.ResourceClaim) { c.Status.Allocation = nil },
		"shared": func(c *dra.ResourceClaim) {
			c.Status.ReservedFor = append(c.Status.ReservedFor, c.Status.ReservedFor[0])
		},
		"wrong consumer": func(c *dra.ResourceClaim) { c.Status.ReservedFor[0].Name = "alien" },
		"wrong driver":   func(c *dra.ResourceClaim) { c.Status.Allocation.Devices.Results[0].Driver = "other" },
		"admin":          func(c *dra.ResourceClaim) { c.Status.Allocation.Devices.Results[0].AdminAccess = new(true) },
		"duplicate":      func(c *dra.ResourceClaim) { c.Status.Allocation.Devices.Results[1].Device = "0" },
		"missing": func(c *dra.ResourceClaim) {
			c.Status.Allocation.Devices.Results = c.Status.Allocation.Devices.Results[1:]
		},
		"extra": func(c *dra.ResourceClaim) {
			a := &c.Status.Allocation.Devices
			a.Results = append(a.Results, dra.DeviceRequestAllocationResult{Request: "extra"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := claim.DeepCopy()
			mutate(bad)
			if got, err := Verify(bad, pod, intent, slots); err == nil || got != nil {
				t.Errorf("invalid allocation returned %v, %v", got, err)
			}
		})
	}
	for name, mutate := range map[string]func(*Slot){
		"wrong node":     func(s *Slot) { s.Node = "other" },
		"wrong subnet":   func(s *Slot) { s.SubnetUID = "other" },
		"wrong family":   func(s *Slot) { s.Family = "MAC" },
		"reserved":       func(s *Slot) { s.Auto = false },
		"secondary only": func(s *Slot) { s.PrimaryEligible = false },
	} {
		t.Run(name, func(t *testing.T) {
			bad := slots["pool/0"]
			mutate(&bad)
			if _, err := Verify(claim, pod, intent, map[string]Slot{"pool/0": bad, "pool/1": slots["pool/1"], "pool/2": slots["pool/2"]}); err == nil {
				t.Error("accepted invalid slot")
			}
		})
	}
}
