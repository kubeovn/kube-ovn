package policy

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestBlockExceptions(t *testing.T) {
	block := &networking.IPBlock{CIDR: "2001:db8::/32", Except: []string{"2001:db8:1::/48", "2001:db8:1::/48"}}
	if got, err := blockMatch(block, ingress); err != nil || got != "ip6.src == 2001:db8::/32 && ip6.src != 2001:db8:1::/48" {
		t.Fatal(got, err)
	}
	for _, raw := range []string{"192.0.2.0/24", "2001:db8::/31", "2001:db9::/48", "invalid"} {
		block.Except = []string{raw}
		if _, err := blockMatch(block, egress); err == nil {
			t.Errorf("accepted exception %s", raw)
		}
	}
}

func TestNamedPortDestination(t *testing.T) {
	container := func(n int32) core.Container {
		return core.Container{Ports: []core.ContainerPort{{Name: "web", ContainerPort: n}}}
	}
	sidecar := container(8443)
	sidecar.RestartPolicy = new(core.ContainerRestartPolicyAlways)
	backend := &endpoint{pod: &core.Pod{Spec: core.PodSpec{
		Containers: []core.Container{container(8080)}, InitContainers: []core.Container{container(1234), sidecar},
	}}, addresses: []netip.Addr{netip.MustParseAddr("10.0.0.3"), netip.MustParseAddr("fd00::3")}}
	sw := switchPolicy{peers: []*endpoint{backend}}
	r := rule{
		direction: egress, action: "allow-related",
		peers: []networking.NetworkPolicyPeer{{IPBlock: &networking.IPBlock{CIDR: "10.0.0.0/24"}}},
		ports: []networking.NetworkPolicyPort{{Port: new(intstr.FromString("web"))}},
	}
	local := []*endpoint{{port: "client"}}
	if err := sw.apply(local, r); err != nil {
		t.Fatal(err)
	}
	if len(sw.acls) != 2 {
		t.Fatal(sw.acls)
	}
	for _, acl := range sw.acls {
		if !strings.Contains(acl.Match, "ip4.dst == 10.0.0.3 && ip4.dst == 10.0.0.0/24") ||
			!strings.HasSuffix(acl.Match, "tcp.dst == 8080") && !strings.HasSuffix(acl.Match, "tcp.dst == 8443") {
			t.Errorf("wrong port or peer: %s", acl.Match)
		}
	}
	for _, port := range []networking.NetworkPolicyPort{
		{Protocol: new(core.Protocol("OTHER"))},
		{Port: new(intstr.FromInt32(0))},
		{Port: new(intstr.FromInt32(443)), EndPort: new(int32(80))},
	} {
		r.ports = []networking.NetworkPolicyPort{port}
		if err := sw.apply(local, r); err == nil {
			t.Errorf("invalid port: %+v", port)
		}
	}
}

func TestClusterRuleFallback(t *testing.T) {
	var spec clusterSpec
	if err := json.Unmarshal([]byte(`{
 "tier":"Baseline","priority":5,"subject":{"namespaces":{}},
 "egress":[
 {"action":"Accept","to":[{"networks":["192.0.2.0/24"]},{}]},
 {"action":"Pass","to":[{"networks":["192.0.2.0/24"]},{}]},
 {"action":"Deny","to":[{"namespaces":{}}],"protocols":[{}]},
 {"action":"Pass","to":[{"networks":["192.0.2.0/24"]}],
  "protocols":[{"udp":{"destinationPort":{"number":53}}},{"sctp":{"destinationPort":{"range":{"start":80,"end":90}}}}]}
 ]}`), &spec); err != nil {
		t.Fatal(err)
	}
	compiled, err := spec.compile("baseline")
	if err != nil || len(compiled.rules) != 3 {
		t.Fatal(compiled, err)
	}
	for _, r := range compiled.rules[:2] {
		if r.action != "drop" || len(r.ports) != 0 || len(r.peers) != 0 {
			t.Fatalf("unknown selector narrowed fallback: %+v", r)
		}
	}
	r := compiled.rules[2]
	if r.tier != 3 || r.priority != 29872 || r.action != "allow-related" || len(r.ports) != 2 {
		t.Fatal(r)
	}
	sw := switchPolicy{}
	if err := sw.apply([]*endpoint{{port: "source"}}, r); err != nil {
		t.Fatal(err)
	}
	if len(sw.acls) != 2 || !strings.HasSuffix(sw.acls[0].Match, "udp.dst == 53") || !strings.HasSuffix(sw.acls[1].Match, "sctp.dst >= 80 && sctp.dst <= 90") {
		t.Fatal(sw.acls)
	}
	spec.Egress[0].Action = "unknown"
	if _, err := spec.compile("baseline"); err == nil {
		t.Fatal("accepted invalid action")
	}
	spec.Egress = make([]clusterRule, 26)
	if _, err := spec.compile("baseline"); err == nil || !strings.Contains(err.Error(), "rule count") {
		t.Fatal(err)
	}
}
