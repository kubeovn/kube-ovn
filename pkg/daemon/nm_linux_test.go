package daemon

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kubeovn/kube-ovn/pkg/nmhelper"
)

// With the switch off, cni-server must not touch NetworkManager: no D-Bus
// connection, and no netlink lookup (it would fail for missing0).
func TestNetworkManagerSyncerDisabled(t *testing.T) {
	connections := systemBus(t)
	syncer := newNetworkManagerSyncer(false)
	syncer.Run(func(string, string, bool) (int, error) {
		t.Error("the disabled syncer must not handle NetworkManager events")
		return 0, nil
	})
	require.NoError(t, syncer.AddDevice("missing0", "br-missing0"))
	require.NoError(t, syncer.SetManaged("missing0", false))
	syncer.RemoveDevice("missing0")
	require.Zero(t, connections.Load())

	// The switch on connects, so the check above can see a connection.
	newNetworkManagerSyncer(true)
	require.Eventually(t, func() bool { return connections.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
}

func TestSetUnmanagedThroughHelper(t *testing.T) {
	if uid := os.Geteuid(); uid != 0 && uid != 65534 {
		t.Skip("NetworkManager helper accepts only root or nobody")
	}
	dir, err := os.MkdirTemp("", "nm-helper-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "nm-helper.sock")
	listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: socket, Net: "unixpacket"})
	require.NoError(t, err)
	calls := make(chan string, 2)
	done := make(chan error, 1)
	go func() {
		done <- nmhelper.Serve(listener, func(iface string) error {
			calls <- iface
			if iface == "missing0" {
				return errors.New("no device found")
			}
			return nil
		})
	}()
	t.Cleanup(func() { _ = listener.Close(); require.ErrorIs(t, <-done, net.ErrClosed) })

	require.NoError(t, setUnmanaged(socket, "enp2s0"))
	require.Equal(t, "enp2s0", <-calls)
	err = setUnmanaged(socket, "missing0")
	require.EqualError(t, err, `failed to set missing0 unmanaged: NetworkManager helper replied "no device found"`)
	require.Equal(t, "missing0", <-calls)
}

// The write fails when the helper is unreachable; runs as any UID.
func TestSetUnmanagedHelperUnreachable(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "nm-helper.sock")
	require.ErrorContains(t, setUnmanaged(socket, "enp2s0"), "failed to set enp2s0 unmanaged: dial unixpacket "+socket)
}

// systemBus points DBUS_SYSTEM_BUS_ADDRESS at a socket that counts and closes
// every connection.
func systemBus(t *testing.T) *atomic.Int32 {
	t.Helper()
	dir, err := os.MkdirTemp("", "nm-bus-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "bus.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+socket)
	var connections atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			_ = conn.Close()
		}
	}()
	return &connections
}
