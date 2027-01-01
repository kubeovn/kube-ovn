package routing

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
)

func TestAgentReconciliation(t *testing.T) {
	ctx := t.Context()
	a := NewAgent(0, true, 0)
	a.kernel.write = func(forwardingKey, forwardingValue, bool) error { return errors.New("unexpected kernel update") }
	defer a.clear()
	if a.NeedLeaderElection() || a.port != -1 || a.Ready() {
		t.Fatal("active-only speaker initialized incorrectly")
	}
	d := testDomain()
	// Reserve a loopback port without completing a BGP handshake.
	listener, err := net.Listen("tcp4", d.Peers[0].Address+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	d.Peers[0].RemotePort = uint16(listener.Addr().(*net.TCPAddr).Port)
	plan := Plan{Domains: []Domain{d}}
	if err := a.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	first := a.speakers[""]
	if first == nil || len(first.published) == 0 || a.Ready() {
		t.Fatal("wrong disconnected speaker state")
	}
	before := len(first.published)
	d.VNIs[0].MACs[0].IPs[0] = "10.60.0.51"
	d.Prefixes[0].CIDR = "10.42.5.0/24"
	if first.domain.VNIs[0].MACs[0].IPs[0] != "10.60.0.50" || first.domain.Prefixes[0].CIDR != "10.42.1.0/24" {
		t.Fatal("caller mutated active BGP snapshot")
	}
	if err := a.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if a.speakers[""] != first || len(first.published) != before || first.domain.Prefixes[0].CIDR != "10.42.5.0/24" {
		t.Fatal("route update restarted session or leaked paths")
	}
	d.Peers[0].HoldSeconds = 90
	if err := a.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if a.speakers[""] == first {
		t.Fatal("timer change did not replace peer")
	}
	plan.Domains[0].ASN = 0
	if err := a.Apply(ctx, plan); err == nil || len(a.speakers) != 0 || a.Ready() {
		t.Fatal("invalid plan retained stale routes", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if err := a.Start(stopped); err != nil {
		t.Fatal(err)
	}
	if err := a.Apply(ctx, Plan{}); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatal("reconfigured stopped agent", err)
	}
}

func TestPeerSecretPath(t *testing.T) {
	a := NewAgent(0, false, 0)
	if a.port != 179 {
		t.Fatalf("default port %d", a.port)
	}
	a = NewAgent(0, true, 0)
	defer a.clear()
	d := testDomain()
	if err := a.Apply(t.Context(), Plan{Domains: []Domain{d}}); err != nil {
		t.Fatal(err)
	}
	a.ready.Store(true)
	a.kernel.write = func(forwardingKey, forwardingValue, bool) error { return nil }
	if err := a.kernel.reconcile(forwarding{{kind: route, dst: "10.1.0.0/16"}: {hop: netip.MustParseAddr("192.0.2.1")}}); err != nil {
		t.Fatal(err)
	}
	d.Peers[0].AuthSecretRef = &SecretRef{Namespace: "ns", Name: "peer", Key: "../invalid"}
	if err := a.Apply(t.Context(), Plan{Domains: []Domain{d}}); err == nil || !strings.Contains(err.Error(), "invalid peer secret path") {
		t.Fatal(err)
	}
	if a.Ready() || len(a.speakers) != 0 || len(a.kernel.owned) != 0 {
		t.Fatal("invalid secret left old routing state active")
	}
}
