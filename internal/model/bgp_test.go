package model

import (
	"testing"

	api "github.com/kubeovn/kube-ovn/v2/api/v2alpha1"
)

func TestDistinctRDsForVNIsWithSameLowBits(t *testing.T) {
	for _, backend := range []string{"gobgp", "frr-k8s"} {
		s := Snapshot{Backend: backend, Profiles: map[string]api.FabricProfileSpec{
			"f": {LocalASN: 65000, Peers: []api.Peer{{Address: "192.0.2.2", RemoteASN: 65000, Families: []string{"evpn"}}}},
		}}
		for _, id := range []int{65537, 65536, 1, 2} {
			s.Segments = append(s.Segments, Segment{VNI: id, UDP: 4789, Fabric: "f", Source: api.Source{Address: "192.0.2.1"}})
		}
		plan, err := s.BGP(179, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i, rd := range []string{"192.0.2.1:1", "192.0.2.1:2", "192.0.2.1:0", "192.0.2.1:3"} {
			if got := plan.Domains[0].VNIs[i].RD; got != rd {
				t.Fatalf("%s: got %s, want %s", backend, got, rd)
			}
		}
	}
}
