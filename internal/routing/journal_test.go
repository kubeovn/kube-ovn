package routing

import (
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func restoredTable(t *testing.T, dir string) *kernelTable {
	t.Helper()
	a := NewAgent(0, true, 0)
	if err := a.SetStateDir(dir); err != nil {
		t.Fatal(err)
	}
	if len(a.kernel.installed) != 0 {
		t.Fatal("disk state treated as confirmed kernel state")
	}
	return &a.kernel
}

func TestForwardingRecovery(t *testing.T) {
	dir := t.TempDir()
	hop := netip.MustParseAddr("192.0.2.4")
	ip := netip.MustParseAddr("10.60.0.5")
	mac := "02:00:00:00:00:03"
	rt := forwardingKey{kind: route, table: 254, dst: "10.7.0.0/16"}
	want := forwarding{
		rt: {hop: hop},
		{kind: neighbor, device: "eb1", dst: ip.String()}: {hop: ip, mac: mac},
		{kind: fdb, device: "ev1", dst: mac}:              {hop: hop, mac: mac, port: 8472, vni: 1},
		{kind: flood, device: "ev1", dst: hop.String()}:   {hop: hop, mac: "00:00:00:00:00:00", port: 8472, vni: 1},
	}
	first := restoredTable(t, dir)
	first.write = func(k forwardingKey, v forwardingValue, add bool) error {
		if !add || !restoredTable(t, dir).owned[kernelEntry{k, v}] {
			t.Fatal("missing write-ahead record")
		}
		return nil
	}
	if err := first.reconcile(want); err != nil {
		t.Fatal(err)
	}
	// Simulate SIGKILL followed by a peer withdrawing EVPN routes.
	next := restoredTable(t, dir)
	removed := forwarding{}
	failure := errors.New("temporary netlink error")
	next.write = func(k forwardingKey, v forwardingValue, add bool) error {
		if add {
			t.Fatal("unexpected add after withdrawal failure")
		}
		if k.kind == neighbor {
			return failure
		}
		removed[k] = v
		return nil
	}
	remaining := forwarding{rt: want[rt]}
	if !errors.Is(next.reconcile(remaining), failure) {
		t.Fatal("failed withdrawal not reported")
	}
	last := restoredTable(t, dir)
	if len(last.owned) != 2 {
		t.Fatalf("retry set: %v", last.owned)
	}
	replayed := forwarding{}
	last.write = func(k forwardingKey, v forwardingValue, add bool) error {
		if add {
			replayed[k] = v
		} else {
			removed[k] = v
		}
		return nil
	}
	if err := last.reconcile(remaining); err != nil {
		t.Fatal(err)
	}
	delete(want, rt)
	if !maps.Equal(removed, want) || !maps.Equal(replayed, remaining) {
		t.Fatalf("removed %v, replayed %v", removed, replayed)
	}
	if err := last.reconcile(nil); err != nil {
		t.Fatal(err)
	}
	if len(restoredTable(t, dir).owned) != 0 {
		t.Fatal("journal not cleared")
	}
}

func TestForwardingReplacementRetry(t *testing.T) {
	dir := t.TempDir()
	table := restoredTable(t, dir)
	key := forwardingKey{kind: route, table: 254, dst: "10.7.0.0/16"}
	want := forwarding{key: {hop: netip.MustParseAddr("192.0.2.1")}}
	table.write = func(forwardingKey, forwardingValue, bool) error { return nil }
	if err := table.reconcile(want); err != nil {
		t.Fatal(err)
	}
	want[key] = forwardingValue{hop: netip.MustParseAddr("192.0.2.2")}
	table.write = func(forwardingKey, forwardingValue, bool) error { return errors.New("lost ACK") }
	if table.reconcile(want) == nil {
		t.Fatal("expected lost ACK")
	}
	next := restoredTable(t, dir)
	if len(next.owned) != 2 {
		t.Fatal("lost a possible next hop during replacement")
	}
	next.write = func(k forwardingKey, v forwardingValue, add bool) error {
		if !add || v != want[k] {
			t.Fatal("unexpected replacement")
		}
		return nil
	}
	if err := next.reconcile(want); err != nil {
		t.Fatal(err)
	}
	last := restoredTable(t, dir)
	if len(last.owned) != 1 || !last.owned[kernelEntry{key, want[key]}] {
		t.Fatal("old next hop retained")
	}
}

func TestForwardingJournalErrors(t *testing.T) {
	dir := t.TempDir()
	table := restoredTable(t, dir)
	if err := os.Mkdir(table.path, 0o700); err != nil {
		t.Fatal(err)
	}
	table.write = func(forwardingKey, forwardingValue, bool) error { t.Fatal("kernel write before commit"); return nil }
	want := forwarding{{kind: route, table: 254, dst: "10.7.0.0/16"}: {hop: netip.MustParseAddr("192.0.2.1")}}
	if table.reconcile(want) == nil {
		t.Fatal("expected persistence error")
	}
	if err := os.Remove(table.path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gobgp-forwarding"), []byte(`{"Version":1,"Entries":[{"Kind":3,"Destination":"bad","Hop":"192.0.2.2","Table":254}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if NewAgent(0, true, 0).SetStateDir(dir) == nil {
		t.Fatal("accepted invalid kernel route")
	}
}
