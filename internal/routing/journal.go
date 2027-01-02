package routing

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/kubeovn/kube-ovn/v2/internal/state"
)

// Keep both values of an in-flight replacement. For example, a VXLAN FDB
// deletion must identify the remote VTEP that actually reached the kernel.
type kernelEntry struct {
	key   forwardingKey
	value forwardingValue
}

type kernelTable struct {
	path      string
	owned     map[kernelEntry]bool
	installed forwarding
	dirty     bool
	write     func(forwardingKey, forwardingValue, bool) error
}

func newKernelTable() kernelTable {
	return kernelTable{owned: make(map[kernelEntry]bool), installed: forwarding{}, write: forwardingKey.write}
}

type journalRecord struct {
	Kind        entryKind
	Device      string
	Table       uint32
	Destination string
	Hop         netip.Addr
	MAC         string
	Port        int
	VNI         uint32
}

type journal struct {
	Version int
	Entries []journalRecord
}

func (r journalRecord) valid() bool {
	if !validAddr(r.Hop) {
		return false
	}
	if r.Kind == route {
		prefix, err := netip.ParsePrefix(r.Destination)
		return err == nil && prefix.Addr().BitLen() == r.Hop.BitLen() && r.Table != 0 && (r.Device != "" || r.Table == unix.RT_TABLE_MAIN)
	}
	if r.Device == "" {
		return false
	}
	mac, _ := net.ParseMAC(r.MAC)
	if r.Kind == neighbor {
		return ValidUnicastMAC(mac) && r.Destination == r.Hop.String()
	}
	if r.VNI == 0 || r.VNI > maxVNI || r.Port < 1 || r.Port > math.MaxUint16 {
		return false
	}
	return r.Kind == fdb && ValidUnicastMAC(mac) && r.Destination == r.MAC ||
		r.Kind == flood && r.MAC == zeroMAC && r.Destination == r.Hop.String()
}

// SetStateDir enables durable forwarding ownership before Start or Apply.
// Restored entries are candidates, never evidence of successful installation.
func (a *Agent) SetStateDir(dir string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.kernel.path != "" || len(a.kernel.owned) != 0 || len(a.speakers) != 0 || a.closed {
		return errors.New("BGP forwarding table already initialized")
	}
	if err := os.MkdirAll(dir, state.PrivateDirMode); err != nil {
		return err
	}
	path := filepath.Join(dir, "gobgp-forwarding")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		a.kernel.path = path
		return nil
	}
	if err != nil {
		return err
	}
	var j journal
	if err := json.Unmarshal(data, &j); err != nil {
		return fmt.Errorf("decode BGP forwarding journal: %w", err)
	}
	if j.Version != 1 || j.Entries == nil {
		return errors.New("invalid BGP forwarding journal")
	}
	owned := make(map[kernelEntry]bool, len(j.Entries))
	for i, r := range j.Entries {
		if !r.valid() {
			return fmt.Errorf("invalid BGP forwarding record %d", i)
		}
		k := forwardingKey{kind: r.Kind, device: r.Device, table: r.Table, dst: r.Destination}
		v := forwardingValue{hop: r.Hop, mac: r.MAC, port: r.Port, vni: r.VNI}
		owned[kernelEntry{k, v}] = true
	}
	a.kernel.path, a.kernel.owned = path, owned
	return nil
}

func (t *kernelTable) save() error {
	if !t.dirty || t.path == "" {
		return nil
	}
	j := journal{Version: 1, Entries: make([]journalRecord, 0, len(t.owned))}
	for e := range t.owned {
		k, v := e.key, e.value
		j.Entries = append(j.Entries, journalRecord{k.kind, k.device, k.table, k.dst, v.hop, v.mac, v.port, v.vni})
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if err := state.Write(t.path, data, state.PrivateFileMode); err != nil {
		return fmt.Errorf("persist BGP forwarding journal: %w", err)
	}
	t.dirty = false
	return nil
}
